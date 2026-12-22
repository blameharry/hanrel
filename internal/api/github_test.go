package api

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/github/githubtest"
	"github.com/blameharry/hanrel/internal/store"
)

const goodRedirect = "http://127.0.0.1:40123/callback"

// ownerRoutes are the box level settings routes: default team, unscoped only.
func ownerRoutes() []route {
	return []route{
		{"GET", "/api/github/manifest?redirect=" + url.QueryEscape(goodRedirect), ""},
		{"POST", "/api/github/app", `{"code":"abc"}`},
	}
}

func TestGitHubAppRoutesOwnerOnly(t *testing.T) {
	f := setup(t)
	gh := githubtest.New(t)
	f.s.GitHub = gh.Client()
	for _, rt := range ownerRoutes() {
		// Team B and a project scoped default team token hold settings:admin
		// (every action) but are not the box owner.
		for _, tok := range []string{f.tokB, f.tokScop} {
			if w := f.req(t, rt.method, rt.path, tok, rt.body); w.Code != 404 {
				t.Errorf("%s %s non owner: %d %s", rt.method, rt.path, w.Code, w.Body)
			}
		}
		plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"projects:read"}})
		if err != nil {
			t.Fatal(err)
		}
		if w := f.req(t, rt.method, rt.path, plain, rt.body); w.Code != 403 {
			t.Errorf("%s %s without settings:admin: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
	}
	if calls := gh.Calls("POST", "/app-manifests/"); len(calls) != 0 {
		t.Fatalf("a refused request reached GitHub: %d calls", len(calls))
	}
}

func TestManifestJSON(t *testing.T) {
	f := setup(t)
	get := func(redirect string) (int, map[string]any) {
		w := f.req(t, "GET", "/api/github/manifest?redirect="+url.QueryEscape(redirect), f.tokA, "")
		var m map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		return w.Code, m
	}
	code, m := get(goodRedirect)
	if code != 200 {
		t.Fatalf("manifest: %d %v", code, m)
	}
	b, _ := json.Marshal(map[string]any{"p": m["default_permissions"], "e": m["default_events"]})
	if string(b) != `{"e":["push","pull_request"],"p":{"checks":"write","contents":"read","metadata":"read","pull_requests":"write"}}` {
		t.Fatalf("permissions and events: %s", b)
	}
	hook, _ := m["hook_attributes"].(map[string]any)
	if m["name"] != "hanrel-example.test" || m["url"] != "https://api.example.test" || m["redirect_url"] != goodRedirect ||
		m["public"] != false || m["request_oauth_on_install"] != false ||
		hook["url"] != "https://api.example.test/api/github/webhook" || hook["active"] != true {
		t.Fatalf("manifest = %v", m)
	}

	f.s.GitHubPoll = true
	if _, m := get(goodRedirect); m["hook_attributes"].(map[string]any)["active"] != false {
		t.Fatalf("polling manifest = %v", m)
	}

	f.d.BaseDomain = "a-very-long-base-domain-name.example.org"
	if _, m := get(goodRedirect); len(m["name"].(string)) != 34 {
		t.Fatalf("name not truncated to 34: %q", m["name"])
	}

	for _, bad := range []string{"", "https://evil/", "http://evil.example:1/callback", "http://localhost:1/callback",
		"http://127.0.0.1/callback", "http://127.0.0.1:0/callback", "http://127.0.0.1:1/other", "http://127.0.0.1:1/callback?x=1",
		"http://u@127.0.0.1:1/callback", "https://127.0.0.1:1/callback", "http://127.0.0.1:99999/callback"} {
		if code, m := get(bad); code != 400 {
			t.Errorf("redirect %q: %d %v", bad, code, m)
		}
	}
}

func TestCreateAppNoSecretsReturned(t *testing.T) {
	f := setup(t)
	gh := githubtest.New(t)
	f.s.GitHub = gh.Client()
	w := f.req(t, "POST", "/api/github/app", f.tokA, `{"code":"manifest-code-1"}`)
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	for _, banned := range []string{"pem", "secret", "BEGIN", gh.WebhookSecret, "manifest-code-1"} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(banned)) {
			t.Fatalf("response exposes %q: %s", banned, body)
		}
	}
	var out struct {
		AppID      int64
		Slug       string
		InstallURL string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.AppID != gh.AppID || out.Slug != "hanrel-test" ||
		out.InstallURL != "https://github.com/apps/hanrel-test/installations/new" {
		t.Fatalf("create = %+v %v", out, err)
	}
	app, secret, _, err := f.st.GitHubApp(f.d.Key)
	if err != nil || app.ID != gh.AppID || string(secret) != gh.WebhookSecret {
		t.Fatalf("stored app = %+v, %v", app, err)
	}
	es, err := f.st.ListAudit(store.DefaultTeam, 10)
	if err != nil {
		t.Fatal(err)
	}
	if es[0].Action != "github:app" || es[0].Target != "hanrel-test app_id=1001" || es[0].Actor != f.tokAID {
		t.Fatalf("audit = %+v", es[0])
	}
	for _, e := range es {
		if strings.Contains(e.Target, "manifest-code") {
			t.Fatalf("audit holds the manifest code: %+v", e)
		}
	}

	if w := f.req(t, "POST", "/api/github/app", f.tokA, `{"code":"manifest-code-2"}`); w.Code != 409 {
		t.Fatalf("second app: %d %s", w.Code, w.Body)
	}
	if calls := gh.Calls("POST", "/app-manifests/"); len(calls) != 1 {
		t.Fatalf("second call converted a code: %d conversions", len(calls))
	}
}

func TestCreateAppConversionFails(t *testing.T) {
	f := setup(t)
	gh := githubtest.New(t)
	f.s.GitHub = gh.Client()
	gh.FailNext("POST", "/app-manifests/", 500)
	w := f.req(t, "POST", "/api/github/app", f.tokA, `{"code":"manifest-code-3"}`)
	if w.Code != 502 || strings.Contains(w.Body.String(), "manifest-code-3") {
		t.Fatalf("failed conversion: %d %s", w.Code, w.Body)
	}
	if _, _, _, err := f.st.GitHubApp(f.d.Key); err == nil {
		t.Fatal("an app was stored")
	}
	for _, bad := range []string{`{"code":""}`, `{}`, `{"code":"` + strings.Repeat("a", 257) + `"}`, `{"code":"a\nb"}`} {
		if w := f.req(t, "POST", "/api/github/app", f.tokA, bad); w.Code != 400 {
			t.Errorf("code %s: %d", bad, w.Code)
		}
	}
}

func TestLinkRepoURLMismatch(t *testing.T) {
	f := setup(t)
	gh := githubtest.New(t)
	f.s.GitHub = gh.Client()
	gh.AddRepo("a", "b", 42, 7)
	gh.AddRepo("a", "c", 43, 7)
	p, err := f.st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "gh", RepoURL: "https://github.com/a/b"})
	if err != nil {
		t.Fatal(err)
	}
	link := func(repo string) (int, string) {
		w := f.req(t, "PUT", "/api/projects/gh/github", f.tokA, `{"repo":"`+repo+`"}`)
		return w.Code, w.Body.String()
	}
	if code, body := link("a/b"); code != 409 {
		t.Fatalf("link without an app: %d %s", code, body)
	}
	if w := f.req(t, "POST", "/api/github/app", f.tokA, `{"code":"c"}`); w.Code != 201 {
		t.Fatalf("create app: %d %s", w.Code, w.Body)
	}
	for _, bad := range []string{"a/c", "a", "a/b/c", "-/../x", "a/b c", strings.Repeat("o", 40) + "/b"} {
		if code, body := link(bad); code != 400 {
			t.Errorf("link %q: %d %s", bad, code, body)
		}
	}
	if code, body := link("a/b"); code != 200 {
		t.Fatalf("link a/b: %d %s", code, body)
	}
	got, err := f.st.ProjectByRepo(42)
	if err != nil || got.ID != p.ID || got.InstallationID != 7 || got.GitHubRepo != "a/b" {
		t.Fatalf("linked = %+v, %v", got, err)
	}
	es, err := f.st.ListAudit(store.DefaultTeam, 1)
	if err != nil || es[0].Action != "projects:github" || !strings.Contains(es[0].Target, "gh") {
		t.Fatalf("audit = %+v, %v", es, err)
	}

	// The project's repoUrl may carry .git.
	if _, err := f.st.CreateProject(store.Project{TeamID: f.teamB, Name: "ghb", RepoURL: "https://github.com/a/c.git"}); err != nil {
		t.Fatal(err)
	}
	// Installation 7 is bound to the default team now: team B gets 404.
	if w := f.req(t, "PUT", "/api/projects/ghb/github", f.tokB, `{"repo":"a/c"}`); w.Code != 404 {
		t.Fatalf("team B on a bound installation: %d %s", w.Code, w.Body)
	}
	// An App not installed on the repo is a 400.
	if _, err := f.st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "ghz", RepoURL: "https://github.com/a/zzz"}); err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "PUT", "/api/projects/ghz/github", f.tokA, `{"repo":"a/zzz"}`); w.Code != 400 {
		t.Fatalf("uninstalled repo: %d %s", w.Code, w.Body)
	}
}
