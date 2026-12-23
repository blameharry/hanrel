package deploy

import (
	"context"
	"errors"
	"log/slog"
	"os"

	"github.com/blameharry/hanrel/internal/store"
)

// RemoveApps removes what a project being deleted runs, in production and in
// every preview, with its hosts, images and disks, and the previews' databases.
// The project's own network stays: its databases are still on it. Call it after
// StartRemoving, which keeps everything from starting again. It can be
// repeated.
func (d *Deployer) RemoveApps(ctx context.Context, p store.Project) error {
	svcs, err := d.Store.EveryService(p.ID)
	if err != nil {
		return err
	}
	pvs, err := d.Store.ListPreviews(p.ID)
	if err != nil {
		return err
	}
	d.mu.Lock()
	for _, svc := range svcs {
		d.cancelLocked(svc.ID)
	}
	for _, pv := range pvs {
		d.cancelLocked(pv.ID)
	}
	d.mu.Unlock()
	var errs []error
	for _, svc := range svcs { // production first: it is what people see
		s := slot{p: p, svc: svc}
		d.stopRun(s.lockKey())
		errs = append(errs, d.deleteSlot(ctx, s))
	}
	for _, pv := range pvs {
		own, err := d.Store.OwnPreviewServices(pv.ID)
		errs = append(errs, err)
		for _, svc := range append(own, svcs...) {
			s := slot{p: p, svc: svc, pv: pv}
			d.stopRun(s.lockKey())
			errs = append(errs, d.deleteSlot(ctx, s))
		}
		errs = append(errs, d.TeardownPreview(ctx, pv.ID)) // its databases and network
	}
	return errors.Join(errs...)
}

// RemoveRest removes what is left once the project's databases are gone too:
// its network, the logs of its builds and runs, and whatever still answers on
// one of its hosts.
func (d *Deployer) RemoveRest(ctx context.Context, p store.Project) error {
	errs := []error{d.Runner.RemoveNetwork(ctx, Network(p))}
	deps, err := d.Store.ProjectDeploys(p.ID)
	errs = append(errs, err)
	for _, dep := range deps {
		d.removeBuildLog(dep.ID)
	}
	runs, err := d.Store.ProjectRuns(p.ID)
	errs = append(errs, err)
	for _, r := range runs {
		d.removeRunLog(r.ID)
	}
	hosts, err := d.Hosts(p)
	errs = append(errs, err)
	for _, h := range hosts {
		d.Router.Delete(h)
	}
	return errors.Join(errs...)
}

// removeBuildLog removes the logs hanrel keeps of a deploy: its build's, and the
// last output of an app that did not come up.
func (d *Deployer) removeBuildLog(deployID string) {
	for _, p := range []string{BuildLogPath(d.DataDir, deployID), RuntimeLogPath(d.DataDir, deployID)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("remove the logs of a deploy", "deploy", deployID, "err", err)
		}
	}
}

// Hosts returns every host hanrel gave p: its services' and its previews'.
func (d *Deployer) Hosts(p store.Project) ([]string, error) {
	svcs, err := d.Store.EveryService(p.ID)
	if err != nil {
		return nil, err
	}
	labels, err := d.Store.ProjectRoutes(p.ID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, svc := range svcs {
		if svc.Host != "" {
			out = append(out, svc.Host+"."+d.BaseDomain)
		}
	}
	for _, l := range labels {
		out = append(out, d.previewHost(l))
	}
	return out, nil
}
