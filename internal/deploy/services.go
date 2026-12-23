package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/blameharry/hanrel/internal/store"
)

// ErrHasDisk means a service's disk would be deleted with it.
var ErrHasDisk = errors.New("the service has a disk, and deleting it deletes the disk's data")

// DeleteService deletes a non primary service. It is marked first, so no
// deploy of it can go live from here on; a deploy in flight is cancelled and
// waited for; then its route, containers and images go; and only then its row,
// which frees its name and host for others. If a step fails the row stays
// marked and the next Restore finishes the job. A service with a disk is
// refused with ErrHasDisk unless deleteDisk, which deletes the disk too.
func (d *Deployer) DeleteService(ctx context.Context, svc store.Service, deleteDisk bool) error {
	if !deleteDisk {
		if has, err := d.Runner.VolumeExists(ctx, slot{svc: svc}.disk()); err != nil {
			return err
		} else if has || svc.Config.DiskPath != "" {
			return ErrHasDisk
		}
	}
	if err := d.Store.MarkServiceDeleting(svc.ID); err != nil {
		return err
	}
	return d.finishDelete(ctx, svc)
}

// finishDelete does everything of DeleteService after the mark. The disk goes
// too: a service that has one is only ever marked with deleteDisk.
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
	d.stopRun(svc.ID)
	runs, err := d.Store.ListRuns(svc.ID, -1)
	if err != nil {
		return err
	}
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
	if err := d.Runner.RemoveVolume(ctx, s.disk()); err != nil {
		return err
	}
	return d.Store.DeleteService(svc.ID)
}

// sweepDisks removes the disks of closed previews that a failed teardown left.
// Only a preview this database knows to be closed counts: the volume of an
// unknown one may belong to another hanrel on the same daemon.
func (d *Deployer) sweepDisks(ctx context.Context) error {
	names, err := d.Runner.Volumes(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		rest, ok := strings.CutPrefix(name, "hanrel-disk-")
		_, previewID, inPreview := strings.Cut(rest, "-")
		if !ok || !inPreview {
			continue
		}
		pv, err := d.Store.PreviewByID(previewID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && pv.State != "closed") {
			continue
		}
		if err == nil {
			err = d.Runner.RemoveVolume(ctx, name)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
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
