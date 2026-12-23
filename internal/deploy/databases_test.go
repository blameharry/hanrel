package deploy

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// A linked service gets the credentials in its env snapshot, a plain value
// wins, and neither the URL nor the password alone reaches a log.
func TestLinkedDatabaseEnv(t *testing.T) {
	e := setup(t)
	d, p := e.d, e.p
	_, tok, err := d.Store.CreateToken(store.Token{TeamID: p.TeamID})
	if err != nil {
		t.Fatal(err)
	}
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

// previewDBs is a Data that records what is asked of it.
type previewDBs struct {
	up    func()
	calls []string
	err   error
}

func (p *previewDBs) PreviewConn(db store.Database, pv store.Preview, _ string) (Conn, error) {
	return Conn{Engine: db.Engine, Host: db.Name, Port: 5432, User: pv.ID, Password: "previewpassword", Database: pv.ID}, nil
}

func (p *previewDBs) BringUp(string) error {
	p.calls = append(p.calls, "up")
	if p.up != nil {
		p.up()
	}
	return nil
}

func (p *previewDBs) ReadyPreview(context.Context, store.Preview) error {
	p.calls = append(p.calls, "ready")
	return p.err
}

func (p *previewDBs) ResetPreview(string) error {
	p.calls = append(p.calls, "reset")
	return nil
}

func (p *previewDBs) DetachPreview(context.Context, string) error {
	p.calls = append(p.calls, "detach")
	return nil
}

func (p *previewDBs) DropPreview(context.Context, string) error {
	p.calls = append(p.calls, "drop")
	return nil
}

func (p *previewDBs) take() string {
	s := strings.Join(p.calls, " ")
	p.calls = nil
	return s
}

func TestPreviewDatabaseHooks(t *testing.T) {
	e := setup(t)
	dbs := &previewDBs{}
	e.d.Data = dbs
	_, tok, err := e.d.Store.CreateToken(store.Token{TeamID: e.p.TeamID})
	if err != nil {
		t.Fatal(err)
	}
	const production = "00112233445566778899aabbccddeeff"
	sealed, err := secrets.Seal(e.d.Key, []byte(production))
	if err != nil {
		t.Fatal(err)
	}
	web, _ := e.d.Store.PrimaryService(e.p.ID)
	pg, err := e.d.Store.CreateDatabase(tok, store.Database{ProjectID: e.p.ID, Name: "main", Engine: store.Postgres, Version: "18", Password: sealed}, []string{web.ID})
	if err != nil {
		t.Fatal(err)
	}
	cache, err := e.d.Store.CreateDatabase(tok, store.Database{ProjectID: e.p.ID, Name: "cache", Engine: store.Redis, Version: "8", Password: sealed}, []string{web.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, db := range []store.Database{pg, cache} {
		if err := e.d.Store.SetDatabaseStatus(db.ID, store.DBAvailable, ""); err != nil {
			t.Fatal(err)
		}
	}
	web.Config.PreviewSeed = []string{"node", "seed.js"}
	if err := e.d.Store.SetServiceConfig(web, web.Config); err != nil {
		t.Fatal(err)
	}
	// The real PreviewConn records the row previewData looks for.
	record := func(pv store.Preview) {
		t.Helper()
		if _, err := e.d.Store.AddPreviewDatabase(store.PreviewDatabase{PreviewID: pv.ID, DatabaseID: pg.ID, Password: sealed, Network: PreviewNetwork(e.p, pv)}); err != nil {
			t.Fatal(err)
		}
	}
	push := func(branch, commit string) (store.Deploy, error) {
		t.Helper()
		dep, err := prepareOne(e.d, e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: branch}, SHA: commit})
		if err != nil {
			t.Fatal(err)
		}
		record(store.Preview{ID: dep.PreviewID})
		return e.d.Execute(context.Background(), dep)
	}

	// A seed that fails fails the deploy, and the databases start over.
	e.r.JobExit = 3
	dep, err := push("feat", sha("a"))
	if err == nil || !strings.Contains(err.Error(), "previewSeed: exit code 3") || dbs.take() != "ready reset" || len(e.r.Running()) != 0 {
		t.Fatalf("failed seed: %v", err)
	}
	e.r.JobExit = 0
	if dep, err = push("feat", sha("b")); err != nil || dbs.take() != "ready" {
		t.Fatalf("seed: %v", err)
	}
	jobs := e.r.Jobs()
	seed := jobs[len(jobs)-1]
	if len(jobs) != 2 || strings.Join(seed.Entrypoint, " ") != "node seed.js" || seed.Port != 0 || seed.Volume != nil || seed.Network != PreviewNetwork(e.p, store.Preview{ID: dep.PreviewID}) {
		t.Fatalf("seed ran as %+v", seed)
	}
	specs := e.r.Specs()
	for what, env := range map[string]map[string]string{"seed": seed.Env, "service": specs[len(specs)-1].Env} {
		if want := "postgresql://" + dep.PreviewID + ":previewpassword@main:5432/" + dep.PreviewID; env["DATABASE_URL"] != want {
			t.Errorf("%s: DATABASE_URL = %s", what, env["DATABASE_URL"])
		}
		if _, ok := env["REDIS_URL"]; ok {
			t.Errorf("%s got the address of production's Redis", what)
		}
		for k, v := range env {
			if strings.Contains(v, production) {
				t.Errorf("%s got production's password in %s", what, k)
			}
		}
	}
	raw, err := os.ReadFile(BuildLogPath(e.dataDir, dep.ID))
	if err != nil || strings.Contains(string(raw), "previewpassword") || !strings.Contains(string(raw), "previewSeed") {
		t.Fatalf("build log: %s %v", raw, err)
	}
	// The next push does not seed again.
	if dep, err = push("feat", sha("c")); err != nil || len(e.r.Jobs()) != 2 || dbs.take() != "ready" {
		t.Fatalf("second push: %v, %d jobs", err, len(e.r.Jobs()))
	}
	// A server that is down fails the preview, not production.
	dbs.err = errors.New("database main is failed")
	if _, err := push("feat", sha("d")); err == nil || !strings.Contains(err.Error(), "main is failed") {
		t.Fatalf("server down: %v", err)
	}
	dbs.err = nil
	if _, err := e.d.Deploy(context.Background(), e.p.ID, "main"); err != nil {
		t.Fatal(err)
	}
	dbs.take()

	// A fork gets no database unless the project gives forks the preview env.
	fork := PreviewDeploy{Preview: store.Preview{Branch: "x", PR: 5, Fork: true}, SHA: sha("e"), FetchRef: "refs/pull/5/head"}
	previewOK(t, e, fork)
	specs = e.r.Specs()
	if _, ok := specs[len(specs)-1].Env["DATABASE_URL"]; ok || dbs.take() != "" || len(e.r.Jobs()) != 2 {
		t.Fatal("a fork got a database without the opt-in")
	}
	if _, err := e.d.Store.SetForkPreviewEnv(e.p.TeamID, e.p.ID, true); err != nil {
		t.Fatal(err)
	}
	fork.SHA = sha("f")
	previewOK(t, e, fork)
	specs = e.r.Specs()
	if u := specs[len(specs)-1].Env["DATABASE_URL"]; !strings.Contains(u, "previewpassword") {
		t.Fatalf("opted in: DATABASE_URL = %q", u)
	}
	dbs.take()

	if err := e.d.StopPreview(context.Background(), dep.PreviewID); err != nil || dbs.take() != "detach" {
		t.Fatalf("stop: %v", err)
	}
	if err := e.d.TeardownPreview(context.Background(), dep.PreviewID); err != nil || dbs.take() != "drop" {
		t.Fatalf("teardown: %v", err)
	}
	if slices.Contains(e.r.Networks(), PreviewNetwork(e.p, store.Preview{ID: dep.PreviewID})) {
		t.Fatal("the preview's network is left")
	}
}

// One push declares a database and the service that uses it: the deploy waits
// for the database, and a branch's preview gets its own by the same file.
func TestBlueprintDatabases(t *testing.T) {
	e := setup(t)
	dbs := &previewDBs{}
	dbs.up = func() {
		all, _ := e.d.Store.ListDatabases(e.p.ID)
		go func() {
			time.Sleep(2 * databasePoll)
			if err := e.d.Store.SetDatabaseStatus(all[0].ID, store.DBAvailable, ""); err != nil {
				t.Error(err)
			}
		}()
	}
	e.d.Data = dbs
	const file = `
databases: [{name: main, engine: postgres, version: 17, memoryMB: 512}]
services:
  - name: web
    type: web
    env: [{key: DATABASE_URL, fromDatabase: {name: main}}, {key: PGHOST, fromDatabase: {name: main, property: host}}]
`
	e.b.SetFile("", file)
	dep := e.release(t, sha("a"))["web"]
	db, err := e.d.Store.GetDatabase(e.p.ID, "main")
	if err != nil || dep.Status != "live" || db.Status != store.DBAvailable || db.Version != "17" || dbs.take() != "up" {
		t.Fatalf("release: %+v, database %+v, %v", dep, db, err)
	}
	c, err := ProductionConn(e.d.Key, db)
	if err != nil {
		t.Fatal(err)
	}
	specs := e.r.Specs()
	if env := specs[len(specs)-1].Env; env["DATABASE_URL"] != c.URL() || env["PGHOST"] != "main" {
		t.Fatalf("env: %v", env)
	}
	if vals, err := e.d.SecretValues(dep); err != nil || slices.ContainsFunc(vals, func(v []byte) bool { return string(v) == "main" }) {
		t.Fatalf("the host is redacted from logs (%v)", err)
	}

	pv := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("b")})
	specs = e.r.Specs()
	if env := specs[len(specs)-1].Env; env["DATABASE_URL"] != "postgresql://"+pv.PreviewID+":previewpassword@main:5432/"+pv.PreviewID {
		t.Fatalf("preview env: %v", env)
	}

	// A branch that adds a database nobody runs yet is told what to do.
	e.b.SetFile("", strings.ReplaceAll(file, "main", "extra"))
	refused, err := prepareOne(e.d, e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "other"}, SHA: sha("c")})
	if err != nil || refused.Status != "failed" || !strings.Contains(refused.Error, "merge the file") {
		t.Fatalf("a new database in a branch: %+v %v", refused, err)
	}
	if all, _ := e.d.Store.ListDatabases(e.p.ID); len(all) != 1 {
		t.Fatalf("a branch made a database: %+v", all)
	}
}
