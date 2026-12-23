package deploy

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/store"
)

func TestNap(t *testing.T) {
	e := setup(t)
	e.productionSleeps(t, store.SleepOn)
	api, err := e.d.Store.CreateService(store.Service{ProjectID: e.p.ID, Name: "api", Type: store.TypePrivate, Config: store.ServiceConfig{Port: 4000, Sleep: store.SleepOn}})
	if err != nil {
		t.Fatal(err)
	}
	web, err := e.d.Store.PrimaryService(e.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	prod := deployOK(t, e)
	apiDep, err := e.d.PrepareService(api, "main")
	if err == nil {
		apiDep, err = e.d.Execute(context.Background(), apiDep)
	}
	if err != nil {
		t.Fatal(err)
	}
	want := func(what, state string) {
		t.Helper()
		if a, b := e.d.Nap(e.p, web, prod), e.d.Nap(e.p, api, apiDep); a != state || b != state {
			t.Fatalf("%s: web %q, api %q, want %q", what, a, b, state)
		}
	}
	want("just deployed", "")
	e.idle(6 * time.Minute)
	want("idle", proxy.NapAsleep)
	if served(t, e.d.Router, e.host) != containerName(prod) {
		t.Fatal("no wake")
	}
	want("requested", "")

	// A worker may call the private service at any time, so it stays awake.
	job, err := e.d.Store.CreateService(store.Service{ProjectID: e.p.ID, Name: "job", Type: store.TypeWorker})
	if err != nil {
		t.Fatal(err)
	}
	jobDep, err := e.d.PrepareService(job, "main")
	if err == nil {
		jobDep, err = e.d.Execute(context.Background(), jobDep)
	}
	if err != nil {
		t.Fatal(err)
	}
	e.idle(6 * time.Minute)
	if a, b, c := e.d.Nap(e.p, web, prod), e.d.Nap(e.p, api, apiDep), e.d.Nap(e.p, job, jobDep); a != proxy.NapAsleep || b != "" || c != "" {
		t.Fatalf("next to a worker: web %q, api %q, worker %q", a, b, c)
	}
}

// A replaced preview deploy is served at its own URL and sleeps on its own.
func TestNapAndServedOfReplaced(t *testing.T) {
	e := setup(t)
	old, _ := e.preview(t, "a")
	now, _ := e.preview(t, "b")
	web, err := e.d.Store.PrimaryService(e.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if old, err = e.d.Store.GetDeploy(old.ID); err != nil || old.Status != "superseded" {
		t.Fatalf("%+v %v", old, err)
	}
	if !e.d.Served(e.p, web, old) || e.d.Nap(e.p, web, old) != proxy.NapAsleep {
		t.Fatal("the replaced deploy is not served, or awake")
	}
	if e.d.Served(e.p, web, now) || e.d.Nap(e.p, web, now) != "" {
		t.Fatal("the current deploy counts as replaced, or sleeps")
	}
	for _, c := range []string{"c", "d"} {
		e.preview(t, c)
	}
	if old, err = e.d.Store.GetDeploy(old.ID); err != nil || e.d.Served(e.p, web, old) {
		t.Fatalf("served although its image is gone: %v", err)
	}
	prod := deployOK(t, e)
	deployOK(t, e)
	if prod, err = e.d.Store.GetDeploy(prod.ID); err != nil || prod.Status != "superseded" || e.d.Served(e.p, web, prod) || e.d.Nap(e.p, web, prod) != "" {
		t.Fatalf("a replaced production deploy has no URL of its own: %+v %v", prod, err)
	}
}

func TestFunctionsOfImage(t *testing.T) {
	e := setup(t)
	dep := deployOK(t, e)
	for label, want := range map[string]string{
		"": "[] 0",
		`{"total":3,"files":["api/index.ts","api/users/[id].ts","api/users/index.js"]}`: "[{/api api/index.ts} {/api/users/[id] api/users/[id].ts} {/api/users api/users/index.js}] 3",
		`{"total":900,"files":["api/a.js"]}`:                                            "[{/api/a api/a.js}] 900",
		`{"total":-1,"files":["/etc/hosts","api/a.js"]}`:                                "[{/api/a api/a.js}] 1", // from a repo's own Dockerfile
		"<script>": "[] 0",
		`{"total":1,"files":["api/a.js"` + strings.Repeat(`,"api/a.js"`, 6000) + `]}`: "[] 0", // more than hanrel writes
	} {
		e.r.SetImageLabel(dep.Image, label)
		fs, total, err := e.d.Functions(context.Background(), dep)
		if got := fmt.Sprint(fs, total); err != nil || got != want {
			t.Errorf("%.80s: %.80s %v, want %s", label, got, err, want)
		}
	}
	if fs, total, err := e.d.Functions(context.Background(), store.Deploy{}); err != nil || len(fs) != 0 || total != 0 {
		t.Errorf("without an image: %v %d %v", fs, total, err)
	}
}
