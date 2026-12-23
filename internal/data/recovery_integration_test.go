//go:build integration

package data

import (
	"context"
	"errors"
	"strings"
	"testing"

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
			v, err := Version(engine, "")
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
