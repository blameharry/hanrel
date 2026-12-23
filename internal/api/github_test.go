package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/ghsync"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/github/githubtest"
	"github.com/blameharry/hanrel/internal/store"
)

const goodRedirect = "http://127.0.0.1:40123/callback"

// ownerRoutes are the box level settings routes: default team, unscoped only.
func ownerRoutes() []route {
	return []route{
		{"GET", "/api/github/manifest?redirect=" + url.QueryEscape(goodRedirect), ""},
		{"POST", "/api/github/app", `{"code":"abc"}`},
		{"PUT", "/api/github/installations/7/team", `{"team":"default"}`},
		{"DELETE", "/api/domains/www.shop.org", ""},
		{"PUT", "/api/settings/dns", `{"provider":"cloudflare","token":"cf-token-1234567890abcdef"}`},
		{"POST", "/api/resets", `{"email":"owner@example.test"}`},
		{"POST", "/api/setup", `{"email":"x@example.com","name":"X","password":"correct horse battery"}`},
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
	if string(b) != `{"e":["push","pull_request","check_run"],"p":{"checks":"write","contents":"read","metadata":"read","pull_requests":"write"}}` {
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

	// The owner's link bound installation 7 to the default team.
	if team, err := f.st.InstallationTeam(7); err != nil || team != store.DefaultTeam {
		t.Fatalf("installation 7 bound to %q, %v", team, err)
	}

	// The project's repoUrl may carry .git.
	if _, err := f.st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "ghc", RepoURL: "https://github.com/a/c.git"}); err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "PUT", "/api/projects/ghc/github", f.tokA, `{"repo":"a/c"}`); w.Code != 200 {
		t.Fatalf("link with .git: %d %s", w.Code, w.Body)
	}

	// An App not installed on the repo is a 404.
	if _, err := f.st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "ghz", RepoURL: "https://github.com/a/zzz"}); err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "PUT", "/api/projects/ghz/github", f.tokA, `{"repo":"a/zzz"}`); w.Code != 404 {
		t.Fatalf("uninstalled repo: %d %s", w.Code, w.Body)
	}
}

// Only a GitHub 404 means "not installed": any other RepoInstallation
// failure is a 502 that does not echo GitHub's body.
func TestLinkRepoGitHubFailure(t *testing.T) {
	f := setup(t)
	gh := githubtest.New(t)
	f.s.GitHub = gh.Client()
	gh.AddRepo("a", "b", 42, 7)
	if w := f.req(t, "POST", "/api/github/app", f.tokA, `{"code":"c"}`); w.Code != 201 {
		t.Fatalf("create app: %d %s", w.Code, w.Body)
	}
	if _, err := f.st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "gh", RepoURL: "https://github.com/a/b"}); err != nil {
		t.Fatal(err)
	}
	gh.FailNext("GET", "/repos/a/b/installation", 500)
	w := f.req(t, "PUT", "/api/projects/gh/github", f.tokA, `{"repo":"a/b"}`)
	if w.Code != 502 || strings.Contains(w.Body.String(), "Server Error") || strings.Contains(w.Body.String(), "not installed") {
		t.Fatalf("GitHub 500: %d %s", w.Code, w.Body)
	}
	if _, err := f.st.ProjectByRepo(42); err == nil {
		t.Fatal("linked despite the GitHub failure")
	}
}

// Binding an unbound installation to the default team is a box owner act:
// a default team token without settings:admin gets the not covered 404.
func TestLinkRepoBindNeedsSettingsAdmin(t *testing.T) {
	f := setup(t)
	gh := githubtest.New(t)
	f.s.GitHub = gh.Client()
	gh.AddRepo("a", "b", 42, 7)
	if w := f.req(t, "POST", "/api/github/app", f.tokA, `{"code":"c"}`); w.Code != 201 {
		t.Fatalf("create app: %d %s", w.Code, w.Body)
	}
	if _, err := f.st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "gh", RepoURL: "https://github.com/a/b"}); err != nil {
		t.Fatal(err)
	}
	plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"projects:read", "projects:update"}})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := f.st.ListAudit(store.DefaultTeam, 100)
	if w := f.req(t, "PUT", "/api/projects/gh/github", plain, `{"repo":"a/b"}`); w.Code != 404 {
		t.Fatalf("link without settings:admin: %d %s", w.Code, w.Body)
	}
	if _, err := f.st.InstallationTeam(7); err == nil {
		t.Fatal("a token without settings:admin bound installation 7")
	}
	if after, _ := f.st.ListAudit(store.DefaultTeam, 100); len(after) != len(before) {
		t.Fatalf("a refused link wrote an audit row: %+v", after[0])
	}
}

// Installations are bound to teams by the box owner only. Team B cannot
// link a repo under an installation bound to team A, nor under an unbound
// one, and cannot tell those apart from an App not installed at all.
func TestInstallationAssign(t *testing.T) {
	f := setup(t)
	gh := githubtest.New(t)
	f.s.GitHub = gh.Client()
	f.s.Assign = func(_ context.Context, id int64, team, account string) (string, int64, error) {
		return f.st.AssignInstallation(id, team, account)
	}
	gh.AddRepo("a", "b", 42, 7) // bound to team A below
	gh.AddRepo("u", "v", 50, 8) // installed, never bound
	if w := f.req(t, "POST", "/api/github/app", f.tokA, `{"code":"c"}`); w.Code != 201 {
		t.Fatalf("create app: %d %s", w.Code, w.Body)
	}
	if _, err := f.st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "gha", RepoURL: "https://github.com/a/b"}); err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "PUT", "/api/projects/gha/github", f.tokA, `{"repo":"a/b"}`); w.Code != 200 {
		t.Fatalf("owner link: %d %s", w.Code, w.Body)
	}
	before, err := f.st.ListAudit(f.teamB, 100)
	if err != nil {
		t.Fatal(err)
	}
	// Each team B project points at a repo named like its own label, so the
	// bodies differ only by the repo; replace it to compare.
	try := func(name, repo string) (int, string) {
		if _, err := f.st.CreateProject(store.Project{TeamID: f.teamB, Name: name, RepoURL: "https://github.com/" + repo}); err != nil {
			t.Fatal(err)
		}
		w := f.req(t, "PUT", "/api/projects/"+name+"/github", f.tokB, `{"repo":"`+repo+`"}`)
		return w.Code, strings.ReplaceAll(w.Body.String(), repo, "REPO")
	}
	cBound, bBound := try("bb", "a/b")
	cFree, bFree := try("bu", "u/v")
	cNone, bNone := try("bn", "n/o")
	if cBound != 404 || cFree != 404 || cNone != 404 || bBound != bFree || bFree != bNone {
		t.Fatalf("team B links: bound %d %s, unbound %d %s, uninstalled %d %s", cBound, bBound, cFree, bFree, cNone, bNone)
	}
	if _, err := f.st.InstallationTeam(8); err == nil {
		t.Fatal("team B bound installation 8")
	}
	if after, _ := f.st.ListAudit(f.teamB, 100); len(after) != len(before) {
		t.Fatalf("refused links wrote team B audit rows (repo ids would leak): %+v", after)
	}

	// Bad assigns.
	for path, body := range map[string]string{
		"/api/github/installations/0/team":   `{"team":"default"}`,
		"/api/github/installations/abc/team": `{"team":"default"}`,
		"/api/github/installations/7/team":   `{"team":""}`,
	} {
		if w := f.req(t, "PUT", path, f.tokA, body); w.Code != 400 {
			t.Errorf("%s %s: %d", path, body, w.Code)
		}
	}
	if w := f.req(t, "PUT", "/api/github/installations/7/team", f.tokA, `{"team":"tm_nope"}`); w.Code != 400 {
		t.Fatalf("unknown team: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "PUT", "/api/github/installations/99/team", f.tokA, `{"team":"`+f.teamB+`"}`); w.Code != 404 {
		t.Fatalf("unknown installation: %d %s", w.Code, w.Body)
	}

	// The owner assigns: team B can link, team A's link is cut, all audited.
	for _, inst := range []string{"7", "8"} {
		w := f.req(t, "PUT", "/api/github/installations/"+inst+"/team", f.tokA, `{"team":"`+f.teamB+`"}`)
		if w.Code != 200 {
			t.Fatalf("assign %s: %d %s", inst, w.Code, w.Body)
		}
	}
	for _, rt := range []route{{"PUT", "/api/projects/bb/github", `{"repo":"a/b"}`}, {"PUT", "/api/projects/bu/github", `{"repo":"u/v"}`}} {
		if w := f.req(t, rt.method, rt.path, f.tokB, rt.body); w.Code != 200 {
			t.Fatalf("team B after assign %s: %d %s", rt.path, w.Code, w.Body)
		}
	}
	if p, err := f.st.GetProject(store.DefaultTeam, "gha"); err != nil || p.GitHubRepoID != 0 {
		t.Fatalf("team A still linked after reassign: %+v %v", p, err)
	}
	es, err := f.st.ListAudit(store.DefaultTeam, 2)
	if err != nil {
		t.Fatal(err)
	}
	if es[1].Action != "github:assign" || es[1].Target != "installation=7 account=a team="+f.teamB+" previous=default" || es[1].Actor != f.tokAID {
		t.Fatalf("assign audit = %+v", es[1])
	}
}

// hookFixture is a server with a stored App, a linked repo (id 100, octo/app,
// installation 42, project alpha) and a recording Enqueue.
type hookFixture struct {
	fixture
	gh     *githubtest.Server
	queued []github.Event
	full   bool // Enqueue answers false
}

func newHookFixture(t *testing.T) *hookFixture {
	t.Helper()
	h := &hookFixture{fixture: setup(t), gh: githubtest.New(t)}
	conv, err := h.gh.Client().ConvertManifest(context.Background(), "code")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.SaveGitHubApp(h.d.Key, conv); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.LinkRepo(store.DefaultTeam, h.a.ID, github.Repo{ID: 100, Owner: "octo", Name: "app", Installation: 42}, true); err != nil {
		t.Fatal(err)
	}
	h.s.Enqueue = func(ev github.Event) bool {
		if h.full {
			return false
		}
		h.queued = append(h.queued, ev)
		return true
	}
	return h
}

type hook struct {
	remote, event, delivery, sig, target, auth string
	body                                       []byte
	r                                          io.Reader // overrides body; ContentLength unknown
}

var deliveryN int

// newDelivery returns a fresh GUID shaped delivery id.
func newDelivery() string {
	deliveryN++
	return fmt.Sprintf("00000000-0000-0000-0000-%012d", deliveryN)
}

func pushBody(inst int64, sha string) []byte {
	return fmt.Appendf(nil, `{"ref":"refs/heads/main","after":%q,"deleted":false,"repository":{"id":100,"full_name":"octo/app"},"sender":{"login":"alice"},"installation":{"id":%d}}`, sha, inst)
}

// send posts h, filling a valid signature, target, event and delivery
// unless set ("-" means leave the header out).
func (f *hookFixture) send(t *testing.T, h hook) *httptest.ResponseRecorder {
	t.Helper()
	if h.body == nil && h.r == nil {
		h.body = pushBody(42, strings.Repeat("a", 40))
	}
	def := func(v *string, d string) {
		switch *v {
		case "":
			*v = d
		case "-":
			*v = ""
		}
	}
	def(&h.remote, "192.0.2.9:1234")
	def(&h.event, "push")
	def(&h.delivery, newDelivery())
	def(&h.sig, f.gh.Sign(h.body))
	def(&h.target, strconv.FormatInt(f.gh.AppID, 10))
	var r *http.Request
	if h.r != nil {
		r = httptest.NewRequest("POST", "/api/github/webhook", h.r)
		r.ContentLength = -1
	} else {
		r = httptest.NewRequest("POST", "/api/github/webhook", bytes.NewReader(h.body))
	}
	r.RemoteAddr = h.remote
	set := func(k, v string) {
		if v != "" {
			r.Header.Set(k, v)
		}
	}
	set("X-GitHub-Event", h.event)
	set("X-GitHub-Delivery", h.delivery)
	set("X-Hub-Signature-256", h.sig)
	set("X-GitHub-Hook-Installation-Target-Type", "integration")
	set("X-GitHub-Hook-Installation-Target-ID", h.target)
	set("Authorization", h.auth)
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, r)
	return w
}

// capReader yields zeros and fails the test if more than limit bytes are read.
type capReader struct {
	t     *testing.T
	n     int
	limit int
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.n >= c.limit {
		c.t.Errorf("read past %d bytes", c.limit)
		return 0, errors.New("read too far")
	}
	p = p[:min(len(p), c.limit-c.n)]
	clear(p)
	c.n += len(p)
	return len(p), nil
}

func TestWebhookRoute(t *testing.T) {
	f := newHookFixture(t)
	dup := newDelivery()

	w := f.send(t, hook{delivery: dup})
	if w.Code != 202 || len(f.queued) != 1 {
		t.Fatalf("valid push: %d %s, queued %d", w.Code, w.Body, len(f.queued))
	}
	if ev := f.queued[0]; ev.Kind != github.EventPush || ev.Delivery != dup || ev.RepoID != 100 || ev.Branch != "main" {
		t.Fatalf("queued %+v", ev)
	}
	if w.Header().Get("X-Frame-Options") != "DENY" || w.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("security headers missing: %v", w.Header())
	}
	if w := f.send(t, hook{delivery: dup}); w.Code != 200 || len(f.queued) != 1 {
		t.Fatalf("duplicate delivery: %d, queued %d", w.Code, len(f.queued))
	}

	for name, h := range map[string]hook{
		"unsigned":              {sig: "-"},
		"sha1 only":             {sig: "sha1=0123456789abcdef0123456789abcdef01234567"},
		"wrong secret":          {sig: "sha256=" + strings.Repeat("0", 64)},
		"wrong target id":       {target: "999"},
		"no target id":          {target: "-"},
		"bad delivery id":       {delivery: "not-a-guid"},
		"missing delivery id":   {delivery: "-"},
		"unknown event":         {event: "issues"},
		"tag push":              {body: []byte(`{"ref":"refs/tags/v1","after":"x","repository":{"id":100,"full_name":"octo/app"},"installation":{"id":42}}`)},
		"malformed signed json": {body: []byte(`{"ref":`)},
	} {
		want := map[string]int{"unsigned": 401, "sha1 only": 401, "wrong secret": 401, "wrong target id": 401, "no target id": 401,
			"bad delivery id": 400, "missing delivery id": 400, "unknown event": 202, "tag push": 202, "malformed signed json": 400}[name]
		h.remote = "198.51.100.1:1" // keep the limiter of the main IP clean
		if w := f.send(t, h); w.Code != want || len(f.queued) != 1 {
			t.Errorf("%s: %d %s (want %d), queued %d", name, w.Code, w.Body, want, len(f.queued))
		}
	}

	// Content-Length over the cap is refused before reading.
	big := make([]byte, github.MaxWebhookBody+1)
	if w := f.send(t, hook{body: big, sig: "sha256=00"}); w.Code != 413 {
		t.Fatalf("6 MiB body: %d", w.Code)
	}
	// Unknown length: the read stops at the cap.
	cr := &capReader{t: t, limit: github.MaxWebhookBody + 1}
	if w := f.send(t, hook{r: io.MultiReader(cr, strings.NewReader(strings.Repeat("x", 1<<20))), sig: "sha256=00"}); w.Code != 413 {
		t.Fatalf("streamed 6 MiB body: %d", w.Code)
	}
	// A signed body over the 1 MiB API cap but under 5 MiB is accepted.
	mid := append(pushBody(42, strings.Repeat("c", 40)), bytes.Repeat([]byte(" "), 2<<20)...)
	if w := f.send(t, hook{body: mid}); w.Code != 202 || len(f.queued) != 2 {
		t.Fatalf("2 MiB push: %d %s", w.Code, w.Body)
	}

	// Queue full: 503, and a redelivery of the same id is then accepted.
	f.full = true
	again := newDelivery()
	if w := f.send(t, hook{delivery: again}); w.Code != 503 {
		t.Fatalf("queue full: %d", w.Code)
	}
	f.full = false
	if w := f.send(t, hook{delivery: again}); w.Code != 202 || len(f.queued) != 3 {
		t.Fatalf("redelivery after queue full: %d, queued %d", w.Code, len(f.queued))
	}

	// GitHub shares source IPs between customers: 11 bad signatures from one
	// IP never block a validly signed delivery from it, only further bad ones.
	bad := hook{remote: "203.0.113.5:1", sig: "sha256=" + strings.Repeat("0", 64)}
	for range 11 {
		f.send(t, bad)
	}
	if w := f.send(t, hook{remote: "203.0.113.5:2"}); w.Code != 202 || len(f.queued) != 4 {
		t.Fatalf("valid delivery after 11 bad signatures: %d, queued %d", w.Code, len(f.queued))
	}
	if w := f.send(t, bad); w.Code != 429 {
		t.Fatalf("12th bad signature: %d", w.Code)
	}
}

func TestWebhookUnavailable(t *testing.T) {
	f := setup(t)
	gh := githubtest.New(t)
	h := &hookFixture{fixture: f, gh: gh}
	f.s.Enqueue = func(github.Event) bool { t.Error("enqueued without an App"); return true }
	if w := h.send(t, hook{}); w.Code != 503 {
		t.Fatalf("no App: %d %s", w.Code, w.Body)
	}
	h = newHookFixture(t)
	h.s.Enqueue = nil
	if w := h.send(t, hook{}); w.Code != 503 {
		t.Fatalf("no Enqueue: %d %s", w.Code, w.Body)
	}
}

func TestWebhookBeforeAuth(t *testing.T) {
	f := newHookFixture(t)
	if w := f.send(t, hook{}); w.Code != 202 {
		t.Fatalf("no Authorization: %d %s", w.Code, w.Body)
	}
	// A valid token does not stand in for the signature.
	if w := f.send(t, hook{auth: "Bearer " + f.tokA, sig: "-"}); w.Code != 401 {
		t.Fatalf("token without signature: %d", w.Code)
	}
	// Other methods on the path go through bearer auth and default deny.
	if w := f.req(t, "GET", "/api/github/webhook", f.tokA, ""); w.Code != 403 {
		t.Fatalf("GET with token: %d", w.Code)
	}
	if w := f.req(t, "GET", "/api/github/webhook", "", ""); w.Code != 401 {
		t.Fatalf("GET without token: %d", w.Code)
	}
	if len(f.queued) != 1 {
		t.Fatalf("queued %d", len(f.queued))
	}
}

func TestWebhookInstallationState(t *testing.T) {
	f := newHookFixture(t)
	inst := func(action string) []byte {
		return fmt.Appendf(nil, `{"action":%q,"installation":{"id":42},"sender":{"login":"octo"}}`, action)
	}
	if w := f.send(t, hook{event: "installation", body: inst("suspend")}); w.Code != 202 || len(f.queued) != 1 {
		t.Fatalf("suspend: %d, queued %d", w.Code, len(f.queued))
	}
	// Pushes from a suspended installation are skipped.
	if w := f.send(t, hook{}); w.Code != 202 || len(f.queued) != 1 {
		t.Fatalf("push while suspended: %d, queued %d", w.Code, len(f.queued))
	}
	if w := f.send(t, hook{event: "installation", body: inst("unsuspend")}); w.Code != 202 || len(f.queued) != 2 {
		t.Fatalf("unsuspend: %d, queued %d", w.Code, len(f.queued))
	}
	if w := f.send(t, hook{}); w.Code != 202 || len(f.queued) != 3 {
		t.Fatalf("push after unsuspend: %d, queued %d", w.Code, len(f.queued))
	}

	// The repo moved to installation 43 of the same team: the link follows.
	if _, _, err := f.st.AssignInstallation(43, store.DefaultTeam, "octo2"); err != nil {
		t.Fatal(err)
	}
	if w := f.send(t, hook{body: pushBody(43, strings.Repeat("b", 40))}); w.Code != 202 {
		t.Fatalf("push from 43: %d", w.Code)
	}
	if p, err := f.st.ProjectByRepo(100); err != nil || p.InstallationID != 43 {
		t.Fatalf("installation not refreshed: %+v %v", p, err)
	}
	// Another team's installation, or an unbound one, never takes the link,
	// and its repo events are dropped, so none queued carries it.
	if _, _, err := f.st.AssignInstallation(44, f.teamB, "evil"); err != nil {
		t.Fatal(err)
	}
	n := len(f.queued)
	for _, other := range []int64{44, 45} {
		if w := f.send(t, hook{body: pushBody(other, strings.Repeat("c", 40))}); w.Code != 202 || len(f.queued) != n {
			t.Fatalf("push from installation %d: %d, queued %d", other, w.Code, len(f.queued))
		}
	}
	if p, err := f.st.ProjectByRepo(100); err != nil || p.InstallationID != 43 {
		t.Fatalf("foreign installation took the link: %+v %v", p, err)
	}
	// A repo no project links is dropped too.
	unlinked := []byte(`{"ref":"refs/heads/main","after":"x","repository":{"id":555,"full_name":"octo/other"},"installation":{"id":43}}`)
	if w := f.send(t, hook{body: unlinked}); w.Code != 202 || len(f.queued) != n {
		t.Fatalf("unlinked repo push: %d, queued %d", w.Code, len(f.queued))
	}
	for _, ev := range f.queued {
		if ev.RepoScoped() && ev.InstallationID != 42 && ev.InstallationID != 43 {
			t.Fatalf("queued a foreign installation: %+v", ev)
		}
	}
}

// Large webhook bodies need one of a fixed number of slots; small ones, like
// almost every real delivery, get through while all of those are held.
func TestWebhookLargeBodySlots(t *testing.T) {
	f := newHookFixture(t)
	defer func(d time.Duration) { hookSlotFor = d }(hookSlotFor)
	hookSlotFor = 10 * time.Millisecond
	large := append(pushBody(42, strings.Repeat("c", 40)), bytes.Repeat([]byte(" "), smallHook)...)
	for range cap(largeHooks) {
		largeHooks <- struct{}{}
	}
	big, small := f.send(t, hook{body: large}), f.send(t, hook{})
	for range cap(largeHooks) {
		<-largeHooks
	}
	if big.Code != 503 || small.Code != 202 {
		t.Fatalf("all slots held: large %d %s, small %d", big.Code, big.Body, small.Code)
	}
	if w := f.send(t, hook{body: large}); w.Code != 202 || len(largeHooks) != 0 {
		t.Fatalf("slots free: %d, %d still held", w.Code, len(largeHooks))
	}
}

func TestApproveUnlinked(t *testing.T) {
	f := newHookFixture(t)
	f.s.Approve = func(context.Context, store.Project, int, string, string) (string, error) {
		return "", ghsync.ErrUnlinked
	}
	if w := f.req(t, "POST", "/api/projects/alpha/previews/6/approve", f.tokA, `{"sha":"`+strings.Repeat("a", 40)+`"}`); w.Code != 409 {
		t.Fatalf("approve on a project unlinked meanwhile: %d %s", w.Code, w.Body)
	}
}
