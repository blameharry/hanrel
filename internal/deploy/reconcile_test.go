package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

func (e env) reconcileAt(d time.Duration) { e.d.Reconcile(context.Background(), time.Now().Add(d)) }

// remove takes a container away behind hanrel, as docker rm -f does.
func (e env) remove(t *testing.T, id string) {
	t.Helper()
	e.r.Kill(id) // not by hanrel, which would have taken its route away first
	if err := e.r.Stop(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileStartsWhatIsDown(t *testing.T) {
	e := setup(t)
	dep := deployOK(t, e)
	worker := e.deployService(t, e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{}))
	private := e.deployService(t, e.typed(t, "api", store.TypePrivate, store.ServiceConfig{}))
	specs := len(e.r.Specs())
	e.reconcileAt(0)
	if len(e.r.Specs()) != specs {
		t.Fatal("started what runs")
	}
	for i, gone := range []func(id string){func(id string) { e.remove(t, id) }, e.r.Kill} {
		for _, id := range []string{dep.ID, worker.ID, private.ID} {
			gone(status(t, e, id).ContainerID)
		}
		e.reconcileAt(time.Duration(i) * time.Hour)
		if n := len(e.r.Running()); n != 3 {
			t.Fatalf("round %d: %d containers run, want 3", i, n)
		}
		if got := served(t, e.d.Router, e.host); got != containerName(dep) {
			t.Fatalf("round %d: the host serves %q", i, got)
		}
	}
	if got := status(t, e, dep.ID); got.Status != "live" || got.ContainerID == dep.ContainerID {
		t.Fatalf("%+v", got)
	}
}

// One that keeps failing is tried after 1, 2, 4 minutes and so on, up to an
// hour, and answers 503 meanwhile, never from an address that is not its own.
func TestReconcileBacksOff(t *testing.T) {
	e := setup(t)
	dep := deployOK(t, e)
	e.remove(t, dep.ContainerID)
	e.r.SetRunErr(errors.New("no space left"))
	tries := func() int { return len(e.r.Specs()) }
	before := tries()
	var at []int
	for m := range 200 {
		n := tries()
		e.reconcileAt(time.Duration(m)*time.Minute + time.Duration(m)*time.Second)
		if tries() > n {
			at = append(at, m)
		}
	}
	if want := []int{0, 1, 3, 7, 15, 31, 63, 122, 181}; !slices.Equal(at, want) {
		t.Fatalf("tried after %v minutes, want %v (%d tries)", at, want, tries()-before)
	}
	if code, _ := fetch(e.d.Router, e.host); code != http.StatusServiceUnavailable {
		t.Fatalf("answers %d", code)
	}
	e.r.SetRunErr(nil)
	e.reconcileAt(5 * time.Hour)
	if served(t, e.d.Router, e.host) != containerName(dep) {
		t.Fatal("not served again")
	}
}

func TestRepairsForgetWhatStaysUp(t *testing.T) {
	var r Repairs
	now := time.Now()
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	bad := errors.New("it broke")
	if !r.Due("a", at(0)) {
		t.Fatal("first try")
	}
	r.Try("a", at(0), bad)
	if r.Due("a", at(0)) || !r.Due("b", at(0)) {
		t.Fatal("tried again at once")
	}
	if !r.Due("a", at(1).Add(-time.Second)) {
		t.Fatal("a look that comes a moment early misses it")
	}
	r.Up("a", at(1)) // it ran a minute: not long enough
	r.Try("a", at(1), bad)
	if !r.Tried("a") || r.Wait("a") != 2*time.Minute {
		t.Fatalf("one that dies again starts over: %v", r.Wait("a"))
	}
	r.Up("a", at(4))
	if !r.Tried("a") {
		t.Fatal("forgotten too soon")
	}
	r.Up("a", at(5))
	if r.Tried("a") {
		t.Fatal("never forgotten")
	}
	for _, err := range []error{ErrRefused, ErrPaused, ErrDiskLow} {
		r.Try("c", at(0), fmt.Errorf("start: %w", err))
	}
	if r.Tried("c") || !r.Due("c", at(0)) {
		t.Fatal("a start the box refused counts as a try")
	}
}

// A start that the box refuses is no failed try: production is back at the first
// look after the firewall, the memory or the disk is in order again.
func TestRefusedStartsDoNotWait(t *testing.T) {
	e := setup(t)
	prod := deployOK(t, e)
	pv, host := e.preview(t, "a")
	for what, block := range map[string]func() (undo func()){
		"egress": func() func() {
			e.d.Egress = func(context.Context) error { return errors.New("no table") }
			return func() { e.d.Egress = nil }
		},
		"memory": func() func() {
			e.d.Memory = func() (uint64, uint64) { return 5, 100 }
			return func() { e.d.Memory = nil }
		},
	} {
		for _, id := range e.r.Running() {
			e.remove(t, id)
		}
		undo := block()
		for m := range 70 {
			e.reconcileAt(time.Duration(m) * time.Minute)
		}
		if n := len(e.r.Running()); n != 0 {
			t.Fatalf("%s: %d started", what, n)
		}
		undo()
		e.reconcileAt(70 * time.Minute)
		if served(t, e.d.Router, e.host) != containerName(prod) || served(t, e.d.Router, host) != containerName(pv) {
			t.Fatalf("%s: not both are back at the next look", what)
		}
		e.reconcileAt(500 * time.Minute) // both have stayed up
	}
}

// While a service waits for its next try its host leads nowhere, and whatever
// starts meanwhile on the port it had is not reached through it.
func TestDownServiceHasNoRoute(t *testing.T) {
	e := setup(t)
	dep := deployOK(t, e)
	addr := status(t, e, dep.ID).Addr
	e.remove(t, dep.ContainerID)
	e.reconcileAt(0) // runs again, on another port
	now := status(t, e, dep.ID)
	e.remove(t, now.ContainerID)
	e.r.SetRunErr(errors.New("no"))
	if !e.d.Router.Routes(now.Addr) {
		t.Fatal("the test sees nothing")
	}
	e.reconcileAt(10 * time.Second) // too early for a try
	if e.d.Router.Routes(now.Addr) || e.d.Router.Routes(addr) {
		t.Fatal("routed to a dead container while it waits")
	}
	if code, _ := fetch(e.d.Router, e.host); code != http.StatusServiceUnavailable {
		t.Fatalf("answers %d", code)
	}
	// Before the first look: a sleeping container of another project comes back
	// on a port that a dead one was routed to.
	e.r.SetRunErr(nil)
	e.reconcileAt(time.Hour)
	other := e.project(t, "other")
	odep := deployOK(t, other)
	other.idle(6 * time.Minute)
	other.idle(time.Hour)
	e.d.Router.Set(e.host, status(t, e, odep.ID).Addr)
	if got := served(t, e.d.Router, other.host); got != "hanrel-other-"+odep.ID {
		t.Fatalf("the other project serves %q", got)
	}
	if got := served(t, e.d.Router, e.host); got != "" {
		t.Fatalf("this host serves %q", got)
	}
}

// What hanrel stopped stays stopped: asleep, retired, being deployed, deleted.
func TestReconcileLeavesHanrelsStopsAlone(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	prod := deployOK(t, e)
	pv, _ := e.preview(t, "a")
	e.asleepForLong()
	specs := len(e.r.Specs())
	none := func(what string) {
		t.Helper()
		e.reconcileAt(0)
		if len(e.r.Specs()) != specs || len(e.r.Running()) != 0 {
			t.Fatalf("%s: started again: %v", what, e.r.Running())
		}
	}
	none("asleep")
	e.remove(t, status(t, e, prod.ID).ContainerID)
	none("asleep, its container removed") // the next visitor starts it
	if err := e.d.StopPreview(context.Background(), pv.PreviewID); err != nil {
		t.Fatal(err)
	}
	none("a stopped preview")
	if served(t, e.d.Router, e.host) != containerName(prod) {
		t.Fatal("production does not wake")
	}
	e.remove(t, status(t, e, prod.ID).ContainerID)
	unlock := e.d.lock(runKey(prod.ServiceID, ""))
	specs = len(e.r.Specs())
	none("while a deploy holds the service")
	unlock()
	e.d.group(groupKey{projectID: e.p.ID}).mu.Lock()
	none("while the group is waking")
	e.d.group(groupKey{projectID: e.p.ID}).mu.Unlock()
	e.reconcileAt(0)
	if served(t, e.d.Router, e.host) != containerName(prod) {
		t.Fatal("not started once nothing was in the way")
	}
}

func TestReconcileKeepsTheRules(t *testing.T) {
	e := setup(t)
	prod := deployOK(t, e)
	pv, host := e.preview(t, "a")
	down := func() {
		for _, id := range e.r.Running() {
			e.remove(t, id)
		}
	}
	down()
	e.d.Egress = func(context.Context) error { return errors.New("no table") }
	e.reconcileAt(0)
	if n := len(e.r.Running()); n != 0 {
		t.Fatalf("%d started without the egress policy", n)
	}
	e.d.Egress = nil
	free := e.disk(50)
	e.reconcileAt(2 * time.Hour)
	if run := e.r.Running(); len(run) != 1 || run[0] != status(t, e, prod.ID).ContainerID {
		t.Fatalf("on a low disk %v run, want production alone", run)
	}
	free.Store(1000)
	down()
	e.d.Memory = func() (uint64, uint64) { return 5, 100 }
	e.reconcileAt(4 * time.Hour)
	if n := len(e.r.Running()); n != 0 {
		t.Fatalf("%d started without memory", n)
	}
	e.d.Memory = nil
	e.reconcileAt(8 * time.Hour)
	if served(t, e.d.Router, e.host) != containerName(prod) || served(t, e.d.Router, host) != containerName(pv) {
		t.Fatal("not both are back")
	}
}

// Production comes first, and one service at a time in each project.
func TestReconcileOrder(t *testing.T) {
	e := setup(t)
	deployOK(t, e)
	for _, n := range []string{"a", "b", "c"} {
		e.deployService(t, e.service(t, n, store.ServiceConfig{}))
	}
	e.preview(t, "a")
	for _, id := range e.r.Running() {
		e.remove(t, id)
	}
	n := len(e.r.Specs())
	var now, most atomic.Int32
	e.r.SetHealth(func(context.Context, string) error {
		most.Store(max(most.Load(), now.Add(1)))
		time.Sleep(20 * time.Millisecond)
		now.Add(-1)
		return nil
	})
	e.reconcileAt(0)
	specs := e.r.Specs()[n:]
	if most.Load() != 1 || len(specs) < 5 {
		t.Fatalf("%d at a time, %d started", most.Load(), len(specs))
	}
	for i, s := range specs {
		if preview := strings.Contains(s.Network, "_pv_"); preview != (i >= 4) {
			t.Fatalf("start %d is on %s", i, s.Network)
		}
	}
}

func TestReconcileWithoutImage(t *testing.T) {
	e := setup(t)
	dep := deployOK(t, e)
	e.remove(t, dep.ContainerID)
	e.r.LoseImage(dep.Image)
	e.reconcileAt(0)
	if got := status(t, e, dep.ID); got.Status != "failed" || got.Error != ImageMissing {
		t.Fatalf("%+v", got)
	}
	if code, _ := fetch(e.d.Router, e.host); code != http.StatusServiceUnavailable {
		t.Fatalf("answers %d", code)
	}
}

func TestReconcilePreviewCompanion(t *testing.T) {
	e := setup(t)
	deployOK(t, e)
	pv, _ := e.preview(t, "a")
	ups := 0
	e.d.Companions = func(_ context.Context, _, previewID string) ([]Companion, error) {
		if previewID != pv.PreviewID {
			t.Errorf("companions of %q", previewID)
		}
		return []Companion{{Container: "hanrel-redis", Up: func(context.Context) error { ups++; return nil }}, {Up: func(context.Context) error { t.Error("the shared one"); return nil }}}, nil
	}
	e.reconcileAt(0)
	e.reconcileAt(0)
	if ups != 1 {
		t.Fatalf("started %d times", ups)
	}
	e.idle(6 * time.Minute)
	e.reconcileAt(time.Hour)
	if ups != 1 {
		t.Fatal("started for a preview that sleeps")
	}
}

// A repair that fails keeps what a failed deploy keeps, for the last try; one
// that works drops it, and one the box refuses says nothing of the app.
func TestFailedRepairKeepsOutput(t *testing.T) {
	e := setup(t)
	e.setEnv(t, "TOKEN", "hunter2-hunter2")
	dep := deployOK(t, e)
	kept := func() string {
		b, err := os.ReadFile(RuntimeLogPath(e.dataDir, dep.ID))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return string(b)
	}
	e.remove(t, dep.ContainerID)
	e.d.Memory = func() (uint64, uint64) { return 5, 100 }
	e.reconcileAt(0)
	if got := kept(); got != "" {
		t.Fatalf("refused: %q", got)
	}
	e.d.Memory = nil
	e.r.SetOutput("cannot reach db with hunter2-hunter2\n", runtime.Postmortem{Exited: true, Code: 3})
	e.r.SetHealthErr(errors.New("not healthy"))
	e.reconcileAt(0)
	if got := kept(); !strings.Contains(got, "cannot reach db with [redacted]") || !strings.Contains(got, "exited with code 3") {
		t.Fatalf("not healthy: %q", got)
	}
	e.r.Kill(status(t, e, dep.ID).ContainerID)
	e.r.SetRunErr(&runtime.NotStartedError{Why: "the command was not found"})
	e.reconcileAt(time.Hour)
	if got := kept(); !strings.Contains(got, "the command was not found") || strings.Contains(got, "code 3") || status(t, e, dep.ID).ContainerID != "" {
		t.Fatalf("not started: %q, container %q", got, status(t, e, dep.ID).ContainerID)
	}
	e.r.SetRunErr(nil)
	e.r.SetHealthErr(nil)
	e.reconcileAt(5 * time.Hour)
	if got := kept(); got != "" || served(t, e.d.Router, e.host) != containerName(dep) {
		t.Fatalf("back: %q", got)
	}
}

// An app that was only slow comes up in the container whose start counted as
// failed. The output kept of that goes, so that it does not explain a later one.
func TestSlowStartDropsOutput(t *testing.T) {
	e := setup(t)
	dep := deployOK(t, e)
	e.remove(t, dep.ContainerID)
	e.r.SetHealthErr(errors.New("not healthy"))
	e.reconcileAt(0)
	c := status(t, e, dep.ID).ContainerID
	if !HasRuntimeLog(e.dataDir, dep.ID) || c == "" {
		t.Fatalf("nothing kept of a slow start, or its container %q is gone", c)
	}
	e.reconcileAt(time.Minute)
	if !HasRuntimeLog(e.dataDir, dep.ID) {
		t.Fatal("dropped while it does not answer")
	}
	e.r.SetHealthErr(nil)
	e.reconcileAt(2 * time.Minute)
	if HasRuntimeLog(e.dataDir, dep.ID) || status(t, e, dep.ID).ContainerID != c {
		t.Fatal("kept though the app is up, or the app was started anew")
	}
}

// Its logs cannot say why a service does not wake that the box refuses to start.
func TestRefusedWakeSaysWhy(t *testing.T) {
	for want, block := range map[string]func(e env){
		"short of memory":         func(e env) { e.d.Memory = func() (uint64, uint64) { return 5, 100 } },
		"failed a firewall check": func(e env) { e.d.Egress = func(context.Context) error { return errors.New("no table") } },
	} {
		e := setup(t)
		e.productionSleeps(t, store.SleepOn)
		deployOK(t, e)
		e.asleepForLong()
		block(e)
		if code, body := fetch(e.d.Router, e.host); code != http.StatusServiceUnavailable || !strings.Contains(body, want) {
			t.Errorf("%d %q, want %q", code, body, want)
		}
	}
}
