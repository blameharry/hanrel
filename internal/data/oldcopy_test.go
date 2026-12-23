package data

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/data/datatest"
	"github.com/blameharry/hanrel/internal/store"
)

// copied takes a copy of hanrel.db as it is now. The returned func puts it back:
// it stops f's manager and starts one on the copy, with the same Docker.
func (f fixture) copied(t *testing.T) func() fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hanrel.db")
	if err := f.st.Snapshot(path); err != nil {
		t.Fatal(err)
	}
	return func() fixture {
		t.Helper()
		if err := f.m.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		f.st = st
		f.m = &Manager{Store: st, Runner: f.m.Runner, Key: f.m.Key, ReadyTimeout: f.m.ReadyTimeout, DataDir: f.m.DataDir}
		t.Cleanup(f.m.Wait)
		done, err := f.m.Restore()
		if err != nil {
			t.Fatal(err)
		}
		<-done
		f.m.Wait()
		return f
	}
}

// The copy was taken while a backup was loaded into a database whose volume was
// lost. The restore finished, and its volume is all there is of the database:
// the copy, which takes it for half done, must not cost it.
func TestOldCopyKeepsARestoredDatabase(t *testing.T) {
	for _, engine := range []string{store.Postgres, store.Redis} {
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
		var putBack func() fixture
		srv.onLoad = func() error { putBack = f.copied(t); return nil }
		if _, err := f.m.RestoreBackup(f.tok, f.get(t, db.ID), b); err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
		srv.onLoad = nil
		now := f.get(t, db.ID)
		if now.Status != store.DBAvailable || putBack == nil || !slices.Equal(volumes(f.r), []string{now.Volume}) {
			t.Fatalf("%s: restore: %+v, volumes %v", engine, now, volumes(f.r))
		}
		f = putBack()
		if !slices.Contains(volumes(f.r), now.Volume) {
			t.Fatalf("%s: the only copy is gone: volumes %v", engine, volumes(f.r))
		}
		got := f.get(t, db.ID)
		if got.Status == store.DBAvailable && got.Volume == now.Volume {
			continue // found by its mark
		}
		if got.Status != store.DBFailed || !strings.Contains(got.Error, now.Volume) {
			t.Fatalf("%s: nothing says where the data is: %s %q", engine, got.Status, got.Error)
		}
		if err := f.m.DeleteVolume(context.Background(), f.tok, got, now.Volume); !errors.Is(err, ErrLastCopy) {
			t.Fatalf("%s: the last copy can be deleted: %v", engine, err)
		}
		// What the README says to do with it.
		f.r.LoseVolume(now.Volume)
		f.r.AddVolume(now.Volume)
		f.r.MarkVolume(now.Volume)
		f = f.restarted(t)
		if got = f.get(t, db.ID); got.Status != store.DBAvailable || got.Volume != now.Volume {
			t.Fatalf("%s: marked again: %+v", engine, got)
		}
	}
}

// What previews share outlives a copy in which they are closed, not made yet, or
// not there at all.
func TestOldCopyKeepsPreviewData(t *testing.T) {
	ctx := context.Background()
	made := func(f fixture) int { return len(f.r.Execs("psql")) }
	for name, c := range map[string]struct {
		before func(t *testing.T, f fixture, a, b store.Preview) // then the copy is taken
		after  func(t *testing.T, f fixture, a, b store.Preview, db store.Database)
	}{
		"closed then, open now": {
			func(t *testing.T, f fixture, a, b store.Preview) {
				for _, pv := range []store.Preview{a, b} {
					if err := f.st.RetirePreview(pv.ID, "closed"); err != nil {
						t.Fatal(err)
					}
				}
			},
			func(t *testing.T, f fixture, a, b store.Preview, db store.Database) {
				for _, pv := range []store.Preview{a, b} {
					if err := f.st.ActivatePreview(pv.ID); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		"the server was not ready then": {
			func(t *testing.T, f fixture, _, _ store.Preview) {
				all, _ := f.st.PreviewServers()
				if err := f.st.SetPreviewServerReady(all[0].ID, false); err != nil {
					t.Fatal(err)
				}
			},
			func(t *testing.T, f fixture, _, _ store.Preview, _ store.Database) {
				all, _ := f.st.PreviewServers()
				if err := f.st.SetPreviewServerReady(all[0].ID, true); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			db := f.create(t, "main", store.Postgres)
			a, b := f.preview(t, f.p, "a", false), f.preview(t, f.p, "b", false)
			for _, pv := range []store.Preview{a, b} {
				if _, err := f.ready(pv, db); err != nil {
					t.Fatal(err)
				}
			}
			srv := f.server(t)
			c.before(t, f, a, b)
			putBack := f.copied(t)
			c.after(t, f, a, b, db)
			f = putBack()
			if err := f.m.sweepPreviews(ctx); err != nil {
				t.Fatal(err)
			}
			if pds, _ := f.st.PreviewDatabases(""); len(pds) != 2 || !slices.Contains(volumes(f.r), srv) {
				t.Fatalf("lost: %d databases on record, volumes %v", len(pds), volumes(f.r))
			}
			n := made(f)
			if err := f.st.ActivatePreview(a.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.ready(a, db); err != nil || (made(f) != n && name != "the server was not ready then") { // its databases were not made yet either, and are again
				t.Fatalf("made anew over what is there: %d commands, %v", made(f)-n, err)
			}
			if _, marked := f.r.Marked(srv); !marked {
				t.Fatal("the server's volume carries no mark")
			}
			// One closing now does not take the other, which the copy calls closed.
			if err := f.st.RetirePreview(a.ID, "closed"); err != nil {
				t.Fatal(err)
			}
			if err := f.m.DropPreview(ctx, a.ID); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(volumes(f.r), srv) {
				t.Fatal("the other preview's data went with the first")
			}
		})
	}

	t.Run("a database no row knows", func(t *testing.T) {
		f := setup(t)
		db := f.create(t, "main", store.Postgres)
		a := f.preview(t, f.p, "a", false)
		if _, err := f.ready(a, db); err != nil {
			t.Fatal(err)
		}
		srv := f.server(t)
		if err := f.st.RetirePreview(a.ID, "closed"); err != nil {
			t.Fatal(err)
		}
		f.r.OnExec = func(e datatest.Exec, w io.Writer) error {
			if strings.Contains(e.Stdin, "SELECT datname") {
				_, _ = io.WriteString(w, " datname \n-----\n pd_0123456789abcdef01234567\n(1 row)\n")
			}
			return nil
		}
		if err := f.m.DropPreview(ctx, a.ID); err != nil || !slices.Contains(volumes(f.r), srv) {
			t.Fatalf("the server went with a database made after the copy: %v", err)
		}
		if pds, _ := f.st.PreviewDatabases(""); len(pds) != 0 {
			t.Fatalf("the closed one stays: %+v", pds)
		}
	})
}

// A preview server that cannot start cannot say what is on it. Closing its last
// preview takes everything of it away but the volume.
func TestDropWithoutTheServer(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"does not start", "cut off by a restart"} {
		f := setup(t)
		db := f.create(t, "main", store.Postgres)
		a, b := f.preview(t, f.p, "a", false), f.preview(t, f.p, "b", false)
		for _, pv := range []store.Preview{a, b} {
			if _, err := f.ready(pv, db); err != nil {
				t.Fatal(err)
			}
		}
		srv := f.server(t)
		listed := func() bool { // as hanrel leftovers does
			owned, err := f.st.Owned(srv)
			closed, cerr := f.st.Closed(srv)
			if err != nil || cerr != nil {
				t.Fatal(err, cerr)
			}
			return !owned || closed
		}
		if err := f.st.RetirePreview(a.ID, "closed"); err != nil {
			t.Fatal(err)
		}
		if err := f.m.DropPreview(ctx, a.ID); err != nil || listed() {
			t.Fatalf("%s: with one preview left: %v, listed %v", how, err, listed())
		}
		if err := f.st.RetirePreview(b.ID, "closed"); err != nil {
			t.Fatal(err)
		}
		if how == "does not start" {
			f.r.Fail("StartDatabase", errors.New("no space left on device"))
			if err := f.m.DropPreview(ctx, b.ID); err != nil {
				t.Fatal(err)
			}
			f.r.Fail("StartDatabase", nil)
			if all, _ := f.st.PreviewServers(); len(all) != 0 {
				t.Fatalf("%+v still on record", all)
			}
		} else {
			f = f.restarted(t)
		}
		if pds, _ := f.st.PreviewDatabases(""); f.r.State(srv) != "gone" || !slices.Contains(volumes(f.r), srv) || !listed() || (how == "does not start" && len(pds) != 0) {
			t.Fatalf("%s: server %s, volumes %v, listed %v, %d databases", how, f.r.State(srv), volumes(f.r), listed(), len(pds))
		}
		// The next preview has a server that works.
		c := f.preview(t, f.p, "c", false)
		if _, err := f.ready(c, db); err != nil || listed() == (how != "does not start") {
			t.Fatalf("%s: the next preview: %v, listed %v", how, err, listed())
		}
	}
}
