package store

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func require(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func open(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hanrel.db")
	s, err := Open(path)
	require(t, err == nil, "open: %v", err)
	t.Cleanup(func() { require(t, s.Close() == nil, "close") })
	return s, path
}

// primary is the ID of a project's primary service.
func primary(t *testing.T, s *Store, projectID string) string {
	t.Helper()
	svc, err := s.PrimaryService(projectID)
	require(t, err == nil, "primary service of %s: %v", projectID, err)
	return svc.ID
}

func TestProjectTeamScoped(t *testing.T) {
	s, _ := open(t)
	teamB, err := s.CreateTeam("b")
	require(t, err == nil, "create team: %v", err)
	p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "web", RepoURL: "https://github.com/a/b"})
	require(t, err == nil && p.ID != "", "create project: %v", err)

	got, err := s.GetProject(DefaultTeam, "web")
	require(t, err == nil && got.ID == p.ID, "get by name: %v", err)
	got, err = s.GetProject(DefaultTeam, p.ID)
	require(t, err == nil && got.Name == "web", "get by id: %v", err)

	_, err = s.GetProject(teamB, "web")
	require(t, errors.Is(err, ErrNotFound), "other team by name: %v", err)
	_, err = s.GetProject(teamB, p.ID)
	require(t, errors.Is(err, ErrNotFound), "other team by id: %v", err)
	list, err := s.ListProjects(teamB)
	require(t, err == nil && len(list) == 0, "other team list: %v %v", list, err)

	_, err = s.CreateProject(Project{TeamID: teamB, Name: "web", RepoURL: "https://github.com/c/d"})
	require(t, err != nil, "duplicate name in another team must fail")
	_, err = s.CreateProject(Project{TeamID: DefaultTeam, Name: "Bad_Name"})
	require(t, err != nil, "invalid name must fail")
}

func TestLiveDeploy(t *testing.T) {
	s, _ := open(t)
	p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "web", RepoURL: "https://github.com/a/b"})
	require(t, err == nil, "project: %v", err)
	d1, err := s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main", Status: "building"})
	require(t, err == nil, "d1: %v", err)
	d2, err := s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main", Status: "building"})
	require(t, err == nil, "d2: %v", err)
	d1.Status, d1.Addr = "live", "127.0.0.1:4000"
	d2.Status, d2.Error = "failed", "health check failed"
	require(t, s.UpdateDeploy(d1) == nil && s.UpdateDeploy(d2) == nil, "update")

	live, err := s.LiveDeploy(primary(t, s, p.ID))
	require(t, err == nil && live.ID == d1.ID && live.Addr == "127.0.0.1:4000", "live: %+v %v", live, err)
	list, err := s.ListDeploys(p.ID, "", 10)
	require(t, err == nil && len(list) == 2 && list[0].ID == d2.ID && list[1].ID == d1.ID, "order: %+v %v", list, err)
	all, err := s.ListLiveDeploys()
	require(t, err == nil && len(all) == 1 && all[0].ID == d1.ID, "all live: %v", err)
	got, err := s.GetDeploy(d2.ID)
	require(t, err == nil && got.Error == "health check failed", "get: %v", err)
	_, err = s.GetDeploy("nope")
	require(t, errors.Is(err, ErrNotFound), "missing deploy: %v", err)
	require(t, s.UpdateDeploy(Deploy{ID: d1.ID, Status: "bogus"}) != nil, "bad status must fail")

	d3, err := s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main", Status: "starting"})
	require(t, err == nil, "d3: %v", err)
	stuck, err := s.InterruptedDeploys()
	require(t, err == nil && len(stuck) == 1 && stuck[0].ID == d3.ID, "interrupted: %+v %v", stuck, err)
	byID, err := s.ProjectByID(p.ID)
	require(t, err == nil && byID.Name == "web", "project by id: %v", err)
	_, err = s.ProjectByID("web")
	require(t, errors.Is(err, ErrNotFound), "project by name must not match: %v", err)
}

func TestPromoteDeployAtomic(t *testing.T) {
	s, _ := open(t)
	p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "web", RepoURL: "https://github.com/a/b"})
	require(t, err == nil, "project: %v", err)
	d1, err := s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main", Status: "starting"})
	require(t, err == nil, "d1: %v", err)
	require(t, s.PromoteDeploy(d1.ID, "") == nil, "promote first")
	d2, err := s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main", Status: "starting"})
	require(t, err == nil, "d2: %v", err)

	// The second statement fails (unknown new ID): the first must roll back.
	err = s.PromoteDeploy("d_missing", d1.ID)
	require(t, errors.Is(err, ErrNotFound), "promote missing: %v", err)
	live, err := s.ListLiveDeploys()
	require(t, err == nil && len(live) == 1 && live[0].ID == d1.ID, "after failed promote: %+v %v", live, err)

	require(t, s.PromoteDeploy(d2.ID, d1.ID) == nil, "promote second")
	live, err = s.ListLiveDeploys()
	require(t, err == nil && len(live) == 1 && live[0].ID == d2.ID, "after promote: %+v %v", live, err)
	got, err := s.GetDeploy(d1.ID)
	require(t, err == nil && got.Status == "superseded", "d1: %+v %v", got, err)
}

func TestEnv(t *testing.T) {
	s, _ := open(t)
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "web", RepoURL: "https://github.com/a/b"})
	require(t, s.SetEnv(primary(t, s, p.ID), EnvProduction, "A", []byte{1}) == nil && s.SetEnv(primary(t, s, p.ID), EnvProduction, "A", []byte{2}) == nil, "set")
	require(t, s.SetEnv(primary(t, s, p.ID), EnvProduction, "1X", []byte{3}) != nil, "invalid key must fail")
	env, err := s.Env(primary(t, s, p.ID), EnvProduction)
	require(t, err == nil && len(env) == 1 && bytes.Equal(env["A"], []byte{2}), "env: %v %v", env, err)
}

func TestTokenHashedAndExpires(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hanrel.db")
	s, err := Open(path)
	require(t, err == nil, "open: %v", err)
	has, err := s.HasValidToken()
	require(t, err == nil && !has, "fresh db has tokens: %v %v", has, err)
	plain, saved, err := s.CreateToken(Token{TeamID: DefaultTeam, Actions: []string{"projects:read"}, ExpiresAt: time.Now().Add(time.Hour)})
	require(t, err == nil && plain != "" && saved.ID != "", "create: %v", err)
	expired, _, err := s.CreateToken(Token{TeamID: DefaultTeam, Actions: []string{"projects:read"}, ExpiresAt: time.Now().Add(-time.Second)})
	require(t, err == nil, "create expired: %v", err)

	tok, err := s.AuthToken(plain)
	require(t, err == nil && tok.ID == saved.ID && tok.TeamID == DefaultTeam && len(tok.Actions) == 1 && tok.Actions[0] == "projects:read", "auth: %+v %v", tok, err)
	_, err = s.AuthToken(expired)
	require(t, errors.Is(err, ErrNotFound), "expired: %v", err)
	_, err = s.AuthToken("not-a-token")
	require(t, errors.Is(err, ErrNotFound), "unknown: %v", err)
	has, err = s.HasValidToken()
	require(t, err == nil && has, "has tokens: %v %v", has, err)
	require(t, errors.Is(s.RevokeToken("tm_other", "", saved.ID), ErrNotFound), "revoke from another team must not find the token")
	require(t, errors.Is(s.RevokeToken(DefaultTeam, "p_other", saved.ID), ErrNotFound), "a project scoped revoke must not reach a team token")
	require(t, s.RevokeToken(DefaultTeam, "", saved.ID) == nil, "revoke")
	_, err = s.AuthToken(plain)
	require(t, errors.Is(err, ErrNotFound), "revoked: %v", err)
	has, err = s.HasValidToken()
	require(t, err == nil && !has, "only revoked and expired tokens left, yet valid: %v %v", has, err)
	require(t, s.Close() == nil, "close")

	files, _ := filepath.Glob(path + "*")
	for _, f := range files {
		raw, err := os.ReadFile(f) //nolint:gosec // f comes from a Glob of the test TempDir
		require(t, err == nil, "read %s: %v", f, err)
		require(t, !bytes.Contains(raw, []byte(plain)) && !bytes.Contains(raw, []byte(expired)), "plaintext token found in %s", f)
	}
	fi, err := os.Stat(path)
	require(t, err == nil && fi.Mode().Perm() == 0o600, "db mode = %v", fi.Mode())
}

func TestAuditAppendOnly(t *testing.T) {
	s, _ := open(t)
	require(t, s.Audit(AuditEntry{TeamID: DefaultTeam, Actor: "t_1", Action: "deploy", Target: "web", IP: "203.0.113.9"}) == nil, "audit")
	_, err := s.db.Exec(`UPDATE audit SET action = 'x'`)
	require(t, err != nil, "update must fail")
	_, err = s.db.Exec(`DELETE FROM audit`)
	require(t, err != nil, "delete must fail")
	list, err := s.ListAudit(DefaultTeam, 10)
	require(t, err == nil && len(list) == 1 && list[0].Action == "deploy" && list[0].IP == "203.0.113.9" && !list[0].At.IsZero(), "list: %+v %v", list, err)
	other, err := s.ListAudit("other", 10)
	require(t, err == nil && len(other) == 0, "other team sees audit: %v", other)
}

func TestDeployEnvSnapshot(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "hanrel.db"))
	require(t, err == nil, "open: %v", err)
	defer func() { _ = s.Close() }()
	p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "app", RepoURL: "https://example.com/a.git"})
	require(t, err == nil, "project: %v", err)
	snap := map[string][]byte{"K": {1, 2, 3}}
	d, err := s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main", Env: snap})
	require(t, err == nil, "create: %v", err)
	d.Status, d.Env = "live", map[string][]byte{"K": {9}}
	require(t, s.UpdateDeploy(d) == nil, "update")
	got, err := s.GetDeploy(d.ID)
	require(t, err == nil && string(got.Env["K"]) == string(snap["K"]) && len(got.Env) == 1, "snapshot = %v %v (UpdateDeploy must not change it)", got.Env, err)
	empty, err := s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main"})
	require(t, err == nil, "create empty: %v", err)
	got, err = s.GetDeploy(empty.ID)
	require(t, err == nil && len(got.Env) == 0, "empty snapshot = %v %v", got.Env, err)
}

func TestHasSealedData(t *testing.T) {
	s, _ := open(t)
	p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "app", RepoURL: "https://x/y.git"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main"}); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		if got, err := s.HasSealedData(); err != nil || got != want {
			t.Fatalf("HasSealedData = %v, %v; want %v", got, err, want)
		}
	}
	check(false)
	// Only a deploy snapshot holds a sealed value (its env row was replaced or the project env emptied).
	if _, err := s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main", Env: map[string][]byte{"K": []byte("sealed")}}); err != nil {
		t.Fatal(err)
	}
	check(true)
	s2, _ := open(t)
	p2, err := s2.CreateProject(Project{TeamID: DefaultTeam, Name: "app", RepoURL: "https://x/y.git"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.SetEnv(primary(t, s2, p2.ID), EnvProduction, "K", []byte("sealed")); err != nil {
		t.Fatal(err)
	}
	if got, err := s2.HasSealedData(); err != nil || !got {
		t.Fatalf("env row: HasSealedData = %v, %v", got, err)
	}
}

// A Phase 1 database (projects without private_egress) gains the column,
// off, on Open; the opt-in is team scoped.
func TestPrivateEgressMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hanrel.db")
	old, err := sql.Open("sqlite", "file:"+path)
	require(t, err == nil, "open raw: %v", err)
	_, err = old.Exec(`CREATE TABLE teams (id TEXT PRIMARY KEY, name TEXT NOT NULL, created_at INTEGER NOT NULL);
CREATE TABLE projects (id TEXT PRIMARY KEY, team_id TEXT NOT NULL REFERENCES teams(id), name TEXT NOT NULL UNIQUE,
  repo_url TEXT NOT NULL, branch TEXT NOT NULL, port INTEGER NOT NULL, created_at INTEGER NOT NULL);
INSERT INTO teams VALUES ('default', 'default', 1);
INSERT INTO projects VALUES ('p_old', 'default', 'old', 'https://github.com/a/b', 'main', 3000, 1);`)
	require(t, err == nil, "phase 1 schema: %v", err)
	require(t, old.Close() == nil, "close raw")

	s, err := Open(path)
	require(t, err == nil, "open: %v", err)
	t.Cleanup(func() { _ = s.Close() })
	p, err := s.GetProject(DefaultTeam, "old")
	require(t, err == nil && !p.PrivateEgress && p.GitHubRepoID == 0 && p.GitHubRepo == "" && !p.ForkPreviewEnv, "migrated project: %+v %v", p, err)
	ps, err := s.PrivateEgressProjects()
	require(t, err == nil && len(ps) == 0, "none opted in: %v %v", ps, err)

	_, made, err := s.CreateToken(Token{TeamID: DefaultTeam})
	require(t, err == nil, "token: %v", err)
	by, on, off := Actor{TokenID: made.ID, TeamID: made.TeamID}, true, false
	p, err = s.ChangeProject(by, "p_old", ProjectChange{ForkPreviewEnv: &on})
	require(t, err == nil && !p.PrivateEgress && p.ForkPreviewEnv, "set one: %+v %v", p, err)
	p, err = s.ChangeProject(by, "p_old", ProjectChange{PrivateEgress: &on})
	require(t, err == nil && p.PrivateEgress && p.ForkPreviewEnv && p.Name == "old", "the other stays: %+v %v", p, err)
	teamB, err := s.CreateTeam("b")
	require(t, err == nil, "team: %v", err)
	byB := by
	byB.TeamID = teamB
	_, err = s.ChangeProject(byB, "p_old", ProjectChange{PrivateEgress: &off})
	require(t, errors.Is(err, ErrNotFound) || errors.Is(err, ErrActor), "team B: %v", err)
	require(t, s.RevokeToken(DefaultTeam, "", made.ID) == nil, "revoke")
	_, err = s.ChangeProject(by, "p_old", ProjectChange{PrivateEgress: &off})
	require(t, errors.Is(err, ErrActor), "a revoked token: %v", err)
	ps, err = s.PrivateEgressProjects()
	require(t, err == nil && len(ps) == 1 && ps[0].ID == "p_old", "opted in: %v %v", ps, err)

	// Reopening an already migrated database is a no-op.
	require(t, s.Close() == nil, "close")
	s, err = Open(path)
	require(t, err == nil, "reopen: %v", err)
	p, err = s.GetProject(DefaultTeam, "p_old")
	require(t, err == nil && p.PrivateEgress, "after reopen: %+v %v", p, err)
	_, made, err = s.CreateToken(Token{TeamID: DefaultTeam})
	require(t, err == nil, "token: %v", err)
	p, err = s.ChangeProject(Actor{TokenID: made.ID, TeamID: made.TeamID}, "p_old", ProjectChange{PrivateEgress: &off})
	require(t, err == nil && !p.PrivateEgress, "unset: %+v %v", p, err)
}

// Settings are sealed at rest, replaced on set, and count as sealed data.
func TestSettingSealed(t *testing.T) {
	s, path := open(t)
	key := bytes.Repeat([]byte{7}, 32)
	_, err := s.Setting(key, "dns")
	require(t, errors.Is(err, ErrNotFound), "missing setting: %v", err)
	require(t, s.SetSetting(key, "dns", []byte("tok-one-Zq9xK")) == nil, "set")
	require(t, s.SetSetting(key, "dns", []byte("tok-two-Zq9xK")) == nil, "replace")
	got, err := s.Setting(key, "dns")
	require(t, err == nil && string(got) == "tok-two-Zq9xK", "setting = %q, %v", got, err)
	_, err = s.Setting(bytes.Repeat([]byte{8}, 32), "dns")
	require(t, err != nil, "a wrong key opened the setting")
	has, err := s.HasSealedData()
	require(t, err == nil && has, "HasSealedData = %v, %v", has, err)
	raw, err := os.ReadFile(path) //nolint:gosec // the test TempDir database
	require(t, err == nil, "read db: %v", err)
	wal, _ := os.ReadFile(path + "-wal") //nolint:gosec // the test TempDir database; no WAL is fine
	require(t, !bytes.Contains(append(raw, wal...), []byte("Zq9xK")), "plaintext setting on disk")
}
