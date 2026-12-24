package deploy

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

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
		const moved = "its address changed from https://app.example.test to https://app.apps.example.test since this deploy, so deploying it again may be enough; "
		if strings.HasPrefix(u.Reason, moved) != (domain != "example.test") {
			t.Errorf("%s: %s", domain, u.Reason)
		}
	}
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
