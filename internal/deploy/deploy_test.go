package deploy

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/deploy/deploytest"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

type env struct {
	d       *Deployer
	b       *deploytest.Builder
	r       *deploytest.Runner
	p       store.Project
	host    string
	dataDir string
}

func setup(t *testing.T) env {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "app", RepoURL: "https://example.com/app.git"})
	if err != nil {
		t.Fatal(err)
	}
	b, r := &deploytest.Builder{}, &deploytest.Runner{}
	t.Cleanup(r.Close)
	d := &Deployer{Store: st, Builder: b, Runner: r, Router: proxy.NewRouter(), Key: make([]byte, 32), BaseDomain: "example.test", DataDir: dir}
	noRouteOutlives(t, r, d)
	// As in serve: it asks which previews are awake, whatever locks are held.
	d.StopIdle = func(context.Context) bool {
		keys, err := d.previewGroups()
		if err != nil {
			t.Error(err)
		}
		for _, k := range keys {
			d.Awake(k.projectID, k.previewID)
		}
		return false
	}
	return env{d: d, b: b, r: r, p: p, host: Host(p, "example.test"), dataDir: dir}
}

// noRouteOutlives holds d to the rule, in every test: a route never outlives its
// container, whose port another project's can get.
func noRouteOutlives(t *testing.T, r *deploytest.Runner, d *Deployer) {
	r.OnDown = func(name, addr string) {
		if d.Router.Routes(addr) {
			t.Errorf("%s goes down while a host is routed to it", name)
		}
	}
}

func (e env) setEnv(t *testing.T, k, v string) {
	t.Helper()
	sealed, err := secrets.Seal(e.d.Key, []byte(v))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.Store.SetEnv(primary(t, e.d.Store, e.p.ID), store.EnvProduction, k, sealed); err != nil {
		t.Fatal(err)
	}
}

func sealFor(t *testing.T, e env, v string) []byte {
	t.Helper()
	sealed, err := secrets.Seal(e.d.Key, []byte(v))
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

// served returns the container name answering for host, or "" on 404/502.
func served(t *testing.T, r *proxy.Router, host string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		return ""
	}
	return w.Body.String()
}

func containerName(d store.Deploy) string { return "hanrel-app-" + d.ID }

func deployOK(t *testing.T, e env) store.Deploy {
	t.Helper()
	d, err := e.d.Deploy(context.Background(), e.p.ID, "main")
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	return d
}

func status(t *testing.T, e env, id string) store.Deploy {
	t.Helper()
	d, err := e.d.Store.GetDeploy(id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDeploySetsRouteAndLive(t *testing.T) {
	e := setup(t)
	d := deployOK(t, e)
	if d.Status != "live" || d.Image != "hanrel/app:"+d.ID || d.Commit != deploytest.Commit || d.Addr == "" || d.ContainerID == "" {
		t.Fatalf("deploy = %+v", d)
	}
	if got := status(t, e, d.ID); got.Status != "live" || got.Addr != d.Addr {
		t.Fatalf("stored = %+v", got)
	}
	if got := served(t, e.d.Router, e.host); got != containerName(d) {
		t.Fatalf("route serves %q", got)
	}
	if n := e.r.Networks(); len(n) != 1 || n[0] != "hanrel-app" {
		t.Fatalf("networks = %v", n)
	}
	s := e.r.Specs()[0]
	if s.Name != containerName(d) || s.Image != d.Image || s.Network != "hanrel-app" || s.Port != 3000 || s.Labels["hanrel.deploy"] != d.ID {
		t.Fatalf("spec = %+v", s)
	}
	if req := e.b.Requests()[0]; req.RepoURL != e.p.RepoURL || req.Ref != "main" || req.ImageTag != d.Image {
		t.Fatalf("build request = %+v", req)
	}
}

func TestRedeploySupersedes(t *testing.T) {
	e := setup(t)
	d1 := deployOK(t, e)
	d2 := deployOK(t, e)
	if got := status(t, e, d1.ID).Status; got != "superseded" {
		t.Fatalf("d1 status = %s", got)
	}
	if got := status(t, e, d2.ID).Status; got != "live" {
		t.Fatalf("d2 status = %s", got)
	}
	if run := e.r.Running(); len(run) != 1 || run[0] != d2.ContainerID {
		t.Fatalf("running = %v, want [%s]", run, d2.ContainerID)
	}
	if got := served(t, e.d.Router, e.host); got != containerName(d2) {
		t.Fatalf("route serves %q", got)
	}
}

func TestDeployFailureKeepsOldLive(t *testing.T) {
	e := setup(t)
	d1 := deployOK(t, e)
	e.r.SetHealthErr(errors.New("not healthy"))
	d2, err := e.d.Deploy(context.Background(), e.p.ID, "main")
	if err == nil {
		t.Fatal("want error")
	}
	if got := status(t, e, d1.ID).Status; got != "live" {
		t.Fatalf("d1 status = %s", got)
	}
	got := status(t, e, d2.ID)
	if got.Status != "failed" || got.Error == "" || d2.Status != "failed" {
		t.Fatalf("d2 = %+v", got)
	}
	if run := e.r.Running(); len(run) != 1 || run[0] != d1.ContainerID {
		t.Fatalf("running = %v, want only d1", run)
	}
	if s := served(t, e.d.Router, e.host); s != containerName(d1) {
		t.Fatalf("route serves %q", s)
	}
	fi, err := os.Stat(BuildLogPath(e.dataDir, d2.ID))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("build log: %v %v", fi, err)
	}
	if di, err := os.Stat(filepath.Dir(BuildLogPath(e.dataDir, d2.ID))); err != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("logs dir: %v %v", di, err)
	}

	// A build failure also fails cleanly without touching the live deploy.
	e.r.SetHealthErr(nil)
	e.b.SetErr(errors.New("no Dockerfile"))
	d3, err := e.d.Deploy(context.Background(), e.p.ID, "main")
	if err == nil || status(t, e, d3.ID).Status != "failed" || status(t, e, d1.ID).Status != "live" {
		t.Fatalf("build failure: %v %+v", err, d3)
	}
}

func TestConcurrentDeploysSerialize(t *testing.T) {
	e := setup(t)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if _, err := e.d.Deploy(context.Background(), e.p.ID, "main"); err != nil {
				t.Errorf("deploy: %v", err)
			}
		})
	}
	wg.Wait()
	all, err := e.d.Store.ListDeploys(e.p.ID, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	var live store.Deploy
	for _, d := range all {
		count[d.Status]++
		if d.Status == "live" {
			live = d
		}
	}
	if count["live"] != 1 || count["superseded"] != 4 || len(all) != 5 {
		t.Fatalf("statuses = %v", count)
	}
	if run := e.r.Running(); len(run) != 1 || run[0] != live.ContainerID {
		t.Fatalf("running = %v, want [%s]", run, live.ContainerID)
	}
	if s := served(t, e.d.Router, e.host); s != containerName(live) {
		t.Fatalf("route serves %q", s)
	}
}

func TestRollback(t *testing.T) {
	e := setup(t)
	d1 := deployOK(t, e)
	deployOK(t, e)
	builds := len(e.b.Requests())
	rb, err := e.d.Rollback(context.Background(), d1.ID)
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if rb.ID == d1.ID || rb.Status != "live" || rb.Image != d1.Image || rb.Commit != d1.Commit || rb.Ref != d1.Ref {
		t.Fatalf("rollback deploy = %+v", rb)
	}
	if n := len(e.b.Requests()); n != builds {
		t.Fatalf("builds = %d, want %d", n, builds)
	}
	if s := served(t, e.d.Router, e.host); s != containerName(rb) {
		t.Fatalf("route serves %q", s)
	}
	if run := e.r.Running(); len(run) != 1 {
		t.Fatalf("running = %v", run)
	}

	gone := status(t, e, d1.ID)
	gone.Image = ""
	if err := e.d.Store.UpdateDeploy(gone); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Rollback(context.Background(), d1.ID); !errors.Is(err, ErrImagePruned) || err.Error() != "image pruned" {
		t.Fatalf("pruned rollback err = %v", err)
	}
}

func TestPruneKeepsNewestTen(t *testing.T) {
	e := setup(t)
	var ds []store.Deploy
	for range 12 {
		ds = append(ds, deployOK(t, e))
	}
	removed := e.r.RemovedImages()
	if fmt.Sprint(removed) != fmt.Sprint([]string{ds[0].Image, ds[1].Image}) {
		t.Fatalf("removed = %v", removed)
	}
	if got := status(t, e, ds[0].ID).Image; got != "" {
		t.Fatalf("pruned deploy image = %q", got)
	}
	if _, err := e.d.Rollback(context.Background(), ds[0].ID); !errors.Is(err, ErrImagePruned) {
		t.Fatalf("rollback pruned: %v", err)
	}
	if _, err := e.d.Rollback(context.Background(), ds[2].ID); err != nil {
		t.Fatalf("rollback kept: %v", err)
	}
}

func TestRestore(t *testing.T) {
	e := setup(t)
	d := deployOK(t, e)
	// A deploy interrupted mid build, as after a crash.
	stuck, err := e.d.Store.CreateDeploy(store.Deploy{ProjectID: e.p.ID, Ref: "main", Status: "starting", ContainerID: "gone"})
	if err != nil {
		t.Fatal(err)
	}
	// The daemon restarts: the container is down and routes are empty.
	e.r.Kill(d.ContainerID)
	e.d.Router = proxy.NewRouter()

	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if s := served(t, e.d.Router, e.host); s != containerName(d) {
		t.Fatalf("route serves %q", s)
	}
	got := status(t, e, d.ID)
	if got.Status != "live" || got.ContainerID == d.ContainerID || got.Addr == d.Addr {
		t.Fatalf("restored deploy = %+v (was %+v)", got, d)
	}
	if run := e.r.Running(); len(run) != 1 || run[0] != got.ContainerID {
		t.Fatalf("running = %v", run)
	}
	if s := status(t, e, stuck.ID); s.Status != "failed" || s.Error != "interrupted by restart" {
		t.Fatalf("stuck = %+v", s)
	}

	// A running container is only re-routed, not restarted.
	e.d.Router = proxy.NewRouter()
	specs := len(e.r.Specs())
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatalf("restore 2: %v", err)
	}
	if len(e.r.Specs()) != specs || served(t, e.d.Router, e.host) != containerName(d) {
		t.Fatal("running container was not reused")
	}
}

// On a new box, or under an older hanrel.db, the images are gone: a live deploy
// says so instead of sleeping for ever, and nothing offers a rollback to one.
func TestRestoreWithoutImages(t *testing.T) {
	e := setup(t)
	d1 := deployOK(t, e)
	d2 := deployOK(t, e)
	e.r.LoseImage(d1.Image)
	if _, err := e.d.Rollback(context.Background(), d1.ID); !errors.Is(err, ErrImagePruned) {
		t.Fatalf("rollback to a missing image: %v", err)
	}
	e.r.LoseImage(d2.Image)

	// While its container is there it can run, so it stays live.
	e.d.Router = proxy.NewRouter()
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := status(t, e, d2.ID); got.Status != "live" || served(t, e.d.Router, e.host) == "" {
		t.Fatalf("with its container: %+v", got)
	}
	if got := status(t, e, d1.ID); got.Image != "" || got.Status != "superseded" {
		t.Fatalf("replaced deploy: %+v", got)
	}

	if err := func() error { e.r.Kill(d2.ContainerID); return e.r.Stop(context.Background(), d2.ContainerID) }(); err != nil {
		t.Fatal(err)
	}
	e.d.Router = proxy.NewRouter()
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := status(t, e, d2.ID)
	if got.Status != "failed" || got.Error != "its image is not on this server, deploy again" || got.Image != "" {
		t.Fatalf("live deploy without an image: %+v", got)
	}
	if e.d.Router.Nap(e.host) != "" || served(t, e.d.Router, e.host) != "" {
		t.Fatal("its host is asleep or served")
	}
	d3 := deployOK(t, e)
	if served(t, e.d.Router, e.host) != containerName(d3) {
		t.Fatal("deploying again does not bring it back")
	}
}

func TestRestoreRoutesUnhealthyLive(t *testing.T) {
	e := setup(t)
	d := deployOK(t, e)
	e.r.Kill(d.ContainerID)
	e.d.Router = proxy.NewRouter()
	e.r.SetHealthErr(errors.New("slow to warm"))
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatalf("restore: %v", err)
	}
	got := status(t, e, d.ID)
	if !e.d.Router.Has(e.host) || got.Status != "live" {
		t.Fatalf("route missing or status %s", got.Status)
	}
	if run := e.r.Running(); len(run) != 1 || run[0] != got.ContainerID {
		t.Fatalf("running = %v, want [%s]", run, got.ContainerID)
	}
	if s := served(t, e.d.Router, e.host); s != containerName(d) {
		t.Fatalf("route serves %q", s)
	}
}

func TestEnvInjectedNotLeaked(t *testing.T) {
	e := setup(t)
	e.setEnv(t, "VERSION", "2")
	e.setEnv(t, "TOKEN", "s3cret")
	e.b.Output = "echo TOKEN=s3cret\n"
	d1 := deployOK(t, e)
	s := e.r.Specs()[0]
	if s.Env["VERSION"] != "2" || s.Env["TOKEN"] != "s3cret" || s.Env["PORT"] != "3000" {
		t.Fatalf("env = %v", s.Env)
	}
	log, err := os.ReadFile(BuildLogPath(e.dataDir, d1.ID))
	if err != nil || strings.Contains(string(log), "s3cret") || !strings.Contains(string(log), "[redacted]") {
		t.Fatalf("build log %q: %v", log, err)
	}

	e.r.SetHealthErr(errors.New("health failed with TOKEN=s3cret"))
	d2, err := e.d.Deploy(context.Background(), e.p.ID, "main")
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("returned error leaks: %v", err)
	}
	got := status(t, e, d2.ID)
	if got.Status != "failed" || got.Error == "" || strings.Contains(got.Error, "s3cret") || strings.Contains(d2.Error, "s3cret") {
		t.Fatalf("stored error leaks: %+v", got)
	}

	vals, err := e.d.SecretValues(store.Deploy{ProjectID: e.p.ID, ServiceID: primary(t, e.d.Store, e.p.ID)})
	if err != nil || len(vals) != 3 { // two values and the action key
		t.Fatalf("secret values: %d %v", len(vals), err)
	}
}

func TestRunSpecHardened(t *testing.T) {
	e := setup(t)
	deployOK(t, e)
	s := e.r.Specs()[0]
	if *s.Limits != runtime.DefaultLimits || len(s.CapAdd) != 0 {
		t.Fatalf("spec = %+v", s)
	}
}

var (
	_ Builder = (*build.Builder)(nil)
	_ Runner  = (*runtime.Runtime)(nil)
	_ Builder = (*deploytest.Builder)(nil)
	_ Runner  = (*deploytest.Runner)(nil)
)

// The API returns a deploy record at once and runs it in the background.
func TestPrepareThenRun(t *testing.T) {
	e := setup(t)
	pending, err := e.d.Prepare(e.p.ID, "main")
	if err != nil || pending.ID == "" || pending.Status != "building" || pending.Ref != "main" {
		t.Fatalf("prepare = %+v, %v", pending, err)
	}
	if n := len(e.b.Requests()); n != 0 {
		t.Fatalf("prepare built %d times", n)
	}
	d1, err := e.d.Execute(context.Background(), pending)
	if err != nil || d1.ID != pending.ID || d1.Status != "live" {
		t.Fatalf("run = %+v, %v", d1, err)
	}
	deployOK(t, e)

	rb, err := e.d.PrepareRollback(context.Background(), d1.ID)
	if err != nil || rb.ID == d1.ID || rb.Status != "starting" || rb.Image != d1.Image || rb.ProjectID != e.p.ID {
		t.Fatalf("prepare rollback = %+v, %v", rb, err)
	}
	builds := len(e.b.Requests())
	if rb, err = e.d.Execute(context.Background(), rb); err != nil || rb.Status != "live" {
		t.Fatalf("run rollback = %+v, %v", rb, err)
	}
	if n := len(e.b.Requests()); n != builds {
		t.Fatalf("rollback built")
	}
	if s := served(t, e.d.Router, e.host); s != containerName(rb) {
		t.Fatalf("route serves %q", s)
	}

	e.b.SetErr(errors.New("boom"))
	bad, err := e.d.Prepare(e.p.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Execute(context.Background(), bad); err == nil || status(t, e, bad.ID).Status != "failed" {
		t.Fatalf("failed build: %v %+v", err, status(t, e, bad.ID))
	}
}

// Deploys are immutable: each one runs with the env sealed when it was made.
func TestEnvSnapshotPerDeploy(t *testing.T) {
	e := setup(t)
	e.setEnv(t, "VERSION", "one1")
	d1 := deployOK(t, e)
	e.setEnv(t, "VERSION", "two2")
	d2 := deployOK(t, e)
	rb, err := e.d.Rollback(context.Background(), d1.ID)
	if err != nil {
		t.Fatal(err)
	}
	specs := e.r.Specs()
	if len(specs) != 3 || specs[0].Env["VERSION"] != "one1" || specs[1].Env["VERSION"] != "two2" || specs[2].Env["VERSION"] != "one1" {
		t.Fatalf("env per run = %v / %v / %v", specs[0].Env, specs[1].Env, specs[2].Env)
	}
	for _, d := range []store.Deploy{d1, d2, rb} {
		if len(status(t, e, d.ID).Env["VERSION"]) == 0 {
			t.Fatalf("deploy %s has no sealed snapshot", d.ID)
		}
	}
	if string(status(t, e, rb.ID).Env["VERSION"]) != string(status(t, e, d1.ID).Env["VERSION"]) {
		t.Fatal("rollback did not copy the target's sealed snapshot")
	}

	vals, err := e.d.SecretValues(status(t, e, d1.ID))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, v := range vals {
		got[string(v)] = true
	}
	if !got["one1"] || !got["two2"] {
		t.Fatalf("secret values miss the snapshot or current env: %v", got)
	}

	// Restore reruns the live deploy with its own snapshot, not the current env.
	e.setEnv(t, "VERSION", "three")
	e.r.Kill(status(t, e, rb.ID).ContainerID)
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	specs = e.r.Specs()
	if got := specs[len(specs)-1].Env["VERSION"]; got != "one1" {
		t.Fatalf("restored VERSION = %q", got)
	}
}

func TestBuildTimeout(t *testing.T) {
	e := setup(t)
	e.d.BuildTimeout = 50 * time.Millisecond
	e.b.Block = make(chan struct{}) // never closed: the build hangs
	d, err := e.d.Deploy(context.Background(), e.p.ID, "main")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("deploy err = %v, want a build timeout", err)
	}
	if got := status(t, e, d.ID); got.Status != "failed" || !strings.Contains(got.Error, "timed out") {
		t.Fatalf("deploy = %+v", got)
	}
	// The project lock was released: the next deploy runs.
	e.b.Block = nil
	done := make(chan error, 1)
	go func() { _, err := e.d.Deploy(context.Background(), e.p.ID, "main"); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("next deploy: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("project lock still held after the build timed out")
	}
}

func TestPrepareCreatesBuildLog(t *testing.T) {
	e := setup(t)
	d, err := e.d.Prepare(e.p.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(BuildLogPath(e.dataDir, d.ID))
	if err != nil || fi.Mode().Perm() != 0o600 || fi.Size() != 0 {
		t.Fatalf("build log after Prepare: %v %v", fi, err)
	}
	if _, err := e.d.Execute(context.Background(), d); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if b, err := os.ReadFile(BuildLogPath(e.dataDir, d.ID)); err != nil || !strings.Contains(string(b), "building") {
		t.Fatalf("build log = %q %v", b, err)
	}
}

// Failed deploys and rollback rows that reuse an image take no slot: the
// newest ten distinct images that went live are kept.
func TestPruneCountsDistinctLiveImages(t *testing.T) {
	e := setup(t)
	good := []store.Deploy{deployOK(t, e)}
	e.r.SetHealthErr(errors.New("not healthy"))
	var failed []store.Deploy
	for range 5 {
		d, err := e.d.Deploy(context.Background(), e.p.ID, "main")
		if err == nil {
			t.Fatal("want failure")
		}
		failed = append(failed, d)
	}
	e.r.SetHealthErr(nil)
	for range 9 {
		good = append(good, deployOK(t, e))
	}
	if _, err := e.d.Rollback(context.Background(), good[4].ID); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	removed := e.r.RemovedImages()
	if slices.Contains(removed, good[0].Image) {
		t.Fatalf("oldest of ten good images pruned: removed = %v", removed)
	}
	for _, f := range failed {
		if f.Image == "" || !slices.Contains(removed, f.Image) {
			t.Fatalf("failed deploy image %q not pruned: removed = %v", f.Image, removed)
		}
	}
	if _, err := e.d.Rollback(context.Background(), good[0].ID); err != nil {
		t.Fatalf("rollback to the oldest kept image: %v", err)
	}
	// An eleventh distinct live image pushes out the oldest one not live.
	deployOK(t, e)
	if got := e.r.RemovedImages(); !slices.Contains(got, good[1].Image) || slices.Contains(got, good[0].Image) {
		t.Fatalf("removed after 11 images = %v", got)
	}
}

func TestRestoreStopsOrphans(t *testing.T) {
	e := setup(t)
	d1 := deployOK(t, e)
	e.r.SetHealthErr(errors.New("not healthy"))
	if _, err := e.d.Deploy(context.Background(), e.p.ID, "main"); err == nil {
		t.Fatal("want failure")
	}
	e.r.SetHealthErr(nil)
	d3 := deployOK(t, e)
	// A crash between Run and recording the container: the deploy has no
	// ContainerID, but its container runs under its name.
	stuck, err := e.d.Store.CreateDeploy(store.Deploy{ProjectID: e.p.ID, Ref: "main", Status: "starting", Image: "hanrel/app:x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.r.Run(context.Background(), runtime.RunSpec{Name: containerName(stuck)}); err != nil {
		t.Fatal(err)
	}
	// Containers of superseded and failed deploys that survived a crash
	// (the drain stop never ran, or the failed container's stop failed).
	old, err := e.r.Run(context.Background(), runtime.RunSpec{Name: "old"})
	if err != nil {
		t.Fatal(err)
	}
	d1.Status, d1.ContainerID = "superseded", old.ID
	if err := e.d.Store.UpdateDeploy(d1); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatalf("restore: %v", err)
	}
	live := status(t, e, d3.ID)
	if run := e.r.Running(); len(run) != 1 || run[0] != live.ContainerID {
		t.Fatalf("running = %v, want only the live %s", run, live.ContainerID)
	}
	if s := served(t, e.d.Router, e.host); s != containerName(d3) {
		t.Fatalf("route serves %q", s)
	}
}

func TestRestoreHealthConcurrent(t *testing.T) {
	e := setup(t)
	for i := range 12 {
		p, err := e.d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: fmt.Sprintf("app%d", i), RepoURL: "https://example.com/app.git"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.d.Deploy(context.Background(), p.ID, "main"); err != nil {
			t.Fatal(err)
		}
	}
	e.d.Router = proxy.NewRouter()
	e.r.SetHealthDelay(200 * time.Millisecond)
	start := time.Now()
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if n := e.r.MaxConcurrentHealth(); n < 2 || n > 8 {
		t.Fatalf("max concurrent health checks = %d, want 2 to 8", n)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("restore took %v, health checks look serial", el)
	}
	for i := range 12 {
		if !e.d.Router.Has(fmt.Sprintf("app%d.example.test", i)) {
			t.Fatalf("app%d not routed", i)
		}
	}
}

func TestSecretsHash(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	env := map[string]string{"A": "1", "B": "2", "C": "3"}
	h := secretsHash(key, "p_1", env)
	for range 20 { // map iteration order varies run to run
		if got := secretsHash(key, "p_1", map[string]string{"C": "3", "A": "1", "B": "2"}); got != h {
			t.Fatalf("unstable: %s != %s", got, h)
		}
	}
	if b, err := hex.DecodeString(h); err != nil || len(b) != 32 {
		t.Fatalf("not 64 hex: %q", h)
	}
	if secretsHash(key, "p_1", map[string]string{"A": "1", "B": "x", "C": "3"}) == h {
		t.Error("hash did not change with a value")
	}
	if secretsHash(key, "p_2", env) == h {
		t.Error("same hash for two projects")
	}
	if secretsHash([]byte("another key, another key, another"), "p_1", env) == h {
		t.Error("same hash under two keys")
	}
	msg := "hanrel-secrets-hash\x00p_1A\x001\x00B\x002\x00C\x003\x00"
	plain := sha256.Sum256([]byte(msg))
	if h == hex.EncodeToString(plain[:]) {
		t.Error("hash is a plain sha256, want an HMAC")
	}
	if h == hmacHex(key, msg) {
		t.Error("hash is an HMAC under the master key itself, want an HKDF subkey")
	}
	if h != hmacHex(subkey(key, "hanrel secrets hash v1"), msg) {
		t.Error("hash is not an HMAC under the secrets subkey")
	}
}

func hmacHex(key []byte, msg string) string {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

// The two HMAC subkeys differ from each other and from the master key, which
// stays the AES-GCM key.
func TestSubkeys(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	c, s := subkey(key, "hanrel cache key v1"), subkey(key, "hanrel secrets hash v1")
	if len(c) != 32 || len(s) != 32 || bytes.Equal(c, s) || bytes.Equal(c, key) || bytes.Equal(s, key) {
		t.Fatalf("subkeys cache=%x secrets=%x master=%x", c, s, key)
	}
	if got := cacheKey(key, "proj-a"); got != hmacHex(c, "hanrel-cache-key\x00proj-a")[:32] || got == hmacHex(key, "hanrel-cache-key\x00proj-a")[:32] {
		t.Fatalf("cache key %q is not an HMAC under the cache subkey", got)
	}
}

func TestDeployPassesBuildEnv(t *testing.T) {
	e := setup(t)
	e.setEnv(t, "K", "v")
	deployOK(t, e)
	reqs := e.b.Requests()
	r := reqs[len(reqs)-1]
	if len(r.Env) != 3 || r.Env["K"] != "v" || r.Env[store.EnvSelfName] != "production" || r.Env[store.EnvSelfURL] != "https://app.example.test" || r.CacheKey != cacheKey(e.d.Key, e.p.ID) {
		t.Fatalf("request env %v, cache key %q (project %q)", r.Env, r.CacheKey, e.p.ID)
	}
	if b, err := hex.DecodeString(r.SecretsHash); err != nil || len(b) != 32 {
		t.Fatalf("secrets hash %q is not 64 hex", r.SecretsHash)
	}
	if r.SecretsHash != secretsHash(e.d.Key, e.p.ID, r.Env) {
		t.Fatal("secrets hash does not match the env")
	}
}

// The cache key is unguessable without the master key: not the project ID,
// different per project, different per master key, and a valid build cache key.
func TestCacheKeyIsUnguessable(t *testing.T) {
	key := make([]byte, 32)
	a, b := cacheKey(key, "proj-a"), cacheKey(key, "proj-b")
	other := cacheKey(append([]byte{1}, key[1:]...), "proj-a")
	valid := regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)
	for _, k := range []string{a, b, other} {
		if len(k) != 32 || !valid.MatchString(k) {
			t.Fatalf("cache key %q: want 32 chars matching %s", k, valid)
		}
	}
	if a == b || a == other || a == "proj-a" || strings.Contains(a, "proj") {
		t.Fatalf("keys a=%q b=%q other=%q", a, b, other)
	}
	if a != cacheKey(key, "proj-a") {
		t.Fatal("cache key is not stable")
	}
	e := setup(t)
	deployOK(t, e)
	reqs := e.b.Requests()
	if got := reqs[len(reqs)-1].CacheKey; got == e.p.ID || got != cacheKey(e.d.Key, e.p.ID) {
		t.Fatalf("deploy cache key %q (project %q)", got, e.p.ID)
	}
}

// Everything a real egress error can carry that a team must not see.
var errNoEgress = errors.New("table inet hanrel_host_egress, /run/user/997: run sudo systemctl reload-or-restart hanrel-egress")

// A missing egress table refuses builds and container starts; the live
// deploy keeps serving.
func TestEgressRefusesBuildAndRun(t *testing.T) {
	e := setup(t)
	var calls int
	e.d.Egress = func(context.Context) error { calls++; return nil }
	d1 := deployOK(t, e)
	if calls != 2 { // before the build and before the container start
		t.Fatalf("egress checked %d times, want 2", calls)
	}
	builds, specs := len(e.b.Requests()), len(e.r.Specs())
	e.d.Egress = func(context.Context) error { return errNoEgress }

	d2, err := e.d.Deploy(context.Background(), e.p.ID, "main")
	if err == nil || err.Error() != ErrPaused.Error() {
		t.Fatalf("deploy err = %v", err)
	}
	if got := status(t, e, d2.ID); got.Status != "failed" || got.Error != ErrPaused.Error() {
		t.Fatalf("stored = %+v", got)
	}
	if log, err := os.ReadFile(BuildLogPath(e.d.DataDir, d2.ID)); err != nil || strings.Contains(string(log), "egress") {
		t.Fatalf("build log %q %v", log, err)
	}
	if n := len(e.b.Requests()); n != builds {
		t.Fatalf("builder saw %d new requests", n-builds)
	}
	rb, err := e.d.Rollback(context.Background(), d1.ID)
	if err == nil || err.Error() != ErrPaused.Error() {
		t.Fatalf("rollback err = %v", err)
	}
	if got := status(t, e, rb.ID); got.Status != "failed" || got.ContainerID != "" || got.Error != ErrPaused.Error() {
		t.Fatalf("rollback stored = %+v", got)
	}
	if n := len(e.r.Specs()); n != specs {
		t.Fatalf("runner started %d new containers", n-specs)
	}
	if got := status(t, e, d1.ID); got.Status != "live" {
		t.Fatalf("d1 = %+v", got)
	}
	if s := served(t, e.d.Router, e.host); s != containerName(d1) {
		t.Fatalf("route serves %q", s)
	}
	if run := e.r.Running(); len(run) != 1 {
		t.Fatalf("running = %v", run)
	}
}

// orderRunner records EnsureNetwork and Run in one log with the egress checks.
type orderRunner struct {
	*deploytest.Runner
	log *[]string
}

func (o orderRunner) EnsureNetwork(ctx context.Context, name string) error {
	*o.log = append(*o.log, "network")
	return o.Runner.EnsureNetwork(ctx, name)
}

func (o orderRunner) Run(ctx context.Context, s runtime.RunSpec) (runtime.Container, error) {
	*o.log = append(*o.log, "run")
	return o.Runner.Run(ctx, s)
}

// The start time check runs after EnsureNetwork (a new bridge exists by
// then) and right before Run.
func TestEgressCalledAfterNetwork(t *testing.T) {
	e := setup(t)
	var log []string
	e.d.Runner = orderRunner{Runner: e.r, log: &log}
	e.d.Egress = func(context.Context) error { log = append(log, "egress"); return nil }
	deployOK(t, e)
	if want := []string{"egress", "network", "egress", "run"}; !slices.Equal(log, want) {
		t.Fatalf("order = %v, want %v", log, want)
	}
}

// A rollback accepted (PrepareRollback) but still queued behind another
// deploy keeps its image: that deploy's prune must not remove it.
func TestPruneKeepsQueuedRollbackImage(t *testing.T) {
	e := setup(t)
	var ds []store.Deploy
	for range 10 {
		ds = append(ds, deployOK(t, e))
	}
	rb, err := e.d.PrepareRollback(context.Background(), ds[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	deployOK(t, e) // an eleventh live image: ds[0] falls out of the newest ten
	if removed := e.r.RemovedImages(); slices.Contains(removed, ds[0].Image) {
		t.Fatalf("queued rollback image pruned: removed = %v", removed)
	}
	if got := status(t, e, rb.ID).Image; got != ds[0].Image {
		t.Fatalf("queued rollback image cleared: %q", got)
	}
	got, err := e.d.Execute(context.Background(), rb)
	if err != nil || got.Status != "live" {
		t.Fatalf("execute queued rollback: %+v %v", got, err)
	}
}

// A deploy that finishes after WaitDrains (a slow shutdown) stops the old
// container itself instead of scheduling a drain nobody waits for.
func TestDrainAfterWaitDrains(t *testing.T) {
	e := setup(t)
	e.d.DrainDelay = 50 * time.Millisecond
	deployOK(t, e)
	e.d.WaitDrains()
	d2 := deployOK(t, e)
	if run := e.r.Running(); len(run) != 1 || run[0] != d2.ContainerID {
		t.Fatalf("running = %v, want only %s", run, d2.ContainerID)
	}
}

func TestDeployUsesTeamScope(t *testing.T) {
	e := setup(t)
	team, err := e.d.Store.CreateTeam("other")
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.d.Store.CreateProject(store.Project{TeamID: team, Name: "other", RepoURL: "https://example.com/other.git"})
	if err != nil {
		t.Fatal(err)
	}
	e.p = p
	deployOK(t, e)
	want := build.Scope{Kind: build.ScopeTeam, ID: team}
	if got := e.b.Requests()[0].Scope; got != want {
		t.Fatalf("Scope = %+v, want %+v", got, want)
	}
}

func TestDeployRedactsToken(t *testing.T) {
	e := setup(t)
	const tok = "ghs_deploytesttoken0123456789"
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
	p, err := e.d.Store.LinkRepo(store.DefaultTeam, e.p.ID, github.Repo{ID: 42, Owner: "acme", Name: "web", Installation: 7}, true)
	if err != nil {
		t.Fatal(err)
	}
	var asked []int64
	e.d.Tokens = func(_ context.Context, p store.Project) (string, error) {
		asked = append(asked, p.GitHubRepoID)
		return tok, nil
	}
	e.b.Output = "fetch with " + tok + " and Authorization: Basic " + basic + "\n"
	e.b.SetErr(errors.New("git said " + tok + " / " + basic))
	sha := strings.Repeat("ab", 20)
	dep, err := e.d.Deploy(context.Background(), p.ID, sha)
	if err == nil {
		t.Fatal("deploy succeeded")
	}
	req := e.b.Requests()[0]
	if req.GitToken != tok || req.Ref != sha || req.WantCommit != sha || !slices.Equal(asked, []int64{42}) {
		t.Fatalf("request token %t ref %q want %q asked %v", req.GitToken == tok, req.Ref, req.WantCommit, asked)
	}
	got := status(t, e, dep.ID)
	log, rerr := os.ReadFile(BuildLogPath(e.dataDir, dep.ID))
	if rerr != nil {
		t.Fatal(rerr)
	}
	for name, s := range map[string]string{"returned error": err.Error(), "stored error": got.Error, "build log": string(log)} {
		if strings.Contains(s, tok) || strings.Contains(s, basic) || !strings.Contains(s, "[redacted]") {
			t.Errorf("%s not redacted: %q", name, s)
		}
	}

	// A branch deploy of a linked project gets the token but no WantCommit;
	// an unlinked project never asks for a token.
	e.b.SetErr(nil)
	if _, err := e.d.Deploy(context.Background(), p.ID, "main"); err != nil {
		t.Fatal(err)
	}
	if req := e.b.Requests()[1]; req.GitToken != tok || req.WantCommit != "" {
		t.Fatalf("branch deploy: token %t want %q", req.GitToken == tok, req.WantCommit)
	}
	other, err := e.d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "plain", RepoURL: "https://example.com/plain.git"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Deploy(context.Background(), other.ID, sha); err != nil {
		t.Fatal(err)
	}
	if req := e.b.Requests()[2]; req.GitToken != "" || req.WantCommit != "" || len(asked) != 2 {
		t.Fatalf("unlinked project: token %t want %q asked %v", req.GitToken != "", req.WantCommit, asked)
	}

	// A token failure fails the deploy before any build.
	e.d.Tokens = func(context.Context, store.Project) (string, error) { return "", errors.New("installation suspended") }
	dep, err = e.d.Deploy(context.Background(), p.ID, sha)
	if err == nil || !strings.Contains(dep.Error, "installation suspended") || len(e.b.Requests()) != 3 {
		t.Fatalf("token failure: %v %+v builds %d", err, dep, len(e.b.Requests()))
	}
}

// A failed build says what failed and which command shows the log, without the
// values hanrel knows.
func TestBuildFailureSaysWhy(t *testing.T) {
	e := setup(t)
	e.setEnv(t, "TOKEN", "s3cr3t-value ")
	e.b.Output = "#9 [build 5/6] RUN npm run build\n#9 0.214 Error: no access with s3cr3t-value \n#9 0.300 npm error code 1\n#9 ERROR: process \"npm run build\" did not complete successfully: exit code: 1\nERROR: failed to solve: exit code: 1\n"
	e.b.SetErr(fmt.Errorf("%w: exit status 1", build.ErrBuildx))
	dep, err := e.d.Deploy(t.Context(), e.p.ID, "main")
	want := "build: Error: no access with [redacted]: docker buildx build: exit status 1; for the build log: hanrel logs " + dep.ID + " --build"
	if err == nil || err.Error() != want || status(t, e, dep.ID).Error != want {
		t.Errorf("error %v\nwant  %s", err, want)
	}
	// An error of hanrel's own says it all already.
	e.b.SetErr(errors.New("no Dockerfile"))
	if _, err := e.d.Deploy(t.Context(), e.p.ID, "main"); err == nil || err.Error() != "build: no Dockerfile" {
		t.Errorf("error %v", err)
	}
}

// What a repo holds can fail its own deploy, never the process.
func TestBuildPanicFailsTheDeploy(t *testing.T) {
	e := setup(t)
	live := deployOK(t, e)
	e.setEnv(t, "TOKEN", "s3cr3t-value")
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	good := e.d.Builder
	e.d.Builder = blockingBuilder{Builder: good, build: func(context.Context, build.Request) (build.Result, error) {
		panic("with s3cr3t-value")
	}}
	dep, err := e.d.Deploy(t.Context(), e.p.ID, "main")
	if err == nil || status(t, e, dep.ID).Status != "failed" || dep.Error != "build: hanrel ran into an internal error; the server's log has the details" {
		t.Errorf("%v, %+v", err, dep)
	}
	if out := log.String(); !strings.Contains(out, dep.ID) || !strings.Contains(out, "TestBuildPanicFailsTheDeploy") || strings.Contains(out, "s3cr3t-value") {
		t.Errorf("the log lacks the stack or has a secret:\n%s", out)
	}
	e.d.Builder = good
	if status(t, e, live.ID).Status != "live" {
		t.Error("the live deploy is gone")
	}
	deployOK(t, e) // nothing is left locked
}

// The error of a fork build is public. One that had env says nothing it printed,
// which could be a value the redactor does not recognise.
func TestForkBuildFailureKeepsOutput(t *testing.T) {
	for _, env := range []bool{false, true} {
		e := setup(t)
		if env {
			on := true
			_, tok, err := e.d.Store.CreateToken(store.Token{TeamID: store.DefaultTeam})
			if err != nil {
				t.Fatal(err)
			}
			e.setPreviewEnv(t, "K", "pv-secret")
			if _, err := e.d.Store.ChangeProject(store.Actor{TokenID: tok.ID, TeamID: tok.TeamID}, e.p.ID, store.ProjectChange{ForkPreviewEnv: &on}); err != nil {
				t.Fatal(err)
			}
		}
		e.b.Output = "#9 0.2 Error: cHYtc2VjcmV0\n#9 ERROR: exit code: 1\n"
		e.b.SetErr(fmt.Errorf("%w: exit status 1", build.ErrBuildx))
		deps, err := e.d.PreparePreview(t.Context(), e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat", PR: 5, Fork: true}, SHA: strings.Repeat("b", 40), FetchRef: "refs/pull/5/head"})
		if err != nil {
			t.Fatal(err)
		}
		dep, _ := e.d.Execute(t.Context(), deps[0])
		if dep.Status != "failed" || strings.Contains(dep.Error, "cHYtc2VjcmV0") == env || !strings.Contains(dep.Error, "hanrel logs "+dep.ID+" --build") {
			t.Errorf("with env %v: %q", env, dep.Error)
		}
	}
}

// primary is the ID of a project's primary service.
func primary(t *testing.T, st *store.Store, projectID string) string {
	t.Helper()
	svc, err := st.PrimaryService(projectID)
	if err != nil {
		t.Fatal(err)
	}
	return svc.ID
}
