//go:build integration

package e2e

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// A web service and the private service it calls sleep in both tiers and wake
// on a request, together, also across a restart of hanrel. The private one
// counts its starts, so the body says whether it was resumed or started.
func TestSleep(t *testing.T) {
	dir := t.TempDir()
	var d *deploy.Deployer
	keep := func(x *deploy.Deployer) { d = x }
	h, stopServe := startServe(t, dir, keep)
	t.Cleanup(func() { _ = stopServe() })

	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": repo(t, "services")}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })
	base := "/api/projects/" + project + "/services"
	h.call(t, "PATCH", base+"/web", map[string]any{"dockerfile": "Dockerfile.web", "sleep": "on"}, nil)
	var api store.Service
	h.call(t, "POST", base, map[string]any{"name": "api", "type": "private", "config": map[string]any{
		"port": 4000, "rootDir": "apps/api", "diskPath": "/data", "sleep": "on",
	}}, &api)
	t.Cleanup(func() { _ = exec.Command("docker", "volume", "rm", "-f", "hanrel-disk-"+api.ID).Run() }) //nolint:gosec // G204: fixed docker binary, no shell, store generated ID
	h.deploy(t, base+"/api/deploys", map[string]any{})
	web := h.deploy(t, base+"/web/deploys", map[string]any{})
	expectVersion(t, h, "web got: starts=1")

	states := func() string {
		return strings.Join(strings.Fields(dockerOut(t, "ps", "-a", "--filter", "label=hanrel.service", "--filter", "network=hanrel-"+project, "--format", "{{.State}}")), " ")
	}
	idle := func(after time.Duration, want string) {
		t.Helper()
		d.SleepTick(context.Background(), time.Now().Add(after))
		if got := states(); got != want+" "+want {
			t.Fatalf("containers are %q, want both %s", got, want)
		}
	}
	wake := func(what, want string) {
		t.Helper()
		start := time.Now()
		code, body, err := h.get()
		took := time.Since(start)
		if err != nil || code != 200 || body != want {
			t.Fatalf("%s: %d %q %v, want %q", what, code, body, err, want)
		}
		t.Logf("wake time, %s: %v", what, took.Round(time.Millisecond))
	}

	idle(6*time.Minute, "paused")
	wake("web and private service, paused", "web got: starts=1")
	idle(6*time.Minute, "paused")
	idle(time.Hour, "exited")
	wake("web and private service, stopped", "web got: starts=2")

	for _, tier := range []string{"paused", "exited"} {
		idle(6*time.Minute, "paused")
		if tier == "exited" {
			idle(time.Hour, tier)
		}
		if err := stopServe(); err != nil {
			t.Fatal(err)
		}
		tok := h.token
		h, stopServe = startServe(t, dir, keep)
		h.token = tok
		if got := states(); got != tier+" "+tier {
			t.Fatalf("after a restart containers are %q, want both %s", got, tier)
		}
		want := "web got: starts=2"
		if tier == "exited" {
			want = "web got: starts=3"
		}
		wake(tier+", hanrel restarted", want)
	}

	// Its log outlives the stop, and the same container runs again.
	if ids := dockerOut(t, "ps", "-aq", "--filter", "label=hanrel.deploy="+web.ID); len(strings.Fields(ids)) != 1 {
		t.Fatalf("web containers: %q", ids)
	}

	// A single small Node service: the design's target for a stopped one.
	h.call(t, "DELETE", base+"/api?deleteDisk=true", nil, nil)
	d.SleepTick(context.Background(), time.Now().Add(6*time.Minute))
	d.SleepTick(context.Background(), time.Now().Add(time.Hour))
	if got := states(); got != "exited" {
		t.Fatalf("web alone is %q", got)
	}
	start := time.Now()
	code, body, err := h.get() // its API is gone, so it answers 404 itself
	if took := time.Since(start); err != nil || code != 404 || !strings.HasPrefix(body, "no api") || took > 5*time.Second {
		t.Fatalf("web alone, stopped: %d %q %v after %v", code, body, err, took)
	} else {
		t.Logf("wake time, one small Node service, stopped: %v", took.Round(time.Millisecond))
	}
}
