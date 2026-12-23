package api

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

func mkCron(t *testing.T, f fixture, p store.Project) (store.Service, store.Run) {
	t.Helper()
	svc, err := f.st.CreateService(store.Service{ProjectID: p.ID, Name: "digest", Type: store.TypeCron, Config: store.ServiceConfig{Schedule: "0 6 * * *"}})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := f.d.PrepareService(svc, "main")
	if err == nil {
		_, err = f.d.Execute(t.Context(), dep)
	}
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.d.PrepareRun(svc, "schedule")
	if err != nil {
		t.Fatal(err)
	}
	return svc, f.d.ExecuteRun(t.Context(), run)
}

func TestRunAuthz(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	member := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	other := f.user(t, "b@example.test", f.teamB, store.RoleOwner)
	_, run := mkCron(t, f, f.a2)
	routes := []route{
		{"POST", "/api/projects/alpha2/services/digest/runs", ""},
		{"GET", "/api/projects/alpha2/services/digest/runs", ""},
		{"GET", "/api/runs/" + run.ID, ""},
		{"GET", "/api/runs/" + run.ID + "/logs", ""},
	}
	plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"projects:read"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, rt := range routes {
		for _, tc := range []struct {
			who, tok string
			want     int
		}{{"another team", f.tokB, 404}, {"another project", f.tokScop, 404}, {"no action", plain, 403}} {
			if w := f.req(t, rt.method, rt.path, tc.tok, rt.body); w.Code != tc.want {
				t.Errorf("%s: %s %s: %d %s", tc.who, rt.method, rt.path, w.Code, w.Body)
			}
		}
		if w := f.req(t, rt.method, rt.path, f.tokA, rt.body); w.Code >= 300 {
			t.Errorf("own: %s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
		f.s.Wait() // one run of a service at a time
		other.want(t, 404, rt.method, rt.path, rt.body)
		if w := member.do(t, rt.method, rt.path, rt.body); w.Code >= 300 {
			t.Errorf("member: %s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
		f.s.Wait()
	}
	if rs, _ := f.st.ListRuns(run.ServiceID, "", -1); len(rs) != 3 {
		t.Fatalf("%d runs, want the first and the two allowed manual ones", len(rs))
	}
}

// A followed run log ends with the rights of whoever follows it.
func TestRunLogStreamEndsWithSession(t *testing.T) {
	defer func(d time.Duration) { authRecheck = d }(authRecheck)
	authRecheck = 10 * time.Millisecond
	f := setup(t)
	b := f.setupOwner(t)
	svc, _ := mkCron(t, f, f.a)
	run, err := f.d.PrepareRun(svc, "manual") // never executed: it stays running
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deploy.RunLogPath(f.d.DataDir, run.ID), []byte("line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		x := *b
		x.do(t, "GET", "/api/runs/"+run.ID+"/logs?follow=1", "")
	}()
	select {
	case <-done:
		t.Fatal("stream ended while signed in")
	case <-time.After(100 * time.Millisecond):
	}
	b.want(t, 204, "POST", "/api/auth/logout", "")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stream outlived the session")
	}
}

func TestRunAPI(t *testing.T) {
	f := setup(t)
	if w := f.req(t, "POST", "/api/projects/alpha/services/web/runs", f.tokA, ""); w.Code != 409 {
		t.Fatalf("run a web service: %d %s", w.Code, w.Body)
	}
	for body, code := range map[string]int{
		`{"name":"c1","type":"cron"}`:                                                400,
		`{"name":"c1","type":"cron","config":{"schedule":"@daily"}}`:                 400,
		`{"name":"c1","type":"cron","config":{"schedule":"* * * * *","port":80}}`:    400,
		`{"name":"c1","type":"web","config":{"schedule":"* * * * *"}}`:               400,
		`{"name":"s1","type":"static","config":{"command":["sh"]}}`:                  400,
		`{"name":"s1","type":"static","config":{"publishPath":"../etc"}}`:            400,
		`{"name":"s1","type":"web","config":{"publishPath":"dist"}}`:                 400,
		`{"name":"s1","type":"static","config":{"publishPath":"apps/site/dist"}}`:    201,
		`{"name":"c1","type":"cron","config":{"schedule":"*/5 * * * *","pids":100}}`: 201,
	} {
		if w := f.req(t, "POST", "/api/projects/alpha/services", f.tokA, body); w.Code != code {
			t.Errorf("create %s: %d %s", body, w.Code, w.Body)
		}
	}
	if w := f.req(t, "POST", "/api/projects/alpha/services/c1/runs", f.tokA, ""); w.Code != 409 || !strings.Contains(w.Body.String(), "no live deploy") {
		t.Fatalf("run before a deploy: %d %s", w.Code, w.Body)
	}
	_, run := mkCron(t, f, f.a)
	w := f.req(t, "GET", "/api/runs/"+run.ID, f.tokA, "")
	var got store.Run
	if json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Status != "succeeded" || got.ExitCode == nil || got.Trigger != "schedule" {
		t.Fatalf("run: %d %s", w.Code, w.Body)
	}
	w = f.req(t, "GET", "/api/runs/"+run.ID+"/logs?follow=1", f.tokA, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "data: job hanrel-alpha-"+run.ID) {
		t.Fatalf("logs: %d %s", w.Code, w.Body)
	}
}
