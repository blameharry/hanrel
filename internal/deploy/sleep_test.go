package deploy

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

func (e env) idle(d time.Duration) { e.d.SleepTick(context.Background(), time.Now().Add(d)) }

// calls is what happened to containers since the last call, without the
// project prefix and sorted (members of a group are handled in parallel).
func (e env) calls() string {
	var out []string
	for _, c := range e.r.Calls() {
		out = append(out, strings.Replace(c, "hanrel-app-", "", 1))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func (e env) want(t *testing.T, what, want string) {
	t.Helper()
	parts := strings.Split(want, ", ")
	slices.Sort(parts)
	want = strings.Join(parts, ", ")
	if got := e.calls(); got != want {
		t.Fatalf("%s: %q, want %q", what, got, want)
	}
}

func (e env) preview(t *testing.T, commit string) (store.Deploy, string) {
	t.Helper()
	dep := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha(commit)})
	return dep, PreviewHost(must(PreviewLabel("app", "feat")), "example.test")
}

func (e env) productionSleeps(t *testing.T, mode string) {
	t.Helper()
	web, err := e.d.Store.PrimaryService(e.p.ID)
	if err == nil {
		err = e.d.Store.SetServiceConfig(web, store.ServiceConfig{Sleep: mode})
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestSleepTiers(t *testing.T) {
	e := setup(t)
	prod := deployOK(t, e)
	pv, branch := e.preview(t, "a")
	push := PreviewHost(must(DeployLabel("app", pv.ID)), "example.test")
	e.calls()

	e.idle(4 * time.Minute)
	e.want(t, "4 minutes", "")
	e.idle(6 * time.Minute)
	e.want(t, "6 minutes", "pause "+pv.ID)
	if served(t, e.d.Router, push) != containerName(pv) {
		t.Fatal("paused preview did not wake")
	}
	e.want(t, "wake", "unpause "+pv.ID)
	if served(t, e.d.Router, branch) != containerName(pv) {
		t.Fatal("branch host")
	}

	e.idle(6 * time.Minute)
	e.idle(29 * time.Minute)
	e.want(t, "29 minutes", "pause "+pv.ID)
	e.idle(31 * time.Minute)
	e.idle(41 * time.Minute)
	e.want(t, "31 minutes", "halt "+pv.ID)
	if served(t, e.d.Router, branch) != containerName(pv) {
		t.Fatal("stopped preview did not wake")
	}
	e.want(t, "wake", "start "+pv.ID)
	if served(t, e.d.Router, e.host) != containerName(prod) || e.r.PausedHits() != 0 {
		t.Fatal("production, or a request to a paused container")
	}
}

func TestSleepSetting(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	prod := deployOK(t, e)
	e.calls()
	e.idle(time.Hour)
	e.want(t, "production, on", "pause "+prod.ID)
	e.productionSleeps(t, store.SleepOff)
	e.preview(t, "a")
	e.calls()
	e.idle(time.Hour)
	e.want(t, "preview, off (production halts by its own config)", "halt "+prod.ID)
}

// A private service sleeps and wakes with the web service, unless a worker
// that may call it is awake. Workers never sleep.
func TestSleepGroup(t *testing.T) {
	for _, worker := range []bool{false, true} {
		e := setup(t)
		e.typed(t, "api", store.TypePrivate, store.ServiceConfig{})
		if worker {
			e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{})
		}
		deps := e.previewStack(t, "feat", "a")
		id := map[string]string{}
		for _, x := range deps {
			s, err := e.d.slotOf(x)
			if err != nil {
				t.Fatal(err)
			}
			id[s.svc.Name] = x.ID
		}
		branch := PreviewHost(must(PreviewLabel("app", "feat")), "example.test")
		sorted := func(verb string) string {
			names := []string{verb + " " + id["web"]}
			if !worker {
				names = append(names, verb+" "+id["api"])
			}
			return strings.Join(names, ", ")
		}
		e.calls()
		for _, step := range []struct {
			idle       time.Duration
			down, wake string
		}{{6 * time.Minute, "pause", "unpause"}, {time.Hour, "halt", "start"}} {
			e.idle(6 * time.Minute)
			if step.idle > haltAfter {
				e.calls()
				e.idle(step.idle)
			}
			e.want(t, step.down, sorted(step.down))
			if served(t, e.d.Router, branch) != containerName(store.Deploy{ID: id["web"]}) {
				t.Fatal("did not wake")
			}
			e.want(t, step.wake, sorted(step.wake))
		}
	}
}

// Without a public service nothing could wake a private one.
func TestPrivateAloneStaysAwake(t *testing.T) {
	e := setup(t)
	e.deployService(t, e.typed(t, "api", store.TypePrivate, store.ServiceConfig{Sleep: store.SleepOn}))
	e.calls()
	e.idle(time.Hour)
	e.want(t, "private alone", "")
}

// A container that cannot start again is replaced, once.
func TestWakeReplacesContainer(t *testing.T) {
	e := setup(t)
	pv, branch := e.preview(t, "a")
	e.idle(time.Hour)
	e.idle(time.Hour)
	e.calls()
	e.r.SetStartErr(errors.New("port is already allocated"))
	if served(t, e.d.Router, branch) != containerName(pv) {
		t.Fatal("did not wake")
	}
	e.want(t, "replaced", "run "+pv.ID)
	if now := status(t, e, pv.ID); now.ContainerID == pv.ContainerID || now.Addr == pv.Addr || now.Status != "live" {
		t.Fatalf("recorded %+v", now)
	}
}

func TestWakeFails(t *testing.T) {
	e := setup(t)
	pv, branch := e.preview(t, "a")
	e.idle(time.Hour)
	e.idle(time.Hour)
	e.calls()
	e.r.SetHealthErr(errors.New("boom"))
	for range 3 {
		if code, body := fetch(e.d.Router, branch); code != http.StatusServiceUnavailable || strings.Contains(body, "boom") {
			t.Fatalf("%d %q", code, body)
		}
	}
	e.want(t, "one try, one replacement, then stopped", "halt "+pv.ID+", run "+pv.ID+", start "+pv.ID)
	if len(e.r.Running()) != 0 {
		t.Fatal("the broken container still runs")
	}
}

// Starting a stopped container is a container start: no egress policy, no
// start. Resuming a paused one is not.
func TestWakeChecksEgress(t *testing.T) {
	e := setup(t)
	pv, branch := e.preview(t, "a")
	e.d.Egress = func(context.Context) error { return errors.New("table missing") }
	e.idle(6 * time.Minute)
	if served(t, e.d.Router, branch) != containerName(pv) {
		t.Fatal("paused preview did not wake")
	}
	e.idle(6 * time.Minute)
	e.idle(time.Hour)
	e.calls()
	if code, _ := fetch(e.d.Router, branch); code != http.StatusServiceUnavailable {
		t.Fatalf("started without the egress table: %d", code)
	}
	e.want(t, "nothing starts", "")
	if now := status(t, e, pv.ID); now.ContainerID != pv.ContainerID {
		t.Fatal("the stopped container was thrown away")
	}
}

func TestDeployWhileAsleep(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	d1 := deployOK(t, e)
	e.idle(time.Hour)
	e.calls()

	// A deploy that fails leaves the old one asleep, and able to wake.
	e.r.SetHealthErr(errors.New("boom"))
	if _, err := e.d.Deploy(context.Background(), e.p.ID, "main"); err == nil {
		t.Fatal("deploy succeeded")
	}
	e.r.SetHealthErr(nil)
	e.calls()
	if served(t, e.d.Router, e.host) != containerName(d1) {
		t.Fatal("the old deploy did not wake")
	}
	e.want(t, "wake", "unpause "+d1.ID)

	e.idle(time.Hour)
	e.idle(time.Hour)
	e.calls()
	d2 := deployOK(t, e)
	e.want(t, "the old one is replaced without waking", "run "+d2.ID)
	if served(t, e.d.Router, e.host) != containerName(d2) || len(e.r.Running()) != 1 {
		t.Fatal("the new deploy does not serve alone")
	}

	e.idle(time.Hour)
	d3, err := e.d.Rollback(context.Background(), d1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if served(t, e.d.Router, e.host) != containerName(d3) || len(e.r.Running()) != 1 {
		t.Fatal("rollback while asleep")
	}
	e.idle(6 * time.Minute)
	if served(t, e.d.Router, e.host) != containerName(d3) || e.r.PausedHits() != 0 {
		t.Fatal("asleep again after the rollback")
	}
}

// A sleeping service wakes while its next version builds, and one being
// released does not fall asleep.
func TestWakeDuringBuild(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	d1 := deployOK(t, e)
	e.idle(time.Hour)
	e.b.Block = make(chan struct{})
	done := make(chan store.Deploy)
	go func() {
		dep, _ := e.d.Deploy(context.Background(), e.p.ID, "main")
		done <- dep
	}()
	waitUntil(t, "the build", func() bool { return len(e.b.Requests()) == 2 })
	if served(t, e.d.Router, e.host) != containerName(d1) {
		t.Fatal("a build held up the wake")
	}
	e.r.SetHealthDelay(300 * time.Millisecond)
	close(e.b.Block)
	waitUntil(t, "the release", func() bool { return len(e.r.Running()) == 2 })
	e.calls()
	e.idle(time.Hour)
	e.want(t, "during a release", "")
	d2 := <-done
	if served(t, e.d.Router, e.host) != containerName(d2) {
		t.Fatal("the new deploy does not serve")
	}
}

// Waking one service of a preview never starts a second container on a disk
// that is moving between two.
func TestDiskReleaseWhileAsleep(t *testing.T) {
	e := setup(t)
	svc := e.service(t, "files", store.ServiceConfig{DiskPath: "/data", Sleep: store.SleepOn})
	e.productionSleeps(t, store.SleepOn)
	deployOK(t, e)
	e.deployService(t, svc)
	e.idle(time.Hour)
	e.idle(time.Hour)
	e.r.SetHealthDelay(100 * time.Millisecond)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				served(t, e.d.Router, e.host)
			}
		}
	})
	last := e.deployService(t, svc)
	close(stop)
	wg.Wait()
	if e.r.SharedDisk() || served(t, e.d.Router, "app-files.example.test") != containerName(last) {
		t.Fatal("two containers shared the disk, or the new one does not serve")
	}
}

// hanrel restarts while services sleep: they stay asleep, whatever tier, and
// the next request wakes them. So does a box that rebooted.
func TestRestoreAsleep(t *testing.T) {
	for name, tc := range map[string]struct {
		before func(e env, dep store.Deploy)
		wake   string
	}{
		"paused":  {func(e env, _ store.Deploy) { e.idle(6 * time.Minute) }, "unpause"},
		"stopped": {func(e env, _ store.Deploy) { e.idle(time.Hour); e.idle(time.Hour) }, "start"},
		"reboot":  {func(e env, dep store.Deploy) { e.r.Kill(dep.ContainerID) }, "start"},
		"gone": {func(e env, dep store.Deploy) {
			e.r.Kill(dep.ContainerID)
			_ = e.r.Stop(context.Background(), dep.ContainerID)
		}, "run"},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			prod := deployOK(t, e)
			pv, branch := e.preview(t, "a")
			tc.before(e, pv)
			e.calls()
			d := &Deployer{Store: e.d.Store, Builder: e.b, Runner: e.r, Router: proxy.NewRouter(), Key: e.d.Key, BaseDomain: "example.test", DataDir: e.dataDir}
			e.d = d
			if err := d.Restore(context.Background()); err != nil {
				t.Fatal(err)
			}
			e.want(t, "restore", "")
			if served(t, d.Router, e.host) != containerName(prod) || served(t, d.Router, branch) != containerName(pv) {
				t.Fatal("not served after the restart")
			}
			e.want(t, "wake", tc.wake+" "+pv.ID)
			// The idle clock runs on.
			e.idle(6 * time.Minute)
			e.idle(time.Hour)
			e.want(t, "sleeps again", "halt "+pv.ID+", pause "+pv.ID)
		})
	}
}

func TestTeardownWhileAsleep(t *testing.T) {
	e := setup(t)
	pv, branch := e.preview(t, "a")
	e.idle(time.Hour)
	if err := e.d.TeardownPreview(context.Background(), pv.PreviewID); err != nil {
		t.Fatal(err)
	}
	if code, _ := fetch(e.d.Router, branch); code != http.StatusNotFound || len(e.r.Running()) != 0 {
		t.Fatalf("after teardown: %d, %d running", code, len(e.r.Running()))
	}
}

// Teardown racing a wake leaves no route and no container.
func TestTeardownRacesWake(t *testing.T) {
	for range 20 {
		e := setup(t)
		pv, branch := e.preview(t, "a")
		e.idle(time.Hour)
		e.idle(time.Hour)
		var wg sync.WaitGroup
		wg.Go(func() { fetch(e.d.Router, branch) })
		wg.Go(func() {
			if err := e.d.TeardownPreview(context.Background(), pv.PreviewID); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
		if code, _ := fetch(e.d.Router, branch); code != http.StatusNotFound || len(e.r.Running()) != 0 {
			t.Fatalf("%d, %d running", code, len(e.r.Running()))
		}
		if now := status(t, e, pv.ID); now.Status != "superseded" {
			t.Fatalf("status %q", now.Status)
		}
	}
}

// Short of memory, a wake stops the paused group idle the longest, and
// refuses to start anything when that is not enough.
func TestWakeNeedsMemory(t *testing.T) {
	e := setup(t)
	var ids, hosts []string
	for i, b := range []string{"one", "two", "three"} {
		dep := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: b}, SHA: sha(string(rune('a' + i)))})
		ids, hosts = append(ids, dep.ID), append(hosts, PreviewHost(must(PreviewLabel("app", b)), "example.test"))
	}
	e.idle(6 * time.Minute)
	e.idle(time.Hour)
	for _, h := range hosts[1:] { // two, then three
		served(t, e.d.Router, h)
	}
	e.idle(6 * time.Minute)
	e.calls() // one is stopped, two and three are paused
	free := uint64(0)
	e.d.Memory = func() (uint64, uint64) {
		if free == 0 {
			free = 5
			return 5, 100
		}
		return 50, 100
	}
	if served(t, e.d.Router, hosts[0]) == "" {
		t.Fatal("did not wake after making room")
	}
	e.want(t, "make room", "halt "+ids[1]+", start "+ids[0])

	e.d.Memory = func() (uint64, uint64) { return 5, 100 }
	if code, _ := fetch(e.d.Router, hosts[1]); code != http.StatusServiceUnavailable {
		t.Fatalf("started without memory: %d", code)
	}
	e.want(t, "no room", "halt "+ids[2])
}

// Shutdown ends a wake in progress and starts no new one.
func TestWaitDrainsEndsWakes(t *testing.T) {
	e := setup(t)
	_, branch := e.preview(t, "a")
	e.idle(time.Hour)
	e.d.WaitDrains()
	if code, _ := fetch(e.d.Router, branch); code != http.StatusServiceUnavailable {
		t.Fatalf("woken after shutdown: %d", code)
	}
}

func TestParseMemInfo(t *testing.T) {
	avail, total := parseMemInfo("MemTotal:       32768 kB\nMemFree:  1 kB\nMemAvailable:   1024 kB\nHugePages_Total:       0\n")
	if avail != 1<<20 || total != 32<<20 {
		t.Fatalf("%d of %d", avail, total)
	}
}

// A preview's companion (its Redis) sleeps and wakes with it, is up before the
// services, and is needed by a deploy into a sleeping preview.
func TestCompanionSleepsWithPreview(t *testing.T) {
	for _, worker := range []bool{false, true} {
		e := setup(t)
		if worker {
			e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{})
		}
		spec := runtime.RunSpec{Name: "hanrel-app-redis", Image: "redis"}
		if _, err := e.r.Run(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
		sharedUp := 0 // one other previews use: woken with this one, never paused or stopped
		up := func(ctx context.Context) error {
			if n := len(e.r.Running()); !worker && n != 0 {
				t.Errorf("%d services were up before it", n)
			}
			_ = e.r.Stop(ctx, spec.Name)
			_, err := e.r.Run(ctx, spec)
			return err
		}
		e.d.Companions = func(_ context.Context, _, previewID string) ([]Companion, error) {
			if previewID == "" {
				t.Error("asked for production")
			}
			shared := Companion{Up: func(context.Context) error { sharedUp++; return nil }}
			return []Companion{{Container: spec.Name, Up: up}, shared}, nil
		}
		deployOK(t, e)
		e.idle(time.Hour) // production alone: nothing sleeps
		e.remove(t, status(t, e, deployIDs(t, e)[0]).ContainerID)
		deps := e.previewStack(t, "feat", "a")
		branch := PreviewHost(must(PreviewLabel("app", "feat")), "example.test")
		web := deps[0]
		e.calls()
		e.idle(6 * time.Minute)
		if worker {
			e.want(t, "a worker may use it", "pause "+web.ID)
			if !e.d.Awake(e.p.ID, web.PreviewID) {
				t.Error("asleep, with a worker running")
			}
			continue
		}
		e.want(t, "paused together", "pause "+web.ID+", pause redis")
		if e.d.Awake(e.p.ID, web.PreviewID) {
			t.Error("awake while everything is paused")
		}
		old := e.d.group(groupKey{projectID: e.p.ID, previewID: web.PreviewID, deployID: "dep_old"})
		old.asleep = false
		if !e.d.Awake(e.p.ID, web.PreviewID) {
			t.Error("asleep while a replaced deploy of it is awake")
		}
		old.asleep = true
		sharedUp = 0
		served(t, e.d.Router, branch)
		if sharedUp != 1 || !e.d.Awake(e.p.ID, web.PreviewID) {
			t.Errorf("a wake brought the shared one up %d times", sharedUp)
		}
		e.want(t, "resumed together", "unpause "+web.ID+", unpause redis")
		e.idle(6 * time.Minute)
		e.idle(time.Hour)
		e.calls()
		if served(t, e.d.Router, branch) != containerName(web) {
			t.Fatal("did not wake")
		}
		e.want(t, "started again", "run redis, start "+web.ID)
		e.idle(6 * time.Minute)
		e.calls()
		next := e.previewStack(t, "feat", "b")[0]
		if got := e.calls(); !strings.Contains(got, "unpause redis") || !strings.Contains(got, "run "+next.ID) {
			t.Fatalf("a push into the sleeping preview: %q", got)
		}
	}
}

func deployIDs(t *testing.T, e env) []string {
	t.Helper()
	ds, err := e.d.Store.ListDeploys(e.p.ID, "", -1)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, d := range ds {
		ids = append(ids, d.ID)
	}
	return ids
}

// A stop whose cleanup comes after a push has made the preview active again
// leaves the push's deploy alone, asleep or awake.
func TestStopRacesWakeAndPush(t *testing.T) {
	for range 20 {
		e := setup(t)
		d1, branch := e.preview(t, "a")
		e.idle(time.Hour)
		e.idle(time.Hour)
		var wg sync.WaitGroup
		wg.Go(func() { _ = e.d.StopPreview(context.Background(), d1.PreviewID) })
		wg.Go(func() { fetch(e.d.Router, branch) })
		var d2 store.Deploy
		wg.Go(func() {
			dep, err := prepareOne(e.d, e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("b")})
			if err == nil {
				d2, _ = e.d.Execute(context.Background(), dep)
			}
		})
		wg.Wait()
		live, err := e.d.Store.LiveSlotDeploy(d1.ServiceID, d1.PreviewID)
		want := 0
		if err == nil {
			want = 1
			if live.ID == d2.ID && served(t, e.d.Router, branch) != containerName(d2) {
				t.Fatal("the push's deploy is live but not served")
			}
		}
		if n := len(e.r.Running()); n != want {
			t.Fatalf("%d running, %d live", n, want)
		}
	}
}

// twoWebs is a project whose two production web services sleep, with their
// hosts.
func twoWebs(t *testing.T) (e env, a, b store.Deploy, hostB string) {
	t.Helper()
	e = setup(t)
	e.productionSleeps(t, store.SleepOn)
	svc := e.service(t, "docs", store.ServiceConfig{Sleep: store.SleepOn})
	return e, deployOK(t, e), e.deployService(t, svc), "app-docs.example.test"
}

// A wake for a broken service leaves its awake neighbour alone, even one that
// fails a health check at that moment: it keeps its container and its route.
func TestWakeLeavesAwakeNeighbour(t *testing.T) {
	e, a, b, hostB := twoWebs(t)
	e.idle(6 * time.Minute)
	e.idle(time.Hour)
	e.r.SetHealth(func(_ context.Context, name string) error {
		if name == containerName(b) {
			return errors.New("broken")
		}
		return nil
	})
	if served(t, e.d.Router, e.host) != containerName(a) {
		t.Fatal("the healthy service did not wake")
	}
	e.r.SetHealthErr(errors.New("slow right now")) // now nothing passes
	e.calls()
	e.d.Router.SetAsleep([]string{hostB}, e.d.waker(groupKey{projectID: e.p.ID})) // past the pause between tries
	if code, _ := fetch(e.d.Router, hostB); code != http.StatusServiceUnavailable {
		t.Fatalf("broken service: %d", code)
	}
	if got := e.calls(); strings.Contains(got, a.ID) {
		t.Fatalf("the neighbour was touched: %q", got)
	}
	if served(t, e.d.Router, e.host) != containerName(a) {
		t.Fatal("the neighbour is gone")
	}
}

// A healthy service serves as soon as it is up, not when the slowest is.
func TestWakeDoesNotWaitForTheSlowest(t *testing.T) {
	e, a, b, hostB := twoWebs(t)
	e.idle(6 * time.Minute)
	e.idle(time.Hour)
	release := make(chan struct{})
	e.r.SetHealth(func(_ context.Context, name string) error {
		if name == containerName(b) {
			<-release
		}
		return nil
	})
	slow := make(chan string)
	go func() { slow <- served(t, e.d.Router, hostB) }()
	if served(t, e.d.Router, e.host) != containerName(a) { // would hang until the slow one is up
		t.Fatal("the healthy service did not wake")
	}
	close(release)
	if got := <-slow; got != containerName(b) {
		t.Fatalf("the slow service: %q", got)
	}
}

// The time a wake has does not run while it waits for its turn.
func TestWakeTimeStartsWithTheLock(t *testing.T) {
	e := setup(t)
	_, branch := e.preview(t, "a")
	e.idle(6 * time.Minute)
	e.idle(time.Hour)
	var left time.Duration
	e.r.SetHealth(func(ctx context.Context, _ string) error {
		end, _ := ctx.Deadline()
		left = time.Until(end)
		return nil
	})
	pvs, _ := e.d.Store.ListPreviews(e.p.ID)
	g := e.d.group(groupKey{projectID: e.p.ID, previewID: pvs[0].ID})
	g.mu.Lock()
	time.AfterFunc(300*time.Millisecond, g.mu.Unlock)
	if served(t, e.d.Router, branch) == "" || left < wakeTimeout-250*time.Millisecond {
		t.Fatalf("%v left for the health check", left)
	}
}

// Whatever happens, a route never points at a port its container no longer
// holds: Docker may give that port to another project. Closed ports answer
// 502, so there is never one, and a host only ever serves its own service.
func TestRoutesNeverOutliveContainers(t *testing.T) {
	for seed := range uint64(6) {
		e, _, _, hostB := twoWebs(t)
		e.d.DrainDelay = time.Millisecond // as in serve, a replaced container ends its open requests
		t.Cleanup(e.d.WaitDrains)
		docs, _ := e.d.Store.GetService(e.p.ID, "docs")
		web, _ := e.d.Store.PrimaryService(e.p.ID)
		rnd := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // a repeatable test order
		flaky := func(p float64) func(context.Context, string) error {
			return func(context.Context, string) error {
				if p > 0 && time.Now().UnixNano()%10 < int64(p*10) {
					return errors.New("unhealthy")
				}
				return nil
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		for h, svc := range map[string]store.Service{e.host: web, hostB: docs} {
			wg.Go(func() {
				for ctx.Err() == nil {
					code, body := fetch(e.d.Router, h)
					if code == http.StatusBadGateway {
						t.Errorf("seed %d: %s is routed to a closed port", seed, h)
						return
					}
					if code == http.StatusOK {
						if x, err := e.d.Store.GetDeploy(strings.TrimPrefix(body, "hanrel-app-")); err != nil || x.ServiceID != svc.ID {
							t.Errorf("seed %d: %s serves %s", seed, h, body)
							return
						}
					}
				}
			})
		}
		for range 40 {
			switch rnd.IntN(6) {
			case 0, 1:
				e.idle(6 * time.Minute)
			case 2:
				e.idle(6 * time.Minute)
				e.idle(time.Hour)
			case 3:
				e.r.SetHealth(flaky([]float64{0, 0.5, 1}[rnd.IntN(3)]))
			case 4:
				e.r.SetStartErr([]error{nil, errors.New("port taken")}[rnd.IntN(2)])
			case 5:
				dep, err := e.d.PrepareService([]store.Service{web, docs}[rnd.IntN(2)], "main")
				if err != nil {
					t.Fatal(err)
				}
				_, _ = e.d.Execute(context.Background(), dep) // may fail its health check
			}
		}
		cancel()
		wg.Wait()
		if e.r.PausedHits() != 0 {
			t.Fatalf("seed %d: a request reached a paused container", seed)
		}
	}
}

// A deploy of a service with a disk fails while its neighbour is broken. The
// old container comes back and is routed: the group is awake, and nothing
// stops it later behind its route.
func TestFailedDiskDeployStaysUp(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	docs := e.service(t, "docs", store.ServiceConfig{Sleep: store.SleepOn, DiskPath: "/data"})
	web, old := deployOK(t, e), e.deployService(t, docs)
	const host = "app-docs.example.test"
	e.idle(6 * time.Minute)
	e.idle(time.Hour)
	swapping := make(chan struct{})
	var once sync.Once
	e.r.SetHealth(func(_ context.Context, name string) error {
		if name == containerName(old) {
			return nil
		}
		if name != containerName(web) { // the new docs container, in the middle of the swap
			once.Do(func() { close(swapping) })
			time.Sleep(100 * time.Millisecond)
		}
		return errors.New("broken")
	})
	dep, err := e.d.PrepareService(docs, "main")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.d.Execute(context.Background(), dep)
	}()
	<-swapping
	e.d.Router.SetAsleep([]string{e.host}, e.d.waker(groupKey{projectID: e.p.ID}))
	if code, _ := fetch(e.d.Router, e.host); code != http.StatusServiceUnavailable { // a wake during the swap
		t.Fatalf("broken neighbour: %d", code)
	}
	<-done
	if served(t, e.d.Router, host) != containerName(old) {
		t.Fatal("the old container did not come back")
	}
	e.calls()
	g := e.d.group(groupKey{projectID: e.p.ID})
	if g.asleep {
		t.Fatal("the group counts as asleep while a service of it is routed")
	}
	g.asleep, g.since = true, time.Time{} // even if it ever did
	e.idle(time.Hour)
	if got := e.calls(); strings.Contains(got, "halt "+old.ID) {
		t.Fatalf("a routed service was stopped: %q", got)
	}
	if code, body := fetch(e.d.Router, host); code != http.StatusOK || body != containerName(old) {
		t.Fatalf("after that: %d %q", code, body)
	}
}

// After a reboot, a request wakes a preview while its private service, which a
// worker keeps awake, is being restored: it comes up once.
func TestRestoreRacesWake(t *testing.T) {
	for range 10 {
		e := setup(t)
		e.typed(t, "api", store.TypePrivate, store.ServiceConfig{})
		e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{})
		deps := e.previewStack(t, "feat", "a")
		branch := PreviewHost(must(PreviewLabel("app", "feat")), "example.test")
		for _, x := range deps {
			e.r.Kill(status(t, e, x.ID).ContainerID)
		}
		e.calls()
		e.d = &Deployer{Store: e.d.Store, Builder: e.b, Runner: e.r, Router: proxy.NewRouter(), Key: e.d.Key, BaseDomain: "example.test", DataDir: e.dataDir}
		var wg sync.WaitGroup
		wg.Go(func() {
			if err := e.d.Restore(context.Background()); err != nil {
				t.Error(err)
			}
		})
		waitUntil(t, "the preview to be served", func() bool { return served(t, e.d.Router, branch) != "" })
		wg.Wait()
		if n := len(e.r.Running()); n != 3 {
			t.Fatalf("%d containers, want 3: %s", n, e.calls())
		}
	}
}

// After a restart a sleeping preview does not wait for its turn behind
// production, or answer 503 until then: its next request wakes it. One that
// does not sleep still waits.
func TestSleepingPreviewWakesBeforeItsTurn(t *testing.T) {
	for _, sleep := range []string{"", store.SleepOff} {
		e := setup(t)
		e.productionSleeps(t, sleep)
		prod := deployOK(t, e)
		pv, branch := e.preview(t, "a")
		for _, id := range e.r.Running() {
			e.r.Kill(id)
		}
		e.d = &Deployer{Store: e.d.Store, Builder: e.b, Runner: e.r, Router: proxy.NewRouter(), Key: e.d.Key, BaseDomain: "example.test", DataDir: e.dataDir}
		e.calls()
		restoring, err := e.d.BeginRestore(context.Background())
		if err == nil {
			err = restoring.Production(context.Background(), nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := e.calls(); strings.Contains(got, pv.ID) || !strings.Contains(got, prod.ID) {
			t.Fatalf("sleep %q: restored with production: %q", sleep, got)
		}
		code, body := fetch(e.d.Router, branch)
		if sleep == "" && (code != http.StatusOK || body != containerName(pv)) {
			t.Fatalf("a sleeping preview answers %d %q before its turn", code, body)
		}
		if sleep == store.SleepOff && code != http.StatusServiceUnavailable {
			t.Fatalf("a preview to be restored answers %d before its turn", code)
		}
		if err := restoring.Previews(context.Background()); err != nil {
			t.Fatal(err)
		}
		if served(t, e.d.Router, branch) != containerName(pv) || len(e.r.Running()) != 2 {
			t.Fatalf("sleep %q: after its turn: %d containers", sleep, len(e.r.Running()))
		}
	}
}
