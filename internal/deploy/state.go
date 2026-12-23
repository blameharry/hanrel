package deploy

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/store"
)

// NapParked is the state of what hanrel stopped to free memory for production,
// in a preview with members that never sleep. It is no visit that is missing:
// they come back by themselves.
const NapParked = "parked"

// Nap says whether dep, a deploy of svc, sleeps: a proxy.Nap state, NapParked,
// or "" when it is awake or not served. It takes no group's lock, so it never
// waits for a wake.
func (d *Deployer) Nap(p store.Project, svc store.Service, dep store.Deploy) string {
	parked := dep.PreviewID != "" && dep.Status == "live" && d.parked(groupKey{projectID: p.ID, previewID: dep.PreviewID})
	switch {
	case store.Public(svc.Type):
		host := svc.Host + "." + d.BaseDomain
		if dep.PreviewID != "" {
			host = d.pushHost(p, svc, dep) // of a replaced deploy too
		} else if dep.Status != "live" {
			return ""
		}
		s := d.Router.Nap(host)
		if s == proxy.NapAsleep && parked {
			return NapParked
		}
		return s
	case dep.Status != "live" || svc.Type == store.TypeCron || (svc.Type == store.TypeWorker && !parked):
		return ""
	}
	// The rest have no host. A private service sleeps with the public ones of
	// its group, if everything there can; parked, it and the workers stop too.
	all, err := d.members(groupKey{projectID: p.ID, previewID: dep.PreviewID})
	if err != nil {
		return "" // this is only shown
	}
	ms := all
	if !parked {
		ms = sleepers(all)
	}
	if !slices.ContainsFunc(ms, func(m member) bool { return m.dep.ID == dep.ID }) {
		return ""
	}
	for _, h := range d.publicHosts(ms) {
		if s := d.Router.Nap(h); s == proxy.NapAsleep && parked {
			return NapParked
		} else if s != "" {
			return s
		}
	}
	if parked && svc.Type == store.TypeWorker {
		return NapParked // the web service is up, but there was no room for this yet
	}
	return ""
}

// parked reports whether group k is, without making one or waiting for it.
func (d *Deployer) parked(k groupKey) bool {
	d.mu.Lock()
	g := d.groups[k]
	d.mu.Unlock()
	return g != nil && g.parked.Load()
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
