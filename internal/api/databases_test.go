package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
		if strings.Contains(rt.path, "confirm") || strings.Contains(rt.path, "BACKUP") || strings.HasSuffix(rt.path, "/restore") {
			need = "databases:delete"
		}
		if strings.HasSuffix(rt.path, "/backup-target") && rt.method != "GET" {
			need = "backups:target" // whoever sets it receives all data
		}
		var others []string
		for _, a := range AllActions() {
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
		rt.path = strings.ReplaceAll(rt.path, "BACKUP", backup)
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
		if code := f.reqBody(t, rt.method, rt.path, plain, body); code != 404 {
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
	names, _ := r.Volumes(context.Background()) // the fake never fails
	return names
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
