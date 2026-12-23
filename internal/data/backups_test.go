package data

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/data/datatest"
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
	if due(young, nil, day(10, 5, 0)) || due(failed, nil, day(10, 5, 0)) {
		t.Error("a database made since, or not available, is due")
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
	if err := f.m.Configure(f.tok, db, store.DatabaseConfig{Backups: 2}); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	f.r.OnExec = func(e datatest.Exec, w io.Writer) error {
		if e.Container == Container(broken.ID) {
			return errors.New("refused")
		}
		_, err := io.WriteString(w, "dump")
		return err
	}
	// Rows are stamped with the real time, so each pass, days later, finds the
	// last one from an earlier night.
	for i := range 4 {
		f.m.scheduled(context.Background(), time.Now().Add(time.Duration(i+1)*48*time.Hour))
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
		if err := f.m.RestoreBackup(f.tok, db, b); !errors.Is(err, store.ErrBusy) {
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
	if db = f.get(t, db.ID); db.Status != store.DBDeleting || !strings.Contains(db.Error, "disk full") || len(f.r.Volumes()) != 1 {
		t.Fatalf("deleted without its final backup: %+v, volumes %v", db, f.r.Volumes())
	}
	// The user can go on without it.
	if err := f.m.Delete(f.tok, db, true); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if _, err := f.st.GetDatabase(f.p.ID, db.ID); !errors.Is(err, store.ErrNotFound) || len(f.r.Volumes()) != 0 {
		t.Fatalf("still there: %v, volumes %v", err, f.r.Volumes())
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

// A database still to be filled from a backup when hanrel stopped is filled at
// the next start, and running backups are failed with their files removed.
func TestInterrupted(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	b, err := f.m.Backup(f.tok, db)
	if err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if b, err = f.st.GetBackup(f.p.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	f.r.OnExec = func(e datatest.Exec, _ io.Writer) error {
		if e.Cmd[0] == "pg_restore" {
			return errors.New("cut off")
		}
		return nil
	}
	copied, err := f.m.Create(f.tok, store.Database{ProjectID: f.p.ID, Name: "copy", Engine: store.Postgres, RestoreFrom: b.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if copied = f.get(t, copied.ID); copied.Status != store.DBFailed || copied.RestoreFrom != b.ID {
		t.Fatalf("an unfilled database passes for a good one: %+v", copied)
	}
	if err := f.m.DeleteBackup(context.Background(), f.tok, b); !errors.Is(err, store.ErrBusy) {
		t.Fatalf("deleted a backup that is still needed: %v", err)
	}
	running, err := f.st.CreateBackup(db, store.BackupScheduled)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{running.ID + ".partial", b.ID + "-fetched"} {
		if err := os.WriteFile(filepath.Join(f.m.backupDir(), name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.r.OnExec = nil
	done, err := f.m.Restore()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if copied = f.get(t, copied.ID); copied.Status != store.DBAvailable || copied.RestoreFrom != "" {
		t.Fatalf("not filled: %+v", copied)
	}
	if e := f.r.Execs("pg_restore"); len(e) != 2 || e[1].Stdin != "a dump of "+Container(db.ID) {
		t.Fatalf("restored from %+v", e)
	}
	if running, _ = f.st.GetBackup(f.p.ID, running.ID); running.Status != store.BackupFailed {
		t.Fatalf("interrupted backup: %+v", running)
	}
	if left, _ := os.ReadDir(f.m.backupDir()); len(left) != 1 {
		t.Fatalf("files: %v", left)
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
