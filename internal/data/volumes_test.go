package data

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/blameharry/hanrel/internal/store"
)

func (f fixture) aside(t *testing.T, db store.Database) map[string]string {
	t.Helper()
	vs, err := f.m.AsideVolumes(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, v := range vs {
		if v.SizeBytes == nil {
			t.Fatalf("no size: %+v", v)
		}
		out[v.Name] = v.Reason
	}
	return out
}

func TestDeleteVolumeAfterRestore(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	db := f.create(t, "main", store.Redis)
	old := db.Volume
	if _, err := f.m.RestoreBackup(f.tok, db, f.backupOf(t, db)); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	stale := db // as a request read it before the restore
	db = f.get(t, db.ID)
	if got := f.aside(t, db); len(got) != 1 || got[old] != AsideReplaced {
		t.Fatalf("set aside: %v", got)
	}
	if before := f.r.Inspections(); len(f.aside(t, db)) != 1 || f.r.Inspections() != before+1 {
		t.Fatalf("%d helper containers for one list", f.r.Inspections()-before)
	}
	if err := f.m.DeleteVolume(ctx, f.tok, stale, db.Volume); !errors.Is(err, ErrInUse) {
		t.Fatalf("the one in use: %v", err)
	}
	theirs := f.create(t, "other", store.Redis).Volume
	if err := f.m.DeleteVolume(ctx, f.tok, db, theirs); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("another database's: %v", err)
	}
	unlock := f.m.lock(db.ID)
	if err := f.m.DeleteVolume(ctx, f.tok, db, old); !errors.Is(err, store.ErrBusy) {
		t.Fatalf("while something is at work: %v", err)
	}
	unlock()
	member := f.tok
	member.TeamID = "t_other"
	if err := f.m.DeleteVolume(ctx, member, db, old); err == nil {
		t.Fatal("another team")
	}
	// A restore that has not ended may still need any of them.
	r, err := f.st.BeginRestore(f.tok, db, f.backupOf(t, db).ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.DeleteVolume(ctx, f.tok, db, old); !errors.Is(err, store.ErrBusy) {
		t.Fatalf("during a restore: %v", err)
	}
	if err := f.st.FinishRestore(r.ID, "x"); err != nil {
		t.Fatal(err)
	}
	// With the current data lost, even the older copy stays.
	f.r.LoseVolume(db.Volume)
	if err := f.m.DeleteVolume(ctx, f.tok, db, old); !errors.Is(err, ErrLastCopy) {
		t.Fatalf("the last copy: %v", err)
	}
	f.r.AddVolume(db.Volume)
	f.r.MarkVolume(db.Volume)
	if err := f.m.DeleteVolume(ctx, f.tok, db, old); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if v := volumes(f.r); len(v) != 2 || !slices.Contains(v, db.Volume) || !slices.Contains(v, theirs) {
		t.Fatalf("left: %v", v)
	}
}

// Two volumes that both hold data stop a database; deleting one is how a person
// decides, and the database then runs on the other. That one cannot go.
func TestDeleteVolumeDecides(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	db := f.create(t, "main", store.Redis)
	a, b := Container(db.ID)+"-a", Container(db.ID)+"-b"
	for _, name := range []string{a, b} {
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
	db = f.get(t, db.ID)
	if got := f.aside(t, db); db.Status != store.DBFailed || got[a] != AsideData || got[b] != AsideData {
		t.Fatalf("%s, %v", db.Status, got)
	}
	if err := f.m.DeleteVolume(ctx, f.tok, db, a); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if db = f.get(t, db.ID); db.Status != store.DBAvailable || db.Volume != b {
		t.Fatalf("%s on %s: %s", db.Status, db.Volume, db.Error)
	}
	if err := f.m.DeleteVolume(ctx, f.tok, db, b); !errors.Is(err, ErrInUse) {
		t.Fatalf("the last one: %v", err)
	}
}
