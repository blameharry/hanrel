package deploy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

func sha(c string) string { return strings.Repeat(c, 40) }

func (e env) setPreviewEnv(t *testing.T, k, v string) {
	t.Helper()
	sealed, err := secrets.Seal(e.d.Key, []byte(v))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.Store.SetEnv(primary(t, e.d.Store, e.p.ID), store.EnvPreview, k, sealed); err != nil {
		t.Fatal(err)
	}
}

func previewOK(t *testing.T, e env, pd PreviewDeploy) store.Deploy {
	t.Helper()
	dep, err := prepareOne(e.d, e.p.ID, pd)
	if err != nil {
		t.Fatalf("prepare preview: %v", err)
	}
	if dep, err = e.d.Execute(context.Background(), dep); err != nil {
		t.Fatalf("preview deploy: %v", err)
	}
	return dep
}

func must(l string, err error) string {
	if err != nil {
		panic(err)
	}
	return l
}

// status of a request to host: code and body.
func fetch(r *proxy.Router, host string) (int, string) {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil))
	return w.Code, w.Body.String()
}

// Review focus 4: a preview never sees production env.
func TestPreviewGetsPreviewEnv(t *testing.T) {
	e := setup(t)
	e.setEnv(t, "K", "prod")
	e.setEnv(t, "PROD_ONLY", "p")
	e.setPreviewEnv(t, "K", "pv")

	previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")})
	req, spec := e.b.Requests()[0], e.r.Specs()[0]
	if len(req.Env) != 3 || req.Env["K"] != "pv" { // and HANREL_ENV and HANREL_SERVICE_URL
		t.Fatalf("build env = %v", req.Env)
	}
	if spec.Env["K"] != "pv" || spec.Env["PROD_ONLY"] != "" || len(spec.Env) != 4 { // those and PORT
		t.Fatalf("run env = %v", spec.Env)
	}
	if spec.Network != previewNet(t, e) || spec.Network == Network(e.p) {
		t.Fatalf("network = %s", spec.Network)
	}

	fork := PreviewDeploy{Preview: store.Preview{Branch: "feat", PR: 5, Fork: true}, SHA: sha("b"), FetchRef: "refs/pull/5/head"}
	previewOK(t, e, fork)
	req, spec = e.b.Requests()[1], e.r.Specs()[1]
	if len(req.Env) != 2 || len(spec.Env) != 3 || spec.Env[store.EnvSelfURL] != "https://app-git-pr-5.example.test" { // what hanrel says of the service, and PORT
		t.Fatalf("fork env: build %v run %v", req.Env, spec.Env)
	}
	if req.Ref != "refs/pull/5/head" || req.WantCommit != sha("b") || req.Scope.Kind != build.ScopeFork {
		t.Fatalf("fork request = %+v", req)
	}
	// NoEnv wins even for a same repo preview.
	previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "other"}, SHA: sha("c"), NoEnv: true})
	if req := e.b.Requests()[2]; len(req.Env) != 0 {
		t.Fatalf("NoEnv build env = %v", req.Env)
	}

	_, tok, err := e.d.Store.CreateToken(store.Token{TeamID: store.DefaultTeam})
	if err != nil {
		t.Fatal(err)
	}
	on := true
	if _, err := e.d.Store.ChangeProject(store.Actor{TokenID: tok.ID, TeamID: tok.TeamID}, e.p.ID, store.ProjectChange{ForkPreviewEnv: &on}); err != nil {
		t.Fatal(err)
	}
	fork.SHA = sha("d")
	previewOK(t, e, fork)
	req, spec = e.b.Requests()[3], e.r.Specs()[3]
	if len(req.Env) != 3 || req.Env["K"] != "pv" || spec.Env["K"] != "pv" || spec.Env["PROD_ONLY"] != "" {
		t.Fatalf("forkPreviewEnv: build %v run %v", req.Env, spec.Env)
	}
}

func TestPreviewDeployRoutes(t *testing.T) {
	e := setup(t)
	prod := deployOK(t, e)
	pd := PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")}
	d1 := previewOK(t, e, pd)
	pd.SHA = sha("b")
	d2 := previewOK(t, e, pd)

	branch := PreviewHost(must(PreviewLabel("app", "feat")), "example.test")
	push1 := PreviewHost(must(DeployLabel("app", d1.ID)), "example.test")
	push2 := PreviewHost(must(DeployLabel("app", d2.ID)), "example.test")
	if got := served(t, e.d.Router, branch); got != containerName(d2) {
		t.Fatalf("branch host serves %q", got)
	}
	if got := served(t, e.d.Router, push2); got != containerName(d2) {
		t.Fatalf("second per-push host serves %q", got)
	}
	if got := served(t, e.d.Router, push1); got != containerName(d1) {
		t.Fatalf("first per-push host serves %q", got)
	}
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production host serves %q", got)
	}
	if s := status(t, e, d1.ID); s.Status != "superseded" || s.PreviewID == "" {
		t.Fatalf("d1 = %+v", s)
	}
	if live, err := e.d.Store.LiveDeploy(primary(t, e.d.Store, e.p.ID)); err != nil || live.ID != prod.ID {
		t.Fatalf("production live = %+v %v", live, err)
	}
	if run := e.r.Running(); len(run) != 3 {
		t.Fatalf("running = %v, want production, d2 and d1, just requested", run)
	}
	want := build.Scope{Kind: build.ScopePreview, ID: e.p.ID}
	for _, req := range e.b.Requests()[1:] {
		if req.Scope != want || req.Ref != "feat" {
			t.Fatalf("request = %+v", req)
		}
	}
	if req := e.b.Requests()[2]; req.WantCommit != sha("b") {
		t.Fatalf("WantCommit = %q", req.WantCommit)
	}

	// A fork deploy builds in its own throwaway scope, on the PR host.
	f := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "feat", PR: 3, Fork: true}, SHA: sha("c"), FetchRef: "refs/pull/3/head"})
	if req := e.b.Requests()[3]; req.Scope != (build.Scope{Kind: build.ScopeFork, ID: f.PreviewID + "_" + sha("c")[:12]}) {
		t.Fatalf("fork scope = %+v", req.Scope)
	}
	if got := served(t, e.d.Router, PreviewHost(must(PRLabel("app", 3)), "example.test")); got != containerName(f) {
		t.Fatalf("PR host serves %q", got)
	}
	if got := served(t, e.d.Router, branch); got != containerName(d2) {
		t.Fatalf("fork touched the branch host: %q", got)
	}
}

// Preview deploys keep the images of their newest 3 deploys; production's
// images are not counted or touched.
func TestPreviewPruneKeepsThree(t *testing.T) {
	e := setup(t)
	prod := deployOK(t, e)
	var ds []store.Deploy
	for i := range 5 {
		ds = append(ds, previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha(string(rune('a' + i)))}))
	}
	removed := e.r.RemovedImages()
	if len(removed) != 2 || removed[0] != ds[0].Image || removed[1] != ds[1].Image {
		t.Fatalf("removed = %v", removed)
	}
	if s := status(t, e, prod.ID); s.Image == "" {
		t.Fatal("production image pruned")
	}
}

type parallelBuilder struct {
	Builder
	prodStarted, release chan struct{}
}

func (b *parallelBuilder) Build(ctx context.Context, r build.Request) (build.Result, error) {
	if r.Scope.Kind == build.ScopeTeam {
		close(b.prodStarted)
		select {
		case <-b.release:
		case <-ctx.Done():
			return build.Result{}, ctx.Err()
		}
	}
	return b.Builder.Build(ctx, r)
}

func TestPreviewAndProductionParallel(t *testing.T) {
	e := setup(t)
	pb := &parallelBuilder{Builder: e.b, prodStarted: make(chan struct{}), release: make(chan struct{})}
	e.d.Builder = pb
	done := make(chan error, 1)
	go func() {
		_, err := e.d.Deploy(context.Background(), e.p.ID, "main")
		done <- err
	}()
	<-pb.prodStarted
	finished := make(chan error, 1)
	go func() {
		dep, err := prepareOne(e.d, e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")})
		if err == nil {
			_, err = e.d.Execute(context.Background(), dep)
		}
		finished <- err
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Errorf("preview deploy: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("preview deploy blocked behind the production build")
	}
	close(pb.release) // unblocks production, and with it a preview stuck behind it
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A preview's log redaction uses its own snapshot only: preview code that
// prints a guessed production secret must not see it turn into [redacted].
func TestPreviewRedactsOnlyPreviewValues(t *testing.T) {
	e := setup(t)
	e.setEnv(t, "PROD", "prodvalue123")
	e.setPreviewEnv(t, "PV", "previewvalue456")
	e.b.Output = "prodvalue123 previewvalue456\n"
	dep := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")})
	log, err := os.ReadFile(BuildLogPath(e.dataDir, dep.ID))
	if err != nil {
		t.Fatal(err)
	}
	if string(log) != "prodvalue123 [redacted]\n" {
		t.Fatalf("preview build log = %q", log)
	}
	vals, err := e.d.SecretValues(dep)
	if err != nil || len(vals) != 2 || string(vals[0]) != actionKey(e.d.Key, dep.ServiceID, dep.PreviewID) || string(vals[1]) != "previewvalue456" {
		t.Fatalf("preview secret values = %q %v", vals, err)
	}
}

func TestRestorePreviews(t *testing.T) {
	e := setup(t)
	prod := deployOK(t, e)
	pd := PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")}
	d1 := previewOK(t, e, pd)
	pd.SHA = sha("b")
	d2 := previewOK(t, e, pd)
	branch := PreviewHost(must(PreviewLabel("app", "feat")), "example.test")
	push1 := PreviewHost(must(DeployLabel("app", d1.ID)), "example.test")
	push2 := PreviewHost(must(DeployLabel("app", d2.ID)), "example.test")

	// The daemon restarts: containers are down, routes are empty.
	e.r.Kill(prod.ContainerID)
	e.r.Kill(d2.ContainerID)
	e.d.Router = proxy.NewRouter()
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := served(t, e.d.Router, branch); got != containerName(d2) {
		t.Fatalf("branch host serves %q", got)
	}
	if got := served(t, e.d.Router, push2); got != containerName(d2) {
		t.Fatalf("per-push host serves %q", got)
	}
	if got := served(t, e.d.Router, push1); got != containerName(d1) {
		t.Fatalf("replaced per-push host serves %q", got)
	}
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production host serves %q", got)
	}
	for _, s := range e.r.Specs() {
		if s.Name == containerName(d2) && s.Network != previewNet(t, e) {
			t.Fatalf("preview run off the preview network: %+v", s)
		}
	}
}

// A preview host that collides with another preview's fails the deploy
// before anything is built or routed.
func TestPreviewHostTakenFails(t *testing.T) {
	e := setup(t)
	if _, err := e.d.Store.EnsurePreview(store.Preview{ProjectID: e.p.ID, Branch: "decoy", Label: must(PreviewLabel("app", "feat"))}); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareOne(e.d, e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")}); err == nil || !strings.Contains(err.Error(), "host taken") {
		t.Fatalf("prepare: %v", err)
	}
	if len(e.b.Requests()) != 0 {
		t.Fatal("built anyway")
	}
	if _, err := prepareOne(e.d, e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "x"}, SHA: "main"}); err == nil {
		t.Fatal("a preview needs a commit SHA")
	}
}

// Stopping a preview unroutes it and stops its containers, keeping its
// images; a rollback cannot revive it, a push does. Teardown then removes
// the images. Production and the other preview are untouched throughout.
func TestStopAndTeardownPreview(t *testing.T) {
	e := setup(t)
	prod := deployOK(t, e)
	other := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "other"}, SHA: sha("c")})
	pd := PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")}
	d1 := previewOK(t, e, pd)
	pd.SHA = sha("b")
	d2 := previewOK(t, e, pd)
	branch := PreviewHost(must(PreviewLabel("app", "feat")), "example.test")
	push1 := PreviewHost(must(DeployLabel("app", d1.ID)), "example.test")
	push2 := PreviewHost(must(DeployLabel("app", d2.ID)), "example.test")
	untouched := func() {
		t.Helper()
		if got := served(t, e.d.Router, e.host); got != containerName(prod) {
			t.Fatalf("production host serves %q", got)
		}
		if got := served(t, e.d.Router, PreviewHost(must(PreviewLabel("app", "other")), "example.test")); got != containerName(other) {
			t.Fatalf("other preview serves %q", got)
		}
	}
	gone := func() {
		t.Helper()
		for _, h := range []string{branch, push1, push2} {
			if code, _ := fetch(e.d.Router, h); code != http.StatusNotFound {
				t.Fatalf("%s answers %d", h, code)
			}
			if e.d.Router.Has(h) {
				t.Fatalf("%s still routed", h)
			}
		}
		for _, id := range e.r.Running() {
			if id == d1.ContainerID || id == d2.ContainerID {
				t.Fatalf("container %s still running", id)
			}
		}
		if _, err := e.d.Store.Route(must(DeployLabel("app", d2.ID))); err == nil {
			t.Fatal("per-push claim kept")
		}
	}

	if err := e.d.StopPreview(context.Background(), d2.PreviewID); err != nil {
		t.Fatal(err)
	}
	gone()
	untouched()
	pv, _ := e.d.Store.PreviewByID(d2.PreviewID)
	if pv.State != "stopped" || !slices.Contains(e.r.RemovedImages(), d2.Image) || slices.Contains(e.r.RemovedImages(), prod.Image) {
		t.Fatalf("state %q, removed %v", pv.State, e.r.RemovedImages())
	}
	if status(t, e, d2.ID).Image != "" {
		t.Fatal("stop kept the image")
	}
	if _, err := os.Stat(BuildLogPath(e.dataDir, d2.ID)); err != nil {
		t.Fatalf("stop dropped the build log: %v", err)
	}
	if _, err := e.d.Rollback(context.Background(), d2.ID); !errors.Is(err, ErrImagePruned) {
		t.Fatalf("rollback of a stopped preview: %v", err)
	}
	gone()

	pd.SHA = sha("d")
	d3 := previewOK(t, e, pd)
	if got := served(t, e.d.Router, branch); got != containerName(d3) {
		t.Fatalf("pushed stopped preview serves %q", got)
	}

	if err := e.d.TeardownPreview(context.Background(), d3.PreviewID); err != nil {
		t.Fatal(err)
	}
	gone()
	untouched()
	if code, _ := fetch(e.d.Router, PreviewHost(must(DeployLabel("app", d3.ID)), "example.test")); code != http.StatusNotFound {
		t.Fatalf("newest per-push host answers %d", code)
	}
	for _, id := range []string{d2.ID, d3.ID} {
		if _, err := os.Stat(BuildLogPath(e.dataDir, id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("build log of a closed preview: %v", err)
		}
	}
	if _, err := os.Stat(BuildLogPath(e.dataDir, prod.ID)); err != nil {
		t.Fatalf("production's build log: %v", err)
	}
	pv, _ = e.d.Store.PreviewByID(d3.PreviewID)
	removed := e.r.RemovedImages()
	if pv.State != "closed" || !slices.Contains(removed, d3.Image) || !slices.Contains(removed, d2.Image) || slices.Contains(removed, other.Image) || slices.Contains(removed, prod.Image) {
		t.Fatalf("state %q, removed %v", pv.State, removed)
	}
	if _, err := e.d.Store.Route(pv.Label); err != nil {
		t.Fatalf("branch host claim dropped: %v", err)
	}
}

// Review focus 5, deploy side: a teardown cancels the running build; the
// deploy fails with "preview closed" and nothing is left behind.
func TestTeardownCancelsBuild(t *testing.T) {
	e := setup(t)
	e.b.Block = make(chan struct{})
	dep, err := prepareOne(e.d, e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")})
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { _, err := e.d.Execute(context.Background(), dep); errc <- err }()
	for deadline := time.Now().Add(5 * time.Second); len(e.b.Requests()) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("build never started")
		}
	}
	if err := e.d.TeardownPreview(context.Background(), dep.PreviewID); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err == nil || !strings.Contains(err.Error(), "preview closed") {
		t.Fatalf("execute: %v", err)
	}
	if got := status(t, e, dep.ID); got.Status != "failed" || !strings.Contains(got.Error, "preview closed") || got.Image != "" {
		t.Fatalf("deploy = %+v", got)
	}
	if len(e.r.Specs()) != 0 || e.d.Router.Has(PreviewHost(must(PreviewLabel("app", "feat")), "example.test")) {
		t.Fatal("a container ran or a host was routed")
	}
}

// A crash after a teardown's state change but before its cleanup (and a
// release that went live just before it): Restore never routes the closed
// preview and finishes the cleanup.
func TestRestoreSkipsClosedPreview(t *testing.T) {
	e := setup(t)
	prod := deployOK(t, e)
	d1 := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")})
	if err := e.d.Store.RetirePreview(d1.PreviewID, "closed"); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Store.PromoteDeploy(d1.ID, ""); err != nil { // the racing release
		t.Fatal(err)
	}
	e.d.Router = proxy.NewRouter()
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if code, _ := fetch(e.d.Router, PreviewHost(must(PreviewLabel("app", "feat")), "example.test")); code != http.StatusNotFound {
		t.Fatalf("closed preview answers %d", code)
	}
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production host serves %q", got)
	}
	if running := e.r.Running(); len(running) != 1 || running[0] != prod.ContainerID {
		t.Fatalf("running = %v", running)
	}
	if got := status(t, e, d1.ID); got.Status != "superseded" || got.Image != "" || !slices.Contains(e.r.RemovedImages(), d1.Image) {
		t.Fatalf("deploy = %+v, removed %v", got, e.r.RemovedImages())
	}
}

// A stop racing a push: the push reactivates the preview while the stop
// waits for the slot, and the push's build fails. The stop must neither
// cancel that build nor leave the branch host routed to the stopped
// container.
func TestStopRacingPush(t *testing.T) {
	e := setup(t)
	d1 := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")})
	pv, _ := e.d.Store.PreviewByID(d1.PreviewID)
	branch := PreviewHost(pv.Label, "example.test")
	web, err := e.d.Store.PrimaryService(e.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	unlock := e.d.lock(slot{p: e.p, svc: web, pv: pv}.lockKey()) // a deploy holds the slot
	stopped := make(chan error, 1)
	go func() { stopped <- e.d.StopPreview(context.Background(), pv.ID) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if got, _ := e.d.Store.PreviewByID(pv.ID); got.State == "stopped" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never stopped")
		}
	}
	e.b.SetErr(errors.New("compile error"))
	dep2, err := prepareOne(e.d, e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("b")})
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if _, err := e.d.Execute(context.Background(), dep2); err == nil || !strings.Contains(err.Error(), "compile error") {
		t.Fatalf("push build: %v", err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if e.d.Router.Has(branch) {
		t.Fatal("branch host still routed to the stopped container")
	}
	if len(e.r.Running()) != 0 {
		t.Fatalf("running = %v", e.r.Running())
	}

	// A deploy registered after the push reactivated the preview is never
	// cancelled by the stop that raced it.
	ctx, done := e.d.track(context.Background(), slot{pv: pv})
	defer done()
	if err := e.d.cancelRetired(pv.ID); err != nil || ctx.Err() != nil {
		t.Fatalf("active preview's deploy cancelled: %v %v", err, ctx.Err())
	}
	if err := e.d.Store.RetirePreview(pv.ID, "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := e.d.cancelRetired(pv.ID); err != nil || ctx.Err() == nil {
		t.Fatalf("stopped preview's deploy not cancelled: %v", err)
	}
}

// prepareOne is PreparePreview of a project with one service.
func prepareOne(d *Deployer, projectID string, pd PreviewDeploy) (store.Deploy, error) {
	deps, err := d.PreparePreview(context.Background(), projectID, pd)
	if err != nil {
		return store.Deploy{}, err
	}
	return deps[0], nil
}

// previewNet is the network of e's one preview.
func previewNet(t *testing.T, e env) string {
	t.Helper()
	pvs, err := e.d.Store.ListPreviews(e.p.ID)
	if err != nil || len(pvs) != 1 {
		t.Fatalf("previews = %+v %v", pvs, err)
	}
	return PreviewNetwork(e.p, pvs[0])
}

// The cleanup of a stop that a push overtook leaves the preview active, with
// whatever the push made live.
func TestShutdownNeverStopsARevivedPreview(t *testing.T) {
	e := setup(t)
	d1 := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")})
	if err := e.d.Store.RetirePreview(d1.PreviewID, "stopped"); err != nil {
		t.Fatal(err)
	}
	stale, err := e.d.slotOf(d1) // what the stop read before the push
	if err != nil || stale.pv.State != "stopped" {
		t.Fatalf("slot = %+v %v", stale, err)
	}
	d2 := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("b")})
	if err := e.d.shutdown(context.Background(), stale, true); err != nil {
		t.Fatal(err)
	}
	pv, _ := e.d.Store.PreviewByID(d1.PreviewID)
	if pv.State != "active" || status(t, e, d2.ID).Status != "live" || served(t, e.d.Router, PreviewHost(pv.Label, "example.test")) != containerName(d2) {
		t.Fatalf("preview %s, its deploy %s", pv.State, status(t, e, d2.ID).Status)
	}
	if len(e.r.Running()) != 1 {
		t.Fatalf("%d containers run, want the push's only", len(e.r.Running()))
	}
}
