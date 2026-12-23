package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// Pause freezes container id; its memory stays. One that is paused, stopped
// or gone is left as it is.
func (r *Runtime) Pause(ctx context.Context, id string) error {
	_, err := r.cli.ContainerPause(ctx, id, client.ContainerPauseOptions{})
	if err != nil && !cerrdefs.IsConflict(err) && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("pause container: %w", err)
	}
	return nil
}

// Unpause resumes container id and reports whether it was paused.
func (r *Runtime) Unpause(ctx context.Context, id string) (bool, error) {
	res, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect container: %w", err)
	}
	if st := res.Container.State; st == nil || !st.Paused {
		return false, nil
	}
	if _, err := r.cli.ContainerUnpause(ctx, id, client.ContainerUnpauseOptions{}); err != nil {
		return false, fmt.Errorf("resume container: %w", err)
	}
	return true, nil
}

// Halt stops container id, paused or not, killing it grace after SIGTERM, and keeps it, with its log and
// filesystem, for Start. A missing one is not an error. With a grace of 0 it is
// killed at once: anything else lets a paused container run again until it ends.
func (r *Runtime) Halt(ctx context.Context, id string, grace time.Duration) error {
	if grace == 0 {
		_, err := r.cli.ContainerKill(ctx, id, client.ContainerKillOptions{Signal: "SIGKILL"})
		if err != nil && !cerrdefs.IsNotFound(err) && !cerrdefs.IsConflict(err) { // conflict: it does not run
			return fmt.Errorf("kill container: %w", err)
		}
		return nil
	}
	secs := int(grace.Seconds())
	_, err := r.cli.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &secs})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("stop container: %w", err)
	}
	return nil
}

// Start starts a stopped container again, on the host port it had. It fails
// if another process has that port now, or another container its disk.
func (r *Runtime) Start(ctx context.Context, id string) (Container, error) {
	res, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return Container{}, fmt.Errorf("inspect container: %w", err)
	}
	for _, m := range res.Container.Mounts {
		if m.Type != mount.TypeVolume || (res.Container.State != nil && res.Container.State.Running) {
			continue
		}
		if err := r.volumeFree(ctx, m.Name); err != nil {
			return Container{}, err
		}
	}
	if _, err := r.cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return Container{}, fmt.Errorf("start container: %w", err)
	}
	c, running, err := r.Inspect(ctx, id)
	if err != nil {
		return Container{}, err
	}
	if !running {
		return Container{}, errors.New("container exited as it started")
	}
	if c.Addr != "" {
		r.mu.Lock()
		r.addrs[c.Addr] = id
		r.mu.Unlock()
	}
	return c, nil
}
