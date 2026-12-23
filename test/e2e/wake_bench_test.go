//go:build integration && bench

package e2e

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// TestWakeTimes measures what the design promises about sleep: resuming from
// paused and starting a small Node service or a function in under 1 s, and a
// Next.js app in 1 to 2 s. A sample is one request through the proxy, from
// sending it to the end of the answer; awake is the same request again.
func TestWakeTimes(t *testing.T) {
	const samples = 10
	for _, tc := range []struct {
		name, path string
		repo       func(t *testing.T) string
		limit      time.Duration // for the median start from stopped
	}{
		{"small Node app", "/", func(t *testing.T) string { return repo(t, "app") }, time.Second},
		{"function", "/api/hello", functionRepo, time.Second},
		{"Next.js app", "/", func(t *testing.T) string { return repo(t, "next-bench") }, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var d *deploy.Deployer
			h, stopServe := startServe(t, dir, func(x *deploy.Deployer) { d = x })
			t.Cleanup(func() { _ = stopServe() })
			var p store.Project
			h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": tc.repo(t)}, &p)
			t.Cleanup(func() { cleanup(t, dir, p.ID) })
			t.Cleanup(func() { _ = stopServe() })
			h.call(t, "PATCH", "/api/projects/"+project+"/services/web", map[string]any{"sleep": "on"}, nil)
			h.deploy(t, "/api/projects/"+project+"/deploys", map[string]any{})

			state := func() string {
				return dockerOut(t, "ps", "-a", "--filter", "label=hanrel.service", "--filter", "network=hanrel-"+project, "--format", "{{.State}}")
			}
			get := func() time.Duration {
				t.Helper()
				req, _ := http.NewRequest(http.MethodGet, h.proxy+tc.path, nil)
				req.Host = project + ".localtest"
				start := time.Now()
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				if _, err := io.Copy(io.Discard, resp.Body); err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("%s: %d", tc.path, resp.StatusCode)
				}
				return time.Since(start)
			}
			var paused, stopped, awake []time.Duration
			for range samples {
				d.SleepTick(context.Background(), time.Now().Add(6*time.Minute))
				if s := state(); s != "paused" {
					t.Fatalf("state %q, want paused", s)
				}
				paused = append(paused, get())
				awake = append(awake, get())
				d.SleepTick(context.Background(), time.Now().Add(6*time.Minute))
				d.SleepTick(context.Background(), time.Now().Add(time.Hour))
				if s := state(); s != "exited" {
					t.Fatalf("state %q, want exited", s)
				}
				stopped = append(stopped, get())
			}
			for _, m := range []struct {
				what string
				d    []time.Duration
			}{{"from paused", paused}, {"from stopped", stopped}, {"awake", awake}} {
				slices.Sort(m.d)
				t.Logf("wake time, %s, %s: median %v, min %v, max %v (%d samples)", tc.name, m.what,
					m.d[samples/2].Round(100*time.Microsecond), m.d[0].Round(100*time.Microsecond), m.d[samples-1].Round(100*time.Microsecond), samples)
			}
			if stopped[samples/2] > tc.limit || paused[samples/2] > time.Second {
				t.Errorf("over the design's target: %v from stopped (limit %v), %v from paused (limit 1s)", stopped[samples/2], tc.limit, paused[samples/2])
			}
		})
	}
}

// functionRepo is a repo with one TypeScript function and nothing else.
func functionRepo(t *testing.T) string {
	t.Helper()
	dir := repo(t, "app")
	git(t, dir, "rm", "-q", "-r", ".")
	if err := os.MkdirAll(filepath.Join(dir, "api"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "api", "hello.ts"), []byte("export const GET = (request: Request) => Response.json({ path: new URL(request.url).pathname });\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "function")
	return dir
}
