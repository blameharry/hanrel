package deploy

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/store"
)

func pushHost(dep store.Deploy) string {
	l, err := DeployLabel("app", dep.ID)
	return PreviewHost(must(l, err), "example.test")
}

// A per-push URL serves its own deploy for as long as the image is kept, then
// answers 410 for good.
func TestReplacedDeployServes(t *testing.T) {
	e := setup(t)
	d1, branch := e.preview(t, "a")
	d2, _ := e.preview(t, "b")
	e.want(t, "a push stops the deploy it replaces", "run "+d1.ID+", run "+d2.ID)
	if n := len(e.r.Running()); n != 1 {
		t.Fatalf("%d running, want the new deploy only", n)
	}
	if served(t, e.d.Router, pushHost(d1)) != containerName(d1) || served(t, e.d.Router, branch) != containerName(d2) {
		t.Fatal("wrong deploy")
	}
	// The branch's name on the network is d2's alone.
	specs := e.r.Specs()
	if last := specs[len(specs)-1]; last.Name != containerName(d1) || len(last.Aliases) != 0 || last.Network != previewNet(t, e) {
		t.Fatalf("replaced deploy runs as %+v", last)
	}
	if now := status(t, e, d1.ID); now.Status != "superseded" || now.ContainerID == "" {
		t.Fatalf("d1 = %+v", now)
	}

	// It sleeps like any other, with its own clock.
	e.calls()
	e.idle(6 * time.Minute)
	e.idle(6 * time.Minute) // the preview itself sleeps a tick after its last replaced deploy
	e.idle(time.Hour)
	e.want(t, "idle", "halt "+d1.ID+", halt "+d2.ID+", pause "+d1.ID+", pause "+d2.ID)
	if served(t, e.d.Router, pushHost(d1)) != containerName(d1) {
		t.Fatal("did not wake again")
	}
	e.want(t, "wakes alone", "start "+d1.ID)

	d3, _ := e.preview(t, "c")
	d4, _ := e.preview(t, "d") // d1's image goes
	if code, body := fetch(e.d.Router, pushHost(d1)); code != http.StatusGone || body != proxy.RetiredBody {
		t.Fatalf("pruned deploy: %d %q", code, body)
	}
	for _, x := range []store.Deploy{d2, d3, d4} {
		if served(t, e.d.Router, pushHost(x)) != containerName(x) {
			t.Fatalf("%s is not served", x.ID)
		}
	}
	if err := e.d.TeardownPreview(context.Background(), d4.PreviewID); err != nil {
		t.Fatal(err)
	}
	if n := len(e.r.Running()); n != 0 {
		t.Fatalf("%d running after teardown", n)
	}
	if code, _ := fetch(e.d.Router, pushHost(d3)); code != http.StatusNotFound {
		t.Fatalf("after teardown: %d", code)
	}
}

// A push that replaces a sleeping deploy leaves its URL working too, and a
// restart of hanrel changes nothing.
func TestReplacedWhileAsleepAndRestored(t *testing.T) {
	e := setup(t)
	d1, _ := e.preview(t, "a")
	e.idle(time.Hour)
	d2, branch := e.preview(t, "b")
	if served(t, e.d.Router, pushHost(d1)) != containerName(d1) {
		t.Fatal("replaced while asleep")
	}
	e.d = &Deployer{Store: e.d.Store, Builder: e.b, Runner: e.r, Router: proxy.NewRouter(), Key: e.d.Key, BaseDomain: "example.test", DataDir: e.dataDir}
	noRouteOutlives(t, e.r, e.d) // a restarted hanrel has routes of its own
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(e.r.Running()); n != 1 {
		t.Fatalf("%d running after a restart", n)
	}
	if served(t, e.d.Router, pushHost(d1)) != containerName(d1) || served(t, e.d.Router, branch) != containerName(d2) {
		t.Fatal("not served after a restart")
	}
}

// Two containers must never write one disk.
func TestReplacedWithDiskIsGone(t *testing.T) {
	e := setup(t)
	web, _ := e.d.Store.PrimaryService(e.p.ID)
	if err := e.d.Store.SetServiceConfig(web, store.ServiceConfig{DiskPath: "/data"}); err != nil {
		t.Fatal(err)
	}
	d1, _ := e.preview(t, "a")
	e.preview(t, "b")
	if code, _ := fetch(e.d.Router, pushHost(d1)); code != http.StatusGone || e.r.SharedDisk() {
		t.Fatalf("replaced deploy with a disk: %d", code)
	}
}

// A replaced deploy needs the preview's private services: they wake with it
// and stay awake while it is.
func TestReplacedKeepsPrivateAwake(t *testing.T) {
	e := setup(t)
	e.typed(t, "api", store.TypePrivate, store.ServiceConfig{})
	old := e.previewStack(t, "feat", "a")
	e.previewStack(t, "feat", "b")
	var web store.Deploy
	for _, x := range old {
		if s, _ := e.d.slotOf(x); s.svc.Primary {
			web = x
		}
	}
	e.idle(time.Hour)
	if n := len(e.r.Running()); n != 2 {
		t.Fatalf("%d containers", n)
	}
	e.calls()
	if served(t, e.d.Router, pushHost(web)) != containerName(web) {
		t.Fatal("did not wake")
	}
	if got := e.calls(); strings.Count(got, "unpause") != 2 || !strings.Contains(got, "run "+web.ID) {
		t.Fatalf("wake: %q", got)
	}
	// Only the replaced deploy is in use: its host was used now, the
	// preview's never since.
	e.d.SleepTick(context.Background(), time.Now().Add(pauseAfter-time.Second))
	e.want(t, "in use", "")
	e.idle(time.Hour) // the replaced one falls asleep, on this tick or the last
	e.idle(time.Hour)
	if got := e.calls(); strings.Count(got, "pause") < 3 {
		t.Fatalf("asleep again: %q", got)
	}
}

// At most maxReplaced replaced deploys have a container on the box.
func TestReplacedBound(t *testing.T) {
	e := setup(t)
	var old []store.Deploy
	for _, b := range []string{"b1", "b2", "b3"} {
		var ds []store.Deploy
		for _, c := range []string{"a", "b", "c"} {
			ds = append(ds, previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: b}, SHA: sha(c)}))
		}
		old = append(old, ds[:2]...)
	}
	for _, x := range old[:maxReplaced] {
		if served(t, e.d.Router, pushHost(x)) != containerName(x) {
			t.Fatal("not served")
		}
	}
	// All were used a moment ago: none makes way.
	if code, _ := fetch(e.d.Router, pushHost(old[4])); code != http.StatusServiceUnavailable {
		t.Fatalf("past the bound: %d", code)
	}
	e.idle(6 * time.Minute)
	e.calls()
	if served(t, e.d.Router, pushHost(old[5])) != containerName(old[5]) {
		t.Fatal("no paused deploy made way")
	}
	e.want(t, "the longest idle one makes way", "halt "+old[0].ID+", run "+old[5].ID)
}

// Until a replaced container has drained, its URL is served by it.
func TestReplacedWhileDraining(t *testing.T) {
	e := setup(t)
	e.d.DrainDelay = time.Hour
	d1, _ := e.preview(t, "a")
	e.preview(t, "b")
	e.calls()
	if served(t, e.d.Router, pushHost(d1)) != containerName(d1) {
		t.Fatal("not served while draining")
	}
	e.want(t, "no second container", "")
	e.d.WaitDrains()
	if n := len(e.r.Running()); n != 1 {
		t.Fatalf("%d running after the drain", n)
	}
}

// Requests to every URL of a branch race pushes and sleep. Nothing reaches a
// paused container, and nothing is left behind by the teardown.
func TestReplacedRaces(t *testing.T) {
	e := setup(t)
	e.d.DrainDelay = time.Millisecond // as in serve, a replaced container ends its open requests
	t.Cleanup(e.d.WaitDrains)
	d1, branch := e.preview(t, "a")
	stop := make(chan struct{})
	var tearingDown atomic.Bool // a teardown does not wait for open requests
	var wg sync.WaitGroup
	for _, h := range []string{branch, pushHost(d1)} {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					if code, _ := fetch(e.d.Router, h); code == http.StatusBadGateway && !tearingDown.Load() {
						t.Errorf("%s is routed to a closed port", h)
						return
					}
				}
			}
		})
	}
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				e.idle(time.Hour)
			}
		}
	})
	var last store.Deploy
	for _, c := range []string{"b", "c", "d", "e"} {
		last, _ = e.preview(t, c)
	}
	tearingDown.Store(true)
	if err := e.d.TeardownPreview(context.Background(), last.PreviewID); err != nil {
		t.Error(err)
	}
	close(stop)
	wg.Wait()
	e.d.WaitDrains()
	if n := len(e.r.Running()); n != 0 {
		t.Fatalf("%d containers left behind", n)
	}
	if n := e.r.PausedHits(); n != 0 {
		t.Fatalf("%d requests reached a paused container", n)
	}
}

// hanrel restarts with the container of a replaced deploy left over, and its
// URL is requested while the leftovers are cleaned up: one container of it at
// most, on record, and the URL works.
func TestReplacedRestoreRacesWake(t *testing.T) {
	for range 10 {
		e := setup(t)
		e.d.DrainDelay = time.Hour // d1's container is still there at the "crash"
		d1, _ := e.preview(t, "a")
		d2, branch := e.preview(t, "b")
		old := e.d
		t.Cleanup(func() { e.r.OnDown = nil; old.WaitDrains() }) // the one that crashed is no part of it
		e.d = &Deployer{Store: old.Store, Builder: e.b, Runner: e.r, Router: proxy.NewRouter(), Key: old.Key, BaseDomain: "example.test", DataDir: e.dataDir}
		noRouteOutlives(t, e.r, e.d) // a restarted hanrel has routes of its own
		var wg sync.WaitGroup
		wg.Go(func() {
			if err := e.d.Restore(context.Background()); err != nil {
				t.Error(err)
			}
		})
		waitUntil(t, "the URL known", func() bool { return e.d.Router.Routed(pushHost(d1)) })
		fetch(e.d.Router, pushHost(d1))
		wg.Wait()
		if served(t, e.d.Router, pushHost(d1)) != containerName(d1) || served(t, e.d.Router, branch) != containerName(d2) {
			t.Fatal("not served after the restart")
		}
		if n := len(e.r.Running()); n != 2 || status(t, e, d1.ID).ContainerID == "" {
			t.Fatalf("%d containers, d1 = %+v", n, status(t, e, d1.ID))
		}
	}
}
