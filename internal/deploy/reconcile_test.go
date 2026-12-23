package deploy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

func (e env) reconcileAt(d time.Duration) { e.d.Reconcile(context.Background(), time.Now().Add(d)) }

// remove takes a container away behind hanrel, as docker rm -f does.
func (e env) remove(t *testing.T, id string) {
	t.Helper()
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
	if !r.Due("a", at(0)) || r.Due("a", at(0)) || !r.Due("b", at(0)) {
		t.Fatal("first try")
	}
	r.Up("a", at(1)) // it ran a minute: not long enough
	if !r.Tried("a") || !r.Due("a", at(1)) || r.Wait("a") != 2*time.Minute {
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
	if got := status(t, e, dep.ID); got.Status != "failed" || got.Error != imageMissing {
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
