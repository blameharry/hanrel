package deploy

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/store"
)

// restoreWithErr is a restart of hanrel during which Docker cannot say how any
// container is.
func (e env) restoreWithErr(t *testing.T) {
	t.Helper()
	e.d.Router = proxy.NewRouter()
	e.r.SetInspectErr(errors.New("docker: i/o timeout"))
	err := e.d.Restore(context.Background())
	e.r.SetInspectErr(nil)
	if err == nil || errors.Is(err, ErrHostsUnread) {
		t.Fatalf("restore: %v, want an error that stops nothing", err)
	}
}

// One error of Docker's during a restart does not leave an app that runs
// unserved.
func TestReconcileServesWhatRuns(t *testing.T) {
	e := setup(t)
	prod := deployOK(t, e)
	pv, branch := e.preview(t, "a")
	e.restoreWithErr(t)
	want := func(what string, code int, hosts ...string) {
		t.Helper()
		for _, h := range hosts {
			if got, _ := fetch(e.d.Router, h); got != code {
				t.Errorf("%s: %s answers %d, want %d", what, h, got, code)
			}
		}
	}
	want("after the restore", http.StatusServiceUnavailable, e.host, branch, pushHost(pv))
	specs := len(e.r.Specs())

	e.r.SetHealthErr(errors.New("no"))
	e.reconcileAt(0)
	want("not healthy", http.StatusServiceUnavailable, e.host, branch)
	e.r.SetHealthErr(nil)

	unlock := e.d.lock(runKey(prod.ServiceID, ""))
	e.reconcileAt(0)
	want("while it is being deployed", http.StatusServiceUnavailable, e.host)
	want("the other one", http.StatusOK, branch, pushHost(pv))
	unlock()
	e.reconcileAt(0)
	want("healthy", http.StatusOK, e.host)
	if served(t, e.d.Router, e.host) != containerName(prod) || len(e.r.Specs()) != specs {
		t.Error("it was started again, not only served")
	}
}

// Nor one that was asleep, which nobody else would resume.
func TestReconcileServesWhatWasPaused(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	prod := deployOK(t, e)
	e.idle(6 * time.Minute)
	e.d = &Deployer{Store: e.d.Store, Builder: e.b, Runner: e.r, Router: proxy.NewRouter(), Key: e.d.Key, BaseDomain: "example.test", DataDir: e.dataDir}
	noRouteOutlives(t, e.r, e.d)
	e.restoreWithErr(t)
	e.reconcileAt(0)
	if served(t, e.d.Router, e.host) != containerName(prod) || e.r.PausedHits() != 0 {
		t.Error("not resumed")
	}
}

// What is not served for a reason stays so.
func TestReconcileLeavesUnservedAlone(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	deployOK(t, e)
	pv, branch := e.preview(t, "a")
	e.idle(6 * time.Minute)
	e.calls()
	e.reconcileAt(0)
	e.want(t, "asleep", "")

	served(t, e.d.Router, branch) // awake again
	e.d.Router.SetDown(branch)
	var low bool
	e.d.DiskFree = func() (DiskSpace, error) {
		if low {
			return DiskSpace{Free: 1}, nil
		}
		return DiskSpace{Free: 1 << 50}, nil
	}
	low = true
	e.d.CheckDisk(context.Background())
	e.reconcileAt(0)
	if code, _ := fetch(e.d.Router, branch); code != http.StatusServiceUnavailable {
		t.Errorf("a preview while the disk is low answers %d", code)
	}
	low = false
	e.d.CheckDisk(context.Background())
	if err := e.d.StopPreview(context.Background(), pv.PreviewID); err != nil {
		t.Fatal(err)
	}
	e.reconcileAt(0)
	if e.d.Router.Routed(branch) {
		t.Error("a stopped preview is served")
	}
}

// Without the database nothing can be served, and serve has to know.
func TestRestoreWithoutDatabase(t *testing.T) {
	e := setup(t)
	deployOK(t, e)
	e.d.Router = proxy.NewRouter()
	e.d.Router.Starting()
	if err := e.d.Store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.RestoreProduction(context.Background()); !errors.Is(err, ErrHostsUnread) {
		t.Errorf("restore: %v", err)
	}
	if code, _ := fetch(e.d.Router, e.host); code != http.StatusServiceUnavailable {
		t.Errorf("the host answers %d, want 503", code)
	}
}
