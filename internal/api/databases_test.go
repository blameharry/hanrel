package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/data"
	"github.com/blameharry/hanrel/internal/data/datatest"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

func withData(t *testing.T, f fixture) *datatest.Runner {
	t.Helper()
	r := &datatest.Runner{}
	f.s.Data = &data.Manager{Store: f.st, Runner: r, Key: f.d.Key}
	t.Cleanup(f.s.Data.Wait)
	return r
}

// databaseRoutesOf are every route that names a database of p, or the links of
// its web service. The delete is last.
func databaseRoutesOf(p store.Project, db string) []route {
	base := "/api/projects/" + p.Name
	return []route{
		{"GET", base + "/databases", ""},
		{"POST", base + "/databases", `{"name":"extra","engine":"redis"}`},
		{"GET", base + "/databases/" + db, ""},
		{"PATCH", base + "/databases/" + db, `{"memoryMB":512}`},
		{"GET", base + "/services/web/links", ""},
		{"PUT", base + "/services/web/links/KEY", `{"database":"` + db + `"}`},
		{"DELETE", base + "/services/web/links/KEY", ""},
		{"DELETE", base + "/databases/" + db + "?confirm=main", ""},
	}
}

func mkDatabase(t *testing.T, f fixture, p store.Project) store.Database {
	t.Helper()
	w := f.req(t, "POST", "/api/projects/"+p.Name+"/databases", f.tokA, `{"name":"main","engine":"postgres"}`)
	var db store.Database
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &db) != nil {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	f.s.Data.Wait()
	return db
}

func TestDatabaseAuthz(t *testing.T) {
	f := setup(t)
	withData(t, f)
	mine, theirs := mkDatabase(t, f, f.a), mkDatabase(t, f, f.a2)
	for _, ref := range []string{"main", theirs.ID} {
		for _, rt := range databaseRoutesOf(f.a2, ref) {
			for who, tok := range map[string]string{"another team": f.tokB, "another project": f.tokScop} {
				if w := f.req(t, rt.method, rt.path, tok, rt.body); w.Code != 404 {
					t.Errorf("%s: %s %s: %d %s", who, rt.method, rt.path, w.Code, w.Body)
				}
			}
		}
	}
	// A project the token may use never reaches another project's database.
	for _, rt := range databaseRoutesOf(f.a, theirs.ID) {
		if !strings.Contains(rt.path+rt.body, theirs.ID) {
			continue
		}
		if w := f.req(t, rt.method, rt.path, f.tokA, rt.body); w.Code != 404 {
			t.Errorf("wrong project: %s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
	}
	if db, err := f.st.GetDatabase(f.a2.ID, theirs.ID); err != nil || db.Status != store.DBAvailable || db.Config.MemoryMB != 0 {
		t.Fatalf("a refused request changed the database: %+v %v", db, err)
	}
	// Each route needs its own action.
	needs := map[string]string{"GET": "databases:read", "POST": "databases:write", "PATCH": "databases:write", "PUT": "databases:write"}
	for _, rt := range databaseRoutesOf(f.a, "main") {
		need := needs[rt.method]
		if rt.method == "DELETE" {
			need = "databases:write"
			if strings.Contains(rt.path, "confirm") {
				need = "databases:delete"
			}
		}
		var others []string
		for _, a := range allActions {
			if a != need {
				others = append(others, a)
			}
		}
		plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: others})
		if err != nil {
			t.Fatal(err)
		}
		if w := f.req(t, rt.method, rt.path, plain, rt.body); w.Code != 403 {
			t.Errorf("without %s: %s %s: %d", need, rt.method, rt.path, w.Code)
		}
	}
	for _, rt := range databaseRoutesOf(f.a, mine.ID) {
		if w := f.req(t, rt.method, rt.path, f.tokScop, rt.body); w.Code >= 300 {
			t.Errorf("own: %s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
	}
}

func TestDatabaseAPI(t *testing.T) {
	f := setup(t)
	if w := f.req(t, "POST", "/api/projects/alpha/databases", f.tokA, `{"name":"main","engine":"postgres"}`); w.Code != 503 {
		t.Fatalf("without a manager: %d", w.Code)
	}
	r := withData(t, f)
	db := mkDatabase(t, f, f.a)
	if db.Version != "18" || db.Status != store.DBCreating {
		t.Fatalf("created %+v", db)
	}
	for body, code := range map[string]int{
		`{"name":"main","engine":"redis"}`:                          409,
		`{"name":"web","engine":"redis"}`:                           409, // a service's name
		`{"name":"x","engine":"mysql"}`:                             400,
		`{"name":"x","engine":"redis","version":"1"}`:               400,
		`{"name":"X_","engine":"redis"}`:                            400,
		`{"name":"x","engine":"redis","config":{"memoryMB":1}}`:     400,
		`{"name":"x","engine":"redis","services":["nope"]}`:         400,
		`{"name":"x","engine":"redis","image":"evil"}`:              400,
		`{"name":"x","engine":"redis","config":{"command":["sh"]}}`: 400,
	} {
		if w := f.req(t, "POST", "/api/projects/alpha/databases", f.tokA, body); w.Code != code {
			t.Errorf("create %s: %d %s", body, w.Code, w.Body)
		}
	}
	if w := f.req(t, "POST", "/api/projects/alpha/databases", f.tokA, `{"name":"cache","engine":"redis","services":[]}`); w.Code != 202 {
		t.Fatalf("redis: %d %s", w.Code, w.Body)
	}
	f.s.Data.Wait()

	// A service that does not get the URL is named, with the reason.
	if w := f.req(t, "PUT", "/api/projects/alpha/env/REDIS_URL", f.tokA, `{"value":"redis://mine"}`); w.Code != 204 {
		t.Fatal(w.Code)
	}
	for _, c := range [][2]string{{`{"name":"second","engine":"postgres"}`, "web: DATABASE_URL is linked to database main"}, {`{"name":"third","engine":"redis"}`, "web: its env has a REDIS_URL set by hand"}} {
		w := f.req(t, "POST", "/api/projects/alpha/databases", f.tokA, c[0])
		if w.Code != 202 || !strings.Contains(w.Body.String(), c[1]) || strings.Contains(w.Body.String(), "redis://mine") {
			t.Fatalf("%s: %d %s", c[0], w.Code, w.Body)
		}
	}
	f.s.Data.Wait()
	for _, name := range []string{"second", "third"} {
		if w := f.req(t, "DELETE", "/api/projects/alpha/databases/"+name+"?confirm="+name, f.tokA, ""); w.Code != 202 {
			t.Fatal(w.Code)
		}
	}
	f.s.Data.Wait()

	// The primary service is linked to the first, and nothing to the second.
	raw, err := f.st.GetDatabase(f.a.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	pw, err := secrets.Open(f.d.Key, raw.Password)
	if err != nil {
		t.Fatal(err)
	}
	all := ""
	for _, path := range []string{"/databases", "/databases/main", "/services/web/links"} {
		w := f.req(t, "GET", "/api/projects/alpha"+path, f.tokA, "")
		if w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		all += w.Body.String()
	}
	if !strings.Contains(all, `"DATABASE_URL"`) || strings.Contains(all, "REDIS_URL") {
		t.Fatalf("links: %s", all)
	}
	if strings.Contains(all, string(pw)) || strings.Contains(strings.ToLower(all), `"password":`) || strings.Contains(all, raw.Volume) {
		t.Fatalf("the API returned a secret or an internal: %s", all)
	}

	for path, body := range map[string]string{"links/1K": `{"database":"main"}`, "links/K": `{"database":"main","property":"volume"}`} {
		if w := f.req(t, "PUT", "/api/projects/alpha/services/web/"+path, f.tokA, body); w.Code != 400 {
			t.Errorf("%s %s: %d", path, body, w.Code)
		}
	}

	// Deleting needs the name.
	for _, q := range []string{"", "?confirm=true", "?confirm=cache"} {
		if w := f.req(t, "DELETE", "/api/projects/alpha/databases/main"+q, f.tokA, ""); w.Code != 400 {
			t.Fatalf("delete%s: %d", q, w.Code)
		}
	}
	if len(volumes(r)) != 2 {
		t.Fatalf("volumes %v", volumes(r))
	}
	if w := f.req(t, "DELETE", "/api/projects/alpha/databases/main?confirm=main", f.tokA, ""); w.Code != 202 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	f.s.Data.Wait()
	if w := f.req(t, "GET", "/api/projects/alpha/databases/main", f.tokA, ""); w.Code != 404 || len(volumes(r)) != 1 {
		t.Fatalf("after delete: %d, volumes %v", w.Code, volumes(r))
	}
}

// slowBody revokes the caller's token once the request has been let in.
type slowBody struct {
	io.Reader
	before func()
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.before != nil {
		b.before()
		b.before = nil
	}
	return b.Reader.Read(p)
}

func TestDatabaseTokenRevokedDuringBody(t *testing.T) {
	f := setup(t)
	withData(t, f)
	mkDatabase(t, f, f.a)
	for _, rt := range databaseRoutesOf(f.a, "main") {
		if rt.body == "" {
			continue
		}
		plain, saved, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: AllActions()})
		if err != nil {
			t.Fatal(err)
		}
		body := &slowBody{Reader: strings.NewReader(rt.body), before: func() {
			if err := f.st.RevokeToken(store.DefaultTeam, "", saved.ID); err != nil {
				t.Error(err)
			}
		}}
		if code := f.reqBody(t, rt.method, rt.path, plain, body); code != 401 { // authorized again once the body is in
			t.Errorf("%s %s: %d", rt.method, rt.path, code)
		}
	}
	if dbs, _ := f.st.ListDatabases(f.a.ID); len(dbs) != 1 || dbs[0].Config.MemoryMB != 0 {
		t.Fatalf("a revoked token changed %+v", dbs)
	}
}

func (f fixture) reqBody(t *testing.T, method, path, token string, body io.Reader) int {
	t.Helper()
	r := httptest.NewRequest(method, path, body)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, r)
	return w.Code
}

func volumes(r *datatest.Runner) []string {
	names, _ := r.VolumeNames(context.Background()) // the fake never fails
	return names
}

// Signed in users: a member manages databases but never deletes one, and an
// owner has to have confirmed it is them. Who is demoted or removed while a
// request's body is on its way changes nothing any more.
func TestDatabaseSessions(t *testing.T) {
	f := setup(t)
	withData(t, f)
	db := mkDatabase(t, f, f.a)
	const base = "/api/projects/alpha/databases"
	owner := f.setupOwner(t)
	member := f.user(t, "member@example.test", store.DefaultTeam, store.RoleMember)
	member.want(t, 200, "GET", base, "")
	member.want(t, 202, "PATCH", base+"/main", `{"memoryMB":512}`)
	f.s.Data.Wait()
	member.want(t, 403, "DELETE", base+"/main?confirm=main", "")

	if _, err := rawExec(f, `UPDATE sessions SET reauth_at = 0`); err != nil {
		t.Fatal(err)
	}
	if w := owner.want(t, 403, "DELETE", base+"/main?confirm=main", ""); !strings.Contains(w.Body.String(), "reauth") {
		t.Fatalf("not asked to confirm: %s", w.Body)
	}
	if got, err := f.st.GetDatabase(f.a.ID, "main"); err != nil || got.Status == store.DBDeleting {
		t.Fatalf("%+v %v", got, err)
	}

	members, err := f.st.Members(store.DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	id := ""
	for _, m := range members {
		if m.Email == "member@example.test" {
			id = m.ID
		}
	}
	write := func(a store.Actor) error { return f.st.SetDatabaseConfig(a, db, store.DatabaseConfig{MemoryMB: 1024}) }
	a := store.Actor{Session: member.cookie, UserID: id, TeamID: store.DefaultTeam, Role: store.RoleMember}
	if err := write(a); err != nil {
		t.Fatalf("a member's session: %v", err)
	}
	other := a
	other.TeamID = f.teamB
	asOwner := a
	asOwner.Role = store.RoleOwner
	for what, x := range map[string]store.Actor{"in another team": other, "as an owner": asOwner} {
		if err := write(x); !errors.Is(err, store.ErrActor) {
			t.Errorf("a member wrote %s: %v", what, err)
		}
	}
	member.want(t, 204, "POST", "/api/auth/logout", "")
	if err := write(a); !errors.Is(err, store.ErrActor) {
		t.Errorf("wrote after signing out: %v", err)
	}

	owner.reauth(t)
	owner.want(t, 202, "DELETE", base+"/main?confirm=main", "")
	f.s.Data.Wait()
}

func rawExec(f fixture, query string) (sql.Result, error) {
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(f.d.DataDir, "hanrel.db"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = raw.Close() }()
	return raw.Exec(query)
}
