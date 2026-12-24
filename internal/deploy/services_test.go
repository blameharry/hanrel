package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

func (e env) service(t *testing.T, name string, c store.ServiceConfig) store.Service {
	t.Helper()
	return e.typed(t, name, store.TypeWeb, c)
}

func (e env) typed(t *testing.T, name, typ string, c store.ServiceConfig) store.Service {
	t.Helper()
	svc, err := e.d.Store.CreateService(store.Service{ProjectID: e.p.ID, Name: name, Type: typ, Config: c})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func (e env) deployService(t *testing.T, svc store.Service) store.Deploy {
	t.Helper()
	dep, err := e.d.PrepareService(svc, "main")
	if err == nil {
		dep, err = e.d.Execute(context.Background(), dep)
	}
	if err != nil {
		t.Fatal(err)
	}
	return dep
}

// Two services of a project have their own hosts, live deploys and images.
func TestServicesDeployIndependently(t *testing.T) {
	e := setup(t)
	web := deployOK(t, e)
	api := e.service(t, "api", store.ServiceConfig{Port: 4000})
	a1 := e.deployService(t, api)
	if got := served(t, e.d.Router, e.host); got != containerName(web) {
		t.Fatalf("primary serves %q", got)
	}
	if got := served(t, e.d.Router, "app-api.example.test"); got != containerName(a1) {
		t.Fatalf("api serves %q", got)
	}
	a2 := e.deployService(t, api)
	if got := served(t, e.d.Router, "app-api.example.test"); got != containerName(a2) {
		t.Fatalf("api serves %q after its second deploy", got)
	}
	if status(t, e, web.ID).Status != "live" || status(t, e, a1.ID).Status != "superseded" || len(e.r.Running()) != 2 {
		t.Fatalf("web %s, a1 %s, %d running", status(t, e, web.ID).Status, status(t, e, a1.ID).Status, len(e.r.Running()))
	}
	// Both come back after a restart, each on its own host.
	for _, id := range e.r.Running() {
		e.r.Kill(id)
	}
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if served(t, e.d.Router, e.host) != containerName(web) || served(t, e.d.Router, "app-api.example.test") != containerName(a2) {
		t.Fatal("restore did not route both services")
	}
}

// A deploy runs, restores and rolls back with the config it was made with.
func TestDeployKeepsItsConfig(t *testing.T) {
	e := setup(t)
	old := store.ServiceConfig{Port: 4000, Command: []string{"old"}, CPUMillis: 250, MemoryMB: 128, PIDs: 64}
	api := e.service(t, "api", old)
	d1 := e.deployService(t, api)
	last := func() runtime.RunSpec { s := e.r.Specs(); return s[len(s)-1] }
	check := func(when string) {
		t.Helper()
		s := last()
		if s.Port != 4000 || !slices.Equal(s.Entrypoint, []string{"old"}) || *s.Limits != (runtime.Limits{NanoCPUs: 250e6, MemoryBytes: 128 << 20, PIDs: 64}) {
			t.Fatalf("%s: spec = %+v limits %+v", when, s, s.Limits)
		}
	}
	check("deploy")
	if err := e.d.Store.SetServiceConfig(api, store.ServiceConfig{Port: 5000}); err != nil {
		t.Fatal(err)
	}
	e.r.Kill(e.r.Running()[0])
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	check("restore")
	api, _ = e.d.Store.GetService(e.p.ID, "api")
	e.deployService(t, api)
	if s := last(); s.Port != 5000 || len(s.Entrypoint) != 0 || *s.Limits != runtime.DefaultLimits {
		t.Fatalf("new deploy: spec = %+v", s)
	}
	if _, err := e.d.Rollback(context.Background(), d1.ID); err != nil {
		t.Fatal(err)
	}
	check("rollback")
}

func TestDeleteService(t *testing.T) {
	e := setup(t)
	web := deployOK(t, e)
	api := e.service(t, "api", store.ServiceConfig{})
	dep := e.deployService(t, api)
	queued, err := e.d.PrepareService(api, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.DeleteService(context.Background(), api, false); err != nil {
		t.Fatal(err)
	}
	if served(t, e.d.Router, "app-api.example.test") != "" || len(e.r.Running()) != 1 || !slices.Contains(e.r.RemovedImages(), dep.Image) {
		t.Fatalf("leftovers: %d running, removed %v", len(e.r.Running()), e.r.RemovedImages())
	}
	if served(t, e.d.Router, e.host) != containerName(web) {
		t.Fatal("the primary service went with it")
	}
	if _, err := e.d.Execute(context.Background(), queued); err == nil || !strings.Contains(err.Error(), ErrServiceDeleted.Error()) {
		t.Fatalf("a queued deploy of a deleted service: %v", err)
	}
	if _, err := e.d.PrepareRollback(context.Background(), dep.ID); !errors.Is(err, ErrImagePruned) && !errors.Is(err, ErrServiceDeleted) {
		t.Fatalf("rollback: %v", err)
	}
	if err := e.d.Restore(context.Background()); err != nil || len(e.r.Running()) != 1 {
		t.Fatalf("restore: %v, %d running", err, len(e.r.Running()))
	}
}

// Deleting a service cancels its running build, which never goes live.
func TestDeleteServiceDuringBuild(t *testing.T) {
	e := setup(t)
	api := e.service(t, "api", store.ServiceConfig{})
	e.b.Block = make(chan struct{})
	dep, err := e.d.PrepareService(api, "main")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := e.d.Execute(context.Background(), dep); done <- err }()
	for len(e.b.Requests()) == 0 {
		time.Sleep(time.Millisecond)
	}
	if err := e.d.DeleteService(context.Background(), api, false); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), ErrServiceDeleted.Error()) {
		t.Fatalf("build of a deleted service: %v", err)
	}
	if got := status(t, e, dep.ID); got.Status != "failed" || len(e.r.Running()) != 0 {
		t.Fatalf("deploy = %+v", got)
	}
}

// Private services and workers publish no port and get no host; everything
// but a worker has its name on the project network.
func TestPrivateAndWorker(t *testing.T) {
	e := setup(t)
	deployOK(t, e)
	last := func() runtime.RunSpec { s := e.r.Specs(); return s[len(s)-1] }
	if s := last(); !slices.Equal(s.Aliases, []string{"web"}) || s.Port != 3000 {
		t.Fatalf("web spec = %+v", s)
	}
	api := e.typed(t, "api", store.TypePrivate, store.ServiceConfig{Port: 4000})
	a1 := e.deployService(t, api)
	if s := last(); s.Port != 0 || s.Env["PORT"] != "4000" || !slices.Equal(s.Aliases, []string{"api"}) || s.Network != "hanrel-app" || a1.Addr != "" {
		t.Fatalf("private spec = %+v", s)
	}
	jobs := e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{})
	e.deployService(t, jobs)
	if s := last(); s.Port != 0 || len(s.Aliases) != 0 || s.Env["PORT"] != "" {
		t.Fatalf("worker spec = %+v", s)
	}
	for _, h := range []string{"app-api.example.test", "app-jobs.example.test"} {
		if e.d.Router.Has(h) {
			t.Fatalf("%s is routed", h)
		}
	}
	// A restart leaves running ones alone, and a failed deploy keeps the old one.
	n := len(e.r.Specs())
	if err := e.d.Restore(context.Background()); err != nil || len(e.r.Specs()) != n {
		t.Fatalf("restore: %v, %d new containers", err, len(e.r.Specs())-n)
	}
	e.r.SetHealthErr(errors.New("nothing listens"))
	dep, _ := e.d.PrepareService(api, "main")
	if _, err := e.d.Execute(context.Background(), dep); err == nil {
		t.Fatal("an unhealthy private service went live")
	}
	if status(t, e, a1.ID).Status != "live" || len(e.r.Running()) != 3 {
		t.Fatalf("a1 %s, %d running", status(t, e, a1.ID).Status, len(e.r.Running()))
	}
}

// Two containers never share a disk: the old one stops first and comes back,
// routed, when the new one fails.
func TestDiskDeploy(t *testing.T) {
	e := setup(t)
	const host = "app-files.example.test"
	svc := e.service(t, "files", store.ServiceConfig{DiskPath: "/data"})
	d1 := e.deployService(t, svc)
	d2 := e.deployService(t, svc)
	if e.r.SharedDisk() || served(t, e.d.Router, host) != containerName(d2) || len(e.r.Running()) != 1 {
		t.Fatalf("shared %v, serves %q", e.r.SharedDisk(), served(t, e.d.Router, host))
	}
	spec := e.r.Specs()[0]
	if spec.Volume == nil || spec.Volume.Path != "/data" || spec.Volume.Name != "hanrel-disk-"+svc.ID {
		t.Fatalf("volume = %+v", spec.Volume)
	}

	e.r.SetHealthErr(errors.New("boom"))
	dep, _ := e.d.PrepareService(svc, "main")
	if _, err := e.d.Execute(context.Background(), dep); err == nil {
		t.Fatal("unhealthy deploy went live")
	}
	if e.r.SharedDisk() || served(t, e.d.Router, host) != containerName(d2) || status(t, e, d2.ID).Status != "live" {
		t.Fatalf("after a failed health check: shared %v, serves %q", e.r.SharedDisk(), served(t, e.d.Router, host))
	}
	e.r.SetHealthErr(nil)
	if _, err := e.d.Rollback(context.Background(), d1.ID); err != nil || e.r.SharedDisk() {
		t.Fatalf("rollback: %v, shared %v", err, e.r.SharedDisk())
	}

	// If the old one cannot come back either, its address is not served: it may
	// belong to another container by now.
	e.r.SetRunErr(errors.New("no space"))
	dep, _ = e.d.PrepareService(svc, "main")
	if _, err := e.d.Execute(context.Background(), dep); err == nil {
		t.Fatal("deploy with a failing daemon went live")
	}
	w := httptest.NewRecorder()
	e.d.Router.ServeHTTP(w, httptest.NewRequest("GET", "http://"+host+"/", nil))
	if w.Code != 503 {
		t.Fatalf("a down service answers %d, want 503", w.Code)
	}
	e.r.SetRunErr(nil)
	if err := e.d.Restore(context.Background()); err != nil || served(t, e.d.Router, host) == "" {
		t.Fatalf("restore after the outage: %v", err)
	}
}

// A preview gets its own disk, deleted when it closes.
func TestPreviewDisk(t *testing.T) {
	e := setup(t)
	web, _ := e.d.Store.PrimaryService(e.p.ID)
	if err := e.d.Store.SetServiceConfig(web, store.ServiceConfig{DiskPath: "/data"}); err != nil {
		t.Fatal(err)
	}
	deployOK(t, e)
	dep, err := prepareOne(e.d, e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: strings.Repeat("a", 40)})
	if err == nil {
		dep, err = e.d.Execute(context.Background(), dep)
	}
	if err != nil {
		t.Fatal(err)
	}
	specs := e.r.Specs()
	prod, pv := specs[0].Volume.Name, specs[1].Volume.Name
	if prod == pv || e.r.SharedDisk() || !slices.Equal(specs[1].Aliases, []string{"web"}) {
		t.Fatalf("volumes %s and %s, preview aliases %v", prod, pv, specs[1].Aliases)
	}
	if err := e.d.TeardownPreview(context.Background(), dep.PreviewID); err != nil {
		t.Fatal(err)
	}
	hasProd, _ := e.r.VolumeExists(context.Background(), prod)
	if hasPv, _ := e.r.VolumeExists(context.Background(), pv); hasPv || !hasProd {
		t.Fatalf("after teardown: preview disk %v, production disk %v", hasPv, hasProd)
	}
}

// A replaced container is stopped only once its open requests have ended, or
// after its drain limit, or at once when hanrel shuts down.
func TestGracefulDrain(t *testing.T) {
	for name, tc := range map[string]struct {
		drainSeconds int
		finish       func(e env, release chan struct{})
	}{
		"request ends": {0, func(_ env, release chan struct{}) { close(release) }},
		"limit":        {1, func(env, chan struct{}) {}},
		"shutdown":     {0, func(e env, _ chan struct{}) { e.d.WaitDrains() }},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.d.DrainDelay = time.Millisecond
			web, _ := e.d.Store.PrimaryService(e.p.ID)
			if err := e.d.Store.SetServiceConfig(web, store.ServiceConfig{DrainSeconds: tc.drainSeconds}); err != nil {
				t.Fatal(err)
			}
			d1 := deployOK(t, e)
			release, started := make(chan struct{}), make(chan struct{})
			slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(started); <-release }))
			t.Cleanup(slow.Close)
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})
			// The live container's address becomes a slow server's.
			d1.Addr = slow.Listener.Addr().String()
			if err := e.d.Store.UpdateDeploy(d1); err != nil {
				t.Fatal(err)
			}
			e.d.Router.Set(e.host, d1.Addr)
			go served(t, e.d.Router, e.host)
			<-started
			d2 := deployOK(t, e)
			time.Sleep(150 * time.Millisecond)
			if len(e.r.Running()) != 2 || served(t, e.d.Router, e.host) != containerName(d2) {
				t.Fatalf("%d running while a request is open on the old one", len(e.r.Running()))
			}
			tc.finish(e, release)
			for deadline := time.Now().Add(5 * time.Second); len(e.r.Running()) != 1; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the old container never stopped")
				}
			}
		})
	}
}

func (e env) previewStack(t *testing.T, branch, commit string) []store.Deploy {
	t.Helper()
	deps, err := e.d.PreparePreview(context.Background(), e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: branch}, SHA: strings.Repeat(commit, 40)})
	if err != nil {
		t.Fatal(err)
	}
	for i, dep := range deps {
		if deps[i], err = e.d.Execute(context.Background(), dep); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.d.SettlePreview(context.Background(), deps); err != nil {
		t.Fatal(err)
	}
	return deps
}

// A preview runs every service but cron on its own network, with a host for
// each public one, and goes away as a whole.
func TestFullStackPreview(t *testing.T) {
	e := setup(t)
	docs := e.typed(t, "docs", store.TypeStatic, store.ServiceConfig{})
	api := e.typed(t, "api", store.TypePrivate, store.ServiceConfig{})
	e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{DiskPath: "/data"})
	e.typed(t, "nightly", store.TypeCron, store.ServiceConfig{Schedule: "* * * * *"})
	digest := e.typed(t, "digest", store.TypeCron, store.ServiceConfig{Schedule: "* * * * *", Previews: true})
	if err := e.d.Store.SetEnv(api.ID, store.EnvPreview, "ONLY", sealFor(t, e, "api")); err != nil {
		t.Fatal(err)
	}

	a := e.previewStack(t, "feat", "a")
	b := e.previewStack(t, "other", "b")
	if len(a) != 5 || len(b) != 5 {
		t.Fatalf("%d and %d deploys, want 5 each (no nightly)", len(a), len(b))
	}
	nets := map[string]int{}
	for _, s := range e.r.Specs() {
		nets[s.Network]++
		if (s.Env["ONLY"] != "") != slices.Equal(s.Aliases, []string{"api"}) {
			t.Errorf("env of %v: %v", s.Aliases, s.Env)
		}
	}
	if len(nets) != 2 || nets[Network(e.p)] != 0 {
		t.Fatalf("networks = %v, want one per preview", nets)
	}
	for host, dep := range map[string]store.Deploy{
		"app-git-feat.example.test": a[0], "app-docs-git-feat.example.test": a[3], "app-docs-git-other.example.test": b[3],
	} {
		if dep.ServiceID != docs.ID && dep.ServiceID != a[0].ServiceID {
			t.Fatalf("unexpected order: %+v", dep)
		}
		if got := served(t, e.d.Router, host); got != containerName(dep) {
			t.Errorf("%s serves %q, want %q", host, got, containerName(dep))
		}
	}
	for _, h := range []string{"app-api-git-feat.example.test", "app-jobs-git-feat.example.test"} {
		if e.d.Router.Has(h) {
			t.Errorf("%s is routed", h)
		}
	}

	// Only the cron service that asked runs, once in each preview, at the
	// same time.
	e.r.JobBlock = make(chan struct{})
	e.d.cronTick(context.Background(), time.Now())
	waitUntil(t, "both runs", func() bool { return len(e.r.Jobs()) == 2 })
	if j := e.r.Jobs(); j[0].Network == j[1].Network {
		t.Fatalf("both runs on %s", j[0].Network)
	}
	if err := e.d.TeardownPreview(context.Background(), a[0].PreviewID); err != nil {
		t.Fatal(err)
	}
	rs := e.runs(t, digest)
	ended := map[string]string{}
	for _, r := range rs {
		ended[r.PreviewID] = r.Status
	}
	if ended[a[0].PreviewID] != store.RunFailed || ended[b[0].PreviewID] != store.RunRunning {
		t.Fatalf("runs after the teardown = %v", ended)
	}
	close(e.r.JobBlock)
	e.d.cronRuns.Wait()
	if served(t, e.d.Router, "app-docs-git-feat.example.test") != "" || served(t, e.d.Router, "app-docs-git-other.example.test") == "" || len(e.r.Running()) != 4 {
		t.Fatalf("after the teardown %d containers run, want the other preview's 4", len(e.r.Running()))
	}
	if nets := e.r.Networks(); slices.ContainsFunc(nets, func(n string) bool { return strings.Contains(n, a[0].PreviewID) }) {
		t.Fatalf("network left behind: %v", nets)
	}

	// Deleting a service removes it from the live preview as well.
	if err := e.d.DeleteService(context.Background(), docs, false); err != nil {
		t.Fatal(err)
	}
	if served(t, e.d.Router, "app-docs-git-other.example.test") != "" || len(e.r.Running()) != 3 {
		t.Fatalf("%d containers run after deleting docs", len(e.r.Running()))
	}
}

// A service a later push no longer has stops running in the preview.
func TestSettlePreview(t *testing.T) {
	e := setup(t)
	jobs := e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{})
	first := e.previewStack(t, "feat", "a")
	only := []store.Deploy{first[0]}
	if err := e.d.SettlePreview(context.Background(), only); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Store.LiveSlotDeploy(jobs.ID, first[0].PreviewID); !errors.Is(err, store.ErrNotFound) || len(e.r.Running()) != 1 {
		t.Fatalf("%v, %d running", err, len(e.r.Running()))
	}
	if served(t, e.d.Router, "app-git-feat.example.test") != containerName(first[0]) {
		t.Fatal("the kept service went too")
	}
}

// Stopping a preview cancels every build in it.
func TestStopPreviewCancelsAll(t *testing.T) {
	e := setup(t)
	e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{})
	e.b.Block = make(chan struct{})
	deps, err := e.d.PreparePreview(context.Background(), e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: strings.Repeat("a", 40)})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	for _, dep := range deps {
		go func() { _, err := e.d.Execute(context.Background(), dep); done <- err }()
	}
	waitUntil(t, "two builds", func() bool { return len(e.b.Requests()) == 2 })
	if err := e.d.StopPreview(context.Background(), deps[0].PreviewID); err != nil {
		t.Fatal(err)
	}
	for range deps {
		if err := <-done; err == nil || !strings.Contains(err.Error(), "preview stopped") {
			t.Fatalf("build: %v", err)
		}
	}
}

// Whatever still holds the disk is stopped before a new container mounts it:
// a container that is draining, and a failed one that could not be stopped.
func TestDiskHeldByOlderContainers(t *testing.T) {
	e := setup(t)
	e.d.DrainDelay = time.Hour // replaced containers stay until something stops them
	t.Cleanup(e.d.WaitDrains)
	svc := e.service(t, "files", store.ServiceConfig{DiskPath: "/data"})
	set := func(path string) {
		t.Helper()
		if err := e.d.Store.SetServiceConfig(svc, store.ServiceConfig{DiskPath: path}); err != nil {
			t.Fatal(err)
		}
		svc, _ = e.d.Store.GetService(e.p.ID, "files")
	}
	e.deployService(t, svc)
	set("")
	e.deployService(t, svc) // the first container drains, disk still mounted
	set("/data")
	e.deployService(t, svc)
	if e.r.SharedDisk() {
		t.Fatal("started beside a draining container that holds the disk")
	}

	e.r.SetHealthErr(errors.New("boom"))
	e.r.SetStopErr(errors.New("daemon busy"))
	dep, _ := e.d.PrepareService(svc, "main")
	if _, err := e.d.Execute(context.Background(), dep); err == nil || e.r.SharedDisk() {
		t.Fatalf("a deploy that cannot stop the holder: %v, shared %v", err, e.r.SharedDisk())
	}
	e.r.SetStopErr(nil)
	e.r.SetStopErrOnce(errors.New("daemon busy"), 1) // the holder stops, the failed new one does not
	dep, _ = e.d.PrepareService(svc, "main")
	_, _ = e.d.Execute(context.Background(), dep)
	e.r.SetHealthErr(nil)
	last := e.deployService(t, svc)
	if e.r.SharedDisk() || served(t, e.d.Router, "app-files.example.test") != containerName(last) {
		t.Fatal("started beside a failed container that holds the disk")
	}
}

// Another team cannot take a deleted service's host until its last deploy has
// ended and its route is gone, so neither ever serves or unroutes the other.
func TestDeleteServiceHoldsHost(t *testing.T) {
	e := setup(t)
	api := e.service(t, "api", store.ServiceConfig{})
	e.b.Block, e.b.Uncancellable = make(chan struct{}), true // a build that finishes as it is cancelled
	dep, err := e.d.PrepareService(api, "main")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _, _ = e.d.Execute(context.Background(), dep); close(done) }()
	for len(e.b.Requests()) == 0 {
		time.Sleep(time.Millisecond)
	}
	deleted := make(chan error, 1)
	go func() { deleted <- e.d.DeleteService(context.Background(), api, false) }()
	for {
		if _, err := e.d.Store.GetService(e.p.ID, "api"); errors.Is(err, store.ErrNotFound) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	claim := func() (store.Project, error) {
		return e.d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "app-api", RepoURL: "https://example.com/b.git"})
	}
	if _, err := claim(); !errors.Is(err, store.ErrHostTaken) {
		t.Fatalf("claimed the host during the delete: %v", err)
	}
	close(e.b.Block)
	<-done
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	b, err := claim()
	if err != nil {
		t.Fatalf("the host after the delete: %v", err)
	}
	e.b.Block = nil
	live, err := e.d.Deploy(context.Background(), b.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	if got := served(t, e.d.Router, "app-api.example.test"); got != "hanrel-app-api-"+live.ID {
		t.Fatalf("the new owner's host serves %q", got)
	}
}

// A delete that was cut off is finished by the next start.
func TestDeleteServiceResumes(t *testing.T) {
	e := setup(t)
	api := e.service(t, "api", store.ServiceConfig{})
	dep := e.deployService(t, api)
	if err := e.d.Store.MarkServiceDeleting(api.ID); err != nil { // and then a crash
		t.Fatal(err)
	}
	e.d.Router = proxy.NewRouter()
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.r.Running()) != 0 || e.d.Router.Has("app-api.example.test") || !slices.Contains(e.r.RemovedImages(), dep.Image) {
		t.Fatalf("%d running, removed %v", len(e.r.Running()), e.r.RemovedImages())
	}
	if left, err := e.d.Store.DeletingServices(); err != nil || len(left) != 0 {
		t.Fatalf("left = %+v %v", left, err)
	}
}

// Dropping the disk, deploying and rolling back starts at once, while the
// first container still drains with the disk mounted.
func TestRollbackToDiskWhileDraining(t *testing.T) {
	e := setup(t)
	e.d.DrainDelay = 2 * time.Second
	t.Cleanup(e.d.WaitDrains)
	svc := e.service(t, "files", store.ServiceConfig{DiskPath: "/data"})
	d1 := e.deployService(t, svc)
	if err := e.d.Store.SetServiceConfig(svc, store.ServiceConfig{}); err != nil {
		t.Fatal(err)
	}
	svc, _ = e.d.Store.GetService(e.p.ID, "files")
	e.deployService(t, svc)
	back, err := e.d.Rollback(context.Background(), d1.ID)
	if err != nil || e.r.SharedDisk() || served(t, e.d.Router, "app-files.example.test") != containerName(back) {
		t.Fatalf("rollback: %v, shared %v", err, e.r.SharedDisk())
	}
}

// A start removes no disk, whatever hanrel.db says: one that was put back can say
// that a preview is closed which was pushed to again since. That goes for one
// with a live deploy too, whose teardown a crash seems to have cut off.
func TestStartRemovesNoDisk(t *testing.T) {
	e := setup(t)
	web, _ := e.d.Store.PrimaryService(e.p.ID)
	pv, err := e.d.Store.EnsurePreview(store.Preview{ProjectID: e.p.ID, Branch: "feat", Label: "app-git-feat"})
	if err != nil {
		t.Fatal(err)
	}
	closed, unknown, prod := slot{svc: web, pv: pv}.disk(), "hanrel-disk-"+web.ID+"-pv_elsewhere", slot{svc: web}.disk()
	cache := slot{svc: web, pv: pv}.nextCache()
	for i, name := range []string{closed, unknown, prod} {
		if _, err := e.r.Run(context.Background(), runtime.RunSpec{Name: string(rune('a' + i)), CacheVolume: cache, Volume: &runtime.Volume{Name: name, Path: "/data"}}); err != nil {
			t.Fatal(err)
		}
	}
	left := func() []string { v, _ := e.r.Volumes(context.Background()); return v }
	if err := e.d.Restore(context.Background()); err != nil || len(left()) != 4 {
		t.Fatalf("open preview: %v %v", left(), err)
	}
	if err := e.d.Store.RetirePreview(pv.ID, "closed"); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Restore(context.Background()); err != nil || len(left()) != 4 {
		t.Fatalf("closed preview: %v %v", left(), err)
	}
	dep, err := e.d.Store.CreateDeploy(store.Deploy{ProjectID: e.p.ID, PreviewID: pv.ID, Ref: "feat", Image: "x", Status: "live", ContainerID: "gone"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.Restore(context.Background()); err != nil || len(left()) != 4 || status(t, e, dep.ID).Status == "live" {
		t.Fatalf("closed preview with a live deploy: %v %v, %s", left(), err, status(t, e, dep.ID).Status)
	}
	// Told to close it, this process removes them.
	if err := e.d.TeardownPreview(context.Background(), pv.ID); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(left(), closed) || slices.Contains(left(), cache) || len(left()) != 2 {
		t.Fatalf("after a teardown: %v", left())
	}
}

// A fork's containers never share a network with a branch preview's or
// production's, and the network goes with the preview.
func TestForkPreviewOwnNetwork(t *testing.T) {
	e := setup(t)
	e.previewStack(t, "feat", "a")
	dep, err := prepareOne(e.d, e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat", PR: 7, Fork: true}, SHA: strings.Repeat("b", 40), FetchRef: "refs/pull/7/head"})
	if err == nil {
		dep, err = e.d.Execute(context.Background(), dep)
	}
	if err != nil {
		t.Fatal(err)
	}
	specs := e.r.Specs()
	fork := specs[1].Network
	if fork == specs[0].Network || fork == Network(e.p) || !strings.HasSuffix(fork, dep.PreviewID) {
		t.Fatalf("fork network %s, branch network %s", fork, specs[0].Network)
	}
	if err := e.d.TeardownPreview(context.Background(), dep.PreviewID); err != nil || slices.Contains(e.r.Networks(), fork) || !slices.Contains(e.r.Networks(), specs[0].Network) {
		t.Fatalf("networks after the fork's teardown: %v %v", e.r.Networks(), err)
	}
}

// Every service of a fork's push builds in one throwaway builder, and the next
// push gets another.
func TestForkPreviewOneBuilder(t *testing.T) {
	e := setup(t)
	for i := range 9 {
		e.typed(t, "job"+string(rune('a'+i)), store.TypeWorker, store.ServiceConfig{})
	}
	builders := map[string]int{}
	for _, commit := range []string{"a", "b"} {
		deps, err := e.d.PreparePreview(context.Background(), e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "x", PR: 7, Fork: true}, SHA: strings.Repeat(commit, 40), FetchRef: "refs/pull/7/head"})
		if err != nil || len(deps) != 10 {
			t.Fatalf("%d deploys, %v", len(deps), err)
		}
		for _, dep := range deps {
			if _, err := e.d.Execute(context.Background(), dep); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, r := range e.b.Requests() {
		name, err := r.Scope.Name()
		if err != nil || r.Scope.Kind != build.ScopeFork {
			t.Fatalf("scope %+v: %v", r.Scope, err)
		}
		builders[name]++
	}
	if len(builders) != 2 {
		t.Fatalf("builders = %v, want one per push", builders)
	}
}

// The preview hosts of a deleted service are free again, for a project that
// takes its name.
func TestDeleteServiceFreesPreviewHosts(t *testing.T) {
	e := setup(t)
	docs := e.service(t, "docs", store.ServiceConfig{})
	e.previewStack(t, "feat", "a")
	if err := e.d.DeleteService(context.Background(), docs, false); err != nil {
		t.Fatal(err)
	}
	other, err := e.d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "app-docs", RepoURL: "https://example.com/b.git"})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := prepareOne(e.d, other.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: strings.Repeat("b", 40)})
	if err != nil {
		t.Fatalf("the new owner's preview: %v", err)
	}
	if _, err := e.d.Execute(context.Background(), dep); err != nil {
		t.Fatal(err)
	}
	if served(t, e.d.Router, "app-git-feat.example.test") == "" {
		t.Fatal("the primary's preview host went too")
	}
}

// After a restart production is served before any preview is looked at, and
// previews, however slow, hold up nothing: not even a deploy to themselves.
func TestRestoreProductionFirst(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOff) // previews that sleep are not restored at all (TestSleepingPreviewWakesBeforeItsTurn)
	var stale []store.Deploy
	for i := range restoreParallel + 1 { // enough to fill every restore place
		stale = append(stale, e.previewStack(t, "b"+string(rune('a'+i)), "a")...)
	}
	prod := deployOK(t, e) // the newest of all
	for _, id := range e.r.Running() {
		e.r.Kill(id)
	}
	n := len(e.r.Specs())
	e.d.Router = proxy.NewRouter()
	restoring, err := e.d.BeginRestore(context.Background())
	if err == nil {
		err = restoring.Production(context.Background(), nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	started := e.r.Specs()[n:]
	if len(started) != 1 || started[0].Name != containerName(prod) || served(t, e.d.Router, e.host) != containerName(prod) {
		t.Fatalf("started before the previews' turn: %+v", started)
	}
	host := func(b string) string { return "app-git-" + b + ".example.test" }
	w := httptest.NewRecorder()
	e.d.Router.ServeHTTP(w, httptest.NewRequest("GET", "http://"+host("ba")+"/", nil))
	if w.Code != 503 {
		t.Fatalf("a preview waiting for its turn answers %d, want 503", w.Code)
	}

	// A push and a teardown get in before the previews' turn.
	pushed := e.previewStack(t, "ba", "b")[0]
	if err := e.d.TeardownPreview(context.Background(), stale[1].PreviewID); err != nil {
		t.Fatal(err)
	}
	if err := restoring.Previews(context.Background()); err != nil {
		t.Fatal(err)
	}
	if served(t, e.d.Router, host("ba")) != containerName(pushed) || e.d.Router.Has(host("bb")) || served(t, e.d.Router, host("bc")) != containerName(stale[2]) {
		t.Fatalf("ba serves %q, bb routed %v, bc serves %q", served(t, e.d.Router, host("ba")), e.d.Router.Has(host("bb")), served(t, e.d.Router, host("bc")))
	}
	if n := len(e.r.Running()); n != restoreParallel+1 { // production, and the previews but the one torn down
		t.Fatalf("%d containers run, want %d", n, restoreParallel+1)
	}
}

// A build knows whether the service starts by a command of its own, and where
// it has to listen: an image without a start command is refused by that.
func TestBuildKnowsHowTheServiceStarts(t *testing.T) {
	e := setup(t)
	for i, tc := range []struct {
		typ    string
		config store.ServiceConfig
		port   int
	}{
		{store.TypeWeb, store.ServiceConfig{Port: 4000}, 4000},
		{store.TypeWorker, store.ServiceConfig{}, 0},
		{store.TypeCron, store.ServiceConfig{Schedule: "0 0 1 1 *"}, 0},
		{store.TypeWorker, store.ServiceConfig{Command: []string{"python", "w.py"}}, 0},
	} {
		svc, err := e.d.Store.CreateService(store.Service{ProjectID: e.p.ID, Name: fmt.Sprint("s", i), Type: tc.typ, Config: tc.config})
		if err != nil {
			t.Fatal(err)
		}
		dep, err := e.d.PrepareService(svc, "main")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = e.d.Execute(t.Context(), dep)
		reqs := e.b.Requests()
		if r := reqs[len(reqs)-1]; r.HasCommand != (len(tc.config.Command) > 0) || r.Port != tc.port {
			t.Errorf("%s: command %v, port %d", tc.typ, r.HasCommand, r.Port)
		}
	}
}
