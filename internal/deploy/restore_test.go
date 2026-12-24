package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// apps deploys n projects called <name>0 and so on, and returns their deploys.
func (e env) apps(t *testing.T, name string, n int) []store.Deploy {
	t.Helper()
	var out []store.Deploy
	for i := range n {
		p, err := e.d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: fmt.Sprintf("%s%d", name, i), RepoURL: "https://example.com/app.git"})
		if err != nil {
			t.Fatal(err)
		}
		dep, err := e.d.Deploy(context.Background(), p.ID, "main")
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, dep)
	}
	return out
}

// restarted is hanrel after a restart, or with reboot after the box's.
func (e env) restarted(t *testing.T, reboot bool) env {
	t.Helper()
	if reboot {
		for _, id := range e.r.Running() {
			e.r.Kill(id)
		}
	}
	e.d = &Deployer{Store: e.d.Store, Builder: e.b, Runner: e.r, Router: proxy.NewRouter(), Key: e.d.Key, BaseDomain: "example.test", DataDir: e.dataDir}
	noRouteOutlives(t, e.r, e.d)
	return e
}

func holdStarts(t *testing.T, d time.Duration) {
	was := startHold
	startHold = d
	t.Cleanup(func() { startHold = was })
}

func answers(t *testing.T, e env, host string, code int) {
	t.Helper()
	got := 0
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if got, _ = fetch(e.d.Router, host); got == code {
			return
		}
	}
	t.Errorf("%s answers %d, want %d", host, got, code)
}

// sick makes every app whose container is called hanrel-sick... wait for its
// health until ctx or the test ends, and returns how many do.
func (e env) sick(t *testing.T) *atomic.Int32 {
	var waiting atomic.Int32
	over := make(chan struct{})
	t.Cleanup(sync.OnceFunc(func() { close(over) }))
	e.r.SetHealth(func(ctx context.Context, name string) error {
		if !strings.Contains(name, "sick") {
			return nil
		}
		waiting.Add(1)
		defer waiting.Add(-1)
		select {
		case <-ctx.Done():
		case <-over:
		}
		return errors.New("no answer")
	})
	return &waiting
}

// More apps that do not answer than have a place to start keep neither healthy
// ones nor previews waiting, and a change of one of them goes ahead at once.
func TestSickAppsDelayNobody(t *testing.T) {
	for _, reboot := range []bool{false, true} {
		t.Run(fmt.Sprintf("reboot=%v", reboot), func(t *testing.T) {
			holdStarts(t, 20*time.Millisecond)
			e := setup(t)
			sick := e.apps(t, "sick", restoreParallel+4)
			prod := deployOK(t, e)
			pv := e.previewStack(t, "feat", "a")[0]
			e = e.restarted(t, reboot)
			e.sick(t)
			ctx, cancel := context.WithCancel(context.Background())
			r, err := e.d.BeginRestore(ctx)
			if err != nil {
				t.Fatal(err)
			}
			started, done := make(chan struct{}), make(chan error, 1)
			go func() { done <- r.Production(ctx, func() { close(started) }) }()
			answers(t, e, e.host, http.StatusOK)
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("production never counts as started")
			}
			if err := r.Previews(ctx); err != nil {
				t.Fatal(err)
			}
			answers(t, e, "app-git-feat.example.test", http.StatusOK)
			if served(t, e.d.Router, e.host) != containerName(prod) || served(t, e.d.Router, "app-git-feat.example.test") != containerName(pv) {
				t.Error("wrong deploys")
			}
			answers(t, e, "sick0.example.test", http.StatusServiceUnavailable)

			// The repair of one is deployed while its restore still waits.
			dep, err := e.d.PrepareService(must(e.d.Store.PrimaryService(sick[0].ProjectID)), "fixed")
			if err != nil {
				t.Fatal(err)
			}
			begun := time.Now()
			ectx, stop := context.WithCancel(ctx)
			built := make(chan struct{})
			go func() { defer close(built); _, _ = e.d.Execute(ectx, dep) }()
			for len(e.b.Requests()) == 0 || e.b.Requests()[len(e.b.Requests())-1].Ref != "fixed" {
				if time.Since(begun) > 5*time.Second {
					t.Fatal("the deploy waits for the restore")
				}
				time.Sleep(time.Millisecond)
			}
			stop() // its own health check would wait too
			<-built
			// So is the deletion of another.
			svc := must(e.d.Store.PrimaryService(sick[1].ProjectID))
			if err := e.d.deleteSlot(ctx, slot{p: must(e.d.Store.ProjectByID(sick[1].ProjectID)), svc: svc}); err != nil {
				t.Fatal(err)
			}
			if got := status(t, e, sick[1].ID); got.Status != "superseded" {
				t.Errorf("deleted, it is %s", got.Status)
			}
			select {
			case <-done:
				t.Error("nobody waited for the others")
			default:
			}
			cancel()
			<-done
		})
	}
}

// After a reboot only so many apps start at a time. One keeps its place until it
// is healthy or had its time, and longer while memory is short.
func TestRestoreStartsFewAtATime(t *testing.T) {
	for _, short := range []bool{false, true} {
		holdStarts(t, time.Second)
		e := setup(t)
		e.apps(t, "sick", restoreParallel+4)
		e = e.restarted(t, true)
		if short {
			e.d.Memory = func() (uint64, uint64) { return 1, 100 }
		}
		waiting := e.sick(t)
		specs := len(e.r.Specs())
		ctx, cancel := context.WithCancel(context.Background())
		r, err := e.d.BeginRestore(ctx)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- r.Production(ctx, nil) }()
		for end := time.Now().Add(5 * time.Second); waiting.Load() < restoreParallel && time.Now().Before(end); time.Sleep(time.Millisecond) {
		}
		if n := len(e.r.Specs()) - specs; n != restoreParallel {
			t.Errorf("%d start at once, want %d", n, restoreParallel)
		}
		want := restoreParallel + 4
		if short {
			want = restoreParallel
			time.Sleep(startHold + startHold/4)
		}
		for end := time.Now().Add(10 * time.Second); len(e.r.Specs())-specs < want && time.Now().Before(end); time.Sleep(time.Millisecond) {
		}
		if n := len(e.r.Specs()) - specs; n != want {
			t.Errorf("memory short %v: %d started after their time, want %d", short, n, want)
		}
		cancel()
		<-done
	}
}

// A private service that does not answer holds up no deploy or wake of the
// services around it.
func TestSickPrivateServiceDelaysNoDeploy(t *testing.T) {
	e := setup(t)
	deployOK(t, e)
	e.deployService(t, e.typed(t, "api", store.TypePrivate, store.ServiceConfig{Port: 4000}))
	e = e.restarted(t, false)
	over := make(chan struct{})
	private := make(chan struct{})
	e.r.SetHealth(func(ctx context.Context, name string) error {
		if name != "" && strings.HasPrefix(name, "hanrel-app-") && e.isService(t, name, "api") {
			close(private)
			select {
			case <-over:
			case <-ctx.Done():
			}
		}
		return nil
	})
	r, err := e.d.BeginRestore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- r.Production(context.Background(), nil) }()
	<-private
	deployed := make(chan struct{})
	go func() { defer close(deployed); deployOK(t, e) }()
	select {
	case <-deployed:
	case <-time.After(5 * time.Second):
		t.Error("the web service's deploy waits for the private one")
	}
	close(over)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	<-deployed
}

// isService reports whether the container called name is of a deploy of service.
func (e env) isService(t *testing.T, name, service string) bool {
	t.Helper()
	dep, err := e.d.Store.GetDeploy(strings.TrimPrefix(name, "hanrel-app-"))
	if err != nil {
		return false
	}
	svc, err := e.d.Store.DeployService(dep)
	return err == nil && svc.Name == service
}

// Nobody starts a run beside the container of one that a restart cut off: they
// would share a disk. That holds for one started by hand and for a preview's.
func TestNoRunBesideInterruptedOne(t *testing.T) {
	e := setup(t)
	svc := e.typed(t, "digest", store.TypeCron, store.ServiceConfig{Schedule: "0 6 * * *", DiskPath: "/data"})
	dep := e.deployService(t, svc)
	run, err := e.d.Store.CreateRun(dep, "schedule")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.r.Run(context.Background(), runtime.RunSpec{Name: runContainer(e.p, run), Image: dep.Image}); err != nil {
		t.Fatal(err)
	}
	e = e.restarted(t, false)
	stopping, over := make(chan struct{}), make(chan struct{})
	was := e.r.OnDown
	e.r.OnDown = func(name, addr string) {
		if name == runContainer(e.p, run) { // it takes its time after SIGTERM
			close(stopping)
			<-over
		}
		was(name, addr)
	}
	r, err := e.d.BeginRestore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.PrepareRun(svc, "manual"); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("before its stop: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- r.Production(context.Background(), nil) }()
	<-stopping
	if _, err := e.d.PrepareRun(svc, "manual"); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("while it stops: %v", err)
	}
	close(over)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	next, err := e.d.PrepareRun(svc, "manual")
	if err != nil {
		t.Fatalf("once it is gone: %v", err)
	}
	e.d.AbandonRun(next, "test")
}

// After a reboot a visitor wakes a sleeping site while its private service still
// waits for a place to start: the site is served with it, not without.
func TestWakeStartsQueuedPrivateService(t *testing.T) {
	e := setup(t)
	e.apps(t, "sick", restoreParallel)
	web := e.typed(t, "site", store.TypeWeb, store.ServiceConfig{Port: 3000, Sleep: store.SleepOn})
	site := e.deployService(t, web)
	api := e.deployService(t, e.typed(t, "api", store.TypePrivate, store.ServiceConfig{Port: 4000}))
	e.deployService(t, e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{})) // so the private one does not sleep
	e = e.restarted(t, true)
	waiting := e.sick(t)
	ctx, cancel := context.WithCancel(context.Background())
	r, err := e.d.BeginRestore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The sick ones take every place.
	places := make(chan error, 1)
	order := r.live
	r.live = nil
	for _, x := range order {
		if x.ProjectID != e.p.ID {
			r.live = append(r.live, x)
		}
	}
	mine := &Restoration{d: e.d, held: r.held}
	for _, x := range order {
		if x.ProjectID == e.p.ID {
			mine.live = append(mine.live, x)
		}
	}
	full := make(chan struct{}, 1)
	full <- struct{}{} // taken
	go func() { places <- r.Production(ctx, nil) }()
	for end := time.Now().Add(5 * time.Second); waiting.Load() < restoreParallel && time.Now().Before(end); time.Sleep(time.Millisecond) {
	}
	queued := make(chan struct{})
	go func() {
		defer close(queued)
		for _, x := range mine.live {
			if x.ID == api.ID {
				defer r.held[x.ID]()
				_ = e.d.restore(ctx, x.ID, &place{places: full, started: func() {}})
			}
		}
	}()
	time.Sleep(50 * time.Millisecond) // it waits for its place
	if got := served(t, e.d.Router, "app-site.example.test"); got != containerName(site) {
		t.Fatalf("the site serves %q", got)
	}
	now := status(t, e, api.ID)
	if _, running, err := e.r.Inspect(ctx, now.ContainerID); err != nil || !running {
		t.Errorf("the site is served without its private service: running %v, %v", running, err)
	}
	cancel()
	<-queued
	<-places
}
