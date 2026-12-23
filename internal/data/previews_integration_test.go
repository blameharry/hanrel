//go:build integration

package data

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// clients runs commands inside a preview's network, as its code would.
type clients map[string]string // network to container

func (c clients) run(t *testing.T, network, image string, args ...string) (string, error) {
	t.Helper()
	if c[network] == "" {
		id, err := docker("run", "-d", "--rm", "--network", network, image, "sleep", "300")
		if err != nil {
			t.Fatal(id)
		}
		c[network] = id
	}
	return docker(append([]string{"exec", "-e", "PGCONNECT_TIMEOUT=3", c[network]}, args...)...)
}

// livePreview is a preview with its network and dbs, all removed at the end.
func (f fixture) livePreview(t *testing.T, cl clients, branch string, dbs ...store.Database) (store.Preview, string, []deploy.Conn) {
	t.Helper()
	ctx := context.Background()
	pv := f.preview(t, f.p, branch, false)
	network := deploy.PreviewNetwork(f.p, pv)
	t.Cleanup(func() {
		if err := f.m.DropPreview(ctx, pv.ID); err != nil {
			t.Error(err)
		}
		_, _ = docker("rm", "-f", cl[network])
		if out, err := docker("network", "rm", network); err != nil {
			t.Error(out)
		}
	})
	var cs []deploy.Conn
	for _, db := range dbs {
		c, err := f.m.PreviewConn(db, pv, network)
		if err != nil {
			t.Fatal(err)
		}
		cs = append(cs, c)
	}
	if _, err := f.m.ReadyPreview(ctx, pv); err != nil {
		t.Fatal(err)
	}
	return pv, network, cs
}

// A preview's role works in its own database and gets into no other on the
// preview server, and production's server is out of its reach altogether.
func TestPreviewIsolation(t *testing.T) {
	for v := range images[store.Postgres] {
		t.Run("postgres"+v, func(t *testing.T) {
			f, cl := live(t), clients{}
			ctx := context.Background()
			db := f.mk(t, "main", store.Postgres, v, "")
			f.put(t, db, "production-row")
			f.backup(t, db)
			prod, err := deploy.ProductionConn(f.m.Key, db)
			if err != nil {
				t.Fatal(err)
			}
			sql := func(network string, c deploy.Conn, q string) (string, error) {
				t.Helper()
				return cl.run(t, network, images[db.Engine][v].image, "psql", "-XAtqw", "-v", "ON_ERROR_STOP=1", c.URL(), "-c", q)
			}
			pvA, netA, as := f.livePreview(t, cl, "a", db)
			copied := db
			copied.Config.PreviewCopy = true
			pvB, netB, bs := f.livePreview(t, cl, "b", copied)
			a, b := as[0], bs[0]
			srv := f.server(t)
			if out, err := sql(netA, a, "CREATE TABLE t (v text); INSERT INTO t VALUES ('mine'); SELECT v FROM t"); err != nil || out != "mine" {
				t.Fatalf("own database: %s", out)
			}
			if out, err := sql(netB, b, "SELECT v FROM t"); err != nil || out != "production-row" {
				t.Fatalf("copied database: %s", out)
			}
			for what, x := range map[string]string{"another preview": b.Database, "the server's": "postgres", "a template": "template1"} {
				c := a
				c.Database = x
				if out, err := sql(netA, c, "SELECT 1"); err == nil || !strings.Contains(out, "permission denied") {
					t.Errorf("preview got into %s: %s", what, out)
				}
			}
			for what, q := range map[string]string{ //nolint:gosec // G101: SQL a preview must not get to run
				"become another preview": "SET ROLE " + b.User, "become the superuser": "SET ROLE postgres", "make a role": "CREATE ROLE x", "make a database": "CREATE DATABASE x",
				"read the passwords": "SELECT * FROM pg_authid", "run a program": "COPY t FROM PROGRAM 'id'", "read a file": "SELECT pg_read_file('/etc/passwd')",
				"configure the server": "ALTER SYSTEM SET max_connections = 1", "lift its connection limit": "ALTER ROLE " + a.User + " CONNECTION LIMIT -1",
				"lift the limit on temporary files": "SET temp_file_limit = -1", "end another's sessions": "SELECT 1/(count(*) FILTER (WHERE query IS NOT NULL AND usename = 'postgres' AND query <> '<insufficient privilege>')) FROM pg_stat_activity",
			} {
				if out, err := sql(netA, a, q); err == nil {
					t.Errorf("preview can %s: %s", what, out)
				}
			}

			// Production by name, by address and with its real password.
			ip, err := docker("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", Container(db.ID))
			if err != nil || net.ParseIP(ip) == nil {
				t.Fatalf("production's address: %s", ip)
			}
			byIP := prod
			byIP.Host = ip
			if out, err := sql(netA, byIP, "SELECT 1"); err == nil || strings.Contains(out, "FATAL") { // FATAL is a server's answer
				t.Errorf("preview reached production's server: %s", out)
			}
			if out, err := sql(netA, prod, "SELECT 1"); err == nil {
				t.Errorf("production's password works on the preview server: %s", out)
			}
			if nets, err := docker("inspect", "-f", "{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}", srv); err != nil || strings.Contains(nets+" ", deploy.Network(f.p)+" ") {
				t.Errorf("the preview server is on production's network: %s", nets)
			}

			// Asleep and awake again, then on a new container: the data stays, and
			// b, which nobody woke, is still connected.
			for _, sleep := range []func(context.Context, string) error{f.m.Runner.Pause, f.m.Runner.Halt} {
				if err := sleep(ctx, srv); err != nil {
					t.Fatal(err)
				}
				cs, err := f.m.Companions(ctx, f.p.ID, pvA.ID)
				if err != nil || len(cs) != 1 {
					t.Fatalf("%+v %v", cs, err)
				}
				if err := cs[0].Up(ctx); err != nil {
					t.Fatal(err)
				}
				if out, err := sql(netA, a, "SELECT v FROM t"); err != nil || out != "mine" {
					t.Fatalf("after a wake: %s", out)
				}
				if out, err := sql(netB, b, "SELECT v FROM t"); err != nil || out != "production-row" {
					t.Fatalf("the other preview after a wake: %s", out)
				}
			}

			// A teardown leaves nothing of the preview, and the last one nothing.
			for range 2 {
				if err := f.m.DropPreview(ctx, pvA.ID); err != nil {
					t.Fatal(err)
				}
			}
			out, err := docker("exec", srv, "psql", "-XAtq", "-U", "postgres", "-c",
				"SELECT count(*) FROM pg_database WHERE datname = '"+a.Database+"' UNION ALL SELECT count(*) FROM pg_roles WHERE rolname = '"+a.User+"'")
			if err != nil || out != "0\n0" {
				t.Fatalf("left on the server: %s", out)
			}
			if err := f.m.DropPreview(ctx, pvB.ID); err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"container", "volume", "network"} {
				if out, err := docker(kind, "inspect", srv); err == nil {
					t.Errorf("the %s of the preview server is left: %s", kind, out)
				}
			}
			if out, err := sql(deploy.Network(f.p), prod, "SELECT v FROM t"); err != nil || out != "production-row" {
				t.Fatalf("production: %s", out)
			}
			_, _ = docker("rm", "-f", cl[deploy.Network(f.p)])
		})
	}
}

// A preview's Redis is its own: another preview does not reach it, it keeps
// nothing on disk, and more data than fits evicts instead of failing.
func TestPreviewRedisLive(t *testing.T) {
	for v := range images[store.Redis] {
		t.Run("redis"+v, func(t *testing.T) {
			f, cl := live(t), clients{}
			db := f.mk(t, "cache", store.Redis, v, "")
			pvA, netA, as := f.livePreview(t, cl, "a", db)
			_, netB, bs := f.livePreview(t, cl, "b", db)
			cli := func(network string, c deploy.Conn, args ...string) (string, error) {
				return cl.run(t, network, images[db.Engine][v].image, append([]string{"timeout", "5", "redis-cli", "--no-auth-warning", "-u", c.URL()}, args...)...)
			}
			if out, err := cli(netA, as[0], "SET", "k", "a"); err != nil || out != "OK" {
				t.Fatalf("set: %s", out)
			}
			if out, _ := cli(netB, bs[0], "GET", "k"); out != "" {
				t.Fatalf("another preview reads %q", out)
			}
			if out, _ := cli(netB, as[0], "GET", "k"); !strings.Contains(out, "WRONGPASS") {
				t.Fatalf("one preview's password on another's: %s", out)
			}
			pds, err := f.st.PreviewDatabases(pvA.ID)
			if err != nil {
				t.Fatal(err)
			}
			name := Container(pds[0].ID)
			if out, err := docker("inspect", "-f", "{{range .Mounts}}{{.Type}} {{end}}|{{.HostConfig.Memory}}|{{.HostConfig.ReadonlyRootfs}}", name); err != nil || strings.Contains(out, "volume") || !strings.HasSuffix(out, "|134217728|true") {
				t.Fatalf("container: %s", out)
			}
			// 200 MB into the 128 MB it may have.
			if out, err := cl.run(t, netA, images[db.Engine][v].image, "redis-benchmark", "-h", as[0].Host, "-a", as[0].Password, "-t", "set", "-d", "262144", "-n", "800", "-r", "100000", "-c", "2", "-q"); err != nil {
				t.Fatalf("fill: %s", out)
			}
			if out, err := cli(netA, as[0], "INFO", "stats"); err != nil || !strings.Contains(out, "evicted_keys:") || strings.Contains(out, "evicted_keys:0") {
				t.Fatalf("nothing was evicted: %s", out)
			}
			if out, err := docker("inspect", "-f", "{{.State.Running}} {{.State.OOMKilled}} {{.RestartCount}}", name); err != nil || out != "true false 0" {
				t.Fatalf("after filling it: %s", out)
			}
		})
	}
}
