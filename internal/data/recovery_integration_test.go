//go:build integration

package data

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

func (f fixture) restart(t *testing.T) {
	t.Helper()
	done, err := f.m.Restore()
	if err != nil {
		t.Fatal(err)
	}
	<-done
}

// What a crash, a lost volume or a registry that is down does to a database
// on a real daemon.
func TestDatabaseRecovery(t *testing.T) {
	for _, engine := range []string{store.Postgres, store.Redis} {
		t.Run(engine, func(t *testing.T) {
			t.Parallel()
			f := live(t)
			ctx := context.Background()
			v, err := store.DatabaseVersion(engine, "")
			if err != nil {
				t.Fatal(err)
			}
			pw, err := secrets.Seal(f.m.Key, []byte(strings.Repeat("ab", 24)))
			if err != nil {
				t.Fatal(err)
			}
			db, err := f.st.CreateDatabase(f.tok, store.Database{ProjectID: f.p.ID, Name: "main", Engine: engine, Version: v, Password: pw}, nil)
			if err != nil {
				t.Fatal(err)
			}
			// hanrel died during the first start: the volume is there, only root
			// can write it, and it holds half of an initdb.
			if out, err := docker("volume", "create", "--label", "hanrel=1", db.Volume); err != nil {
				t.Fatal(out)
			}
			if out, err := docker("run", "--rm", "-v", db.Volume+":/v", runtime.HelperImage, "sh", "-c", "mkdir -p /v/pgdata/base /v/appendonlydir && echo junk > /v/pgdata/pg_hba.conf && echo junk > /v/appendonlydir/appendonly.aof.manifest && chmod 755 /v"); err != nil {
				t.Fatal(out)
			}
			f.restart(t)
			if db = f.get(t, db.ID); db.Status != store.DBAvailable || !db.Initialized {
				t.Fatalf("after a first start that was cut off: %s %s", db.Status, db.Error)
			}

			if db.Volume == Container(db.ID) || !strings.Contains(db.Error, Container(db.ID)) {
				t.Fatalf("the old volume was not set aside: %s %q", db.Volume, db.Error)
			}
			if out, err := docker("volume", "inspect", Container(db.ID)); err != nil {
				t.Fatalf("the old volume is gone: %s", out)
			}

			// An older hanrel.db that thinks the database never started: the
			// used volume wins, with its data.
			f.put(t, db, "kept")
			f.forget(t, db)
			if out, err := docker("rm", "-f", Container(db.ID)); err != nil {
				t.Fatal(out)
			}
			volume := db.Volume
			older := db
			older.Volume = Container(db.ID) // even one from before the move, which names the volume set aside
			f.forget(t, older)
			f.restart(t)
			if db = f.get(t, db.ID); db.Status != store.DBAvailable || !db.Initialized || db.Volume != volume || f.all(t, db) != "kept" {
				t.Fatalf("with an older row: %+v", db)
			}
			aside, err := f.m.AsideVolumes(ctx, db)
			if err != nil || len(aside) != 1 || aside[0].Name != Container(db.ID) || aside[0].Reason != AsideUnfinished || aside[0].SizeBytes == nil || *aside[0].SizeBytes <= 0 || aside[0].CreatedAt.IsZero() {
				t.Fatalf("set aside: %+v %v", aside, err)
			}
			if err := f.m.DeleteVolume(ctx, f.tok, db, db.Volume); !errors.Is(err, ErrInUse) {
				t.Fatalf("deleting the volume in use: %v", err)
			}
			if err := f.m.DeleteVolume(ctx, f.tok, db, aside[0].Name); err != nil {
				t.Fatal(err)
			}
			if out, err := docker("volume", "inspect", aside[0].Name); err == nil || f.all(t, db) != "kept" {
				t.Fatalf("after deleting it: %s", out)
			}

			// An image that cannot be pulled leaves the running server alone.
			id, _ := docker("inspect", "-f", "{{.Id}}", Container(db.ID))
			spec, err := containerSpec(db, deploy.Network(f.p), "x")
			if err != nil {
				t.Fatal(err)
			}
			spec.Image = "127.0.0.1:1/none@sha256:" + strings.Repeat("0", 64)
			err = f.m.Runner.StartDatabase(ctx, spec)
			if still := (*runtime.ErrStillRunning)(nil); !errors.As(err, &still) {
				t.Fatalf("an image that cannot be pulled: %v", err)
			}
			if now, _ := docker("inspect", "-f", "{{.Id}} {{.State.Running}}", Container(db.ID)); now != id+" true" {
				t.Fatalf("the running server was touched: %s, was %s", now, id)
			}

			// The volume is gone, as when hanrel.db is brought to a new box.
			if out, err := docker("rm", "-f", Container(db.ID)); err != nil {
				t.Fatal(out)
			}
			if out, err := docker("volume", "rm", db.Volume); err != nil {
				t.Fatal(out)
			}
			f.restart(t)
			if db = f.get(t, db.ID); db.Status != store.DBFailed || !strings.Contains(db.Error, "missing") {
				t.Fatalf("without its volume: %s %s", db.Status, db.Error)
			}
			if out, err := docker("volume", "inspect", db.Volume); err == nil {
				t.Fatalf("an empty volume took its place: %s", out)
			}
		})
	}
}

// put and all write and read one value the way an app does: over the network,
// with the app's credentials.
func (f fixture) put(t *testing.T, db store.Database, v string) {
	t.Helper()
	c, err := deploy.ProductionConn(f.m.Key, db)
	if err != nil {
		t.Fatal(err)
	}
	var out string
	if db.Engine == store.Postgres {
		out, err = client(db, deploy.Network(f.p), nil, "psql", "-XAtqw", c.URL(), "-c", "CREATE TABLE IF NOT EXISTS t (v text UNIQUE); INSERT INTO t VALUES ('"+v+"')")
	} else {
		out, err = client(db, deploy.Network(f.p), []string{"REDISCLI_AUTH=" + c.Password}, "redis-cli", "-e", "-h", db.Name, "RPUSH", "t", v)
	}
	if err != nil {
		t.Fatalf("put %s: %s", v, out)
	}
}

func (f fixture) all(t *testing.T, db store.Database) string {
	t.Helper()
	c, err := deploy.ProductionConn(f.m.Key, db)
	if err != nil {
		t.Fatal(err)
	}
	var out string
	if db.Engine == store.Postgres {
		out, err = client(db, deploy.Network(f.p), nil, "psql", "-XAtqw", c.URL(), "-c", "SELECT string_agg(v, ' ' ORDER BY v) FROM t")
	} else {
		out, err = client(db, deploy.Network(f.p), []string{"REDISCLI_AUTH=" + c.Password}, "redis-cli", "-e", "-h", db.Name, "LRANGE", "t", "0", "-1")
	}
	if err != nil {
		t.Fatalf("read: %s", out)
	}
	return strings.Join(strings.Fields(out), " ")
}

// Somebody removes a database's container behind hanrel: it comes back by
// itself with its data.
func TestReconcileRemovedDatabase(t *testing.T) {
	f := live(t)
	db := f.mk(t, "main", store.Postgres, "17", "")
	f.put(t, db, "kept")
	before := f.all(t, db)
	if out, err := docker("rm", "-f", Container(db.ID)); err != nil {
		t.Fatal(out)
	}
	f.m.Reconcile(context.Background(), time.Now())
	f.m.Wait()
	if got := f.all(t, db); got != before || f.get(t, db.ID).Status != store.DBAvailable {
		t.Fatalf("%q, want %q; %+v", got, before, f.get(t, db.ID))
	}
}
