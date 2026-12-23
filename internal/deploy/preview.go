package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// PreviewNetwork is the bridge network of a project's previews. Its "_pv"
// suffix cannot occur in a project network ("hanrel-" plus a project name,
// which has no '_'), so no project's production network (and private egress
// opt-in) is ever a preview network. Previews never get private egress: the
// opt-in names only production networks.
func PreviewNetwork(p store.Project) string { return "hanrel-" + p.Name + "_pv" }

// PreviewDeploy names one push to deploy as a preview. SHA is the pushed
// commit (the fetched HEAD must equal it); FetchRef is what to fetch, ""
// for the branch itself. NoEnv deploys with no env at all.
type PreviewDeploy struct {
	Preview       store.Preview
	SHA, FetchRef string
	NoEnv         bool
}

// slot is where a deploy goes live: its service in production (pv zero) or
// in one preview of the project.
type slot struct {
	p   store.Project
	svc store.Service
	pv  store.Preview
}

func (d *Deployer) slotOf(dep store.Deploy) (slot, error) {
	p, err := d.Store.ProjectByID(dep.ProjectID)
	if err != nil {
		return slot{}, err
	}
	svc, err := d.Store.GetService(p.ID, dep.ServiceID)
	if errors.Is(err, store.ErrNotFound) {
		return slot{}, ErrServiceDeleted
	}
	if err != nil || dep.PreviewID == "" {
		return slot{p: p, svc: svc}, err
	}
	pv, err := d.Store.GetPreview(p.TeamID, p.ID, dep.PreviewID)
	return slot{p: p, svc: svc, pv: pv}, err
}

// lockKey serializes deploys of one slot only, so the services of a project,
// in production and in each preview, build in parallel.
func (s slot) lockKey() string { return s.svc.ID + "/" + s.pv.ID }

// trackKey names the running deploy a preview's teardown (its ID) or a
// service's deletion (its ID) cancels.
func (s slot) trackKey() string {
	if s.pv.ID == "" {
		return s.svc.ID
	}
	return s.pv.ID
}

func (s slot) network() string {
	if s.pv.ID == "" {
		return Network(s.p)
	}
	return PreviewNetwork(s.p)
}

// disk is the volume of the slot's service. A preview has its own: preview
// code never sees production's data.
func (s slot) disk() string {
	if s.pv.ID == "" {
		return "hanrel-disk-" + s.svc.ID
	}
	return "hanrel-disk-" + s.svc.ID + "-" + s.pv.ID
}

// scope is the builder of dep: the team's for production, the project's
// preview builder for previews, a throwaway one per fork deploy. Never the
// team's for a preview.
func (s slot) scope(dep store.Deploy) build.Scope {
	switch {
	case s.pv.ID == "":
		return build.Scope{Kind: build.ScopeTeam, ID: s.p.TeamID}
	case s.pv.Fork:
		return build.Scope{Kind: build.ScopeFork, ID: dep.ID}
	}
	return build.Scope{Kind: build.ScopePreview, ID: s.p.ID}
}

// previewHost puts a preview label under the preview domain.
func (d *Deployer) previewHost(label string) string { return PreviewHost(label, d.PreviewDomainName()) }

// PreviewDomainName is PreviewDomain, or BaseDomain when that is unset.
func (d *Deployer) PreviewDomainName() string {
	if d.PreviewDomain != "" {
		return d.PreviewDomain
	}
	return d.BaseDomain
}

// hosts are the hosts dep serves in its slot: the production host (none for a
// service without one), or the
// preview's branch (or PR) host then dep's per-push host.
func (d *Deployer) hosts(s slot, dep store.Deploy) []string {
	if s.pv.ID == "" {
		if s.svc.Host == "" {
			return nil
		}
		return []string{s.svc.Host + "." + d.BaseDomain}
	}
	// DeployLabel only fails for a project name too long for previews, and
	// such a project never got a preview (PreparePreview derives its label).
	l, err := DeployLabel(s.p.Name, dep.ID)
	if err != nil {
		return []string{d.previewHost(s.pv.Label)}
	}
	return []string{d.previewHost(s.pv.Label), d.previewHost(l)}
}

// live is the slot's live deploy.
func (d *Deployer) live(s slot) (store.Deploy, error) {
	return d.Store.LiveSlotDeploy(s.svc.ID, s.pv.ID)
}

// PreparePreview records a building deploy for pd (env snapshot from the
// preview environment, or none when NoEnv or for a fork whose project has
// not opted in), routing nothing yet. It creates the preview, claiming its
// branch or PR host, if it does not exist; a host held by anything else
// fails with store.ErrHostTaken.
// ponytail: the primary service only; the other services of a project have no
// previews until full stack previews.
func (d *Deployer) PreparePreview(projectID string, pd PreviewDeploy) (store.Deploy, error) {
	p, err := d.Store.ProjectByID(projectID)
	if err != nil {
		return store.Deploy{}, err
	}
	if !shaRe.MatchString(pd.SHA) {
		return store.Deploy{}, fmt.Errorf("%w: preview commit: must be 40 lowercase hex chars", validate.ErrInvalid)
	}
	pv := pd.Preview
	pv.ProjectID = p.ID
	if err := validate.Ref(pv.Branch); err != nil {
		return store.Deploy{}, err
	}
	if pv.Fork && pv.PR == 0 {
		return store.Deploy{}, fmt.Errorf("%w: a fork preview needs its pull request number", validate.ErrInvalid)
	}
	if pv.PR != 0 {
		pv.Label, err = PRLabel(p.Name, pv.PR)
	} else {
		pv.Label, err = PreviewLabel(p.Name, pv.Branch)
	}
	if err != nil {
		return store.Deploy{}, err
	}
	ref := pd.FetchRef
	if ref == "" {
		ref = pv.Branch
	}
	if err := validate.Ref(ref); err != nil {
		return store.Deploy{}, err
	}
	if pv, err = d.Store.EnsurePreview(pv); err != nil {
		return store.Deploy{}, err
	}
	if pv.State != "active" { // a push to a stopped or closed preview rebuilds it
		if err := d.Store.ActivatePreview(pv.ID); err != nil {
			return store.Deploy{}, err
		}
	}
	svc, err := d.Store.PrimaryService(p.ID)
	if err != nil {
		return store.Deploy{}, err
	}
	snap := map[string][]byte{}
	if !pd.NoEnv && (!pv.Fork || p.ForkPreviewEnv) {
		if snap, err = d.Store.Env(svc.ID, store.EnvPreview); err != nil {
			return store.Deploy{}, fmt.Errorf("read env: %w", err)
		}
		if _, err := d.open(snap); err != nil {
			return store.Deploy{}, err
		}
	}
	dep, err := d.Store.CreateDeploy(store.Deploy{ProjectID: p.ID, ServiceID: svc.ID, Config: svc.Config, PreviewID: pv.ID, Ref: ref, Commit: pd.SHA, Status: "building", Env: snap})
	if err != nil {
		return store.Deploy{}, err
	}
	if err := createBuildLog(d.DataDir, dep.ID); err != nil {
		return d.fail(dep, "build log", err, nil)
	}
	return dep, nil
}

// track registers the cancel of the deploy holding the slot lock of key (a
// slot.trackKey), and returns its context and its release.
func (d *Deployer) track(ctx context.Context, key string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	d.mu.Lock()
	if d.builds == nil {
		d.builds = map[string]context.CancelFunc{}
	}
	d.builds[key] = cancel
	d.mu.Unlock()
	return ctx, func() {
		d.mu.Lock()
		delete(d.builds, key)
		d.mu.Unlock()
		cancel()
	}
}

// active fails if s's service is gone or its preview is not active now: a
// deploy never makes a stopped or closed preview live (a push activates it
// first, PreparePreview).
func (d *Deployer) active(s slot) error {
	if _, err := d.Store.GetService(s.p.ID, s.svc.ID); errors.Is(err, store.ErrNotFound) {
		return ErrServiceDeleted
	} else if err != nil {
		return err
	}
	if s.pv.ID == "" {
		return nil
	}
	pv, err := d.Store.PreviewByID(s.pv.ID)
	if err != nil {
		return err
	}
	if pv.State != "active" {
		return fmt.Errorf("preview %s", pv.State)
	}
	return nil
}

// StopPreview stops the preview's containers and drops its routes; images
// and the row stay (state "stopped"). A push makes it active again.
func (d *Deployer) StopPreview(ctx context.Context, previewID string) error {
	return d.retire(ctx, previewID, "stopped")
}

// TeardownPreview also removes its images and marks it "closed". A build in
// flight for it is cancelled, and when it finishes its result is discarded
// (no route, container stopped, image removed).
func (d *Deployer) TeardownPreview(ctx context.Context, previewID string) error {
	return d.retire(ctx, previewID, "closed")
}

// retire records the new state first (so no deploy of the preview goes live
// from here on), cancels the deploy running in its slot, then waits for the
// slot and cleans up. It blocks until that deploy has ended.
// ponytail: waits for the running deploy; a builder that ignores
// cancellation holds the caller up to BuildTimeout.
func (d *Deployer) retire(ctx context.Context, previewID, state string) error {
	pv, err := d.Store.PreviewByID(previewID)
	if err != nil {
		return err
	}
	p, err := d.Store.ProjectByID(pv.ProjectID)
	if err != nil {
		return err
	}
	svc, err := d.Store.PrimaryService(p.ID)
	if err != nil {
		return err
	}
	if err := d.Store.RetirePreview(pv.ID, state); err != nil {
		return err
	}
	if err := d.cancelRetired(pv.ID); err != nil {
		return err
	}
	defer d.lock(slot{p: p, svc: svc, pv: pv}.lockKey())()
	if pv, err = d.Store.PreviewByID(pv.ID); err != nil {
		return err
	}
	return d.shutdown(ctx, slot{p: p, svc: svc, pv: pv})
}

// cancelRetired cancels the deploy running in previewID's slot unless a push
// has made the preview active again. The state is read under d.mu, where
// deploys register: a push's deploy is created after its ActivatePreview, so
// a registered deploy seen with the preview not active predates that push.
func (d *Deployer) cancelRetired(previewID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	cancel := d.builds[previewID]
	if cancel == nil {
		return nil
	}
	pv, err := d.Store.PreviewByID(previewID)
	if err != nil {
		return err
	}
	if pv.State != "active" {
		cancel()
	}
	return nil
}

// shutdown cleans up s's preview after a state change; the caller holds the
// slot lock. A stopped or closed preview is retired in the store again (a
// deploy that passed its state check before the change has gone live by
// now), every host of it is unrouted, every container stopped and, when
// closed, every image removed. A preview a push made active again meanwhile
// keeps its live deploy and, if it has one, its branch host (routed to it);
// only the retired deploys' leftovers go.
func (d *Deployer) shutdown(ctx context.Context, s slot) error {
	revived := s.pv.State == "active"
	if !revived {
		if err := d.Store.RetirePreview(s.pv.ID, s.pv.State); err != nil {
			return err
		}
	}
	deps, err := d.Store.ListSlotDeploys(s.p.ID, s.pv.ID)
	if err != nil {
		return err
	}
	// Without a live deploy the branch host must not stay pointed at a
	// stopped container's address, which Docker can give to another one.
	keepBranch := revived && slices.ContainsFunc(deps, func(x store.Deploy) bool { return x.Status == "live" })
	var errs []error
	removed := map[string]bool{}
	for _, x := range deps {
		if x.Status == "live" { // only in a revived preview
			continue
		}
		for i, h := range d.hosts(s, x) {
			if i > 0 || !keepBranch {
				d.Router.Delete(h)
			}
		}
		changed := false
		if x.ContainerID != "" {
			if err := d.Runner.Stop(ctx, x.ContainerID); err != nil {
				errs = append(errs, fmt.Errorf("stop preview deploy %s: %w", x.ID, err))
			} else {
				x.ContainerID, x.Addr, changed = "", "", true
			}
		}
		if s.pv.State == "closed" && x.Image != "" {
			err := error(nil)
			if !removed[x.Image] {
				err = d.Runner.RemoveImage(ctx, x.Image)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("remove preview image of %s: %w", x.ID, err))
			} else {
				removed[x.Image] = true
				x.Image, changed = "", true
			}
		}
		if changed {
			if err := d.Store.UpdateDeploy(x); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if s.pv.State == "closed" && len(errs) == 0 {
		errs = append(errs, d.Runner.RemoveVolume(ctx, s.disk()))
	}
	return errors.Join(errs...)
}
