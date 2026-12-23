package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// release prepares and executes a release of main and returns its deploys by
// service name, whether they went live or not.
func (e env) release(t *testing.T, commit string) map[string]store.Deploy {
	t.Helper()
	rel, err := e.d.PrepareRelease(context.Background(), e.p.ID, "main", commit, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]store.Deploy{}
	for _, dep := range rel.Deploys {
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
	if len(got) != 0 || site.ManagedBy != "" || site.Config.Port != 8080 || len(e.r.Running()) != 2 {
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
	fresh, err := e.d.Store.DeployService(deps[1])
	if err != nil || fresh.Name != "new" || fresh.ManagedBy != store.ManagedPreview || web.Config.Port != 3000 {
		t.Fatalf("new = %+v %v, web = %+v", fresh, err, web)
	}
	// Production still releases its own file, without the branch's service.
	if got := e.release(t, a); len(got) != 2 || got["old"].Status != "live" {
		t.Fatalf("release = %+v", got)
	}
	if err := e.d.TeardownPreview(context.Background(), deps[0].PreviewID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Store.DeployService(deps[1]); !errors.Is(err, store.ErrNotFound) {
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
	e.b.SetFile("", `services: [{name: web, type: web, env: [{key: LEVEL, value: warn}]}]`)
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
	if got := values(pv.ID); got != actionKey(e.d.Key, pv.ServiceID, pv.PreviewID) {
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

// Declaring one new site leaves the live app of the dashboard alone.
func TestReleaseNeverReplacesTheLiveApp(t *testing.T) {
	for _, typ := range []string{store.TypeWeb, store.TypeStatic} {
		e := setup(t)
		e.setEnv(t, "STRIPE", "s3cret-stripe")
		live := deployOK(t, e)
		e.b.SetFile("", "services: [{name: docs, type: "+typ+"}]")
		got := e.release(t, strings.Repeat("a", 40))
		if len(got) != 2 || got["docs"].ServiceID == live.ServiceID || served(t, e.d.Router, e.host) != containerName(got["web"]) || served(t, e.d.Router, "app-docs.example.test") != containerName(got["docs"]) {
			t.Fatalf("%s: release = %+v", typ, got)
		}
		for _, s := range e.r.Specs() {
			if s.Name == containerName(got["docs"]) && s.Env["STRIPE"] != "" {
				t.Fatalf("%s: docs runs with the app's secret", typ)
			}
		}
	}
}

// Whatever a branch declares, production's release goes through, and is of
// production's own.
func TestBranchNeverBlocksProduction(t *testing.T) {
	e := setup(t)
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	e.b.SetFile(a, `services: [{name: api, type: worker, env: [{key: MADE, generate: true}]}, {name: web, type: private}, {name: more, type: cron, schedule: "* * * * *", previews: true}]`)
	deps := e.previewStack(t, "feat", "a")
	if len(deps) != 3 {
		t.Fatalf("preview = %+v", deps)
	}
	before, err := e.d.Store.ListServices(e.p.ID)
	if err != nil || len(before) != 1 {
		t.Fatalf("services after a branch's preview = %+v %v", before, err)
	}
	e.b.SetFile(b, `services: [{name: api, type: private, port: 4000}, {name: web, type: web}]`)
	got := e.release(t, b)
	if len(got) != 2 || got["api"].Status != "live" || got["web"].Status != "live" {
		t.Fatalf("release = %+v", got)
	}
	// And the preview is still itself, on the next push as well.
	again := e.previewStack(t, "feat", "a")
	if len(again) != 3 || again[0].ServiceID != deps[0].ServiceID || again[0].ServiceID == got["api"].ServiceID {
		t.Fatalf("second push = %+v", again)
	}
	specs := e.r.Specs()
	made := map[string]bool{}
	for _, s := range specs {
		if v := s.Env["MADE"]; v != "" {
			made[v] = true
		}
	}
	if len(made) != 1 {
		t.Fatalf("a generated preview value changed between pushes: %v", len(made))
	}
	if err := e.d.TeardownPreview(context.Background(), deps[0].PreviewID); err != nil {
		t.Fatal(err)
	}
	if own, err := e.d.Store.OwnPreviewServices(deps[0].PreviewID); err != nil || len(own) != 0 || len(e.r.Running()) != 2 {
		t.Fatalf("left of the preview: %+v %v, %d running", own, err, len(e.r.Running()))
	}
}

// A service that leaves the file is not touched by the commit that drops it,
// however often that commit is released, and deploys on with later ones.
func TestLeavingTheFileKeepsRunning(t *testing.T) {
	e := setup(t)
	a, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	e.b.SetFile(a, `services: [{name: web, type: web}, {name: api, type: private, port: 4000, env: [{key: LEVEL, value: info}]}]`)
	e.b.SetFile("", `services: [{name: web, type: web}]`)
	api := e.release(t, a)["api"]
	for range 2 {
		if got := e.release(t, b); len(got) != 1 || got["web"].Status != "live" {
			t.Fatalf("release without api = %+v", got)
		}
	}
	if live, err := e.d.Store.LiveDeploy(api.ServiceID); err != nil || live.ID != api.ID {
		t.Fatalf("api = %+v %v, want %s untouched", live, err, api.ID)
	}
	got := e.release(t, c)["api"]
	specs := e.r.Specs()
	if got.Status != "live" || specs[len(specs)-1].Env["LEVEL"] != "info" || got.Config.Port != 4000 {
		t.Fatalf("a later commit: %+v env %v", got, specs[len(specs)-1].Env)
	}
}

// A branch cannot raise a limit above production's, or the default.
func TestPreviewLimitsCapped(t *testing.T) {
	e := setup(t)
	big := e.service(t, "big", store.ServiceConfig{MemoryMB: 4096, CPUMillis: 250, DrainSeconds: 90})
	e.b.SetFile("", `services:
  - {name: web, type: web, memoryMB: 1048576, cpuMillis: 256000, pids: 32768, drainSeconds: 300}
  - {name: big, type: web, memoryMB: 8192, drainSeconds: 300}
  - {name: new, type: worker, memoryMB: 2048}
  - {name: small, type: worker, memoryMB: 64, drainSeconds: 5}`)
	deps := e.previewStack(t, "feat", "a")
	want := map[string]runtime.Limits{
		deps[0].ServiceID: runtime.DefaultLimits,
		big.ID:            {NanoCPUs: 250e6, MemoryBytes: 4096 << 20, PIDs: 512},
		deps[2].ServiceID: runtime.DefaultLimits,
		deps[3].ServiceID: {NanoCPUs: 1e9, MemoryBytes: 64 << 20, PIDs: 512},
	}
	for _, s := range e.r.Specs() {
		if w := want[s.Labels["hanrel.service"]]; *s.Limits != w {
			t.Errorf("%v: limits %+v, want %+v", s.Aliases, *s.Limits, w)
		}
	}
	for i, drain := range []int{30, 90, 0, 5} { // the default, production's, unset, less
		if got := deps[i].Config.DrainSeconds; got != drain {
			t.Errorf("deploy %d: drainSeconds %d, want %d", i, got, drain)
		}
	}
	log, err := os.ReadFile(BuildLogPath(e.dataDir, deps[0].ID))
	if err != nil || !strings.Contains(string(log), "memoryMB 1024") {
		t.Errorf("build log %q %v", log, err)
	}

	// Production's file may raise them, but not past the box.
	got := e.release(t, strings.Repeat("a", 40))
	if len(got) != 1 || !strings.Contains(got["web"].Error, "more than this box allows") {
		t.Fatalf("release = %+v", got)
	}
	e.b.SetFile("", `services: [{name: web, type: web, memoryMB: 8192}]`)
	if got := e.release(t, strings.Repeat("b", 40)); got["web"].Status != "live" || got["web"].Config.MemoryMB != 8192 {
		t.Fatalf("release = %+v", got)
	}
}

func TestPreviewServiceCountCapped(t *testing.T) {
	e := setup(t)
	var f strings.Builder
	f.WriteString("services:\n")
	for i := range 11 {
		fmt.Fprintf(&f, "  - {name: j%d, type: worker}\n", i)
	}
	e.b.SetFile("", f.String())
	deps, err := e.d.PreparePreview(context.Background(), e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: strings.Repeat("a", 40)})
	if err != nil || len(deps) != 1 || !strings.Contains(deps[0].Error, "at most 10 services") {
		t.Fatalf("deploys = %+v %v", deps, err)
	}
}

// When a push turns a service into another type, the preview's host moves to
// the new one and stays.
func TestPreviewTypeChange(t *testing.T) {
	e := setup(t)
	e.service(t, "docs", store.ServiceConfig{})
	e.b.SetFile(strings.Repeat("a", 40), `services: [{name: web, type: web}, {name: docs, type: web}]`)
	e.b.SetFile(strings.Repeat("b", 40), `services: [{name: web, type: web}, {name: docs, type: static}]`)
	e.previewStack(t, "feat", "a")
	b := e.previewStack(t, "feat", "b")
	if got := served(t, e.d.Router, "app-docs-git-feat.example.test"); got != containerName(b[1]) || len(e.r.Running()) != 2 {
		t.Fatalf("docs serves %q, %d running", got, len(e.r.Running()))
	}
}
