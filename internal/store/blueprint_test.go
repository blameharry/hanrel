package store

import (
	"errors"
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
	require(t, s.SetEnv(web.ID, EnvProduction, "KEEP", []byte("api")) == nil && s.SetEnv(web.ID, EnvProduction, "LEVEL", []byte("api")) == nil, "env")

	// The first public service takes over the primary, whatever its name.
	got, err := s.ApplyBlueprint(p.ID, []Declared{
		{Name: "jobs", Type: TypeWorker},
		{Name: "site", Type: TypeStatic, Values: prodValue("LEVEL", "file"), Defaults: prodValue("GEN", "one")},
		{Name: "docs", Type: TypeStatic},
	})
	require(t, err == nil && len(got) == 3, "apply: %+v %v", got, err)
	site := got[1]
	require(t, site.ID == web.ID && site.Primary && site.Host == "shop" && site.Name == "site" && site.Type == TypeStatic && site.ManagedBy == ManagedBlueprint, "primary: %+v", site)
	require(t, got[2].Host == "shop-docs" && got[0].Host == "", "hosts: %+v", got)
	env, _ := s.Env(site.ID, EnvProduction)
	require(t, string(env["LEVEL"]) == "file" && string(env["KEEP"]) == "api" && string(env["GEN"]) == "one", "env: %q", env)
	require(t, errors.Is(s.SetEnv(site.ID, EnvProduction, "LEVEL", []byte("x")), ErrManaged), "a file value must be read only")
	require(t, s.SetEnv(site.ID, EnvProduction, "GEN", []byte("mine")) == nil, "a generated value can be replaced")
	own, _ := s.OwnEnv(site.ID, EnvProduction)
	require(t, len(own) == 2, "own env: %q", own)

	// The next file drops docs and LEVEL, and keeps the generated value.
	got, err = s.ApplyBlueprint(p.ID, []Declared{{Name: "site", Type: TypeStatic, Defaults: prodValue("GEN", "two")}, {Name: "jobs", Type: TypeWorker, Config: ServiceConfig{MemoryMB: 64}}})
	require(t, err == nil && got[1].Config.MemoryMB == 64, "second apply: %+v %v", got, err)
	env, _ = s.Env(site.ID, EnvProduction)
	require(t, len(env) == 2 && string(env["GEN"]) == "mine" && env["LEVEL"] == nil, "env after the second: %q", env)
	docs, err := s.GetService(p.ID, "docs")
	require(t, err == nil && docs.ManagedBy == "", "undeclared service: %+v %v", docs, err)

	// Anything wrong changes nothing.
	_, err = s.ApplyBlueprint(p.ID, []Declared{{Name: "site", Type: TypeStatic, Config: ServiceConfig{MemoryMB: 128}}, {Name: "jobs", Type: TypePrivate}})
	require(t, errors.Is(err, validate.ErrInvalid), "type change: %v", err)
	_, _ = s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop-api", RepoURL: "https://github.com/a/c"})
	_, err = s.ApplyBlueprint(p.ID, []Declared{{Name: "site", Type: TypeStatic, Config: ServiceConfig{MemoryMB: 128}}, {Name: "api", Type: TypeWeb}})
	require(t, errors.Is(err, ErrHostTaken), "taken host: %v", err)
	site, _ = s.GetService(p.ID, "site")
	require(t, site.Config.MemoryMB == 0, "a refused file was half applied: %+v", site)
}

// A branch's file never changes what production runs.
func TestPreviewServices(t *testing.T) {
	s, _ := open(t)
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	web, _ := s.PrimaryService(p.ID)
	decl := []Declared{{Name: "web", Type: TypeWeb, Config: ServiceConfig{Port: 9000}}, {Name: "api", Type: TypeWeb}}
	got, err := s.PreviewServices(p.ID, decl)
	require(t, err == nil && got[0].ID == web.ID && got[0].Config.Port == 9000 && got[1].ManagedBy == ManagedPreview && got[1].Host == "", "preview: %+v %v", got, err)
	now, _ := s.PrimaryService(p.ID)
	require(t, now.Config.Port == 3000 && now.ManagedBy == "", "production changed: %+v", now)
	again, err := s.PreviewServices(p.ID, decl)
	require(t, err == nil && again[1].ID == got[1].ID, "second push: %+v %v", again, err)
	// A preview service holds no production host.
	_, err = s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop-api", RepoURL: "https://github.com/a/c"})
	require(t, err == nil, "the host is free: %v", err)

	require(t, s.SetEnv(got[1].ID, EnvProduction, "K", []byte("ahead of the merge")) == nil, "env")
	require(t, s.DropPreviewServices(p.ID) == nil, "drop")
	_, err = s.GetService(p.ID, "api")
	require(t, err == nil, "a service with env was dropped: %v", err)
	_, err = s.db.Exec(`DELETE FROM env`)
	require(t, err == nil, "clear env: %v", err)
	pv, _ := s.EnsurePreview(Preview{ProjectID: p.ID, Branch: "feat", Label: "shop-git-feat"})
	_, err = s.CreateDeploy(Deploy{ProjectID: p.ID, ServiceID: got[1].ID, PreviewID: pv.ID, Ref: "feat"})
	require(t, err == nil, "deploy: %v", err)
	require(t, s.DropPreviewServices(p.ID) == nil, "drop")
	_, err = s.GetService(p.ID, "api")
	require(t, err == nil, "a service of an open preview was dropped: %v", err)
	require(t, s.RetirePreview(pv.ID, "closed") == nil && s.DropPreviewServices(p.ID) == nil, "close")
	_, err = s.GetService(p.ID, "api")
	require(t, errors.Is(err, ErrNotFound), "after the close: %v", err)
}
