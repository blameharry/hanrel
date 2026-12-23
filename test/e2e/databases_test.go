//go:build integration

package e2e

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/data"
	"github.com/blameharry/hanrel/internal/store"
)

// An app reaches the databases linked to it, by name through the egress
// policy, and finds its data again after serve restarted.
func TestDatabases(t *testing.T) {
	dir := t.TempDir()
	h, out, stopServe := startServe(t, dir)
	t.Cleanup(func() {
		if err := stopServe(); err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	h.token = strings.Split(out.String(), "\n")[1]

	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": repo(t, "db")}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { removeDatabases(t, dir) }) // before the network goes
	t.Cleanup(func() { _ = stopServe() })
	base := "/api/projects/" + project + "/databases"
	for name, engine := range map[string]string{"main": store.Postgres, "cache": store.Redis} {
		h.call(t, "POST", base, map[string]any{"name": name, "engine": engine, "config": map[string]any{"memoryMB": 256}}, nil)
	}
	for _, name := range []string{"main", "cache"} {
		h.available(t, base+"/"+name)
	}
	h.deploy(t, "/api/projects/"+project+"/deploys", map[string]any{})
	expectVersion(t, h, "redis=1 postgres=true")

	if err := stopServe(); err != nil {
		t.Fatal(err)
	}
	h2, _, stop2 := startServe(t, dir)
	stopServe = stop2 // the cleanups above stop whichever serve runs
	h2.token = h.token
	h2.available(t, base+"/main")
	expectVersion(t, h2, "redis=2 postgres=true")

	for _, name := range []string{"main", "cache"} {
		h2.call(t, "DELETE", base+"/"+name+"?confirm="+name, nil, nil)
	}
	for end := time.Now().Add(time.Minute); ; time.Sleep(300 * time.Millisecond) {
		var left []store.Database
		h2.call(t, "GET", base, nil, &left)
		if len(left) == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("still there: %+v", left)
		}
	}
	if left := dockerOut(t, "volume", "ls", "-q", "--filter", "name=hanrel-db_"); left != "" {
		t.Fatalf("volumes left behind: %s", left)
	}
}

// available waits until the database at path is.
func (h harness) available(t *testing.T, path string) {
	t.Helper()
	var db store.Database
	for end := time.Now().Add(4 * time.Minute); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		h.call(t, "GET", path, nil, &db)
		switch db.Status {
		case store.DBAvailable:
			return
		case store.DBFailed:
			t.Fatalf("database failed: %s", db.Error)
		}
	}
	t.Fatalf("database still %s", db.Status)
}

// removeDatabases removes what a failed test left. It runs after serve has
// stopped and reads the databases from its store.
func removeDatabases(t *testing.T, dir string) {
	st, err := store.Open(filepath.Join(dir, "hanrel.db"))
	if err != nil {
		t.Errorf("cleanup: %v", err)
		return
	}
	defer func() { _ = st.Close() }()
	dbs, err := st.ListDatabases("")
	if err != nil {
		t.Errorf("cleanup: %v", err)
	}
	for _, db := range dbs {
		dockerOut(t, "rm", "-f", data.Container(db.ID))
		dockerOut(t, "volume", "rm", "-f", db.Volume)
	}
}
