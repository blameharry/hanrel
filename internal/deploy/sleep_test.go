package deploy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/proxy"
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
		"gone":    {func(e env, dep store.Deploy) { _ = e.r.Stop(context.Background(), dep.ContainerID) }, "run"},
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
