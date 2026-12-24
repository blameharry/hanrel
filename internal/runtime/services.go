package runtime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"

	"github.com/blameharry/hanrel/internal/validate"
)

// HelperImage is the image of hanrel's own one shot containers (health probes
// of unpublished services, new disks), pinned like every image hanrel names.
const HelperImage = "alpine:3.23.8@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2"

// helperImage is what helper runs; only a test changes it.
var helperImage = HelperImage

// PullHelper has HelperImage there before it is needed, when a pull would take
// the time of a deploy.
func (r *Runtime) PullHelper(ctx context.Context) error { return r.ensureImage(ctx, HelperImage) }

// Capacity returns the daemon's CPUs in thousandths and its memory in MB.
func (r *Runtime) Capacity() (cpuMillis, memoryMB int64) {
	return int64(r.info.NCPU) * 1000, r.info.MemTotal >> 20
}

// Volume is a named volume mounted read write at Path.
type Volume struct{ Name, Path string }

// volumeLabels are those of a new volume of project ("" if it has none).
func (r *Runtime) volumeLabels(project string) map[string]string {
	l := map[string]string{"hanrel": "1"}
	if r.Install != "" {
		l[InstallLabel] = r.Install
	}
	if project != "" {
		l[projectLabel] = project
	}
	return l
}

// ensureVolume creates volume name of project, with labels, if it is missing, and makes
// it writable. An existing one must carry hanrel=1.
func (r *Runtime) ensureVolume(ctx context.Context, name, project string, labels map[string]string) error {
	v, err := r.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	switch {
	case cerrdefs.IsNotFound(err):
		all := r.volumeLabels(project)
		maps.Copy(all, labels)
		if _, err := r.cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name, Labels: all}); err != nil {
			return fmt.Errorf("create volume %s: %w", name, err)
		}
	case err != nil:
		return fmt.Errorf("inspect volume %s: %w", name, err)
	case v.Volume.Labels["hanrel"] != "1":
		return fmt.Errorf("refusing to use volume %s: it lacks the label hanrel=1", name)
	}
	// Every time, not only for a new one: a crash after the create would
	// otherwise leave a disk only root can write.
	if err := r.openVolume(ctx, name); err != nil {
		return fmt.Errorf("prepare volume %s: %w", name, err)
	}
	return nil
}

// volumeFree fails if a container that runs, or that Docker may start again
// by itself, mounts volume name. Two writers corrupt a disk, so this holds on
// every path that starts one, whatever the caller believes has stopped.
func (r *Runtime) volumeFree(ctx context.Context, name string) error {
	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("volume", name)})
	if err != nil {
		return fmt.Errorf("list users of volume %s: %w", name, err)
	}
	for _, c := range res.Items {
		switch c.State {
		case container.StateCreated, container.StateExited, container.StateDead, container.StateRemoving:
		default:
			return fmt.Errorf("volume %s is in use by container %s", name, strings.TrimPrefix(strings.Join(c.Names, " "), "/"))
		}
	}
	return nil
}

const scratchLabel = "hanrel.scratch"

// scratchVolumes gives container name a fresh volume for every VOLUME its
// image declares, but the one its disk covers. Docker would make anonymous
// ones and copy the image's files into them, which fails in rootless mode
// (set xattr system.posix_acl_default: invalid argument), so the container
// would not start. These start empty, are writable by any user, and go with
// the container.
func (r *Runtime) scratchVolumes(ctx context.Context, name, image, project string, disk *Volume) ([]mount.Mount, error) {
	img, err := r.cli.ImageInspect(ctx, image)
	if err != nil {
		return nil, fmt.Errorf("inspect image: %w", err)
	}
	if img.Config == nil {
		return nil, nil
	}
	var out []mount.Mount
	for i, p := range slices.Sorted(maps.Keys(img.Config.Volumes)) {
		p = path.Clean(p)
		if disk != nil && p == disk.Path {
			continue
		}
		if err := validate.MountPath(p); err != nil {
			return nil, fmt.Errorf("the image's VOLUME %q: %w", p, err)
		}
		if disk != nil && strings.HasPrefix(p, disk.Path+"/") {
			// Docker mounts it over that part of the disk, where data would
			// silently be lost with every container.
			return nil, fmt.Errorf("the image declares the VOLUME %s inside the disk path %s; use %s as the disk path", p, disk.Path, p)
		}
		vol := fmt.Sprintf("%s-v%d", name, i)
		if err := r.removeScratch(ctx, vol); err != nil { // left by a crash
			return out, err
		}
		out = append(out, mount.Mount{Type: mount.TypeVolume, Source: vol, Target: p, VolumeOptions: &mount.VolumeOptions{NoCopy: true}})
		if err := r.ensureVolume(ctx, vol, project, map[string]string{scratchLabel: name}); err != nil {
			return out, err
		}
	}
	return out, nil
}

// dropScratch removes the scratch volumes among mounts, after their container
// name. A failure is only logged: the container is gone, which is what callers
// ask for, and the next start's sweep (Volumes) tries again.
func (r *Runtime) dropScratch(ctx context.Context, name string, mounts []mount.Mount) {
	for _, m := range mounts {
		if m.Type == mount.TypeVolume && strings.HasPrefix(m.Source, name+"-v") {
			if err := r.removeScratch(context.WithoutCancel(ctx), m.Source); err != nil {
				slog.Warn("remove scratch volume", "volume", m.Source, "err", err)
			}
		}
	}
}

// removeScratch removes a scratch volume named after one of hanrel's own
// containers. That name is the proof it is hanrel's: the label can be missing,
// since Docker makes a volume again, without it, when a container mounts one
// that was removed.
func (r *Runtime) removeScratch(ctx context.Context, name string) error {
	if _, err := r.cli.VolumeRemove(ctx, name, client.VolumeRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove volume %s: %w", name, err)
	}
	return nil
}

// scratchNameRe is the name of a scratch volume of a deploy's or a cron run's
// container. The random 96 bit ID in it is why no one else's volume matches.
var scratchNameRe = regexp.MustCompile(`^(hanrel-[a-z0-9-]+-[dr]_[0-9a-f]{24})-v[0-9]+$`)

// scratchAge is how old a scratch volume without a container must be to count as
// left over. A new one has none yet: it is made right before its container,
// maybe by a deploy running beside the sweep, and were it removed in between,
// Docker would make it again without its label and writable only by root.
const scratchAge = time.Hour

// Volumes returns the names of every volume hanrel made, and first removes the
// scratch ones whose container is gone, also those that lost their label.
func (r *Runtime) Volumes(ctx context.Context) ([]string, error) {
	res, err := r.cli.VolumeList(ctx, client.VolumeListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	var names []string
	for _, v := range res.Items {
		if ours, swept := r.sweepScratch(ctx, v, scratchAge); ours && !swept {
			names = append(names, v.Name)
		}
	}
	return names, nil
}

// sweepScratch reports whether v is hanrel's, and removes it if it is a scratch
// volume at least age old whose container does not exist.
func (r *Runtime) sweepScratch(ctx context.Context, v volume.Volume, age time.Duration) (ours, swept bool) {
	ours, owner := v.Labels["hanrel"] == "1", v.Labels[scratchLabel]
	if m := scratchNameRe.FindStringSubmatch(v.Name); m != nil && !ours {
		ours, owner = true, m[1]
	}
	made, err := time.Parse(time.RFC3339, v.CreatedAt)
	if !ours || owner == "" || err != nil || time.Since(made) < age {
		return ours, false
	}
	if _, err := r.cli.ContainerInspect(ctx, owner, client.ContainerInspectOptions{}); !cerrdefs.IsNotFound(err) {
		return true, false
	}
	if r.Spent != nil {
		if spent, err := r.Spent(owner); err != nil || !spent {
			return true, false
		}
	}
	if err := r.removeScratch(ctx, v.Name); err != nil { // Docker refuses one that is in use
		slog.Warn("remove scratch volume", "volume", v.Name, "err", err)
	}
	return true, true
}

// helper creates and starts a hardened helper container: no capabilities,
// no-new-privileges, the default seccomp profile, a read-only rootfs, small
// limits. The caller discards it.
func (r *Runtime) helper(ctx context.Context, networkMode, user string, cmd []string, mounts []mount.Mount) (string, error) {
	if err := r.ensureImage(ctx, helperImage); err != nil {
		return "", err
	}
	pids := int64(32)
	res, err := r.create(ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: helperImage, User: user, Entrypoint: cmd, Labels: map[string]string{"hanrel": "1", "hanrel.role": "helper"}},
		HostConfig: &container.HostConfig{
			LogConfig:      logLimit(),
			NetworkMode:    container.NetworkMode(networkMode),
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			ReadonlyRootfs: true,
			Mounts:         mounts,
			Runtime:        r.OCIRuntime(),
			Resources:      container.Resources{NanoCPUs: 5e8, Memory: 64 << 20, MemorySwap: 64 << 20, PidsLimit: &pids},
		},
	})
	if err != nil {
		return "", err
	}
	if _, err := r.cli.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		r.discard(ctx, res.ID)
		return "", err
	}
	return res.ID, nil
}

// openVolume makes a volume's root world writable if it is as Docker creates
// it (root's, 0755), since the image's user can be any uid and only its own
// service ever mounts the volume. The helper is root in a container without
// capabilities, and owns that directory.
func (r *Runtime) openVolume(ctx context.Context, name string) error {
	id, err := r.helper(ctx, "none", "0:0", []string{"find", "/disk", "-maxdepth", "0", "-user", "0", "-perm", "0755", "-exec", "chmod", "0777", "{}", ";"},
		[]mount.Mount{{Type: mount.TypeVolume, Source: name, Target: "/disk", VolumeOptions: &mount.VolumeOptions{NoCopy: true}}})
	if err != nil {
		return err
	}
	defer r.discard(ctx, id)
	// Not running covers a helper that ended before this call.
	wait := r.cli.ContainerWait(ctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case w := <-wait.Result:
		if w.Error != nil {
			return errors.New(w.Error.Message)
		}
		if w.StatusCode != 0 {
			return fmt.Errorf("helper exited %d", w.StatusCode)
		}
		return nil
	case err := <-wait.Error:
		return err
	}
}

// VolumeExists reports whether volume name exists.
func (r *Runtime) VolumeExists(ctx context.Context, name string) (bool, error) {
	_, err := r.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// RemoveVolume deletes volume name and its data. A missing volume is not an
// error; one without the label hanrel=1 is refused.
func (r *Runtime) RemoveVolume(ctx context.Context, name string) error {
	v, err := r.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect volume %s: %w", name, err)
	}
	if v.Volume.Labels["hanrel"] != "1" {
		return fmt.Errorf("refusing to remove volume %s: it lacks the label hanrel=1", name)
	}
	if _, err := r.cli.VolumeRemove(ctx, name, client.VolumeRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove volume %s: %w", name, err)
	}
	return nil
}

// WaitPort waits until a container that publishes no port answers on port of
// network: a TCP connection when httpPath is "", else a GET of that path
// answered under 400 (redirects are not followed), as for WaitHealthy. The probe runs in a helper container on the same network, so
// the port is never published on the host. host is what the GET asks for, never
// looked up. It fails when the timeout passes
// or the container exits or restarts.
func (r *Runtime) WaitPort(ctx context.Context, id, network string, port int, httpPath, host string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := r.checkBridge(ctx, network); err != nil {
		return fmt.Errorf("network: %w", err)
	}
	probe, err := r.helper(ctx, network, "65534:65534", []string{"sleep", strconv.Itoa(int(timeout.Seconds()) + 5)}, nil)
	if err != nil {
		return fmt.Errorf("health probe: %w", err)
	}
	defer r.discard(ctx, probe)
	status := 0 // of its last answer
	for {
		res, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err == nil {
			st, ns := res.Container.State, res.Container.NetworkSettings
			if st == nil || !st.Running || st.Restarting || res.Container.RestartCount > 0 {
				return errExited
			}
			if ns != nil && ns.Networks[network] != nil && ns.Networks[network].IPAddress.IsValid() {
				addr := ns.Networks[network].IPAddress.String()
				var ok bool
				if httpPath == "" {
					ok, err = r.exec(ctx, probe, []string{"nc", "-z", "-w", "1", addr, strconv.Itoa(port)})
				} else {
					var n int
					if n, err = r.httpStatus(ctx, probe, addr, port, httpPath, host); n != 0 {
						status, ok = n, n < 400
					}
				}
				if ok {
					return nil
				}
			}
		} else if cerrdefs.IsNotFound(err) {
			return errExited
		}
		select {
		case <-ctx.Done():
			if status != 0 {
				return &UnhealthyError{Status: status, Host: host}
			}
			if err != nil && !errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("port %d not healthy after %v: %w", port, timeout, err)
			}
			return fmt.Errorf("port %d not healthy after %v", port, timeout)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// exec runs cmd in container id and reports whether it exited 0.
func (r *Runtime) exec(ctx context.Context, id string, cmd []string) (bool, error) {
	e, err := r.cli.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: cmd})
	if err != nil {
		return false, err
	}
	if _, err := r.cli.ExecStart(ctx, e.ID, client.ExecStartOptions{Detach: true}); err != nil {
		return false, err
	}
	for {
		res, err := r.cli.ExecInspect(ctx, e.ID, client.ExecInspectOptions{})
		if err != nil {
			return false, err
		}
		if !res.Running {
			return res.ExitCode == 0, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// httpStatus sends one GET for host through nc in the probe container and returns
// the answer's status, 0 without one.
func (r *Runtime) httpStatus(ctx context.Context, probe, addr string, port int, httpPath, host string) (int, error) {
	e, err := r.cli.ExecCreate(ctx, probe, client.ExecCreateOptions{Cmd: []string{"nc", "-w", "2", addr, strconv.Itoa(port)}, AttachStdin: true, AttachStdout: true})
	if err != nil {
		return 0, err
	}
	conn, err := r.cli.ExecAttach(ctx, e.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	_ = conn.Conn.SetDeadline(time.Now().Add(3 * time.Second)) // nc gives up after 2 s; this bounds a stuck daemon
	if _, err := fmt.Fprintf(conn.Conn, "GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: hanrel-health\r\nConnection: close\r\n\r\n", httpPath, host); err != nil {
		return 0, err
	}
	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }() // ends the copy below
	go func() {
		_, err := stdcopy.StdCopy(pw, io.Discard, conn.Reader)
		_ = pw.CloseWithError(err)
	}()
	return statusOf(pr), nil
}

// maxStatusLine is all of a health answer that is ever read into memory.
const maxStatusLine = 1 << 10

// statusOf returns the status of the HTTP/1 answer r starts with, 0 if it is
// none or an interim one (under 200). The
// answer comes from user code, so nothing past that line is read: headers and
// body could be endless.
func statusOf(r io.Reader) int {
	line, err := bufio.NewReaderSize(io.LimitReader(r, maxStatusLine), maxStatusLine).ReadString('\n')
	if err != nil {
		return 0 // nothing listens yet, it is not HTTP, or the line is too long
	}
	version, rest, _ := strings.Cut(line, " ")
	code, _, _ := strings.Cut(strings.TrimSpace(rest), " ")
	n, err := strconv.Atoi(code)
	if err != nil || !strings.HasPrefix(version, "HTTP/1.") || len(code) != 3 || n < 200 {
		return 0
	}
	return n
}

// WaitUp succeeds once container id has run for d without exiting or
// restarting: the health check of a container that listens on nothing.
func (r *Runtime) WaitUp(ctx context.Context, id string, d time.Duration) error {
	for end := time.Now().Add(d); ; {
		res, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			return fmt.Errorf("inspect container: %w", err)
		}
		if st := res.Container.State; st == nil || !st.Running || st.Restarting || res.Container.RestartCount > 0 {
			return fmt.Errorf("container exited within %v of starting", d)
		}
		if time.Now().After(end) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// RunJob runs s to completion as a hardened user container that is never
// restarted, copies its output to log and returns its exit code. The
// container is removed on every path. When ctx ends it gets SIGTERM and
// s.StopGrace (10 s by default), then ctx's error is returned.
func (r *Runtime) RunJob(ctx context.Context, s RunSpec, log io.Writer) (exit int, err error) {
	if s.Port != 0 {
		return 0, errors.New("a job publishes no port")
	}
	cfg, hc, nc, err := r.userContainer(ctx, s)
	if err != nil {
		return 0, err
	}
	defer r.dropScratch(ctx, s.Name, hc.Mounts) // runs after the discard below
	hc.RestartPolicy = container.RestartPolicy{Name: container.RestartPolicyDisabled}
	res, err := r.create(ctx, client.ContainerCreateOptions{Name: s.Name, Config: cfg, HostConfig: hc, NetworkingConfig: nc})
	if err != nil {
		return 0, fmt.Errorf("create container: %w", err)
	}
	defer r.discard(ctx, res.ID)
	// The wait and the log copy outlive ctx, so the output and exit of a job
	// that stops in its grace are still read; discard ends both.
	bg, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	wait := r.cli.ContainerWait(bg, res.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNextExit})
	if _, err := r.cli.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		return 0, startError(err)
	}
	copied := make(chan error, 1)
	go func() { copied <- r.Logs(bg, res.ID, true, log) }()
	stopped := false
	for {
		select {
		case w := <-wait.Result:
			select { // the last lines
			case err = <-copied:
			case <-time.After(5 * time.Second):
				cancel()
				<-copied // log is the caller's again once this returns
			}
			switch {
			case stopped:
				return int(w.StatusCode), ctx.Err()
			case w.Error != nil:
				return 0, errors.New(w.Error.Message)
			case err != nil:
				return int(w.StatusCode), fmt.Errorf("job log: %w", err)
			}
			return int(w.StatusCode), nil
		case err := <-wait.Error:
			cancel()
			<-copied
			return 0, fmt.Errorf("wait for job: %w", err)
		case <-doneUnless(ctx, stopped):
			stopped = true
			if _, err := r.cli.ContainerStop(bg, res.ID, client.ContainerStopOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
				cancel()
				<-copied
				return 0, errors.Join(ctx.Err(), fmt.Errorf("stop job: %w", err))
			}
		}
	}
}

// doneUnless is ctx's Done, or nil (never ready) once stopped.
func doneUnless(ctx context.Context, stopped bool) <-chan struct{} {
	if stopped {
		return nil
	}
	return ctx.Done()
}
