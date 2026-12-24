package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexedwards/argon2id"

	"github.com/blameharry/hanrel/internal/store"
)

func TestMain(m *testing.M) {
	hashParams = &argon2id.Params{Memory: 64, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}
	os.Exit(m.Run())
}

const (
	ownerEmail = "owner@example.test"
	goodPass   = "correct horse battery"
	apiOrigin  = "https://api.example.test"
)

// browser is a client with a cookie jar of one, on the dashboard's origin
// unless a test changes that.
type browser struct {
	f            fixture
	ip           string
	origin, site string
	host, team   string
	cookie, flow string
}

func (f fixture) browser() *browser {
	return &browser{f: f, ip: "192.0.2.9:1", origin: apiOrigin, site: "same-origin", host: "api.example.test"}
}

func (b *browser) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr, r.Host = b.ip, b.host
	for k, v := range map[string]string{"Origin": b.origin, "Sec-Fetch-Site": b.site, "X-Hanrel-Team": b.team} {
		if v != "" {
			r.Header.Set(k, v)
		}
	}
	if b.cookie != "" {
		r.Header.Add("Cookie", sessionCookie+"="+b.cookie)
	}
	if b.flow != "" {
		r.Header.Add("Cookie", flowCookie+"="+b.flow)
	}
	w := httptest.NewRecorder()
	b.f.s.ServeHTTP(w, r)
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			b.cookie = c.Value
		}
		if c.Name == flowCookie {
			b.flow = c.Value
			if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode {
				t.Errorf("flow cookie: %+v", c)
			}
		}
	}
	return w
}

func (b *browser) want(t *testing.T, code int, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := b.do(t, method, path, body)
	if w.Code != code {
		t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, code)
	}
	return w
}

func (b *browser) reauth(t *testing.T) {
	t.Helper()
	b.want(t, 204, "POST", "/api/auth/reauth", `{"password":"`+goodPass+`"}`)
}

func loginBody(email, pw string) string {
	b, _ := json.Marshal(map[string]string{"email": email, "password": pw})
	return string(b)
}

// setupOwner makes the owner with team A's admin token.
func (f fixture) setupOwner(t *testing.T) *browser {
	t.Helper()
	w := f.req(t, "POST", "/api/setup", f.tokA, `{"email":"Owner@Example.test","name":"Olive","password":"`+goodPass+`"}`)
	if w.Code != 200 {
		t.Fatalf("setup: %d %s", w.Code, w.Body)
	}
	b := f.browser()
	b.want(t, 200, "POST", "/api/auth/login", loginBody(ownerEmail, goodPass))
	return b
}

func (f fixture) sql(t *testing.T, q string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.d.DataDir, "hanrel.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

// user adds a user with a role in one team, signed in.
func (f fixture) user(t *testing.T, email, team, role string) *browser {
	t.Helper()
	h, err := hashPassword(context.Background(), goodPass)
	if err != nil {
		t.Fatal(err)
	}
	f.sql(t, `INSERT INTO users (id, email, name, password_hash, created_at) VALUES (?, ?, 'U', ?, 1)`, "u_"+email, email, h)
	f.sql(t, `INSERT INTO memberships (user_id, team_id, role, created_at) VALUES (?, ?, ?, 1)`, "u_"+email, team, role)
	b := f.browser()
	b.want(t, 200, "POST", "/api/auth/login", loginBody(email, goodPass))
	return b
}

func TestSetupOwnerOnce(t *testing.T) {
	f := setup(t)
	b := f.browser()
	if w := b.want(t, 200, "GET", "/api/auth/state", ""); !strings.Contains(w.Body.String(), `"setup":true`) {
		t.Fatalf("state: %s", w.Body)
	}
	const body = `{"email":"a@example.test","name":"A","password":"` + goodPass + `"}`
	if w := f.req(t, "POST", "/api/setup", "", body); w.Code != 401 {
		t.Fatalf("without a token: %d", w.Code)
	}
	for _, bad := range []string{
		`{"email":"nope","name":"A","password":"` + goodPass + `"}`,
		`{"email":"A <a@example.test>","name":"A","password":"` + goodPass + `"}`,
		`{"email":"a@example.test","name":"","password":"` + goodPass + `"}`,
		`{"email":"a@example.test","name":"A","password":"short"}`,
	} {
		if w := f.req(t, "POST", "/api/setup", f.tokA, bad); w.Code != 400 {
			t.Errorf("%s: %d", bad, w.Code)
		}
	}
	// A token with a list of actions, even all of them, cannot become an owner.
	list, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: allActions})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "POST", "/api/setup", list, body); w.Code != 403 {
		t.Fatalf("listed actions: %d", w.Code)
	}
	own := f.setupOwner(t)
	if w := f.req(t, "POST", "/api/setup", f.tokA, body); w.Code != 409 {
		t.Fatalf("second setup: %d", w.Code)
	}
	own.want(t, 409, "POST", "/api/setup", body)
	if w := b.want(t, 200, "GET", "/api/auth/state", ""); !strings.Contains(w.Body.String(), `"setup":false`) {
		t.Fatalf("state: %s", w.Body)
	}
	w := own.want(t, 200, "GET", "/api/me", "")
	if s := w.Body.String(); !strings.Contains(s, `"role":"owner"`) || !strings.Contains(s, ownerEmail) || strings.Contains(s, "argon2") {
		t.Fatalf("me: %s", s)
	}
}

func TestSessionCookieAndRotation(t *testing.T) {
	f := setup(t)
	b := f.setupOwner(t)
	first := b.cookie
	w := b.want(t, 200, "POST", "/api/auth/login", loginBody(ownerEmail, goodPass))
	c := w.Result().Cookies()[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Domain != "" || !strings.HasPrefix(c.Name, "__Host-") {
		t.Fatalf("cookie: %+v", c)
	}
	if b.cookie == first {
		t.Fatal("login kept the session id")
	}
	old := f.browser()
	old.cookie = first
	old.want(t, 401, "GET", "/api/me", "")

	second := b.cookie
	b.reauth(t)
	if b.cookie == second {
		t.Fatal("re-auth kept the session id")
	}
	old.cookie = second
	old.want(t, 401, "GET", "/api/me", "")
	b.want(t, 200, "GET", "/api/me", "")

	last := b.cookie
	b.want(t, 204, "POST", "/api/auth/logout", "")
	old.cookie = last
	old.want(t, 401, "GET", "/api/projects", "")
	// The id is stored hashed only.
	raw, _ := os.ReadFile(filepath.Join(f.d.DataDir, "hanrel.db"))
	wal, _ := os.ReadFile(filepath.Join(f.d.DataDir, "hanrel.db-wal"))
	for _, id := range []string{first, second, last} {
		if strings.Contains(string(raw)+string(wal), id) {
			t.Fatal("plaintext session id in the database")
		}
	}
}

func TestSessionExpiry(t *testing.T) {
	f := setup(t)
	b := f.setupOwner(t)
	f.sql(t, `UPDATE sessions SET seen_at = ?`, time.Now().Add(-store.SessionIdle-time.Second).UnixNano())
	b.want(t, 401, "GET", "/api/projects", "")
	b.want(t, 200, "POST", "/api/auth/login", loginBody(ownerEmail, goodPass))
	f.sql(t, `UPDATE sessions SET created_at = ?`, time.Now().Add(-store.SessionMax-time.Second).UnixNano())
	b.want(t, 401, "GET", "/api/projects", "")
	// A stale cookie is no guess: it never locks the client's tokens out.
	for range 20 {
		b.want(t, 401, "GET", "/api/projects", "")
	}
	if w := f.reqFrom(t, b.ip, "GET", "/api/projects", f.tokA, ""); w.Code != 200 {
		t.Fatalf("token from the same client: %d", w.Code)
	}
}

func TestCSRF(t *testing.T) {
	f := setup(t)
	b := f.setupOwner(t)
	unsafe := []route{
		{"POST", "/api/auth/login", loginBody(ownerEmail, goodPass)},
		{"POST", "/api/auth/logout", ""},
		{"POST", "/api/auth/reauth", `{"password":"` + goodPass + `"}`},
		{"PUT", "/api/me/password", `{"password":"` + goodPass + `"}`},
		{"DELETE", "/api/me/sessions", ""},
		{"POST", "/api/setup", `{}`},
		{"POST", "/api/projects", `{"name":"beta","repoUrl":"https://140.82.112.3/x/b.git"}`},
		{"PATCH", "/api/projects/alpha", `{"forkPreviewEnv":true}`},
		{"PUT", "/api/projects/alpha/env/KEY", `{"value":"x"}`},
		{"POST", "/api/projects/alpha/deploys", `{}`},
	}
	for name, change := range map[string]func(*browser){
		"no origin":      func(b *browser) { b.origin, b.site = "", "" },
		"other site":     func(b *browser) { b.origin, b.site = "https://evil.test", "cross-site" },
		"sibling app":    func(b *browser) { b.origin, b.site = "https://alpha.example.test", "same-site" },
		"sibling, old":   func(b *browser) { b.origin, b.site = "https://alpha.example.test", "" },
		"null origin":    func(b *browser) { b.origin, b.site = "null", "" },
		"plain http":     func(b *browser) { b.origin, b.site = "http://api.example.test", "" },
		"other port":     func(b *browser) { b.origin, b.site = apiOrigin+":8443", "" },
		"rebound host":   func(b *browser) { b.origin, b.host, b.site = "https://evil.test", "evil.test", "same-origin" },
		"origin forgery": func(b *browser) { b.site = "same-site" },
	} {
		x := *b
		change(&x)
		for _, rt := range unsafe {
			if w := x.do(t, rt.method, rt.path, rt.body); w.Code != 403 || !strings.Contains(w.Body.String(), "cross-origin") {
				t.Errorf("%s: %s %s: %d %s", name, rt.method, rt.path, w.Code, w.Body)
			}
		}
	}
	b.want(t, 200, "GET", "/api/me", "") // nothing above signed the owner out
	// Loopback without TLS is ours too, on any port.
	b.host, b.origin = "localhost:7070", "http://localhost:7070"
	b.want(t, 200, "PATCH", "/api/projects/alpha", `{"forkPreviewEnv":true}`)
	b.origin = "http://localhost:3000"
	b.want(t, 403, "PATCH", "/api/projects/alpha", `{"forkPreviewEnv":true}`)
}

// TestForeignPagesReachNoRoute walks every registered route, so a new one
// cannot miss the check. A sibling app at <project>.<base> is the same site:
// its requests carry the session cookie, and telling 200 from 404 would show
// it which names exist.
func TestForeignPagesReachNoRoute(t *testing.T) {
	f := setup(t)
	b := f.setupOwner(t)
	wildcard := regexp.MustCompile(`\{[^}]+\}`)
	patterns := slices.Concat(f.s.mux.patterns, f.s.authMux.patterns)
	if len(patterns) < 60 {
		t.Fatalf("only %d routes", len(patterns))
	}
	hostile := map[string]string{"same-site": "https://alpha2.example.test", "cross-site": "https://evil.test"}
	refused := func(w *httptest.ResponseRecorder) bool {
		return w.Code == 403 && strings.Contains(w.Body.String(), "cross-origin")
	}
	for _, p := range patterns {
		method, path, ok := strings.Cut(p, " ")
		if !ok {
			method, path = "GET", "/api/no-such-route" // the default deny
		}
		path = strings.ReplaceAll(path, "{name}", "alpha")
		path = wildcard.ReplaceAllString(path, "1")
		methods := []string{method}
		if method == "GET" {
			methods = append(methods, "HEAD")
		}
		for _, m := range methods {
			for site, origin := range hostile {
				// Browsers send no Origin with a plain GET, such as an image.
				for _, o := range []string{origin, ""} {
					x := *b
					x.site, x.origin = site, o
					if w := x.do(t, m, path, "{}"); !refused(w) {
						t.Errorf("%s %s from %s %q: %d %s", m, path, site, o, w.Code, w.Body)
					}
				}
			}
		}
		if method != "GET" {
			continue
		}
		// Our own pages, an address typed by hand and older browsers go on.
		for _, site := range []string{"same-origin", "none", ""} {
			x := *b
			x.site, x.origin = site, ""
			if w := x.do(t, method, path, ""); refused(w) {
				t.Errorf("%s %s from %q: refused", method, path, site)
			}
		}
		r := httptest.NewRequest(method, path, nil)
		r.RemoteAddr = b.ip
		r.Header.Set("Authorization", "Bearer "+f.tokA)
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		w := httptest.NewRecorder()
		f.s.ServeHTTP(w, r)
		if refused(w) {
			t.Errorf("%s %s with a token: refused", method, path)
		}
	}

	// A log stream opened by the dashboard still works.
	logs := "/api/deploys/" + f.depA.ID + "/logs"
	b.origin = ""
	if w := b.want(t, 200, "GET", logs+"?follow=1", ""); w.Body.Len() == 0 {
		t.Error("empty log stream")
	}
	// Pages of the dashboard may be opened from anywhere, as GitHub does
	// after a login. They are the same for everyone.
	f.s.Web = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	b.site = "cross-site"
	for _, p := range []string{"/", "/auth/github?code=x&state=y", "/assets/app.js", "/projects/alpha"} {
		b.want(t, 200, "GET", p, "")
	}
	b.want(t, 403, "GET", "/api/projects", "")
}

func TestLoginFailures(t *testing.T) {
	f := setup(t)
	b := f.setupOwner(t)
	x := f.browser()
	unknown := x.want(t, 401, "POST", "/api/auth/login", loginBody("nobody@example.test", goodPass)).Body.String()
	wrong := x.want(t, 401, "POST", "/api/auth/login", loginBody(ownerEmail, "wrong password here")).Body.String()
	if unknown != wrong {
		t.Fatalf("unknown account %q, wrong password %q", unknown, wrong)
	}
	x.want(t, 401, "POST", "/api/auth/login", loginBody(ownerEmail, strings.Repeat("a", maxPassword+1)))
	if x.cookie != "" {
		t.Fatal("a failed login set a cookie")
	}
	if w := b.want(t, 200, "GET", "/api/audit", ""); !strings.Contains(w.Body.String(), `"auth:failed"`) || !strings.Contains(w.Body.String(), `"auth:login"`) || !strings.Contains(w.Body.String(), `"auth:setup"`) {
		t.Fatalf("audit: %s", w.Body)
	}
}

func TestLoginRateLimits(t *testing.T) {
	f := setup(t)
	f.setupOwner(t) // one attempt on the account
	limited := func(ip func(int) string, email func(int) string, n int) int {
		for i := range n {
			b := f.browser()
			b.ip = ip(i)
			if b.do(t, "POST", "/api/auth/login", loginBody(email(i), "wrong password here")).Code == 429 {
				return i
			}
		}
		return n
	}
	// One account from many addresses.
	n := limited(func(i int) string { return "198.51.100." + string(rune('0'+i%10)) + ":1" }, func(int) string { return ownerEmail }, 20)
	if n > loginAccountBurst {
		t.Fatalf("account limit after %d", n)
	}
	// Even the right password waits then, from anywhere.
	b := f.browser()
	b.ip = "203.0.113.77:1"
	b.want(t, 429, "POST", "/api/auth/login", loginBody(ownerEmail, goodPass))
	// Many accounts from one address.
	n = limited(func(int) string { return "203.0.113.5:1" }, func(i int) string { return strings.Repeat("x", i+1) + "@example.test" }, 60)
	if n < loginIPBurst || n > loginIPBurst+2 {
		t.Fatalf("client limit after %d", n)
	}
}

func TestReauthLimited(t *testing.T) {
	f := setup(t)
	b := f.setupOwner(t)
	for i := range loginAccountBurst + 1 {
		w := b.do(t, "POST", "/api/auth/reauth", `{"password":"wrong password here"}`)
		if w.Code == 429 {
			return
		}
		if w.Code != 401 {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
	}
	t.Fatal("re-auth is not limited")
}

func TestReauthGates(t *testing.T) {
	f := setup(t)
	b := f.setupOwner(t)
	gated := []route{
		{"POST", "/api/tokens", `{"actions":["projects:read"]}`},
		{"PUT", "/api/me/password", `{"password":"another good password"}`},
	}
	for _, rt := range gated { // a login alone is not a re-auth
		if w := b.want(t, 403, rt.method, rt.path, rt.body); !strings.Contains(w.Body.String(), `"code":"reauth"`) {
			t.Fatalf("%s: %s", rt.path, w.Body)
		}
	}
	b.reauth(t)
	f.sql(t, `UPDATE sessions SET reauth_at = ?`, time.Now().Add(-reauthWindow-time.Second).UnixNano())
	for _, rt := range gated {
		b.want(t, 403, rt.method, rt.path, rt.body)
	}
	b.reauth(t)
	b.want(t, 201, gated[0].method, gated[0].path, gated[0].body)
	other := f.browser()
	other.want(t, 200, "POST", "/api/auth/login", loginBody(ownerEmail, goodPass))
	b.want(t, 204, gated[1].method, gated[1].path, gated[1].body)
	other.want(t, 401, "GET", "/api/me", "") // a new password ends every other session
	b.want(t, 200, "GET", "/api/me", "")
	other.want(t, 401, "POST", "/api/auth/login", loginBody(ownerEmail, goodPass))
	other.want(t, 200, "POST", "/api/auth/login", loginBody(ownerEmail, "another good password"))
	b.want(t, 204, "DELETE", "/api/me/sessions", "")
	other.want(t, 401, "GET", "/api/me", "")
}

// Every route that names a project, deploy or token answers a session of
// another team as it answers that team's token.
func TestSessionAuthzCrossTeam(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	b := f.user(t, "b@example.test", f.teamB, store.RoleOwner)
	b.reauth(t)
	routes := append(projectRoutes(f.a, f.depA), route{"DELETE", "/api/tokens/" + f.tokAID, ""})
	for _, rt := range append(routes, ownerRoutes()...) {
		b.want(t, 404, rt.method, rt.path, rt.body)
	}
	if w := b.want(t, 200, "GET", "/api/projects", ""); strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("team B lists %s", w.Body)
	}
	// Naming a team one is not in does not help, whether or not it exists.
	for _, team := range []string{store.DefaultTeam, "tm_nope"} {
		b.team = team
		if w := b.want(t, 404, "GET", "/api/projects", ""); !strings.Contains(w.Body.String(), "team not found") {
			t.Fatal(w.Body)
		}
	}
}

func TestSessionTeamChoice(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	b := f.user(t, "two@example.test", f.teamB, store.RoleOwner)
	f.sql(t, `INSERT INTO memberships (user_id, team_id, role, created_at) VALUES ('u_two@example.test', 'default', 'member', 2)`)
	b.want(t, 400, "GET", "/api/projects", "")
	b.team = store.DefaultTeam
	if w := b.want(t, 200, "GET", "/api/projects", ""); !strings.Contains(w.Body.String(), "alpha") {
		t.Fatal(w.Body)
	}
	b.want(t, 403, "GET", "/api/audit", "") // a member there
	b.team = f.teamB
	b.want(t, 200, "GET", "/api/audit", "") // the owner here
}

func TestMemberRole(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	b := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	b.want(t, 200, "GET", "/api/projects", "")
	b.want(t, 204, "PUT", "/api/projects/alpha/env/KEY", `{"value":"x"}`)
	for _, rt := range append(ownerRoutes(), route{"GET", "/api/audit", ""}) {
		b.want(t, 403, rt.method, rt.path, rt.body)
	}
	b.reauth(t)
	b.want(t, 403, "POST", "/api/tokens", `{"actions":["audit:read"]}`)
	b.want(t, 403, "POST", "/api/tokens", `{"actions":["settings:admin"]}`)

	// A member, by session or by token, revokes only tokens they made.
	w := b.want(t, 201, "POST", "/api/tokens", `{"actions":["tokens:create","projects:read"]}`)
	var mine struct{ ID, Token string }
	if err := json.Unmarshal(w.Body.Bytes(), &mine); err != nil {
		t.Fatal(err)
	}
	b.want(t, 404, "DELETE", "/api/tokens/"+f.tokAID, "")
	if w := f.req(t, "DELETE", "/api/tokens/"+f.tokAID, mine.Token, ""); w.Code != 404 {
		t.Fatalf("member's token revokes the admin token: %d", w.Code)
	}
	if w := f.req(t, "GET", "/api/projects", f.tokA, ""); w.Code != 200 {
		t.Fatalf("admin token: %d", w.Code)
	}
	b.want(t, 204, "DELETE", "/api/tokens/"+mine.ID, "")
}

// A token a user made follows the user's role, and dies with the membership;
// so does a token made with that token.
func TestUserTokenFollowsMembership(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	b := f.user(t, "o2@example.test", store.DefaultTeam, store.RoleOwner)
	b.reauth(t)
	var out struct {
		Token     string
		ExpiresAt time.Time
	}
	mint := func(body []byte) string {
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		return out.Token
	}
	tok := mint(b.want(t, 201, "POST", "/api/tokens", `{"actions":["audit:read","projects:read","tokens:create"],"ttlDays":365}`).Body.Bytes())
	if d := time.Until(out.ExpiresAt); d < 364*24*time.Hour {
		t.Fatalf("ttl capped to %s", d)
	}
	w := f.req(t, "POST", "/api/tokens", tok, `{"actions":["audit:read"]}`)
	child := mint(w.Body.Bytes())
	code := func(tok, path string) int { return f.req(t, "GET", path, tok, "").Code }
	if a, c := code(tok, "/api/audit"), code(child, "/api/audit"); a != 200 || c != 200 {
		t.Fatalf("as owner: %d %d", a, c)
	}
	f.sql(t, `UPDATE memberships SET role = 'member' WHERE user_id = 'u_o2@example.test'`)
	if a, c, p := code(tok, "/api/audit"), code(child, "/api/audit"), code(tok, "/api/projects"); a != 403 || c != 403 || p != 200 {
		t.Fatalf("as member: %d %d %d", a, c, p)
	}
	f.sql(t, `DELETE FROM memberships WHERE user_id = 'u_o2@example.test'`)
	if a, c := code(tok, "/api/projects"), code(child, "/api/audit"); a != 401 || c != 401 {
		t.Fatalf("after leaving: %d %d", a, c)
	}
	b.want(t, 404, "GET", "/api/projects", "")
}

// An admin token holds actions added later; nobody can grant "*".
func TestAdminTokenWildcard(t *testing.T) {
	f := setup(t)
	for _, a := range allActions {
		if !slices.Contains(effectiveActions(store.Token{Actions: AllActions()}), a) {
			t.Errorf("admin token lacks %s", a)
		}
	}
	if w := f.req(t, "POST", "/api/tokens", f.tokA, `{"actions":["*"]}`); w.Code != 400 {
		t.Fatalf("minting *: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "POST", "/api/tokens", f.tokA, `{"actions":["settings:admin"]}`); w.Code != 201 {
		t.Fatalf("minting a named action: %d %s", w.Code, w.Body)
	}
	// Account routes need a user, whatever the token.
	for _, rt := range []route{{"GET", "/api/me", ""}, {"PUT", "/api/me/password", `{"password":"another good password"}`}, {"POST", "/api/auth/reauth", `{}`}} {
		if w := f.req(t, rt.method, rt.path, f.tokA, rt.body); w.Code != 403 {
			t.Errorf("%s %s with a token: %d", rt.method, rt.path, w.Code)
		}
	}
}

// blockingLogs streams nothing until its context ends.
type blockingLogs struct{}

func (blockingLogs) Logs(ctx context.Context, _ string, _ bool, _ io.Writer) error {
	<-ctx.Done()
	return nil
}

func TestLogStreamEndsWithSession(t *testing.T) {
	f := setup(t)
	f.s.authRecheck = 10 * time.Millisecond
	f.s.logs = blockingLogs{}
	b := f.setupOwner(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		x := *b
		x.do(t, "GET", "/api/deploys/"+f.depA.ID+"/logs?follow=1", "")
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

// A login verified with a password that then changes gets no session.
func TestLoginRacesPasswordChange(t *testing.T) {
	f := setup(t)
	b := f.setupOwner(t)
	old, err := f.st.UserByEmail(ownerEmail) // what login holds once the old password checked out
	if err != nil {
		t.Fatal(err)
	}
	b.reauth(t)
	b.want(t, 204, "PUT", "/api/me/password", `{"password":"another good password"}`)

	r := httptest.NewRequest("POST", "/api/auth/login", nil)
	w := httptest.NewRecorder()
	f.s.startSession(w, r, old, "password")
	if w.Code != 401 || len(w.Result().Cookies()) != 0 {
		t.Fatalf("%d %s %v", w.Code, w.Body, w.Result().Cookies())
	}
	if _, err := f.st.CreateSession(old.ID, old.PasswordHash, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("session with the old hash: %v", err)
	}
	b.want(t, 200, "GET", "/api/me", "")
}

// A failed login leaves the same trace whether or not the account exists, and
// an over-long password is refused before anyone looks.
func TestFailedLoginsLookAlike(t *testing.T) {
	f := setup(t)
	b := f.setupOwner(t)
	entries := func(email, pw string) (n int) {
		before, _ := f.st.ListAudit(store.DefaultTeam, 100)
		f.browser().want(t, 401, "POST", "/api/auth/login", loginBody(email, pw))
		after, _ := f.st.ListAudit(store.DefaultTeam, 100)
		return len(after) - len(before)
	}
	for _, email := range []string{ownerEmail, "nobody@example.test"} {
		if n := entries(email, "wrong password here"); n != 1 {
			t.Errorf("%s: %d entries", email, n)
		}
		if n := entries(email, strings.Repeat("a", maxPassword+1)); n != 0 {
			t.Errorf("%s, over-long: %d entries", email, n)
		}
	}
	if s := b.want(t, 200, "GET", "/api/audit", "").Body.String(); strings.Contains(s, "nobody@") {
		t.Fatalf("typed address in the audit log: %s", s)
	}
}

// A user in no team still leaves a trace, where the box owner sees it.
func TestTeamlessLoginAudited(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	f.user(t, "gone@example.test", f.teamB, store.RoleMember)
	f.sql(t, `DELETE FROM memberships WHERE user_id = 'u_gone@example.test'`)
	f.browser().want(t, 200, "POST", "/api/auth/login", loginBody("gone@example.test", goodPass))
	es, err := f.st.ListAudit(store.DefaultTeam, 1)
	if err != nil || es[0].Actor != "u_gone@example.test" || es[0].Action != "auth:login" {
		t.Fatalf("%+v %v", es, err)
	}
}

// Using up the public login limit does not stop a signed in user's re-auth,
// and signing out is never limited.
func TestReauthHasItsOwnLimit(t *testing.T) {
	f := setup(t)
	b := f.setupOwner(t)
	x := f.browser()
	for x.do(t, "POST", "/api/auth/login", loginBody(ownerEmail, "wrong password here")).Code != 429 {
	}
	for range loginIPBurst + 1 {
		x.do(t, "POST", "/api/auth/login", loginBody("a@example.test", "wrong password here"))
	}
	b.reauth(t)
	b.want(t, 204, "POST", "/api/auth/logout", "")
}

// late opens a request on a real connection, sends its headers and half its
// body, runs meanwhile, then sends the rest and returns the answer.
func (b *browser) late(t *testing.T, method, path, body string, meanwhile func()) int {
	t.Helper()
	srv := httptest.NewServer(b.f.s)
	defer srv.Close()
	pr, pw := io.Pipe()
	r, err := http.NewRequest(method, srv.URL+path, pr)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(srv.URL)
	r.Header.Set("Origin", "http://"+u.Host)
	r.Header.Set("Cookie", sessionCookie+"="+b.cookie)
	if b.team != "" {
		r.Header.Set("X-Hanrel-Team", b.team)
	}
	code := make(chan int, 1)
	go func() {
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Error(err)
			code <- 0
			return
		}
		_ = resp.Body.Close()
		code <- resp.StatusCode
	}()
	_, _ = io.WriteString(pw, body[:len(body)/2])
	time.Sleep(100 * time.Millisecond) // the server has read the headers and authenticated once
	meanwhile()
	_, _ = io.WriteString(pw, body[len(body)/2:])
	_ = pw.Close()
	return <-code
}

// Holding a request open does not keep the rights its caller had.
func TestHeldRequestsAuthorizeLate(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	b := f.user(t, "o2@example.test", store.DefaultTeam, store.RoleOwner)
	b.reauth(t)
	if c := b.late(t, "PUT", "/api/projects/alpha/env/KEY", `{"value":"x"}`, func() {}); c != 204 {
		t.Fatalf("a slow request: %d", c)
	}
	remove := func() { f.sql(t, `DELETE FROM memberships WHERE user_id = 'u_o2@example.test'`) }
	if c := b.late(t, "PUT", "/api/projects/alpha/env/KEY", `{"value":"y"}`, remove); c != 404 {
		t.Fatalf("env write after removal: %d", c)
	}
	signOut := func() { f.sql(t, `DELETE FROM sessions WHERE user_id = 'u_o2@example.test'`) }
	if c := b.late(t, "PUT", "/api/me/password", `{"password":"attacker password"}`, signOut); c != 401 {
		t.Fatalf("password change after the session ended: %d", c)
	}
	f.browser().want(t, 200, "POST", "/api/auth/login", loginBody("o2@example.test", goodPass))
}

func TestSlowBodyTimesOut(t *testing.T) {
	defer func(d time.Duration) { bodyTimeout = d }(bodyTimeout)
	bodyTimeout = 50 * time.Millisecond
	f := setup(t)
	b := f.setupOwner(t)
	if c := b.late(t, "PUT", "/api/projects/alpha/env/KEY", `{"value":"x"}`, func() { time.Sleep(200 * time.Millisecond) }); c != 400 {
		t.Fatalf("slow body: %d", c)
	}
}
