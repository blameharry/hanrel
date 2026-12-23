//go:build integration

package e2e

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

// A web service reaches a private one by name through the egress policy, the
// private one has no public host or published port, and its disk outlives
// each deploy.
func TestServiceTypes(t *testing.T) {
	dir := t.TempDir()
	h, stopServe := startServe(t, dir)
	t.Cleanup(func() {
		if err := stopServe(); err != nil {
			t.Errorf("serve: %v", err)
		}
	})

	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": repo(t, "services")}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })
	base := "/api/projects/" + project + "/services"
	h.call(t, "PATCH", base+"/web", map[string]any{"dockerfile": "Dockerfile.web"}, nil)
	var api store.Service
	h.call(t, "POST", base, map[string]any{"name": "api", "type": "private", "config": map[string]any{
		"port": 4000, "healthPath": "/", "rootDir": "apps/api", "diskPath": "/data", "memoryMB": 256,
	}}, &api)
	deleted := false
	t.Cleanup(func() {
		if !deleted { // the test failed before its own delete: do not leave the volume
			h.call(t, "DELETE", base+"/api?deleteDisk=true", nil, nil)
		}
	})
	if api.Host != "" {
		t.Fatalf("private service has the host %q", api.Host)
	}

	h.deploy(t, base+"/api/deploys", map[string]any{})
	h.deploy(t, base+"/web/deploys", map[string]any{})
	expectVersion(t, h, "web got: starts=1")
	h.deploy(t, base+"/api/deploys", map[string]any{})
	expectVersion(t, h, "web got: starts=2")

	// A cron run reaches the private service too, and its output is kept.
	h.call(t, "POST", base, map[string]any{"name": "digest", "type": "cron", "config": map[string]any{
		"schedule": "0 0 1 1 *", "dockerfile": "Dockerfile.web",
		"command": []string{"node", "-e", "fetch('http://api:4000/').then(r => r.text()).then(b => { console.log('job got ' + b); process.exit(3); })"},
	}}, nil)
	h.deploy(t, base+"/digest/deploys", map[string]any{})
	var run store.Run
	h.call(t, "POST", base+"/digest/runs", nil, &run)
	for deadline := time.Now().Add(time.Minute); run.Status == store.RunRunning; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the cron run never ended")
		}
		h.call(t, "GET", "/api/runs/"+run.ID, nil, &run)
	}
	if log := h.text(t, "/api/runs/"+run.ID+"/logs"); run.ExitCode == nil || *run.ExitCode != 3 || !strings.Contains(log, "job got starts=2") {
		t.Fatalf("run = %+v, log %q", run, log)
	}

	if ports := dockerOut(t, "ps", "--filter", "label=hanrel.service="+api.ID, "--format", "{{.Ports}}"); strings.Contains(ports, "->") {
		t.Fatalf("the private service publishes %s", ports)
	}
	h.call(t, "DELETE", base+"/api?deleteDisk=true", nil, nil)
	deleted = true
	if left := dockerOut(t, "volume", "ls", "-q", "--filter", "name=hanrel-disk-"+api.ID); left != "" {
		t.Fatalf("disk left behind: %s", left)
	}
}

// One release applies the repo's hanrel.yaml and brings the whole project up.
func TestBlueprintRelease(t *testing.T) {
	dir := t.TempDir()
	h, out, stopServe := startServe(t, dir)
	t.Cleanup(func() {
		if err := stopServe(); err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	h.token = strings.Split(out.String(), "\n")[1]
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": repo(t, "services")}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })

	var res struct{ Deploys []store.Deploy }
	h.call(t, "POST", "/api/projects/"+project+"/releases", map[string]any{}, &res)
	if len(res.Deploys) != 2 {
		t.Fatalf("deploys = %+v", res.Deploys)
	}
	api := res.Deploys[1].ServiceID
	t.Cleanup(func() { // the volume can go only after the container that mounts it
		_ = stopServe()
		_ = exec.Command("docker", "rm", "-f", "hanrel-"+project+"-"+res.Deploys[1].ID).Run() //nolint:gosec // G204: fixed docker binary, no shell, a store generated ID
		_ = exec.Command("docker", "volume", "rm", "-f", "hanrel-disk-"+api).Run()            //nolint:gosec // G204: as above
	})
	for _, dep := range res.Deploys {
		for deadline := time.Now().Add(3 * time.Minute); dep.Status != "live"; time.Sleep(300 * time.Millisecond) {
			if h.call(t, "GET", "/api/deploys/"+dep.ID, nil, &dep); dep.Status == "failed" || time.Now().After(deadline) {
				t.Fatalf("deploy = %+v\n%s", dep, h.text(t, "/api/deploys/"+dep.ID+"/logs?type=build"))
			}
		}
	}
	expectVersion(t, h, "web got: starts=1")
}

func dockerOut(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).Output() //nolint:gosec // G204: fixed docker binary, no shell, test literals plus store generated IDs
	if err != nil {
		t.Fatalf("docker %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}
