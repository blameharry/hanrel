//go:build integration && bench

// Warm deploy benchmarks: the spec's speed headline. A typical small Next.js
// product site (testdata/next-bench) is deployed once cold, then a one line
// source change with unchanged dependencies is deployed warm, both through
// the per-team (production) or per-project (preview) BuildKit container and
// --load. TestWarmNextDeploy times production from the deploy POST,
// TestWarmPreviewDeploy a branch preview from the signed push webhook; both
// stop at the first proxy response with the new marker and must stay under
// HANREL_BENCH_BUDGET (default 20s). Every deploy logs a breakdown so a miss
// shows where the time went.
package e2e

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/github/githubtest"
	"github.com/blameharry/hanrel/internal/serve"
	"github.com/blameharry/hanrel/internal/store"
)

// phases are offsets from the deploy POST, observed by polling every 50ms,
// except started, the container's start time as the daemon recorded it,
// and load, the part of build BuildKit spent handing the image to Docker.
type phases struct {
	detected, built, started, live, served, load time.Duration
}

func (p phases) String() string {
	r := func(d time.Duration) string { return d.Round(10 * time.Millisecond).String() }
	return "clone+detect=" + r(p.detected) + " build=" + r(p.built-p.detected) + " (load=" + r(p.load) + ")" +
		" container start=" + r(p.started-p.built) + " health check=" + r(p.live-p.started) +
		" route switch=" + r(p.served-p.live) + " total=" + r(p.served)
}

// buildStepRe matches BuildKit plain progress lines worth keeping: step
// titles, the --load steps and their DONE or CACHED results.
var buildStepRe = regexp.MustCompile(`^#\d+ (\[|DONE|CACHED|exporting to (?:docker|oci) image format|importing to docker)`)

// loadStepRe matches the titles of the steps --load adds on a BuildKit
// container builder: export the image as a docker or OCI tarball and stream
// it into Docker ("sending tarball"), then the import step, which BuildKit
// reports as about 0s because the import ran during the send.
var loadStepRe = regexp.MustCompile(`^#(\d+) (exporting to (?:docker|oci) image format|importing to docker)$`)

// doneRe matches a step's DONE line and its duration in seconds.
var doneRe = regexp.MustCompile(`^#(\d+) DONE ([0-9.]+)s$`)

// loadTime sums the DONE durations of the --load steps in a build log.
// ponytail: the export step includes layer export, which a registry push
// would pay too, so this is an upper bound on what a loopback registry saves.
func loadTime(log string) time.Duration {
	steps := map[string]bool{}
	var d time.Duration
	for l := range strings.Lines(log) {
		l = strings.TrimRight(l, "\n")
		if m := loadStepRe.FindStringSubmatch(l); m != nil {
			steps[m[1]] = true
		} else if m := doneRe.FindStringSubmatch(l); m != nil && steps[m[1]] {
			s, _ := strconv.ParseFloat(m[2], 64)
			d += time.Duration(s * float64(time.Second))
		}
	}
	return d
}

// TestLoadTime pins loadTime to the log format the team builder prints.
func TestLoadTime(t *testing.T) {
	log := "#18 [run 5/5] COPY x ./x\n#18 DONE 0.4s\n\n#19 exporting to oci image format\n#19 exporting layers 0.6s done\n" +
		"#19 sending tarball 0.6s done\n#19 DONE 1.2s\n\n#20 importing to docker\n#20 DONE 0.1s\n"
	if got := loadTime(log); got != 1300*time.Millisecond {
		t.Fatalf("loadTime = %v, want 1.3s", got)
	}
}

func benchBudget(t *testing.T) time.Duration {
	t.Helper()
	budget := 20 * time.Second
	if s := os.Getenv("HANREL_BENCH_BUDGET"); s != "" {
		var err error
		if budget, err = time.ParseDuration(s); err != nil {
			t.Fatalf("HANREL_BENCH_BUDGET: %v", err)
		}
	}
	return budget
}

// timedDeploy POSTs a production deploy and times it until GET / on the
// production host contains want. The build must run in the team's builder.
func timedDeploy(t *testing.T, h harness, dataDir, want string) phases {
	t.Helper()
	var dep store.Deploy
	start := time.Now()
	if code := h.call(t, "POST", "/api/projects/"+project+"/deploys", map[string]string{}, &dep); code != http.StatusAccepted {
		t.Fatalf("deploy POST: %d", code)
	}
	return timeDeploy(t, h, dataDir, start, dep.ID, teamBuilder, func() bool {
		_, body, err := h.get()
		return err == nil && strings.Contains(body, want)
	})
}

// timeDeploy polls deploy id's record, its build log and served (true once
// the proxy answers with the new version) and returns the phases as offsets
// from start. The build log must name builder as its build container.
func timeDeploy(t *testing.T, h harness, dataDir string, start time.Time, id, builder string, served func() bool) phases {
	t.Helper()
	dep := store.Deploy{ID: id}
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
		if served() {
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
			p.load = loadTime(string(log))
			if !strings.Contains(string(log), "hanrel: build container "+builder+"\n") {
				t.Errorf("deploy %s did not build in %s", dep.ID, builder)
			}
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
	t.Fatalf("deploy %s still %s, new version not served", dep.ID, dep.Status)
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
	budget := benchBudget(t)
	dir := t.TempDir()
	var d *deploy.Deployer
	h, stopServe := startServe(t, dir, func(x *deploy.Deployer) { d = x })
	t.Cleanup(func() {
		if err := stopServe(); err != nil {
			t.Errorf("serve: %v", err)
		}
	})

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
	if warm.load == 0 {
		t.Errorf("warm deploy logged no --load steps")
	}
	if _, body, _ := h.get(); !strings.Contains(body, "env=<!-- -->1") && !strings.Contains(body, "env=1") {
		t.Errorf("NEXT_PUBLIC_MARKER=1 did not reach the build: %q", body)
	}
	t.Logf("cold=%v warm=%v load=%v budget=%v", cold.served.Round(10*time.Millisecond), warm.served.Round(10*time.Millisecond), warm.load.Round(10*time.Millisecond), budget)
	if warm.served > budget {
		t.Fatalf("warm deploy took %v, over the %v budget (%v)", warm.served, budget, warm)
	}
	timeRollbacks(t, h)

	// The design's wake target for a stopped Next.js app is 1 to 2 s.
	h.call(t, "PATCH", "/api/projects/"+project+"/services/web", map[string]any{"sleep": "on"}, nil)
	h.deploy(t, "/api/projects/"+project+"/deploys", map[string]any{})
	wake := func(tier string) time.Duration {
		start := time.Now()
		if code, _, err := h.get(); err != nil || code != http.StatusOK {
			t.Fatalf("wake from %s: %d %v", tier, code, err)
		}
		took := time.Since(start)
		t.Logf("wake time, Next.js, %s: %v", tier, took.Round(time.Millisecond))
		return took
	}
	for range 3 {
		d.SleepTick(context.Background(), time.Now().Add(6*time.Minute))
		wake("paused")
		d.SleepTick(context.Background(), time.Now().Add(6*time.Minute))
		d.SleepTick(context.Background(), time.Now().Add(time.Hour))
		if took := wake("stopped"); took > 5*time.Second { // runners are slower than the reference box
			t.Errorf("a stopped Next.js app took %v to wake", took)
		}
	}
}

// timeRollbacks goes back to the cold deploy, forward and back again, each time
// from the request until the other version is served. The design allows 2 s: no
// build, only a start, a health check and the route.
func timeRollbacks(t *testing.T, h harness) {
	t.Helper()
	const target = 2 * time.Second
	var deps []store.Deploy // newest first: warm, cold
	h.call(t, "GET", "/api/projects/"+project+"/deploys", nil, &deps)
	if len(deps) != 2 {
		t.Fatalf("%d deploys, want 2", len(deps))
	}
	var took []time.Duration
	for i := range 3 {
		to, want := deps[1-i%2], []string{"marker=cold", "marker=warm"}[i%2]
		start := time.Now()
		h.call(t, "POST", "/api/deploys/"+to.ID+"/rollback", nil, nil)
		for {
			if _, body, err := h.get(); err == nil && strings.Contains(body, want) {
				break
			}
			if time.Since(start) > time.Minute {
				t.Fatalf("rollback to %s: %s not served after a minute", to.ID, want)
			}
			time.Sleep(10 * time.Millisecond)
		}
		took = append(took, time.Since(start))
	}
	slices.Sort(took)
	t.Logf("rollback: median %v (%v to %v)", took[1].Round(time.Millisecond), took[0].Round(time.Millisecond), took[2].Round(time.Millisecond))
	if took[1] > target {
		t.Errorf("a rollback took %v, the design allows %v", took[1], target)
	}
}

// TestWarmPreviewDeploy is the preview side of the target: branch bench of
// the bench fixture, linked through the fake GitHub, is pushed once cold,
// then a one line change to app/page.tsx is pushed warm, timed from the
// signed push webhook until the branch host serves the new marker.
func TestWarmPreviewDeploy(t *testing.T) {
	budget := benchBudget(t)
	gh := githubtest.New(t)
	r := gh.AddRepo("acme", project, 42, 7)
	src := repo(t, "next-bench")
	git(t, src, "checkout", "-q", "-b", "bench")
	bare := filepath.Join(t.TempDir(), project+".git")
	git(t, "", "clone", "-q", "--bare", src, bare)
	gh.ServeGit(r, bare)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gh.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	var d *deploy.Deployer
	h, stopServe := startServeOpts(t, dir, func(o *serve.Options) {
		o.GitHubAPI, o.GitCAFile = gh.Client(), ca
	}, func(x *deploy.Deployer) { d = x })
	t.Cleanup(func() {
		if err := stopServe(); err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	h.call(t, "POST", "/api/github/app", map[string]string{"code": "e2e-code"}, nil)
	// The link route wants a github.com URL, so the test links in the store.
	p, err := d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: project, RepoURL: gh.URL + "/acme/" + project + ".git", Branch: "main", Port: 3000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })
	if _, err := d.Store.LinkRepo(store.DefaultTeam, p.ID, r, true); err != nil {
		t.Fatal(err)
	}
	label, err := deploy.PreviewLabel(project, "bench")
	if err != nil {
		t.Fatal(err)
	}
	branchHost := deploy.PreviewHost(label, "localtest")

	// push sends the push webhook for head of branch bench and times its
	// preview deploy until the branch host serves want.
	push := func(delivery, want string) phases {
		head, err := exec.Command("git", "-C", src, "rev-parse", "HEAD").Output() //nolint:gosec // G204: fixed binary, test temp dir
		if err != nil {
			t.Fatal(err)
		}
		sha := strings.TrimSpace(string(head))
		git(t, src, "push", "-q", bare, "bench")
		gh.SetBranch(r, "bench", sha)
		start := time.Now()
		sendHook(t, h, gh, "push", delivery, map[string]any{
			"ref": "refs/heads/bench", "after": sha,
			"installation": map[string]any{"id": 7},
			"repository":   map[string]any{"id": 42, "full_name": "acme/" + project},
			"sender":       map[string]any{"login": "dev"},
		})
		var id string
		for deadline := time.Now().Add(time.Minute); id == ""; time.Sleep(50 * time.Millisecond) {
			ds, err := d.Store.ListDeploys(p.ID, "", -1)
			if err != nil {
				t.Fatal(err)
			}
			for _, x := range ds {
				if x.Commit == sha && x.PreviewID != "" {
					id = x.ID
				}
			}
			if id == "" && time.Now().After(deadline) {
				t.Fatalf("no preview deploy for %s", sha)
			}
		}
		return timeDeploy(t, h, dir, start, id, "hanrel-bkp-"+p.ID, func() bool {
			req, _ := http.NewRequest("GET", h.proxy+"/", nil)
			req.Host = branchHost
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return false
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			return strings.Contains(string(b), want)
		})
	}

	cold := push("0b5c2f9e-1111-4222-8333-000000000001", "marker=cold")
	t.Logf("cold: %v", cold)

	page := filepath.Join(src, "app", "page.tsx")
	b, err := os.ReadFile(page) //nolint:gosec // G304: the test's own TempDir checkout
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(page, []byte(strings.Replace(string(b), "marker=cold", "marker=warm", 1)), 0o600); err != nil { //nolint:gosec // G703: the test's own TempDir checkout
		t.Fatal(err)
	}
	git(t, src, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-am", "warm marker")

	warm := push("0b5c2f9e-1111-4222-8333-000000000002", "marker=warm")
	t.Logf("warm: %v", warm)
	if warm.load == 0 {
		t.Errorf("warm preview deploy logged no --load steps")
	}
	t.Logf("cold=%v warm=%v load=%v budget=%v", cold.served.Round(10*time.Millisecond), warm.served.Round(10*time.Millisecond), warm.load.Round(10*time.Millisecond), budget)
	if warm.served > budget {
		t.Fatalf("warm preview deploy took %v, over the %v budget (%v)", warm.served, budget, warm)
	}
}
