package deploy

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// A linked service gets the credentials in its env snapshot, a plain value
// wins, and neither the URL nor the password alone reaches a log.
func TestLinkedDatabaseEnv(t *testing.T) {
	e := setup(t)
	d, p := e.d, e.p
	_, made, err := d.Store.CreateToken(store.Token{TeamID: p.TeamID})
	if err != nil {
		t.Fatal(err)
	}
	tok := store.Actor{TokenID: made.ID, TeamID: made.TeamID}
	const pw = "00112233445566778899aabbccddeeff"
	sealed, err := secrets.Seal(d.Key, []byte(pw))
	if err != nil {
		t.Fatal(err)
	}
	web, _ := d.Store.PrimaryService(p.ID)
	pg, err := d.Store.CreateDatabase(tok, store.Database{ProjectID: p.ID, Name: "db1", Engine: store.Postgres, Version: "18", Password: sealed}, []string{web.ID})
	if err != nil {
		t.Fatal(err)
	}
	cache, err := d.Store.CreateDatabase(tok, store.Database{ProjectID: p.ID, Name: "cache", Engine: store.Redis, Version: "8", Password: sealed}, []string{web.ID})
	if err != nil {
		t.Fatal(err)
	}
	for key, l := range map[string]struct {
		db   store.Database
		prop string
	}{"PGHOST": {pg, "host"}, "PGPORT": {pg, "port"}, "PGUSER": {pg, "user"}, "PGDATABASE": {pg, "database"}, "CACHE_PORT": {cache, "port"}, "MINE": {pg, "url"}} {
		if err := d.Store.SetLink(tok, web, l.db, key, l.prop); err != nil {
			t.Fatal(err)
		}
	}
	e.setEnv(t, "MINE", "by hand")
	e.b.Output = "connecting to db1 port 5432 with " + pw + "\n"
	dep, err := d.Deploy(context.Background(), p.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	specs := e.r.Specs()
	env := specs[len(specs)-1].Env
	for k, want := range map[string]string{
		"DATABASE_URL": "postgresql://app:" + pw + "@db1:5432/app", "REDIS_URL": "redis://default:" + pw + "@cache:6379/0",
		"PGHOST": "db1", "PGPORT": "5432", "PGUSER": "app", "PGDATABASE": "app", "CACHE_PORT": "6379", "MINE": "by hand",
	} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
	raw, err := os.ReadFile(BuildLogPath(e.dataDir, dep.ID))
	if err != nil {
		t.Fatal(err)
	}
	if log := string(raw); strings.Contains(log, pw) || !strings.Contains(log, "connecting to db1 port 5432 with [redacted]") {
		t.Errorf("build log: %q", log)
	}
}
