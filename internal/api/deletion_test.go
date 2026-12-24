package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/data/datatest"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/deploy/deploytest"
	"github.com/blameharry/hanrel/internal/store"
)

// full gives p one of everything a project can have.
func full(t *testing.T, f fixture, p store.Project) store.Database {
	t.Helper()
	base := "/api/projects/" + p.Name
	do := func(want int, method, path, body string) {
		t.Helper()
		if w := f.req(t, method, path, f.tokA, body); w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		f.s.Wait()
	}
	db := mkDatabase(t, f, p)
	do(201, "POST", base+"/services", `{"name":"jobs","type":"worker","config":{"diskPath":"/data"}}`)
	do(204, "PUT", base+"/env/API_TOKEN", `{"value":"not-a-real-one"}`)
	do(204, "PUT", base+"/services/jobs/service-links/WEB", `{"service":"web"}`)
	do(204, "PUT", base+"/services/web/service-links/SELF", `{"service":"web","property":"host"}`)
	do(201, "POST", base+"/domains", `{"host":"www.`+p.Name+`.org"}`)
	do(202, "POST", base+"/deploys", `{}`)
	do(202, "POST", base+"/services/jobs/deploys", `{}`)
	r := f.d.Runner.(*deploytest.Runner) // one that did not come up, whose last output is kept
	r.SetHealthErr(errors.New("not healthy"))
	failed, err := f.d.Deploy(t.Context(), p.ID, "main")
	r.SetHealthErr(nil)
	if err == nil || !deploy.HasRuntimeLog(f.d.DataDir, failed.ID) {
		t.Fatalf("a failed start kept no output: %v", err)
	}
	deps, err := f.d.PreparePreview(t.Context(), p.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: "feature"}, SHA: strings.Repeat("a", 40)})
	if err != nil {
		t.Fatal(err)
	}
	for _, dep := range deps {
		if _, err := f.d.Execute(t.Context(), dep); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := f.st.CreateToken(store.Token{TeamID: p.TeamID, ProjectID: p.ID, Actions: []string{"deploys:create"}}); err != nil {
		t.Fatal(err)
	}
	do(202, "POST", base+"/databases/main/backups", "")
	f.s.Data.Wait()
	return db
}

// ids returns the ID of everything p has a row for.
func ids(t *testing.T, f fixture, p store.Project) []string {
	t.Helper()
	got := pairs(t, f, `SELECT 'services', id FROM services WHERE project_id = ?1 UNION ALL SELECT 'deploys', id FROM deploys WHERE project_id = ?1
UNION ALL SELECT 'previews', id FROM previews WHERE project_id = ?1 UNION ALL SELECT 'databases', id FROM databases WHERE project_id = ?1
UNION ALL SELECT 'tokens', id FROM tokens WHERE project_id = ?1`, p.ID)
	if len(got) != 5 {
		t.Fatalf("the project lacks something: %v", got)
	}
	out := []string{p.ID}
	for _, x := range got {
		out = append(out, x...)
	}
	return out
}

// pairs runs a query of two columns and groups the second by the first.
func pairs(t *testing.T, f fixture, query string, args ...any) map[string][]string {
	t.Helper()
	rows, err := raw(t, f).Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		out[k] = append(out[k], v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func raw(t *testing.T, f fixture) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.d.DataDir, "hanrel.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// mentions returns every "table: value" of the whole database that names one
// of ids, whatever the column: a table added later is searched too. The audit
// log is history, and kept backups are checked on their own.
func mentions(t *testing.T, f fixture, ids []string) []string {
	t.Helper()
	db := raw(t, f)
	cols := pairs(t, f, `SELECT m.name, c.name FROM sqlite_schema m, pragma_table_info(m.name) c WHERE m.type = 'table' AND m.name NOT IN ('audit', 'backups', 'backup_targets', 'sqlite_sequence')`)
	if len(cols) < 25 {
		t.Fatalf("only %d tables", len(cols))
	}
	var out []string
	for table, cs := range cols {
		for _, c := range cs {
			for _, id := range ids {
				var n int
				if err := db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE CAST(`+c+` AS TEXT) LIKE '%' || ? || '%'`, id).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n > 0 {
					out = append(out, table+"."+c+": "+id)
				}
			}
		}
	}
	return out
}

// onDocker returns what either fake runner still has that names one of ids.
func onDocker(t *testing.T, r *deploytest.Runner, dr *datatest.Runner, ids []string) []string {
	t.Helper()
	vols, err := r.Volumes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	more, err := dr.VolumeNames(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	names := r.ContainerNames()
	slices.Sort(names)
	have := slices.Concat(vols, more, names)
	for _, id := range ids {
		if st := dr.State("hanrel-" + id); st != "gone" {
			have = append(have, "hanrel-"+id+" "+st)
		}
	}
	return slices.DeleteFunc(have, func(name string) bool {
		return !slices.ContainsFunc(ids, func(id string) bool { return strings.Contains(name, id) })
	})
}

func files(t *testing.T, dir string, ids []string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
		if err == nil && slices.ContainsFunc(ids, func(id string) bool { return strings.Contains(filepath.Base(path), id) }) {
			out = append(out, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func deletable(t *testing.T) (fixture, *deploytest.Runner, *datatest.Runner) {
	t.Helper()
	f := setup(t)
	dr := withData(t, f)
	f.d.Data = f.s.Data
	return f, f.d.Runner.(*deploytest.Runner), dr
}

func TestDeleteProject(t *testing.T) {
	f, r, dr := deletable(t)
	var dropped []build.Scope
	f.s.DropBuilder = func(_ context.Context, s build.Scope) error { dropped = append(dropped, s); return nil }
	var erased []string
	f.s.EraseCert = func(h string) error { erased = append(erased, h); return nil }
	db := full(t, f, f.a)
	full(t, f, f.a2)
	mine, theirs := ids(t, f, f.a), ids(t, f, f.a2)
	if len(onDocker(t, r, dr, mine)) < 5 || len(files(t, f.d.DataDir, mine)) == 0 {
		t.Fatalf("the test sees too little: %v", onDocker(t, r, dr, mine))
	}
	theirRows, theirThings := mentions(t, f, theirs), onDocker(t, r, dr, theirs)
	slices.Sort(theirRows)
	slices.Sort(theirThings)

	for _, q := range []string{"", "?confirm=alpha2"} {
		if w := f.req(t, "DELETE", "/api/projects/alpha"+q, f.tokA, ""); w.Code != 400 {
			t.Fatalf("not confirmed: %d %s", w.Code, w.Body)
		}
	}
	w := f.req(t, "DELETE", "/api/projects/alpha?confirm=alpha", f.tokA, "")
	if w.Code != 202 || !strings.Contains(w.Body.String(), `"deleting":true`) {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	f.s.Data.Wait()
	if w := f.req(t, "GET", "/api/projects/alpha/services", f.tokA, ""); w.Code != 404 {
		p, _ := f.st.ProjectByID(f.a.ID)
		t.Fatalf("still there: %d %s %q", w.Code, w.Body, p.DeleteError)
	}
	if got := mentions(t, f, mine); len(got) != 0 {
		t.Errorf("rows left: %v", got)
	}
	if got := onDocker(t, r, dr, mine); len(got) != 0 {
		t.Errorf("left in Docker: %v", got)
	}
	if got := files(t, f.d.DataDir, mine); len(got) != 0 {
		t.Errorf("files left: %v", got)
	}
	for _, h := range []string{"alpha.example.test", "www.alpha.org"} {
		if f.d.Router.Has(h) {
			t.Errorf("%s is still served", h)
		}
	}
	if !slices.Contains(erased, "alpha.example.test") || slices.ContainsFunc(erased, func(h string) bool { return strings.Contains(h, "alpha2") }) {
		t.Errorf("certificates erased: %v", erased)
	}
	if !slices.Equal(dropped, []build.Scope{{Kind: build.ScopePreview, ID: f.a.ID}}) { // the team has other projects
		t.Errorf("builders dropped: %v", dropped)
	}

	// The other project is as it was, and serves.
	gotRows, gotThings := mentions(t, f, theirs), onDocker(t, r, dr, theirs)
	slices.Sort(gotRows)
	slices.Sort(gotThings)
	if !slices.Equal(gotRows, theirRows) || !slices.Equal(gotThings, theirThings) || !f.d.Router.Has("alpha2.example.test") {
		t.Errorf("the other project changed: %v, %v", gotRows, gotThings)
	}

	// The backups stay: the one made by hand and the final one, with their
	// files, under the team and the old name.
	kinds := map[string]int{}
	rows, err := raw(t, f).Query(`SELECT id, kind, team_id, project_name, database_id FROM backups WHERE project_id = ?`, f.a.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, kind, team, name, database string
		if err := rows.Scan(&id, &kind, &team, &name, &database); err != nil {
			t.Fatal(err)
		}
		kinds[kind]++
		if team != store.DefaultTeam || name != "alpha" || database != db.ID || len(files(t, f.d.DataDir, []string{id})) != 1 {
			t.Errorf("backup %s: %s %q %q", id, kind, team, name)
		}
	}
	if rows.Err() != nil || kinds["final"] != 1 || kinds["manual"] != 1 {
		t.Errorf("backups: %v %v", kinds, rows.Err())
	}

	// The name is free, and nothing of the old project comes back with it.
	if w := f.req(t, "POST", "/api/projects", f.tokA, `{"name":"alpha","repoUrl":"https://140.82.112.3/x/y.git"}`); w.Code != 201 {
		t.Fatalf("name not free: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "GET", "/api/projects/alpha/backups", f.tokA, ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Errorf("the new project sees the old one's backups: %d %s", w.Code, w.Body)
	}
}

// Whatever step a deletion stops at, by an error or by hanrel being killed,
// it goes on from there and ends with nothing left.
func TestDeleteProjectResumes(t *testing.T) {
	boom := errors.New("boom")
	for _, c := range []struct {
		name string
		fail func(f fixture, r *deploytest.Runner, dr *datatest.Runner) (heal func())
	}{
		{"a container that does not stop", func(_ fixture, r *deploytest.Runner, _ *datatest.Runner) func() {
			r.SetStopErr(boom)
			return func() { r.SetStopErr(nil) }
		}},
		{"a database volume that stays", func(_ fixture, _ *deploytest.Runner, dr *datatest.Runner) func() {
			dr.Fail("RemoveVolume", boom)
			return func() { dr.Fail("RemoveVolume", nil) }
		}},
		{"a certificate that stays", func(f fixture, _ *deploytest.Runner, _ *datatest.Runner) func() {
			on := true
			f.s.EraseCert = func(string) error {
				if on {
					return boom
				}
				return nil
			}
			return func() { on = false }
		}},
		{"a builder that stays", func(f fixture, _ *deploytest.Runner, _ *datatest.Runner) func() {
			on := true
			f.s.DropBuilder = func(context.Context, build.Scope) error {
				if on {
					return boom
				}
				return nil
			}
			return func() { on = false }
		}},
	} {
		for _, how := range []string{"asked again", "restarted"} {
			t.Run(c.name+", "+how, func(t *testing.T) {
				f, r, dr := deletable(t)
				full(t, f, f.a)
				mine := ids(t, f, f.a)
				heal := c.fail(f, r, dr)
				if w := f.req(t, "DELETE", "/api/projects/alpha?confirm=alpha", f.tokA, ""); w.Code != 202 {
					t.Fatalf("delete: %d %s", w.Code, w.Body)
				}
				f.s.Wait()
				p, err := f.st.ProjectByID(f.a.ID)
				if err != nil || !p.Deleting || p.DeleteError == "" || strings.Contains(p.DeleteError, "boom") {
					t.Fatalf("stopped: %+v %v", p, err)
				}
				// Its name is not free, and nothing starts in it.
				if w := f.req(t, "POST", "/api/projects", f.tokB, `{"name":"alpha","repoUrl":"https://140.82.112.3/x/y.git"}`); w.Code != 409 {
					t.Errorf("name taken over: %d %s", w.Code, w.Body)
				}
				if w := f.req(t, "POST", "/api/projects/alpha/deploys", f.tokA, `{}`); w.Code != 409 {
					t.Errorf("deploy: %d %s", w.Code, w.Body)
				}
				if _, err := f.d.Prepare(f.a.ID, "main"); err == nil {
					t.Error("a push deployed it")
				}
				heal()
				if how == "asked again" {
					f.req(t, "DELETE", "/api/projects/alpha?confirm=alpha", f.tokA, "")
				} else {
					if err := f.d.Restore(t.Context()); err != nil {
						t.Fatal(err)
					}
					if f.d.Router.Has("alpha.example.test") {
						t.Error("the restart served it again")
					}
					s := New(f.d, fakeLogs{})
					s.Data, s.Domains, s.EraseCert, s.DropBuilder = f.s.Data, f.s.Domains, f.s.EraseCert, f.s.DropBuilder
					if err := s.ResumeDeletes(); err != nil {
						t.Fatal(err)
					}
					s.Wait()
				}
				f.s.Wait()
				if got := slices.Concat(mentions(t, f, mine), onDocker(t, r, dr, mine), files(t, f.d.DataDir, mine)); len(got) != 0 {
					t.Errorf("left: %v", got)
				}
			})
		}
	}
}

// A final backup that fails ends the deletion with everything as it was.
func TestDeleteProjectBackupFails(t *testing.T) {
	f, r, dr := deletable(t)
	full(t, f, f.a)
	mine := ids(t, f, f.a)
	before := onDocker(t, r, dr, mine)
	dr.Fail("StartDatabase", errors.New("boom"))
	del := func(q string) store.Project {
		t.Helper()
		if w := f.req(t, "DELETE", "/api/projects/alpha?confirm=alpha"+q, f.tokA, ""); w.Code != 202 {
			t.Fatalf("delete: %d %s", w.Code, w.Body)
		}
		f.s.Wait()
		p, err := f.st.ProjectByID(f.a.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		return p
	}
	p := del("")
	if p.Deleting || !strings.Contains(p.DeleteError, "nothing was deleted") {
		t.Fatalf("after a failed backup: %+v", p)
	}
	if got := onDocker(t, r, dr, mine); !slices.Equal(got, before) || !f.d.Router.Has("alpha.example.test") {
		t.Fatalf("something was deleted: %v, was %v", got, before)
	}
	if w := f.req(t, "PUT", "/api/projects/alpha/env/K", f.tokA, `{"value":"v"}`); w.Code != 204 {
		t.Fatalf("cannot be changed: %d %s", w.Code, w.Body)
	}
	if p = del(""); p.Deleting || p.DeleteError == "" {
		t.Fatalf("the second failure: %+v", p)
	}
	if p = del("&skipFinalBackup=true"); p.ID != "" {
		t.Fatalf("without backups: %+v", p)
	}
	if got := mentions(t, f, mine); len(got) != 0 {
		t.Errorf("rows left: %v", got)
	}
}

// The Postgres that several previews share does not start any more: that holds
// up no deletion of the project, which one DELETE finishes.
func TestDeleteProjectWithDeadPreviewServer(t *testing.T) {
	f, _, dr := deletable(t)
	db := full(t, f, f.a)
	for _, b := range []string{"second", "third"} {
		pv, err := f.st.EnsurePreview(store.Preview{ProjectID: f.a.ID, Branch: b, Label: "alpha-git-" + b})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Data.PreviewConn(db, pv, "net-"+b); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Data.ReadyPreview(context.Background(), pv); err != nil {
			t.Fatal(err)
		}
	}
	mine := ids(t, f, f.a)
	dr.Fail("StartDatabase", errors.New("no space left on device"))
	if w := f.req(t, "DELETE", "/api/projects/alpha?confirm=alpha&skipFinalBackup=true", f.tokA, ""); w.Code != 202 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	if p, err := f.st.ProjectByID(f.a.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("one DELETE did not do: %q %v", p.DeleteError, err)
	}
	if got := mentions(t, f, mine); len(got) != 0 {
		t.Errorf("rows left: %v", got)
	}
}

func TestDeleteAuthz(t *testing.T) {
	f, _, _ := deletable(t)
	user := func(name, role string) (id, token string) {
		t.Helper()
		id = "u_" + name
		if _, err := raw(t, f).Exec(`INSERT INTO users (id, email, name, password_hash, created_at) VALUES (?1, ?1 || '@example.test', ?1, 'h', 1); INSERT INTO memberships VALUES (?1, 'default', ?2, 1)`, id, role); err != nil {
			t.Fatal(err)
		}
		token, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, UserID: id, Actions: AllActions()})
		if err != nil {
			t.Fatal(err)
		}
		return id, token
	}
	_, member := user("member", store.RoleMember)
	for _, c := range []struct {
		who, tok, method, path, body string
		code                         int
	}{
		{"another team", f.tokB, "DELETE", "/api/projects/alpha?confirm=alpha", "", 404},
		{"another project", f.tokScop, "DELETE", "/api/projects/alpha2?confirm=alpha2", "", 404},
		{"a member", member, "DELETE", "/api/projects/alpha?confirm=alpha", "", 403},
		{"another team", f.tokB, "PATCH", "/api/projects/alpha", `{"branch":"next"}`, 404},
		{"another project", f.tokScop, "PATCH", "/api/projects/alpha2", `{"branch":"next"}`, 404},
		{"a member", member, "PATCH", "/api/projects/alpha", `{"branch":"next"}`, 403},
		{"a token", f.tokA, "DELETE", "/api/teams/" + f.teamB + "?confirm=b", "", 403},
	} {
		if w := f.req(t, c.method, c.path, c.tok, c.body); w.Code != c.code {
			t.Errorf("%s: %s %s: %d %s", c.who, c.method, c.path, w.Code, w.Body)
		}
	}
	f.s.Wait()
	for _, id := range []string{f.a.ID, f.a2.ID} {
		if p, err := f.st.ProjectByID(id); err != nil || p.Deleting || p.Branch != "main" {
			t.Errorf("changed: %+v %v", p, err)
		}
	}
	if w := f.req(t, "PATCH", "/api/projects/alpha", member, `{"forkPreviewEnv":true}`); w.Code != 200 { // still theirs
		t.Errorf("a member's own change: %d %s", w.Code, w.Body)
	}
}

func TestChangeBranch(t *testing.T) {
	f, r, dr := deletable(t)
	full(t, f, f.a)
	pvs, err := f.st.ListPreviews(f.a.ID)
	if err != nil || len(pvs) != 1 {
		t.Fatalf("previews: %v %v", pvs, err)
	}
	live, err := f.st.LiveGroup(f.a.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"-x", "a..b", ""} {
		if w := f.req(t, "PATCH", "/api/projects/alpha", f.tokA, `{"branch":"`+bad+`"}`); w.Code != 400 || !strings.Contains(w.Body.String(), "branch: ") {
			t.Errorf("%q: %d %s", bad, w.Code, w.Body)
		}
	}
	w := f.req(t, "PATCH", "/api/projects/alpha", f.tokA, `{"branch":"feature"}`)
	var p store.Project
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.Branch != "feature" {
		t.Fatalf("branch: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	pv, err := f.st.PreviewByID(pvs[0].ID)
	if err != nil || pv.State != "closed" || len(onDocker(t, r, dr, []string{pv.ID})) != 0 {
		t.Errorf("the preview of the production branch: %+v %v %v", pv, err, onDocker(t, r, dr, []string{pv.ID}))
	}
	now, err := f.st.LiveGroup(f.a.ID, "")
	if err != nil || len(now) != len(live) || now[0].ID != live[0].ID || !f.d.Router.Has("alpha.example.test") {
		t.Errorf("production changed: %v %v", now, err)
	}
	var target string
	if err := raw(t, f).QueryRow(`SELECT target FROM audit WHERE action = 'projects:branch' ORDER BY id DESC LIMIT 1`).Scan(&target); err != nil || target != "alpha main -> feature" {
		t.Errorf("audit: %q %v", target, err)
	}
}

func TestDeleteTeam(t *testing.T) {
	f, _, _ := deletable(t)
	if _, err := raw(t, f).Exec(`INSERT INTO users (id, email, name, password_hash, created_at) VALUES ('u_o', 'o@example.test', 'o', 'h', 1), ('u_m', 'm@example.test', 'm', 'h', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw(t, f).Exec(`INSERT INTO memberships VALUES ('u_o', ?1, 'owner', 1), ('u_m', ?1, 'member', 1), ('u_o', 'default', 'owner', 1)`, f.teamB); err != nil {
		t.Fatal(err)
	}
	as := func(user, team string) store.Actor {
		t.Helper()
		_, saved, err := f.st.CreateToken(store.Token{TeamID: team, UserID: user, Actions: AllActions()})
		if err != nil {
			t.Fatal(err)
		}
		return store.Actor{TokenID: saved.ID, UserID: user, TeamID: team, Role: store.RoleOwner}
	}
	if err := f.st.DeleteTeam(as("u_m", f.teamB)); !errors.Is(err, store.ErrActor) {
		t.Fatalf("a member: %v", err)
	}
	if err := f.st.DeleteTeam(as("u_o", store.DefaultTeam)); !errors.Is(err, store.ErrDefaultTeam) {
		t.Fatalf("the box's team: %v", err)
	}
	p, err := f.st.CreateProject(store.Project{TeamID: f.teamB, Name: "beta", RepoURL: "https://140.82.112.3/x/y.git"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.DeleteTeam(as("u_o", f.teamB)); !errors.Is(err, store.ErrTeamInUse) {
		t.Fatalf("with a project: %v", err)
	}
	db := raw(t, f)
	if _, err := db.Exec(`INSERT INTO backups (id, project_id, database_id, database_name, engine, version, kind, status, local, started_at) VALUES ('bk_k', ?, 'db_x', 'main', 'postgres', '18', 'final', 'done', 1, 1)`, p.ID); err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "DELETE", "/api/projects/beta?confirm=beta", f.tokB, ""); w.Code != 202 {
		t.Fatalf("project: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	if err := f.st.DeleteTeam(as("u_o", f.teamB)); !errors.Is(err, store.ErrTeamInUse) || !strings.Contains(fmt.Sprint(err), "backups") {
		t.Fatalf("with a kept backup: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM backups`); err != nil {
		t.Fatal(err)
	}
	if err := f.st.DeleteTeam(as("u_o", f.teamB)); err != nil {
		t.Fatal(err)
	}
	if got := mentions(t, f, []string{f.teamB}); len(got) != 0 {
		t.Errorf("left: %v", got)
	}
	var users int
	if err := db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&users); err != nil || users != 2 {
		t.Errorf("accounts: %d %v", users, err)
	}
}

func TestKeptBackups(t *testing.T) {
	f, _, _ := deletable(t)
	full(t, f, f.a)
	full(t, f, f.a2)
	list := func(tok string) []store.Backup {
		t.Helper()
		w := f.req(t, "GET", "/api/backups", tok, "")
		var bs []store.Backup
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &bs) != nil || bs == nil {
			t.Fatalf("list: %d %s", w.Code, w.Body)
		}
		return bs
	}
	if got := list(f.tokA); len(got) != 0 {
		t.Fatalf("backups of living projects: %+v", got)
	}
	scoped, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, ProjectID: f.a2.ID, Actions: AllActions()})
	if err != nil {
		t.Fatal(err)
	}
	member, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: memberActions})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "DELETE", "/api/projects/alpha?confirm=alpha", f.tokA, ""); w.Code != 202 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	f.s.Data.Wait()
	bs := list(f.tokA)
	if len(bs) != 2 || bs[0].Kind != store.BackupFinal || bs[0].ProjectName != "alpha" || !bs[0].Local {
		t.Fatalf("kept: %+v", bs)
	}
	if len(list(f.tokB))+len(list(scoped)) != 0 {
		t.Fatal("another team, or a token of one project, sees them")
	}
	betaBody := `{"name":"again","engine":"postgres","restoreFrom":"` + bs[0].ID + `"}`
	if _, err := f.st.CreateProject(store.Project{TeamID: f.teamB, Name: "beta", RepoURL: "https://140.82.112.3/x/y.git"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		who, tok, method, path, body string
		code                         int
	}{
		{"another team", f.tokB, "POST", "/api/projects/beta/databases", betaBody, 404},
		{"one project", scoped, "POST", "/api/projects/alpha2/databases", betaBody, 404},
		{"a member", member, "POST", "/api/projects/alpha2/databases", betaBody, 403},
		{"another team", f.tokB, "DELETE", "/api/backups/" + bs[0].ID, "", 404},
		{"one project", scoped, "DELETE", "/api/backups/" + bs[0].ID, "", 404},
		{"a member", member, "DELETE", "/api/backups/" + bs[0].ID, "", 403},
		{"over a database", f.tokA, "POST", "/api/projects/alpha2/databases/main/restore", `{"backup":"` + bs[0].ID + `","confirm":"main"}`, 404},
		{"an owner", f.tokA, "POST", "/api/projects/alpha2/databases", betaBody, 202},
	} {
		if w := f.req(t, c.method, c.path, c.tok, c.body); w.Code != c.code {
			t.Errorf("%s: %s %s: %d %s", c.who, c.method, c.path, w.Code, w.Body)
		}
	}
	f.s.Data.Wait()
	db, err := f.st.GetDatabase(f.a2.ID, "again")
	if err != nil {
		t.Fatal(err)
	}
	// That it really loads is TestKeptBackup in internal/data: this fake cannot.
	if rs, err := f.st.ListRestores(db.ID); err != nil || len(rs) != 1 || rs[0].BackupID != bs[0].ID || rs[0].ProjectID != f.a2.ID {
		t.Errorf("restores: %+v %v", rs, err)
	}
	// One of a living project is not reached this way.
	own, err := f.st.ListBackups(f.a2.ID, "")
	if err != nil || len(own) == 0 {
		t.Fatalf("own: %v %v", own, err)
	}
	if w := f.req(t, "DELETE", "/api/backups/"+own[0].ID, f.tokA, ""); w.Code != 404 {
		t.Errorf("a living project's backup: %d %s", w.Code, w.Body)
	}
	for _, b := range bs {
		if w := f.req(t, "DELETE", "/api/backups/"+b.ID, f.tokA, ""); w.Code != 204 {
			t.Errorf("delete: %d %s", w.Code, w.Body)
		}
		if left := files(t, f.d.DataDir, []string{b.ID}); len(left) != 0 {
			t.Errorf("files left: %v", left)
		}
	}
	if got := list(f.tokA); len(got) != 0 {
		t.Errorf("still listed: %+v", got)
	}
}

// A database that says a deletion was still taking its backups may be an old
// copy put back, from before the deletion was called off: a start of hanrel
// removes nothing on its word.
func TestDeleteProjectRestartDuringBackups(t *testing.T) {
	f, r, dr := deletable(t)
	full(t, f, f.a)
	mine := ids(t, f, f.a)
	before := onDocker(t, r, dr, mine)
	if _, err := raw(t, f).Exec(`UPDATE projects SET deleting = 1, skip_final = 1 WHERE id = ?`, f.a.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.s.ResumeDeletes(); err != nil {
		t.Fatal(err)
	}
	f.s.Wait()
	p, err := f.st.ProjectByID(f.a.ID)
	if err != nil || p.Deleting || p.SkipFinal || !strings.Contains(p.DeleteError, "restarted") {
		t.Fatalf("after a restart: %+v %v", p, err)
	}
	if got := onDocker(t, r, dr, mine); !slices.Equal(got, before) {
		t.Errorf("something was deleted: %v, was %v", got, before)
	}
	if w := f.req(t, "POST", "/api/projects/alpha/deploys", f.tokA, `{}`); w.Code != 202 {
		t.Errorf("deploy: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
}
