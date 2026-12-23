package deploy

import (
	"context"
	"errors"

	"github.com/blameharry/hanrel/internal/store"
)

// ErrHasDisk means a service's disk would be deleted with it.
var ErrHasDisk = errors.New("the service has a disk, and deleting it deletes the disk's data")

// DeleteService deletes a non primary service, in production and in every
// preview: its row and env first, so no deploy of it can go live from here
// on, then its routes, runs, containers and images. Deploys in flight are
// cancelled and waited for. Containers a failed stop leaves behind are stopped
// by the next Restore. A service with a disk is refused with ErrHasDisk unless
// deleteDisk, which deletes the disk too; previews' disks always go.
func (d *Deployer) DeleteService(ctx context.Context, svc store.Service, deleteDisk bool) error {
	p, err := d.Store.ProjectByID(svc.ProjectID)
	if err != nil {
		return err
	}
	prod := slot{p: p, svc: svc}
	if !deleteDisk {
		if has, err := d.Runner.VolumeExists(ctx, prod.disk()); err != nil {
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
	d.cancelLocked(svc.ID)
	d.mu.Unlock()
	pvs, err := d.Store.ListPreviews(p.ID)
	if err != nil {
		return err
	}
	slots := []slot{prod}
	for _, pv := range pvs {
		slots = append(slots, slot{p: p, svc: svc, pv: pv})
	}
	var errs []error
	for _, s := range slots {
		d.stopRun(s.lockKey())
		errs = append(errs, d.deleteSlot(ctx, s, deleteDisk || s.pv.ID != ""))
	}
	for _, r := range runs {
		d.removeRunLog(r.ID)
	}
	return errors.Join(errs...)
}

// deleteSlot removes what a deleted service left in one slot.
func (d *Deployer) deleteSlot(ctx context.Context, s slot, disk bool) error {
	defer d.lock(s.lockKey())()
	if err := d.Store.SupersedeSlot(s.svc.ID, s.pv.ID); err != nil { // promoted just before the row went
		return err
	}
	d.settle(s)
	deps, err := d.Store.ListServiceDeploys(s.svc.ID, s.pv.ID)
	if err != nil || len(deps) == 0 {
		return err
	}
	errs := d.clean(ctx, s, deps, true, false)
	if disk && len(errs) == 0 {
		errs = append(errs, d.Runner.RemoveVolume(ctx, s.disk()))
	}
	return errors.Join(errs...)
}
