package store

import (
	"bytes"
	"database/sql"
	_ "embed"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

//go:embed testdata/a2bc73b.sql
var mainSchema string

// columns lists every column of db as "table.column type notnull default pk".
func columns(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT m.name || '.' || c.name || ' ' || c.type || ' ' || c."notnull" || ' ' || COALESCE(c.dflt_value, 'NULL') || ' ' || c.pk
FROM sqlite_schema m, pragma_table_info(m.name) c WHERE m.type = 'table' ORDER BY 1`)
	require(t, err == nil, "columns: %v", err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var c string
		require(t, rows.Scan(&c) == nil, "scan")
		out = append(out, c)
	}
	require(t, rows.Err() == nil, "rows: %v", rows.Err())
	return out
}

// A database in use before cron runs and hanrel.yaml, with users, domains
// and env in it, ends up with a new database's columns and keeps its rows.
func TestMainMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hanrel.db")
	old, err := sql.Open("sqlite", "file:"+path)
	require(t, err == nil, "open raw: %v", err)
	_, err = old.Exec(mainSchema + `
INSERT INTO teams VALUES ('default', 'default', 1);
INSERT INTO projects (id, team_id, name, repo_url, branch, created_at) VALUES ('p_a', 'default', 'shop', 'https://github.com/a/b', 'main', 1);
INSERT INTO services (id, project_id, name, type, host, is_primary, config, created_at) VALUES
  ('s_a', 'p_a', 'web', 'web', 'shop', 1, '{"port":8080}', 1), ('s_b', 'p_a', 'api', 'private', '', 0, '{"port":9000,"diskPath":"/data"}', 2);
INSERT INTO deploys (id, project_id, ref, status, container_id, created_at, service_id, config, env) VALUES
  ('d_a', 'p_a', 'main', 'live', 'c1', 1, 's_a', '{"port":8080}', '{"K":"AQ=="}');
INSERT INTO env (service_id, environment, key, sealed) VALUES ('s_a', 'production', 'K', x'01'), ('s_a', 'preview', 'K', x'02'), ('s_b', 'production', 'K', x'03');
INSERT INTO users (id, email, name, password_hash, created_at, totp_step, github_id) VALUES ('u_a', 'a@example.test', 'A', 'h', 1, 7, 42);
INSERT INTO memberships VALUES ('u_a', 'default', 'owner', 1);
INSERT INTO domains VALUES ('p_a', 'www.shop.org', 'http-01', 'tok', 5, 1), ('p_a', 'new.shop.org', 'dns-01', 'tok2', 0, 1);`)
	require(t, err == nil, "main's database: %v", err)
	_, err = old.Exec(`INSERT INTO tokens (id, team_id, actions, hash, expires_at, user_id) VALUES ('t_a', 'default', '["env:read"]', ?, ?, 'u_a')`, hashToken("t_a"), time.Now().Add(time.Hour).UnixNano())
	require(t, err == nil, "token: %v", err)
	require(t, old.Close() == nil, "close raw")

	fresh, _ := open(t)
	want := columns(t, fresh.db)
	for range 2 { // the second open finds the database migrated already
		s, err := Open(path)
		require(t, err == nil, "open: %v", err)
		got := columns(t, s.db)
		for _, c := range want {
			require(t, slices.Contains(got, c), "missing or different after migration: %s", c)
		}
		require(t, len(got) == len(want), "%d columns, a new database has %d", len(got), len(want))

		svcs, err := s.ListServices("p_a")
		require(t, err == nil && len(svcs) == 2, "services: %+v %v", svcs, err)
		for id, env := range map[string][2][]byte{"s_a": {{1}, {2}}, "s_b": {{3}, nil}} {
			for i, e := range []string{EnvProduction, EnvPreview} {
				vals, err := s.Env(id, e)
				require(t, err == nil && bytes.Equal(vals["K"], env[i]), "%s %s env: %v %v", id, e, vals, err)
			}
		}
		live, err := s.LiveDeploy("s_a")
		require(t, err == nil && live.ID == "d_a" && live.Config.Port == 8080 && len(live.Env) == 1, "live: %+v %v", live, err)
		u, err := s.UserByEmail("a@example.test")
		require(t, err == nil && u.ID == "u_a", "user: %+v %v", u, err)
		tok, err := s.AuthToken("t_a")
		require(t, err == nil && tok.UserID == "u_a" && tok.Role == RoleOwner, "token: %+v %v", tok, err)
		ds, err := s.VerifiedDomains()
		require(t, err == nil && len(ds) == 1 && ds[0].Host == "www.shop.org", "verified: %+v %v", ds, err)
		ds, err = s.ListDomains("p_a")
		require(t, err == nil && len(ds) == 2, "domains: %+v %v", ds, err)

		_, err = s.CreateRun(live, "manual")
		require(t, err == nil, "a cron run: %v", err)
		web := Declared{Name: "web", Type: TypeWeb, Config: svcs[0].Config, Values: map[string]map[string][]byte{EnvProduction: {"LEVEL": {9}}}}
		got2, _, err := s.ApplyBlueprint("p_a", "c1", []Declared{web}, nil)
		require(t, err == nil && len(got2) == 1 && got2[0].ID == "s_a" && got2[0].Host == "shop", "hanrel.yaml: %+v %v", got2, err)
		vals, err := s.Env("s_a", EnvProduction)
		require(t, err == nil && bytes.Equal(vals["K"], []byte{1}) && bytes.Equal(vals["LEVEL"], []byte{9}), "env with the file's: %v %v", vals, err)
		require(t, s.Close() == nil, "close")
	}
}
