package deploy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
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
	if err := e.d.Store.SetEnv(e.p.ID, store.EnvPreview, k, sealed); err != nil {
		t.Fatal(err)
	}
}

func previewOK(t *testing.T, e env, pd PreviewDeploy) store.Deploy {
	t.Helper()
	dep, err := e.d.PreparePreview(e.p.ID, pd)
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
	if len(req.Env) != 1 || req.Env["K"] != "pv" {
		t.Fatalf("build env = %v", req.Env)
	}
	if spec.Env["K"] != "pv" || spec.Env["PROD_ONLY"] != "" || len(spec.Env) != 2 { // K and PORT
		t.Fatalf("run env = %v", spec.Env)
	}
	if spec.Network != PreviewNetwork(e.p) || spec.Network == Network(e.p) {
		t.Fatalf("network = %s", spec.Network)
	}

	fork := PreviewDeploy{Preview: store.Preview{Branch: "feat", PR: 5, Fork: true}, SHA: sha("b"), FetchRef: "refs/pull/5/head"}
	previewOK(t, e, fork)
	req, spec = e.b.Requests()[1], e.r.Specs()[1]
	if len(req.Env) != 0 || len(spec.Env) != 1 { // PORT only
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

	if _, err := e.d.Store.SetForkPreviewEnv(store.DefaultTeam, e.p.ID, true); err != nil {
		t.Fatal(err)
	}
	fork.SHA = sha("d")
	previewOK(t, e, fork)
	req, spec = e.b.Requests()[3], e.r.Specs()[3]
	if len(req.Env) != 1 || req.Env["K"] != "pv" || spec.Env["K"] != "pv" || spec.Env["PROD_ONLY"] != "" {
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
	if code, body := fetch(e.d.Router, push1); code != http.StatusGone || body != proxy.RetiredBody {
		t.Fatalf("first per-push host: %d %q", code, body)
	}
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production host serves %q", got)
	}
	if s := status(t, e, d1.ID); s.Status != "superseded" || s.PreviewID == "" {
		t.Fatalf("d1 = %+v", s)
	}
	if live, err := e.d.Store.LiveDeploy(e.p.ID); err != nil || live.ID != prod.ID {
		t.Fatalf("production live = %+v %v", live, err)
	}
	if run := e.r.Running(); len(run) != 2 {
		t.Fatalf("running = %v, want production and d2", run)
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
	if req := e.b.Requests()[3]; req.Scope != (build.Scope{Kind: build.ScopeFork, ID: f.ID}) {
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
	prodStarted, release chan struct{}
	inner                Builder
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
	return b.inner.Build(ctx, r)
}

func TestPreviewAndProductionParallel(t *testing.T) {
	e := setup(t)
	pb := &parallelBuilder{prodStarted: make(chan struct{}), release: make(chan struct{}), inner: e.b}
	e.d.Builder = pb
	done := make(chan error, 1)
	go func() {
		_, err := e.d.Deploy(context.Background(), e.p.ID, "main")
		done <- err
	}()
	<-pb.prodStarted
	finished := make(chan error, 1)
	go func() {
		dep, err := e.d.PreparePreview(e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")})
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
	if err != nil || len(vals) != 1 || string(vals[0]) != "previewvalue456" {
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
	if code, _ := fetch(e.d.Router, push1); code != http.StatusGone {
		t.Fatalf("replaced per-push host: %d", code)
	}
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production host serves %q", got)
	}
	for _, s := range e.r.Specs() {
		if s.Name == containerName(d2) && s.Network != PreviewNetwork(e.p) {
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
	if _, err := e.d.PreparePreview(e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")}); err == nil || !strings.Contains(err.Error(), "host taken") {
		t.Fatalf("prepare: %v", err)
	}
	if len(e.b.Requests()) != 0 {
		t.Fatal("built anyway")
	}
	if _, err := e.d.PreparePreview(e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "x"}, SHA: "main"}); err == nil {
		t.Fatal("a preview needs a commit SHA")
	}
}
