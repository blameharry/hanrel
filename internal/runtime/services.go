package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// HelperImage is the image of hanrel's own one shot containers (health probes
// of unpublished services, new disks), pinned like every image hanrel names.
const HelperImage = "alpine:3.23.8@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2"

// Volume is a named volume mounted read write at Path.
type Volume struct{ Name, Path string }

// ensureVolume creates volume name if it is missing. An existing one must
// carry hanrel=1. A new one is made world writable, since the image's user
// (any uid) must be able to write it and only its own service ever mounts it.
func (r *Runtime) ensureVolume(ctx context.Context, name string) error {
	v, err := r.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if err == nil {
		if v.Volume.Labels["hanrel"] != "1" {
			return fmt.Errorf("refusing to use volume %s: it lacks the label hanrel=1", name)
		}
		return nil
	}
	if !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("inspect volume %s: %w", name, err)
	}
	if _, err := r.cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name, Labels: map[string]string{"hanrel": "1"}}); err != nil {
		return fmt.Errorf("create volume %s: %w", name, err)
	}
	// ponytail: a crash right here leaves a volume only root can write; the
	// app then fails with a permission error until the service is recreated.
	if err := r.openVolume(ctx, name); err != nil {
		_, _ = r.cli.VolumeRemove(context.WithoutCancel(ctx), name, client.VolumeRemoveOptions{Force: true}) // new and empty: the next try starts over
		return fmt.Errorf("prepare volume %s: %w", name, err)
	}
	return nil
}

// helper creates and starts a hardened helper container: no capabilities,
// no-new-privileges, the default seccomp profile, a read-only rootfs, small
// limits. The caller discards it.
func (r *Runtime) helper(ctx context.Context, networkMode, user string, cmd []string, mounts []mount.Mount) (string, error) {
	if err := r.ensureImage(ctx, HelperImage); err != nil {
		return "", err
	}
	pids := int64(32)
	res, err := r.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: HelperImage, User: user, Entrypoint: cmd, Labels: map[string]string{"hanrel": "1", "hanrel.role": "once"}},
		HostConfig: &container.HostConfig{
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

// openVolume makes the root of a new volume world writable. The helper is
// root in a container without capabilities, and owns the new directory.
func (r *Runtime) openVolume(ctx context.Context, name string) error {
	id, err := r.helper(ctx, "none", "0:0", []string{"chmod", "0777", "/disk"},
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
			return fmt.Errorf("chmod exited %d", w.StatusCode)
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
// network: a TCP connection when httpPath is "", else a successful GET of
// that path. The probe runs in a helper container on the same network, so
// the port is never published on the host. It fails when the timeout passes
// or the container exits or restarts.
func (r *Runtime) WaitPort(ctx context.Context, id, network string, port int, httpPath string, timeout time.Duration) error {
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
	for {
		res, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err == nil {
			st, ns := res.Container.State, res.Container.NetworkSettings
			if st == nil || !st.Running || st.Restarting || res.Container.RestartCount > 0 {
				return errors.New("container exited before becoming healthy")
			}
			if ns != nil && ns.Networks[network] != nil && ns.Networks[network].IPAddress.IsValid() {
				addr := ns.Networks[network].IPAddress.String()
				cmd := []string{"nc", "-z", "-w", "1", addr, strconv.Itoa(port)}
				if httpPath != "" {
					cmd = []string{"wget", "-q", "-T", "1", "-O", "/dev/null", "http://" + net.JoinHostPort(addr, strconv.Itoa(port)) + httpPath}
				}
				var ok bool
				if ok, err = r.exec(ctx, probe, cmd); ok {
					return nil
				}
			}
		} else if cerrdefs.IsNotFound(err) {
			return errors.New("container exited before becoming healthy")
		}
		select {
		case <-ctx.Done():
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
	hc.RestartPolicy = container.RestartPolicy{Name: container.RestartPolicyDisabled}
	res, err := r.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: s.Name, Config: cfg, HostConfig: hc, NetworkingConfig: nc})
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
		return 0, fmt.Errorf("start container: %w", err)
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
