package data

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/data/datatest"
	"github.com/blameharry/hanrel/internal/store"
)

func TestPreviewDatabase(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	db := f.create(t, "main", store.Postgres)
	mk := func(p store.Project, branch string, fork bool) store.Preview {
		t.Helper()
		in := store.Preview{ProjectID: p.ID, Branch: branch, Label: p.Name + "-git-" + branch, Fork: fork}
		if fork {
			in.PR = 7
		}
		pv, err := f.st.EnsurePreview(in)
		if err != nil {
			t.Fatal(err)
		}
		return pv
	}
	a, fork := mk(f.p, "a", false), mk(f.p, "f", true)
	other, err := f.st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "blog", RepoURL: "https://github.com/a/c"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.EnsurePreview(ctx, db, mk(other, "a", false), "net", false); err == nil {
		t.Fatal("another project's preview got a database")
	}
	if _, err := f.m.EnsurePreview(ctx, db, store.Preview{ID: "pv_x; DROP ROLE app", ProjectID: f.p.ID}, "net", false); err == nil {
		t.Fatal("an ID that is not one reached SQL")
	}
	if _, err := f.m.EnsurePreview(ctx, db, fork, "net", true); err == nil {
		t.Fatal("a fork got production data")
	}
	if _, err := f.m.EnsurePreview(ctx, db, fork, "net", false); err != nil {
		t.Fatalf("an empty database for a fork: %v", err)
	}
	if _, err := f.m.EnsurePreview(ctx, db, a, "net", true); err == nil || !strings.Contains(err.Error(), "no backup") {
		t.Fatalf("copied without a backup: %v", err)
	}
	// It failed before it was ready, so the next call starts it over, now with data.
	if _, err := f.m.Backup(f.tok, db); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	c, err := f.m.EnsurePreview(ctx, db, a, "net", true)
	if err != nil || c.User != a.ID || c.Database != a.ID || c.Host != "main" || f.r.Connected(Container(db.ID), "net") != "main" {
		t.Fatalf("%+v %v", c, err)
	}
	if e := f.r.Execs("pg_restore"); len(e) != 1 || !strings.Contains(strings.Join(e[0].Cmd, " "), "-U "+a.ID+" -d "+a.ID+" ") {
		t.Fatalf("copied with %+v", e)
	}
	for _, e := range f.r.Execs("") {
		if strings.Contains(strings.Join(e.Cmd, " "), c.Password) {
			t.Fatalf("password in the argv of %s", e.Cmd[0])
		}
	}

	// Two previews on one network: the first to go does not cut the other off.
	if err := f.m.DropPreview(ctx, fork.ID); err != nil || f.r.Connected(Container(db.ID), "net") == "" {
		t.Fatalf("dropping one cut the other off (%v)", err)
	}
	// A failed drop stays on record.
	f.r.OnExec = func(datatest.Exec, io.Writer) error { return errors.New("down") }
	if err := f.m.DropPreview(ctx, a.ID); err == nil {
		t.Fatal("a failed drop passed")
	}
	f.r.OnExec = nil
	if pds, _ := f.st.PreviewDatabases(a.ID, ""); len(pds) != 1 {
		t.Fatalf("forgotten: %+v", pds)
	}
	if err := f.m.DropPreview(ctx, a.ID); err != nil || f.r.Connected(Container(db.ID), "net") != "" {
		t.Fatalf("drop: %v", err)
	}

	// Deleting the server takes its previews' rows along.
	if _, err := f.m.EnsurePreview(ctx, db, a, "net", false); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Delete(f.tok, db, true); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if pds, _ := f.st.PreviewDatabases("", ""); len(pds) != 0 {
		t.Fatalf("rows left: %+v", pds)
	}
	if err := f.m.DropPreview(ctx, a.ID); err != nil {
		t.Fatalf("a teardown after the server went: %v", err)
	}
}
