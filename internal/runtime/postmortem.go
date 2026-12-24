package runtime

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// NotStartedError means Docker could not start a container's command. Its text
// is for users.
type NotStartedError struct{ Why string }

func (e *NotStartedError) Error() string { return e.Why }

// UnhealthyError means a container answered its health check, but not well
// enough, until the time ran out. Status is its last answer, Host whom it was
// asked for ("" is its address).
type UnhealthyError struct {
	Status int
	Host   string
}

func (e *UnhealthyError) Error() string {
	if e.Host == "" {
		return fmt.Sprintf("answered with status %d", e.Status)
	}
	return fmt.Sprintf("answered with status %d for the host %s", e.Status, e.Host)
}

var (
	// What runc and crun say when the command is not there or cannot run.
	notFoundRe = regexp.MustCompile("(?:exec: \"|executable file [`'\"]|stat |exec |open executable: )([^\"`':]+)[\"`']?:? .*(?:not found|no such file or directory|No such file or directory)")
	notExecRe  = regexp.MustCompile("the path [`'\"]?([^\"`' ]+)[`'\"]? exists but it is not executable|(?:exec: \"|exec |executable file [`'\"])([^\"`':]+)[\"`']?:? .*[Pp]ermission denied")
)

// startError turns Docker's error for a container that did not start into one
// for users, when it is about the command. Others stay as they are.
func startError(err error) error {
	msg := err.Error()
	if m := notFoundRe.FindStringSubmatch(msg); m != nil {
		return &NotStartedError{Why: fmt.Sprintf("command not found: the image has no %q", clipName(m[1]))}
	}
	if m := notExecRe.FindStringSubmatch(msg); m != nil {
		return &NotStartedError{Why: fmt.Sprintf("the command %q is not executable", clipName(m[1]+m[2]))}
	}
	if strings.Contains(msg, "open executable: Permission denied") { // crun does not name it
		return &NotStartedError{Why: "the command is not executable"}
	}
	return fmt.Errorf("start container: %w", err)
}

func clipName(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "") + "..."
	}
	return s
}

// Listener is a TCP port a container listens on, and whether only from inside
// it.
type Listener struct {
	Port  int
	Local bool
}

// Postmortem is what is known about a container that did not become healthy.
type Postmortem struct {
	// Exited is whether it ended at least once; then Code is its first exit code
	// known, and After how long it ran.
	Exited bool
	Code   int
	After  time.Duration
	// Up is how long it has been running now, 0 if it does not: one that Exited
	// may be long since back.
	Up time.Duration
	// OutOfMemory: the kernel ended one of its processes at the memory limit,
	// the main one if it Exited.
	OutOfMemory bool
	// Unseen: the container could not be looked at, so nothing here is known.
	Unseen bool
	// Listening are its ports, when it runs. nil is unknown, empty is none.
	Listening []Listener
}

// The parts of a postmortem have their own time each, so that a slow one does
// not cost another: finding the ports may have to pull the helper's image.
const (
	stateTime  = 10 * time.Second
	outputTime = 10 * time.Second
	portsTime  = 30 * time.Second
)

// Postmortem looks at container id, which is about to be removed, and copies
// its last lines of output to log, unredacted. An error is about the output,
// which may then be incomplete; what else could not be found is left out.
func (r *Runtime) Postmortem(ctx context.Context, id string, lines int, log io.Writer) (Postmortem, error) {
	// The output first: it is worth the most, and nothing else brings it back.
	lost := r.lastLines(ctx, id, lines, log)

	sctx, cancel := context.WithTimeout(ctx, stateTime)
	defer cancel()
	res, err := r.cli.ContainerInspect(sctx, id, client.ContainerInspectOptions{})
	if err != nil || res.Container.State == nil {
		return Postmortem{Unseen: true}, lost
	}
	st := res.Container.State
	// The state forgets an exit, and why, as soon as Docker has restarted the
	// container, a tenth of a second later. The daemon's events do not.
	code, after, oom := r.firstExit(sctx, res.Container.ID, res.Container.Created)
	p := Postmortem{OutOfMemory: oom || st.OOMKilled}
	switch {
	case !st.Running || st.Restarting:
		p.Exited, p.Code = true, st.ExitCode
		start, serr := time.Parse(time.RFC3339Nano, st.StartedAt)
		end, eerr := time.Parse(time.RFC3339Nano, st.FinishedAt)
		if serr == nil && eerr == nil && end.After(start) {
			p.After = end.Sub(start)
		}
	case res.Container.RestartCount > 0:
		p.Exited, p.Code, p.After = true, code, after
		if start, err := time.Parse(time.RFC3339Nano, st.StartedAt); err == nil {
			p.Up = time.Since(start)
		}
	default:
		pctx, cancel := context.WithTimeout(ctx, portsTime)
		defer cancel()
		p.Listening = r.listening(pctx, res.Container.ID)
	}
	return p, lost
}

// lastLines copies the last lines of a container's output to w.
func (r *Runtime) lastLines(ctx context.Context, id string, lines int, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, outputTime)
	defer cancel()
	rc, err := r.cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: strconv.Itoa(lines)})
	if err != nil {
		return fmt.Errorf("container logs: %w", err)
	}
	defer func() { _ = rc.Close() }()
	if _, err := stdcopy.StdCopy(w, w, rc); err != nil {
		return fmt.Errorf("container logs: %w", err)
	}
	return nil
}

// firstExit is the exit code of the container's first end (-1 is unknown), how
// long it had run, and whether it had run out of memory by then, from the
// daemon's recent events.
func (r *Runtime) firstExit(ctx context.Context, id, created string) (code int, after time.Duration, oom bool) {
	at, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return -1, 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ev := r.cli.Events(ctx, client.EventsListOptions{
		Since:   strconv.FormatInt(at.Unix(), 10),
		Until:   strconv.FormatInt(time.Now().Unix()+1, 10),
		Filters: client.Filters{}.Add("container", id).Add("event", "start", "oom", "die"),
	})
	var started int64
	for {
		select {
		case m := <-ev.Messages:
			switch m.Action {
			case "start":
				if started == 0 {
					started = m.TimeNano
				}
			case "oom":
				oom = true
			case "die":
				n, err := strconv.Atoi(m.Actor.Attributes["exitCode"])
				if err != nil {
					return -1, 0, oom
				}
				if started > 0 {
					after = time.Duration(m.TimeNano - started)
				}
				return n, after, oom
			}
		case <-ev.Err:
			return -1, 0, oom
		case <-ctx.Done():
			return -1, 0, oom
		}
	}
}

// listening reads a running container's listening TCP ports from its network
// namespace, with a helper container that joins it: the image itself may have
// nothing to look with. nil means it could not be read.
func (r *Runtime) listening(ctx context.Context, id string) []Listener {
	helper, err := r.helper(ctx, "container:"+id, "65534:65534", []string{"cat", "/proc/net/tcp", "/proc/net/tcp6"}, nil)
	if err != nil {
		return nil
	}
	defer r.discard(ctx, helper)
	wait := r.cli.ContainerWait(ctx, helper, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case <-wait.Result:
	case <-wait.Error:
		return nil
	}
	rc, err := r.cli.ContainerLogs(ctx, helper, client.ContainerLogsOptions{ShowStdout: true})
	if err != nil {
		return nil
	}
	defer func() { _ = rc.Close() }()
	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	go func() {
		_, err := stdcopy.StdCopy(pw, io.Discard, rc)
		_ = pw.CloseWithError(err)
	}()
	return parseListeners(io.LimitReader(pr, 1<<20))
}

// parseListeners reads /proc/net/tcp and tcp6. It returns nil when there is no
// table in r.
func parseListeners(r io.Reader) []Listener {
	var out []Listener
	seen := false
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) > 1 && f[0] == "sl" {
			seen = true
			continue
		}
		if len(f) < 4 || f[3] != "0A" { // TCP_LISTEN
			continue
		}
		host, port, _ := strings.Cut(f[1], ":")
		n, err := strconv.ParseUint(port, 16, 16)
		addr, ok := procAddr(host)
		if err != nil || !ok || addr == netip.AddrFrom4([4]byte{127, 0, 0, 11}) { // Docker's own DNS
			continue
		}
		l := Listener{Port: int(n), Local: addr.IsLoopback()}
		if i := slices.IndexFunc(out, func(x Listener) bool { return x.Port == l.Port }); i >= 0 {
			out[i].Local = out[i].Local && l.Local
			continue
		}
		out = append(out, l)
	}
	if !seen {
		return nil
	}
	slices.SortFunc(out, func(a, b Listener) int { return a.Port - b.Port })
	if out == nil {
		out = []Listener{}
	}
	return out
}

// procAddr decodes an address of /proc/net/tcp: 32 bit words, each in the byte
// order of the machine, which is little endian on amd64 and arm64.
func procAddr(s string) (netip.Addr, bool) {
	b, err := hex.DecodeString(s)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return netip.Addr{}, false
	}
	for i := 0; i < len(b); i += 4 {
		slices.Reverse(b[i : i+4])
	}
	a, ok := netip.AddrFromSlice(b)
	return a.Unmap(), ok
}

var errExited = errors.New("container exited before becoming healthy")
