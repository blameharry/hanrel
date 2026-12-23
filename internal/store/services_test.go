package store

import (
	"bytes"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/validate"
)

// phase3Schema is the part of the Phase 3 schema the service migration reads.
const phase3Schema = `
CREATE TABLE teams (id TEXT PRIMARY KEY, name TEXT NOT NULL, created_at INTEGER NOT NULL);
CREATE TABLE projects (id TEXT PRIMARY KEY, team_id TEXT NOT NULL REFERENCES teams(id), name TEXT NOT NULL UNIQUE,
  repo_url TEXT NOT NULL, branch TEXT NOT NULL, port INTEGER NOT NULL, private_egress INTEGER NOT NULL DEFAULT 0,
  github_repo_id INTEGER NOT NULL DEFAULT 0, github_repo TEXT NOT NULL DEFAULT '', installation_id INTEGER NOT NULL DEFAULT 0,
  fork_preview_env INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);
CREATE TABLE deploys (id TEXT PRIMARY KEY, project_id TEXT NOT NULL REFERENCES projects(id), ref TEXT NOT NULL,
  commit_sha TEXT NOT NULL DEFAULT '', image TEXT NOT NULL DEFAULT '', container_id TEXT NOT NULL DEFAULT '',
  addr TEXT NOT NULL DEFAULT '', status TEXT NOT NULL, error TEXT NOT NULL DEFAULT '', env TEXT NOT NULL DEFAULT '{}',
  created_at INTEGER NOT NULL, preview_id TEXT NOT NULL DEFAULT '');
CREATE TABLE env (project_id TEXT NOT NULL REFERENCES projects(id), environment TEXT NOT NULL DEFAULT 'production',
  key TEXT NOT NULL, sealed BLOB NOT NULL, PRIMARY KEY (project_id, environment, key));
INSERT INTO teams VALUES ('default', 'default', 1);
INSERT INTO projects (id, team_id, name, repo_url, branch, port, created_at) VALUES
  ('p_a', 'default', 'shop', 'https://github.com/a/b', 'main', 8080, 1), ('p_b', 'default', 'blog', 'https://github.com/a/c', 'main', 3000, 2);
INSERT INTO deploys (id, project_id, ref, status, container_id, addr, image, created_at, preview_id) VALUES
  ('d_a', 'p_a', 'main', 'live', 'c1', '127.0.0.1:4000', 'hanrel/shop:d_a', 1, ''),
  ('d_pv', 'p_a', 'feat', 'live', 'c2', '127.0.0.1:4001', 'hanrel/shop:d_pv', 2, 'pv_1'),
  ('d_b', 'p_b', 'main', 'live', 'c3', '127.0.0.1:4002', 'hanrel/blog:d_b', 3, '');
INSERT INTO env VALUES ('p_a', 'production', 'K', x'01'), ('p_a', 'preview', 'K', x'02'), ('p_b', 'production', 'K', x'03');`

// Every existing project becomes one primary web service with its host,
// port, deploys and env unchanged.
func TestServiceMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hanrel.db")
	old, err := sql.Open("sqlite", "file:"+path)
	require(t, err == nil, "open raw: %v", err)
	_, err = old.Exec(phase3Schema)
	require(t, err == nil, "phase 3 schema: %v", err)
	require(t, old.Close() == nil, "close raw")

	var first string
	for range 2 { // the second open finds the database migrated already
		s, err := Open(path)
		require(t, err == nil, "open: %v", err)
		svcs, err := s.ListServices("p_a")
		require(t, err == nil && len(svcs) == 1, "services: %+v %v", svcs, err)
		a := svcs[0]
		require(t, a.Primary && a.Name == "web" && a.Type == "web" && a.Host == "shop" && a.Config.Port == 8080 && a.ManagedBy == "", "service: %+v", a)
		require(t, first == "" || first == a.ID, "a second open made another service")
		first = a.ID
		p, err := s.GetProject(DefaultTeam, "shop")
		require(t, err == nil && p.Port == 8080, "project port: %+v %v", p, err)

		live, err := s.LiveDeploy(a.ID)
		require(t, err == nil && live.ID == "d_a" && live.ContainerID == "c1" && live.Addr == "127.0.0.1:4000" && live.Config.Port == 8080, "live: %+v %v", live, err)
		pv, err := s.LivePreviewDeploy("pv_1")
		require(t, err == nil && pv.ID == "d_pv" && pv.ServiceID == a.ID && pv.Config.Port == 8080, "preview: %+v %v", pv, err)

		prod, err := s.Env(a.ID, EnvProduction)
		require(t, err == nil && len(prod) == 1 && bytes.Equal(prod["K"], []byte{1}), "production env: %v %v", prod, err)
		penv, err := s.Env(a.ID, EnvPreview)
		require(t, err == nil && len(penv) == 1 && bytes.Equal(penv["K"], []byte{2}), "preview env: %v %v", penv, err)
		b, err := s.PrimaryService("p_b")
		require(t, err == nil && b.Host == "blog", "other project: %+v %v", b, err)
		benv, err := s.Env(b.ID, EnvProduction)
		require(t, err == nil && bytes.Equal(benv["K"], []byte{3}), "other project's env: %v %v", benv, err)
		require(t, s.Close() == nil, "close")
	}
}

func TestServiceCRUD(t *testing.T) {
	s, _ := open(t)
	teamB, _ := s.CreateTeam("b")
	p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b", Port: 8080})
	require(t, err == nil && p.Port == 8080, "project: %+v %v", p, err)
	web, err := s.PrimaryService(p.ID)
	require(t, err == nil && web.Primary && web.Host == "shop" && web.Config.Port == 8080, "primary: %+v %v", web, err)

	api, err := s.CreateService(Service{ProjectID: p.ID, Name: "api", Type: TypeWeb, Config: ServiceConfig{Command: []string{"node", "api.js"}, MemoryMB: 256}})
	require(t, err == nil && api.Host == "shop-api" && !api.Primary && api.Config.Port == 3000, "create: %+v %v", api, err)
	got, err := s.GetService(p.ID, "api")
	require(t, err == nil && got.ID == api.ID && slices.Equal(got.Config.Command, []string{"node", "api.js"}) && got.Config.MemoryMB == 256, "get: %+v %v", got, err)

	_, err = s.CreateService(Service{ProjectID: p.ID, Name: "api", Type: TypeWeb})
	require(t, errors.Is(err, ErrExists), "duplicate name: %v", err)
	q, _ := s.CreateProject(Project{TeamID: teamB, Name: "other", RepoURL: "https://github.com/a/c"})
	_, err = s.GetService(q.ID, api.ID)
	require(t, errors.Is(err, ErrNotFound), "another project's service by ID: %v", err)

	got.Config.Port = 9000
	require(t, s.SetServiceConfig(got, got.Config) == nil, "set config")
	got, _ = s.GetService(p.ID, api.ID)
	require(t, got.Config.Port == 9000, "config: %+v", got.Config)

	require(t, errors.Is(s.MarkServiceDeleting(web.ID), ErrPrimary) && errors.Is(s.DeleteService(web.ID), ErrNotFound), "the primary must not be deletable")
	require(t, s.SetEnv(api.ID, EnvProduction, "K", []byte("x")) == nil, "env")
	d, err := s.CreateDeploy(Deploy{ProjectID: p.ID, ServiceID: api.ID, Ref: "main", Config: api.Config, Status: "live"})
	require(t, err == nil, "deploy: %v", err)
	require(t, s.MarkServiceDeleting(api.ID) == nil, "mark")
	_, err = s.GetService(p.ID, "api")
	require(t, errors.Is(err, ErrNotFound), "a service being deleted: %v", err)
	_, err = s.CreateProject(Project{TeamID: teamB, Name: "shop-api", RepoURL: "https://github.com/a/d"})
	require(t, errors.Is(err, ErrHostTaken), "its host while it is being deleted: %v", err)
	require(t, s.DeleteService(api.ID) == nil, "delete")
	_, err = s.CreateProject(Project{TeamID: teamB, Name: "shop-api", RepoURL: "https://github.com/a/d"})
	require(t, err == nil, "its host afterwards: %v", err)
	_, err = s.GetService(p.ID, "api")
	require(t, errors.Is(err, ErrNotFound), "deleted service: %v", err)
	d, err = s.GetDeploy(d.ID)
	require(t, err == nil && d.Status == "superseded", "its live deploy is history: %+v %v", d, err)
	env, _ := s.Env(api.ID, EnvProduction)
	require(t, len(env) == 0, "env survives its service: %v", env)
}

// Project names and service hosts are one namespace across teams.
func TestServiceHostUnique(t *testing.T) {
	s, _ := open(t)
	teamB, _ := s.CreateTeam("b")
	shop, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	_, err := s.CreateProject(Project{TeamID: teamB, Name: "shop-api", RepoURL: "https://github.com/a/c"})
	require(t, err == nil, "project: %v", err)
	_, err = s.CreateService(Service{ProjectID: shop.ID, Name: "api", Type: TypeWeb})
	require(t, errors.Is(err, ErrHostTaken), "a service must not take a project's host: %v", err)
	_, err = s.CreateService(Service{ProjectID: shop.ID, Name: "docs", Type: TypeWeb})
	require(t, err == nil, "docs: %v", err)
	_, err = s.CreateProject(Project{TeamID: teamB, Name: "shop-docs", RepoURL: "https://github.com/a/d"})
	require(t, errors.Is(err, ErrHostTaken), "a project must not take a service's host: %v", err)
	_, err = s.GetProject(teamB, "shop-docs")
	require(t, errors.Is(err, ErrNotFound), "the refused project must not exist: %v", err)

	for _, name := range []string{"git-x", "a-git", "Bad", "", "a--b", strings.Repeat("x", 60)} {
		if _, err := s.CreateService(Service{ProjectID: shop.ID, Name: name, Type: TypeWeb}); name != "a--b" && !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("service name %q: %v", name, err)
		}
	}
}

func TestServiceConfigValidate(t *testing.T) {
	ok := ServiceConfig{Port: 3000, HealthPath: "/healthz", Command: []string{"node", "a b", ""}, CPUMillis: 500, MemoryMB: 64, PIDs: 64}
	require(t, ok.Validate(TypeWeb) == nil, "valid: %v", ok.Validate(TypeWeb))
	for name, c := range map[string]ServiceConfig{
		"port":           {Port: 70000},
		"negative port":  {Port: -1},
		"health path":    {HealthPath: "healthz"},
		"health query":   {HealthPath: "/x?y"},
		"health host":    {HealthPath: "//evil.test/"},
		"empty command":  {Command: []string{""}},
		"NUL in command": {Command: []string{"a\x00b"}},
		"cpu":            {CPUMillis: 1},
		"memory":         {MemoryMB: 1},
		"pids":           {PIDs: -1},
	} {
		if err := c.Validate(TypeWeb); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSleepConfig(t *testing.T) {
	for _, tc := range []struct {
		typ, sleep string
		ok         bool
	}{
		{TypeWeb, "", true}, {TypeWeb, "on", true}, {TypeStatic, "off", true}, {TypePrivate, "on", true},
		{TypeWeb, "auto", false}, {TypeWorker, "", true}, {TypeWorker, "on", false}, {TypeWorker, "off", false},
	} {
		if err := (ServiceConfig{Sleep: tc.sleep}).Validate(tc.typ); (err == nil) != tc.ok {
			t.Errorf("%s sleep=%q: %v", tc.typ, tc.sleep, err)
		}
	}
	if err := (ServiceConfig{Schedule: "* * * * *", Sleep: "on"}).Validate(TypeCron); err == nil {
		t.Error("a cron service took sleep")
	}
}

func TestNextCacheRedisName(t *testing.T) {
	for _, tc := range []struct {
		typ, name string
		ok        bool
	}{{TypeWeb, "", true}, {TypeWeb, "pages", true}, {TypePrivate, "pages", true}, {TypeWorker, "pages", false}, {TypeStatic, "pages", false}, {TypeWeb, "Pages!", false}, {TypeWeb, "redis://x", false}} {
		if err := (ServiceConfig{NextCacheRedis: tc.name}).Validate(tc.typ); (err == nil) != tc.ok {
			t.Errorf("%s with %q: %v", tc.typ, tc.name, err)
		}
	}
}
