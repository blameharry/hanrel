package deploy

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/store"
)

// Nap says whether dep, a deploy of svc, sleeps: a proxy.Nap state, or "" when
// it is awake or not served. It takes no group's lock, so it never waits for
// a wake.
func (d *Deployer) Nap(p store.Project, svc store.Service, dep store.Deploy) string {
	switch {
	case dep.PreviewID != "" && store.Public(svc.Type):
		return d.Router.Nap(d.pushHost(p, svc, dep)) // of a replaced deploy too
	case dep.Status != "live":
		return ""
	case store.Public(svc.Type):
		return d.Router.Nap(svc.Host + "." + d.BaseDomain)
	case svc.Type != store.TypePrivate:
		return "" // workers and cron jobs
	}
	// A private service has no host: if it sleeps, it does so with the public
	// ones of its group.
	ms, err := d.members(groupKey{projectID: p.ID, previewID: dep.PreviewID})
	if err != nil {
		return "" // this is only shown
	}
	ms = sleepers(ms)
	if !slices.ContainsFunc(ms, func(m member) bool { return m.dep.ID == dep.ID }) {
		return ""
	}
	for _, h := range d.publicHosts(ms) {
		if s := d.Router.Nap(h); s != "" {
			return s
		}
	}
	return ""
}

// pushHost is the host that serves exactly dep, a deploy in a preview.
func (d *Deployer) pushHost(p store.Project, svc store.Service, dep store.Deploy) string {
	l, err := DeployLabel(ServiceLabel(p, svc), dep.ID)
	if err != nil {
		return ""
	}
	return d.previewHost(l)
}

// Served reports whether the per-push URL of a replaced preview deploy still
// serves it, awake or asleep.
func (d *Deployer) Served(p store.Project, svc store.Service, dep store.Deploy) bool {
	return dep.Status == "superseded" && dep.PreviewID != "" && store.Public(svc.Type) && d.Router.Routed(d.pushHost(p, svc, dep))
}

// Function is one function of a deploy: the file, and the path it answers.
type Function struct {
	Path string `json:"path"`
	File string `json:"file"`
}

// Functions lists the functions of dep's image and how many there are, which
// is more if the list was cut. None is no error: most deploys have no
// functions, and an old one no image.
func (d *Deployer) Functions(ctx context.Context, dep store.Deploy) ([]Function, int, error) {
	out := []Function{}
	if dep.Image == "" {
		return out, 0, nil
	}
	raw, err := d.Runner.ImageLabel(ctx, dep.Image, build.FunctionsLabel)
	// A repo with its own Dockerfile can write this label too, and a few lines
	// of it make one of megabytes. What is longer than hanrel writes is ignored;
	// the rest is only ever shown to the repo's own team, as text.
	if err != nil || raw == "" || len(raw) > build.MaxFunctionsLabel {
		return out, 0, err
	}
	var f build.Functions
	if json.Unmarshal([]byte(raw), &f) != nil {
		return out, 0, nil
	}
	for _, file := range f.Files {
		if strings.HasPrefix(file, "api/") {
			out = append(out, Function{build.Route(file), file})
		}
	}
	return out, max(f.Total, len(out)), nil
}
