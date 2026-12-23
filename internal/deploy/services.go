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
// deploy of it can go live from here on; deploys in flight are cancelled and
// waited for; then its routes, runs, containers and images go, in production
// and in every preview; and only then its row,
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

// finishDelete does everything of DeleteService after the mark, in production
// and in every preview. The disks go too: a service that has one is only ever
// marked with deleteDisk.
func (d *Deployer) finishDelete(ctx context.Context, svc store.Service) error {
	p, err := d.Store.ProjectByID(svc.ProjectID)
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.cancelLocked(svc.ID)
	d.mu.Unlock()
	pvs, err := d.Store.ListPreviews(p.ID)
	if err != nil {
		return err
	}
	slots := []slot{{p: p, svc: svc}}
	for _, pv := range pvs {
		slots = append(slots, slot{p: p, svc: svc, pv: pv})
	}
	var errs []error
	for _, s := range slots {
		d.stopRun(s.lockKey())
		errs = append(errs, d.deleteSlot(ctx, s))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	runs, err := d.Store.ListRuns(svc.ID, "", -1)
	if err != nil {
		return err
	}
	for _, r := range runs {
		d.removeRunLog(r.ID)
	}
	return d.Store.DeleteService(svc.ID)
}

// deleteSlot waits for the deploy in flight of a service being deleted, then
// removes what it has in one slot.
func (d *Deployer) deleteSlot(ctx context.Context, s slot) error {
	defer d.lock(s.lockKey())()
	if err := d.Store.SupersedeSlot(s.svc.ID, s.pv.ID); err != nil { // one promoted just after the mark
		return err
	}
	d.settle(s)
	deps, err := d.Store.ListServiceDeploys(s.svc.ID, s.pv.ID)
	if err != nil || len(deps) == 0 {
		return err
	}
	if errs := d.clean(ctx, s, deps, true, false); len(errs) > 0 {
		return errors.Join(errs...)
	}
	d.removeBuildLogs(deps)
	if s.pv.ID != "" && store.Public(s.svc.Type) {
		l, err := BranchLabel(s.p, s.svc, s.pv)
		if err == nil {
			err = d.Store.DropServiceRoutes(s.svc.ID, s.pv.ID, l)
		}
		if err != nil {
			return err
		}
	}
	return errors.Join(d.Runner.RemoveVolume(ctx, s.disk()), d.Runner.RemoveVolume(ctx, s.nextCache()))
}

// sweepDisks removes the disks and Next.js caches of closed previews that a failed teardown left.
// Only a preview this database knows to be closed counts: the volume of an
// unknown one may belong to another hanrel on the same daemon.
func (d *Deployer) sweepDisks(ctx context.Context) error {
	names, err := d.Runner.Volumes(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		rest, ok := strings.CutPrefix(name, diskPrefix)
		if !ok {
			rest, ok = strings.CutPrefix(name, nextCachePrefix)
		}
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
