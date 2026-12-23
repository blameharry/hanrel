//go:build integration

package data

import (
	"context"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// A preview's role works in its own database, on its own network, and gets
// into no other: not production's, not another preview's, not the server's.
func TestPreviewIsolation(t *testing.T) {
	for v := range images[store.Postgres] {
		t.Run("postgres"+v, func(t *testing.T) {
			t.Parallel()
			f := live(t)
			ctx := context.Background()
			db := f.mk(t, "main", store.Postgres, v, "")
			f.put(t, db, "production-row")
			f.backup(t, db)
			prod, err := deploy.ProductionConn(f.m.Key, db)
			if err != nil {
				t.Fatal(err)
			}
			// One client container per network, for many queries.
			clients := map[string]string{}
			t.Cleanup(func() {
				for _, id := range clients {
					_, _ = docker("rm", "-f", id)
				}
			})
			sql := func(net string, c deploy.Conn, q string) (string, error) {
				if clients[net] == "" {
					id, err := docker("run", "-d", "--rm", "--network", net, images[db.Engine][v].image, "sleep", "300")
					if err != nil {
						t.Fatal(id)
					}
					clients[net] = id
				}
				return docker("exec", clients[net], "psql", "-XAtqw", "-v", "ON_ERROR_STOP=1", c.URL(), "-c", q)
			}
			mk := func(branch string, copyData bool) (store.Preview, string, deploy.Conn) {
				t.Helper()
				pv, err := f.st.EnsurePreview(store.Preview{ProjectID: f.p.ID, Branch: branch, Label: f.p.Name + "-git-" + branch})
				if err != nil {
					t.Fatal(err)
				}
				net := deploy.Network(f.p) + "_" + branch
				if err := f.m.Runner.EnsureNetwork(ctx, net); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := f.m.DropPreview(ctx, pv.ID); err != nil {
						t.Error(err)
					}
					_, _ = docker("rm", "-f", clients[net])
					if out, err := docker("network", "rm", net); err != nil {
						t.Error(out)
					}
				})
				if copyData {
					if err := f.m.Configure(f.tok, db, store.DatabaseConfig{MemoryMB: 256, PreviewCopy: true}); err != nil {
						t.Fatal(err)
					}
					f.m.Wait()
				}
				c, err := f.m.PreviewConn(db, pv, net)
				if err == nil {
					err = f.m.ReadyPreview(ctx, pv)
				}
				if err != nil {
					t.Fatal(err)
				}
				return pv, net, c
			}
			pvA, netA, a := mk("a", false)
			_, netB, b := mk("b", true)
			if out, err := sql(netA, a, "CREATE TABLE t (v text); INSERT INTO t VALUES ('mine'); SELECT v FROM t"); err != nil || out != "mine" {
				t.Fatalf("own database: %s", out)
			}
			if out, err := sql(netB, b, "SELECT v FROM t"); err != nil || out != "production-row" {
				t.Fatalf("copied database: %s", out)
			}
			for what, x := range map[string]string{"production": "app", "another preview": b.Database, "the server's": "postgres", "a template": "template1"} {
				c := a
				c.Database = x
				if out, err := sql(netA, c, "SELECT 1"); err == nil || !strings.Contains(out, "permission denied") {
					t.Errorf("preview got into %s: %s", what, out)
				}
			}
			for what, q := range map[string]string{ //nolint:gosec // G101: SQL a preview must not get to run
				"become the app": "SET ROLE app", "become the superuser": "SET ROLE postgres", "make a role": "CREATE ROLE x", "make a database": "CREATE DATABASE x",
				"read the passwords": "SELECT * FROM pg_authid", "run a program": "COPY t FROM PROGRAM 'id'", "read a file": "SELECT pg_read_file('/etc/passwd')",
				"configure the server": "ALTER SYSTEM SET max_connections = 1",
			} {
				if out, err := sql(netA, a, q); err == nil {
					t.Errorf("preview can %s: %s", what, out)
				}
			}

			// Again for the same preview: the same credentials, and its data stays.
			if again, err := f.m.PreviewConn(db, pvA, netA); err != nil || again != a || f.m.ReadyPreview(ctx, pvA) != nil {
				t.Fatalf("second time: %v", err)
			}
			// A recreated server is back on every preview's network.
			if err := f.m.Configure(f.tok, db, store.DatabaseConfig{MemoryMB: 300}); err != nil {
				t.Fatal(err)
			}
			f.m.Wait()
			if out, err := sql(netA, a, "SELECT v FROM t"); err != nil || out != "mine" {
				t.Fatalf("after the server was recreated: %s", out)
			}

			// A restore of production leaves previews alone; a teardown leaves nothing.
			bs, _ := f.st.ListBackups(f.p.ID, db.ID)
			if db = f.restore(t, db, bs[0]); db.Error != "" {
				t.Fatal(db.Error)
			}
			if out, err := sql(netA, a, "SELECT v FROM t"); err != nil || out != "mine" {
				t.Fatalf("after a restore of production: %s", out)
			}
			for range 2 {
				if err := f.m.DropPreview(ctx, pvA.ID); err != nil {
					t.Fatal(err)
				}
			}
			out, err := docker("exec", Container(db.ID), "psql", "-XAtq", "-U", "postgres", "-c",
				"SELECT count(*) FROM pg_database WHERE datname = '"+pvA.ID+"' UNION ALL SELECT count(*) FROM pg_roles WHERE rolname = '"+pvA.ID+"'")
			if err != nil || out != "0\n0" {
				t.Fatalf("left on the server: %s", out)
			}
			if nets, _ := docker("inspect", "-f", "{{json .NetworkSettings.Networks}}", Container(db.ID)); strings.Contains(nets, netA) || !strings.Contains(nets, netB) {
				t.Fatalf("networks after the teardown: %s", nets)
			}
			if out, err := sql(deploy.Network(f.p), prod, "SELECT v FROM t"); err != nil || out != "production-row" {
				t.Fatalf("production: %s", out)
			}
		})
	}
}
