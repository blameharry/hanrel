package deploy

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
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
	e.r.Asked()
	e.reconcileAt(10 * time.Second)
	if asked := e.r.Asked(); len(asked) != 0 {
		t.Errorf("asked again at once: %v", asked)
	}

	unlock := e.d.lock(runKey(prod.ServiceID, ""))
	e.reconcileAt(time.Minute)
	want("while it is being deployed", http.StatusServiceUnavailable, e.host)
	want("the other one", http.StatusOK, branch, pushHost(pv))
	unlock()
	e.reconcileAt(time.Minute)
	want("healthy", http.StatusOK, e.host)
	if served(t, e.d.Router, e.host) != containerName(prod) || len(e.r.Specs()) != specs {
		t.Error("it was started again, not only served")
	}
	if e.d.repairs.Tried(routeKey(prod.ID)) {
		t.Error("the next time its route is missing it would wait for the failures of this one")
	}
}

// However long an app was not healthy, it is served within minutes once it is.
func TestReconcileAsksOftenForRoutes(t *testing.T) {
	e := setup(t)
	deployOK(t, e)
	e.restoreWithErr(t)
	e.r.SetHealthErr(errors.New("no"))
	asked := 0
	for at := time.Duration(0); at < time.Hour; at += time.Minute {
		e.r.Asked()
		e.reconcileAt(at)
		asked += len(e.r.Asked())
	}
	if asked < 28 || asked > 32 {
		t.Errorf("asked %d times in an hour, want about every 2 minutes", asked)
	}
	e.r.SetHealthErr(nil)
	e.reconcileAt(time.Hour)
	e.reconcileAt(time.Hour + time.Minute)
	if code, _ := fetch(e.d.Router, e.host); code != http.StatusOK {
		t.Errorf("healthy for 2 minutes, it answers %d", code)
	}
}

// Services of one group are served in one look, however long Docker takes to
// list containers, whatever one of them answers, and while another is repaired.
func TestReconcileServesGroup(t *testing.T) {
	e := setup(t)
	deps := []store.Deploy{deployOK(t, e)}
	hosts := []string{e.host}
	for _, name := range []string{"a", "b", "c", "d", "sick", "down"} {
		deps = append(deps, e.deployService(t, e.service(t, name, store.ServiceConfig{Port: 3000})))
		hosts = append(hosts, "app-"+name+".example.test")
	}
	e.restoreWithErr(t)
	sick, down := deps[5], deps[6]
	e.r.SetHealth(func(_ context.Context, name string) error {
		if name == containerName(sick) {
			return errors.New("answered with status 500")
		}
		return nil
	})
	e.r.Kill(status(t, e, down.ID).ContainerID)
	e.r.SetListDelay(30 * time.Millisecond)
	look := func(at time.Duration) {
		t.Helper()
		e.reconcileAt(at)
		for i, h := range hosts {
			want := http.StatusOK
			if deps[i].ID == sick.ID {
				want = http.StatusServiceUnavailable
			}
			if got, _ := fetch(e.d.Router, h); got != want {
				t.Errorf("look at %v: %s answers %d, want %d", at, h, got, want)
			}
		}
	}
	look(0)
	e.r.SetHealth(nil)
	look(10 * time.Second) // not due
	e.reconcileAt(time.Minute)
	if got, _ := fetch(e.d.Router, hosts[5]); got != http.StatusOK {
		t.Errorf("healthy again, it answers %d", got)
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

// A row that no live deploy needs is worth a warning, not a server that is down.
func TestRestoreWithUnreadableOldDeploys(t *testing.T) {
	e := setup(t)
	old := deployOK(t, e)
	dep := deployOK(t, e)
	if err := e.d.Store.SetContainer(old.ID, "left", ""); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(e.dataDir, "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`UPDATE deploys SET config = 'not JSON' WHERE id = ?`, old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO deploys SELECT 'd_stuck', project_id, ref, commit_sha, image, container_id, addr, 'starting', error, env, created_at, preview_id, service_id, config, built_at, finished_at, plain_env, restarts, restarts_oom, restarts_killed, restarted_at, restart_reason FROM deploys WHERE id = ?`, old.ID); err != nil {
		t.Fatal(err)
	}
	e.d.Router = proxy.NewRouter()
	if err := e.d.Restore(context.Background()); err == nil || errors.Is(err, ErrHostsUnread) {
		t.Errorf("restore: %v, want a warning", err)
	}
	if served(t, e.d.Router, e.host) != containerName(dep) {
		t.Error("the live deploy is not served")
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
	if _, err := e.d.BeginRestore(context.Background()); !errors.Is(err, ErrHostsUnread) {
		t.Errorf("restore: %v", err)
	}
	if code, _ := fetch(e.d.Router, e.host); code != http.StatusServiceUnavailable {
		t.Errorf("the host answers %d, want 503", code)
	}
}

// An app that sleeps is not expected to answer, but one that fell asleep over an
// update is woken to find out.
func TestAnsweringAndSleep(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	deployOK(t, e)
	awake, err := e.d.AwakeApps()
	if err != nil || len(awake) != 1 || awake[0].Name != "app" {
		t.Fatalf("awake: %+v, %v", awake, err)
	}
	e.idle(6 * time.Minute)
	if apps, err := e.d.AwakeApps(); err != nil || len(apps) != 0 {
		t.Errorf("asleep, but %+v, %v", apps, err)
	}
	if yes, no := e.d.Answering(context.Background(), awake); len(yes) != 1 || len(no) != 0 {
		t.Errorf("woken: %+v answer, %+v do not", yes, no)
	}
}
