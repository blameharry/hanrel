package deploy

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/store"
)

// release prepares and executes a release of main and returns its deploys by
// service name, whether they went live or not.
func (e env) release(t *testing.T, commit string) map[string]store.Deploy {
	t.Helper()
	deps, err := e.d.PrepareRelease(context.Background(), e.p.ID, "main", commit, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]store.Deploy{}
	for _, dep := range deps {
		dep, _ = e.d.Execute(context.Background(), dep)
		svc, err := e.d.Store.GetService(e.p.ID, dep.ServiceID)
		if err != nil {
			t.Fatal(err)
		}
		out[svc.Name] = dep
	}
	return out
}

func TestReleaseBlueprint(t *testing.T) {
	e := setup(t)
	e.b.SetFile("", `
services:
  - name: site
    type: web
    port: 8080
    env: [{key: LEVEL, value: info}, {key: SECRET, generate: true}]
  - name: api
    type: private
    env: [{key: TOKEN, sync: false}]
`)
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	got := e.release(t, a)
	if len(got) != 2 || got["site"].Status != "live" || got["site"].Commit != a || got["site"].Config.Port != 8080 {
		t.Fatalf("site = %+v", got["site"])
	}
	if e.b.Requests()[0].WantCommit != a {
		t.Fatal("the build is not pinned to the commit the file came from")
	}
	if got["api"].Status != "failed" || !strings.Contains(got["api"].Error, "needs a value for TOKEN") {
		t.Fatalf("api without its secret = %+v", got["api"])
	}
	if served(t, e.d.Router, e.host) != containerName(got["site"]) {
		t.Fatal("the first public service does not serve the project's host")
	}
	spec := e.r.Specs()[0]
	secret := spec.Env["SECRET"]
	if spec.Env["LEVEL"] != "info" || len(secret) != 64 {
		t.Fatalf("env = %v", spec.Env)
	}

	api, _ := e.d.Store.GetService(e.p.ID, "api")
	if err := e.d.Store.SetEnv(api.ID, store.EnvProduction, "TOKEN", sealFor(t, e, "tok")); err != nil {
		t.Fatal(err)
	}
	got = e.release(t, b)
	if got["api"].Status != "live" || got["site"].Status != "live" {
		t.Fatalf("second release = %+v", got)
	}
	specs := e.r.Specs()
	for _, s := range specs[1:] {
		if slices.Equal(s.Aliases, []string{"site"}) && s.Env["SECRET"] != secret {
			t.Fatal("the generated value changed")
		}
	}

	// The file goes away: the services stay and are editable again.
	e.b.SetFile("", "")
	got = e.release(t, strings.Repeat("c", 40))
	site, _ := e.d.Store.GetService(e.p.ID, "site")
	if len(got) != 2 || site.ManagedBy != "" || got["site"].Config.Port != 8080 {
		t.Fatalf("without a file: %+v, site %+v", got, site)
	}
}

// A file that cannot be used changes nothing and shows up as a failed deploy.
func TestReleaseBadBlueprint(t *testing.T) {
	e := setup(t)
	live := deployOK(t, e)
	for name, set := range map[string]func(){
		"services: [{name: x, type: web, privileged: true}]": func() {},
		"fetch": func() { e.b.SetReadErr(errors.New("git fetch: exit status 128")) },
	} {
		e.b.SetFile("", name)
		set()
		got := e.release(t, strings.Repeat("a", 40))
		dep := got["web"]
		if len(got) != 1 || dep.Status != "failed" || !strings.Contains(dep.Error, "hanrel.yaml") {
			t.Fatalf("%s: %+v", name, got)
		}
	}
	svcs, _ := e.d.Store.ListServices(e.p.ID)
	if len(svcs) != 1 || svcs[0].ManagedBy != "" || served(t, e.d.Router, e.host) != containerName(live) || len(e.b.Requests()) != 1 {
		t.Fatalf("services = %+v", svcs)
	}
}

// API made services deploy along with declared ones; the primary one a
// project starts with does only once it was used.
func TestReleaseOtherServices(t *testing.T) {
	e := setup(t)
	e.typed(t, "extra", store.TypeWorker, store.ServiceConfig{})
	e.b.SetFile("", "services: [{name: jobs, type: worker}]")
	if got := e.release(t, strings.Repeat("a", 40)); len(got) != 2 || got["jobs"].Status != "live" || got["extra"].Status != "live" {
		t.Fatalf("release = %+v", got)
	}
	deployOK(t, e)
	if got := e.release(t, strings.Repeat("b", 40)); len(got) != 3 || got["web"].Status != "live" {
		t.Fatalf("release = %+v", got)
	}
}

// A preview runs what its own commit's file says, and production notices
// nothing.
func TestPreviewBlueprint(t *testing.T) {
	e := setup(t)
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	e.b.SetFile(a, `services: [{name: web, type: web, env: [{key: LEVEL, value: info, previewValue: quiet}]}, {name: old, type: worker}]`)
	e.release(t, a)
	n := len(e.r.Specs())
	e.b.SetFile(b, `services: [{name: web, type: web, port: 9000, env: [{key: LEVEL, value: loud}]}, {name: new, type: private}]`)
	web, _ := e.d.Store.PrimaryService(e.p.ID)
	if err := e.d.Store.SetEnv(web.ID, store.EnvPreview, "MINE", sealFor(t, e, "m")); err != nil {
		t.Fatal(err)
	}
	deps := e.previewStack(t, "feat", "b")
	if len(deps) != 2 || deps[0].Config.Port != 9000 {
		t.Fatalf("stack = %+v", deps)
	}
	for _, s := range e.r.Specs()[n:] {
		if slices.Equal(s.Aliases, []string{"web"}) && (s.Env["LEVEL"] != "loud" || s.Env["MINE"] != "m") {
			t.Fatalf("env = %v", s.Env)
		}
	}
	web, _ = e.d.Store.PrimaryService(e.p.ID)
	fresh, err := e.d.Store.GetService(e.p.ID, "new")
	if err != nil || fresh.ManagedBy != store.ManagedPreview || web.Config.Port != 3000 {
		t.Fatalf("new = %+v %v, web = %+v", fresh, err, web)
	}
	// Production still releases its own file, without the branch's service.
	if got := e.release(t, a); len(got) != 2 || got["old"].Status != "live" {
		t.Fatalf("release = %+v", got)
	}
	if err := e.d.TeardownPreview(context.Background(), deps[0].PreviewID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Store.GetService(e.p.ID, "new"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the branch's service outlived its preview: %v", err)
	}
}

// A fork's hanrel.yaml is never read: it could add services or raise limits.
func TestForkPreviewIgnoresBlueprint(t *testing.T) {
	e := setup(t)
	e.b.SetFile("", `services: [{name: web, type: web, memoryMB: 100000}, {name: miner, type: worker}]`)
	dep, err := prepareOne(e.d, e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "x", PR: 7, Fork: true}, SHA: strings.Repeat("a", 40), FetchRef: "refs/pull/7/head"})
	if err != nil || dep.Config.MemoryMB != 0 {
		t.Fatalf("fork deploy = %+v %v", dep, err)
	}
	if svcs, _ := e.d.Store.ListServices(e.p.ID); len(svcs) != 1 {
		t.Fatalf("services = %+v", svcs)
	}
}

func TestPreviewBadBlueprint(t *testing.T) {
	e := setup(t)
	e.previewStack(t, "feat", "a")
	e.b.SetFile("", "services: 1")
	deps, err := e.d.PreparePreview(context.Background(), e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: strings.Repeat("b", 40)})
	if err != nil || len(deps) != 1 || deps[0].Status != "failed" || deps[0].PreviewID == "" {
		t.Fatalf("deploys = %+v %v", deps, err)
	}
	if _, err := e.d.Execute(context.Background(), deps[0]); err == nil || !strings.Contains(err.Error(), "hanrel.yaml") {
		t.Fatalf("execute: %v", err)
	}
	if err := e.d.SettlePreview(context.Background(), deps); err != nil || len(e.r.Running()) != 1 {
		t.Fatalf("settle: %v, %d running, want the last good one", err, len(e.r.Running()))
	}
}

// Values from the file are in the repo: only the others are redacted, also
// after the file changed.
func TestBlueprintValuesNotRedacted(t *testing.T) {
	e := setup(t)
	web, _ := e.d.Store.PrimaryService(e.p.ID)
	if err := e.d.Store.SetEnv(web.ID, store.EnvProduction, "TOKEN", sealFor(t, e, "s3cret-token")); err != nil {
		t.Fatal(err)
	}
	e.b.SetFile("", `services: [{name: web, type: web, env: [{key: LEVEL, value: info}]}]`)
	dep := e.release(t, strings.Repeat("a", 40))["web"]
	pv := e.previewStack(t, "feat", "b")[0]
	e.b.SetFile("", "")
	e.release(t, strings.Repeat("c", 40))
	values := func(id string) string {
		d, err := e.d.Store.GetDeploy(id)
		if err != nil {
			t.Fatal(err)
		}
		vals, err := e.d.SecretValues(d)
		if err != nil {
			t.Fatal(err)
		}
		return string(bytes.Join(vals, []byte(" ")))
	}
	if got := values(dep.ID); strings.Contains(got, "info") || !strings.Contains(got, "s3cret-token") {
		t.Fatalf("production redacts %q", got)
	}
	if got := values(pv.ID); got != "" {
		t.Fatalf("preview redacts %q", got)
	}
}

// A service whose preview cannot be prepared is named in the check run.
func TestPreviewHostTakenIsReported(t *testing.T) {
	e := setup(t)
	e.typed(t, "docs", store.TypeStatic, store.ServiceConfig{})
	if err := e.d.Store.ClaimRoute(store.Route{Host: "app-docs-git-feat", ProjectID: "p_other", PreviewID: "pv_other"}); err != nil {
		t.Fatal(err)
	}
	deps, err := e.d.PreparePreview(context.Background(), e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: strings.Repeat("a", 40)})
	if err != nil || len(deps) != 1 || deps[0].Status != "failed" || !strings.Contains(deps[0].Error, "service docs") {
		t.Fatalf("deploys = %+v %v", deps, err)
	}
}

// A key set in both places is one failed deploy that says what to do, and what
// runs keeps running.
func TestReleaseEnvClash(t *testing.T) {
	e := setup(t)
	e.setEnv(t, "DATABASE_URL", "real")
	live := deployOK(t, e)
	e.b.SetFile("", `services: [{name: web, type: web, env: [{key: DATABASE_URL, value: placeholder}]}]`)
	dep := e.release(t, strings.Repeat("a", 40))["web"]
	if dep.Status != "failed" || !strings.Contains(dep.Error, "DATABASE_URL (production)") || strings.Contains(dep.Error, "real") || strings.Contains(dep.Error, "placeholder") {
		t.Fatalf("deploy = %+v", dep)
	}
	if served(t, e.d.Router, e.host) != containerName(live) {
		t.Fatal("the live deploy went away")
	}
	e.b.SetFile("", `services: [{name: web, type: web, env: [{key: DATABASE_URL, sync: false}]}]`)
	if dep = e.release(t, strings.Repeat("b", 40))["web"]; dep.Status != "live" {
		t.Fatalf("with sync: false: %+v", dep)
	}
	if specs := e.r.Specs(); specs[len(specs)-1].Env["DATABASE_URL"] != "real" {
		t.Fatalf("env = %v", specs[len(specs)-1].Env)
	}
}
