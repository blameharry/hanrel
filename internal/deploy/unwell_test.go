package deploy

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// A live app that refuses its health check after a restart is served, and says
// why until it passes. If hanrel's address for it changed, that is the reason.
func TestUnwellAfterRestart(t *testing.T) {
	e := setup(t)
	dep := deployOK(t, e)
	refuse := func(host string) {
		e.r.SetHealth(func(context.Context, string) error { return &runtime.UnhealthyError{Status: 400, Host: host} })
	}
	for _, domain := range []string{"example.test", "apps.example.test"} {
		e = e.restarted(t, false)
		e.d.BaseDomain = domain
		host := Host(e.p, domain)
		refuse(host)
		if err := e.d.Restore(context.Background()); err != nil {
			t.Fatal(err)
		}
		if code, _ := fetch(e.d.Router, host); code != http.StatusOK {
			t.Errorf("%s: not served: %d", domain, code)
		}
		u := e.d.Unwell(dep.ID)
		if u == nil || time.Since(u.At) > time.Minute || !strings.Contains(u.Reason, "answered / for the host "+host+" with status 400 for 60 s") {
			t.Fatalf("%s: %+v", domain, u)
		}
		const moved = "hanrel's host for it changed from app.example.test to app.apps.example.test since this deploy, so deploying it again may be enough; "
		if strings.HasPrefix(u.Reason, moved) != (domain != "example.test") {
			t.Errorf("%s: %s", domain, u.Reason)
		}
	}
	// Another failure is another reason, and so is the first one again.
	e.r.SetOutput("", runtime.Postmortem{Exited: true, Code: 1, Up: time.Hour}) // long ago: it runs
	for i, tc := range []struct {
		err  error
		want string
	}{{errors.New("not healthy after 2s"), "the app runs, but nothing answered on port 3000 for 2.0 s"}, {&runtime.UnhealthyError{Status: 503}, "with status 503 for 2.0 s"}, {&runtime.UnhealthyError{Status: 400, Host: "x"}, "with status 400 for 2.0 s"}} {
		e.r.SetHealth(func(context.Context, string) error { return tc.err })
		e.reconcileAt(time.Duration(i+1) * time.Hour)
		if u := e.d.Unwell(dep.ID); u == nil || !strings.Contains(u.Reason, tc.want) {
			t.Errorf("%v: %+v", tc.err, u)
		}
	}
	// One that crashes over and over runs too whenever Docker is asked.
	e.r.SetOutput("", runtime.Postmortem{Exited: true, Code: 7, Up: 3 * time.Second})
	e.r.SetHealth(func(context.Context, string) error { return errors.New("container exited before becoming healthy") })
	e.reconcileAt(5 * time.Hour)
	if u := e.d.Unwell(dep.ID); u == nil || !strings.HasPrefix(strings.TrimPrefix(u.Reason, "hanrel's host for it changed from app.example.test to app.apps.example.test since this deploy, so deploying it again may be enough; "), "the app exited with code 7") {
		t.Errorf("it crashes now: %+v", u)
	}
	// Then it hangs, though the error can still be about the crash.
	e.r.SetOutput("", runtime.Postmortem{Exited: true, Code: 7, Up: time.Hour})
	e.reconcileAt(6 * time.Hour)
	if u := e.d.Unwell(dep.ID); u == nil || !strings.Contains(u.Reason, "the app runs, but nothing answered") {
		t.Errorf("it hangs now: %+v", u)
	}
	e.d.repairs.forget(routeKey(dep.ID))
	before := *e.d.Unwell(dep.ID)
	e.reconcileAt(0)
	if u := e.d.Unwell(dep.ID); u == nil || u.Reason != before.Reason || !u.At.After(before.At) {
		t.Errorf("asked again: %+v, before %+v", u, before)
	}
	e.r.SetHealth(nil)
	e.reconcileAt(10 * time.Second) // not due
	if e.d.Unwell(dep.ID) == nil {
		t.Error("asked again at once")
	}
	specs := len(e.r.Specs())
	e.reconcileAt(time.Minute)
	if u := e.d.Unwell(dep.ID); u != nil || len(e.r.Specs()) != specs {
		t.Errorf("healthy again: %+v", u)
	}
}

// A custom domain added since the deploy is no change of hanrel's own host, which
// is the one the health check asks.
func TestUnwellWithNewCustomDomain(t *testing.T) {
	e := setup(t)
	dep := deployOK(t, e)
	if _, err := e.d.Store.AddDomain(e.p.ID, "app.shop.test", "http-01"); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Store.VerifyDomain(e.p.ID, "app.shop.test"); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Store.SetDomainsReach(e.p.ID, map[string]bool{"app.shop.test": true}); err != nil {
		t.Fatal(err)
	}
	for _, redeployed := range []bool{false, true} { // then it has that domain as its address
		if redeployed {
			dep = deployOK(t, e)
		}
		e = e.restarted(t, false)
		e.r.SetHealth(func(context.Context, string) error { return &runtime.UnhealthyError{Status: 500} })
		if err := e.d.Restore(context.Background()); err != nil {
			t.Fatal(err)
		}
		if u := e.d.Unwell(dep.ID); u == nil || strings.Contains(u.Reason, "changed") {
			t.Errorf("redeployed %v: %+v", redeployed, u)
		}
		e.r.SetHealth(nil)
	}
}

// A private service and a worker have no such reason: see bringUp.
func TestUnwellOnlyWithHost(t *testing.T) {
	e := setup(t)
	api := e.deployService(t, e.typed(t, "api", store.TypePrivate, store.ServiceConfig{Port: 4000}))
	jobs := e.deployService(t, e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{}))
	e = e.restarted(t, false)
	e.r.SetHealthErr(errors.New("container exited before becoming healthy"))
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, x := range []store.Deploy{api, jobs} {
		if u := e.d.Unwell(x.ID); u != nil {
			t.Errorf("%+v", u)
		}
	}
}

// One that sleeps is not woken to be asked; its wake tells.
func TestUnwellSleeps(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	dep := deployOK(t, e)
	e = e.restarted(t, false)
	e.r.SetHealth(func(context.Context, string) error { return &runtime.UnhealthyError{Status: 500} })
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.r.SetHealth(nil)
	e.idle(6 * time.Minute)
	e.calls()
	e.reconcileAt(time.Hour)
	e.want(t, "asleep", "")
	if served(t, e.d.Router, e.host) != containerName(dep) || e.r.PausedHits() != 0 {
		t.Error("did not wake")
	}
}

// Why a live app is down is known until it has stayed up, and says nothing of
// one that sleeps.
func TestTroubleWhileDown(t *testing.T) {
	e := setup(t)
	dep := deployOK(t, e)
	if u := e.d.Trouble(dep.ID); u != nil {
		t.Fatalf("healthy: %+v", u)
	}
	e.remove(t, dep.ContainerID)
	e.r.SetRunErr(errors.New("no space left"))
	e.reconcileAt(0)
	if u := e.d.Trouble(dep.ID); u == nil || !strings.Contains(u.Reason, "no space left") {
		t.Fatalf("down: %+v", u)
	}
	e.r.SetRunErr(nil)
	e.reconcileAt(time.Hour)
	if u := e.d.Trouble(dep.ID); u != nil || e.d.Resting(dep.ID) != "" {
		t.Fatalf("up again: %+v, resting %q", u, e.d.Resting(dep.ID))
	}
}

func TestRestingWhileAsleep(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	dep := deployOK(t, e)
	if e.d.Resting(dep.ID) != "" {
		t.Error("awake, and resting")
	}
	e.idle(6 * time.Minute)
	if e.d.Resting(dep.ID) != proxy.NapAsleep {
		t.Error("asleep, and not resting")
	}
}

// A wake that does not work is trouble, with its reason, until one does.
func TestTroubleAfterFailedWake(t *testing.T) {
	for want, breakIt := range map[string]func(e env){
		"answered / with status 500": func(e env) { e.r.SetHealthErr(&runtime.UnhealthyError{Status: 500}) },
		"the app exited with code 3": func(e env) {
			e.r.SetHealthErr(errors.New("no"))
			e.r.SetOutput("", runtime.Postmortem{Exited: true, Code: 3})
		},
		"short of memory":         func(e env) { e.d.Memory = func() (uint64, uint64) { return 5, 100 } },
		"failed a firewall check": func(e env) { e.d.Egress = func(context.Context) error { return errors.New("no table") } },
	} {
		e := setup(t)
		e.productionSleeps(t, store.SleepOn)
		dep := deployOK(t, e)
		e.asleepForLong()
		breakIt(e)
		_, _ = fetch(e.d.Router, e.host)
		if u := e.d.Trouble(dep.ID); u == nil || !strings.Contains(u.Reason, want) || e.d.Resting(dep.ID) != proxy.NapFailed {
			t.Errorf("want %q: %+v, %q", want, u, e.d.Resting(dep.ID))
		}
	}
	e := setup(t)
	pv, branch := e.preview(t, "a")
	e.idle(time.Hour)
	e.idle(time.Hour)
	e.d.DiskFree = func() (DiskSpace, error) { return DiskSpace{}, nil }
	_, _ = fetch(e.d.Router, branch)
	if u := e.d.Trouble(pv.ID); u == nil || u.Reason != stoppedForDisk {
		t.Errorf("disk: %+v", u)
	}
}

// An app that was only slow is not down any more at the next look, however long
// the wait for the next try of its start is by then.
func TestSlowRepairIsNotDown(t *testing.T) {
	e := setup(t)
	dep := deployOK(t, e)
	e.remove(t, dep.ContainerID)
	e.r.SetRunErr(errors.New("no"))
	for _, m := range []int{0, 2, 5, 10} {
		e.reconcileAt(time.Duration(m) * time.Minute)
	}
	e.r.SetRunErr(nil)
	e.r.SetHealthErr(errors.New("not healthy"))
	e.reconcileAt(20 * time.Minute) // it starts, and is slow
	if e.d.Trouble(dep.ID) == nil {
		t.Fatal("not down")
	}
	e.r.SetHealthErr(nil)
	e.reconcileAt(21 * time.Minute)
	if u := e.d.Trouble(dep.ID); u != nil {
		t.Errorf("still down: %+v", u)
	}
}

// Only a host that hanrel gave can have changed: not one from hanrel.yaml, even
// if it begins like hanrel's.
func TestMovedNotFromFile(t *testing.T) {
	e := setup(t)
	e.b.SetFile("", `services: [{name: web, type: web, env: [{key: HANREL_SERVICE_URL, value: "https://app.company.test"}]}]`)
	rel, err := e.d.PrepareRelease(context.Background(), e.p.ID, "main", "", nil)
	if err != nil || len(rel.Deploys) != 1 {
		t.Fatalf("%+v, %v", rel, err)
	}
	dep, err := e.d.Execute(context.Background(), rel.Deploys[0])
	if err != nil {
		t.Fatal(err)
	}
	s, err := e.d.slotOf(dep)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.d.moved(s, dep); got != "" {
		t.Error(got)
	}
}
