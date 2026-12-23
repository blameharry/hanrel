package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/validate"
)

func prodValue(k, v string) map[string]map[string][]byte {
	return map[string]map[string][]byte{EnvProduction: {k: []byte(v)}}
}

func TestApplyBlueprint(t *testing.T) {
	s, _ := open(t)
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	web, _ := s.PrimaryService(p.ID)
	require(t, s.SetEnv(web.ID, EnvProduction, "KEEP", []byte("api")) == nil, "env")

	// A service of the same name and type is adopted with its host and variables.
	got, _, err := s.ApplyBlueprint(p.ID, "c1", []Declared{
		{Name: "jobs", Type: TypeWorker},
		{Name: "web", Type: TypeWeb, Values: prodValue("LEVEL", "file"), Defaults: prodValue("GEN", "one")},
		{Name: "docs", Type: TypeStatic},
	}, nil)
	require(t, err == nil && len(got) == 3, "apply: %+v %v", got, err)
	site := got[1]
	require(t, site.ID == web.ID && site.Primary && site.Host == "shop" && site.Name == "web" && site.Type == TypeWeb && site.ManagedBy == ManagedBlueprint, "primary: %+v", site)
	require(t, got[2].Host == "shop-docs" && got[0].Host == "", "hosts: %+v", got)
	env, _ := s.Env(site.ID, EnvProduction)
	require(t, string(env["LEVEL"]) == "file" && string(env["KEEP"]) == "api" && string(env["GEN"]) == "one", "env: %q", env)
	require(t, errors.Is(s.SetEnv(site.ID, EnvProduction, "LEVEL", []byte("x")), ErrManaged), "a file value must be read only")
	require(t, s.SetEnv(site.ID, EnvProduction, "GEN", []byte("mine")) == nil, "a generated value can be replaced")
	own, _ := s.OwnEnv(site.ID, EnvProduction)
	require(t, len(own) == 2 && own["LEVEL"] == nil, "own env: %q", own)

	// The next file drops docs and LEVEL, and keeps the generated value.
	got, _, err = s.ApplyBlueprint(p.ID, "c1", []Declared{{Name: "web", Type: TypeWeb, Defaults: prodValue("GEN", "two")}, {Name: "jobs", Type: TypeWorker, Config: ServiceConfig{MemoryMB: 64}}}, nil)
	require(t, err == nil && got[1].Config.MemoryMB == 64, "second apply: %+v %v", got, err)
	env, _ = s.Env(site.ID, EnvProduction)
	require(t, len(env) == 2 && string(env["GEN"]) == "mine", "env after the second: %q", env)
	docs, err := s.GetService(p.ID, "docs")
	require(t, err == nil && docs.ManagedBy == "", "undeclared service: %+v %v", docs, err)

	// Anything wrong changes nothing.
	_, _, err = s.ApplyBlueprint(p.ID, "c1", []Declared{{Name: "web", Type: TypeWeb, Config: ServiceConfig{MemoryMB: 128}}, {Name: "jobs", Type: TypePrivate}}, nil)
	require(t, errors.Is(err, validate.ErrInvalid), "type change: %v", err)
	_, _ = s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop-api", RepoURL: "https://github.com/a/c"})
	_, _, err = s.ApplyBlueprint(p.ID, "c1", []Declared{{Name: "web", Type: TypeWeb, Config: ServiceConfig{MemoryMB: 128}}, {Name: "api", Type: TypeWeb}}, nil)
	require(t, errors.Is(err, ErrHostTaken), "taken host: %v", err)
	site, _ = s.GetService(p.ID, "web")
	require(t, site.Config.MemoryMB == 0, "a refused file was half applied: %+v", site)
}

// A branch's services live in its preview alone: production never sees them, and
// two branches never see each other's.
func TestPreviewServicesApart(t *testing.T) {
	s, _ := open(t)
	teamB, _ := s.CreateTeam("b")
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	web, _ := s.PrimaryService(p.ID)
	require(t, s.SetEnv(web.ID, EnvProduction, "K", []byte("v")) == nil, "env")
	one, _ := s.EnsurePreview(Preview{ProjectID: p.ID, Branch: "one", Label: "shop-git-one"})
	two, _ := s.EnsurePreview(Preview{ProjectID: p.ID, Branch: "two", Label: "shop-git-two"})
	a, err := s.PreviewServices(one, []Declared{{Name: "web", Type: TypeWeb, Config: ServiceConfig{Port: 9000}}, {Name: "api", Type: TypeWorker}})
	require(t, err == nil && a[0].ID == web.ID && a[0].Config.Port == 9000 && a[1].ManagedBy == ManagedPreview, "one: %+v %v", a, err)
	b, err := s.PreviewServices(two, []Declared{{Name: "web", Type: TypeWorker}, {Name: "api", Type: TypeWeb}})
	require(t, err == nil && b[0].ID != web.ID && b[1].ID != a[1].ID && b[1].Type == TypeWeb, "two, with other types: %+v %v", b, err)
	again, err := s.PreviewServices(one, []Declared{{Name: "api", Type: TypePrivate}})
	require(t, err == nil && again[0].ID == a[1].ID && again[0].Type == TypePrivate, "a later push: %+v %v", again, err)

	svcs, _ := s.ListServices(p.ID)
	require(t, len(svcs) == 1 && svcs[0].Config.Port == 3000 && svcs[0].ManagedBy == "", "production: %+v", svcs)
	_, err = s.GetService(p.ID, a[1].ID)
	require(t, errors.Is(err, ErrNotFound), "a branch's service by ID: %v", err)
	got, _, err := s.ApplyBlueprint(p.ID, "c1", []Declared{{Name: "web", Type: TypeWeb}, {Name: "api", Type: TypePrivate}}, nil)
	require(t, err == nil && got[1].Type == TypePrivate && got[1].ID != a[1].ID, "production's api: %+v %v", got, err)
	_, err = s.CreateProject(Project{TeamID: teamB, Name: "shop-docs", RepoURL: "https://github.com/a/c"})
	require(t, err == nil, "project: %v", err)
	_, err = s.PreviewServices(one, []Declared{{Name: "web", Type: TypeWeb}, {Name: "docs", Type: TypeWeb}})
	require(t, errors.Is(err, ErrHostTaken), "hosts of another team's project: %v", err)

	// A deploy finds its own preview's service only.
	d := Deploy{ProjectID: p.ID, ServiceID: a[1].ID, PreviewID: one.ID}
	x, err := s.DeployService(d)
	require(t, err == nil && x.Name == "api", "deploy's service: %+v %v", x, err)
	for _, bad := range []Deploy{{ProjectID: p.ID, ServiceID: a[1].ID}, {ProjectID: p.ID, ServiceID: a[1].ID, PreviewID: two.ID}, {ProjectID: "p_x", ServiceID: a[1].ID, PreviewID: one.ID}} {
		_, err = s.DeployService(bad)
		require(t, errors.Is(err, ErrNotFound), "%+v: %v", bad, err)
	}
}

// What a file may do with a primary service it does not name.
func TestBlueprintPrimary(t *testing.T) {
	docs := []Declared{{Name: "docs", Type: TypeStatic}}
	for name, tc := range map[string]struct {
		before func(s *Store, p Project, web Service) error
		decl   []Declared
		taken  bool
	}{
		"untouched placeholder": {nil, docs, true},
		"failed before it built": {func(s *Store, p Project, web Service) error {
			_, err := s.CreateDeploy(Deploy{ProjectID: p.ID, ServiceID: web.ID, Ref: "main", Status: "failed"})
			return err
		}, docs, true},
		"two sites, neither named web": {nil, append([]Declared{{Name: "blog", Type: TypeWeb}}, docs...), false},
		"deploying right now": {func(s *Store, p Project, web Service) error {
			_, err := s.CreateServiceDeploy(web, Deploy{Ref: "main"})
			return err
		}, docs, false},
		"deployed once": {func(s *Store, p Project, web Service) error {
			_, err := s.CreateDeploy(Deploy{ProjectID: p.ID, ServiceID: web.ID, Ref: "main", Status: "superseded", Image: "i"})
			return err
		}, docs, false},
		"a variable": {func(s *Store, _ Project, web Service) error {
			return s.SetEnv(web.ID, EnvPreview, "K", []byte("v"))
		}, docs, false},
		"a disk": {func(s *Store, _ Project, web Service) error {
			return s.SetServiceConfig(web, ServiceConfig{DiskPath: "/data"})
		}, docs, false},
		"a domain, not verified yet": {func(s *Store, p Project, _ Service) error {
			_, err := s.AddDomain(p.ID, "www.shop.org", ChallengeHTTP)
			return err
		}, docs, false},
		"another project's domain": {func(s *Store, _ Project, _ Service) error {
			o, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "other", RepoURL: "https://github.com/a/c"})
			if err == nil {
				_, err = s.AddDomain(o.ID, "www.shop.org", ChallengeHTTP)
			}
			return err
		}, docs, true},
		"managed already": {func(s *Store, p Project, _ Service) error {
			_, _, err := s.ApplyBlueprint(p.ID, "c0", []Declared{{Name: "web", Type: TypeWeb}}, nil)
			return err
		}, docs, true},
	} {
		s, _ := open(t)
		p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
		web, _ := s.PrimaryService(p.ID)
		if tc.before != nil {
			require(t, tc.before(s, p, web) == nil, "%s: setup", name)
		}
		got, _, err := s.ApplyBlueprint(p.ID, "c1", tc.decl, nil)
		require(t, err == nil, "%s: %v", name, err)
		last := got[len(got)-1]
		if (last.ID == web.ID) != tc.taken || (last.Host == "shop") != tc.taken {
			t.Errorf("%s: docs = %+v, taken over should be %v", name, last, tc.taken)
		}
		if now, _ := s.PrimaryService(p.ID); !tc.taken && now.Name != "web" {
			t.Errorf("%s: the primary is now %+v", name, now)
		}
	}

	// Of a takeover and a deploy of the placeholder at the same moment, the
	// second always sees the first.
	s, _ := open(t)
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	web, _ := s.PrimaryService(p.ID)
	_, _, err := s.ApplyBlueprint(p.ID, "c1", docs, nil)
	require(t, err == nil, "apply: %v", err)
	_, err = s.CreateServiceDeploy(web, Deploy{Ref: "main"})
	require(t, errors.Is(err, ErrServiceChanged), "a deploy of the service as it was: %v", err)
}

// A service that leaves the file keeps the file's values, and exported keys do.
func TestBlueprintLeave(t *testing.T) {
	s, _ := open(t)
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	vals := map[string]map[string][]byte{EnvProduction: {"LEVEL": []byte("info"), "GONE": []byte("x")}, EnvPreview: {"LEVEL": []byte("debug")}}
	got, _, err := s.ApplyBlueprint(p.ID, "c1", []Declared{{Name: "web", Type: TypeWeb}, {Name: "api", Type: TypePrivate, Config: ServiceConfig{Port: 4000}, Values: vals}}, nil)
	require(t, err == nil, "apply: %v", err)
	api := got[1]

	// sync: false where there was a value keeps it; a line taken out goes.
	_, _, err = s.ApplyBlueprint(p.ID, "c2", []Declared{{Name: "api", Type: TypePrivate, Config: ServiceConfig{Port: 4000}, Sync: []string{"LEVEL"}}}, nil)
	require(t, err == nil, "sync: %v", err)
	prod, _ := s.OwnEnv(api.ID, EnvProduction)
	pv, _ := s.OwnEnv(api.ID, EnvPreview)
	require(t, len(prod) == 1 && string(prod["LEVEL"]) == "info" && string(pv["LEVEL"]) == "debug", "kept: %q %q", prod, pv)

	s2, _ := open(t)
	p, _ = s2.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	_, _, err = s2.ApplyBlueprint(p.ID, "c1", []Declared{{Name: "web", Type: TypeWeb}, {Name: "api", Type: TypePrivate, Config: ServiceConfig{Port: 4000}, Values: vals}}, nil)
	require(t, err == nil, "apply: %v", err)
	_, left, err := s2.ApplyBlueprint(p.ID, "c2", []Declared{{Name: "web", Type: TypeWeb}}, nil)
	require(t, err == nil && len(left) == 1 && left[0] == "api", "left: %v %v", left, err)
	api, _ = s2.GetService(p.ID, "api")
	env, _ := s2.OwnEnv(api.ID, EnvProduction)
	require(t, api.ManagedBy == "" && api.LeftBlueprint == "c2" && api.Config.Port == 4000 && len(env) == 2 && string(env["LEVEL"]) == "info", "api: %+v %q", api, env)
	require(t, s2.SetEnv(api.ID, EnvProduction, "LEVEL", []byte("mine")) == nil, "it is editable")
}

// A key with a value in both the file and the API is refused, on the
// production branch and in a preview, and the API's value is never touched.
func TestBlueprintClash(t *testing.T) {
	s, _ := open(t)
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	web, _ := s.PrimaryService(p.ID)
	const key = "DATABASE_URL"
	both := map[string]map[string][]byte{EnvProduction: {key: []byte("placeholder")}, EnvPreview: {key: []byte("placeholder")}}
	file := []Declared{{Name: "web", Type: TypeWeb, Config: ServiceConfig{Port: 9000}, Values: both}}
	for _, e := range []string{EnvProduction, EnvPreview} {
		require(t, s.SetEnv(web.ID, e, key, []byte("real "+e)) == nil, "set")
	}
	kept := func(when string) {
		t.Helper()
		for _, e := range []string{EnvProduction, EnvPreview} {
			env, err := s.Env(web.ID, e)
			require(t, err == nil && string(env[key]) == "real "+e, "%s, %s: %q %v", when, e, env, err)
		}
	}
	_, _, err := s.ApplyBlueprint(p.ID, "c1", file, nil)
	require(t, errors.Is(err, validate.ErrInvalid) && strings.Contains(err.Error(), "service web") && strings.Contains(err.Error(), key+" (production, preview)") && strings.Contains(err.Error(), "sync: false"), "clash: %v", err)
	kept("after the refused file")
	now, _ := s.PrimaryService(p.ID)
	require(t, now.Config.Port == 3000 && now.ManagedBy == "", "a refused file was half applied: %+v", now)
	_, err = s.PreviewServices(Preview{ID: "pv_x", ProjectID: p.ID}, file)
	require(t, errors.Is(err, validate.ErrInvalid) && strings.Contains(err.Error(), key+" (preview)"), "preview clash: %v", err)

	// Without the line, and then without the file, everything is as before.
	_, _, err = s.ApplyBlueprint(p.ID, "c1", []Declared{{Name: "web", Type: TypeWeb}}, nil)
	require(t, err == nil, "apply: %v", err)
	kept("without the line")
	_, _, err = s.ApplyBlueprint(p.ID, "c1", nil, nil)
	require(t, err == nil, "apply nothing: %v", err)
	kept("without the file")

	// A generated value nobody replaced is no clash, and is back afterwards.
	gen := []Declared{{Name: "web", Type: TypeWeb, Defaults: prodValue("GEN", "random")}}
	_, _, err = s.ApplyBlueprint(p.ID, "c1", gen, nil)
	require(t, err == nil, "generate: %v", err)
	_, _, err = s.ApplyBlueprint(p.ID, "c1", []Declared{{Name: "web", Type: TypeWeb, Values: prodValue("GEN", "fixed")}}, nil)
	env, _ := s.Env(web.ID, EnvProduction)
	require(t, err == nil && string(env["GEN"]) == "fixed", "value over a generated one: %q %v", env, err)
	_, _, err = s.ApplyBlueprint(p.ID, "c1", gen, nil)
	env, _ = s.Env(web.ID, EnvProduction)
	require(t, err == nil && string(env["GEN"]) == "random", "generated again: %q %v", env, err)
}

// The audit entry and the change are one: neither lands without the other.
func TestApplyBlueprintAudited(t *testing.T) {
	s, _ := open(t)
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	entry := &AuditEntry{TeamID: DefaultTeam, Actor: "hanrel", Action: "blueprint:apply", Target: "shop"}
	_, _, err := s.ApplyBlueprint(p.ID, "c1", []Declared{{Name: "jobs", Type: TypeWorker}}, entry)
	require(t, err == nil, "apply: %v", err)
	got, _ := s.ListAudit(DefaultTeam, 10)
	require(t, len(got) == 1 && got[0].Action == "blueprint:apply", "audit: %+v", got)

	_, err = s.db.Exec(`CREATE TRIGGER audit_broken BEFORE INSERT ON audit BEGIN SELECT RAISE(ABORT, 'full'); END`)
	require(t, err == nil, "trigger: %v", err)
	_, _, err = s.ApplyBlueprint(p.ID, "c1", []Declared{{Name: "more", Type: TypeWorker}}, entry)
	require(t, err != nil, "applied without an audit entry")
	_, err = s.GetService(p.ID, "more")
	require(t, errors.Is(err, ErrNotFound), "the change landed: %v", err)
}

// Databases in the file are made, adopted and let go like services, never
// deleted, and a file's link never overrides what the API set for production.
func TestApplyBlueprintDatabases(t *testing.T) {
	s, _ := open(t)
	tok := mkToken(t, s, DefaultTeam, "")
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	web, _ := s.PrimaryService(p.ID)
	mine, err := s.CreateDatabase(tok, Database{ProjectID: p.ID, Name: "main", Engine: Postgres, Version: "17", Password: []byte("old")}, []string{web.ID})
	require(t, err == nil && s.SetDatabaseStatus(mine.ID, DBAvailable, "") == nil, "database: %v", err)
	service := func(links map[string]DeclaredLink) []Declared {
		return []Declared{{Name: "web", Type: TypeWeb, Links: links}}
	}
	owner := tok
	owner.Role = RoleOwner
	apply := func(links map[string]DeclaredLink, dbs ...DeclaredDatabase) error {
		_, _, err := s.ApplyBlueprint(p.ID, "c1", service(links), nil, dbs...)
		return err
	}
	main := DeclaredDatabase{Name: "main", Engine: Postgres, Password: []byte("new")}
	cache := DeclaredDatabase{Name: "cache", Engine: Redis, Password: []byte("cachepw")}

	require(t, apply(map[string]DeclaredLink{"DATABASE_URL": {"main", "url"}, "REDIS_HOST": {"cache", "host"}}, main, cache) == nil, "apply")
	got, _ := s.GetDatabase(p.ID, "main")
	require(t, got.ID == mine.ID && got.Version == "17" && string(got.Password) == "old" && got.ManagedBy == ManagedBlueprint && got.Status == DBAvailable, "adopted: %+v", got)
	c, _ := s.GetDatabase(p.ID, "cache")
	require(t, c.Version == "8" && c.Status == DBCreating && string(c.Password) == "cachepw", "made: %+v", c)
	links, _ := s.ServiceLinks(web.ID)
	require(t, len(links) == 2 && links[0].Managed && links[1].Managed && links[1].Property == "host", "links: %+v", links)
	require(t, errors.Is(s.SetLink(tok, web, c, "DATABASE_URL", "url"), ErrManaged) && errors.Is(s.DeleteLink(tok, web, "REDIS_HOST"), ErrManaged), "a file's link changed by the API")
	require(t, errors.Is(s.SetEnv(web.ID, EnvProduction, "DATABASE_URL", []byte("x")), ErrManaged), "a production value over a file's link")
	require(t, s.SetEnv(web.ID, EnvPreview, "DATABASE_URL", []byte("x")) == nil, "a preview value of its own")

	require(t, errors.Is(setConfig(s, owner, got, DatabaseConfig{MemoryMB: 2048}), ErrManaged), "the API changed what the file declares")
	had := func(c DatabaseConfig) error { // what it had before a file declared it
		raw, _ := json.Marshal(c)
		return mustAffect(s.db.Exec(`UPDATE databases SET config = ? WHERE id = ?`, string(raw), got.ID))
	}
	// A file that only names a database leaves its settings alone.
	require(t, had(DatabaseConfig{MemoryMB: 2048, Backups: 30, PreviewCopy: true}) == nil, "own settings")
	require(t, apply(map[string]DeclaredLink{"DATABASE_URL": {"main", "url"}, "REDIS_HOST": {"cache", "host"}}, main, cache) == nil, "apply again")
	got, _ = s.GetDatabase(p.ID, "main")
	require(t, got.Config == DatabaseConfig{MemoryMB: 2048, Backups: 30, PreviewCopy: true} && got.Status == DBAvailable, "a file that names no setting reset them: %+v", got)

	// A file keeps previewCopy on, and never turns it on.
	copies := func(name string) DeclaredDatabase {
		on := true
		return DeclaredDatabase{Name: name, Engine: Postgres, Config: DatabaseChange{PreviewCopy: &on}}
	}
	all := map[string]DeclaredLink{"DATABASE_URL": {"main", "url"}, "REDIS_HOST": {"cache", "host"}}
	require(t, apply(all, copies("main"), cache) == nil, "it is on already")
	require(t, had(DatabaseConfig{MemoryMB: 2048, Backups: 30}) == nil, "off")
	for _, name := range []string{"main", "fresh"} {
		err := apply(nil, copies(name))
		require(t, errors.Is(err, validate.ErrInvalid) && strings.Contains(err.Error(), "an owner has to turn it on first"), "a file turned it on for %s: %v", name, err)
	}
	require(t, had(DatabaseConfig{MemoryMB: 2048, Backups: 30, PreviewCopy: true}) == nil, "on")

	// Retention goes up by the file, never down, the default included.
	keep := func(n int64) DeclaredDatabase { x := main; x.Config.Backups = &n; return x }
	same := map[string]DeclaredLink{"DATABASE_URL": {"main", "url"}, "REDIS_HOST": {"cache", "host"}}
	for _, n := range []int64{29, 1, 0} {
		err := apply(same, keep(n), cache)
		require(t, errors.Is(err, validate.ErrInvalid) && strings.Contains(err.Error(), "an owner has to lower it"), "retention lowered to %d: %v", n, err)
	}
	require(t, apply(same, keep(30), cache) == nil && apply(same, keep(40), cache) == nil, "the same, and raised")
	got, _ = s.GetDatabase(p.ID, "main")
	require(t, got.Config.Backups == 40, "raised: %+v", got)
	require(t, setConfig(s, owner, got, DatabaseConfig{MemoryMB: 2048, Backups: 30, PreviewCopy: true}) == nil && apply(same, keep(30), cache) == nil, "an owner lowered it first")
	require(t, s.SetDatabaseStatus(mine.ID, DBAvailable, "") == nil, "status")

	// A line that repeats the API's link can be changed in the file alone, there
	// and back, and removing it then leaves nothing behind.
	require(t, apply(map[string]DeclaredLink{"DATABASE_URL": {"cache", "url"}}, main, cache) == nil, "changed a repeated line")
	links, _ = s.ServiceLinks(web.ID)
	require(t, len(links) == 1 && links[0].Database.Name == "cache" && links[0].Managed, "changed: %+v", links)
	require(t, apply(nil, main, cache) == nil, "removed it")
	links, _ = s.ServiceLinks(web.ID)
	require(t, len(links) == 0, "left behind: %+v", links)
	require(t, s.SetLink(tok, web, got, "DATABASE_URL", "url") == nil && apply(same, main, cache) == nil, "the API's again, and repeated")

	// What cannot be is refused, and changes nothing.
	require(t, s.SetDatabaseStatus(c.ID, DBAvailable, "") == nil, "status")
	v16, asRedis, big := main, main, main
	limit := int64(4096)
	v16.Version, asRedis.Engine, big.Config.MemoryMB = "16", Redis, &limit
	require(t, errors.Is(apply(nil, v16), validate.ErrInvalid) && errors.Is(apply(nil, asRedis), validate.ErrInvalid), "engine or version changed")
	require(t, errors.Is(apply(nil, DeclaredDatabase{Name: "web", Engine: Redis}), ErrExists), "a service's name")
	links, _ = s.ServiceLinks(web.ID)
	require(t, len(links) == 2, "a refused file changed links: %+v", links)

	// A changed limit is left for the caller to bring up.
	require(t, apply(nil, big) == nil, "limits")
	got, _ = s.GetDatabase(p.ID, "main")
	c, _ = s.GetDatabase(p.ID, "cache")
	links, _ = s.ServiceLinks(web.ID)
	require(t, got.Status == DBCreating && got.Config.MemoryMB == 4096 && got.Config.Backups == 30 && c.ManagedBy == "" && c.Status == DBAvailable, "let go: %+v %+v", got, c)
	// DATABASE_URL was linked through the API before the file repeated it;
	// REDIS_HOST only ever came from the file.
	require(t, len(links) == 1 && links[0].Key == "DATABASE_URL" && !links[0].Managed, "links after the lines were removed: %+v", links)
	require(t, s.DeleteLink(tok, web, "DATABASE_URL") == nil, "the API's again")

	// The API's own settings stand against the file.
	require(t, s.SetEnv(web.ID, EnvProduction, "A", []byte("x")) == nil && s.SetLink(tok, web, c, "B", "url") == nil, "own")
	require(t, errors.Is(apply(map[string]DeclaredLink{"A": {"main", "url"}}, main), validate.ErrInvalid), "over a value")
	require(t, errors.Is(apply(map[string]DeclaredLink{"B": {"main", "url"}}, main), validate.ErrInvalid), "over a link")

	// A service that leaves the file keeps running with the file's links.
	require(t, apply(map[string]DeclaredLink{"URL": {"main", "url"}}, main) == nil, "link again")
	_, left, err := s.ApplyBlueprint(p.ID, "c2", nil, nil)
	links, _ = s.ServiceLinks(web.ID)
	require(t, err == nil && len(left) == 1 && len(links) == 2 && !links[0].Managed && !links[1].Managed, "left: %v %+v %v", left, links, err)
}
