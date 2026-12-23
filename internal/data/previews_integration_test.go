//go:build integration

package data

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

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
			if _, err := f.m.Configure(f.tok, db, func(c *store.DatabaseConfig) error { c.PreviewCopy = true; return nil }); err != nil {
				t.Fatal(err)
			}
			f.m.Wait()
			pvB, netB, bs := f.livePreview(t, cl, "b", db)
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
			for _, sleep := range []func(context.Context, string) error{f.m.Runner.Pause, func(ctx context.Context, id string) error { return f.m.Runner.Halt(ctx, id, serverGrace) }} {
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

			// What a preview can do to keep its database or another's role: mark
			// it as a template, let the other in, and leave the other an object.
			pvC, netC, cs := f.livePreview(t, cl, "c", db)
			c := cs[0]
			for _, x := range []struct {
				network string
				conn    deploy.Conn
				sql     string
			}{
				{netA, a, "ALTER DATABASE " + a.Database + " IS_TEMPLATE true"},
				{netC, c, "GRANT CONNECT, CREATE ON DATABASE " + c.Database + " TO " + a.User + "; CREATE SCHEMA s; GRANT ALL ON SCHEMA s TO " + a.User},
			} {
				if out, err := sql(x.network, x.conn, x.sql); err != nil {
					t.Fatalf("%s: %s", x.sql, out)
				}
			}
			into := a
			into.Database = c.Database
			if out, err := sql(netA, into, "CREATE TABLE s.held (v text)"); err != nil {
				t.Fatalf("an object of a's in c's database: %s", out)
			}
			// Someone sits on a connection, too.
			if out, err := docker("exec", "-d", cl[netA], "psql", a.URL(), "-c", "SELECT pg_sleep(600)"); err != nil {
				t.Fatal(out)
			}

			// Measured for real, and over a cap it stops with the reason.
			f.m.CheckServers()
			f.m.Wait()
			if all, err := f.m.PreviewServers(f.p.ID); err != nil || len(all) != 1 || all[0].Error != "" || all[0].SizeBytes == nil || *all[0].SizeBytes < 20<<20 || *all[0].SizeBytes > 1<<30 {
				t.Fatalf("size: %+v %v", all, err)
			}
			f.m.PreviewDisk = 1 << 20
			f.m.CheckServers()
			f.m.Wait()
			if all, err := f.m.PreviewServers(f.p.ID); err != nil || !strings.Contains(all[0].Error, "is stopped: it uses") {
				t.Fatalf("over the cap: %+v %v", all, err)
			}
			if out, _ := docker("inspect", "-f", "{{.State.Running}}", srv); out != "false" {
				t.Fatalf("over the cap it runs on: %s", out)
			}
			f.m.PreviewDisk = 0

			// Another preview takes every connection, without ever logging in.
			for _, start := range []func() error{func() error { return f.m.startServer(ctx, strings.TrimPrefix(srv, "hanrel-")) }, func() error { return f.m.connectServer(ctx, strings.TrimPrefix(srv, "hanrel-"), pvB.ID) }} {
				if err := start(); err != nil {
					t.Fatal(err)
				}
			}
			if out, err := docker("exec", srv, "cat", "/proc/sys/net/ipv4/ip_forward"); err != nil || out != "0" {
				t.Errorf("the preview server forwards between its networks: %s", out)
			}
			hello := fmt.Sprintf(`\000\000\000\%03o\000\003\000\000user\000%s\000database\000%s\000\000`, 25+len(b.User)+len(b.Database), b.User, b.Database)
			if out, err := docker("exec", "-d", cl[netB], "sh", "-c", "for i in $(seq 230); do (printf '"+hello+"'; sleep 30) | nc "+b.Host+" 5432 >/dev/null 2>&1 & done; wait"); err != nil {
				t.Fatal(out)
			}
			full := false
			for range 20 {
				out, err := docker("exec", srv, "psql", "-XAtq", "-U", "postgres", "-c", "SELECT 1")
				if full = err != nil && strings.Contains(out, "too many clients"); full {
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
			if !full {
				t.Error("the connections were not used up, so this proves nothing")
			}

			// A teardown leaves nothing of the preview, and the last one nothing.
			if err := f.st.RetirePreview(pvA.ID, "closed"); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := f.m.DropPreview(ctx, pvA.ID); err != nil {
					t.Fatal(err)
				}
			}
			out, err := docker("exec", srv, "psql", "-XAtq", "-U", "postgres", "-c",
				"SELECT count(*) FROM pg_database WHERE datname = '"+a.Database+"' UNION ALL SELECT count(*) FROM pg_roles WHERE rolname = '"+a.User+"' AND rolcanlogin")
			if err != nil || out != "0\n0" {
				t.Fatalf("left on the server: %s", out)
			}
			// The role itself was held by its table in c's database, and goes with that.
			if err := f.m.DropPreview(ctx, pvC.ID); err != nil {
				t.Fatal(err)
			}
			if out, err := docker("exec", srv, "psql", "-XAtq", "-U", "postgres", "-c", "SELECT string_agg(rolname, ' ') FROM pg_roles WHERE rolname LIKE 'pd%'"); err != nil || out != b.User {
				t.Fatalf("roles left: %s", out)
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

// What a preview does to blind the size check, very many files and a busy
// server, ends in a known size or a stopped server, soon. And what it writes to
// the server's log is neither kept nor without a limit.
func TestPreviewCannotEscapeTheCap(t *testing.T) {
	f, cl := live(t), clients{}
	db := f.mk(t, "main", store.Postgres, "18", "")
	_, network, cs := f.livePreview(t, cl, "a", db)
	image, url, srv := images[store.Postgres]["18"].image, cs[0].URL(), f.server(t)

	prod, err := deploy.ProductionConn(f.m.Key, db)
	if err != nil {
		t.Fatal(err)
	}
	const big = `(echo "SELECT 'secretrow' AS nothing_"; head -c 20000000 /dev/zero | tr '\0' x; echo " FROM nowhere;") | psql -XAtqw "$0" >/dev/null 2>&1; true`
	for range 5 {
		if out, err := cl.run(t, network, image, "sh", "-c", big, url); err != nil {
			t.Fatal(out)
		}
	}
	if out, err := cl.run(t, network, image, "psql", "-XAtqw", url, "-c", "DO $$ BEGIN RAISE EXCEPTION '%', repeat('secretrow', 100000); END $$"); err == nil {
		t.Fatal(out)
	}
	_, _ = cl.run(t, deploy.Network(f.p), image, "psql", "-XAtqw", prod.URL(), "-c", "SELECT 'secretrow' FROM nowhere")
	_, _ = cl.run(t, deploy.Network(f.p), image, "psql", "-XAtqw", prod.URL(), "-c", "CREATE TABLE u (v text UNIQUE); INSERT INTO u VALUES ('secretrow')", "-c", "INSERT INTO u VALUES ('secretrow')", // DETAIL
		"-c", "DO $$ BEGIN EXECUTE 'SELECT ''secretrow'' FROM nowhere'; END $$") // QUERY and CONTEXT
	if out, _ := docker("logs", Container(db.ID)); !strings.Contains(out, "duplicate key value") {
		t.Error("production's log has no errors at all")
	}
	t.Cleanup(func() { _, _ = docker("rm", "-f", cl[deploy.Network(f.p)]) })
	for _, name := range []string{srv, Container(db.ID)} {
		if out, err := docker("logs", name); err != nil || len(out) > 100_000 || strings.Contains(out, "secretrow") {
			t.Errorf("%s logged %d bytes, a statement's text: %v (%v)", name, len(out), strings.Contains(out, "secretrow"), err)
		}
		if out, err := docker("inspect", "-f", `{{.HostConfig.LogConfig.Type}} {{index .HostConfig.LogConfig.Config "max-size"}} {{index .HostConfig.LogConfig.Config "max-file"}}`, name); err != nil || out != "json-file 10m 3" {
			t.Errorf("%s: log limit %q", name, out)
		}
	}

	if out, err := cl.run(t, network, image, "psql", "-XAtqw", url, "-c", "SET synchronous_commit = off", "-c", `DO $$ DECLARE until timestamptz := clock_timestamp() + '25 s'; i int := 0; BEGIN
  WHILE clock_timestamp() < until LOOP
    i := i + 1; EXECUTE 'CREATE TABLE t' || i || ' (a int PRIMARY KEY, b text)';
    IF i % 200 = 0 THEN COMMIT; END IF;
  END LOOP; END $$`); err != nil {
		t.Fatal(out)
	}
	for range 19 {
		if out, err := docker("exec", "-d", cl[network], "psql", url, "-c", "DO $$ BEGIN LOOP END LOOP; END $$"); err != nil {
			t.Fatal(out)
		}
	}
	time.Sleep(2 * time.Second)
	start := time.Now()
	f.m.CheckServers()
	f.m.Wait()
	took := time.Since(start)
	all, err := f.m.PreviewServers(f.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	running, _ := docker("inspect", "-f", "{{.State.Running}}", srv)
	t.Logf("checked in %v: %+v, running %s", took.Round(100*time.Millisecond), all[0], running)
	if stopped := strings.Contains(all[0].Error, "could not be measured"); (stopped && running != "false") || (!stopped && all[0].SizeBytes == nil) || took > 2*diskTimeout+serverGrace+5*time.Second {
		t.Fatal("neither measured nor stopped, or too late")
	}
}
