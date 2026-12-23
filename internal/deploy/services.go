package deploy

import (
	"context"
	"errors"
	"fmt"

	"github.com/blameharry/hanrel/internal/store"
)

// ErrHasDisk means a service's disk would be deleted with it.
var ErrHasDisk = errors.New("the service has a disk, and deleting it deletes the disk's data")

// DeleteService deletes a non primary service: its row and env first, so no
// deploy of it can go live from here on, then its route, containers and
// images. A deploy in flight is cancelled and waited for. Containers a failed
// stop leaves behind are stopped by the next Restore. A service with a disk is
// refused with ErrHasDisk unless deleteDisk, which deletes the disk too.
func (d *Deployer) DeleteService(ctx context.Context, svc store.Service, deleteDisk bool) error {
	p, err := d.Store.ProjectByID(svc.ProjectID)
	if err != nil {
		return err
	}
	s := slot{p: p, svc: svc}
	if !deleteDisk {
		if has, err := d.Runner.VolumeExists(ctx, s.disk()); err != nil {
			return err
		} else if has || svc.Config.DiskPath != "" {
			return ErrHasDisk
		}
	}
	runs, err := d.Store.ListRuns(svc.ID, -1)
	if err != nil {
		return err
	}
	if err := d.Store.DeleteService(svc.ID); err != nil {
		return err
	}
	d.mu.Lock()
	if cancel := d.builds[s.trackKey()]; cancel != nil {
		cancel()
	}
	d.mu.Unlock()
	d.stopRun(svc.ID)
	for _, r := range runs {
		d.removeRunLog(r.ID)
	}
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
		if x.Status == "live" { // promoted just before the row went
			x.Status = "superseded"
		}
		if x.ContainerID != "" {
			if err := d.Runner.Stop(ctx, x.ContainerID); err != nil {
				errs = append(errs, fmt.Errorf("stop deploy %s: %w", x.ID, err))
			} else {
				x.ContainerID, x.Addr = "", ""
			}
		}
		if x.Image != "" && !removed[x.Image] {
			if err := d.Runner.RemoveImage(ctx, x.Image); err != nil {
				errs = append(errs, fmt.Errorf("remove image of %s: %w", x.ID, err))
			} else {
				removed[x.Image] = true
			}
		}
		if removed[x.Image] {
			x.Image = ""
		}
		errs = append(errs, d.Store.UpdateDeploy(x))
	}
	if deleteDisk {
		errs = append(errs, d.Runner.RemoveVolume(ctx, s.disk()))
	}
	return errors.Join(errs...)
}
