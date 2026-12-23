package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/deploy/deploytest"
	"github.com/blameharry/hanrel/internal/domains"
	"github.com/blameharry/hanrel/internal/egress"
	"github.com/blameharry/hanrel/internal/ghsync"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/github/githubtest"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/store"
)

// fakeLogs emits one line containing the value of the env var TOKEN.
type fakeLogs struct{}

func (fakeLogs) Logs(_ context.Context, _ string, _ bool, w io.Writer) error {
	_, err := io.WriteString(w, "secret=s3cret\n")
	return err
}

type fixture struct {
	s       *Server
	st      *store.Store
	d       *deploy.Deployer
	teamB   string
	a, a2   store.Project // team A (the default team)
	depA    store.Deploy  // a live deploy of a
	tokA    string        // team A, every action
	tokAID  string
	tokB    string // team B, every action
	tokScop string // team A, scoped to project a, every action
}

func setup(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	r := &deploytest.Runner{}
	t.Cleanup(r.Close)
	d := &deploy.Deployer{Store: st, Builder: &deploytest.Builder{}, Runner: r, Router: proxy.NewRouter(), Key: make([]byte, 32), BaseDomain: "example.test", DataDir: dir}
	s := New(d, fakeLogs{})
	s.Domains = &domains.Manager{Store: st, Router: d.Router, BaseDomain: d.BaseDomain, LookupTXT: func(context.Context, string) ([]string, error) { return nil, nil },
		LookupHost: func(context.Context, string) ([]string, error) { return []string{"203.0.113.7"}, nil }}
	t.Cleanup(s.Wait) // runs before the store closes

	f := fixture{s: s, st: st, d: d}
	if f.teamB, err = st.CreateTeam("b"); err != nil {
		t.Fatal(err)
	}
	mk := func(name string) store.Project {
		p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: name, RepoURL: "https://203.0.113.10/x/" + name + ".git"})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	f.a, f.a2 = mk("alpha"), mk("alpha2")
	if f.depA, err = d.Deploy(context.Background(), f.a.ID, "main"); err != nil {
		t.Fatal(err)
	}
	tok := func(team, project string) (string, string) {
		plain, saved, err := st.CreateToken(store.Token{TeamID: team, ProjectID: project, Actions: AllActions()})
		if err != nil {
			t.Fatal(err)
		}
		return plain, saved.ID
	}
	f.tokA, f.tokAID = tok(store.DefaultTeam, "")
	f.tokB, _ = tok(f.teamB, "")
	f.tokScop, _ = tok(store.DefaultTeam, f.a.ID)
	return f
}

func (f fixture) req(t *testing.T, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.reqFrom(t, "192.0.2.1:1234", method, path, token, body)
}

func (f fixture) reqFrom(t *testing.T, remote, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = remote
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, r)
	return w
}

func TestNoTokenIs401(t *testing.T) {
	f := setup(t)
	for _, tok := range []string{"", "nope"} {
		if w := f.req(t, "GET", "/api/projects", tok, ""); w.Code != 401 || !strings.Contains(w.Body.String(), `"error"`) {
			t.Fatalf("token %q: %d %s", tok, w.Code, w.Body)
		}
	}
}

func TestExpiredTokenIs401(t *testing.T) {
	f := setup(t)
	plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: AllActions(), ExpiresAt: time.Now().Add(-time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "GET", "/api/projects", plain, ""); w.Code != 401 {
		t.Fatalf("expired: %d", w.Code)
	}
}

func TestFailedAuthRateLimited(t *testing.T) {
	f := setup(t)
	for i := range 10 {
		if w := f.reqFrom(t, "198.51.100.7:1", "GET", "/api/projects", "bad", ""); w.Code != 401 {
			t.Fatalf("attempt %d: %d", i+1, w.Code)
		}
	}
	if w := f.reqFrom(t, "198.51.100.7:2", "GET", "/api/projects", "bad", ""); w.Code != 429 {
		t.Fatalf("11th bad token: %d", w.Code)
	}
	if w := f.reqFrom(t, "198.51.100.7:3", "GET", "/api/projects", f.tokA, ""); w.Code != 429 {
		t.Fatalf("limited IP with a good token: %d", w.Code)
	}
	if w := f.reqFrom(t, "198.51.100.8:1", "GET", "/api/projects", f.tokA, ""); w.Code != 200 {
		t.Fatalf("other IP with a good token: %d", w.Code)
	}
}

type route struct{ method, path, body string }

// projectRoutes are every route that names project p, or its deploy dep, or a token.
func projectRoutes(p store.Project, dep store.Deploy) []route {
	return []route{
		{"POST", "/api/projects/" + p.Name + "/deploys", `{}`},
		{"GET", "/api/projects/" + p.Name + "/deploys", ""},
		{"PUT", "/api/projects/" + p.Name + "/env/KEY", `{"value":"x"}`},
		{"PATCH", "/api/projects/" + p.Name, `{"privateEgress":true}`},
		{"PATCH", "/api/projects/" + p.Name, `{"forkPreviewEnv":true}`},
		{"PUT", "/api/projects/" + p.Name + "/env/KEY?environment=preview", `{"value":"x"}`},
		{"GET", "/api/projects/" + p.Name + "/env", ""},
		{"DELETE", "/api/projects/" + p.Name + "/env/KEY", ""},
		{"PUT", "/api/projects/" + p.Name + "/github", `{"repo":"x/` + p.Name + `"}`},
		{"GET", "/api/projects/" + p.Name + "/previews", ""},
		{"POST", "/api/projects/" + p.Name + "/previews/6/approve", `{"sha":"` + strings.Repeat("a", 40) + `"}`},
		{"GET", "/api/projects/" + p.Name + "/previews/6", ""},
		{"POST", "/api/projects/" + p.Name + "/domains", `{"host":"www.shop.org"}`},
		{"GET", "/api/projects/" + p.Name + "/domains", ""},
		{"POST", "/api/projects/" + p.Name + "/domains/www.shop.org/verify", ""},
		{"DELETE", "/api/projects/" + p.Name + "/domains/www.shop.org", ""},
		{"GET", "/api/deploys/" + dep.ID, ""},
		{"POST", "/api/deploys/" + dep.ID + "/rollback", ""},
		{"GET", "/api/deploys/" + dep.ID + "/logs", ""},
		{"GET", "/api/deploys/" + dep.ID + "/logs?type=build", ""},
		{"POST", "/api/tokens", `{"projectId":"` + p.ID + `","actions":["projects:read"]}`},
		{"POST", "/api/tokens", `{"projectId":"` + p.Name + `","actions":["projects:read"]}`},
	}
}

func listNames(t *testing.T, f fixture, tok string) []string {
	t.Helper()
	w := f.req(t, "GET", "/api/projects", tok, "")
	if w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	var ps []store.Project
	if err := json.Unmarshal(w.Body.Bytes(), &ps); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range ps {
		names = append(names, p.Name)
	}
	return names
}

func TestAuthzCrossTeam(t *testing.T) {
	f := setup(t)
	routes := append(projectRoutes(f.a, f.depA), route{"DELETE", "/api/tokens/" + f.tokAID, ""})
	routes = append(routes, ownerRoutes()...)
	for _, rt := range routes {
		if w := f.req(t, rt.method, rt.path, f.tokB, rt.body); w.Code != 404 {
			t.Errorf("%s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
	}
	if names := listNames(t, f, f.tokB); len(names) != 0 {
		t.Fatalf("team B lists %v", names)
	}
	if _, err := f.st.AuthToken(f.tokA); err != nil {
		t.Fatalf("team A token was revoked by team B: %v", err)
	}
	w := f.req(t, "GET", "/api/audit", f.tokB, "")
	if w.Code != 200 || strings.Contains(w.Body.String(), "alpha") {
		t.Fatalf("team B audit: %d %s", w.Code, w.Body)
	}
}

func TestAuthzCrossProject(t *testing.T) {
	f := setup(t)
	depA2, err := f.d.Deploy(context.Background(), f.a2.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	routes := append(projectRoutes(f.a2, depA2), route{"DELETE", "/api/tokens/" + f.tokAID, ""})
	routes = append(routes, ownerRoutes()...)
	for _, rt := range routes {
		if w := f.req(t, rt.method, rt.path, f.tokScop, rt.body); w.Code != 404 {
			t.Errorf("%s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
	}
	if names := listNames(t, f, f.tokScop); len(names) != 1 || names[0] != "alpha" {
		t.Fatalf("scoped token lists %v", names)
	}
	// A scoped token can neither create team projects nor read the team audit log.
	if w := f.req(t, "POST", "/api/projects", f.tokScop, `{"name":"beta","repoUrl":"https://203.0.113.10/x/b.git"}`); w.Code != 403 {
		t.Fatalf("scoped project create: %d", w.Code)
	}
	if w := f.req(t, "GET", "/api/audit", f.tokScop, ""); w.Code != 403 {
		t.Fatalf("scoped audit: %d", w.Code)
	}
	// A token it creates stays scoped to its project.
	w := f.req(t, "POST", "/api/tokens", f.tokScop, `{"actions":["projects:read"]}`)
	if w.Code != 201 {
		t.Fatalf("scoped token create: %d %s", w.Code, w.Body)
	}
	var out struct{ Token string }
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if child, err := f.st.AuthToken(out.Token); err != nil || child.ProjectID != f.a.ID {
		t.Fatalf("child token = %+v, %v", child, err)
	}
	// In scope routes work.
	if w := f.req(t, "GET", "/api/deploys/"+f.depA.ID, f.tokScop, ""); w.Code != 200 {
		t.Fatalf("own deploy: %d", w.Code)
	}
}

func TestMissingActionIs403(t *testing.T) {
	f := setup(t)
	plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"deploys:read"}})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "POST", "/api/projects/alpha/deploys", plain, `{}`); w.Code != 403 {
		t.Fatalf("deploy without deploys:create: %d", w.Code)
	}
	if w := f.req(t, "GET", "/api/projects/alpha/deploys", plain, ""); w.Code != 200 {
		t.Fatalf("deploys:read: %d", w.Code)
	}
	if w := f.req(t, "GET", "/api/nothing-here", f.tokA, ""); w.Code != 403 {
		t.Fatalf("unmapped route: %d", w.Code)
	}
}

func TestTokenCannotEscalate(t *testing.T) {
	f := setup(t)
	plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"tokens:create", "deploys:read"}})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "POST", "/api/tokens", plain, `{"actions":["deploys:read","deploys:create"]}`); w.Code != 403 {
		t.Fatalf("escalation: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "POST", "/api/tokens", plain, `{"actions":["deploys:read"],"ttlDays":366}`); w.Code != 400 {
		t.Fatalf("ttl over a year: %d", w.Code)
	}
	if w := f.req(t, "POST", "/api/tokens", plain, `{"actions":["deploys:read"],"ttlDays":30}`); w.Code != 201 {
		t.Fatalf("subset: %d %s", w.Code, w.Body)
	}
}

func TestEnvNeverReturned(t *testing.T) {
	f := setup(t)
	if w := f.req(t, "PUT", "/api/projects/alpha/env/TOKEN", f.tokA, `{"value":"s3cret"}`); w.Code != 204 || strings.Contains(w.Body.String(), "s3cret") {
		t.Fatalf("set env: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "POST", "/api/projects/alpha/deploys", f.tokA, `{}`); w.Code != 202 {
		t.Fatalf("deploy: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	for _, p := range []string{"/api/projects", "/api/projects/alpha/deploys", "/api/deploys/" + f.depA.ID, "/api/audit",
		"/api/deploys/" + f.depA.ID + "/logs", "/api/deploys/" + f.depA.ID + "/logs?type=build"} {
		w := f.req(t, "GET", p, f.tokA, "")
		if w.Code != 200 || strings.Contains(w.Body.String(), "s3cret") {
			t.Fatalf("GET %s: %d %s", p, w.Code, w.Body)
		}
	}
}

func TestLogsRedacted(t *testing.T) {
	f := setup(t)
	if w := f.req(t, "PUT", "/api/projects/alpha/env/TOKEN", f.tokA, `{"value":"s3cret"}`); w.Code != 204 {
		t.Fatalf("set env: %d", w.Code)
	}
	w := f.req(t, "GET", "/api/deploys/"+f.depA.ID+"/logs?follow=1", f.tokA, "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("logs: %d %v", w.Code, w.Header())
	}
	if b := w.Body.String(); !strings.Contains(b, "data: secret=[redacted]\n\n") || strings.Contains(b, "s3cret") {
		t.Fatalf("body = %q", b)
	}
	if w := f.req(t, "GET", "/api/deploys/"+f.depA.ID+"/logs?type=nope", f.tokA, ""); w.Code != 400 {
		t.Fatalf("bad type: %d", w.Code)
	}
}

func TestBodyTooLarge413(t *testing.T) {
	f := setup(t)
	big := `{"value":"` + strings.Repeat("a", 2<<20) + `"}`
	if w := f.req(t, "PUT", "/api/projects/alpha/env/BIG", f.tokA, big); w.Code != 413 {
		t.Fatalf("content length: %d", w.Code)
	}
	r := httptest.NewRequest("PUT", "/api/projects/alpha/env/BIG", strings.NewReader(big))
	r.ContentLength = -1 // chunked: only MaxBytesReader can catch it
	r.Header.Set("Authorization", "Bearer "+f.tokA)
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, r)
	if w.Code != 413 {
		t.Fatalf("chunked: %d %s", w.Code, w.Body)
	}
}

func TestUnknownFields400(t *testing.T) {
	f := setup(t)
	if w := f.req(t, "POST", "/api/projects", f.tokA, `{"name":"beta","repoUrl":"https://203.0.113.10/x/b.git","bogus":1}`); w.Code != 400 {
		t.Fatalf("unknown field: %d %s", w.Code, w.Body)
	}
}

func TestProjectCreateValidation(t *testing.T) {
	f := setup(t)
	for body, field := range map[string]string{
		`{"name":"Bad_Name","repoUrl":"https://203.0.113.10/x/b.git"}`:           "name",
		`{"name":"beta","repoUrl":"git@github.com:x/b.git"}`:                     "repoUrl",
		`{"name":"beta","repoUrl":"ssh://git@github.com/x/b.git"}`:               "repoUrl",
		`{"name":"beta","repoUrl":"https://127.0.0.1/x/b.git"}`:                  "repoUrl",
		`{"name":"beta","repoUrl":"/tmp/repo"}`:                                  "repoUrl",
		`{"name":"beta","repoUrl":"https://203.0.113.10/x/b.git","branch":"-x"}`: "branch",
		`{"name":"beta","repoUrl":"https://203.0.113.10/x/b.git","port":70000}`:  "port",
	} {
		w := f.req(t, "POST", "/api/projects", f.tokA, body)
		if w.Code != 400 || !strings.Contains(w.Body.String(), field) {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	if w := f.req(t, "POST", "/api/projects", f.tokA, `{"name":"beta","repoUrl":"git@github.com:x/b.git"}`); !strings.Contains(w.Body.String(), "link the GitHub repo") {
		t.Errorf("ssh message: %s", w.Body)
	}
	w := f.req(t, "POST", "/api/projects", f.tokA, `{"name":"beta","repoUrl":"https://203.0.113.10/x/b.git"}`)
	var p store.Project
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.Name != "beta" || p.Branch != "main" || p.Port != 3000 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "POST", "/api/projects", f.tokB, `{"name":"beta","repoUrl":"https://203.0.113.10/x/b.git"}`); w.Code != 409 {
		t.Fatalf("taken name: %d", w.Code)
	}
}

func TestDeployAndRollback(t *testing.T) {
	f := setup(t)
	if w := f.req(t, "POST", "/api/projects/alpha/deploys", f.tokA, `{"ref":"--upload-pack=x"}`); w.Code != 400 || !strings.Contains(w.Body.String(), "ref") {
		t.Fatalf("bad ref: %d %s", w.Code, w.Body)
	}
	w := f.req(t, "POST", "/api/projects/alpha/deploys", f.tokA, "")
	var dep store.Deploy
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &dep) != nil || dep.Status != "building" || dep.Ref != "main" {
		t.Fatalf("deploy: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	if got, _ := f.st.GetDeploy(dep.ID); got.Status != "live" {
		t.Fatalf("deploy after wait = %+v", got)
	}
	w = f.req(t, "POST", "/api/deploys/"+f.depA.ID+"/rollback", f.tokA, "")
	var rb store.Deploy
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &rb) != nil || rb.Image != f.depA.Image {
		t.Fatalf("rollback: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	if live, _ := f.st.LiveDeploy(primary(t, f.st, f.a.ID)); live.ID != rb.ID {
		t.Fatalf("live = %+v, want %s", live, rb.ID)
	}
	if w := f.req(t, "DELETE", "/api/tokens/"+f.tokAID, f.tokA, ""); w.Code != 204 {
		t.Fatalf("revoke: %d", w.Code)
	}
	if w := f.req(t, "GET", "/api/projects", f.tokA, ""); w.Code != 401 {
		t.Fatalf("revoked token: %d", w.Code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	f := setup(t)
	want := map[string]string{
		"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'",
		"X-Frame-Options":         "DENY",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "no-referrer",
	}
	for _, tok := range []string{f.tokA, ""} {
		w := f.req(t, "GET", "/api/projects", tok, "")
		for k, v := range want {
			if got := w.Header().Get(k); got != v {
				t.Errorf("token %v: %s = %q", tok != "", k, got)
			}
		}
		if w.Header().Get("Strict-Transport-Security") != "" {
			t.Errorf("HSTS over plain HTTP")
		}
	}
	r := httptest.NewRequest("GET", "https://api.example.test/api/projects", nil)
	r.Header.Set("Authorization", "Bearer "+f.tokA)
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, r)
	if w.Header().Get("Strict-Transport-Security") == "" {
		t.Fatal("no HSTS over TLS")
	}
}

func TestAuditWritten(t *testing.T) {
	f := setup(t)
	before, err := f.st.ListAudit(store.DefaultTeam, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, rt := range []route{
		{"POST", "/api/projects/alpha/deploys", `{}`},
		{"PUT", "/api/projects/alpha/env/API_KEY", `{"value":"hunter22"}`},
		{"POST", "/api/tokens", `{"actions":["projects:read"]}`},
	} {
		if w := f.req(t, rt.method, rt.path, f.tokA, rt.body); w.Code >= 300 {
			t.Fatalf("%s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
	}
	f.s.Wait()
	after, err := f.st.ListAudit(store.DefaultTeam, 100)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]store.AuditEntry{}
	for _, e := range after[:len(after)-len(before)] {
		got[e.Action] = e
		if e.Actor != f.tokAID || e.IP != "192.0.2.1" || e.TeamID != store.DefaultTeam {
			t.Errorf("entry = %+v", e)
		}
	}
	for _, a := range []string{"deploys:create", "env:write", "tokens:create"} {
		if _, ok := got[a]; !ok {
			t.Errorf("no %s entry in %+v", a, got)
		}
	}
	if e := got["env:write"]; !strings.Contains(e.Target, "API_KEY") || strings.Contains(e.Target, "hunter22") {
		t.Fatalf("env entry = %+v", e)
	}
}

func TestJSONCamelCase(t *testing.T) {
	f := setup(t)
	if w := f.req(t, "PUT", "/api/projects/alpha/env/K", f.tokA, `{"value":"v"}`); w.Code != 204 { // one audit entry
		t.Fatalf("set env: %d", w.Code)
	}
	check := func(path string, want, banned []string) {
		t.Helper()
		w := f.req(t, "GET", path, f.tokA, "")
		var objs []map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &objs); err != nil || len(objs) == 0 {
			var one map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &one); err != nil {
				t.Fatalf("%s: %v %s", path, err, w.Body)
			}
			objs = []map[string]any{one}
		}
		for _, k := range want {
			if _, ok := objs[0][k]; !ok {
				t.Errorf("%s: no %q in %v", path, k, objs[0])
			}
		}
		for _, k := range banned {
			if _, ok := objs[0][k]; ok {
				t.Errorf("%s: exposes %q", path, k)
			}
		}
	}
	check("/api/projects", []string{"id", "teamId", "name", "repoUrl", "branch", "port", "createdAt"}, []string{"ID", "Name"})
	dep := []string{"id", "projectId", "ref", "commit", "image", "status", "error", "createdAt"}
	hidden := []string{"containerId", "addr", "ContainerID", "Addr", "env", "Env"}
	check("/api/deploys/"+f.depA.ID, dep, hidden)
	check("/api/projects/alpha/deploys", dep, hidden)
	check("/api/audit", []string{"id", "teamId", "actor", "action", "target", "ip", "at"}, nil)
}

// blockingBuilder builds until its context is cancelled.
type blockingBuilder struct {
	*deploytest.Builder // ReadFile
	started             chan struct{}
}

func (b blockingBuilder) Build(ctx context.Context, _ build.Request) (build.Result, error) {
	close(b.started)
	<-ctx.Done()
	return build.Result{}, ctx.Err()
}

// Shutdown cancels in flight deploys and returns only once they have
// finished, so serve can close the store after it.
func TestShutdownWaitsForDeploys(t *testing.T) {
	f := setup(t)
	bb := blockingBuilder{Builder: &deploytest.Builder{}, started: make(chan struct{})}
	f.d.Builder = bb
	w := f.req(t, "POST", "/api/projects/alpha/deploys", f.tokA, `{}`)
	var dep store.Deploy
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &dep) != nil {
		t.Fatalf("deploy: %d %s", w.Code, w.Body)
	}
	<-bb.started
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := f.s.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	// Execute has returned: the deploy is recorded failed while the store is still open.
	if got, err := f.st.GetDeploy(dep.ID); err != nil || got.Status != "failed" {
		t.Fatalf("after shutdown: %+v %v", got, err)
	}
}

func TestShutdownTimesOut(t *testing.T) {
	s := &Server{}
	s.wg.Add(1) // a goroutine that never finishes
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	s.cancel = func() {}
	if err := s.Shutdown(ctx); err == nil {
		t.Fatal("shutdown did not time out")
	}
	s.wg.Done()
}

func TestRateLimitIPv6PrefixAndCap(t *testing.T) {
	f := setup(t)
	for i := range 10 {
		addr := fmt.Sprintf("[2001:db8:1:2::%x]:1", i+1)
		if w := f.reqFrom(t, addr, "GET", "/api/projects", "bad", ""); w.Code != 401 {
			t.Fatalf("attempt %d: %d", i+1, w.Code)
		}
	}
	if w := f.reqFrom(t, "[2001:db8:1:2:ffff::1]:1", "GET", "/api/projects", f.tokA, ""); w.Code != 429 {
		t.Fatalf("same /64, new address: %d", w.Code)
	}
	if w := f.reqFrom(t, "[2001:db8:1:3::1]:1", "GET", "/api/projects", f.tokA, ""); w.Code != 200 {
		t.Fatalf("other /64: %d", w.Code)
	}

	var l ipLimiter
	for i := range maxLimiters + 500 {
		l.fail(fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255))
		if len(l.m) > maxLimiters {
			t.Fatalf("limiter map has %d entries", len(l.m))
		}
	}
}

func TestChildTokenCappedAtParentExpiry(t *testing.T) {
	f := setup(t)
	parentExp := time.Now().Add(time.Hour)
	plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"tokens:create", "deploys:read"}, ExpiresAt: parentExp})
	if err != nil {
		t.Fatal(err)
	}
	w := f.req(t, "POST", "/api/tokens", plain, `{"actions":["deploys:read"],"ttlDays":365}`)
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	child, err := f.st.AuthToken(out.Token)
	if err != nil {
		t.Fatal(err)
	}
	if child.ExpiresAt.After(parentExp) || out.ExpiresAt.After(parentExp) {
		t.Fatalf("child expires %v, after parent %v", child.ExpiresAt, parentExp)
	}
}

// The build log can be followed as soon as the deploy is accepted, even while
// the deploy waits behind another one of the same project.
func TestBuildLogRightAfterDeploy(t *testing.T) {
	f := setup(t)
	block := make(chan struct{})
	f.d.Builder = &deploytest.Builder{Block: block}
	t.Cleanup(func() { close(block) })
	var ids []string
	for range 2 {
		w := f.req(t, "POST", "/api/projects/alpha/deploys", f.tokA, `{}`)
		var dep store.Deploy
		if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &dep) != nil {
			t.Fatalf("deploy: %d %s", w.Code, w.Body)
		}
		ids = append(ids, dep.ID)
	}
	if w := f.req(t, "GET", "/api/deploys/"+ids[1]+"/logs?type=build", f.tokA, ""); w.Code != 200 {
		t.Fatalf("build log of a queued deploy: %d %s", w.Code, w.Body)
	}
}

// Once Shutdown begins no background deploy starts (it would race wg.Wait).
func TestNoDeployAfterShutdown(t *testing.T) {
	f := setup(t)
	if err := f.s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/projects/alpha/deploys", "/api/deploys/" + f.depA.ID + "/rollback"} {
		w := f.req(t, "POST", path, f.tokA, `{}`)
		if w.Code != 503 {
			t.Fatalf("POST %s after shutdown: %d %s", path, w.Code, w.Body)
		}
	}
	ds, err := f.st.ListDeploys(f.a.ID, "", -1)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		if d.Status == "building" || d.Status == "starting" {
			t.Fatalf("deploy left %s: %+v", d.Status, d)
		}
	}
}

func TestPrivateEgressToggle(t *testing.T) {
	f := setup(t)
	w := f.req(t, "PATCH", "/api/projects/alpha", f.tokA, `{"privateEgress":true}`)
	var p store.Project
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || !p.PrivateEgress || p.Name != "alpha" {
		t.Fatalf("patch: %d %s", w.Code, w.Body)
	}
	w = f.req(t, "GET", "/api/projects", f.tokA, "")
	var ps []store.Project
	if err := json.Unmarshal(w.Body.Bytes(), &ps); err != nil || len(ps) != 2 || !ps[0].PrivateEgress || ps[1].PrivateEgress {
		t.Fatalf("list privateEgress: %s", w.Body)
	}
	if !strings.Contains(w.Body.String(), `"privateEgress":true`) {
		t.Fatalf("list lacks privateEgress: %s", w.Body)
	}
	es, err := f.st.ListAudit(store.DefaultTeam, 10)
	if err != nil || len(es) == 0 || es[0].Action != "projects:update" || es[0].Target != "alpha privateEgress=true" {
		t.Fatalf("audit: %+v %v", es, err)
	}
	// The scoped token reaches its own project.
	if w := f.req(t, "PATCH", "/api/projects/alpha", f.tokScop, `{"privateEgress":false}`); w.Code != 200 {
		t.Fatalf("scoped own project: %d %s", w.Code, w.Body)
	}

	plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"projects:read", "projects:create"}})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "PATCH", "/api/projects/alpha", plain, `{"privateEgress":true}`); w.Code != 403 {
		t.Fatalf("without projects:update: %d", w.Code)
	}
	for _, body := range []string{`{}`, ``, `{"privateEgress":"yes"}`, `{"privateEgress":null}`, `{"privateEgress":true,"port":1}`, `{"privateEgress":true}{}`} {
		if w := f.req(t, "PATCH", "/api/projects/alpha", f.tokA, body); w.Code != 400 {
			t.Errorf("body %q: %d %s", body, w.Code, w.Body)
		}
	}
	if p, err := f.st.GetProject(store.DefaultTeam, "alpha"); err != nil || p.PrivateEgress {
		t.Fatalf("rejected requests changed the project: %+v %v", p, err)
	}
}

// A toggle is applied (an egress sync) before PATCH returns; a failed sync
// answers 500 saying the setting is saved but not applied.
func TestPrivateEgressSyncsNow(t *testing.T) {
	f := setup(t)
	var calls int
	var fail error
	f.d.Egress = func(context.Context) error { calls++; return fail }
	if w := f.req(t, "PATCH", "/api/projects/alpha", f.tokA, `{"privateEgress":true}`); w.Code != 200 || calls != 2 { // one before saving, one after
		t.Fatalf("patch: %d %s, %d syncs", w.Code, w.Body, calls)
	}
	calls = 1
	fail = errors.New("nft: boom")
	w := f.req(t, "PATCH", "/api/projects/alpha", f.tokA, `{"privateEgress":false}`)
	if w.Code != 500 || calls != 2 || !strings.Contains(w.Body.String(), "saved but not yet applied") || strings.Contains(w.Body.String(), "boom") {
		t.Fatalf("failed sync: %d %s, %d syncs", w.Code, w.Body, calls)
	}
	if p, err := f.st.GetProject(store.DefaultTeam, "alpha"); err != nil || p.PrivateEgress {
		t.Fatalf("setting not saved: %+v %v", p, err)
	}
	// Refused requests never sync.
	if w := f.req(t, "PATCH", "/api/projects/alpha", f.tokB, `{"privateEgress":true}`); w.Code != 404 || calls != 2 {
		t.Fatalf("cross team: %d, %d syncs", w.Code, calls)
	}
}

// Without the host egress floor private egress can be turned off, never on,
// not even for the moment of one sync, and a project that has it keeps it.
func TestPrivateEgressWithoutFloor(t *testing.T) {
	f := setup(t)
	var seen []bool // the saved setting at each sync
	saved := func() bool {
		p, err := f.st.GetProject(store.DefaultTeam, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		return p.PrivateEgress
	}
	f.d.Egress = func(context.Context) error { seen = append(seen, saved()); return egress.ErrFloor }
	patch := func(body string) (int, string) {
		seen = nil
		w := f.req(t, "PATCH", "/api/projects/alpha", f.tokA, body)
		return w.Code, w.Body.String()
	}
	code, body := patch(`{"privateEgress":true,"forkPreviewEnv":true}`)
	p, err := f.st.GetProject(store.DefaultTeam, "alpha")
	if err != nil || code != 503 || !strings.Contains(body, deploy.ErrPaused.Error()) || strings.Contains(body, "systemctl") || strings.Contains(body, "floor") || p.PrivateEgress || p.ForkPreviewEnv || slices.Contains(seen, true) {
		t.Fatalf("turned on: %d %s, saved %+v, syncs saw %v, %v", code, body, p, seen, err)
	}
	on := true
	if _, err := f.st.ChangeProject(store.Actor{TokenID: f.tokAID, TeamID: store.DefaultTeam}, f.a.ID, store.ProjectChange{PrivateEgress: &on}); err != nil {
		t.Fatal(err)
	}
	for _, again := range []string{`{"privateEgress":true}`, `{"privateEgress":true,"forkPreviewEnv":true}`, `{"forkPreviewEnv":false}`} {
		if code, body := patch(again); code != 200 || !saved() || slices.Contains(seen, false) {
			t.Fatalf("%s on a project that has it: %d %s, saved %v, syncs saw %v", again, code, body, saved(), seen)
		}
	}
	if code, body := patch(`{"privateEgress":false}`); code != 200 || saved() || !slices.Equal(seen, []bool{false}) {
		t.Fatalf("turned off: %d %s, saved %v, syncs saw %v", code, body, saved(), seen)
	}
}

func TestEnvEnvironmentAPI(t *testing.T) {
	f := setup(t)
	if w := f.req(t, "PUT", "/api/projects/alpha/env/K?environment=preview", f.tokA, `{"value":"pv"}`); w.Code != 204 {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "PUT", "/api/projects/alpha/env/P", f.tokA, `{"value":"prod"}`); w.Code != 204 {
		t.Fatalf("default: %d %s", w.Code, w.Body)
	}
	for _, q := range []string{"staging", "PREVIEW", "production,preview"} {
		if w := f.req(t, "PUT", "/api/projects/alpha/env/K?environment="+q, f.tokA, `{"value":"x"}`); w.Code != 400 {
			t.Errorf("environment=%s: %d", q, w.Code)
		}
	}
	pv, err := f.st.Env(primary(t, f.st, f.a.ID), store.EnvPreview)
	if err != nil || len(pv) != 1 || pv["K"] == nil {
		t.Fatalf("preview env = %v %v", pv, err)
	}
	prod, err := f.st.Env(primary(t, f.st, f.a.ID), store.EnvProduction)
	if err != nil || len(prod) != 1 || prod["P"] == nil {
		t.Fatalf("production env = %v %v", prod, err)
	}
	es, err := f.st.ListAudit(store.DefaultTeam, 10)
	if err != nil || es[1].Target != "alpha/K environment=preview" || es[0].Target != "alpha/P environment=production" {
		t.Fatalf("audit: %+v %v", es, err)
	}
}

func TestForkPreviewEnvToggle(t *testing.T) {
	f := setup(t)
	var syncs int
	f.d.Egress = func(context.Context) error { syncs++; return nil }
	w := f.req(t, "PATCH", "/api/projects/alpha", f.tokA, `{"forkPreviewEnv":true}`)
	var p store.Project
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || !p.ForkPreviewEnv || p.PrivateEgress || syncs != 0 {
		t.Fatalf("patch: %d %s, %d syncs", w.Code, w.Body, syncs)
	}
	if got, _ := f.st.GetProject(store.DefaultTeam, "alpha"); !got.ForkPreviewEnv {
		t.Fatal("not saved")
	}
	es, err := f.st.ListAudit(store.DefaultTeam, 1)
	if err != nil || es[0].Target != "alpha forkPreviewEnv=true" {
		t.Fatalf("audit: %+v %v", es, err)
	}
	if w := f.req(t, "PATCH", "/api/projects/alpha", f.tokA, `{"forkPreviewEnv":"yes"}`); w.Code != 400 {
		t.Fatalf("bad body: %d", w.Code)
	}
}

func TestPreviewsListAuthz(t *testing.T) {
	f := setup(t)
	pvs, err := f.d.PreparePreview(context.Background(), f.a.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: strings.Repeat("a", 40)})
	if err != nil {
		t.Fatal(err)
	}
	pv := pvs[0]
	p, err := f.st.GetPreview(store.DefaultTeam, f.a.ID, pv.PreviewID)
	if err != nil {
		t.Fatal(err)
	}
	p.HeadSHA = strings.Repeat("a", 40)
	if err := f.st.UpdatePreview(p); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.OpenPreviewPR(p.ID, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.OpenPreviewPR(p.ID, 3); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ClosePreviewPR(p.ID, 3); err != nil {
		t.Fatal(err)
	}
	f.d.PreviewDomain = "preview.test"
	w := f.req(t, "GET", "/api/projects/alpha/previews", f.tokScop, "")
	var got []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || len(got) != 1 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	g := got[0]
	if g["label"] != "alpha-git-feat" || g["host"] != "alpha-git-feat.preview.test" || g["state"] != "active" || g["pr"] != float64(0) || g["headSha"] != strings.Repeat("a", 40) || fmt.Sprint(g["openPrs"]) != "[4]" {
		t.Fatalf("preview = %v", g)
	}
	// Approved only while the approval is for the current head.
	f.sql(t, `UPDATE previews SET fork = 1, approved_sha = head_sha`)
	if s := f.req(t, "GET", "/api/projects/alpha/previews", f.tokA, "").Body.String(); g["approved"] != false || !strings.Contains(s, `"approved":true`) {
		t.Fatalf("approved: %v, then %s", g["approved"], s)
	}
	f.sql(t, `UPDATE previews SET head_sha = 'new push'`)
	if s := f.req(t, "GET", "/api/projects/alpha/previews", f.tokA, "").Body.String(); !strings.Contains(s, `"approved":false`) {
		t.Fatalf("after a push: %s", s)
	}
	for _, banned := range []string{"env", "approvedBy", "checkRunId", "commentId"} {
		if _, ok := g[banned]; ok {
			t.Fatalf("preview shows %s: %v", banned, g)
		}
	}
	// A token without previews:read is refused.
	plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"projects:read"}})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "GET", "/api/projects/alpha/previews", plain, ""); w.Code != 403 {
		t.Fatalf("without previews:read: %d", w.Code)
	}
}

func TestApproveAPI(t *testing.T) {
	f := setup(t)
	gh := githubtest.New(t)
	repo := gh.AddRepo("acme", "alpha", 42, 7)
	p, err := f.st.LinkRepo(store.DefaultTeam, f.a.ID, repo, true)
	if err != nil {
		t.Fatal(err)
	}
	ctrl := &ghsync.Controller{Store: f.st, Deployer: f.d, GitHub: gh.Client(), PreviewDomain: "example.test"}
	f.d.Tokens = ctrl.Token
	f.s.Approve, f.s.ForkPull = ctrl.Approve, ctrl.ForkPull
	// Join the approved build (its limit and report steps included) before
	// setup's cleanup closes the store, as serve does on shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	done := ctrl.Start(ctx)
	t.Cleanup(func() { cancel(); <-done })
	// A slow health check holds the deploy in "starting", as on a loaded CI runner.
	f.d.Runner.(*deploytest.Runner).SetHealthDelay(50 * time.Millisecond)
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	pull := github.Pull{Number: 6, HeadSHA: a, HeadRef: "feat", HeadRepoID: 99, BaseRepoID: 42, HeadRepo: "outsider/alpha", Fork: true, User: "outsider", Title: "Speed up"}
	gh.OpenPR(repo, pull)
	path := "/api/projects/alpha/previews/6/approve"

	plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"previews:read"}})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "POST", path, plain, `{"sha":"`+a+`"}`); w.Code != 403 {
		t.Fatalf("without previews:approve: %d", w.Code)
	}
	// The head a maintainer reviews before approving, readable with previews:read.
	w := f.req(t, "GET", "/api/projects/alpha/previews/6", plain, "")
	var head map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &head) != nil || head["sha"] != a || head["headRepo"] != "outsider/alpha" || head["branch"] != "feat" || head["title"] != "Speed up" || head["user"] != "outsider" || head["state"] != "open" {
		t.Fatalf("fork pull: %d %s", w.Code, w.Body)
	}
	approver, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"previews:approve"}})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "GET", "/api/projects/alpha/previews/6", approver, ""); w.Code != 403 {
		t.Fatalf("fork pull without previews:read: %d", w.Code)
	}
	if w := f.req(t, "GET", "/api/projects/alpha/previews/7", plain, ""); w.Code != 404 {
		t.Fatalf("fork pull of a missing PR: %d", w.Code)
	}
	// No approval of "whatever the head is now".
	for _, body := range []string{"", `{}`, `{"sha":""}`} {
		if w := f.req(t, "POST", path, f.tokA, body); w.Code != 400 || !strings.Contains(w.Body.String(), "sha: required") {
			t.Fatalf("no sha %q: %d %s", body, w.Code, w.Body)
		}
	}
	for _, pr := range []string{"0", "abc", "-1", "06", "1e3"} {
		if w := f.req(t, "POST", "/api/projects/alpha/previews/"+pr+"/approve", f.tokA, `{"sha":"`+a+`"}`); w.Code != 400 {
			t.Fatalf("pr=%s: %d %s", pr, w.Code, w.Body)
		}
	}
	if w := f.req(t, "POST", path, f.tokA, `{"sha":"ABC"}`); w.Code != 400 {
		t.Fatalf("bad sha: %d", w.Code)
	}
	if w := f.req(t, "POST", path, f.tokA, `{"sha":"`+b+`"}`); w.Code != 409 {
		t.Fatalf("wrong sha: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "POST", "/api/projects/alpha/previews/7/approve", f.tokA, `{"sha":"`+a+`"}`); w.Code != 404 {
		t.Fatalf("no such PR: %d %s", w.Code, w.Body)
	}
	closed := pull
	closed.State = "closed"
	gh.OpenPR(repo, closed)
	if w := f.req(t, "POST", path, f.tokA, `{"sha":"`+a+`"}`); w.Code != 409 || !strings.Contains(w.Body.String(), "closed") {
		t.Fatalf("closed PR: %d %s", w.Code, w.Body)
	}
	gh.OpenPR(repo, pull)
	w = f.req(t, "POST", path, f.tokA, `{"sha":"`+a+`"}`)
	var out struct {
		PR         int
		SHA        string
		ApprovedBy string
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.SHA != a || out.PR != 6 || out.ApprovedBy != "token:"+f.tokAID {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	es, err := f.st.ListAudit(store.DefaultTeam, 4)
	if err != nil {
		t.Fatal(err)
	}
	if e := es[0]; e.Action != "previews:approve" || e.Actor != "token:"+f.tokAID || !strings.HasPrefix(e.Target, "alpha pr=6 sha="+a+" by=token:"+f.tokAID+" deploys=d_") || e.IP != "192.0.2.1" {
		t.Fatalf("audit = %+v", e)
	}
	if !strings.HasSuffix(es[1].Target, "refused: pull request is closed") || !strings.Contains(es[2].Target, "pr=7 sha="+a) || !strings.Contains(es[3].Target, "sha="+b) || !strings.Contains(es[3].Target, "refused: not the head commit") {
		t.Fatalf("refusal audits = %+v", es[1:])
	}
	pv, err := f.st.PreviewByPR(p.ID, 6, true)
	if err != nil || pv.ApprovedSHA != a {
		t.Fatalf("preview = %+v %v", pv, err)
	}
	// Wait for the approved build to settle: building and starting are both
	// in flight.
	waitDeploy := func() bool {
		d, _ := f.st.ListSlotDeploys(p.ID, pv.ID)
		return len(d) == 1 && d[0].Status != "building" && d[0].Status != "starting"
	}
	for deadline := time.Now().Add(10 * time.Second); !waitDeploy(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("approved build never finished")
		}
	}
	if d, _ := f.st.ListSlotDeploys(p.ID, pv.ID); d[0].Status != "live" || d[0].Commit != a {
		t.Fatalf("deploy = %+v", d[0])
	}
}

// The DNS token is stored sealed and never leaves: not in the response, the
// audit log or a log line. Only the box owner may set it.
func TestDNSSettingAPI(t *testing.T) {
	f := setup(t)
	var logs strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	const tok = "cf-SECRET-token-value"
	good := `{"provider":"cloudflare","token":"` + tok + `"}`
	for _, other := range []string{f.tokB, f.tokScop} {
		if w := f.req(t, "PUT", "/api/settings/dns", other, good); w.Code != 404 {
			t.Fatalf("non owner: %d %s", w.Code, w.Body)
		}
	}
	// Every bad body that carries a token carries the real one, so a 400
	// that echoes it fails here.
	for _, bad := range []string{
		`{"provider":"route53","token":"` + tok + `"}`, `{"provider":"","token":"` + tok + `"}`, `{"provider":"cloudflare","token":""}`,
		`{"provider":"cloudflare","token":"` + tok[:19] + `"}`, `{"provider":"cloudflare","token":"cf-SECRET token-value"}`,
		`{"provider":"cloudflare","token":"` + tok + strings.Repeat("a", 257-len(tok)) + `"}`,
		`{"provider":"cloudflare","token":"` + tok + `","extra":1}`, `{"provider":"cloudflare","token":"` + tok + `"` + `,}`, `{"provider":"cloudflare"}`,
	} {
		if w := f.req(t, "PUT", "/api/settings/dns", f.tokA, bad); w.Code != 400 || strings.Contains(w.Body.String(), "SECRET") {
			t.Errorf("%s: %d %s", bad, w.Code, w.Body)
		}
	}
	if _, err := f.st.Setting(f.d.Key, store.SettingDNS); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused request stored a setting: %v", err)
	}
	w := f.req(t, "PUT", "/api/settings/dns", f.tokA, good)
	if w.Code != 202 || !strings.Contains(w.Body.String(), "restart hanrel serve to apply") || strings.Contains(w.Body.String(), tok) {
		t.Fatalf("set: %d %s", w.Code, w.Body)
	}
	var in struct{ Provider, Token string }
	b, err := f.st.Setting(f.d.Key, store.SettingDNS)
	if err != nil || json.Unmarshal(b, &in) != nil || in.Provider != "cloudflare" || in.Token != tok {
		t.Fatalf("stored setting: %v %+v", err, in)
	}
	a := f.req(t, "GET", "/api/audit", f.tokA, "")
	if !strings.Contains(a.Body.String(), "settings:dns") || strings.Contains(a.Body.String(), tok) {
		t.Fatalf("audit: %s", a.Body)
	}
	if strings.Contains(logs.String(), tok) {
		t.Fatalf("log has the token: %s", logs.String())
	}
}

// primary is the ID of a project's primary service.
func primary(t *testing.T, st *store.Store, projectID string) string {
	t.Helper()
	svc, err := st.PrimaryService(projectID)
	if err != nil {
		t.Fatal(err)
	}
	return svc.ID
}
