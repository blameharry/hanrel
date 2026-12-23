package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/deploy/deploytest"
	"github.com/blameharry/hanrel/internal/github/githubtest"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

func TestOverview(t *testing.T) {
	f := setup(t)
	type view struct {
		ID, Status, URL     string
		BuiltAt, FinishedAt *string
		CanRollback         bool
	}
	get := func(tok string) (out []struct {
		Name, URL    string
		Live, Latest *view
	}) {
		w := f.req(t, "GET", "/api/overview", tok, "")
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return out
	}
	all := get(f.tokA)
	if len(all) != 2 || all[0].Name != "alpha" || all[0].URL != "https://alpha.example.test" || all[0].Live == nil || all[0].Live.ID != f.depA.ID || all[0].Latest == nil || all[1].Live != nil || all[1].Latest != nil {
		t.Fatalf("%+v", all)
	}
	if l := all[0].Live; l.BuiltAt == nil || l.FinishedAt == nil || l.CanRollback {
		t.Fatalf("live: %+v", l)
	}
	if one := get(f.tokScop); len(one) != 1 || one[0].Name != "alpha" {
		t.Fatalf("scoped: %+v", one)
	}
	if none := get(f.tokB); len(none) != 0 {
		t.Fatalf("team B: %+v", none)
	}

	// It shows project settings and deploys, so it takes both actions.
	for _, only := range []string{"deploys:read", "projects:read"} {
		plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{only}})
		if err != nil {
			t.Fatal(err)
		}
		if w := f.req(t, "GET", "/api/overview", plain, ""); w.Code != 403 {
			t.Fatalf("with only %s: %d %s", only, w.Code, w.Body)
		}
	}

	// A second deploy makes the first one a rollback target; the rollback
	// itself never builds.
	f.req(t, "POST", "/api/projects/alpha/deploys", f.tokA, `{}`)
	f.s.Wait()
	f.req(t, "POST", "/api/deploys/"+f.depA.ID+"/rollback", f.tokA, "")
	f.s.Wait()
	var ds []view
	w := f.req(t, "GET", "/api/projects/alpha/deploys", f.tokA, "")
	if err := json.Unmarshal(w.Body.Bytes(), &ds); err != nil || len(ds) != 3 {
		t.Fatal(w.Body)
	}
	if r := ds[0]; r.Status != "live" || r.BuiltAt != nil || r.FinishedAt == nil || r.CanRollback || !ds[1].CanRollback || !ds[2].CanRollback {
		t.Fatalf("%+v", ds)
	}
}

func TestBox(t *testing.T) {
	f := setup(t)
	f.s.GitHub = githubtest.New(t).Client()
	a, b := f.req(t, "GET", "/api/box", f.tokA, "").Body.String(), f.req(t, "GET", "/api/box", f.tokB, "").Body.String()
	if !strings.Contains(a, `"boxOwner":true`) || !strings.Contains(a, `"dns":false`) || !strings.Contains(a, `"github":null`) || !strings.Contains(b, `"boxOwner":false`) || strings.Contains(b, `"dns"`) {
		t.Fatalf("%s %s", a, b)
	}
	f.req(t, "POST", "/api/github/app", f.tokA, `{"code":"c"}`)
	if s := f.req(t, "GET", "/api/box", f.tokB, "").Body.String(); !strings.Contains(s, `/installations/new"`) {
		t.Fatal(s)
	}
}

// The repo picker and import stay inside the team's installations.
func TestImport(t *testing.T) {
	f := setup(t)
	gh := githubtest.New(t)
	f.s.GitHub = gh.Client()
	gh.AddRepo("acme", "web", 42, 7)
	gh.AddRepo("acme", "docs", 43, 7)
	gh.AddRepo("other", "secret", 44, 8)
	if w := f.req(t, "GET", "/api/github/repos", f.tokA, ""); w.Code != 409 {
		t.Fatalf("without an App: %d", w.Code)
	}
	f.req(t, "POST", "/api/github/app", f.tokA, `{"code":"c"}`)
	if _, _, err := f.st.AssignInstallation(8, f.teamB, "other"); err != nil {
		t.Fatal(err)
	}
	list := func(tok string) string { return f.req(t, "GET", "/api/github/repos", tok, "").Body.String() }
	if a, b := list(f.tokA), list(f.tokB); !strings.Contains(a, "acme/web") || strings.Contains(a, "secret") || strings.Contains(b, "acme") || !strings.Contains(b, "other/secret") {
		t.Fatalf("A %s\nB %s", a, b)
	}
	const body = `{"repo":"acme/web","name":"shop"}`
	for name, c := range map[string]struct {
		tok, body string
		code      int
	}{
		"another team's repo": {f.tokA, `{"repo":"other/secret","name":"shop"}`, 404},
		"team B":              {f.tokB, body, 404},
		"scoped token":        {f.tokScop, body, 403},
		"bad repo":            {f.tokA, `{"repo":"acme","name":"shop"}`, 400},
		"bad name":            {f.tokA, `{"repo":"acme/web","name":"Shop!"}`, 400},
		"taken name":          {f.tokA, `{"repo":"acme/web","name":"alpha"}`, 409},
	} {
		if w := f.req(t, "POST", "/api/import", c.tok, c.body); w.Code != c.code {
			t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, c.code)
		}
	}
	if w := f.req(t, "GET", "/api/github/repos", f.tokScop, ""); w.Code != 403 {
		t.Errorf("scoped picker: %d", w.Code)
	}
	narrow, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"projects:create", "projects:update"}})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "POST", "/api/import", narrow, body); w.Code != 403 {
		t.Errorf("without deploys:create: %d", w.Code)
	}
	if _, err := f.st.GetProject(store.DefaultTeam, "shop"); err == nil {
		t.Fatal("a refused import left a project")
	}
	w := f.req(t, "POST", "/api/import", f.tokA, body)
	if w.Code != 202 || field(t, w, "status") != "building" {
		t.Fatalf("import: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	p, err := f.st.GetProject(store.DefaultTeam, "shop")
	if err != nil || p.GitHubRepoID != 42 || p.Branch != "main" {
		t.Fatalf("%+v %v", p, err)
	}
	if s := f.req(t, "GET", "/api/audit", f.tokA, "").Body.String(); !strings.Contains(s, "shop repo=acme/web id=42") || strings.Count(s, `"projects:create"`) != 1 {
		t.Fatalf("audit: %s", s)
	}
	if w := f.req(t, "POST", "/api/import", f.tokA, `{"repo":"acme/web","name":"shop2"}`); w.Code != 409 {
		t.Fatalf("second import: %d", w.Code)
	}
	if _, err := f.st.GetProject(store.DefaultTeam, "shop2"); err == nil {
		t.Fatal("an import refused at the link left a project")
	}
	if s := list(f.tokA); !strings.Contains(s, `"project":"shop"`) {
		t.Fatal(s)
	}
}

func TestManifestDashboardRedirect(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	for redirect, code := range map[string]int{
		apiOrigin + "/settings/github":                  200,
		apiOrigin + "/settings/github?x=1":              400,
		"https://alpha.example.test/settings/github":    400,
		"https://api.example.test.evil/settings/github": 400,
	} {
		own.want(t, code, "GET", "/api/github/manifest?redirect="+url.QueryEscape(redirect), "")
	}
}

func TestWebOutsideAPI(t *testing.T) {
	f := setup(t)
	f.s.Web = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("app")) })
	if w := f.req(t, "GET", "/projects/x", "", ""); w.Code != 200 || w.Body.String() != "app" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := f.req(t, "GET", "/api/projects", "", ""); w.Code != 401 {
		t.Fatalf("api: %d", w.Code)
	}
}

// Someone removed while GitHub answers imports nothing.
func TestImportChecksActorLate(t *testing.T) {
	f := setup(t)
	gh := githubtest.New(t)
	f.s.GitHub = gh.Client()
	r := gh.AddRepo("acme", "web", 42, 7)
	f.req(t, "POST", "/api/github/app", f.tokA, `{"code":"c"}`)
	if _, _, err := f.st.AssignInstallation(7, store.DefaultTeam, "acme"); err != nil {
		t.Fatal(err)
	}
	f.setupOwner(t)
	b := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	a := store.Actor{Session: b.cookie, UserID: "u_m@example.test", TeamID: store.DefaultTeam, Role: store.RoleMember}
	f.sql(t, `DELETE FROM memberships WHERE user_id = 'u_m@example.test'`)
	if _, err := f.st.ImportProject(a, store.Project{Name: "shop", RepoURL: "https://github.com/acme/web"}, r, false, ""); !errors.Is(err, store.ErrActor) {
		t.Fatal(err)
	}
	if _, err := f.st.GetProject(store.DefaultTeam, "shop"); err == nil {
		t.Fatal("project created")
	}
}

// Every service shows its own address and deploys, never another's, and the
// project shows its primary service's.
func TestOverviewServices(t *testing.T) {
	f := setup(t)
	api, err := f.st.CreateService(store.Service{ProjectID: f.a.ID, Name: "api", Type: store.TypeWeb})
	if err != nil {
		t.Fatal(err)
	}
	type dep struct {
		ID, ServiceID, URL, Status string
		CanRollback                bool
	}
	type svc struct {
		Name, URL    string
		Live, Latest *dep
	}
	get := func() (out []struct {
		Name, URL string
		Live      *dep
		Services  []svc
	}) {
		w := f.req(t, "GET", "/api/overview", f.tokA, "")
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return out
	}
	p := get()[0]
	if len(p.Services) != 2 || p.Services[0].Name != "web" || p.Services[0].Live == nil || p.Services[0].Live.ID != f.depA.ID || p.Live == nil || p.Live.ID != f.depA.ID {
		t.Fatalf("primary: %+v", p)
	}
	if s := p.Services[1]; s.Name != "api" || s.URL != "https://alpha-api.example.test" || s.Live != nil || s.Latest != nil {
		t.Fatalf("a service that never deployed: %+v", s)
	}
	for range 2 {
		if w := f.req(t, "POST", "/api/projects/alpha/services/api/deploys", f.tokA, `{}`); w.Code != 202 {
			t.Fatal(w.Body)
		}
		f.s.Wait()
	}
	p = get()[0]
	if s := p.Services[1]; s.Live == nil || s.Live.ServiceID != api.ID || s.Live.URL != "https://alpha-api.example.test" || p.Live.ID != f.depA.ID {
		t.Fatalf("after its deploy: %+v, project live %+v", s, p.Live)
	}
	deploys := func(path string) (ds []dep) {
		w := f.req(t, "GET", path, f.tokA, "")
		if err := json.Unmarshal(w.Body.Bytes(), &ds); err != nil {
			t.Fatal(w.Body)
		}
		return ds
	}
	ds := deploys("/api/projects/alpha/deploys")
	if len(ds) != 3 || ds[0].URL != "https://alpha-api.example.test" || !ds[1].CanRollback || ds[2].URL != "https://alpha.example.test" {
		t.Fatalf("%+v", ds)
	}
	// A deleted service's deploys stay listed, with no address and no rollback.
	if w := f.req(t, "DELETE", "/api/projects/alpha/services/api", f.tokA, ""); w.Code != 204 {
		t.Fatal(w.Body)
	}
	for _, d := range deploys("/api/projects/alpha/deploys")[:2] {
		if d.URL != "" || d.CanRollback {
			t.Errorf("deploy of a deleted service: %+v", d)
		}
	}
	if w := f.req(t, "GET", "/api/deploys/"+ds[0].ID, f.tokA, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"url":""`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// Every service's preview deploy shows the address it is served at, and none
// if it has no host.
func TestPreviewDeployURLs(t *testing.T) {
	f := setup(t)
	f.d.PreviewDomain = "preview.test"
	types := map[string]string{"web": store.TypeWeb, "api": store.TypeWeb, "jobs": store.TypeWorker, "db": store.TypePrivate}
	names := map[string]string{}
	for name, typ := range types {
		svc, err := f.st.PrimaryService(f.a.ID)
		if name != "web" {
			svc, err = f.st.CreateService(store.Service{ProjectID: f.a.ID, Name: name, Type: typ})
		}
		if err != nil {
			t.Fatal(err)
		}
		names[svc.ID] = name
	}
	deps, err := f.d.PreparePreview(t.Context(), f.a.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: strings.Repeat("a", 40)})
	if err != nil {
		t.Fatal(err)
	}
	if len(deps) != len(types) {
		t.Fatalf("%d deploys", len(deps))
	}
	for _, d := range deps {
		if _, err := f.d.Execute(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		var v struct{ URL string }
		if err := json.Unmarshal(f.req(t, "GET", "/api/deploys/"+d.ID, f.tokA, "").Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		name := names[d.ServiceID]
		if !store.Public(types[name]) {
			if v.URL != "" {
				t.Errorf("%s has no host but shows %s", name, v.URL)
			}
			continue
		}
		host, ok := strings.CutPrefix(v.URL, "https://")
		if !ok || !strings.HasSuffix(host, ".preview.test") || !f.d.Router.Has(host) {
			t.Errorf("%s shows %q, which is not served", name, v.URL)
		}
	}
}

// The next run follows the schedule that is live, not one saved but not
// deployed yet.
func TestOverviewNextRun(t *testing.T) {
	f := setup(t)
	next := func() (out map[string]*time.Time) {
		var ps []struct {
			Services []struct {
				Name    string
				NextRun *time.Time
			}
		}
		if w := f.req(t, "GET", "/api/overview", f.tokA, ""); json.Unmarshal(w.Body.Bytes(), &ps) != nil {
			t.Fatal(w.Body)
		}
		out = map[string]*time.Time{}
		for _, s := range ps[0].Services {
			out[s.Name] = s.NextRun
		}
		return out
	}
	svc, _ := mkCron(t, f, f.a) // 0 6 * * *
	if w := f.req(t, "PATCH", "/api/projects/alpha/services/digest", f.tokA, `{"schedule":"30 7 * * *"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if _, err := f.st.CreateService(store.Service{ProjectID: f.a.ID, Name: "idle", Type: store.TypeCron, Config: svc.Config}); err != nil {
		t.Fatal(err)
	}
	got := next()
	at := got["digest"]
	if at == nil || at.Hour() != 6 || at.Minute() != 0 || !at.After(time.Now()) || time.Until(*at) > 24*time.Hour {
		t.Fatalf("digest: %v", at)
	}
	if got["web"] != nil || got["idle"] != nil {
		t.Fatalf("a web service and one that is not deployed: %v", got)
	}
}

func TestListFunctionsAPI(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	member := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	other := f.user(t, "b@example.test", f.teamB, store.RoleOwner)
	path := "/api/deploys/" + f.depA.ID + "/functions"
	if w := f.req(t, "GET", path, f.tokA, ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"functions":[],"total":0}` {
		t.Fatalf("none: %d %s", w.Code, w.Body)
	}
	dep, err := f.st.GetDeploy(f.depA.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.d.Runner.(*deploytest.Runner).SetImageLabel(dep.Image, `{"total":1,"files":["api/users/[id].ts"]}`)
	if w := member.want(t, 200, "GET", path, ""); !strings.Contains(w.Body.String(), `"path":"/api/users/[id]","file":"api/users/[id].ts"`) {
		t.Fatalf("member: %s", w.Body)
	}
	other.want(t, 404, "GET", path, "")
	mk := func(project string, actions ...string) string {
		plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, ProjectID: project, Actions: actions})
		if err != nil {
			t.Fatal(err)
		}
		return plain
	}
	for name, tc := range map[string]struct {
		tok  string
		want int
	}{"another team": {f.tokB, 404}, "another project": {mk(f.a2.ID, "deploys:read"), 404}, "no action": {mk("", "projects:read"), 403}, "nobody": {"", 401}, "own project": {f.tokScop, 200}} {
		if w := f.req(t, "GET", path, tc.tok, ""); w.Code != tc.want {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}

// Sleep shows wherever the service or the deploy does.
func TestSleepShows(t *testing.T) {
	f := setup(t)
	web, err := f.st.PrimaryService(f.a.ID)
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) string { return f.req(t, "GET", path, f.tokA, "").Body.String() }
	paths := []string{"/api/overview", "/api/deploys/" + f.depA.ID, "/api/projects/alpha/deploys"}
	for _, p := range paths {
		if s := get(p); strings.Contains(s, `"sleep":"asleep"`) {
			t.Errorf("awake, %s: %s", p, s)
		}
	}
	f.d.Router.SetAsleep([]string{web.Host + ".example.test"}, func(context.Context) {})
	for _, p := range paths {
		if s := get(p); !strings.Contains(s, `"sleep":"asleep"`) {
			t.Errorf("asleep, %s: %s", p, s)
		}
	}
}

// The logs of a live service that could not be started again are what hanrel kept.
func TestLogsOfADownService(t *testing.T) {
	f := setup(t)
	r := f.d.Runner.(*deploytest.Runner)
	dep, err := f.st.GetDeploy(f.depA.ID)
	if err != nil {
		t.Fatal(err)
	}
	r.Kill(dep.ContainerID)
	r.SetRunErr(&runtime.NotStartedError{Why: "the command was not found"})
	f.d.Reconcile(t.Context(), time.Now())
	if w := f.req(t, "GET", "/api/deploys/"+dep.ID+"/logs", f.tokA, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "the command was not found") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := f.req(t, "GET", "/api/deploys/"+dep.ID+"/logs", f.tokB, ""); w.Code != 404 {
		t.Fatalf("another team: %d %s", w.Code, w.Body)
	}
}
