//go:build integration

package data

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

func (f fixture) mk(t *testing.T, name, engine, version, from string) store.Database {
	t.Helper()
	db, err := f.m.Create(f.tok, store.Database{ProjectID: f.p.ID, Name: name, Engine: engine, Version: version, RestoreFrom: from, Config: store.DatabaseConfig{MemoryMB: 256}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if db = f.get(t, db.ID); db.Status != store.DBAvailable || db.Error != "" {
		t.Fatalf("%s: %s %s", name, db.Status, db.Error)
	}
	return db
}

func (f fixture) backup(t *testing.T, db store.Database) store.Backup {
	t.Helper()
	b, err := f.m.Backup(f.tok, db)
	if err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if b, err = f.st.GetBackup(f.p.ID, b.ID); err != nil || b.Status != store.BackupDone || !b.Local {
		t.Fatalf("backup: %+v %v", b, err)
	}
	return b
}

func (f fixture) restore(t *testing.T, db store.Database, b store.Backup) store.Database {
	t.Helper()
	if _, err := f.m.RestoreBackup(f.tok, db, b); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	return f.get(t, db.ID)
}

// A backup of every offered version restores, into its own database and into
// a new one, and a restore that fails at any stage leaves the data alone.
func TestBackupRestore(t *testing.T) {
	for engine, versions := range images {
		for v := range versions {
			t.Run(engine+v, func(t *testing.T) {
				t.Parallel()
				f := live(t)
				db := f.mk(t, "main", engine, v, "")
				f.put(t, db, "one")
				f.put(t, db, "two")
				if engine == store.Postgres { // what a plain role could not dump, or a superuser would have to restore
					c, _ := deploy.ProductionConn(f.m.Key, db)
					if out, err := client(db, deploy.Network(f.p), nil, "psql", "-Xw", "-v", "ON_ERROR_STOP=1", c.URL(), "-c",
						"ALTER DATABASE app SET timezone = 'Asia/Kolkata'; ALTER DATABASE app SET search_path = \"$user\", public, extra; CREATE EXTENSION pg_trgm; CREATE INDEX ON t USING gin (v gin_trgm_ops); ALTER TABLE t ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY; CREATE POLICY p ON t USING (true)"); err != nil {
						t.Fatal(out)
					}
				}
				b := f.backup(t, db)
				if fi, err := os.Stat(f.m.backupPath(b.ID)); err != nil || fi.Mode().Perm() != 0o600 || fi.Size() != b.Size {
					t.Fatalf("file: %v %v", fi, err)
				}
				f.put(t, db, "zlater")
				if engine == store.Postgres { // changed since the backup: the restore keeps the newer setting
					c, _ := deploy.ProductionConn(f.m.Key, db)
					if out, err := client(db, deploy.Network(f.p), nil, "psql", "-Xw", c.URL(), "-c", "ALTER DATABASE app SET timezone = 'Asia/Tokyo'"); err != nil {
						t.Fatal(out)
					}
				}

				if engine == store.Postgres { // an app that holds a connection does not stop a restore
					c, _ := deploy.ProductionConn(f.m.Key, db)
					id, err := docker("run", "-d", "--rm", "--network", deploy.Network(f.p), images[engine][v].image, "psql", "-Xw", c.URL(), "-c", "SELECT pg_sleep(120)")
					if err != nil {
						t.Fatal(id)
					}
					defer func() { _, _ = docker("rm", "-f", id) }()
				}
				if db = f.restore(t, db, b); db.Status != store.DBAvailable || db.Error != "" {
					t.Fatalf("restore: %s %s", db.Status, db.Error)
				}
				if got := f.all(t, db); got != "one two" {
					t.Fatalf("restored %q", got)
				}
				f.settings(t, db)
				f.put(t, db, "zthree") // it takes writes again
				bs, err := f.st.ListBackups(f.p.ID, db.ID)
				if err != nil || len(bs) != 2 || bs[0].Kind != store.BackupRestore || bs[0].Status != store.BackupDone {
					t.Fatalf("backups: %+v %v", bs, err)
				}

				// A damaged file is refused; one whose hash is right but whose
				// contents are cut short fails in the engine, partway.
				good, err := os.ReadFile(f.m.backupPath(b.ID))
				if err != nil {
					t.Fatal(err)
				}
				cut := good[:len(good)*3/4]
				if err := os.WriteFile(f.m.backupPath(b.ID), cut, 0o600); err != nil { //nolint:gosec // G703: the test's own temp dir and a store generated ID
					t.Fatal(err)
				}
				if db = f.restore(t, db, b); db.Status != store.DBAvailable || !strings.Contains(db.Error, "damaged") || !strings.Contains(db.Error, "unchanged") {
					t.Fatalf("damaged: %s %s", db.Status, db.Error)
				}
				sum := sha256.Sum256(cut)
				short := b
				short.Size, short.SHA256 = int64(len(cut)), hex.EncodeToString(sum[:])
				if err := f.st.FinishBackup(short); err != nil {
					t.Fatal(err)
				}
				if db = f.restore(t, db, short); db.Status != store.DBAvailable || !strings.Contains(db.Error, "unchanged") {
					t.Fatalf("cut short: %s %s", db.Status, db.Error)
				}
				if got := f.all(t, db); got != "one two zthree" {
					t.Fatalf("a failed restore changed the data: %q", got)
				}
				f.put(t, db, "zzfour")

				// What the restore replaced is itself a backup, for a new database.
				undo := f.mk(t, "undo", engine, v, bs[0].ID)
				if got := f.all(t, undo); got != "one two zlater" {
					t.Fatalf("from the backup before the restore: %q", got)
				}
				f.settings(t, undo) // they come with the dump, too

				if left, _ := docker("volume", "ls", "-q", "--filter", "name="+db.ID); engine == store.Redis && len(strings.Fields(left)) > 2 {
					t.Errorf("volumes after the restores: %s", left)
				}

				// Deleting leaves a final backup that brings the data back.
				if err := f.m.Delete(f.tok, db, false); err != nil {
					t.Fatal(err)
				}
				f.m.Wait()
				if bs, err = f.st.ListBackups(f.p.ID, db.ID); err != nil || bs[0].Kind != store.BackupFinal || bs[0].Status != store.BackupDone {
					t.Fatalf("final: %+v %v", bs, err)
				}
				back := f.mk(t, "main", engine, v, bs[0].ID)
				if got := f.all(t, back); got != "one two zthree zzfour" {
					t.Fatalf("from the final backup: %q", got)
				}
				if left, _ := docker("ps", "-aq", "--filter", "name="+db.ID); left != "" {
					t.Errorf("containers left: %s", left)
				}
				if left, _ := docker("volume", "ls", "-q", "--filter", "name="+db.ID); left != "" {
					t.Errorf("volumes left: %s", left)
				}
			})
		}
	}
}

// s3Image is Versity's S3 gateway over a directory: a server not written by us.
const s3Image = "ghcr.io/versity/versitygw:v1.12.0@sha256:6c597c8e9f7aa4ea25ebc1c414349949d1b385a08eac84705e1ec2a876bb8158"

// settings checks that the ALTER DATABASE settings TestBackupRestore made are
// in force for a new connection.
func (f fixture) settings(t *testing.T, db store.Database) {
	t.Helper()
	if db.Engine != store.Postgres {
		return
	}
	c, err := deploy.ProductionConn(f.m.Key, db)
	if err != nil {
		t.Fatal(err)
	}
	out, err := client(db, deploy.Network(f.p), nil, "psql", "-XAtw", c.URL(), "-c", "SHOW timezone", "-c", "SHOW search_path")
	if err != nil || out != "Asia/Tokyo\n\"$user\", public, extra" {
		t.Fatalf("ALTER DATABASE settings: %q %v", out, err)
	}
}

// hanrel.db, master.key and the backups are brought to a new box, where no
// volume exists: nothing starts empty, and a restore of each database brings
// its data back under the same address and password.
func TestNewBox(t *testing.T) {
	for _, engine := range []string{store.Postgres, store.Redis} {
		t.Run(engine, func(t *testing.T) {
			t.Parallel()
			f := live(t)
			db := f.mk(t, "main", engine, "", "")
			f.put(t, db, "one")
			b := f.backup(t, db)
			for _, args := range [][]string{{"rm", "-f", Container(db.ID)}, {"volume", "rm", db.Volume}} {
				if out, err := docker(args...); err != nil {
					t.Fatal(out)
				}
			}
			f.restart(t)
			if db = f.get(t, db.ID); db.Status != store.DBFailed || !strings.Contains(db.Error, "hanrel db restore") {
				t.Fatalf("on the new box: %s %s", db.Status, db.Error)
			}
			if db = f.restore(t, db, b); db.Status != store.DBAvailable || db.Error != "" || f.all(t, db) != "one" {
				t.Fatalf("restored: %s %s", db.Status, db.Error)
			}
			f.put(t, db, "two")
			f.restart(t)
			if got := f.all(t, db); got != "one two" {
				t.Fatalf("after another start: %q", got)
			}
		})
	}
}

// A row that cannot be loaded back shows as its error code, never as itself.
func TestNoRowsFromEngine(t *testing.T) {
	t.Parallel()
	f := live(t)
	db := f.mk(t, "main", store.Postgres, "", "")
	c, err := deploy.ProductionConn(f.m.Key, db)
	if err != nil {
		t.Fatal(err)
	}
	// The check passes for the row now, and not when the dump is loaded.
	if out, err := client(db, deploy.Network(f.p), nil, "psql", "-Xw", "-v", "ON_ERROR_STOP=1", c.URL(), "-c",
		"CREATE FUNCTION ok(v text) RETURNS bool LANGUAGE sql IMMUTABLE AS 'SELECT true'; CREATE TABLE t (v text CHECK (ok(v))); INSERT INTO t VALUES ('alice@customer.example'); CREATE OR REPLACE FUNCTION ok(v text) RETURNS bool LANGUAGE sql IMMUTABLE AS 'SELECT false'"); err != nil {
		t.Fatal(out)
	}
	db = f.restore(t, db, f.backup(t, db))
	if !strings.Contains(db.Error, "23514") || strings.Contains(db.Error, "customer") || f.all(t, db) != "alice@customer.example" {
		t.Fatalf("%s %q", db.Status, db.Error)
	}
}

// The app's role writes what a dump holds and what its settings are. Neither
// ever runs as a command or as the superuser.
func TestDumpRunsNothing(t *testing.T) {
	t.Parallel()
	f := live(t)
	db := f.mk(t, "main", store.Postgres, "", "")
	c, err := deploy.ProductionConn(f.m.Key, db)
	if err != nil {
		t.Fatal(err)
	}
	const shell = `\! touch /tmp/pwned; psql -U postgres -c "ALTER ROLE app SUPERUSER"`
	evil := `"it's` + "\n" + strings.ReplaceAll(shell, `"`, `""`) + `"` // a schema's name may hold anything
	run := func(q string) {
		t.Helper()
		if out, err := client(db, deploy.Network(f.p), nil, "psql", "-Xw", "-v", "ON_ERROR_STOP=1", c.URL(), "-c", q); err != nil {
			t.Fatal(out)
		}
	}
	nothingRan := func(x store.Database) {
		t.Helper()
		if out, err := docker("exec", Container(x.ID), "ls", "/tmp/pwned"); err == nil {
			t.Fatalf("%s: a command ran: %s", x.Name, out)
		}
		out, err := docker("exec", Container(x.ID), "psql", "-XAtq", "-U", "postgres", "-c", "SELECT rolsuper FROM pg_roles WHERE rolname = 'app'")
		if err != nil || out != "f" {
			t.Fatalf("%s: the app's role is a superuser: %s %v", x.Name, out, err)
		}
	}

	// Two rounds: the quote the second leaves open would hide the first from a
	// script that picks lines out of a dump.
	run("CREATE FUNCTION f() RETURNS int LANGUAGE sql AS $f$\n/*\nALTER DATABASE app SET timezone = 'UTC' " + shell + "\n" + shell + "\n*/ SELECT 1 $f$")
	run("CREATE TABLE t (v text); INSERT INTO t VALUES (E'\\\\.\n" + strings.ReplaceAll(strings.ReplaceAll(shell, `\`, `\\`), "'", "''") + "')")
	if db = f.restore(t, db, f.backup(t, db)); db.Error != "" {
		t.Fatal(db.Error)
	}
	nothingRan(db)

	run("ALTER DATABASE app SET search_path = public, " + evil)
	before, err := client(db, deploy.Network(f.p), nil, "psql", "-XAtw", c.URL(), "-c", "SHOW search_path")
	if err != nil || !strings.Contains(before, "touch /tmp/pwned") {
		t.Fatalf("search_path: %q %v", before, err)
	}
	b := f.backup(t, db)
	copied := f.mk(t, "copy", store.Postgres, "", b.ID) // its settings come from the backup
	if db = f.restore(t, db, b); db.Error != "" {
		t.Fatal(db.Error)
	}
	for _, x := range []store.Database{db, copied} {
		nothingRan(x)
		c, err := deploy.ProductionConn(f.m.Key, x)
		if err != nil {
			t.Fatal(err)
		}
		out, err := client(x, deploy.Network(f.p), nil, "psql", "-XAtw", c.URL(), "-c", "SHOW search_path", "-c", "SELECT count(*) FROM t")
		if err != nil || out != before+"\n1" {
			t.Fatalf("%s: %q, want %q (%v)", x.Name, out, before, err)
		}
	}
}

// A real S3 server accepts our signatures, and a backup that is only in the
// bucket restores.
func TestBucket(t *testing.T) {
	t.Parallel()
	f := live(t)
	f.m.HTTP = http.DefaultClient // the real client refuses this loopback server; see s3.TestHTTPClientSSRF
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	id, err := docker("run", "-d", "--rm", "-p", "127.0.0.1:"+strconv.Itoa(port)+":7070", "-e", "ROOT_ACCESS_KEY=tester", "-e", "ROOT_SECRET_KEY=not-a-secret",
		"--entrypoint", "sh", s3Image, "-c", "mkdir -p /tmp/gw/bucket && exec versitygw --port :7070 --health /health posix --nometa /tmp/gw")
	if err != nil {
		t.Fatal(id)
	}
	defer func() { _, _ = docker("rm", "-f", id) }()
	endpoint := "http://127.0.0.1:" + strconv.Itoa(port)
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		resp, err := http.Get(endpoint + "/health") //nolint:gosec // G107: the test's own server
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(end) {
			t.Fatal("the S3 server did not start")
		}
	}
	set := func(secret string) {
		t.Helper()
		if err := f.st.SetBackupTarget(f.tok, f.m.Key, store.BackupTarget{ProjectID: f.p.ID, Endpoint: endpoint, Region: "us-east-1", Bucket: "bucket", Prefix: "team/a", AccessKey: "tester"}, secret); err != nil {
			t.Fatal(err)
		}
	}
	db := f.mk(t, "main", store.Postgres, "18", "")
	f.put(t, db, "one")

	set("wrong-secret")
	b := f.backup(t, db)
	if b.Remote != "" || !strings.Contains(b.Error, "SignatureDoesNotMatch") {
		t.Fatalf("with a wrong secret: %+v", b)
	}
	set("not-a-secret")
	f.m.scheduled(time.Now()) // makes up for the failed copy
	f.m.Wait()
	if b, err = f.st.GetBackup(f.p.ID, b.ID); err != nil || !strings.HasPrefix(b.Remote, endpoint+"/bucket/team/a/main-"+db.ID+"/") || b.Error != "" {
		t.Fatalf("copied: %+v %v", b, err)
	}

	f.put(t, db, "two")
	if err := os.Remove(f.m.backupPath(b.ID)); err != nil {
		t.Fatal(err)
	}
	if db = f.restore(t, db, b); db.Error != "" || f.all(t, db) != "one" {
		t.Fatalf("from the bucket: %s %q", db.Error, f.all(t, db))
	}
	if err := f.m.DeleteBackup(context.Background(), f.tok, b); err != nil {
		t.Fatal(err)
	}
	c, err := f.m.bucket(f.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := c.Get(context.Background(), b.Remote); err == nil {
		_ = r.Close()
		t.Fatal("the copy is still in the bucket")
	}
	left, err := os.ReadDir(f.m.backupDir())
	if err != nil || len(left) != 1 { // the one taken before the restore
		t.Fatalf("files: %v %v", left, err)
	}
}
