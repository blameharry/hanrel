//go:build integration && bench

// Warm deploy benchmark: the spec's speed headline. A typical small Next.js
// product site (testdata/next-bench) is deployed once cold, then a one line
// source change with unchanged dependencies is deployed warm; the warm time
// runs from the deploy POST to the first proxy response with the new marker
// and must stay under HANREL_BENCH_BUDGET (default 20s). Both deploys log a
// breakdown so a miss shows where the time went.
package e2e

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// phases are offsets from the deploy POST, observed by polling every 50ms,
// except started, the container's start time as the daemon recorded it.
type phases struct {
	detected, built, started, live, served time.Duration
}

func (p phases) String() string {
	r := func(d time.Duration) string { return d.Round(10 * time.Millisecond).String() }
	return "clone+detect=" + r(p.detected) + " build=" + r(p.built-p.detected) +
		" container start=" + r(p.started-p.built) + " health check=" + r(p.live-p.started) +
		" route switch=" + r(p.served-p.live) + " total=" + r(p.served)
}

// buildStepRe matches BuildKit plain progress lines worth keeping: step
// titles and their DONE or CACHED results.
var buildStepRe = regexp.MustCompile(`^#\d+ (\[|DONE|CACHED)`)

// timedDeploy POSTs a deploy and polls its record, its build log and the
// proxy until GET / contains want.
func timedDeploy(t *testing.T, h harness, dataDir, want string) phases {
	t.Helper()
	var dep store.Deploy
	start := time.Now()
	if code := h.call(t, "POST", "/api/projects/"+project+"/deploys", map[string]string{}, &dep); code != http.StatusAccepted {
		t.Fatalf("deploy POST: %d", code)
	}
	var p phases
	logPath := deploy.BuildLogPath(dataDir, dep.ID)
	deadline := start.Add(15 * time.Minute) // cold: base image pull, npm ci, next build
	for time.Now().Before(deadline) {
		now := time.Since(start)
		if p.detected == 0 {
			if b, _ := os.ReadFile(logPath); strings.Contains(string(b), "hanrel: detected") { //nolint:gosec // G304: serve's own log path for a store generated ID
				// The bench times hanrel's Next.js template, not some other path.
				if !strings.Contains(string(b), "hanrel: detected next") {
					t.Fatalf("deploy %s did not take the Next.js template:\n%s", dep.ID, b)
				}
				p.detected = now
			}
		}
		h.call(t, "GET", "/api/deploys/"+dep.ID, nil, &dep)
		if p.built == 0 && dep.Status != "building" {
			p.built = now
		}
		if p.live == 0 && dep.Status == "live" {
			p.live = now
		}
		if dep.Status == "failed" {
			t.Fatalf("deploy %s failed: %s\nbuild log:\n%s", dep.ID, dep.Error, h.text(t, "/api/deploys/"+dep.ID+"/logs?type=build"))
		}
		if _, body, err := h.get(); err == nil && strings.Contains(body, want) {
			p.served = time.Since(start)
			p.started = containerStarted(t, dep.ID).Sub(start)
			// The route is set just before the deploy is recorded live, so
			// the marker can be served before a poll sees "live". A phase
			// not seen yet gets the time of the one after it.
			for _, d := range []*time.Duration{&p.live, &p.built, &p.detected} {
				if *d == 0 || *d > p.served {
					*d = p.served
				}
			}
			var steps []string
			log, _ := os.ReadFile(logPath) //nolint:gosec // G304: serve's own log path for a store generated ID
			for l := range strings.Lines(string(log)) {
				if buildStepRe.MatchString(l) {
					steps = append(steps, strings.TrimRight(l, "\n"))
				}
			}
			t.Logf("deploy %s build steps:\n%s", dep.ID, strings.Join(steps, "\n"))
			return p
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("deploy %s still %s, %q not served", dep.ID, dep.Status, want)
	return p
}

// containerStarted is the daemon's State.StartedAt of the deploy's
// container: the API does not expose container IDs.
func containerStarted(t *testing.T, deployID string) time.Time {
	t.Helper()
	id, err := exec.Command("docker", "ps", "-q", "--filter", "label=hanrel=1", "--filter", "label=hanrel.deploy="+deployID).Output() //nolint:gosec // G204: fixed docker binary, no shell, store generated deploy ID
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	out, err := exec.Command("docker", "inspect", "-f", "{{.State.StartedAt}}", strings.TrimSpace(string(id))).Output() //nolint:gosec // G204: fixed docker binary, no shell, an ID docker printed
	if err != nil {
		t.Fatalf("docker inspect: %v", err)
	}
	at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestWarmNextDeploy(t *testing.T) {
	budget := 20 * time.Second
	if s := os.Getenv("HANREL_BENCH_BUDGET"); s != "" {
		var err error
		if budget, err = time.ParseDuration(s); err != nil {
			t.Fatalf("HANREL_BENCH_BUDGET: %v", err)
		}
	}
	dir := t.TempDir()
	h, out, stopServe := startServe(t, dir)
	t.Cleanup(func() {
		if err := stopServe(); err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	lines := strings.Split(out.String(), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "Admin token") {
		t.Fatalf("serve printed no bootstrap token: %q", out.String())
	}
	h.token = lines[1]

	src := repo(t, "next-bench")
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": src, "port": 3000}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })

	cold := timedDeploy(t, h, dir, "marker=cold")
	t.Logf("cold: %v", cold)

	h.setEnv(t, "NEXT_PUBLIC_MARKER", "1")
	page := filepath.Join(src, "app", "page.tsx")
	b, err := os.ReadFile(page) //nolint:gosec // G304: the test's own TempDir checkout
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(page, []byte(strings.Replace(string(b), "marker=cold", "marker=warm", 1)), 0o600); err != nil { //nolint:gosec // G703: the test's own TempDir checkout
		t.Fatal(err)
	}
	git(t, src, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-am", "warm marker")

	warm := timedDeploy(t, h, dir, "marker=warm")
	t.Logf("warm: %v", warm)
	if _, body, _ := h.get(); !strings.Contains(body, "env=<!-- -->1") && !strings.Contains(body, "env=1") {
		t.Errorf("NEXT_PUBLIC_MARKER=1 did not reach the build: %q", body)
	}
	t.Logf("cold=%v warm=%v budget=%v", cold.served.Round(10*time.Millisecond), warm.served.Round(10*time.Millisecond), budget)
	if warm.served > budget {
		t.Fatalf("warm deploy took %v, over the %v budget (%v)", warm.served, budget, warm)
	}
}
