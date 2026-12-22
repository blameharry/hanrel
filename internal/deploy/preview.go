package deploy

import (
	"fmt"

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

// slot is where a deploy goes live: its project's production (pv zero) or
// one preview of the project.
type slot struct {
	p  store.Project
	pv store.Preview
}

func (d *Deployer) slotOf(dep store.Deploy) (slot, error) {
	p, err := d.Store.ProjectByID(dep.ProjectID)
	if err != nil || dep.PreviewID == "" {
		return slot{p: p}, err
	}
	pv, err := d.Store.GetPreview(p.TeamID, p.ID, dep.PreviewID)
	return slot{p: p, pv: pv}, err
}

// lockKey serializes deploys of one slot only, so production and each
// preview of a project build in parallel.
func (s slot) lockKey() string {
	if s.pv.ID == "" {
		return s.p.ID
	}
	return s.p.ID + "/" + s.pv.ID
}

func (s slot) network() string {
	if s.pv.ID == "" {
		return Network(s.p)
	}
	return PreviewNetwork(s.p)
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

// hosts are the hosts dep serves in its slot: the production host, or the
// preview's branch (or PR) host then dep's per-push host.
func (d *Deployer) hosts(s slot, dep store.Deploy) []string {
	if s.pv.ID == "" {
		return []string{Host(s.p, d.BaseDomain)}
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
	if s.pv.ID == "" {
		return d.Store.LiveDeploy(s.p.ID)
	}
	return d.Store.LivePreviewDeploy(s.pv.ID)
}

// PreparePreview records a building deploy for pd (env snapshot from the
// preview environment, or none when NoEnv or for a fork whose project has
// not opted in), routing nothing yet. It creates the preview, claiming its
// branch or PR host, if it does not exist; a host held by anything else
// fails with store.ErrHostTaken.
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
	snap := map[string][]byte{}
	if !pd.NoEnv && (!pv.Fork || p.ForkPreviewEnv) {
		if snap, err = d.Store.Env(p.ID, store.EnvPreview); err != nil {
			return store.Deploy{}, fmt.Errorf("read env: %w", err)
		}
		if _, err := d.open(snap); err != nil {
			return store.Deploy{}, err
		}
	}
	dep, err := d.Store.CreateDeploy(store.Deploy{ProjectID: p.ID, PreviewID: pv.ID, Ref: ref, Commit: pd.SHA, Status: "building", Env: snap})
	if err != nil {
		return store.Deploy{}, err
	}
	if err := createBuildLog(d.DataDir, dep.ID); err != nil {
		return d.fail(dep, "build log", err, nil)
	}
	return dep, nil
}
