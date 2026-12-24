package deploy

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/blueprint"
	"github.com/blameharry/hanrel/internal/store"
)

// randomProject gives e's project random services with random settings and
// variables, some only for previews, all made through the store as the API does.
func randomProject(t *testing.T, e env, r *rand.Rand) {
	t.Helper()
	chance := func() bool { return r.IntN(3) == 0 }
	text := func() string {
		const chars = "aZ09 '\"\\:#{}[]-?&*!|>%@`,\n\t~=é✓"
		out := []rune{}
		for range r.IntN(12) {
			out = append(out, []rune(chars)[r.IntN(len([]rune(chars)))])
		}
		return string(out)
	}
	names := []string{"true", "null", "123", "1e3", "0x1f", "yes", "api", "a-b", "docs", "jobs"}
	r.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	var svcs []store.Service
	for _, name := range names[:r.IntN(6)] {
		typ := store.ServiceTypes[r.IntN(len(store.ServiceTypes))]
		c := store.ServiceConfig{}
		if store.Public(typ) || typ == store.TypePrivate {
			if chance() {
				c.Port = 1 + r.IntN(65535)
			}
			if chance() {
				c.HealthPath = "/health~1/x"
			}
		}
		if typ == store.TypeStatic {
			if chance() {
				c.PublishPath = "docs/@out"
			}
		} else {
			if chance() {
				c.Command = append([]string{"run"}, text(), text())
			}
			if chance() {
				c.Dockerfile = "Dockerfile." + name
			}
			if chance() {
				c.DiskPath = "/data/" + name
			}
		}
		if typ == store.TypeCron {
			c.Schedule, c.Previews = "*/5 0-6,12 * * 1", chance()
			if chance() {
				c.TimeoutSeconds = 1 + r.IntN(86400)
			}
		}
		if chance() {
			c.RootDir = "apps/" + name
		}
		if chance() {
			c.CPUMillis, c.MemoryMB, c.PIDs = 50+r.Int64N(200000), 16+r.Int64N(1<<20-16), 8+r.Int64N(32000) // some past the box
		}
		if chance() {
			c.DrainSeconds = 1 + r.IntN(300)
		}
		svcs = append(svcs, e.typed(t, name, typ, c))
	}
	web, err := e.d.Store.PrimaryService(e.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, made, err := e.d.Store.CreateToken(store.Token{TeamID: e.p.TeamID})
	if err != nil {
		t.Fatal(err)
	}
	tok := store.Actor{TokenID: made.ID, TeamID: made.TeamID, Role: store.RoleOwner}
	for i := range r.IntN(3) {
		engine := []string{store.Postgres, store.Redis}[r.IntN(2)]
		version, _ := store.DatabaseVersion(engine, "")
		pw, err := NewPassword(e.d.Key)
		if err != nil {
			t.Fatal(err)
		}
		c := store.DatabaseConfig{PreviewCopy: chance()}
		if chance() {
			c.MemoryMB, c.Backups = 128+r.Int64N(1<<20-128), 1+r.Int64N(365)
		}
		db, err := e.d.Store.CreateDatabase(tok, store.Database{ProjectID: e.p.ID, Name: fmt.Sprintf("db%d", i), Engine: engine, Version: version, Config: c, Password: pw}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.d.Store.SetDatabaseStatus(db.ID, store.DBAvailable, ""); err != nil {
			t.Fatal(err)
		}
		for _, svc := range append(svcs, web) {
			if chance() { // often a key that also has a value
				key := []string{"KEY_0", "KEY_1", "DB_URL"}[r.IntN(3)]
				if err := e.d.Store.SetLink(tok, svc, db, key, store.LinkProperties[r.IntN(len(store.LinkProperties))]); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for _, svc := range append(svcs, web) {
		if len(svcs) == 0 || chance() {
			continue
		}
		target := svcs[r.IntN(len(svcs))] // itself too
		for _, property := range []string{"url", "host", "port", "hostport"} {
			if store.CheckAddress(target.Type, property) == nil && chance() {
				if err := e.d.Store.SetServiceLink(tok, svc, target, []string{"KEY_0", "KEY_1", "DB_URL", "ADDR"}[r.IntN(4)], property); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for _, svc := range append(svcs, web) {
		for i := range r.IntN(4) {
			key, where := fmt.Sprintf("KEY_%d", i), r.IntN(3)
			for j, environment := range []string{store.EnvProduction, store.EnvPreview} {
				if where == 2 || where == j {
					if err := e.d.Store.SetEnv(svc.ID, environment, key, sealFor(t, e, "value "+text())); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		if svc.ID != web.ID || chance() { // the primary may never have been used
			e.deployService(t, svc)
		}
	}
}

// state is everything about the project's production that a release could
// change: each deployed service with its type, host, settings and opened env.
func (e env) state(t *testing.T) map[string]string {
	t.Helper()
	svcs, err := e.d.Store.ListServices(e.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, svc := range svcs {
		if used, err := e.d.Store.EverDeployed(svc.ID); err != nil || !used {
			continue
		}
		var envs []map[string]string
		for _, environment := range []string{store.EnvProduction, store.EnvPreview} {
			sealed, err := e.d.Store.Env(svc.ID, environment)
			if err != nil {
				t.Fatal(err)
			}
			opened, err := e.d.open(sealed)
			if err != nil {
				t.Fatal(err)
			}
			envs = append(envs, opened)
		}
		links, err := e.d.Store.ServiceLinks(svc.ID)
		if err != nil {
			t.Fatal(err)
		}
		var to []string
		for _, l := range links {
			to = append(to, l.Key+"="+l.Database.ID+"."+l.Property)
		}
		addresses, err := e.d.Store.ServiceAddresses(svc.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range addresses {
			to = append(to, l.Key+"="+l.Service.ID+"."+l.Property)
		}
		out[svc.Name] = fmt.Sprintf("%s %s %s %+v %q %q", svc.ID, svc.Type, svc.Host, svc.Config, envs, to)
	}
	dbs, err := e.d.Store.ListDatabases(e.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, db := range dbs {
		out["database "+db.Name] = fmt.Sprintf("%s %s %s %s %x %s %+v", db.ID, db.Engine, db.Version, db.Volume, db.Password, db.Status, db.Config)
	}
	return out
}

func (e env) export(t *testing.T) string {
	t.Helper()
	svcs, err := e.d.Store.ListServices(e.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if used, err := e.d.Store.EverDeployed(svcs[0].ID); err != nil {
		t.Fatal(err)
	} else if !used && len(svcs) > 1 { // as the API does
		svcs = svcs[1:]
	}
	keys, err := e.d.Store.EnvKeys(e.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	dbs, err := e.d.Store.ListDatabases(e.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	links, addresses := map[string][]store.Link{}, map[string][]store.ServiceLink{}
	for _, svc := range svcs {
		if links[svc.ID], err = e.d.Store.ServiceLinks(svc.ID); err != nil {
			t.Fatal(err)
		}
		if addresses[svc.ID], err = e.d.Store.ServiceAddresses(svc.ID); err != nil {
			t.Fatal(err)
		}
	}
	out, err := blueprint.Export(svcs, keys, dbs, links, addresses)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// Committing a project's own export changes nothing it runs with, the first
// time and every time after, and a branch with it previews the same project.
//
// CI (which sets CI) tries all 60 projects, a run by hand the first 15: with
// the race detector each takes about half a second. CI=1 go test runs them all.
func TestExportRoundTripProperty(t *testing.T) {
	seeds := uint64(15)
	if os.Getenv("CI") != "" {
		seeds = 60
	}
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			e := setup(t)
			randomProject(t, e, rand.New(rand.NewPCG(seed, 1))) //nolint:gosec // G404: a fixed seed makes a failing project repeatable
			before := e.state(t)
			if !slices.ContainsFunc(slices.Collect(maps.Keys(before)), func(k string) bool { return !strings.HasPrefix(k, "database ") }) {
				t.Skip("nothing deployed")
			}
			file := e.export(t)
			e.b.SetFile("", file)
			for i, commit := range []string{"a", "b"} {
				for name, dep := range e.release(t, strings.Repeat(commit, 40)) {
					if dep.Status != "live" {
						t.Fatalf("release %d of %s: %s\n%s", i, name, dep.Error, file)
					}
				}
				if after := e.state(t); !reflect.DeepEqual(after, before) {
					t.Fatalf("release %d changed the project\nbefore %q\nafter  %q\n%s", i, before, after, file)
				}
				if again := e.export(t); again != file {
					t.Fatalf("the export changed\n%s\n---\n%s", file, again)
				}
			}
			for _, dep := range e.previewStack(t, "feat", "c") {
				sealed, err := e.d.Store.Env(dep.ServiceID, store.EnvPreview)
				if err != nil {
					t.Fatal(err)
				}
				for _, k := range dep.PlainEnv { // addresses, and what hanrel says of the service
					delete(dep.Env, k)
				}
				for k, v := range dep.Env {
					want, err1 := e.d.open(map[string][]byte{k: sealed[k]})
					got, err2 := e.d.open(map[string][]byte{k: v})
					if err1 != nil || err2 != nil || want[k] != got[k] {
						t.Fatalf("preview env %s differs: %v %v", k, err1, err2)
					}
				}
				if len(dep.Env) != len(sealed) {
					t.Fatalf("preview of %s has %d values, want %d", dep.ServiceID, len(dep.Env), len(sealed))
				}
			}
		})
	}
}
