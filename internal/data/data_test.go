package data

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/data/datatest"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

type fixture struct {
	file string // hanrel.db
	m    *Manager
	r    *datatest.Runner
	st   *store.Store
	p    store.Project
	tok  store.Actor
}

func setup(t *testing.T) fixture {
	t.Helper()
	file := filepath.Join(t.TempDir(), "hanrel.db")
	st, err := store.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	if err != nil {
		t.Fatal(err)
	}
	_, tok, err := st.CreateToken(store.Token{TeamID: store.DefaultTeam})
	if err != nil {
		t.Fatal(err)
	}
	r := &datatest.Runner{}
	m := &Manager{Store: st, Runner: r, Key: make([]byte, 32), ReadyTimeout: 50 * time.Millisecond, DataDir: t.TempDir()}
	t.Cleanup(m.Wait)
	return fixture{file: file, m: m, r: r, st: st, p: p, tok: store.Actor{TokenID: tok.ID, TeamID: tok.TeamID, Role: store.RoleOwner}}
}

func (f fixture) create(t *testing.T, name, engine string) store.Database {
	t.Helper()
	db, err := f.m.Create(f.tok, store.Database{ProjectID: f.p.ID, Name: name, Engine: engine}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	return f.get(t, db.ID)
}

func (f fixture) get(t *testing.T, id string) store.Database {
	t.Helper()
	db, err := f.st.GetDatabase(f.p.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestCreate(t *testing.T) {
	for _, engine := range []string{store.Postgres, store.Redis} {
		f := setup(t)
		db := f.create(t, "main", engine)
		if db.Status != store.DBAvailable || db.Error != "" {
			t.Fatalf("%s: %+v", engine, db)
		}
		raw, err := secrets.Open(f.m.Key, db.Password)
		pw := string(raw)
		if err != nil || len(pw) != 48 {
			t.Fatalf("%s: password of %d characters, %v", engine, len(pw), err)
		}
		spec, ok := f.r.Running(Container(db.ID))
		if !ok || spec.Network != "hanrel-shop" || spec.Alias != "main" || strings.HasPrefix(spec.User, "0") || !strings.Contains(spec.Image, "@sha256:") {
			t.Fatalf("%s: %+v", engine, spec)
		}
		// The password is never in an argv.
		for _, e := range f.r.Execs("") {
			if strings.Contains(strings.Join(e.Cmd, " "), pw) {
				t.Fatalf("%s: password in the argv of %v", engine, e.Cmd[0])
			}
		}
		if strings.Contains(strings.Join(append(spec.Cmd, spec.Entrypoint...), " "), pw) {
			t.Fatalf("%s: password in the container's argv", engine)
		}
	}
}

func TestCreateFails(t *testing.T) {
	f := setup(t)
	f.r.OnExec = func(e datatest.Exec, _ io.Writer) error {
		if e.Cmd[0] == "psql" {
			return errors.New("near " + e.Stdin)
		}
		return nil
	}
	db := f.create(t, "main", store.Postgres)
	raw, _ := secrets.Open(f.m.Key, db.Password)
	if db.Status != store.DBFailed || db.Error == "" || strings.Contains(db.Error, string(raw)) {
		t.Fatalf("status %s, error %q", db.Status, db.Error)
	}
	// A change tries again.
	f.r.OnExec = nil
	if _, err := f.m.Configure(f.tok, db, set(store.DatabaseConfig{MemoryMB: 512})); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	db = f.get(t, db.ID)
	spec, _ := f.r.Running(Container(db.ID))
	if db.Status != store.DBAvailable || !strings.Contains(db.Error, "left as they are") || spec.Limits.MemoryBytes != 512<<20 || !slices.Contains(spec.Cmd, "shared_buffers=128MB") {
		t.Fatalf("after the change: %+v %+v", db, spec)
	}

	f.r.OnExec = func(datatest.Exec, io.Writer) error { return errors.New("refused") }
	if db = f.create(t, "slow", store.Redis); db.Status != store.DBFailed || !strings.Contains(db.Error, "not ready") {
		t.Fatalf("never ready: %+v", db)
	}
	// Through the deployer, as serve wires it: the stored error is the plain
	// sentence, without the table or the command.
	f.m.Egress = (&deploy.Deployer{Egress: func(context.Context) error {
		return errors.New("table inet hanrel_host_egress: run sudo systemctl reload-or-restart hanrel-egress")
	}}).CheckEgress
	db = f.create(t, "open", store.Redis)
	if _, running := f.r.Running(Container(db.ID)); running || db.Status != store.DBFailed || db.Error != deploy.ErrPaused.Error() {
		t.Fatalf("started without the egress policy: %+v", db)
	}
}

func TestDelete(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	f.r.Fail("RemoveVolume", errors.New("volume is in use"))
	if err := f.m.Delete(f.tok, db, true); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if db = f.get(t, db.ID); db.Status != store.DBDeleting || !strings.Contains(db.Error, "in use") {
		t.Fatalf("the leftover volume is not on record: %+v", db)
	}
	// A restart finishes the job, and never starts the database again.
	f.r.Fail("RemoveVolume", nil)
	done, err := f.m.Restore()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if _, err := f.st.GetDatabase(f.p.ID, db.ID); !errors.Is(err, store.ErrNotFound) || len(volumes(f.r)) != 0 {
		t.Fatalf("row %v, volumes %v", err, volumes(f.r))
	}
	if _, running := f.r.Running(Container(db.ID)); running {
		t.Fatal("container left")
	}
}

// A restart resumes what it cut off, and one broken database does not stop
// the others.
func TestRestore(t *testing.T) {
	f := setup(t)
	good, bad := f.create(t, "good", store.Redis), f.create(t, "bad", store.Redis)
	if err := f.st.SetDatabaseStatus(good.ID, store.DBCreating, ""); err != nil {
		t.Fatal(err)
	}
	f.r.OnExec = func(e datatest.Exec, _ io.Writer) error {
		if e.Container == Container(bad.ID) {
			return errors.New("refused")
		}
		return nil
	}
	done, err := f.m.Restore()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if g, b := f.get(t, good.ID), f.get(t, bad.ID); g.Status != store.DBAvailable || b.Status != store.DBFailed {
		t.Fatalf("good %s, bad %s", g.Status, b.Status)
	}
	// After a shutdown nothing new starts, but the row waits for the next start.
	if err := f.m.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if db := f.create(t, "late", store.Redis); db.Status != store.DBCreating {
		t.Fatalf("late: %+v", db)
	}
}

func TestVersion(t *testing.T) {
	for engine, vs := range images {
		if v, err := store.DatabaseVersion(engine, ""); err != nil || vs[v].image == "" {
			t.Errorf("%s default: %q %v", engine, v, err)
		}
		for v, i := range vs {
			if _, err := store.DatabaseVersion(engine, v); err != nil {
				t.Errorf("%s %s has an image but is not offered", engine, v)
			}
			if _, digest, ok := strings.Cut(i.image, "@sha256:"); !ok || len(digest) != 64 {
				t.Errorf("%s %s is not pinned: %s", engine, v, i.image)
			}
		}
	}
	for _, v := range []string{"16", "17", "18"} { // offered, so there must be an image
		if images[store.Postgres][v].image == "" {
			t.Errorf("postgres %s has no image", v)
		}
	}
	for _, bad := range [][2]string{{"mysql", ""}, {store.Postgres, "9"}, {store.Redis, "latest"}} {
		if _, err := store.DatabaseVersion(bad[0], bad[1]); err == nil {
			t.Errorf("%v passed", bad)
		}
	}
}

// Once a database has held data, a missing volume is never replaced by an
// empty one; before that, a failed first start begins again from nothing.
func TestMissingVolume(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	f.r.LoseVolume(db.Volume)
	done, err := f.m.Restore()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	db = f.get(t, db.ID)
	if db.Status != store.DBFailed || !strings.Contains(db.Error, "missing") || len(volumes(f.r)) != 0 {
		t.Fatalf("%s %q, volumes %v", db.Status, db.Error, volumes(f.r))
	}
	if _, err := f.m.Configure(f.tok, db, set(store.DatabaseConfig{MemoryMB: 512})); err != nil { // a retry does not either
		t.Fatal(err)
	}
	f.m.Wait()
	if db = f.get(t, db.ID); db.Status != store.DBFailed || len(volumes(f.r)) != 0 {
		t.Fatalf("after a retry: %s, volumes %v", db.Status, volumes(f.r))
	}

	f.r.OnExec = func(datatest.Exec, io.Writer) error { return errors.New("refused") }
	young := f.create(t, "young", store.Postgres)
	if young.Status != store.DBFailed || young.Initialized {
		t.Fatalf("%+v", young)
	}
	f.r.LoseVolume(young.Volume)
	f.r.OnExec = nil
	if _, err := f.m.Configure(f.tok, young, set(young.Config)); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if young = f.get(t, young.ID); young.Status != store.DBAvailable || !young.Initialized {
		t.Fatalf("a first start cannot be tried again: %+v", young)
	}
}

// A change that fails before the running server was touched leaves it
// available, and says so.
func TestStillRunning(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Redis)
	raw, err := secrets.Open(f.m.Key, db.Password)
	if err != nil {
		t.Fatal(err)
	}
	f.r.Fail("StartDatabase", &runtime.ErrStillRunning{Err: errors.New("pull: 429 " + string(raw))})
	if _, err := f.m.Configure(f.tok, db, set(store.DatabaseConfig{MemoryMB: 512})); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if db = f.get(t, db.ID); db.Status != store.DBAvailable || !strings.Contains(db.Error, "still running") || strings.Contains(db.Error, string(raw)) {
		t.Fatalf("%s %q", db.Status, db.Error)
	}
}

// forget puts back what an older hanrel.db says of a database.
func (f fixture) forget(t *testing.T, db store.Database) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+f.file+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec(`UPDATE databases SET initialized = 0, volume = ? WHERE id = ?`, db.Volume, db.ID); err != nil {
		t.Fatal(err)
	}
}

func volumes(r *datatest.Runner) []string {
	names, _ := r.VolumeNames(context.Background()) // the fake never fails
	return names
}

// hanrel.db can be older than the volumes (a reverted update, a restored copy).
// A used volume keeps its data whatever the row says, and an unmarked one is
// set aside, never emptied. Only deleting the database removes them.
func TestRowOlderThanVolume(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	f.forget(t, db)
	done, err := f.m.Restore()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	got := f.get(t, db.ID)
	if got.Volume != db.Volume || !got.Initialized || got.Status != store.DBAvailable || got.Error != "" || len(volumes(f.r)) != 1 {
		t.Fatalf("a used volume was not taken back: %+v, volumes %v", got, volumes(f.r))
	}

	raw, err := f.st.CreateDatabase(f.tok, store.Database{ProjectID: f.p.ID, Name: "cut", Engine: store.Redis, Version: "8", Password: db.Password}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.r.AddVolume(raw.Volume)
	if _, err := f.m.Configure(f.tok, raw, set(raw.Config)); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	cut := f.get(t, raw.ID)
	if cut.Status != store.DBAvailable || cut.Volume == raw.Volume || !strings.Contains(cut.Error, raw.Volume) || !slices.Contains(volumes(f.r), raw.Volume) {
		t.Fatalf("an unmarked volume was not set aside: %+v, volumes %v", cut, volumes(f.r))
	}
	// A row from before the move names the volume set aside. The marked one is
	// found all the same, and no third one is made.
	older := cut
	older.Volume = raw.Volume
	f.forget(t, older)
	done, err = f.m.Restore()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if got := f.get(t, cut.ID); got.Volume != cut.Volume || got.Status != store.DBAvailable || got.Error != "" || len(volumes(f.r)) != 3 {
		t.Fatalf("with a row from before the move: %+v, volumes %v", got, volumes(f.r))
	}
	if err := f.m.Delete(f.tok, cut, true); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if v := volumes(f.r); len(v) != 1 || v[0] != db.Volume {
		t.Fatalf("after deleting it: %v", v)
	}
}

// Two marked volumes and a row that names neither: a person decides.
func TestAmbiguousVolumes(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Redis)
	for _, name := range []string{Container(db.ID) + "-a", Container(db.ID) + "-b"} {
		f.r.AddVolume(name)
		f.r.MarkVolume(name)
	}
	f.r.LoseVolume(db.Volume)
	f.forget(t, db)
	done, err := f.m.Restore()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if db = f.get(t, db.ID); db.Status != store.DBFailed || !strings.Contains(db.Error, "-a, ") || !strings.Contains(db.Error, "-b") || len(volumes(f.r)) != 2 {
		t.Fatalf("%s %q %v", db.Status, db.Error, volumes(f.r))
	}
}

// A first start that keeps failing stops making volumes, and names them.
func TestFirstStartCap(t *testing.T) {
	f := setup(t)
	f.r.OnExec = func(e datatest.Exec, _ io.Writer) error {
		if e.Cmd[0] == "psql" {
			return errors.New("refused")
		}
		return nil
	}
	db := f.create(t, "main", store.Postgres)
	for range 10 {
		if _, err := f.m.Configure(f.tok, db, set(db.Config)); err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
	}
	db = f.get(t, db.ID)
	left := volumes(f.r)
	if len(left) != maxAside || db.Status != store.DBFailed {
		t.Fatalf("%d volumes after 11 tries: %s", len(left), db.Status)
	}
	for _, name := range left {
		if !strings.Contains(db.Error, name) {
			t.Errorf("error does not name %s: %s", name, db.Error)
		}
	}
	// One that never came up is failed, also if only a change could not be made.
	f.r.Fail("StartDatabase", &runtime.ErrStillRunning{Err: errors.New("pull")})
	young := f.create(t, "young", store.Redis)
	if young.Status != store.DBFailed {
		t.Fatalf("never initialized, and %s", young.Status)
	}
}

func set(c store.DatabaseConfig) func(*store.DatabaseConfig) error {
	return func(p *store.DatabaseConfig) error { *p = c; return nil }
}
