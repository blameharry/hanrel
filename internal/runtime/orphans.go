package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

const (
	// InstallLabel names the hanrel a container or volume belongs to.
	InstallLabel = "hanrel.install"
	projectLabel = "hanrel.project"
)

// evictGrace is how many seconds an evicted app gets after SIGTERM.
const evictGrace = 10

// Found is a container with the label hanrel=1, running or not.
type Found struct {
	ID, Name string
	State    string // Docker's: running, paused, restarting, created, exited, removing or dead
	Labels   map[string]string
	Networks []string
	Volumes  []string
}

// Up reports whether it runs, or will without anybody's help: Docker restarts
// a container that crashes. A paused one is up.
func (f Found) Up() bool {
	switch container.ContainerState(f.State) {
	case container.StateRunning, container.StatePaused, container.StateRestarting:
		return true
	}
	return false
}

// Containers returns every container hanrel made, of any hanrel on the daemon.
func (r *Runtime) Containers(ctx context.Context) ([]Found, error) {
	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "hanrel=1")})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	out := make([]Found, 0, len(res.Items))
	for _, c := range res.Items {
		f := Found{ID: c.ID, State: string(c.State), Labels: c.Labels}
		if len(c.Names) > 0 {
			f.Name = strings.TrimPrefix(c.Names[0], "/")
		}
		if c.NetworkSettings != nil {
			for n := range c.NetworkSettings.Networks {
				f.Networks = append(f.Networks, n)
			}
		}
		for _, m := range c.Mounts {
			if m.Type == mount.TypeVolume {
				f.Volumes = append(f.Volumes, m.Name)
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// Evict stops and removes a container like Stop, but keeps every volume it
// has, scratch ones too. It is off its networks first, so nothing finds it
// under a service's name while it stops, nor if it cannot be removed.
func (r *Runtime) Evict(ctx context.Context, f Found) error {
	var errs []error
	for _, n := range f.Networks {
		errs = append(errs, r.DisconnectNetwork(ctx, f.ID, n))
	}
	if err := r.stop(ctx, f.ID, false); err != nil {
		return errors.Join(append(errs, err)...)
	}
	return nil // gone, and so off its networks
}
