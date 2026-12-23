//go:build integration

package data

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

func docker(args ...string) (string, error) {
	out, err := exec.Command("docker", args...).CombinedOutput() //nolint:gosec // G204: fixed docker binary, no shell, test values
	return strings.TrimSpace(string(out)), err
}

// live is a manager on the real Docker daemon with one project of a unique
// name. Its databases, their volumes and its network go at the end.
func live(t *testing.T) fixture {
	t.Helper()
	rt, err := runtime.New(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "hanrel.db")
	st, err := store.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "dbtest" + hex.EncodeToString(b), RepoURL: "https://github.com/a/b"})
	if err != nil {
		t.Fatal(err)
	}
	_, made, err := st.CreateToken(store.Token{TeamID: store.DefaultTeam})
	if err != nil {
		t.Fatal(err)
	}
	tok := store.Actor{TokenID: made.ID, TeamID: made.TeamID, Role: store.RoleOwner}
	m := &Manager{Store: st, Runner: rt, Key: make([]byte, 32), DataDir: t.TempDir()}
	t.Cleanup(func() {
		m.Wait()
		dbs, err := st.ListDatabases("")
		if err != nil {
			t.Error(err)
		}
		for _, db := range dbs {
			if err := m.Delete(tok, db, true); err != nil {
				t.Error(err)
			}
		}
		m.Wait()
		if out, err := docker("network", "rm", deploy.Network(p)); err != nil {
			t.Errorf("network: %s", out)
		}
		_ = st.Close()
	})
	return fixture{file: file, m: m, st: st, p: p, tok: tok}
}

// client runs a command in a throwaway container of db's image on network.
func client(db store.Database, network string, env []string, cmd ...string) (string, error) {
	args := []string{"run", "--rm", "--network", network}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	return docker(append(append(args, images[db.Engine][db.Version].image), cmd...)...)
}

// Every offered version runs hardened, is reached by name with the linked
// credentials only, and keeps its data when it is recreated.
func TestEngines(t *testing.T) {
	for engine, versions := range images {
		for v := range versions {
			t.Run(engine+v, func(t *testing.T) {
				t.Parallel()
				f := live(t)
				db, err := f.m.Create(f.tok, store.Database{ProjectID: f.p.ID, Name: "main", Engine: engine, Version: v, Config: store.DatabaseConfig{MemoryMB: 256}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				f.m.Wait()
				if db = f.get(t, db.ID); db.Status != store.DBAvailable {
					logs, _ := docker("logs", "--tail", "20", Container(db.ID))
					t.Fatalf("%s: %s\n%s", db.Status, db.Error, logs)
				}
				c, err := deploy.ProductionConn(f.m.Key, db)
				if err != nil {
					t.Fatal(err)
				}
				hardened(t, db, c.Password)
				net := deploy.Network(f.p)
				if engine == store.Postgres {
					postgresClient(t, db, net, c)
				} else {
					redisClient(t, db, net, c)
				}

				before, _ := docker("inspect", "-f", "{{.Id}}", Container(db.ID))
				if _, err := f.m.Configure(f.tok, db, set(store.DatabaseConfig{MemoryMB: 300})); err != nil {
					t.Fatal(err)
				}
				f.m.Wait()
				after, _ := docker("inspect", "-f", "{{.Id}} {{.HostConfig.Memory}}", Container(db.ID))
				if db = f.get(t, db.ID); db.Status != store.DBAvailable || strings.HasPrefix(after, before) || !strings.HasSuffix(after, " 314572800") {
					t.Fatalf("reconfigured: %s %s, container %s then %s", db.Status, db.Error, before, after)
				}
				var got string
				if engine == store.Postgres {
					got, err = client(db, net, nil, "psql", "-XAtw", c.URL(), "-c", "SELECT v FROM t")
				} else {
					got, err = client(db, net, []string{"REDISCLI_AUTH=" + c.Password}, "redis-cli", "-h", "main", "GET", "k")
				}
				if err != nil || got != "kept" {
					t.Fatalf("after a restart: %q %v", got, err)
				}
			})
		}
	}
}

func hardened(t *testing.T, db store.Database, password string) {
	t.Helper()
	name := Container(db.ID)
	got, err := docker("inspect", "-f", "{{.HostConfig.CapDrop}} {{.HostConfig.CapAdd}} {{.HostConfig.SecurityOpt}} {{.HostConfig.Privileged}} {{.HostConfig.ReadonlyRootfs}} {{len .HostConfig.PortBindings}} {{len .Mounts}} {{.HostConfig.PidsLimit}}", name)
	if want := "[ALL] [] [no-new-privileges:true] false true 0 1 512"; err != nil || got != want {
		t.Errorf("container: %s, want %s (%v)", got, want, err)
	}
	status, err := docker("exec", name, "sh", "-c", "grep -E 'CapEff|NoNewPrivs' /proc/1/status; id -u")
	if err != nil || !strings.Contains(status, "CapEff:\t0000000000000000") || !strings.Contains(status, "NoNewPrivs:\t1") || strings.HasSuffix(status, "\n0") {
		t.Errorf("process: %s (%v)", status, err)
	}
	if argv, err := docker("exec", name, "sh", "-c", "cat /proc/[0-9]*/cmdline"); err != nil || strings.Contains(argv, password) {
		t.Errorf("the password is in an argv (%v)", err)
	}
	if logs, err := docker("logs", name); err != nil || strings.Contains(logs, password) {
		t.Errorf("the password is in the log (%v)", err)
	}
}

func postgresClient(t *testing.T, db store.Database, net string, c deploy.Conn) {
	t.Helper()
	sql := func(url, q string) (string, error) {
		return client(db, net, nil, "psql", "-XAtw", url, "-c", q)
	}
	if out, err := sql(c.URL(), "CREATE TABLE t (v text); INSERT INTO t VALUES ('kept'); CREATE EXTENSION pg_trgm"); err != nil {
		t.Fatalf("app role: %s", out)
	}
	if out, err := sql(c.URL(), "SELECT rolsuper OR rolcreatedb OR rolcreaterole FROM pg_roles WHERE rolname = current_user"); err != nil || out != "f" {
		t.Errorf("app role is too strong: %s", out)
	}
	for what, x := range map[string]deploy.Conn{
		"the superuser over the network": {User: deploy.PostgresAdmin, Password: c.Password, Database: "postgres"},
		"a wrong password":               {User: c.User, Password: "wrong", Database: c.Database},
		"the postgres database":          {User: c.User, Password: c.Password, Database: "postgres"},
	} {
		x.Engine, x.Host, x.Port = c.Engine, c.Host, c.Port
		if out, err := sql(x.URL(), "SELECT 1"); err == nil {
			t.Errorf("%s got in: %s", what, out)
		}
	}
}

func redisClient(t *testing.T, db store.Database, net string, c deploy.Conn) {
	t.Helper()
	if out, err := client(db, net, []string{"REDISCLI_AUTH=" + c.Password}, "redis-cli", "-e", "-h", c.Host, "SET", "k", "kept"); err != nil || out != "OK" {
		t.Fatalf("set: %s %v", out, err)
	}
	if out, _ := client(db, net, nil, "redis-cli", "-h", c.Host, "GET", "k"); !strings.Contains(out, "NOAUTH") {
		t.Errorf("without a password: %s", out)
	}
	if out, err := client(db, net, []string{"REDISCLI_AUTH=" + c.Password}, "redis-cli", "-h", c.Host, "CONFIG", "GET", "maxmemory-policy"); err != nil || !strings.Contains(out, "volatile-lru") {
		t.Errorf("policy: %s", out)
	}
}
