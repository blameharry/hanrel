//go:build integration

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// One preview that uses every feature at once: web, a private service with a
// disk, a worker, a static site, a cron job, Postgres with a seed, Redis and
// generated values. It goes through its first push, sleep, a wake, a second push
// and its teardown, which leaves nothing.
func TestEverythingInOnePreview(t *testing.T) {
	dir := t.TempDir()
	var d *deploy.Deployer
	h, stopServe := startServe(t, dir, func(x *deploy.Deployer) { d = x })
	t.Cleanup(func() { _ = stopServe() })
	src := repo(t, "all")
	server, err := os.ReadFile(filepath.Join("testdata", "db", "server.js")) // tells what it reaches with its env
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "server.js"), server, 0o600); err != nil { //nolint:gosec // G703: the test's own temp repo
		t.Fatal(err)
	}
	git(t, src, "add", "-A")
	git(t, src, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "server")
	git(t, src, "branch", "feat")
	head, err := exec.Command("git", "-C", src, "rev-parse", "feat").Output() //nolint:gosec // G204: fixed binary, test temp dir
	if err != nil {
		t.Fatal(err)
	}
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": src}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { removeDatabases(t, dir) }) // before the network goes
	t.Cleanup(func() { _ = stopServe() })

	ctx := context.Background()
	push := func() (previewID string) {
		t.Helper()
		deps, err := d.PreparePreview(ctx, p.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: strings.TrimSpace(string(head))})
		if err != nil {
			t.Fatal(err)
		}
		if len(deps) != 5 {
			t.Fatalf("%d services, want 5", len(deps))
		}
		for _, x := range deps {
			if dep, err := d.Execute(ctx, x); err != nil {
				t.Fatalf("%s: %v\n%s", x.ServiceID, err, h.text(t, "/api/deploys/"+dep.ID+"/logs?type=build"))
			}
		}
		return deps[0].PreviewID
	}
	hostOf := func(name string) string {
		t.Helper()
		l, err := deploy.PreviewLabel(name, "feat")
		if err != nil {
			t.Fatal(err)
		}
		return deploy.PreviewHost(l, "localtest")
	}
	see := func(when, want string) {
		t.Helper()
		if code, body := h.getHost(t, hostOf(project)); code != 200 || body != want {
			t.Fatalf("%s: %d %q, want %q", when, code, body, want)
		}
		if code, body := h.getHost(t, hostOf(project+"-docs")); code != 200 || !strings.Contains(body, "docs") {
			t.Fatalf("%s: docs: %d %q", when, code, body)
		}
	}
	id := push()
	see("fresh", "redis=1 postgres=true user=pd_")

	// The cron job runs in a preview since the file says so, and reaches the
	// private service by its name.
	own, err := d.Store.OwnPreviewServices(id)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(100 * time.Second); ; time.Sleep(time.Second) {
		var log string
		for _, x := range own {
			if x.Name != "digest" {
				continue
			}
			runs, err := d.Store.ListRuns(x.ID, "preview", -1)
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) > 0 && runs[0].Status == "succeeded" {
				log = h.text(t, "/api/runs/"+runs[0].ID+"/logs")
			}
		}
		if strings.Contains(log, "job got ") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the cron job never got an answer: %q", log)
		}
	}

	paused := func() string {
		return dockerOut(t, "ps", "--filter", "label=hanrel=1", "--filter", "name="+project, "--filter", "status=paused", "--format", "{{.Names}}")
	}
	d.SleepTick(ctx, time.Now().Add(6*time.Minute))
	if paused() == "" {
		t.Fatal("nothing sleeps, so a wake proves nothing")
	}
	see("woken", "redis=2 postgres=true user=pd_")
	if left := paused(); left != "" {
		t.Fatalf("still paused after a request: %s", left)
	}
	push()
	see("after the same commit again", "redis=3 postgres=true user=pd_")

	if err := d.TeardownPreview(ctx, id); err != nil {
		t.Fatal(err)
	}
	for what, args := range map[string][]string{
		"containers": {"ps", "-a", "--filter", "label=hanrel=1", "--filter", "name=" + project, "--format", "{{.Names}}"},
		"networks":   {"network", "ls", "--filter", "name=" + project + "_pv_", "--format", "{{.Name}}"},
		"volumes":    {"volume", "ls", "--filter", "name=" + id, "--format", "{{.Name}}"},
		"images":     {"images", "hanrel/" + project, "--format", "{{.Tag}}"},
	} {
		if left := dockerOut(t, args...); left != "" {
			t.Errorf("%s left: %s", what, left)
		}
	}
	if pds, err := d.Store.PreviewDatabases(""); err != nil || len(pds) != 0 {
		t.Errorf("databases left: %+v %v", pds, err)
	}
}
