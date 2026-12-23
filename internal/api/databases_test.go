package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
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
	f.s.Data = &data.Manager{Store: f.st, Runner: r, Key: f.d.Key, DataDir: f.d.DataDir}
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
		{"GET", base + "/preview-servers", ""},
		{"PATCH", base + "/databases/" + db, `{"memoryMB":512}`},
		{"GET", base + "/services/web/links", ""},
		{"PUT", base + "/services/web/links/KEY", `{"database":"` + db + `"}`},
		{"DELETE", base + "/services/web/links/KEY", ""},
		{"POST", base + "/databases/" + db + "/backups", ""},
		{"GET", base + "/databases/" + db + "/backups", ""},
		{"GET", base + "/databases/" + db + "/restores", ""},
		{"GET", base + "/backups", ""},
		{"POST", base + "/databases/" + db + "/restore", `{"backup":"BACKUP","confirm":"main"}`},
		{"DELETE", base + "/backups/BACKUP", ""},
		{"PUT", base + "/backup-target", `{"endpoint":"BUCKET","region":"r","bucket":"bucket","accessKey":"AK","secretKey":"not-a-secret"}`},
		{"GET", base + "/backup-target", ""},
		{"DELETE", base + "/backup-target", ""},
		{"GET", base + "/databases/" + db + "/volumes", ""},
		{"DELETE", base + "/databases/" + db + "/volumes/VOLUME", ""},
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
	r := withData(t, f)
	mine, theirs := mkDatabase(t, f, f.a), mkDatabase(t, f, f.a2)
	aside := data.Container(mine.ID) + "-old"
	r.AddVolume(aside)
	r.AddVolume(data.Container(theirs.ID) + "-old")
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
	if bs, err := f.st.ListBackups(f.a2.ID, ""); err != nil || len(bs) != 0 {
		t.Fatalf("a refused request made a backup: %+v %v", bs, err)
	}
	// Each route needs its own action.
	needs := map[string]string{"GET": "databases:read", "POST": "databases:write", "PATCH": "databases:write", "PUT": "databases:write"}
	for _, rt := range databaseRoutesOf(f.a, "main") {
		need := needs[rt.method]
		if rt.method == "DELETE" {
			need = "databases:write"
		}
		if strings.Contains(rt.path, "confirm") || strings.Contains(rt.path, "BACKUP") || strings.Contains(rt.path, "/volumes/") || strings.HasSuffix(rt.path, "/restore") {
			need = "databases:delete"
		}
		if strings.HasSuffix(rt.path, "/backup-target") && rt.method != "GET" {
			need = "backups:target" // whoever sets it receives all data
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
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	f.s.Data.HTTP = srv.Client()
	backup := ""
	for _, rt := range databaseRoutesOf(f.a, mine.ID) {
		f.s.Data.Wait() // the step before, in the background
		if bs, err := f.st.ListBackups(f.a.ID, ""); err == nil && len(bs) > 0 && backup == "" {
			backup = bs[0].ID
			// Another project's backup is as unreachable as a missing one, also with a token for both.
			for _, x := range []route{{"DELETE", "/api/projects/alpha2/backups/" + backup, ""}, {"POST", "/api/projects/alpha2/databases/main/restore", `{"backup":"` + backup + `","confirm":"main"}`},
				{"POST", "/api/projects/alpha2/databases", `{"name":"stolen","engine":"postgres","restoreFrom":"` + backup + `"}`}} {
				if w := f.req(t, x.method, x.path, f.tokA, x.body); w.Code != 404 {
					t.Errorf("another project's backup: %s %s: %d %s", x.method, x.path, w.Code, w.Body)
				}
			}
		}
		rt.path = strings.NewReplacer("BACKUP", backup, "VOLUME", aside).Replace(rt.path)
		rt.body = strings.NewReplacer("BACKUP", backup, "BUCKET", srv.URL).Replace(rt.body)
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
	db := mkDatabase(t, f, f.a)
	backup, err := f.st.CreateBackup(db, store.BackupManual)
	if err != nil {
		t.Fatal(err)
	}
	backup.Status = store.BackupDone
	if err := f.st.FinishBackup(backup); err != nil {
		t.Fatal(err)
	}
	for _, rt := range databaseRoutesOf(f.a, "main") {
		if rt.body == "" {
			continue
		}
		plain, saved, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: AllActions()})
		if err != nil {
			t.Fatal(err)
		}
		body := &slowBody{Reader: strings.NewReader(strings.NewReplacer("BACKUP", backup.ID, "BUCKET", "https://bucket.example").Replace(rt.body)), before: func() {
			if err := f.st.RevokeToken(store.DefaultTeam, "", saved.ID); err != nil {
				t.Error(err)
			}
		}}
		f.s.Data.HTTP = &http.Client{Transport: okTransport{}}
		if code := f.reqBody(t, rt.method, rt.path, plain, body); code != 401 { // authorized again once the body is in
			t.Errorf("%s %s: %d", rt.method, rt.path, code)
		}
	}
	if dbs, _ := f.st.ListDatabases(f.a.ID); len(dbs) != 1 || dbs[0].Config.MemoryMB != 0 {
		t.Fatalf("a revoked token changed %+v", dbs)
	}
	if _, err := f.st.GetBackupTarget(f.a.ID); err == nil {
		t.Fatal("a revoked token set a bucket")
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

// okTransport is a bucket that accepts everything.
type okTransport struct{}

func (okTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
}

func TestBackupAPI(t *testing.T) {
	f := setup(t)
	withData(t, f)
	mkDatabase(t, f, f.a)
	const p = "/api/projects/alpha"
	target := func(endpoint string) string {
		return `{"endpoint":"` + endpoint + `","region":"r","bucket":"bucket","accessKey":"AK","secretKey":"not-a-secret"}`
	}
	// SSRF: only https, only public addresses, and nothing is stored.
	for _, e := range []string{"http://s3.example.com", "https://127.0.0.1", "https://169.254.169.254", "https://localhost:9000", "https://10.1.2.3", "https://[::1]"} {
		if w := f.req(t, "PUT", p+"/backup-target", f.tokA, target(e)); w.Code != 400 || strings.Contains(w.Body.String(), "not-a-secret") {
			t.Errorf("%s: %d %s", e, w.Code, w.Body)
		}
	}
	if w := f.req(t, "GET", p+"/backup-target", f.tokA, ""); w.Code != 404 {
		t.Fatalf("a refused bucket was stored: %d %s", w.Code, w.Body)
	}
	f.s.Data.HTTP = &http.Client{Transport: okTransport{}}
	if w := f.req(t, "PUT", p+"/backup-target", f.tokA, target("https://s3.example.com")); w.Code != 204 {
		t.Fatalf("target: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "GET", p+"/backup-target", f.tokA, ""); w.Code != 200 || strings.Contains(w.Body.String(), "not-a-secret") || strings.Contains(strings.ToLower(w.Body.String()), "secret") {
		t.Fatalf("read back: %d %s", w.Code, w.Body)
	}

	entries, err := f.st.ListAudit(store.DefaultTeam, 1)
	if err != nil || entries[0].Action != "backups:target" || !strings.Contains(entries[0].Target, "endpoint=https://s3.example.com bucket=bucket") {
		t.Fatalf("audit: %+v %v", entries, err)
	}

	w := f.req(t, "POST", p+"/databases/main/backups", f.tokA, "")
	var b store.Backup
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &b) != nil || b.Kind != store.BackupManual {
		t.Fatalf("backup: %d %s", w.Code, w.Body)
	}
	f.s.Data.Wait()
	if b, _ = f.st.GetBackup(f.a.ID, b.ID); b.Status != store.BackupDone || !strings.HasPrefix(b.Remote, "https://s3.example.com/bucket/main-") {
		t.Fatalf("%+v", b)
	}
	for body, code := range map[string]int{
		`{"backup":"` + b.ID + `"}`:                     400, // not confirmed
		`{"backup":"` + b.ID + `","confirm":"yes"}`:     400,
		`{"backup":"bk_missing","confirm":"main"}`:      404,
		`{"backup":"../../hanrel.db","confirm":"main"}`: 404,
	} {
		if w := f.req(t, "POST", p+"/databases/main/restore", f.tokA, body); w.Code != code {
			t.Errorf("restore %s: %d %s", body, w.Code, w.Body)
		}
	}
	if w := f.req(t, "POST", p+"/databases", f.tokA, `{"name":"x","engine":"redis","restoreFrom":"`+b.ID+`"}`); w.Code != 400 {
		t.Errorf("a Postgres backup into Redis: %d", w.Code)
	}
	if w := f.req(t, "POST", p+"/databases", f.tokA, `{"name":"x","engine":"postgres","version":"16","restoreFrom":"`+b.ID+`"}`); w.Code != 400 {
		t.Errorf("a backup of 18 into 16: %d", w.Code)
	}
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
	const p = "/api/projects/alpha"
	target := `{"endpoint":"https://s3.example.com","region":"r","bucket":"bucket","accessKey":"AK","secretKey":"not-a-secret"}`
	for _, rt := range []route{
		{"DELETE", base + "/main?confirm=main", ""},
		{"POST", base + "/main/restore", `{"backup":"bk_x","confirm":"main"}`},
		{"DELETE", p + "/backups/bk_x", ""},
		{"DELETE", base + "/main/volumes/" + data.Container(db.ID) + "-old", ""},
		{"PUT", p + "/backup-target", target},
		{"DELETE", p + "/backup-target", ""},
	} {
		member.want(t, 403, rt.method, rt.path, rt.body)
		if w := owner.want(t, 403, rt.method, rt.path, rt.body); !strings.Contains(w.Body.String(), "reauth") {
			t.Fatalf("%s %s: not asked to confirm: %s", rt.method, rt.path, w.Body)
		}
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
	write := func(a store.Actor) error {
		_, err := f.st.ChangeDatabaseConfig(a, db, func(c *store.DatabaseConfig) error { c.MemoryMB = 1024; return nil })
		return err
	}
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

// rawExec writes beside the store, so it waits for the lock like the store does.
func rawExec(f fixture, query string) (sql.Result, error) {
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(f.d.DataDir, "hanrel.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	defer func() { _ = raw.Close() }()
	return raw.Exec(query)
}

// Only an owner who confirmed it is them shows production's data to previews,
// and a request that was held undoes nothing another one changed meanwhile.
func TestPreviewCopyIsTheOwners(t *testing.T) {
	f := setup(t)
	withData(t, f)
	db := mkDatabase(t, f, f.a)
	const base = "/api/projects/alpha/databases"
	owner := f.setupOwner(t)
	member := f.user(t, "member@example.test", store.DefaultTeam, store.RoleMember)
	const create = `{"name":"copy","engine":"postgres","services":[],"config":{"previewCopy":true}}`
	member.want(t, 403, "PATCH", base+"/main", `{"previewCopy":true}`)
	member.want(t, 403, "POST", base, create)
	if _, err := rawExec(f, `UPDATE sessions SET reauth_at = 0`); err != nil {
		t.Fatal(err)
	}
	for _, rt := range []route{{"PATCH", base + "/main", `{"previewCopy":true}`}, {"POST", base, create}} {
		if w := owner.want(t, 403, rt.method, rt.path, rt.body); !strings.Contains(w.Body.String(), "reauth") {
			t.Fatalf("%s: not asked to confirm: %s", rt.method, w.Body)
		}
	}
	owner.reauth(t)
	owner.want(t, 202, "PATCH", base+"/main", `{"previewCopy":true}`)
	owner.want(t, 202, "POST", base, create)
	member.want(t, 202, "PATCH", base+"/main", `{"memoryMB":512,"previewCopy":true}`) // it is on already
	member.want(t, 202, "PATCH", base+"/main", `{"previewCopy":false}`)

	// Others changed it between the request's read and its write.
	meanwhile(t, f, "databases:update", `UPDATE databases SET config = '{"backups":30}'`)
	member.want(t, 202, "PATCH", base+"/main", `{"memoryMB":600}`)
	if now, err := f.st.GetDatabase(f.a.ID, db.ID); err != nil || now.Config != (store.DatabaseConfig{MemoryMB: 600, Backups: 30}) {
		t.Fatalf("%+v %v", now.Config, err)
	}
	owner.want(t, 202, "PATCH", base+"/main", `{"previewCopy":true}`)
	member.want(t, 403, "PATCH", base+"/main", `{"previewCopy":true}`) // the owner turned it off since
	if now, err := f.st.GetDatabase(f.a.ID, db.ID); err != nil || now.Config.PreviewCopy {
		t.Fatalf("a member turned it back on: %+v %v", now.Config, err)
	}
	f.s.Data.Wait()
}

// A PATCH writes the fields it names into what is there when it writes.
func TestPatchKeepsWhatOthersChanged(t *testing.T) {
	f := setup(t)
	withData(t, f)
	db := mkDatabase(t, f, f.a)
	patch := func(tok, path, body string, want int) {
		t.Helper()
		if w := f.req(t, "PATCH", "/api/projects/alpha"+path, tok, body); w.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", path, body, w.Code, w.Body, want)
		}
	}
	member, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"databases:read", "databases:write"}})
	if err != nil {
		t.Fatal(err)
	}
	// The retention goes up to 30 while a request without the right to lower it
	// asks for 20, which was more than it read.
	meanwhile(t, f, "databases:update", `UPDATE databases SET config = '{"backups":30}'`)
	patch(member, "/databases/main", `{"backups":20}`, 403)
	patch(member, "/databases/main", `{"memoryMB":512}`, 202)
	if now, err := f.st.GetDatabase(f.a.ID, db.ID); err != nil || now.Config != (store.DatabaseConfig{Backups: 30, MemoryMB: 512}) {
		t.Fatalf("database: %+v %v", now.Config, err)
	}
	f.s.Data.Wait()

	web, err := f.st.PrimaryService(f.a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawExec(f, `DROP TRIGGER meanwhile`); err != nil {
		t.Fatal(err)
	}
	meanwhile(t, f, "services:update", `UPDATE services SET config = json_set(config, '$.memoryMB', 2048, '$.command', json('["a","b"]'))`)
	patch(f.tokA, "/services/"+web.Name, `{"cpuMillis":500}`, 200)
	if now, err := f.st.GetService(f.a.ID, web.ID); err != nil || now.Config.CPUMillis != 500 || now.Config.MemoryMB != 2048 || len(now.Config.Command) != 2 {
		t.Fatalf("service: %+v %v", now.Config, err)
	}
	if _, err := rawExec(f, `DROP TRIGGER meanwhile`); err != nil {
		t.Fatal(err)
	}
	meanwhile(t, f, "services:update", `UPDATE services SET managed_by = 'blueprint'`)
	patch(f.tokA, "/services/"+web.Name, `{"cpuMillis":700}`, 409)

	if _, err := rawExec(f, `DROP TRIGGER meanwhile`); err != nil {
		t.Fatal(err)
	}
	meanwhile(t, f, "projects:update", `UPDATE projects SET fork_preview_env = 1`)
	patch(f.tokA, "", `{"privateEgress":true}`, 200)
	if now, err := f.st.ProjectByID(f.a.ID); err != nil || !now.PrivateEgress || !now.ForkPreviewEnv {
		t.Fatalf("project: %+v %v", now, err)
	}
	if _, err := rawExec(f, `DROP TRIGGER meanwhile`); err != nil {
		t.Fatal(err)
	}
	meanwhile(t, f, "projects:update", `UPDATE tokens SET revoked_at = 1`)
	patch(f.tokA, "", `{"forkPreviewEnv":false}`, 403)
}

// The volumes a database set aside are listed with size and reason, and an
// owner deletes one, on record. Nothing else can be deleted that way.
func TestAsideVolumes(t *testing.T) {
	f := setup(t)
	r := withData(t, f)
	db, other := mkDatabase(t, f, f.a), mkDatabase(t, f, f.a2)
	const path = "/api/projects/alpha/databases/main/volumes"
	own, old, theirs := data.Container(db.ID), data.Container(db.ID)+"-old", data.Container(other.ID)+"-old"
	list := func() string {
		t.Helper()
		w := f.req(t, "GET", path, f.tokA, "")
		if w.Code != 200 {
			t.Fatalf("list: %d %s", w.Code, w.Body)
		}
		return strings.TrimSpace(w.Body.String())
	}
	if got := list(); got != "[]" {
		t.Fatalf("nothing is set aside: %s", got)
	}
	r.AddVolume(old)
	r.AddVolume(theirs)
	if got := list(); !strings.Contains(got, `"name":"`+old+`","reason":"unfinished","sizeBytes":4096`) || strings.Contains(got, theirs) || strings.Contains(got, `"`+own+`"`) {
		t.Fatalf("list: %s", got)
	}
	for name, want := range map[string]int{own: 409, theirs: 404, own + "-none": 404, "postgres": 404} {
		if w := f.req(t, "DELETE", path+"/"+name, f.tokA, ""); w.Code != want {
			t.Errorf("delete %s: %d %s, want %d", name, w.Code, w.Body, want)
		}
	}
	// Revoked between the request's check and the deletion.
	meanwhile(t, f, "databases:delete-volume", `UPDATE tokens SET revoked_at = 1`)
	if w := f.req(t, "DELETE", path+"/"+old, f.tokA, ""); w.Code != 403 || !slices.Contains(volumes(r), old) {
		t.Fatalf("with a revoked token: %d %s", w.Code, w.Body)
	}
	if _, err := rawExec(f, `DROP TRIGGER meanwhile`); err != nil {
		t.Fatal(err)
	}
	if _, err := rawExec(f, `UPDATE tokens SET revoked_at = NULL`); err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "DELETE", path+"/"+old, f.tokA, ""); w.Code != 204 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if v := volumes(r); slices.Contains(v, old) || !slices.Contains(v, own) || !slices.Contains(v, theirs) {
		t.Fatalf("volumes left: %v", v)
	}
	raw, err := f.st.ListAudit(f.a.TeamID, 10)
	if err != nil || !slices.ContainsFunc(raw, func(e store.AuditEntry) bool {
		return e.Action == "databases:delete-volume" && e.Target == "alpha/main volume="+old
	}) {
		t.Fatalf("audit: %+v %v", raw, err)
	}
}

// meanwhile has change happen once a request that action audits has read what
// it changes, and before it writes.
func meanwhile(t *testing.T, f fixture, action, change string) {
	t.Helper()
	if _, err := rawExec(f, "CREATE TRIGGER meanwhile AFTER INSERT ON audit WHEN NEW.action = '"+action+"' BEGIN "+change+"; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = rawExec(f, "DROP TRIGGER meanwhile") })
}

// Keeping fewer backups deletes some, so it needs the action for that, also for
// a database hanrel.yaml declares, where nothing else can change here.
func TestLowerRetention(t *testing.T) {
	f := setup(t)
	withData(t, f)
	mkDatabase(t, f, f.a)
	member, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"databases:read", "databases:write"}})
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/projects/alpha/databases/main"
	try := func(tok, body string, want int) {
		t.Helper()
		if w := f.req(t, "PATCH", path, tok, body); w.Code != want {
			t.Errorf("%s: %d %s, want %d", body, w.Code, w.Body, want)
		}
		f.s.Data.Wait()
	}
	try(member, `{"backups":6}`, 403) // the default is 7
	try(member, `{"backups":20}`, 202)
	try(member, `{"backups":0}`, 403)
	try(member, `{"memoryMB":512}`, 202)
	try(f.tokA, `{"backups":10}`, 202)
	db, err := f.st.GetDatabase(f.a.ID, "main")
	if err != nil || db.Config.Backups != 10 || db.Config.MemoryMB != 512 {
		t.Fatalf("%+v %v", db.Config, err)
	}
	if _, _, err := f.st.ApplyBlueprint(f.a.ID, "c1", []store.Declared{{Name: "web", Type: store.TypeWeb}}, nil, store.DeclaredDatabase{Name: "main", Engine: store.Postgres}); err != nil {
		t.Fatal(err)
	}
	try(f.tokA, `{"memoryMB":1024}`, 409)
	try(f.tokA, `{"backups":3,"memoryMB":1024}`, 409)
	try(member, `{"backups":3}`, 403)
	try(f.tokA, `{"backups":3}`, 202)
}
