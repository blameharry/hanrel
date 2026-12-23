package deploy

import (
	"context"
	"errors"
	"fmt"

	"github.com/blameharry/hanrel/internal/store"
)

// DeleteService deletes a non primary service. It is marked first, so no
// deploy of it can go live from here on; a deploy in flight is cancelled and
// waited for; then its route, containers and images go; and only then its row,
// which frees its name and host for others. If a step fails the row stays
// marked and the next Restore finishes the job.
func (d *Deployer) DeleteService(ctx context.Context, svc store.Service) error {
	if err := d.Store.MarkServiceDeleting(svc.ID); err != nil {
		return err
	}
	return d.finishDelete(ctx, svc)
}

// finishDelete does everything of DeleteService after the mark.
func (d *Deployer) finishDelete(ctx context.Context, svc store.Service) error {
	p, err := d.Store.ProjectByID(svc.ProjectID)
	if err != nil {
		return err
	}
	s := slot{p: p, svc: svc}
	d.mu.Lock()
	if cancel := d.builds[s.trackKey()]; cancel != nil {
		cancel()
	}
	d.mu.Unlock()
	defer d.lock(s.lockKey())()
	deps, err := d.Store.ListServiceDeploys(svc.ID, "")
	if err != nil {
		return err
	}
	for _, h := range d.hosts(s, store.Deploy{}) {
		d.Router.Delete(h)
	}
	var errs []error
	removed := map[string]bool{}
	for _, x := range deps {
		// Rows with neither a container nor an image are not written: a queued
		// deploy may be recording its own end right now.
		changed := false
		if x.ContainerID != "" {
			if err := d.Runner.Stop(ctx, x.ContainerID); err != nil {
				errs = append(errs, fmt.Errorf("stop deploy %s: %w", x.ID, err))
			} else {
				x.ContainerID, x.Addr, changed = "", "", true
			}
		}
		if x.Image != "" {
			err := error(nil)
			if !removed[x.Image] {
				err = d.Runner.RemoveImage(ctx, x.Image)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("remove image of %s: %w", x.ID, err))
			} else {
				removed[x.Image] = true
				x.Image, changed = "", true
			}
		}
		if changed {
			errs = append(errs, d.Store.UpdateDeploy(x))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return d.Store.DeleteService(svc.ID)
}

// resumeDeletes finishes the deletions a crash or an error cut off.
func (d *Deployer) resumeDeletes(ctx context.Context) error {
	svcs, err := d.Store.DeletingServices()
	if err != nil {
		return err
	}
	var errs []error
	for _, svc := range svcs {
		if err := d.finishDelete(ctx, svc); err != nil {
			errs = append(errs, fmt.Errorf("finish deleting service %s: %w", svc.ID, err))
		}
	}
	return errors.Join(errs...)
}
