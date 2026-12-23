package data

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/blameharry/hanrel/internal/store"
)

// A backup outlives its project, in the bucket too: it fills a new database of
// another project of the team, and goes with its copy and the bucket settings.
func TestKeptBackup(t *testing.T) {
	f := setup(t)
	srv := &server{}
	f.r.OnExec = srv.exec
	db := f.create(t, "main", store.Postgres)
	objects, mu := bucketOf(t, f)
	first := f.backupOf(t, db)
	f.backupOf(t, db)
	other, err := f.st.CreateProject(store.Project{TeamID: f.p.TeamID, Name: "other", RepoURL: "https://203.0.113.10/x/y.git"})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.st.BeginDeleteProject(f.tok, f.p.ID, true), f.st.StartRemoving(f.p.ID), f.m.RemoveAll(t.Context(), f.p.ID), f.st.DeleteProject(f.p.ID)); err != nil {
		t.Fatal(err)
	}
	kept, err := f.st.KeptBackups(f.p.TeamID)
	if err != nil || len(kept) != 2 || kept[0].ProjectName != f.p.Name || kept[0].Remote == "" {
		t.Fatalf("kept: %+v %v", kept, err)
	}

	// Only the copy in the bucket is left of the first.
	if err := os.Remove(f.m.backupPath(first.ID)); err != nil {
		t.Fatal(err)
	}
	in := store.Database{ProjectID: other.ID, Name: "main", Engine: store.Postgres, Version: first.Version, RestoreFrom: first.ID}
	member := f.tok
	member.Role = store.RoleMember
	if _, err := f.m.Create(member, in, nil); !errors.Is(err, store.ErrActor) {
		t.Fatalf("a member: %v", err)
	}
	fresh, err := f.m.Create(f.tok, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if got, err := f.st.GetDatabase(other.ID, fresh.ID); err != nil || got.Status != store.DBAvailable || got.Error != "" || srv.loads != 1 {
		t.Fatalf("restored: %+v %v, %d loads", got, err, srv.loads)
	}
	// Never over a database that exists.
	if _, err := f.m.RestoreBackup(f.tok, fresh, kept[1]); err == nil {
		t.Error("a kept backup replaced a database")
	}

	stranger := f.tok
	stranger.TeamID = "tm_other"
	if err := f.m.DeleteBackup(context.Background(), stranger, kept[0]); err == nil {
		t.Error("another team deleted it")
	}
	target := func() bool {
		_, err := f.st.GetBackupTarget(f.p.ID)
		return err == nil
	}
	if err := f.m.DeleteBackup(t.Context(), f.tok, kept[0]); err != nil || !target() {
		t.Fatalf("delete one: %v, target %v", err, target())
	}
	mu.Lock()
	left := len(objects)
	mu.Unlock()
	if left != 1 {
		t.Errorf("%d copies left, want 1", left)
	}
	if err := f.m.ForgetBackup(t.Context(), f.tok, kept[1]); err != nil || target() {
		t.Fatalf("forget the last: %v, target %v", err, target())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(objects) != 1 {
		t.Error("ForgetBackup touched the bucket")
	}
}
