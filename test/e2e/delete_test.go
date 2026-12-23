//go:build integration

package e2e

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/serve"
	"github.com/blameharry/hanrel/internal/store"
)

// things lists every container, volume, network and tagged image Docker has
// whose name holds one of marks, as the command that removes it.
func things(t *testing.T, marks []string) [][]string {
	t.Helper()
	var out [][]string
	for _, k := range []struct{ list, rm []string }{
		{[]string{"ps", "-a", "--format", "{{.Names}}"}, []string{"rm", "-f", "-v"}},
		{[]string{"volume", "ls", "--format", "{{.Name}}"}, []string{"volume", "rm", "-f"}},
		{[]string{"network", "ls", "--format", "{{.Name}}"}, []string{"network", "rm"}},
		{[]string{"images", "--format", "{{.Repository}}:{{.Tag}}"}, []string{"rmi", "-f"}},
	} {
		b, err := exec.Command("docker", k.list...).Output() //nolint:gosec // G204: fixed binary, literal args
		if err != nil {
			t.Fatal(err)
		}
		for name := range strings.FieldsSeq(string(b)) {
			if slices.ContainsFunc(marks, func(m string) bool { return strings.Contains(name, m) }) {
				out = append(out, append(slices.Clone(k.rm), name))
			}
		}
	}
	return out
}

// A project with an app, a disk, a preview and databases is deleted, hanrel
// stops in the middle of it, and after the next start nothing of it is left in
// Docker or in the data directory but its backups.
func TestDeleteProject(t *testing.T) {
	const name = "goner"
	dir := t.TempDir()
	var d *deploy.Deployer
	h, stopServe := startServe(t, dir, func(x *deploy.Deployer) { d = x })
	t.Cleanup(func() { _ = stopServe() })
	src := repo(t, "db")
	git(t, src, "branch", "feat")
	head, err := exec.Command("git", "-C", src, "rev-parse", "feat").Output() //nolint:gosec // G204: fixed binary, the test's own repo
	if err != nil {
		t.Fatal(err)
	}
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": name, "repoUrl": src}, &p)
	marks := []string{"hanrel-" + name, "hanrel/" + name + ":", p.ID, teamBuilder}
	t.Cleanup(func() { // what a failed test left
		_ = stopServe()
		for _, rm := range things(t, marks) {
			_ = exec.Command("docker", rm...).Run() //nolint:gosec // G204: fixed binary, names this test's own IDs are in
		}
	})
	base := "/api/projects/" + name
	for db, engine := range map[string]string{"main": store.Postgres, "cache": store.Redis} {
		var x store.Database
		h.call(t, "POST", base+"/databases", map[string]any{"name": db, "engine": engine, "config": map[string]any{"memoryMB": 256}}, &x)
		marks = append(marks, x.ID)
	}
	h.available(t, base+"/databases/main")
	h.available(t, base+"/databases/cache")
	h.call(t, "PATCH", base+"/services/web", map[string]any{"config": map[string]any{"diskPath": "/data"}}, nil)
	h.deploy(t, base+"/deploys", map[string]any{})
	deps, err := d.PreparePreview(context.Background(), p.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: strings.TrimSpace(string(head))})
	if err != nil {
		t.Fatal(err)
	}
	for _, dep := range deps {
		if _, err := d.Execute(context.Background(), dep); err != nil {
			t.Fatal(err)
		}
	}
	svcs, err := d.Store.ListServices(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range svcs {
		marks = append(marks, s.ID)
	}
	pds, err := d.Store.PreviewDatabases("")
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range pds {
		marks = append(marks, x.ID)
		if x.ServerID != "" {
			marks = append(marks, x.ServerID)
		}
	}
	had := things(t, marks)
	if len(had) < 12 { // apps, databases, preview's, builders, volumes, networks, images
		t.Fatalf("the test sees too little: %v", had)
	}

	h.call(t, "DELETE", base+"?confirm="+name, nil, nil)
	if err := stopServe(); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if len(things(t, marks)) == 0 {
		t.Fatal("the deletion was over before serve stopped, so this tests no restart")
	}
	token := h.token
	h, stopServe = startServe(t, dir)
	h.token = token
	gone := func() bool {
		req, _ := http.NewRequest("GET", h.api+base+"/services", nil)
		req.Header.Set("Authorization", "Bearer "+h.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusNotFound
	}
	for end := time.Now().Add(3 * time.Minute); !gone(); time.Sleep(300 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not deleted: %s", h.text(t, "/api/projects"))
		}
	}
	if left := things(t, marks); len(left) != 0 {
		t.Errorf("left in Docker: %v", left)
	}
	logs, err := os.ReadDir(filepath.Join(dir, "logs"))
	if err != nil || len(logs) != 0 {
		t.Errorf("logs left: %v %v", logs, err)
	}
	backups, err := os.ReadDir(filepath.Join(dir, "backups"))
	if err != nil || len(backups) < 2 { // a restart in the middle can take one twice
		t.Errorf("final backups: %v %v", backups, err)
	}
	// No project is left, and that is not an empty hanrel.db: with something of
	// the deleted one still there, serve starts, and removes it.
	if err := stopServe(); err != nil {
		t.Fatalf("serve: %v", err)
	}
	key, err := os.ReadFile(filepath.Join(dir, "master.key")) //nolint:gosec // G304: the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	install, err := serve.InstallID(key)
	if err != nil {
		t.Fatal(err)
	}
	builder := "hanrel-bkp-" + p.ID
	if out, err := exec.Command("docker", "run", "-d", "--name", builder, "--label", "hanrel=1", "--label", "hanrel.builder=preview", "--label", "hanrel.install="+install, runtime.HelperImage, "sleep", "300").CombinedOutput(); err != nil { //nolint:gosec // G204: fixed binary, IDs hanrel made
		t.Fatalf("docker run: %v: %s", err, out)
	}
	h, stopServe = startServe(t, dir)
	h.token = token
	if left := things(t, marks); len(left) != 0 {
		t.Errorf("left after the start: %v", left)
	}
	h.call(t, "POST", "/api/projects", map[string]any{"name": name, "repoUrl": src}, nil) // the name is free
}
