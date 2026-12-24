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

	"github.com/blameharry/hanrel/internal/api"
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
		var stderr strings.Builder
		cmd := exec.Command("docker", k.list...) //nolint:gosec // G204: fixed binary, literal args
		cmd.Stderr = &stderr
		b, err := cmd.Output()
		if err != nil {
			t.Fatalf("docker %s: %v: %s", strings.Join(k.list, " "), err, &stderr)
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
// Docker or in the data directory but its backups. The team's build container
// is shared: it stays for the team's other project, and goes with that one.
func TestDeleteProject(t *testing.T) {
	name, keeper := "goner"+runID, "keeper"+runID
	dir := t.TempDir()
	var d *deploy.Deployer
	h, stopServe := startServe(t, dir, func(x *deploy.Deployer) { d = x })
	t.Cleanup(func() { _ = stopServe() })
	// A team of its own: the deletion takes the build container of the team
	// with its last project, and the default team's has the same name in every
	// hanrel on this machine.
	team, err := d.Store.CreateTeam(name)
	if err != nil {
		t.Fatal(err)
	}
	if h.token, _, err = d.Store.CreateToken(store.Token{TeamID: team, Actions: api.AllActions()}); err != nil {
		t.Fatal(err)
	}
	src := repo(t, "db")
	git(t, src, "branch", "feat")
	head, err := exec.Command("git", "-C", src, "rev-parse", "feat").Output() //nolint:gosec // G204: fixed binary, the test's own repo
	if err != nil {
		t.Fatal(err)
	}
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": name, "repoUrl": src}, &p)
	marks := []string{"hanrel-" + name, "hanrel/" + name + ":", p.ID}
	teamMark := []string{"hanrel-bk-" + team}
	var k store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": keeper, "repoUrl": repo(t, "app"), "port": 3000}, &k)
	keeperMarks := []string{"hanrel-" + keeper, "hanrel/" + keeper + ":", k.ID}
	t.Cleanup(func() { // what a failed test left
		_ = stopServe()
		for _, rm := range things(t, slices.Concat(marks, keeperMarks, teamMark)) {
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
	h.call(t, "PATCH", base+"/services/web", map[string]any{"diskPath": "/data"}, nil)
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
	h.deploy(t, "/api/projects/"+keeper+"/deploys", map[string]any{})
	kept := things(t, slices.Concat(keeperMarks, teamMark))
	deployed, err := d.Store.ProjectDeploys(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	had := slices.Concat(things(t, marks), things(t, teamMark))
	for _, builder := range []string{"hanrel-bk-" + team, "hanrel-bkp-" + p.ID} {
		if !slices.ContainsFunc(had, func(c []string) bool { return c[len(c)-1] == builder }) {
			t.Fatalf("no build container %s: %v", builder, had)
		}
	}
	if len(had) < 14 { // apps, databases, preview's, builders, volumes, networks, images
		t.Fatalf("the test sees too little: %v", had)
	}

	h.call(t, "DELETE", base+"?confirm="+name, nil, nil)
	// Past its backups: before that a restart ends the deletion.
	for end := time.Now().Add(2 * time.Minute); ; time.Sleep(20 * time.Millisecond) {
		now, err := d.Store.ProjectByID(p.ID)
		if err != nil || now.DeleteError != "" || time.Now().After(end) {
			t.Fatalf("never got to the removal: %+v %v", now, err)
		}
		if now.DeleteStage == store.DeleteRemoving {
			break
		}
	}
	if err := stopServe(); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if len(things(t, marks)) == 0 {
		t.Fatal("the deletion was over before serve stopped, so this tests no restart")
	}
	token := h.token
	h, stopServe = startServe(t, dir)
	h.token = token
	h.deleted(t, base)
	if left := things(t, marks); len(left) != 0 {
		t.Errorf("left in Docker: %v", left)
	}
	logs := func() (names []string) {
		es, err := os.ReadDir(filepath.Join(dir, "logs"))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			names = append(names, e.Name())
		}
		return names
	}
	for _, dep := range deployed {
		if slices.ContainsFunc(logs(), func(n string) bool { return strings.Contains(n, dep.ID) }) {
			t.Errorf("log of %s left: %v", dep.ID, logs())
		}
	}
	// The team's other project has everything it had, the shared build
	// container and cache included, and is served.
	if now := things(t, slices.Concat(keeperMarks, teamMark)); !slices.EqualFunc(now, kept, slices.Equal) {
		t.Errorf("the other project has %v, had %v", now, kept)
	}
	req, _ := http.NewRequest("GET", h.proxy+"/", nil)
	req.Host = keeper + ".localtest"
	if resp, err := http.DefaultClient.Do(req); err != nil {
		t.Error(err)
	} else if _ = resp.Body.Close(); resp.StatusCode != http.StatusOK {
		t.Errorf("the other project answers %d", resp.StatusCode)
	}
	backups, err := os.ReadDir(filepath.Join(dir, "backups"))
	if err != nil || len(backups) != 2 {
		t.Errorf("final backups: %v %v", backups, err)
	}
	h.call(t, "POST", "/api/projects", map[string]any{"name": name, "repoUrl": src}, nil) // the name is free

	// The team's last project takes the build container with it.
	h.call(t, "DELETE", "/api/projects/"+name+"?confirm="+name, nil, nil)
	h.deleted(t, base)
	h.call(t, "DELETE", "/api/projects/"+keeper+"?confirm="+keeper, nil, nil)
	h.deleted(t, "/api/projects/"+keeper)
	if left := things(t, slices.Concat(marks, keeperMarks, teamMark)); len(left) != 0 || len(logs()) != 0 {
		t.Errorf("left of the last project: %v, logs %v", left, logs())
	}

	// No project is left, and that is not an empty hanrel.db: with something of
	// a deleted one still there, serve starts, and removes it.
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
	if out, err := exec.Command("docker", "run", "-d", "--name", "hanrel-bkp-"+p.ID, "--label", "hanrel=1", "--label", "hanrel.builder=preview", "--label", "hanrel.install="+install, runtime.HelperImage, "sleep", "300").CombinedOutput(); err != nil { //nolint:gosec // G204: fixed binary, IDs hanrel made
		t.Fatalf("docker run: %v: %s", err, out)
	}
	_, stopServe = startServe(t, dir)
	if left := things(t, marks); len(left) != 0 {
		t.Errorf("left after the start: %v", left)
	}
}

// deleted waits until the project at path is gone.
func (h harness) deleted(t *testing.T, path string) {
	t.Helper()
	for end := time.Now().Add(3 * time.Minute); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		req, _ := http.NewRequest("GET", h.api+path+"/services", nil)
		req.Header.Set("Authorization", "Bearer "+h.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return
		}
	}
	t.Fatalf("not deleted: %s", h.text(t, "/api/projects"))
}
