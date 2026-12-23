package data

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/data/datatest"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

func TestPreviewDatabase(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	db := f.create(t, "main", store.Postgres)
	ensure := func(pv store.Preview, network string) (deploy.Conn, error) {
		c, err := f.m.PreviewConn(db, pv, network)
		if err == nil {
			err = f.m.ReadyPreview(ctx, pv)
		}
		return c, err
	}
	copyData := func(on bool) {
		t.Helper()
		if err := f.m.Configure(f.tok, db, store.DatabaseConfig{PreviewCopy: on}); err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
	}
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
	if _, err := ensure(mk(other, "a", false), "net"); err == nil {
		t.Fatal("another project's preview got a database")
	}
	if _, err := ensure(store.Preview{ID: "pv_x; DROP ROLE app", ProjectID: f.p.ID}, "net"); err == nil {
		t.Fatal("an ID that is not one reached SQL")
	}
	copyData(true)
	if _, err := ensure(fork, "netf"); err != nil || len(f.r.Execs("--single-transaction")) != 0 {
		t.Fatalf("a fork gets an empty database, never production's data: %v", err)
	}
	if _, err := ensure(a, "net"); err == nil || !strings.Contains(err.Error(), "no backup") {
		t.Fatalf("copied without a backup: %v", err)
	}
	// It failed before it was ready, so the next call starts it over.
	if _, err := f.m.Backup(f.tok, db); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	c, err := ensure(a, "net")
	if err != nil || c.User != a.ID || c.Database != a.ID || c.Host != "main" || f.r.Connected(Container(db.ID), "net") != "main" {
		t.Fatalf("%+v %v", c, err)
	}
	if again, err := ensure(a, "net"); err != nil || again != c || len(f.r.Execs("--single-transaction")) != 1 {
		t.Fatalf("second time: %v", err)
	}
	if e := f.r.Execs("--single-transaction"); len(e) != 1 || !strings.Contains(strings.Join(e[0].Cmd, " "), " sh "+a.ID+" "+a.ID) {
		t.Fatalf("copied with %+v", e)
	}
	for _, e := range f.r.Execs("") {
		if strings.Contains(strings.Join(e.Cmd, " "), c.Password) {
			t.Fatalf("password in the argv of %s", e.Cmd[0])
		}
	}

	// A stopped preview is off its network and keeps its data. A recreated
	// server joins the networks of running previews only.
	if err := f.st.RetirePreview(a.ID, "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.DetachPreview(ctx, a.ID); err != nil || f.r.Connected(Container(db.ID), "net") != "" {
		t.Fatalf("detach: %v", err)
	}
	copyData(false)
	if f.r.Connected(Container(db.ID), "net") != "" || f.r.Connected(Container(db.ID), "netf") == "" {
		t.Fatal("reconnected the wrong previews")
	}
	made := len(f.r.Execs("psql"))
	if _, err := ensure(a, "net"); err != nil || f.r.Connected(Container(db.ID), "net") == "" || len(f.r.Execs("psql")) != made {
		t.Fatalf("a stopped preview does not come back with its data: %v", err)
	}
	// A failed seed starts over.
	if err := f.m.ResetPreview(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ensure(a, "net"); err != nil || len(f.r.Execs("psql")) != made+1 {
		t.Fatalf("not made again after a reset: %v", err)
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
	// The next start of hanrel finishes it, for closed previews only.
	if err := f.st.RetirePreview(a.ID, "closed"); err != nil {
		t.Fatal(err)
	}
	done, err := f.m.Restore()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if pds, _ := f.st.PreviewDatabases("", ""); len(pds) != 1 || pds[0].PreviewID != fork.ID || f.r.Connected(Container(db.ID), "net") != "" {
		t.Fatalf("after the sweep: %+v", pds)
	}

	// Deleting the server takes its previews' rows along.
	if _, err := ensure(a, "net"); err != nil {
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
