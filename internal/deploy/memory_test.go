package deploy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// project adds a second project whose primary service sleeps in production.
func (e env) project(t *testing.T, name string) env {
	t.Helper()
	p, err := e.d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: name, RepoURL: "https://example.com/" + name + ".git"})
	if err != nil {
		t.Fatal(err)
	}
	e.p, e.host = p, Host(p, "example.test")
	e.productionSleeps(t, store.SleepOn)
	return e
}

func (e env) asleepForLong() {
	e.idle(6 * time.Minute)
	e.idle(time.Hour)
	e.idle(time.Hour)
}

// hang makes the health checks of containers that match hang until the wake
// ends, and counts those that do.
func (e env) hang(match func(name string) bool) func() int {
	var mu sync.Mutex
	n := 0
	e.r.SetHealth(func(ctx context.Context, name string) error {
		if !match(name) {
			return nil
		}
		mu.Lock()
		n++
		mu.Unlock()
		<-ctx.Done()
		mu.Lock()
		n--
		mu.Unlock()
		return ctx.Err()
	})
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

// One request to a preview, or to another project's production, whose nine
// services hang must not keep a sleeping production service from waking.
func TestHangingServicesLeaveTurns(t *testing.T) {
	for _, preview := range []bool{true, false} {
		e := setup(t)
		bad := e.project(t, "bad")
		for i := range 8 {
			bad.service(t, "s"+string(rune('a'+i)), store.ServiceConfig{Sleep: store.SleepOn})
		}
		host := bad.host
		if preview {
			bad.previewStack(t, "feat", "a")
			host = PreviewHost(must(PreviewLabel("bad", "feat")), "example.test")
		} else {
			svcs, err := e.d.Store.ListServices(bad.p.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, svc := range svcs {
				bad.deployService(t, svc)
			}
		}
		e.productionSleeps(t, store.SleepOn)
		good := deployOK(t, e)
		e.asleepForLong()
		hanging := e.hang(func(name string) bool { return strings.HasPrefix(name, "hanrel-bad-") })
		go fetch(e.d.Router, host)
		waitUntil(t, "its services to take their turns", func() bool { return hanging() == projectTurns })
		done := make(chan string, 1)
		go func() { done <- served(t, e.d.Router, e.host) }()
		select {
		case got := <-done:
			if got != containerName(good) {
				t.Fatalf("preview %v: production answers %q", preview, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("preview %v: production waits for the hanging services", preview)
		}
		if n := hanging(); n != projectTurns {
			t.Fatalf("%d turns, want %d for one project", n, projectTurns)
		}
		e.d.WaitDrains()
	}
}

// A preview's wake ends, and gives its turns back, when its clients are gone.
// Production's goes on.
func TestAbandonedPreviewGivesTurnsBack(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	deployOK(t, e)
	pv, _ := e.preview(t, "a")
	e.asleepForLong()
	hanging := e.hang(func(string) bool { return true })
	for _, k := range []groupKey{{projectID: e.p.ID, previewID: pv.PreviewID}, {projectID: e.p.ID}} {
		gone, leave := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { e.d.waker(k)(gone); close(done) }()
		waitUntil(t, "the start", func() bool { return hanging() == 1 })
		leave()
		if k.previewID == "" {
			select {
			case <-done:
				t.Fatal("production gave up")
			case <-time.After(50 * time.Millisecond):
			}
			e.d.WaitDrains()
		}
		<-done
		if n := len(e.d.turn("preview", wakeStarts)) + len(e.d.turn("preview/"+e.p.ID, projectTurns)); n != 0 || len(e.r.Running()) != 0 {
			t.Fatalf("%d turns still taken, %d containers running", n, len(e.r.Running()))
		}
	}
}

// memory makes every running container use one tenth of the box, on top of
// used tenths.
func (e env) memory(used int) {
	e.d.Memory = func() (uint64, uint64) { return uint64(max(0, 10-used-len(e.r.Running()))) * 10, 100 } //nolint:gosec // small and not negative
}

// Short of memory, a production wake stops previews: the paused one, then the
// awake one used least recently, a fork's like any other, and one with an open
// request last. It takes no more than it needs from each step, and is never
// refused while a preview is left.
func TestProductionTakesMemoryFromPreviews(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	prod := deployOK(t, e)
	e.asleepForLong()
	pv := func(branch, commit string, pr int) (store.Deploy, string) {
		pd := PreviewDeploy{Preview: store.Preview{Branch: branch}, SHA: sha(commit)}
		label := must(PreviewLabel("app", branch))
		if pr != 0 {
			pd.Preview.PR, pd.Preview.Fork, pd.FetchRef = pr, true, "refs/pull/3/head"
			label = must(PRLabel("app", pr))
		}
		return previewOK(t, e, pd), PreviewHost(label, "example.test")
	}
	paused, _ := pv("paused", "a", 0)
	e.idle(6 * time.Minute)
	busy, busyHost := pv("busy", "b", 0)
	fork, _ := pv("fork", "c", 3)
	recent, recentHost := pv("recent", "d", 0)

	// busy has a stream open.
	entered, release := make(chan struct{}), make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(entered); <-release }))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) })
	e.d.Router.Set(busyHost, slow.Listener.Addr().String())
	go fetch(e.d.Router, busyHost)
	<-entered
	served(t, e.d.Router, recentHost)
	e.calls()

	e.memory(6) // and one tenth for each of the four that run: nothing is free
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production answers %q", got)
	}
	e.want(t, "the paused one goes", "halt "+paused.ID+", start "+prod.ID)

	e.asleepProduction(t)
	e.memory(7)
	served(t, e.d.Router, e.host)
	got := e.calls()
	// Awake ones without a request go together, at most reclaimBatch.
	for _, x := range []store.Deploy{fork, recent} {
		if !strings.Contains(got, "halt "+x.ID) {
			t.Fatalf("awake previews: %q", got)
		}
	}
	if strings.Contains(got, busy.ID) || !strings.Contains(got, "start "+prod.ID) {
		t.Fatalf("the one with an open request went too early: %q", got)
	}

	e.asleepProduction(t)
	e.memory(9)
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production answers %q", got)
	}
	e.want(t, "even an open request gives way", "halt "+busy.ID+", start "+prod.ID)

	// Nothing of a preview is left, so now it is refused; and a stopped
	// preview wakes like any other once there is memory.
	e.asleepProduction(t)
	e.memory(10)
	if code, _ := fetch(e.d.Router, e.host); code != http.StatusServiceUnavailable {
		t.Fatalf("started on a full box: %d", code)
	}
	e.memory(0)
	if got := served(t, e.d.Router, recentHost); got != containerName(recent) {
		t.Fatalf("a preview stopped for memory answers %q", got)
	}
}

// asleepProduction stops only production, as after a long idle time.
func (e env) asleepProduction(t *testing.T) {
	t.Helper()
	k := groupKey{projectID: e.p.ID}
	g := e.d.group(k)
	g.mu.Lock()
	defer g.mu.Unlock()
	ms, ids, err := e.d.sleeping(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	e.d.Router.SetAsleep(e.d.publicHosts(ms), e.d.waker(k))
	g.asleep = true
	if err := e.d.halt(context.Background(), g, ms, ids, haltGrace); err != nil {
		t.Fatal(err)
	}
	e.calls()
}

// What never sleeps in a preview, its worker and a service with sleep off, is
// stopped too, and comes back by itself once there is memory again.
func TestParkedPreviewComesBack(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	prod := deployOK(t, e)
	e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{})
	e.service(t, "docs", store.ServiceConfig{Sleep: store.SleepOff})
	deps := e.previewStack(t, "feat", "a")
	e.asleepForLong() // the preview's web service too, but not the other two
	if n := len(e.r.Running()); n != 2 {
		t.Fatalf("%d running", n)
	}
	e.memory(8)
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production answers %q", got)
	}
	if n := len(e.r.Running()); n != 1 {
		t.Fatalf("%d running, want production alone", n)
	}
	naps := func(want string) bool {
		for _, dep := range deps {
			svc, err := e.d.Store.GetService(e.p.ID, dep.ServiceID)
			if err != nil {
				t.Fatal(err)
			}
			if e.d.Nap(e.p, svc, dep) != want {
				return false
			}
		}
		return true
	}
	if !naps(NapParked) {
		t.Fatal("a service of the stopped preview does not say so")
	}
	e.idle(time.Second) // still no memory: 8 used and production
	if n := len(e.r.Running()); n != 1 {
		t.Fatalf("%d running", n)
	}
	e.memory(0)
	e.idle(time.Second)
	waitUntil(t, "the preview to come back", func() bool { return len(e.r.Running()) == 1+len(deps) })
	waitUntil(t, "it to be shown as up", func() bool { return naps("") })
}

// A preview's Redis stops with it when production needs the memory. What
// previews share stops once none is awake, and both are back before the
// preview's services are, also when it comes back by itself.
func TestParkedPreviewTakesItsDatabasesAlong(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	prod := deployOK(t, e)
	e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{})
	var shared atomic.Bool
	redis := runtime.RunSpec{Name: "hanrel-app-redis", Image: "redis"}
	previewID := ""
	e.d.Companions = func(context.Context, string, string) ([]Companion, error) {
		return []Companion{
			{Container: redis.Name, Up: func(ctx context.Context) error {
				_ = e.r.Stop(ctx, redis.Name)
				_, err := e.r.Run(ctx, redis)
				return err
			}},
			{Up: func(context.Context) error { shared.Store(true); return nil }},
		}, nil
	}
	e.d.StopIdle = func(context.Context) bool {
		if !shared.Load() || e.d.Awake(e.p.ID, previewID) {
			return false
		}
		shared.Store(false)
		e.memory(0) // it was what filled the box
		return true
	}
	deps := e.previewStack(t, "feat", "a")
	previewID = deps[0].PreviewID
	if _, err := e.r.Run(context.Background(), redis); err != nil {
		t.Fatal(err)
	}
	shared.Store(true)
	e.asleepProduction(t)
	e.memory(10)
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production answers %q", got)
	}
	if n := len(e.r.Running()); n != 1 || shared.Load() {
		t.Fatalf("%d running, want production alone; the shared one runs: %v", n, shared.Load())
	}
	e.idle(time.Second)
	waitUntil(t, "the preview, its Redis and the shared one", func() bool { return shared.Load() && len(e.r.Running()) == 2+len(deps) })
}

// A preview that is waking up gives way to production, and previews never
// stop production.
func TestWakingPreviewGivesWay(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	prod := deployOK(t, e)
	pv, branch := e.preview(t, "a")
	e.asleepForLong()
	hanging := e.hang(func(name string) bool { return name == containerName(pv) })
	e.d.ReclaimWait = time.Second
	e.memory(8)
	answer := make(chan int, 1)
	go func() { code, _ := fetch(e.d.Router, branch); answer <- code }()
	waitUntil(t, "the preview's start", func() bool { return hanging() == 1 })
	// Stopping what previews share may take a while: that is not the time
	// reclaim has to wait for this one.
	idle := e.d.StopIdle
	e.d.StopIdle = func(ctx context.Context) bool {
		time.Sleep(e.d.ReclaimWait)
		e.d.StopIdle = idle
		return false
	}
	e.memory(9)
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production answers %q", got)
	}
	if code := <-answer; code != http.StatusServiceUnavailable {
		t.Fatalf("the preview that gave way: %d", code)
	}

	e.r.SetHealth(nil)
	e.idle(6 * time.Minute) // production is paused, and the box is full
	e.calls()
	other := e.project(t, "other")
	previewOK(t, other, PreviewDeploy{Preview: store.Preview{Branch: "x"}, SHA: sha("a")})
	otherHost := PreviewHost(must(PreviewLabel("other", "x")), "example.test")
	e.memory(0)
	e.asleepForLongPreviews(t)
	e.memory(9)
	if code, _ := fetch(e.d.Router, otherHost); code != http.StatusServiceUnavailable {
		t.Fatalf("a preview started on a full box: %d", code)
	}
	if got := e.calls(); slices.Contains(strings.Split(got, ", "), "halt "+prod.ID) {
		t.Fatalf("a preview stopped production: %q", got)
	}
}

// asleepForLongPreviews stops every preview and leaves production as it is.
func (e env) asleepForLongPreviews(t *testing.T) {
	t.Helper()
	keys, err := e.d.previewGroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		for _, at := range []time.Duration{6 * time.Minute, time.Hour} {
			if err := e.d.sleepGroup(context.Background(), k, time.Now().Add(at)); err != nil {
				t.Fatal(err)
			}
		}
	}
	e.calls()
}

// Something else holds a preview's lock for a long time: production goes on
// with the previews it can stop, and answers within seconds if there are none.
func TestReclaimPassesOverLockedPreviews(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	prod := deployOK(t, e)
	other := e.project(t, "other")
	otherProd := deployOK(t, other)
	e.asleepForLong()
	locked, _ := e.preview(t, "a")
	free := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "free"}, SHA: sha("b")})
	g := e.d.group(groupKey{projectID: e.p.ID, previewID: locked.PreviewID})
	g.mu.Lock()
	defer g.mu.Unlock()
	e.calls()

	e.d.ReclaimWait = time.Hour // longer than a request is held: it must not wait at all
	e.memory(8)                 // and two previews: production fits once one is gone
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production answers %q", got)
	}
	e.want(t, "the free one goes", "halt "+free.ID+", start "+prod.ID)

	// Now only the locked one could give memory. Two wakes at once: each gives
	// up after a few seconds, and nobody waits for the lock.
	e.asleepProduction(t)
	e.d.ReclaimWait = 100 * time.Millisecond
	e.memory(9)
	codes := make(chan int, 2)
	for _, h := range []string{e.host, other.host} {
		go func() { code, _ := fetch(e.d.Router, h); codes <- code }()
	}
	for range 2 {
		if code := <-codes; code != http.StatusServiceUnavailable {
			t.Fatalf("answered %d, want 503; 504 is a wake that waited for the lock", code)
		}
	}
	if got := e.calls(); strings.Contains(got, locked.ID) || strings.Contains(got, otherProd.ID) {
		t.Fatalf("touched %q", got)
	}
}

// One container of a preview cannot be stopped. Production starts if the
// others gave enough, and what did stop comes back once there is memory.
func TestReclaimWithAFailedStop(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	prod := deployOK(t, e)
	e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{})
	deps := e.previewStack(t, "feat", "a")
	e.asleepProduction(t)
	id := map[string]string{}
	for _, x := range deps {
		s, err := e.d.slotOf(x)
		if err != nil {
			t.Fatal(err)
		}
		id[s.svc.Name] = x.ID
	}
	e.calls()
	e.r.SetHalt(func(name string, _ time.Duration) error {
		if strings.HasSuffix(name, id["web"]) {
			return errors.New("daemon busy")
		}
		return nil
	})
	e.memory(8) // and the preview's two
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production answers %q", got)
	}
	e.want(t, "the worker made enough room", "halt "+id["jobs"]+", start "+prod.ID)
	if !e.d.Awake(e.p.ID, deps[0].PreviewID) {
		t.Error("its web service still runs, so what it shares must too")
	}
	e.r.SetHalt(nil)
	e.memory(0)
	e.idle(time.Second)
	waitUntil(t, "the worker to come back", func() bool { return len(e.r.Running()) == 3 })
}

// Making room is quick, but not at the cost of what a disk still has to get.
func TestReclaimGrace(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	deployOK(t, e)
	e.service(t, "files", store.ServiceConfig{DiskPath: "/data"})
	deps := e.previewStack(t, "feat", "a")
	e.asleepProduction(t)
	var mu sync.Mutex
	grace := map[string]time.Duration{}
	e.r.SetHalt(func(name string, g time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		grace[name] = g
		return nil
	})
	e.memory(8)
	served(t, e.d.Router, e.host)
	mu.Lock()
	defer mu.Unlock()
	for _, x := range deps {
		want := reclaimGrace
		if x.Config.DiskPath != "" {
			want = haltGrace
		}
		if got := grace[containerName(x)]; got != want {
			t.Errorf("disk %q: %v after SIGTERM, want %v", x.Config.DiskPath, got, want)
		}
	}
}

// A paused preview that stops only in part may still give enough: an awake one
// is not stopped for nothing.
func TestReclaimCountsAPartialStop(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	prod := deployOK(t, e)
	other := e.project(t, "other")
	awake := previewOK(t, other, PreviewDeploy{Preview: store.Preview{Branch: "awake"}, SHA: sha("b")})
	e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{})
	partial := e.previewStack(t, "feat", "a")
	k := groupKey{projectID: e.p.ID, previewID: partial[0].PreviewID}
	if err := e.d.sleepGroup(context.Background(), k, time.Now().Add(6*time.Minute)); err != nil { // paused, its worker runs
		t.Fatal(err)
	}
	e.asleepProduction(t)
	web := ""
	for _, x := range partial {
		if s, err := e.d.slotOf(x); err == nil && s.svc.Primary {
			web = containerName(x)
		}
	}
	e.r.SetHalt(func(name string, _ time.Duration) error {
		if name == web {
			return errors.New("daemon busy")
		}
		return nil
	})
	e.memory(7) // and three containers of previews: one must go
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production answers %q", got)
	}
	if got := e.calls(); strings.Contains(got, awake.ID) {
		t.Fatalf("the awake preview was stopped for nothing: %q", got)
	}
}

// A paused preview whose stop keeps failing does not shield the awake ones.
func TestReclaimGoesPastAFailingPreview(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	prod := deployOK(t, e)
	stuck, _ := e.preview(t, "a")
	e.asleepForLongPreviews(t)
	served(t, e.d.Router, PreviewHost(must(PreviewLabel("app", "feat")), "example.test"))
	e.idle(6 * time.Minute) // stuck is paused
	awake := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "awake"}, SHA: sha("b")})
	e.asleepProduction(t)
	e.r.SetHalt(func(name string, _ time.Duration) error {
		if name == containerName(stuck) {
			return errors.New("daemon busy")
		}
		return nil
	})
	e.memory(8) // and the two previews
	if got := served(t, e.d.Router, e.host); got != containerName(prod) {
		t.Fatalf("production answers %q", got)
	}
	e.want(t, "the awake one gives way", "halt "+awake.ID+", start "+prod.ID)
}
