package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// PreviewNetwork is the bridge network of one preview, so its services find
// each other by name and never another preview's. Its "_pv" cannot occur in a
// project network ("hanrel-" plus a project name, which has no '_'), so no
// project's production network (and private egress opt-in) is ever a preview
// network. Previews never get private egress: the opt-in names only
// production networks.
func PreviewNetwork(p store.Project, pv store.Preview) string {
	return "hanrel-" + p.Name + "_" + pv.ID // pv.ID is pv_<hex>
}

// PreviewDeploy names one push to deploy as a preview. SHA is the pushed
// commit (the fetched HEAD must equal it); FetchRef is what to fetch, ""
// for the branch itself. NoEnv deploys with no env at all.
type PreviewDeploy struct {
	Preview       store.Preview
	SHA, FetchRef string
	NoEnv         bool
	// Upload deploys a directory someone uploaded, in place of a commit: SHA,
	// FetchRef and Preview.Branch are not used then.
	Upload *Upload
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
	svc, err := d.Store.DeployService(dep)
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
func (s slot) lockKey() string { return runKey(s.svc.ID, s.pv.ID) }

func (s slot) network() string {
	if s.pv.ID == "" {
		return Network(s.p)
	}
	return PreviewNetwork(s.p, s.pv)
}

// disk is the volume of the slot's service. A preview has its own: preview
// code never sees production's data.
func (s slot) disk() string {
	if s.pv.ID == "" {
		return diskPrefix + s.svc.ID
	}
	return diskPrefix + s.svc.ID + "-" + s.pv.ID
}

// scope is the builder of dep: the team's for production, the project's
// preview builder for previews, a throwaway one per push of a fork. Never the
// team's for a preview.
func (s slot) scope(dep store.Deploy) build.Scope {
	switch {
	case s.pv.ID == "":
		return build.Scope{Kind: build.ScopeTeam, ID: s.p.TeamID}
	case s.pv.Fork:
		// One builder per push: its services build the same approved commit, so
		// they share nothing they could not see anyway, and ten services do not
		// take ten builders' CPU and memory.
		return build.Scope{Kind: build.ScopeFork, ID: s.pv.ID + "_" + dep.Commit[:12]}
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

// hosts are the hosts dep serves in its slot, none for a service that is not
// public: the production host, or the
// preview's branch (or PR) host then dep's per-push host.
func (d *Deployer) hosts(s slot, dep store.Deploy) []string {
	if !store.Public(s.svc.Type) {
		return nil
	}
	if s.pv.ID == "" {
		return []string{s.svc.Host + "." + d.BaseDomain}
	}
	// The labels only fail for a name too long for previews, and such a
	// service never got a preview (PreparePreview derives them first).
	branch, err := BranchLabel(s.p, s.svc, s.pv)
	if err != nil {
		return nil
	}
	l, err := DeployLabel(ServiceLabel(s.p, s.svc), dep.ID)
	if err != nil {
		return []string{d.previewHost(branch)}
	}
	return []string{d.previewHost(branch), d.previewHost(l)}
}

// live is the slot's live deploy.
func (d *Deployer) live(s slot) (store.Deploy, error) {
	return d.Store.LiveSlotDeploy(s.svc.ID, s.pv.ID)
}

// inPreview reports whether svc runs in previews: everything but cron, which
// does only when it asks to.
func inPreview(svc store.Service) bool { return svc.Type != store.TypeCron || svc.Config.Previews }

// PreparePreview records a building deploy for pd of every service that runs
// in previews (env snapshots from the preview environment, or none when NoEnv
// or for a fork whose project has not opted in), routing nothing yet. It
// creates the preview, claiming the branch or PR host of each public service,
// if it does not exist; a host held by anything else fails with
// store.ErrHostTaken. The commit's hanrel.yaml, if any, says what to run; one
// that cannot be used yields one failed deploy. Pass every deploy to Execute,
// then call SettlePreview.
func (d *Deployer) PreparePreview(ctx context.Context, projectID string, pd PreviewDeploy) ([]store.Deploy, error) {
	p, err := d.Store.ProjectByID(projectID)
	if err != nil {
		return nil, err
	}
	dir := ""
	if pd.Upload != nil {
		dir, pd.SHA, pd.FetchRef = pd.Upload.Dir, "", ""
		pd.Preview = store.Preview{Branch: pd.Upload.Branch()}
	} else if !shaRe.MatchString(pd.SHA) {
		return nil, fmt.Errorf("%w: preview commit: must be 40 lowercase hex chars", validate.ErrInvalid)
	}
	pv := pd.Preview
	pv.ProjectID = p.ID
	if err := validate.Ref(pv.Branch); err != nil {
		return nil, err
	}
	if pv.Fork && pv.PR == 0 {
		return nil, fmt.Errorf("%w: a fork preview needs its pull request number", validate.ErrInvalid)
	}
	if pv.PR != 0 {
		pv.Label, err = PRLabel(p.Name, pv.PR)
	} else {
		pv.Label, err = PreviewLabel(p.Name, pv.Branch)
	}
	if err != nil {
		return nil, err
	}
	ref := pd.FetchRef
	if ref == "" {
		ref = pv.Branch
	}
	if pd.Upload != nil {
		ref = pd.Upload.ref()
	} else if err := validate.Ref(ref); err != nil {
		return nil, err
	}
	if pv, err = d.Store.EnsurePreview(pv); err != nil {
		return nil, err
	}
	if pv.State != "active" { // a push to a stopped or closed preview rebuilds it
		if err := d.Store.ActivatePreview(pv.ID); err != nil {
			return nil, err
		}
	}
	if pd.Upload != nil { // it counts as a push, for what stops old previews
		pv.LastPushAt = time.Now()
		if err := d.Store.UpdatePreview(pv); err != nil {
			return nil, err
		}
	}
	svcs, extra, refused, err := d.previewServices(ctx, p, pv, ref, pd.FetchRef, pd.SHA, dir)
	if err != nil || refused != nil {
		return refused, err
	}
	svcs = slices.DeleteFunc(svcs, func(svc store.Service) bool { return !inPreview(svc) })
	for _, svc := range svcs {
		if svc.Primary || !store.Public(svc.Type) {
			continue // the primary's host came with the preview
		}
		l, err := BranchLabel(p, svc, pv)
		if err == nil {
			err = d.Store.ClaimRoute(store.Route{Host: l, ProjectID: p.ID, PreviewID: pv.ID})
		}
		if err != nil {
			return d.refused(svc, pv.ID, ref, pd.SHA, fmt.Errorf("service %s: %w", svc.Name, err)) // for the check run
		}
	}
	var deps []store.Deploy
	for _, svc := range svcs {
		dep, err := d.preparePreviewService(p, svc, svcs, pv, ref, pd, extra[svc.ID])
		if err != nil {
			for _, x := range deps {
				_, _ = d.fail(x, "deploy", errors.New("another service of this preview could not be prepared"), nil)
			}
			err = fmt.Errorf("service %s: %w", svc.Name, err)
			if errors.Is(err, errNoAddress) {
				return d.refused(svc, pv.ID, ref, pd.SHA, err) // for the check run
			}
			return nil, err
		}
		d.setUpload(dep.ID, dir)
		deps = append(deps, dep)
	}
	return deps, nil
}

// preparePreviewService records svc's deploy. Its env is what the API set for
// previews plus extra, what the commit's hanrel.yaml says; nil without one. svcs
// are all the services of the preview.
func (d *Deployer) preparePreviewService(p store.Project, svc store.Service, svcs []store.Service, pv store.Preview, ref string, pd PreviewDeploy, extra *previewExtra) (store.Deploy, error) {
	snap, plain, notes := map[string][]byte{}, []string(nil), ""
	s := slot{p: p, svc: svc, pv: pv}
	addresses, err := d.previewAddressLinks(svc, svcs, extra)
	if err != nil {
		return store.Deploy{}, err
	}
	if !pd.NoEnv && (!pv.Fork || p.ForkPreviewEnv) {
		var err error
		var values map[string][]byte
		if extra != nil {
			values = extra.values
		} else if values, err = d.Store.BlueprintEnv(svc.ID, store.EnvPreview); err != nil { // no file at this commit, so production's applies
			return store.Deploy{}, fmt.Errorf("read env: %w", err)
		}
		if snap, err = d.Store.OwnEnv(svc.ID, store.EnvPreview); err != nil {
			return store.Deploy{}, fmt.Errorf("read env: %w", err)
		}
		if extra != nil {
			// A value made up for production's file gives way to a link this
			// commit's has under that key.
			made, err := d.Store.GeneratedEnv(svc.ID, store.EnvPreview)
			if err != nil {
				return store.Deploy{}, fmt.Errorf("read env: %w", err)
			}
			maps.DeleteFunc(snap, func(k string, _ []byte) bool { return made[k] != nil && extra.linked(k) })
		}
		for _, l := range addresses {
			if _, ok := snap[l.key]; ok {
				notes += "hanrel: " + l.key + " has a value set by hand for previews, which wins over the address of service " + l.target.Name + "\n"
			}
		}
		if extra != nil {
			for _, k := range extra.generate {
				if _, ok := snap[k]; !ok {
					if snap[k], err = secrets.Seal(d.Key, []byte(d.previewSecret(pv.ID, svc.Name, k))); err != nil {
						return store.Deploy{}, err
					}
				}
			}
		}
		maps.Copy(snap, values)
		plain = slices.Sorted(maps.Keys(values))
		links, err := d.Store.ServiceLinks(svc.ID)
		if err != nil {
			return store.Deploy{}, fmt.Errorf("read database links: %w", err)
		}
		if extra != nil { // this commit's file says it instead of production's
			links = slices.DeleteFunc(links, func(l store.Link) bool {
				return l.Managed || slices.ContainsFunc(extra.links, func(x store.Link) bool { return x.Key == l.Key })
			})
			links = append(links, extra.links...)
		}
		known, err := d.addAddresses(s, addresses, snap)
		if err != nil {
			return store.Deploy{}, err
		}
		public, err := d.addPreviewLinks(s, links, "", snap)
		if err != nil {
			return store.Deploy{}, err
		}
		plain = slices.Concat(plain, known, public)
		if _, err := d.open(snap); err != nil {
			return store.Deploy{}, err
		}
	} else if !pd.NoEnv {
		// A fork without the preview env still gets its preview's own addresses,
		// which are public, and a Redis: a container of the
		// preview's own, that holds nothing and reaches nothing of the project.
		known, err := d.addAddresses(s, addresses, snap)
		if err != nil {
			return store.Deploy{}, err
		}
		links, err := d.Store.ServiceLinks(svc.ID)
		if err != nil {
			return store.Deploy{}, fmt.Errorf("read database links: %w", err)
		}
		if plain, err = d.addPreviewLinks(s, links, store.Redis, snap); err != nil {
			return store.Deploy{}, err
		}
		plain = append(plain, known...)
	}
	dep, err := d.Store.CreateDeploy(store.Deploy{ProjectID: p.ID, ServiceID: svc.ID, Config: svc.Config, PreviewID: pv.ID, Ref: ref, Commit: pd.SHA, Status: "building", Env: snap, PlainEnv: plain})
	if err != nil {
		return store.Deploy{}, err
	}
	if err := createBuildLog(d.DataDir, dep.ID); err != nil {
		return d.fail(dep, "build log", err, nil)
	}
	if extra != nil {
		notes += extra.note
	}
	if notes != "" {
		if err := appendLog(BuildLogPath(d.DataDir, dep.ID), notes); err != nil {
			return d.fail(dep, "build log", err, nil)
		}
	}
	return dep, nil
}

// SettlePreview stops the services of deps' preview that deps (one push's
// deploys, all executed) no longer includes. A push with a failure leaves
// everything as it is.
func (d *Deployer) SettlePreview(ctx context.Context, deps []store.Deploy) error {
	if len(deps) == 0 || slices.ContainsFunc(deps, func(x store.Deploy) bool { return x.Status != "live" }) {
		return nil
	}
	all, err := d.Store.ListSlotDeploys(deps[0].ProjectID, deps[0].PreviewID)
	if err != nil {
		return err
	}
	kept := map[string]bool{} // branch hosts deps serve
	for _, y := range deps {
		s, err := d.slotOf(y)
		if err != nil {
			return err
		}
		if hs := d.hosts(s, y); len(hs) > 0 {
			kept[hs[0]] = true
		}
	}
	var errs []error
	for _, x := range all {
		if x.Status != "live" || slices.ContainsFunc(deps, func(y store.Deploy) bool { return y.ServiceID == x.ServiceID }) {
			continue
		}
		errs = append(errs, func() error {
			s, err := d.slotOf(x)
			if err != nil {
				return err
			}
			defer d.lock(s.lockKey())()
			if err := d.Store.SupersedeSlot(s.svc.ID, s.pv.ID); err != nil {
				return err
			}
			d.stopRun(s.lockKey())
			old, err := d.Store.ListServiceDeploys(s.svc.ID, s.pv.ID)
			if err != nil {
				return err
			}
			hs := d.hosts(s, x)
			return errors.Join(d.clean(ctx, s, old, false, len(hs) > 0 && kept[hs[0]])...)
		}())
	}
	return errors.Join(errs...)
}

// track registers the cancel of the deploy holding s's lock under its service
// and its preview, and returns its context and its release.
func (d *Deployer) track(ctx context.Context, s slot) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	keys := []string{s.svc.ID}
	if s.pv.ID != "" {
		keys = append(keys, s.pv.ID)
	}
	d.mu.Lock()
	if d.builds == nil {
		d.builds = map[string]map[*context.CancelFunc]bool{}
	}
	for _, k := range keys {
		if d.builds[k] == nil {
			d.builds[k] = map[*context.CancelFunc]bool{}
		}
		d.builds[k][&cancel] = true
	}
	d.mu.Unlock()
	return ctx, func() {
		d.mu.Lock()
		for _, k := range keys {
			delete(d.builds[k], &cancel)
			if len(d.builds[k]) == 0 {
				delete(d.builds, k)
			}
		}
		d.mu.Unlock()
		cancel()
	}
}

// cancelLocked cancels every deploy running under key. d.mu must be held.
func (d *Deployer) cancelLocked(key string) {
	for c := range d.builds[key] {
		(*c)()
	}
}

// active fails if s's service is gone or its preview is not active now: a
// deploy never makes a stopped or closed preview live (a push activates it
// first, PreparePreview).
func (d *Deployer) active(s slot) error {
	if _, err := d.Store.DeployService(store.Deploy{ProjectID: s.p.ID, ServiceID: s.svc.ID, PreviewID: s.pv.ID}); errors.Is(err, store.ErrNotFound) {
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
// from here on), cancels the deploys running in it, then waits for each
// service's slot and cleans it up. It blocks until those deploys have ended.
// ponytail: waits for the running deploys; a builder that ignores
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
	if err := d.Store.RetirePreview(pv.ID, state); err != nil {
		return err
	}
	if err := d.cancelRetired(pv.ID); err != nil {
		return err
	}
	svcs, err := d.Store.ListServices(p.ID)
	if err != nil {
		return err
	}
	own, err := d.Store.OwnPreviewServices(pv.ID)
	if err != nil {
		return err
	}
	var errs []error
	for _, svc := range append(svcs, own...) { // DeleteService cleaned up those that are gone
		errs = append(errs, func() error {
			s := slot{p: p, svc: svc, pv: pv}
			defer d.lock(s.lockKey())()
			return d.shutdown(ctx, s, true)
		}())
	}
	if state == "closed" && errors.Join(errs...) == nil {
		for _, svc := range own {
			errs = append(errs, d.dropOwn(p, svc, pv))
		}
	}
	errs = append(errs, d.retireData(ctx, p, pv.ID))
	return errors.Join(errs...)
}

// dropOwn forgets a service only pv had, once nothing of it is left, and frees
// its preview hosts: its label is no service's of the project, so another
// project may take it. A push that revived pv keeps it.
func (d *Deployer) dropOwn(p store.Project, svc store.Service, pv store.Preview) error {
	defer d.lock(slot{p: p, svc: svc, pv: pv}.lockKey())()
	now, err := d.Store.PreviewByID(pv.ID)
	if err != nil || now.State != "closed" {
		return err
	}
	if store.Public(svc.Type) && !svc.Primary {
		l, err := BranchLabel(p, svc, pv)
		if err != nil {
			return err
		}
		if err := d.Store.DropServiceRoutes(svc.ID, pv.ID, l); err != nil {
			return err
		}
	}
	runs, err := d.Store.ListRuns(svc.ID, "", -1)
	if err != nil {
		return err
	}
	for _, r := range runs {
		d.removeRunLog(r.ID)
	}
	return d.Store.DropPreviewService(svc.ID)
}

// cancelRetired cancels the deploys running in previewID unless a push
// has made the preview active again. The state is read under d.mu, where
// deploys register: a push's deploy is created after its ActivatePreview, so
// a registered deploy seen with the preview not active predates that push.
func (d *Deployer) cancelRetired(previewID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.builds[previewID]) == 0 {
		return nil
	}
	pv, err := d.Store.PreviewByID(previewID)
	if err != nil {
		return err
	}
	if pv.State != "active" {
		d.cancelLocked(previewID)
	}
	return nil
}

// shutdown cleans up s, one service of a preview, after a state change; the
// caller holds the slot lock. What went live in a stopped or closed preview
// since it was retired (a deploy that passed its state check before the
// change) is retired as well, the service's hosts are unrouted, its cron run and
// containers stopped and, when closed, its images and disk removed. A preview
// a push made active again meanwhile keeps its live deploy and, if it has
// one, its branch host (routed to it); only the retired deploys' leftovers go.
// disks is whether a closed preview's disk goes: only when this process was told
// to close it, never because its row says so at a start.
func (d *Deployer) shutdown(ctx context.Context, s slot, disks bool) error {
	// The state now, whatever s says: a push may have revived the preview.
	state, err := d.Store.SettleRetired(s.pv.ID)
	if err != nil {
		return err
	}
	revived := state == "active"
	d.settle(s)
	deps, err := d.Store.ListServiceDeploys(s.svc.ID, s.pv.ID)
	if err != nil {
		return err
	}
	// Without a live deploy the branch host must not stay pointed at a
	// stopped container's address, which Docker can give to another one.
	live := slices.ContainsFunc(deps, func(x store.Deploy) bool { return x.Status == "live" })
	if !live {
		d.stopRun(s.lockKey())
	}
	closed := state == "closed"
	// Only a push brings a stopped preview back, and it builds, so its images go
	// too: ten stopped previews would hold thirty.
	errs := d.clean(ctx, s, deps, !revived, live)
	if closed && disks {
		d.removeBuildLogs(deps)
	}
	if closed && disks && len(errs) == 0 {
		errs = append(errs, d.Runner.RemoveVolume(ctx, s.disk()), d.Runner.RemoveVolume(ctx, s.nextCache()))
	}
	if !revived {
		// ponytail: a push reviving the preview right now can find its network
		// gone at container start; that build fails and the next push works.
		errs = append(errs, d.Runner.RemoveNetwork(ctx, s.network()))
	}
	return errors.Join(errs...)
}

// clean unroutes the hosts and stops the containers of every deploy in deps
// (all of one slot) that is not live, and removes their images if images.
// keepHost leaves the slot's production or branch host alone.
func (d *Deployer) clean(ctx context.Context, s slot, deps []store.Deploy, images, keepHost bool) []error {
	var errs []error
	removed := map[string]bool{}
	for _, x := range deps {
		if x.Status == "live" {
			continue
		}
		for i, h := range d.hosts(s, x) {
			if i == 0 && !keepHost {
				d.Router.Delete(h)
			}
		}
		if s.pv.ID != "" {
			x = d.dropReplaced(ctx, s, x, d.Router.Delete)
		}
		changed := false
		if x.ContainerID != "" {
			if err := d.Runner.Stop(ctx, x.ContainerID); err != nil {
				errs = append(errs, fmt.Errorf("stop deploy %s: %w", x.ID, err))
			} else {
				x.ContainerID, x.Addr, changed = "", "", true
			}
		}
		if images && x.Image != "" {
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
			if err := d.Store.UpdateDeploy(x); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errs
}
