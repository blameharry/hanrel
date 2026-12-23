package api

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

func field(t *testing.T, w *httptest.ResponseRecorder, name string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("%s: %v", w.Body, err)
	}
	s, _ := m[name].(string)
	return s
}

// linkToken is the one-time token of a link in w's url field.
func linkToken(t *testing.T, w *httptest.ResponseRecorder, page string) string {
	t.Helper()
	tok, ok := strings.CutPrefix(field(t, w, "url"), apiOrigin+"/"+page+"#")
	if !ok || len(tok) != 64 {
		t.Fatalf("url: %s", w.Body)
	}
	return tok
}

func body(kv ...string) string {
	m := map[string]string{}
	for p := range slices.Chunk(kv, 2) {
		m[p[0]] = p[1]
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// userRoutes are the routes only a signed in user may use.
func userRoutes(p store.Project) []route {
	return []route{
		{"POST", "/api/projects/" + p.Name + "/env/KEY/reveal", ""},
		{"POST", "/api/projects/" + p.Name + "/services/web/env/KEY/reveal", ""},
		{"GET", "/api/members", ""},
		{"PATCH", "/api/members/u_m@example.test", `{"role":"owner"}`},
		{"DELETE", "/api/members/u_m@example.test", ""},
		{"GET", "/api/invites", ""},
		{"POST", "/api/invites", `{"email":"n@example.test","role":"owner"}`},
		{"DELETE", "/api/invites/i_x", ""},
		{"PATCH", "/api/team", `{"name":"x"}`},
		{"POST", "/api/teams", `{"name":"x"}`},
	}
}

func TestUserRoutesRefuseTokens(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	for _, rt := range userRoutes(f.a) {
		for name, tok := range map[string]string{"admin": f.tokA, "team B": f.tokB, "scoped": f.tokScop} {
			if w := f.req(t, rt.method, rt.path, tok, rt.body); w.Code != 403 {
				t.Errorf("%s token, %s %s: %d %s", name, rt.method, rt.path, w.Code, w.Body)
			}
		}
		if w := f.req(t, rt.method, rt.path, "", rt.body); w.Code != 401 {
			t.Errorf("no credentials, %s %s: %d", rt.method, rt.path, w.Code)
		}
	}
}

func TestMemberCannotManage(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	m := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	f.user(t, "m2@example.test", store.DefaultTeam, store.RoleMember)
	m.reauth(t)
	for _, rt := range userRoutes(f.a) {
		if strings.HasSuffix(rt.path, "/reveal") || (rt.method == "GET" && rt.path == "/api/members") || rt.method == "DELETE" && strings.Contains(rt.path, "members") {
			continue
		}
		m.want(t, 403, rt.method, rt.path, rt.body)
	}
	m.want(t, 403, "DELETE", "/api/members/u_m2@example.test", "")
	m.want(t, 204, "DELETE", "/api/members/u_m@example.test", "") // leaving is theirs to do
	m.want(t, 404, "GET", "/api/projects", "")
	if w := own.want(t, 200, "GET", "/api/members", ""); strings.Contains(w.Body.String(), `"m@example.test"`) || !strings.Contains(w.Body.String(), `"m2@example.test"`) {
		t.Fatal(w.Body)
	}
}

func TestTeamsAreSeparate(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	b := f.user(t, "b@example.test", f.teamB, store.RoleOwner)
	f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	own.reauth(t)
	inv := field(t, own.want(t, 201, "POST", "/api/invites", `{"email":"n@example.test","role":"member"}`), "id")
	own.want(t, 204, "PUT", "/api/projects/alpha/env/KEY", `{"value":"topsecret"}`)
	b.reauth(t)
	for _, rt := range []route{
		{"POST", "/api/projects/alpha/env/KEY/reveal", ""},
		{"POST", "/api/projects/alpha/services/web/env/KEY/reveal", ""},
		{"PATCH", "/api/members/u_m@example.test", `{"role":"owner"}`},
		{"DELETE", "/api/members/u_m@example.test", ""},
		{"DELETE", "/api/invites/" + inv, ""},
		{"POST", "/api/teams", `{"name":"x"}`}, // box owner only
		{"POST", "/api/resets", `{"email":"owner@example.test"}`},
	} {
		b.want(t, 404, rt.method, rt.path, rt.body)
	}
	for _, p := range []string{"/api/members", "/api/invites", "/api/tokens", "/api/audit"} {
		if s := b.want(t, 200, "GET", p, "").Body.String(); strings.Contains(s, "m@example.test") || strings.Contains(s, "n@example.test") || strings.Contains(s, f.tokAID) || strings.Contains(s, ownerEmail) {
			t.Errorf("%s shows another team: %s", p, s)
		}
	}
}

func TestUserRoutesNeedReauth(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	for _, rt := range append(userRoutes(f.a), route{"POST", "/api/resets", `{"email":"owner@example.test"}`}) {
		if rt.method == "GET" {
			continue
		}
		if w := own.want(t, 403, rt.method, rt.path, rt.body); !strings.Contains(w.Body.String(), `"code":"reauth"`) {
			t.Errorf("%s %s: %s", rt.method, rt.path, w.Body)
		}
	}
}

func TestInviteNewUser(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	own.reauth(t)
	own.want(t, 409, "POST", "/api/invites", `{"email":"OWNER@example.test","role":"member"}`)
	own.want(t, 400, "POST", "/api/invites", `{"email":"n@example.test","role":"admin"}`)
	first := linkToken(t, own.want(t, 201, "POST", "/api/invites", `{"email":"n@example.test","role":"owner"}`), "invite")
	tok := linkToken(t, own.want(t, 201, "POST", "/api/invites", `{"email":"N@example.test","role":"member"}`), "invite")

	n := f.browser()
	n.want(t, 404, "POST", "/api/auth/invite", body("token", first)) // replaced
	w := n.want(t, 200, "POST", "/api/auth/invite", body("token", tok))
	if field(t, w, "email") != "n@example.test" || field(t, w, "role") != "member" {
		t.Fatal(w.Body)
	}
	n.want(t, 400, "POST", "/api/auth/invite/accept", body("token", tok, "name", "Nia", "password", "short"))
	n.want(t, 200, "POST", "/api/auth/invite/accept", body("token", tok, "name", "Nia", "password", goodPass))
	n.want(t, 200, "GET", "/api/projects", "")
	n.want(t, 403, "GET", "/api/audit", "")
	f.browser().want(t, 404, "POST", "/api/auth/invite/accept", body("token", tok, "name", "Eve", "password", goodPass)) // single use
	if w := own.want(t, 200, "GET", "/api/audit", ""); !strings.Contains(w.Body.String(), "members:join") || strings.Contains(w.Body.String(), tok) {
		t.Fatalf("audit: %s", w.Body)
	}
}

func TestInviteExistingUser(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	b := f.user(t, "b@example.test", f.teamB, store.RoleOwner)
	own.reauth(t)
	tok := linkToken(t, own.want(t, 201, "POST", "/api/invites", `{"email":"b@example.test","role":"member"}`), "invite")
	accept := body("token", tok, "name", "Eve", "password", "a password of my own")
	// The link does not tell its holder that the account exists.
	if s := own.want(t, 200, "POST", "/api/auth/invite", body("token", tok)).Body.String(); strings.Contains(s, "account") {
		t.Fatal(s)
	}
	own.want(t, 400, "POST", "/api/auth/invite/accept", body("token", tok))
	joins := func() int {
		return strings.Count(own.want(t, 200, "GET", "/api/audit", "").Body.String(), "members:join")
	}
	f.browser().want(t, 409, "POST", "/api/auth/invite/accept", accept) // never resets the account
	own.want(t, 409, "POST", "/api/auth/invite/accept", accept)         // nor joins someone else
	if n := joins(); n != 0 {
		t.Fatalf("%d joins audited for refused attempts", n)
	}
	b.want(t, 200, "POST", "/api/auth/invite/accept", accept)
	f.browser().want(t, 200, "POST", "/api/auth/login", loginBody("b@example.test", goodPass))
	b.team = store.DefaultTeam
	b.want(t, 200, "GET", "/api/projects", "")
}

func TestInviteExpiresAndDiesWithItsOwner(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	o2 := f.user(t, "o2@example.test", store.DefaultTeam, store.RoleOwner)
	o2.reauth(t)
	tok := linkToken(t, o2.want(t, 201, "POST", "/api/invites", `{"email":"n@example.test","role":"owner"}`), "invite")
	own.reauth(t)
	own.want(t, 204, "PATCH", "/api/members/u_o2@example.test", `{"role":"member"}`)
	f.browser().want(t, 404, "POST", "/api/auth/invite", body("token", tok))

	tok = linkToken(t, own.want(t, 201, "POST", "/api/invites", `{"email":"n@example.test","role":"member"}`), "invite")
	f.sql(t, `UPDATE invites SET expires_at = ?`, time.Now().Add(-time.Second).UnixNano())
	f.browser().want(t, 404, "POST", "/api/auth/invite/accept", body("token", tok, "name", "N", "password", goodPass))
	if w := own.want(t, 200, "GET", "/api/invites", ""); strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatal(w.Body)
	}
}

func TestLastOwnerStays(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	own.reauth(t)
	var me struct{ User store.User }
	if err := json.Unmarshal(own.want(t, 200, "GET", "/api/me", "").Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	own.want(t, 409, "PATCH", "/api/members/"+me.User.ID, `{"role":"member"}`)
	own.want(t, 409, "DELETE", "/api/members/"+me.User.ID, "")
	own.want(t, 200, "GET", "/api/audit", "") // still the owner
}

// Removing someone revokes their tokens for good, even if they come back.
func TestRemovedMemberTokensStayDead(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	m := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	m.reauth(t)
	tok := field(t, m.want(t, 201, "POST", "/api/tokens", `{"actions":["projects:read"],"name":"ci"}`), "token")
	own.reauth(t)
	own.want(t, 204, "DELETE", "/api/members/u_m@example.test", "")
	f.sql(t, `INSERT INTO memberships (user_id, team_id, role, created_at) VALUES ('u_m@example.test', 'default', 'member', 1)`)
	if w := f.req(t, "GET", "/api/projects", tok, ""); w.Code != 401 {
		t.Fatalf("token after rejoining: %d", w.Code)
	}
}

func TestTokenList(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	m := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	m.reauth(t)
	made := m.want(t, 201, "POST", "/api/tokens", `{"actions":["projects:read"],"name":"ci"}`)
	id, plain := field(t, made, "id"), field(t, made, "token")
	w := m.want(t, 200, "GET", "/api/tokens", "")
	if s := w.Body.String(); !strings.Contains(s, `"name":"ci"`) || strings.Contains(s, f.tokAID) || strings.Contains(s, plain) {
		t.Fatalf("member sees %s", s)
	}
	m.want(t, 404, "DELETE", "/api/tokens/"+f.tokAID, "") // not theirs
	if s := own.want(t, 200, "GET", "/api/tokens", "").Body.String(); !strings.Contains(s, id) || !strings.Contains(s, f.tokAID) || strings.Contains(s, plain) {
		t.Fatalf("owner sees %s", s)
	}
	// A project scoped token sees its project's tokens only.
	if s := f.req(t, "GET", "/api/tokens", f.tokScop, "").Body.String(); strings.Contains(s, id) || strings.Contains(s, f.tokAID) || !strings.Contains(s, f.a.ID) {
		t.Fatalf("scoped token sees %s", s)
	}
	own.want(t, 204, "DELETE", "/api/tokens/"+id, "")
	if s := own.want(t, 200, "GET", "/api/tokens", "").Body.String(); strings.Contains(s, id) {
		t.Fatalf("revoked token listed: %s", s)
	}
}

func TestEnvListRevealDelete(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	own.want(t, 204, "PUT", "/api/projects/alpha/env/KEY", `{"value":"prodvalue"}`)
	own.want(t, 204, "PUT", "/api/projects/alpha/env/KEY?environment=preview", `{"value":"previewvalue"}`)
	w := own.want(t, 200, "GET", "/api/projects/alpha/env", "")
	if got := strings.TrimSpace(w.Body.String()); got != `[{"key":"KEY","environment":"preview"},{"key":"KEY","environment":"production"}]` {
		t.Fatal(got)
	}
	own.want(t, 403, "POST", "/api/projects/alpha/env/KEY/reveal", "")
	own.reauth(t)
	if v := field(t, own.want(t, 200, "POST", "/api/projects/alpha/env/KEY/reveal", ""), "value"); v != "prodvalue" {
		t.Fatal(v)
	}
	if v := field(t, own.want(t, 200, "POST", "/api/projects/alpha/env/KEY/reveal?environment=preview", ""), "value"); v != "previewvalue" {
		t.Fatal(v)
	}
	own.want(t, 404, "POST", "/api/projects/alpha/env/NOPE/reveal", "")
	s := own.want(t, 200, "GET", "/api/audit", "").Body.String()
	if strings.Count(s, `"env:reveal"`) != 2 || strings.Contains(s, "prodvalue") || !strings.Contains(s, `"actorName":"Olive"`) {
		t.Fatalf("audit: %s", s)
	}
	own.want(t, 204, "DELETE", "/api/projects/alpha/env/KEY", "")
	own.want(t, 404, "DELETE", "/api/projects/alpha/env/KEY", "")
	if got := strings.TrimSpace(own.want(t, 200, "GET", "/api/projects/alpha/env", "").Body.String()); got != `[{"key":"KEY","environment":"preview"}]` {
		t.Fatal(got)
	}
}

func TestReset(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	list, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: allActions})
	if err != nil {
		t.Fatal(err)
	}
	const req = `{"email":"owner@example.test"}`
	if w := f.req(t, "POST", "/api/resets", list, req); w.Code != 403 { // it would make itself an owner
		t.Fatalf("listed actions: %d", w.Code)
	}
	w := f.req(t, "POST", "/api/resets", f.tokA, req)
	if w.Code != 201 {
		t.Fatalf("admin token: %d %s", w.Code, w.Body)
	}
	tok := linkToken(t, w, "reset")
	x := f.browser()
	if e := field(t, x.want(t, 200, "POST", "/api/auth/reset", body("token", tok)), "email"); e != ownerEmail {
		t.Fatal(e)
	}
	x.want(t, 400, "POST", "/api/auth/reset/accept", body("token", tok, "password", "short"))
	x.want(t, 204, "POST", "/api/auth/reset/accept", body("token", tok, "password", "another good password"))
	x.want(t, 404, "POST", "/api/auth/reset/accept", body("token", tok, "password", goodPass))
	own.want(t, 401, "GET", "/api/me", "") // every session ended
	x.want(t, 401, "GET", "/api/me", "")   // and none started
	x.want(t, 200, "POST", "/api/auth/login", loginBody(ownerEmail, "another good password"))
}

func TestCreateTeam(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	own.reauth(t)
	id := field(t, own.want(t, 201, "POST", "/api/teams", `{"name":"Design"}`), "id")
	own.team = id
	if s := own.want(t, 200, "GET", "/api/projects", "").Body.String(); strings.TrimSpace(s) != "[]" {
		t.Fatal(s)
	}
	own.want(t, 204, "PATCH", "/api/team", `{"name":"Brand"}`)
	own.want(t, 404, "PUT", "/api/settings/dns", `{"provider":"cloudflare","token":"cf-token-1234567890abcdef"}`) // box settings belong to the default team
	if s := own.want(t, 200, "GET", "/api/me", "").Body.String(); !strings.Contains(s, "Brand") {
		t.Fatal(s)
	}
}

func TestAuditPages(t *testing.T) {
	f := setup(t)
	for range 3 {
		if err := f.st.Audit(store.AuditEntry{TeamID: store.DefaultTeam, Actor: "x", Action: "a", Target: "t"}); err != nil {
			t.Fatal(err)
		}
	}
	page := func(q string) []store.AuditEntry {
		var es []store.AuditEntry
		if err := json.Unmarshal(f.req(t, "GET", "/api/audit"+q, f.tokA, "").Body.Bytes(), &es); err != nil {
			t.Fatal(err)
		}
		return es
	}
	all := page("")
	if rest := page("?before=" + "2"); len(all) != 3 || len(rest) != 1 || rest[0].ID != 1 {
		t.Fatalf("%v %v", all, rest)
	}
	if w := f.req(t, "GET", "/api/audit?before=x", f.tokA, ""); w.Code != 400 {
		t.Fatal(w.Code)
	}
}

// Rights lost while a request is held open, or between its checks and its
// write, are gone when it finishes.
func TestDemotedOwnerCannotFinish(t *testing.T) {
	cases := []route{
		{"PATCH", "/api/members/u_o2@example.test", `{"role":"owner"}`},
		{"POST", "/api/resets", `{"email":"owner@example.test"}`},
		{"POST", "/api/invites", `{"email":"n@example.test","role":"owner"}`},
		{"PATCH", "/api/team", `{"name":"Mine now"}`},
		{"POST", "/api/teams", `{"name":"Mine now"}`},
	}
	for _, c := range cases {
		f := setup(t)
		f.setupOwner(t)
		b := f.user(t, "o2@example.test", store.DefaultTeam, store.RoleOwner)
		b.reauth(t)
		demote := func() { f.sql(t, `UPDATE memberships SET role = 'member' WHERE user_id = 'u_o2@example.test'`) }
		if code := b.late(t, c.method, c.path, c.body, demote); code != 403 {
			t.Errorf("%s %s finished after a demotion: %d", c.method, c.path, code)
		}
	}
}

// The store refuses on its own, however late the demotion comes.
func TestPrivilegedWritesCheckTheirActor(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	b := f.user(t, "o2@example.test", store.DefaultTeam, store.RoleOwner)
	a := store.Actor{Session: b.cookie, UserID: "u_o2@example.test", TeamID: store.DefaultTeam, Role: store.RoleOwner}
	_, i, err := f.st.CreateInvite(a, "x@example.test", store.RoleMember)
	if err != nil {
		t.Fatal(err)
	}
	f.sql(t, `UPDATE memberships SET role = 'member' WHERE user_id = 'u_o2@example.test'`)
	admin := store.Actor{TokenID: f.tokAID, TeamID: store.DefaultTeam, Role: store.RoleOwner}
	if _, _, err := f.st.CreateReset(admin, a.UserID); err != nil {
		t.Fatalf("admin token: %v", err)
	}
	if err := f.st.RevokeToken(store.DefaultTeam, "", f.tokAID); err != nil {
		t.Fatal(err)
	}
	for name, write := range map[string]func() error{
		"role":          func() error { return f.st.SetRole(a, a.UserID, store.RoleOwner) },
		"remove":        func() error { return f.st.RemoveMember(a, a.UserID) },
		"invite":        func() error { _, _, err := f.st.CreateInvite(a, "y@example.test", store.RoleOwner); return err },
		"cancel invite": func() error { return f.st.DeleteInvite(a, i.ID) },
		"rename":        func() error { return f.st.RenameTeam(a, "x") },
		"team":          func() error { _, err := f.st.CreateTeamWithOwner(a, "x"); return err },
		"reset":         func() error { _, _, err := f.st.CreateReset(a, a.UserID); return err },
		"revoked admin": func() error { _, _, err := f.st.CreateReset(admin, a.UserID); return err },
	} {
		if err := write(); !errors.Is(err, store.ErrActor) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPasswordChangeCancelsReset(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	w := f.req(t, "POST", "/api/resets", f.tokA, `{"email":"owner@example.test"}`)
	tok := linkToken(t, w, "reset")
	es, err := f.st.ListAudit(store.DefaultTeam, 1)
	if err != nil || es[0].Action != "auth:reset_link" || es[0].Actor != f.tokAID {
		t.Fatalf("the entry should name who made the link: %+v %v", es, err)
	}
	own.reauth(t)
	own.want(t, 204, "PUT", "/api/me/password", `{"password":"another good password"}`)
	own.want(t, 404, "POST", "/api/auth/reset/accept", body("token", tok, "password", "attacker password"))
}

// Each service has its own env. The project's routes are its primary
// service's, and a service is only found inside its own project.
func TestEnvPerService(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	if _, err := f.st.CreateService(store.Service{ProjectID: f.a.ID, Name: "api", Type: store.TypeWeb}); err != nil {
		t.Fatal(err)
	}
	const alpha, api = "/api/projects/alpha", "/api/projects/alpha/services/api"
	own.want(t, 204, "PUT", alpha+"/env/KEY", `{"value":"for-web"}`)
	own.want(t, 204, "PUT", api+"/env/KEY", `{"value":"for-api"}`)
	own.want(t, 204, "PUT", api+"/env/ONLY_API", `{"value":"x"}`)
	list := func(path string) string { return strings.TrimSpace(own.want(t, 200, "GET", path, "").Body.String()) }
	const webKeys = `[{"key":"KEY","environment":"production"}]`
	if a, b := list(alpha+"/env"), list(alpha+"/services/web/env"); a != webKeys || b != webKeys {
		t.Fatalf("primary: %s, by name: %s", a, b)
	}
	if s := list(api + "/env"); s != `[{"key":"KEY","environment":"production"},{"key":"ONLY_API","environment":"production"}]` {
		t.Fatalf("api: %s", s)
	}
	own.reauth(t)
	for path, want := range map[string]string{alpha: "for-web", alpha + "/services/web": "for-web", api: "for-api"} {
		if v := field(t, own.want(t, 200, "POST", path+"/env/KEY/reveal", ""), "value"); v != want {
			t.Errorf("%s reveals %q", path, v)
		}
	}
	own.want(t, 404, "POST", alpha+"/env/ONLY_API/reveal", "")
	own.want(t, 404, "GET", "/api/projects/alpha2/services/api/env", "")
	if s := own.want(t, 200, "GET", "/api/audit", "").Body.String(); !strings.Contains(s, "alpha/api/KEY environment=production") {
		t.Fatalf("the audit log should name the service: %s", s)
	}
	own.want(t, 204, "DELETE", api+"/env/KEY", "")
	if s := list(alpha + "/env"); s != webKeys {
		t.Fatalf("deleting one service's key changed another's: %s", s)
	}
	own.want(t, 404, "DELETE", api+"/env/KEY", "")
}
