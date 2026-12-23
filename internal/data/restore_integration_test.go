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

func (f fixture) mk(t *testing.T, name, engine, version, from string) store.Database {
	t.Helper()
	db, err := f.m.Create(f.tok, store.Database{ProjectID: f.p.ID, Name: name, Engine: engine, Version: version, RestoreFrom: from, Config: store.DatabaseConfig{MemoryMB: 256}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if db = f.get(t, db.ID); db.Status != store.DBAvailable || db.RestoreFrom != "" {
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
	if err := f.m.RestoreBackup(f.tok, db, b); err != nil {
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
						"CREATE EXTENSION pg_trgm; CREATE INDEX ON t USING gin (v gin_trgm_ops); ALTER TABLE t ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY; CREATE POLICY p ON t USING (true)"); err != nil {
						t.Fatal(out)
					}
				}
				b := f.backup(t, db)
				if fi, err := os.Stat(f.m.backupPath(b.ID)); err != nil || fi.Mode().Perm() != 0o600 || fi.Size() != b.Size {
					t.Fatalf("file: %v %v", fi, err)
				}
				f.put(t, db, "zlater")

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
	f.m.scheduled(context.Background(), time.Now()) // makes up for the failed copy
	if b, err = f.st.GetBackup(f.p.ID, b.ID); err != nil || !strings.HasPrefix(b.Remote, endpoint+"/bucket/team/a/main-"+db.ID+"/") || b.Error != "" {
		t.Fatalf("copied: %+v %v", b, err)
	}

	f.put(t, db, "two")
	if err := os.Remove(f.m.backupPath(b.ID)); err != nil {
		t.Fatal(err)
	}
	b.Local = false
	if err := f.st.FinishBackup(b); err != nil {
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
