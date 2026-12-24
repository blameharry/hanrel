package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

const (
	// A failed start keeps this much of the app's output.
	outputLines = 100
	outputBytes = 16 << 10
	// readLines is how many lines are read for it. They are redacted before they
	// are cut, and a secret of several lines is only recognised whole.
	readLines = 1000
)

// RuntimeLogPath is <dataDir>/logs/<deployID>.runtime.log: the last output of a
// deploy whose container did not come up: one that failed, or a live one that
// could not be started again. Other deploys have none.
func RuntimeLogPath(dataDir, deployID string) string {
	return filepath.Join(dataDir, "logs", deployID+".runtime.log")
}

// HasRuntimeLog reports whether deployID has a RuntimeLogPath file.
func HasRuntimeLog(dataDir, deployID string) bool {
	fi, err := os.Lstat(RuntimeLogPath(dataDir, deployID))
	return err == nil && fi.Mode().IsRegular()
}

// startFailure says why dep's container c did not come up, given the error of
// starting it (c has no ID then) or of its health check, and keeps its last
// output as dep's runtime log. Call it before the container is removed.
func (d *Deployer) startFailure(ctx context.Context, s slot, dep store.Deploy, c runtime.Container, vals [][]byte, cause error) error {
	if ctx.Err() != nil {
		return errors.New("stopped before it was up: hanrel is shutting down, or the service or preview is going away")
	}
	if Refused(cause) { // nothing of the app's: it never got to start
		return cause
	}
	out := &lastOutput{}
	lost := false
	var why string
	if c.ID == "" {
		why = notStarted(cause)
	} else {
		w := secrets.Redactor(out, vals)
		p, err := d.Runner.Postmortem(ctx, c.ID, readLines, w)
		if err := errors.Join(err, w.Close()); err != nil {
			lost = true
			slog.Warn("read the output of a failed deploy", "deploy", dep.ID, "err", redact(err.Error(), vals))
		}
		why = explain(s.svc.Type, dep.Config, p, cause)
	}
	why = loopbackRe.ReplaceAllString(why, "the container")
	if err := d.keepOutput(dep.ID, out, lost, redact(why, vals)); err != nil {
		slog.Warn("keep the output of a failed deploy", "deploy", dep.ID, "err", err)
	}
	return errors.New(why)
}

// keepOutput writes dep's runtime log: what the app printed, then why it failed.
// lost is whether some or all of what it printed could not be read.
func (d *Deployer) keepOutput(deployID string, out *lastOutput, lost bool, why string) error {
	path := RuntimeLogPath(d.DataDir, deployID)
	d.dropOutput(deployID) // of a live deploy that failed to come back before
	if err := createLog(path); err != nil {
		return err
	}
	text := out.String()
	switch {
	case lost:
		text += "hanrel: the app's output could not be read, so there may be more\n"
	case text == "":
		text = "hanrel: the app printed nothing\n"
	}
	return appendLog(path, text+"hanrel: "+why+"\n")
}

// dropOutput removes what keepOutput kept.
func (d *Deployer) dropOutput(deployID string) {
	if err := os.Remove(RuntimeLogPath(d.DataDir, deployID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("remove the output of a failed start", "deploy", deployID, "err", err)
	}
}

// loopbackRe is an address of hanrel's own, which means nothing to a user.
var loopbackRe = regexp.MustCompile(`(?:container at )?127\.0\.0\.1(?::[0-9]+)?`)

// notStarted is the reason for a container Docker did not start.
func notStarted(err error) string {
	if e, ok := errors.AsType[*runtime.NotStartedError](err); ok {
		return e.Why
	}
	return "the container did not start: " + err.Error()
}

// explain says in plain words why a container that started is not up. cause is
// the health check's error.
func explain(typ string, c store.ServiceConfig, p runtime.Postmortem, cause error) string {
	return explainFor(typ, c, p, cause, healthTimeout)
}

// explainFor is explain of a health check that waited for so long.
func explainFor(typ string, c store.ServiceConfig, p runtime.Postmortem, cause error, waited time.Duration) string {
	port := c.Port
	if p.Unseen {
		if typ == store.TypeWorker {
			return "the worker did not stay up; hanrel could not see why"
		}
		return fmt.Sprintf("the app did not answer on port %d; hanrel could not see why", port)
	}
	if p.Exited {
		var b strings.Builder
		b.WriteString(ended(c, p))
		if p.After > 0 {
			b.WriteString(" after " + inSeconds(p.After))
		}
		switch {
		case p.Code == 0 && !p.OutOfMemory && typ == store.TypeWorker:
			b.WriteString("; a worker has to keep running")
		case p.Code == 0 && !p.OutOfMemory:
			fmt.Fprintf(&b, "; it has to keep running and listen on port %d", port)
		case typ != store.TypeWorker:
			fmt.Fprintf(&b, ", before it answered on port %d", port)
		}
		return b.String()
	}
	if typ == store.TypeWorker {
		return "the worker did not come up: " + cause.Error()
	}
	wait := inSeconds(waited)
	if p.OutOfMemory {
		return fmt.Sprintf("a process of the app used all of its %d MB of memory and was ended, and nothing answered on port %d for %s", limits(c).MemoryBytes>>20, port, wait)
	}
	if e, ok := errors.AsType[*runtime.UnhealthyError](cause); ok {
		path, want := c.HealthPath, "under 400"
		if path == "" {
			path, want = "/", "under 500"
		}
		asked, hint := "", ""
		if e.Host != "" {
			asked = " for the host " + e.Host
			switch e.Status {
			case http.StatusBadRequest, http.StatusForbidden, http.StatusMisdirectedRequest:
				name, _, _ := strings.Cut(e.Host, ":")
				// The name may be redacted, being the value of a variable too.
				hint = ". If the app only accepts hosts it knows, add this service's hanrel host, " + name
			}
		}
		return fmt.Sprintf("the app runs, but answered %s%s with status %d for %s; a deploy needs one %s%s", path, asked, e.Status, wait, want, hint)
	}
	var here bool
	var others []string
	for _, l := range p.Listening {
		if l.Port == port {
			if l.Local {
				return fmt.Sprintf("the app runs, but listens on port %d only on localhost; make it listen on 0.0.0.0", port)
			}
			here = true
			continue
		}
		others = append(others, fmt.Sprint(l.Port))
	}
	b := fmt.Sprintf("the app runs, but nothing answered on port %d for %s", port, wait)
	switch {
	case here && c.HealthPath != "":
		return fmt.Sprintf("the app listens on port %d, but did not answer %s well for %s", port, c.HealthPath, wait)
	case here:
		return fmt.Sprintf("the app listens on port %d, but did not answer for %s", port, wait)
	case len(others) == 1:
		return b + "; it listens on port " + others[0] + ": change the service's port, or make the app use the PORT variable"
	case len(others) > 1:
		return b + "; it listens on ports " + strings.Join(others, ", ") + ": change the service's port, or make the app use the PORT variable"
	case p.Listening != nil:
		return b + "; it listens on no port at all"
	}
	return b
}

// ended says how an app that Exited did.
func ended(c store.ServiceConfig, p runtime.Postmortem) string {
	switch {
	case p.OutOfMemory:
		return fmt.Sprintf("the app used all of its %d MB of memory and was ended", limits(c).MemoryBytes>>20)
	case p.Code == runtime.KilledCode: // hanrel's own stops are no exits of the app
		return fmt.Sprintf("the app was killed (exit code %d), probably because it used all of its %d MB of memory", p.Code, limits(c).MemoryBytes>>20)
	case p.Code == 127:
		return "command not found: the app exited with code 127"
	case p.Code == 126:
		return "the command could not be run: the app exited with code 126"
	case p.Code < 0:
		return "the app exited"
	}
	return fmt.Sprintf("the app exited with code %d", p.Code)
}

// inSeconds is d as people say it.
func inSeconds(d time.Duration) string {
	if d < 9950*time.Millisecond {
		return fmt.Sprintf("%.1f s", max(d, 100*time.Millisecond).Seconds())
	}
	return fmt.Sprintf("%.0f s", d.Seconds())
}

// lastOutput keeps the last outputLines lines written to it, at most
// outputBytes of them. b holds more: the last 32 KB at least.
type lastOutput struct{ b []byte }

func (o *lastOutput) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > 2*outputBytes {
		p = p[len(p)-2*outputBytes:]
	}
	o.b = append(o.b, p...)
	if len(o.b) > 4*outputBytes {
		o.b = append([]byte(nil), o.b[len(o.b)-2*outputBytes:]...)
	}
	return n, nil
}

// String is what is kept, whole lines where possible, ending in a newline.
func (o *lastOutput) String() string {
	b := bytes.TrimRight(o.b, "\n")
	if len(b) == 0 {
		return ""
	}
	cut := false
	if len(b) > outputBytes {
		b, cut = b[len(b)-outputBytes:], true
	}
	for i, lines := len(b)-1, 0; i >= 0; i-- {
		if b[i] == '\n' {
			if lines++; lines == outputLines {
				b, cut = b[i+1:], false
				break
			}
		}
	}
	if cut { // the first line lost its start
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return strings.ToValidUTF8(string(b), "\uFFFD") + "\n"
}
