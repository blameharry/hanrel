package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy/deploytest"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// The runtime log of a deploy that did not come up is its kept output, for
// whoever may read the project's logs.
func TestFailedStartRuntimeLog(t *testing.T) {
	f := setup(t)
	r := f.d.Runner.(*deploytest.Runner)
	r.SetOutput("Error: DATABASE_URL is not set\n", runtime.Postmortem{Exited: true, Code: 1})
	r.SetHealthErr(errors.New("no"))
	dep, err := f.d.Deploy(context.Background(), f.a.ID, "main")
	if err == nil {
		t.Fatal("it came up")
	}
	path := "/api/deploys/" + dep.ID
	var got struct {
		Error      string
		RuntimeLog bool
	}
	if w := f.req(t, "GET", path, f.tokA, ""); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || !got.RuntimeLog || !strings.HasPrefix(got.Error, "the app exited with code 1") {
		t.Errorf("deploy: %d %+v", w.Code, got)
	}
	for _, q := range []string{"", "?type=runtime", "?type=runtime&follow=1"} {
		if w := f.req(t, "GET", path+"/logs"+q, f.tokA, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "data: Error: DATABASE_URL is not set\n") || !strings.Contains(w.Body.String(), "data: hanrel: the app exited with code 1") {
			t.Errorf("logs%s: %d %q", q, w.Code, w.Body)
		}
	}
	if w := f.req(t, "GET", path+"/logs", f.tokB, ""); w.Code != 404 || strings.Contains(w.Body.String(), "DATABASE_URL") {
		t.Errorf("another team: %d %s", w.Code, w.Body)
	}

	// One that failed in its build never ran.
	f.d.Builder.(*deploytest.Builder).SetErr(errors.New("exit status 1"))
	built, err := f.d.Deploy(context.Background(), f.a.ID, "main")
	if err == nil {
		t.Fatal("it built")
	}
	if w := f.req(t, "GET", "/api/deploys/"+built.ID+"/logs", f.tokA, ""); w.Code != 404 || !strings.Contains(w.Body.String(), "never ran") {
		t.Errorf("a failed build: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "GET", "/api/deploys/"+f.depA.ID, f.tokA, ""); strings.Contains(w.Body.String(), "runtimeLog") {
		t.Errorf("a live deploy: %s", w.Body)
	}
}

// Why a live app ended is where its owner looks: the deploy, the service and
// the runtime log.
func TestRestartsShown(t *testing.T) {
	f := setup(t)
	dep, err := f.st.GetDeploy(f.depA.ID)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/deploys/" + dep.ID
	if w := f.req(t, "GET", path, f.tokA, ""); strings.Contains(w.Body.String(), "restarts") {
		t.Errorf("before any: %s", w.Body)
	}
	at := time.Date(2026, 12, 24, 9, 3, 55, 0, time.UTC)
	const why = "the app used all of its 1024 MB of memory and was ended"
	if ok, err := f.st.RecordRestarts(dep.ID, dep.ContainerID, store.Restarts{Count: 3, OutOfMemory: 1, Killed: 1, Reason: why, At: at}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	for _, p := range []string{path, "/api/projects/alpha/deploys", "/api/overview"} {
		if w := f.req(t, "GET", p, f.tokA, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"restarts":{"count":3,"outOfMemory":1,"killed":1,"at":"`) || !strings.Contains(w.Body.String(), `"reason":"`+why+`"`) {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	const line = "data: hanrel: restarted 3 times (1 for memory) (1 killed, probably for memory) since it went live, last at 2026-12-24T09:03:55Z: " + why + "\n\n"
	if w := f.req(t, "GET", path+"/logs", f.tokA, ""); !strings.HasPrefix(w.Body.String(), "data: secret=") || !strings.HasSuffix(w.Body.String(), "\n\n"+line) || strings.Contains(w.Body.String(), "data: \n") {
		t.Errorf("log: %q", w.Body)
	}
	if w := f.req(t, "GET", path+"/logs?follow=1", f.tokA, ""); !strings.HasPrefix(w.Body.String(), line) {
		t.Errorf("followed log: %q", w.Body)
	}
}

// Why a live app fails its health check is where its restarts are.
func TestUnhealthyShown(t *testing.T) {
	f := setup(t)
	f.d.Runner.(*deploytest.Runner).SetHealthErr(&runtime.UnhealthyError{Status: 400, Host: "alpha.example.test"})
	if err := f.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	const why = "the app runs, but answered / for the host alpha.example.test with status 400 for 60 s"
	path := "/api/deploys/" + f.depA.ID
	for _, p := range []string{path, "/api/projects/alpha/deploys", "/api/overview"} {
		if w := f.req(t, "GET", p, f.tokA, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"unhealthy":{"at":"`) || !strings.Contains(w.Body.String(), `"reason":"`+why) {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	for _, q := range []string{"", "?follow=1"} {
		if w := f.req(t, "GET", path+"/logs"+q, f.tokA, ""); !strings.Contains(w.Body.String(), "data: hanrel: not healthy when last asked at ") || !strings.Contains(w.Body.String(), why) {
			t.Errorf("logs%s: %q", q, w.Body)
		}
	}
	if w := f.req(t, "GET", path, f.tokB, ""); w.Code != 404 {
		t.Errorf("another team: %d", w.Code)
	}
}
