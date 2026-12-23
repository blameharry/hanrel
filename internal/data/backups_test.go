package data

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/data/datatest"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/s3"
	"github.com/blameharry/hanrel/internal/store"
)

func TestDue(t *testing.T) {
	day := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, time.UTC) }
	db := store.Database{Status: store.DBAvailable, CreatedAt: day(1, 0, 0)}
	b := func(kind, status string, at time.Time) store.Backup {
		return store.Backup{Kind: kind, Status: status, StartedAt: at}
	}
	for name, c := range map[string]struct {
		at   time.Time
		all  []store.Backup
		want bool
	}{
		"never backed up":              {day(10, 12, 0), nil, true},
		"before tonight, last done":    {day(10, 2, 59), []store.Backup{b("scheduled", "done", day(9, 3, 5))}, false},
		"tonight":                      {day(10, 3, 0), []store.Backup{b("scheduled", "done", day(9, 3, 5))}, true},
		"done tonight":                 {day(10, 9, 0), []store.Backup{b("scheduled", "done", day(10, 3, 5))}, false},
		"a manual one does not count":  {day(10, 9, 0), []store.Backup{b("manual", "done", day(10, 3, 5))}, true},
		"failed just now":              {day(10, 3, 30), []store.Backup{b("scheduled", "failed", day(10, 3, 5))}, false},
		"failed an hour ago":           {day(10, 4, 10), []store.Backup{b("scheduled", "failed", day(10, 3, 5))}, true},
		"failed, then done":            {day(10, 9, 0), []store.Backup{b("scheduled", "done", day(10, 4, 5)), b("scheduled", "failed", day(10, 3, 5))}, false},
		"missed while hanrel was down": {day(10, 20, 0), []store.Backup{b("scheduled", "done", day(7, 3, 5))}, true},
		"another time zone":            {day(10, 3, 0).In(time.FixedZone("", 5*3600+1800)), nil, true},
	} {
		if got := due(db, c.all, c.at); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	young := db
	young.CreatedAt = day(10, 4, 0)
	failed := db
	failed.Status = store.DBFailed
	if due(young, nil, day(10, 5, 0)) {
		t.Error("a database made since is due")
	}
	if !due(failed, nil, day(10, 5, 0)) {
		t.Error("a failed database is skipped in silence")
	}
}

func TestExpired(t *testing.T) {
	now := time.Now()
	var all []store.Backup // newest first
	for i := range 10 {
		at := now.Add(-time.Duration(i) * 24 * time.Hour)
		for _, kind := range []string{store.BackupScheduled, store.BackupManual, store.BackupFinal, store.BackupRestore} {
			all = append(all, store.Backup{ID: kind, Kind: kind, Status: store.BackupDone, StartedAt: at})
		}
		all = append(all, store.Backup{ID: "failed", Kind: store.BackupManual, Status: store.BackupFailed, StartedAt: at})
	}
	count := func(keep int64) map[string]int {
		n := map[string]int{}
		for _, b := range expired(all, keep, now) {
			n[b.ID]++
		}
		return n
	}
	if n := count(0); n[store.BackupScheduled] != 3 || n[store.BackupRestore] != 3 || n[store.BackupManual] != 0 || n[store.BackupFinal] != 0 || n["failed"] != 2 {
		t.Errorf("default: %v", n)
	}
	if n := count(1); n[store.BackupScheduled] != 9 {
		t.Errorf("keep one: %v", n)
	}
}

func TestScheduledAndPrune(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	broken := f.create(t, "broken", store.Redis)
	if _, err := f.m.Configure(f.tok, db, set(store.DatabaseConfig{Backups: 2})); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	f.r.OnExec = func(e datatest.Exec, w io.Writer) error {
		if e.Container == Container(broken.ID) {
			return errors.New("refused")
		}
		if e.Cmd[0] == "pg_dump" {
			_, _ = io.WriteString(w, "dump")
		}
		return nil
	}
	// Rows are stamped with the real time, so each pass, a day or more later, finds the
	// last one from an earlier night.
	for i := range 4 {
		f.m.scheduled(time.Now().Add(time.Duration(i+1) * 36 * time.Hour))
		f.m.Wait()
	}
	if bs, err := f.st.ListBackups(f.p.ID, broken.ID); err != nil || len(bs) == 0 || bs[0].Status != store.BackupFailed {
		t.Fatalf("the broken one: %+v %v", bs, err)
	}
	bs, err := f.st.ListBackups(f.p.ID, db.ID)
	if err != nil || len(bs) != 2 {
		t.Fatalf("%d backups kept, %v", len(bs), err)
	}
	files, err := os.ReadDir(f.m.backupDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bs {
		if fi, err := os.Stat(f.m.backupPath(b.ID)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", b.ID, fi, err)
		}
	}
	if len(files) != 2 {
		t.Errorf("files: %v", files)
	}
	if di, err := os.Stat(f.m.backupDir()); err != nil || di.Mode().Perm() != 0o700 {
		t.Errorf("directory: %v %v", di, err)
	}
}

// A failed dump leaves no file, is on record, and never holds a secret.
func TestBackupFails(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Redis)
	for what, exec := range map[string]func(datatest.Exec, io.Writer) error{
		"error": func(e datatest.Exec, w io.Writer) error {
			_, _ = io.WriteString(w, "half a du")
			return errors.New("lost " + strings.Join(e.Env, " "))
		},
		"empty": func(datatest.Exec, io.Writer) error { return nil },
	} {
		f.r.OnExec = exec
		b, err := f.m.Backup(f.tok, db)
		if err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
		b, err = f.st.GetBackup(f.p.ID, b.ID)
		if err != nil || b.Status != store.BackupFailed || b.Error == "" || b.Local {
			t.Fatalf("%s: %+v %v", what, b, err)
		}
		if what == "error" && !strings.Contains(b.Error, "REDISCLI_AUTH=[redacted]") {
			t.Errorf("error: %s", b.Error)
		}
		if _, err := f.m.RestoreBackup(f.tok, db, b); !errors.Is(err, store.ErrBusy) {
			t.Errorf("%s: a failed backup can be restored: %v", what, err)
		}
	}
	if left, _ := os.ReadDir(f.m.backupDir()); len(left) != 0 {
		t.Errorf("files left: %v", left)
	}
}

func TestFinalBackup(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	f.r.OnExec = func(e datatest.Exec, _ io.Writer) error {
		if e.Cmd[0] == "pg_dump" {
			return errors.New("disk full")
		}
		return nil
	}
	if err := f.m.Delete(f.tok, db, false); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if db = f.get(t, db.ID); db.Status != store.DBDeleting || !strings.Contains(db.Error, "disk full") || len(volumes(f.r)) != 1 {
		t.Fatalf("deleted without its final backup: %+v, volumes %v", db, volumes(f.r))
	}
	// The user can go on without it.
	if err := f.m.Delete(f.tok, db, true); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if _, err := f.st.GetDatabase(f.p.ID, db.ID); !errors.Is(err, store.ErrNotFound) || len(volumes(f.r)) != 0 {
		t.Fatalf("still there: %v, volumes %v", err, volumes(f.r))
	}

	f.r.OnExec = nil
	db = f.create(t, "main", store.Postgres)
	if err := f.m.Delete(f.tok, db, false); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	bs, err := f.st.ListBackups(f.p.ID, db.ID)
	if err != nil || len(bs) != 1 || bs[0].Kind != store.BackupFinal || bs[0].Status != store.BackupDone {
		t.Fatalf("final backup: %+v %v", bs, err)
	}
}

// backupOf takes a manual backup and returns it finished.
func (f fixture) backupOf(t *testing.T, db store.Database) store.Backup {
	t.Helper()
	b, err := f.m.Backup(f.tok, db)
	if err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if b, err = f.st.GetBackup(f.p.ID, b.ID); err != nil || b.Status != store.BackupDone {
		t.Fatalf("backup: %+v %v", b, err)
	}
	return b
}

// server plays the part of Postgres that a restore depends on: whether the
// swap is in place.
type server struct {
	mu      sync.Mutex
	swapped bool
	loads   int
	onLoad  func() error
	cut     context.CancelFunc // called right after the swap, like a crash
	onDrop  func() error       // while app_old is dropped
}

func (s *server) exec(e datatest.Exec, w io.Writer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cmd := strings.Join(e.Cmd, " ")
	switch {
	case strings.Contains(cmd, "--single-transaction"):
		s.loads++
		if s.onLoad != nil {
			return s.onLoad()
		}
	case strings.Contains(e.Stdin, "RENAME TO app_old"):
		s.swapped = true
		if s.cut != nil {
			s.cut()
			return context.Canceled
		}
	case strings.Contains(e.Stdin, "SELECT 'swapped'"):
		if s.swapped {
			_, _ = io.WriteString(w, "swapped\n")
		}
	case strings.Contains(e.Stdin, "DROP DATABASE IF EXISTS app_old"):
		if s.swapped && s.onDrop != nil {
			f := s.onDrop
			s.onDrop = nil
			s.swapped = false // the command goes on after hanrel is gone
			return f()
		}
		s.swapped = false
	case e.Cmd[0] == "pg_dump":
		_, _ = io.WriteString(w, "a dump of "+e.Container)
	}
	return nil
}

func (f fixture) restarted(t *testing.T) fixture {
	t.Helper()
	if err := f.m.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.m = &Manager{Store: f.st, Runner: f.r, Key: f.m.Key, ReadyTimeout: f.m.ReadyTimeout, DataDir: f.m.DataDir}
	t.Cleanup(f.m.Wait)
	done, err := f.m.Restore()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	return f
}

// Must-fix 1: a backup is loaded once for each request, and never by a start,
// a restart or a changed limit.
func TestRestoreRunsOnce(t *testing.T) {
	f := setup(t)
	srv := &server{}
	f.r.OnExec = srv.exec
	b := f.backupOf(t, f.create(t, "main", store.Postgres))
	db, err := f.m.Create(f.tok, store.Database{ProjectID: f.p.ID, Name: "copy", Engine: store.Postgres, RestoreFrom: b.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if db = f.get(t, db.ID); db.Status != store.DBAvailable || db.Error != "" || srv.loads != 1 {
		t.Fatalf("filled: %+v after %d loads", db, srv.loads)
	}
	if _, err := f.m.RestoreBackup(f.tok, db, b); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if srv.loads != 2 {
		t.Fatalf("%d loads after a manual restore", srv.loads)
	}
	f = f.restarted(t)
	if _, err := f.m.Configure(f.tok, db, set(store.DatabaseConfig{MemoryMB: 512})); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	f = f.restarted(t)
	if srv.loads != 2 {
		t.Fatalf("a start loaded a backup over live data: %d loads", srv.loads)
	}
	// And it is live data: deleting it takes a final backup.
	if err := f.m.Delete(f.tok, f.get(t, db.ID), false); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if bs, _ := f.st.ListBackups(f.p.ID, db.ID); len(bs) == 0 || bs[0].Kind != store.BackupFinal {
		t.Fatalf("no final backup: %+v", bs)
	}
}

// Must-fix 2: whatever a restart cut off is finished or marked failed.
func TestRestoreInterrupted(t *testing.T) {
	setupCut := func(t *testing.T, cutAfterSwap bool) (fixture, *server, store.Database, store.Restore) {
		f := setup(t)
		srv := &server{}
		f.r.OnExec = srv.exec
		db := f.create(t, "main", store.Postgres)
		b := f.backupOf(t, db)
		stop := func() {
			go func() { _ = f.m.Shutdown(context.Background()) }()
			for f.m.ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
		}
		if cutAfterSwap {
			srv.cut = stop
		} else {
			srv.onLoad = func() error { stop(); return context.Canceled }
		}
		r, err := f.m.RestoreBackup(f.tok, db, b)
		if err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
		srv.cut, srv.onLoad = nil, nil
		if db = f.get(t, db.ID); db.Status != store.DBRestoring {
			t.Fatalf("before the restart: %s", db.Status)
		}
		return f, srv, db, r
	}
	t.Run("before the swap", func(t *testing.T) {
		f, srv, db, r := setupCut(t, false)
		loads := srv.loads
		f = f.restarted(t)
		rs, err := f.st.ListRestores(db.ID)
		if db = f.get(t, db.ID); err != nil || rs[0].ID != r.ID || rs[0].Status != store.RestoreFailed || db.Status != store.DBAvailable ||
			!strings.Contains(db.Error, "restart") || !strings.Contains(db.Error, "unchanged") || srv.loads != loads {
			t.Fatalf("%+v, %s %q, %d loads", rs, db.Status, db.Error, srv.loads)
		}
	})
	t.Run("after the swap", func(t *testing.T) {
		f, srv, db, _ := setupCut(t, true)
		f = f.restarted(t)
		rs, err := f.st.ListRestores(db.ID)
		if db = f.get(t, db.ID); err != nil || rs[0].Status != store.RestoreDone || db.Status != store.DBAvailable || db.Error != "" || srv.swapped {
			t.Fatalf("%+v, %s %q", rs, db.Status, db.Error)
		}
	})
	// A database made from a backup is filled after the restart, once, and what
	// an app wrote meanwhile is backed up first.
	t.Run("filling a new one", func(t *testing.T) {
		f := setup(t)
		srv := &server{}
		f.r.OnExec = srv.exec
		b := f.backupOf(t, f.create(t, "main", store.Postgres))
		srv.onLoad = func() error {
			go func() { _ = f.m.Shutdown(context.Background()) }()
			for f.m.ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			return context.Canceled
		}
		db, err := f.m.Create(f.tok, store.Database{ProjectID: f.p.ID, Name: "copy", Engine: store.Postgres, RestoreFrom: b.ID}, nil)
		if err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
		srv.onLoad = nil
		f = f.restarted(t)
		bs, _ := f.st.ListBackups(f.p.ID, db.ID)
		if db = f.get(t, db.ID); db.Status != store.DBAvailable || db.Error != "" || srv.loads != 2 || len(bs) != 1 || bs[0].Kind != store.BackupRestore {
			t.Fatalf("%s %q, %d loads, backups %+v", db.Status, db.Error, srv.loads, bs)
		}
	})
	// One whose backup cannot be loaded never passes for a good one, also not
	// after a restart.
	t.Run("filling fails", func(t *testing.T) {
		f := setup(t)
		srv := &server{}
		f.r.OnExec = srv.exec
		b := f.backupOf(t, f.create(t, "main", store.Postgres))
		srv.onLoad = func() error { return &runtime.ErrExec{Code: 3} }
		db, err := f.m.Create(f.tok, store.Database{ProjectID: f.p.ID, Name: "copy", Engine: store.Postgres, RestoreFrom: b.ID}, nil)
		if err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
		for range 2 {
			if db = f.get(t, db.ID); !strings.Contains(db.Error, "does not have its contents") {
				t.Fatalf("%s %q", db.Status, db.Error)
			}
			f = f.restarted(t)
		}
	})
}

// crash is a shutdown in the middle of what calls it.
func (f fixture) crash() error {
	go func() { _ = f.m.Shutdown(context.Background()) }()
	for f.m.ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	return context.Canceled
}

// Killed while the replaced data is dropped, a restore that worked is recorded
// as done and never run again.
func TestRestoreKilledAtDrop(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		f := setup(t)
		srv := &server{}
		f.r.OnExec = srv.exec
		db := f.create(t, "main", store.Postgres)
		b := f.backupOf(t, db)
		srv.onDrop = f.crash
		var err error
		if fresh {
			db, err = f.m.Create(f.tok, store.Database{ProjectID: f.p.ID, Name: "copy", Engine: store.Postgres, RestoreFrom: b.ID}, nil)
		} else {
			_, err = f.m.RestoreBackup(f.tok, db, b)
		}
		if err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
		if srv.onDrop != nil {
			t.Fatal("not killed at the drop")
		}
		f = f.restarted(t)
		rs, _ := f.st.ListRestores(db.ID)
		if db = f.get(t, db.ID); rs[0].Status != store.RestoreDone || srv.loads != 1 || db.Status != store.DBAvailable || db.Error != "" {
			t.Fatalf("fresh %v: %+v, %d loads, %s %q", fresh, rs, srv.loads, db.Status, db.Error)
		}
	}
}

// A Redis that does not start on its restored data goes back to the old, and
// the row and the restore agree wherever hanrel is killed on the way.
func TestRedisGoesBack(t *testing.T) {
	for _, killed := range []bool{false, true} {
		f := setup(t)
		db := f.create(t, "main", store.Redis)
		b := f.backupOf(t, db)
		r := &backRunner{Runner: f.r, old: db.Volume}
		if killed {
			r.onOld = f.crash
		}
		f.m.Runner = r
		if _, err := f.m.RestoreBackup(f.tok, db, b); err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
		if killed {
			f = f.restarted(t)
		}
		rs, _ := f.st.ListRestores(db.ID)
		got := f.get(t, db.ID)
		if rs[0].Status != store.RestoreFailed || got.Volume != db.Volume || got.Status != store.DBAvailable || len(volumes(f.r)) > 2 {
			t.Fatalf("killed %v: %+v, %+v, volumes %v", killed, rs[0], got, volumes(f.r))
		}
	}
}

// Killed right after the new volume is loaded and marked, before the row names
// it: the old data stays in use, or, if that was lost, the new is found.
func TestRedisKilledAfterMark(t *testing.T) {
	for _, lost := range []bool{false, true} {
		f := setup(t)
		db := f.create(t, "main", store.Redis)
		b := f.backupOf(t, db)
		if lost {
			f.r.LoseVolume(db.Volume)
			f = f.restarted(t)
		}
		touched := false
		f.r.OnExec = func(e datatest.Exec, w io.Writer) error {
			if strings.Contains(strings.Join(e.Cmd, " "), "--rdb") {
				_, _ = io.WriteString(w, "a dump")
			}
			if e.Container == loaderContainer(db.ID) && e.Cmd[0] == "touch" {
				touched = true
				f.r.Fail("RemoveVolume", errors.New("hanrel is gone")) // no cleanup after a kill
				return f.crash()
			}
			return nil
		}
		if _, err := f.m.RestoreBackup(f.tok, f.get(t, db.ID), b); err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
		f.r.OnExec = nil
		f.r.Fail("RemoveVolume", nil)
		if !touched {
			t.Fatal("the new volume is not marked before the switch")
		}
		f = f.restarted(t)
		f = f.restarted(t) // and it stays settled
		rs, _ := f.st.ListRestores(db.ID)
		got := f.get(t, db.ID)
		if got.Status != store.DBAvailable || lost != (got.Volume != db.Volume) || lost != (rs[0].Status == store.RestoreDone) {
			t.Fatalf("lost %v: %+v, %+v", lost, rs[0], got)
		}
	}
}

// backRunner refuses to start the database on any volume but old.
type backRunner struct {
	*datatest.Runner
	old   string
	onOld func() error // when it is started on old again
}

func (r *backRunner) StartDatabase(ctx context.Context, s runtime.DatabaseSpec) error {
	switch {
	case s.Network == "": // the loader
	case s.Volume.Name != r.old:
		return errors.New("will not start")
	case r.onOld != nil && r.moved():
		return r.onOld()
	}
	return r.Runner.StartDatabase(ctx, s)
}

func (r *backRunner) moved() bool {
	names, _ := r.VolumeNames(context.Background())
	return len(names) > 0 && len(r.Execs("dump.rdb")) > 0
}

// The server's own work after the last byte of a dump shows no progress, and is
// not cut off for it.
func TestLongIndexBuild(t *testing.T) {
	f := setup(t)
	srv := &server{}
	f.r.OnExec = srv.exec
	db := f.create(t, "main", store.Postgres)
	b := f.backupOf(t, db)
	f.m.Stall = 50 * time.Millisecond
	f.m.Runner = slowRunner{f.r, 4 * f.m.Stall}
	if _, err := f.m.RestoreBackup(f.tok, db, b); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if db = f.get(t, db.ID); db.Error != "" || srv.loads != 1 {
		t.Fatalf("%s %q", db.Status, db.Error)
	}
}

// slowRunner goes on working for a while after a restore has read its input.
type slowRunner struct {
	*datatest.Runner
	after time.Duration
}

func (r slowRunner) Exec(ctx context.Context, name string, s runtime.ExecSpec) error {
	if s.Cmd[0] == "pg_restore" {
		in, err := io.ReadAll(s.Stdin)
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.after):
		}
		s.Stdin = bytes.NewReader(in)
	}
	return r.Runner.Exec(ctx, name, s)
}

// Restoring into a database whose volume is lost never leaves an empty one in
// its place: failed or cut off, it waits for the lost volume as before.
func TestRestoreIntoLostVolume(t *testing.T) {
	for _, engine := range []string{store.Postgres, store.Redis} {
		for _, how := range []string{"damaged file", "load fails", "killed", "works"} {
			f := setup(t)
			srv := &server{}
			f.r.OnExec = func(e datatest.Exec, w io.Writer) error {
				if strings.Contains(strings.Join(e.Cmd, " "), "cat > /data/dump.rdb") {
					e.Cmd = []string{"pg_restore", "--single-transaction"} // the same hooks for Redis
				} else if strings.Contains(strings.Join(e.Cmd, " "), "--rdb") {
					e.Cmd = []string{"pg_dump"}
				}
				return srv.exec(e, w)
			}
			db := f.create(t, "main", engine)
			b := f.backupOf(t, db)
			f.r.LoseVolume(db.Volume)
			f = f.restarted(t)
			switch how {
			case "damaged file":
				if err := os.WriteFile(f.m.backupPath(b.ID), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "load fails":
				srv.onLoad = func() error { return &runtime.ErrExec{Code: 1} }
			case "killed":
				srv.onLoad = f.crash
			}
			if _, err := f.m.RestoreBackup(f.tok, f.get(t, db.ID), b); err != nil {
				t.Fatal(err)
			}
			f.m.Wait()
			if how == "killed" {
				srv.onLoad = nil
				f = f.restarted(t)
			}
			got := f.get(t, db.ID)
			if how == "works" {
				if got.Status != store.DBAvailable || got.Error != "" || got.Volume == db.Volume || len(volumes(f.r)) != 1 {
					t.Errorf("%s, %s: %s %q, volumes %v", engine, how, got.Status, got.Error, volumes(f.r))
				}
				continue
			}
			if got.Status != store.DBFailed || got.Volume != db.Volume || !strings.Contains(got.Error, "missing") || strings.Contains(got.Error, "unchanged") {
				t.Errorf("%s, %s: %s %q on %s", engine, how, got.Status, got.Error, got.Volume)
			}
			if _, running := f.r.Running(Container(db.ID)); running {
				t.Errorf("%s, %s: an empty server runs", engine, how)
			}
			// Bringing the lost volume back is enough.
			f.r.AddVolume(db.Volume)
			f.r.MarkVolume(db.Volume)
			f = f.restarted(t)
			if got = f.get(t, db.ID); got.Status != store.DBAvailable || got.Volume != db.Volume {
				t.Errorf("%s, %s, with the volume back: %+v", engine, how, got)
			}
		}
	}
}

// Undoing a failed restore into a lost database is killed between any two of its
// steps, or fails there: the empty server is never taken for the database.
func TestUndoStartOverKilled(t *testing.T) {
	for _, at := range []string{"stop", "retire", "row"} {
		for _, killed := range []bool{true, false} {
			f := setup(t)
			srv := &server{}
			f.r.OnExec = srv.exec
			db := f.create(t, "main", store.Postgres)
			b := f.backupOf(t, db)
			f.r.LoseVolume(db.Volume)
			f = f.restarted(t)
			r := &undoRunner{Runner: f.r, at: at}
			r.hit = func() error {
				if killed {
					return f.crash()
				}
				return errors.New("docker is not answering")
			}
			f.m.Runner = r
			srv.onLoad = func() error {
				r.armed = true
				return &runtime.ErrExec{Code: 1}
			}
			if _, err := f.m.RestoreBackup(f.tok, f.get(t, db.ID), b); err != nil {
				t.Fatal(err)
			}
			f.m.Wait()
			if r.armed {
				t.Fatalf("%s: never reached", at)
			}
			srv.onLoad = nil
			if !killed { // a changed limit starts the database too
				if _, err := f.m.Configure(f.tok, f.get(t, db.ID), set(store.DatabaseConfig{MemoryMB: 512})); err != nil {
					t.Fatal(err)
				}
				f.m.Wait()
			}
			f = f.restarted(t)
			got := f.get(t, db.ID)
			rs, _ := f.st.ListRestores(db.ID)
			if _, up := f.r.Running(Container(db.ID)); up || got.Status != store.DBFailed || got.Volume != db.Volume || !strings.Contains(got.Error, "missing") || len(volumes(f.r)) != 1 || rs[0].Status != store.RestoreFailed {
				t.Errorf("%s, killed %v: running %v, %s %q on %s, volumes %v, restore %s", at, killed, up, got.Status, got.Error, got.Volume, volumes(f.r), rs[0].Status)
			}
		}
	}
}

// undoRunner stops hanrel, once armed, right before a step of undoStartOver, or
// ("row") after the last one Docker sees.
type undoRunner struct {
	*datatest.Runner
	at    string
	armed bool
	hit   func() error
}

func (r *undoRunner) Stop(ctx context.Context, name string) error {
	if r.armed && r.at == "stop" {
		r.armed = false
		return r.hit()
	}
	return r.Runner.Stop(ctx, name)
}

func (r *undoRunner) RetireVolume(ctx context.Context, name string) error {
	if r.armed && r.at == "retire" {
		r.armed = false
		return r.hit()
	}
	err := r.Runner.RetireVolume(ctx, name)
	if r.armed && r.at == "row" {
		r.armed = false
		return r.hit()
	}
	return err
}

// The nightly prune leaves a backup alone that a restore waits for.
func TestPruneSparesWaitingRestore(t *testing.T) {
	f := setup(t)
	f.r.OnExec = (&server{}).exec
	db := f.create(t, "main", store.Postgres)
	if _, err := f.m.Configure(f.tok, db, set(store.DatabaseConfig{Backups: 1})); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	mk := func() store.Backup {
		b, err := f.st.CreateBackup(db, store.BackupScheduled)
		if err == nil {
			b, err = f.m.dump(context.Background(), b)
		}
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	older := mk()
	unlock := f.m.lock(db.ID) // the nightly dump
	if _, err := f.m.RestoreBackup(f.tok, f.get(t, db.ID), older); err != nil {
		t.Fatal(err)
	}
	mk()
	f.m.prune(context.Background(), f.get(t, db.ID), time.Now())
	if err := f.m.DeleteBackup(context.Background(), f.tok, older); !errors.Is(err, store.ErrBusy) {
		t.Fatalf("a person deleted it: %v", err)
	}
	unlock()
	f.m.Wait()
	if got := f.get(t, db.ID); got.Error != "" || got.Status != store.DBAvailable {
		t.Fatalf("%s %q", got.Status, got.Error)
	}
	// Once nothing waits for it, it goes, and nobody can start on it any more.
	f.m.prune(context.Background(), f.get(t, db.ID), time.Now())
	if _, err := f.st.GetBackup(f.p.ID, older.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("not pruned later: %v", err)
	}
	last := mk()
	if err := f.st.ClaimBackupDeletion(nil, last); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.RestoreBackup(f.tok, f.get(t, db.ID), last); err == nil {
		t.Fatal("a restore began of a backup that is being deleted")
	}
}

// Redis restores leave one older copy at most, and a row from before one still
// finds the current data.
func TestRedisRestoresKeepOneVolume(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Redis)
	first := db
	b := f.backupOf(t, db)
	for range 5 {
		if _, err := f.m.RestoreBackup(f.tok, f.get(t, db.ID), b); err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
		if db = f.get(t, db.ID); db.Error != "" || len(volumes(f.r)) != 2 {
			t.Fatalf("%q, volumes %v", db.Error, volumes(f.r))
		}
	}
	if _, err := f.m.RestoreBackup(f.tok, f.get(t, db.ID), b); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	current := f.get(t, db.ID)
	for _, row := range []store.Database{first, db} { // db's volume is there, replaced
		f.forget(t, row)
		f = f.restarted(t)
		if got := f.get(t, db.ID); got.Volume != current.Volume || got.Status != store.DBAvailable {
			t.Fatalf("an older row: %s on %s, want %s (%q)", got.Status, got.Volume, current.Volume, got.Error)
		}
	}
}

// What a database's settings hold reaches the server as data only.
func TestSettingsAreData(t *testing.T) {
	const evil = `x' \! touch /tmp/pwned`
	sql := settingsSQL("app_restore", []byte(`[{"role":"","config":["app.x=`+evil+`"]}]`))
	if strings.Contains(sql, "touch") || strings.Contains(sql, `\`) {
		t.Fatalf("raw settings in SQL: %s", sql)
	}
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	f.backupOf(t, db)
	for _, e := range f.r.Execs("") {
		if cmd := strings.Join(e.Cmd, " "); strings.Contains(cmd, "pg_restore") && strings.Contains(cmd, "|") {
			t.Fatalf("a dump is piped into something: %s", cmd)
		}
	}
}

func TestInterruptedBackup(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	b := f.backupOf(t, db)
	running, err := f.st.CreateBackup(db, store.BackupScheduled)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{running.ID + ".partial", b.ID + "-0a1b2c3d" + fetchedSuffix} {
		if err := os.WriteFile(filepath.Join(f.m.backupDir(), name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f = f.restarted(t)
	if running, _ = f.st.GetBackup(f.p.ID, running.ID); running.Status != store.BackupFailed {
		t.Fatalf("interrupted backup: %+v", running)
	}
	if left, _ := os.ReadDir(f.m.backupDir()); len(left) != 1 {
		t.Fatalf("files: %v", left)
	}
}

// bucketOf is a bucket that keeps objects in memory.
func bucketOf(t *testing.T, f fixture) (objects map[string][]byte, mu *sync.Mutex) {
	t.Helper()
	objects, mu = map[string][]byte{}, &sync.Mutex{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "PUT":
			objects[r.URL.Path], _ = io.ReadAll(r.Body)
		case "GET":
			if objects[r.URL.Path] == nil {
				w.WriteHeader(404)
			}
			_, _ = w.Write(objects[r.URL.Path])
		case "DELETE":
			delete(objects, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	f.m.HTTP = srv.Client()
	if err := f.m.SetTarget(context.Background(), f.tok, f.p.ID, s3.Target{Endpoint: srv.URL, Region: "r", Bucket: "bucket", AccessKey: "AK", SecretKey: "not-a-secret"}); err != nil {
		t.Fatal(err)
	}
	return objects, mu
}

// Must-fix 3: a local file that is lost or damaged is replaced by the copy in
// the bucket, if that is the one that was recorded.
func TestRestoreFallsBackToBucket(t *testing.T) {
	f := setup(t)
	srv := &server{}
	f.r.OnExec = srv.exec
	db := f.create(t, "main", store.Postgres)
	objects, mu := bucketOf(t, f)
	b := f.backupOf(t, db)
	if b.Remote == "" || !b.Local {
		t.Fatalf("not copied: %+v", b)
	}
	restore := func() string {
		t.Helper()
		if _, err := f.m.RestoreBackup(f.tok, f.get(t, db.ID), b); err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
		return f.get(t, db.ID).Error
	}
	if err := os.WriteFile(f.m.backupPath(b.ID), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if text := restore(); text != "" || srv.loads != 1 {
		t.Fatalf("damaged file: %q", text)
	}
	if err := os.Remove(f.m.backupPath(b.ID)); err != nil {
		t.Fatal(err)
	}
	if text := restore(); text != "" || srv.loads != 2 {
		t.Fatalf("lost file: %q", text)
	}
	mu.Lock()
	for k := range objects {
		if strings.Contains(k, b.ID) {
			objects[k] = []byte("tampered")
		}
	}
	mu.Unlock()
	if text := restore(); !strings.Contains(text, "gone from this box") || !strings.Contains(text, "damaged") || srv.loads != 2 {
		t.Fatalf("a wrong copy: %q, %d loads", text, srv.loads)
	}
	if left, _ := filepath.Glob(filepath.Join(f.m.backupDir(), "*"+fetchedSuffix)); len(left) != 0 {
		t.Fatalf("downloads left: %v", left)
	}
}

// Must-fix 4: what a client says about rows never leaves the container.
func TestNoRowsInErrors(t *testing.T) {
	var logged strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(old)

	f := setup(t)
	srv := &server{}
	f.r.OnExec = srv.exec
	db := f.create(t, "main", store.Postgres)
	b := f.backupOf(t, db)
	const row = "alice@customer.example"
	srv.onLoad = func() error {
		return &runtime.ErrExec{Code: 3, Stderr: "psql:<stdin>:7: ERROR:  duplicate key (" + row + ")\nERROR:  23505\n"}
	}
	if _, err := f.m.RestoreBackup(f.tok, db, b); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	rs, _ := f.st.ListRestores(db.ID)
	db = f.get(t, db.ID)
	if !strings.Contains(db.Error, "23505") || !strings.Contains(rs[0].Error, "23505") {
		t.Fatalf("no error code: %q %q", db.Error, rs[0].Error)
	}
	if all := db.Error + rs[0].Error + logged.String(); strings.Contains(all, "customer") {
		t.Fatalf("a row got out: %s", all)
	}
	if text := (&runtime.ErrExec{Code: 3, Stderr: row}).Error(); strings.Contains(text, row) {
		t.Fatalf("ErrExec shows what the client said: %s", text)
	}
	for stderr, want := range map[string]string{
		"FATAL:  57P03\n": "57P03", "psql:<stdin>:1: ERROR:  42601\n": "42601", "NOAUTH Authentication required.": "NOAUTH", "ERROR:  value " + row + " too long": "exit code 1",
	} {
		if e := (&Manager{Runner: errRunner{f.r, stderr}}).exec(context.Background(), "c", runtime.ExecSpec{Cmd: []string{"x"}}); !strings.Contains(e.Error(), want) || strings.Contains(e.Error(), "customer") {
			t.Errorf("%q: %v", stderr, e)
		}
	}
}

type errRunner struct {
	*datatest.Runner
	stderr string
}

func (r errRunner) Exec(context.Context, string, runtime.ExecSpec) error {
	return &runtime.ErrExec{Code: 1, Stderr: r.stderr}
}

// Must-fix 6: a dump that hangs is stopped, and neither it nor a bucket that
// never answers keeps another database from its backup.
func TestStuckBackupBlocksNoOther(t *testing.T) {
	f := setup(t)
	f.m.Stall = 300 * time.Millisecond
	var dbs []store.Database
	for i := range dumpSlots + 2 {
		dbs = append(dbs, f.create(t, "db"+string(rune('a'+i)), store.Postgres))
	}
	hang := make(chan struct{})
	bucket := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hang }))
	defer bucket.Close()
	defer close(hang)
	f.m.HTTP = bucket.Client()
	if err := f.st.SetBackupTarget(f.tok, f.m.Key, store.BackupTarget{ProjectID: f.p.ID, Endpoint: bucket.URL, Region: "r", Bucket: "bucket", AccessKey: "AK"}, "not-a-secret"); err != nil {
		t.Fatal(err)
	}
	r := &stuckRunner{Runner: f.r, stuck: map[string]bool{}}
	for _, db := range dbs[:dumpSlots] { // as many as there are slots
		r.stuck[Container(db.ID)] = true
	}
	f.m.Runner = r
	f.m.scheduled(time.Now().Add(48 * time.Hour))
	f.m.Wait()
	for i, db := range dbs {
		bs, err := f.st.ListBackups(f.p.ID, db.ID)
		if err != nil || len(bs) != 1 {
			t.Fatalf("%s: %+v %v", db.Name, bs, err)
		}
		if stuck := i < dumpSlots; stuck != (bs[0].Status == store.BackupFailed) || !strings.Contains(bs[0].Error, "no progress") {
			t.Errorf("%s (stuck %v): %s %q", db.Name, stuck, bs[0].Status, bs[0].Error)
		}
	}
}

// stuckRunner has dumps that wait for a lock until their context ends.
type stuckRunner struct {
	*datatest.Runner
	stuck map[string]bool
}

func (r *stuckRunner) Exec(ctx context.Context, name string, s runtime.ExecSpec) error {
	if r.stuck[name] && s.Cmd[0] == "pg_dump" {
		<-ctx.Done()
		return ctx.Err()
	}
	return r.Runner.Exec(ctx, name, s)
}

func TestFailedDatabaseIsReported(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Redis)
	if err := f.st.SetDatabaseStatus(db.ID, store.DBFailed, "x"); err != nil {
		t.Fatal(err)
	}
	f.m.scheduled(time.Now().Add(48 * time.Hour))
	f.m.Wait()
	if bs, _ := f.st.ListBackups(f.p.ID, db.ID); len(bs) != 1 || bs[0].Status != store.BackupFailed || !strings.Contains(bs[0].Error, "the database is failed") {
		t.Fatalf("a missed backup is not on record: %+v", bs)
	}
}

func TestFreeSpace(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Redis)
	b := f.backupOf(t, db)
	f.m.Free = func(string) (uint64, error) { return reserve, nil }
	full, err := f.m.Backup(f.tok, db)
	if err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if full, _ = f.st.GetBackup(f.p.ID, full.ID); full.Status != store.BackupFailed || !strings.Contains(full.Error, "free disk space") {
		t.Fatalf("%+v", full)
	}
	if _, err := f.m.RestoreBackup(f.tok, db, b); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if db = f.get(t, db.ID); db.Status != store.DBAvailable || !strings.Contains(db.Error, "free disk space") || !strings.Contains(db.Error, "unchanged") {
		t.Fatalf("%s %q", db.Status, db.Error)
	}
	if s, err := freeSpace(t.TempDir()); err != nil || s.Free == 0 || s.Inodes > s.InodesTotal {
		t.Fatalf("free: %+v %v", s, err)
	}
}

func TestRestorable(t *testing.T) {
	b := store.Backup{Engine: store.Postgres, Version: "17"}
	for to, ok := range map[string]bool{"16": false, "17": true, "18": true} {
		if err := restorable(b, store.Postgres, to); (err == nil) != ok {
			t.Errorf("17 into %s: %v", to, err)
		}
	}
	if restorable(b, store.Redis, "18") == nil {
		t.Error("a Postgres backup into Redis")
	}
}

// SetTarget stores a bucket only once it took an object and gave it up.
func TestSetTarget(t *testing.T) {
	f := setup(t)
	var calls []string
	status := 200
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	tg := s3.Target{Endpoint: srv.URL, Region: "r", Bucket: "bucket", Prefix: "p", AccessKey: "AK", SecretKey: "not-a-secret"}
	ctx := context.Background()

	// The real client refuses the loopback address, before anything is sent.
	err := f.m.SetTarget(ctx, f.tok, f.p.ID, tg)
	if te := (*TargetError)(nil); !errors.As(err, &te) || len(calls) != 0 {
		t.Fatalf("a private address: %v, calls %v", err, calls)
	}
	f.m.HTTP = srv.Client()
	status = 403
	if err := f.m.SetTarget(ctx, f.tok, f.p.ID, tg); err == nil {
		t.Fatal("stored a bucket that refuses")
	}
	if _, err := f.st.GetBackupTarget(f.p.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stored: %v", err)
	}
	status, calls = 200, nil
	if err := f.m.SetTarget(ctx, f.tok, f.p.ID, tg); err != nil || strings.Join(calls, ", ") != "PUT /bucket/p/hanrel-check, DELETE /bucket/p/hanrel-check" {
		t.Fatalf("%v, calls %v", err, calls)
	}
	got, err := f.st.GetBackupTarget(f.p.ID)
	if err != nil || strings.Contains(string(got.Secret), tg.SecretKey) {
		t.Fatalf("secret stored in the clear, or %v", err)
	}
}
