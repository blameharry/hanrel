//go:build integration

// Package e2e runs the real hanrel serve path (serve.Run, in process, on
// pre-opened loopback listeners) against a real Docker daemon: create a
// project, deploy, redeploy with no failed requests, read redacted logs, roll
// back, then restart serve on the same data dir and check the app is routed
// again at the rolled back version.
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime/runtimetest"
	"github.com/blameharry/hanrel/internal/serve"
	"github.com/blameharry/hanrel/internal/store"
)

const secret = "topsecretvalue"

// Every Docker name a run makes holds runID, so two runs on one machine never
// take or clean up each other's containers, networks, images and volumes.
var (
	runID   = strings.ToLower(rand.Text()[:8])
	project = "app" + runID
	host    = project + ".localtest"
	// teamBuilder is the default team's build container (see ownBuilder).
	teamBuilder = "hanrel-bk-" + ownTeam
	ownTeam     = store.DefaultTeam + "_" + runID
)

// ownBuilder gives the run a team builder of its own: the default team has the
// same ID in every database, and so the same builder on one machine.
type ownBuilder struct{ deploy.Builder }

func (b ownBuilder) Build(ctx context.Context, r build.Request) (build.Result, error) {
	if r.Scope.Kind == build.ScopeTeam && r.Scope.ID == store.DefaultTeam {
		r.Scope.ID = ownTeam
	}
	return b.Builder.Build(ctx, r)
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...) //nolint:gosec // G204: fixed binary, no shell, args are test literals
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// repo commits testdata/<name> to a fresh local git repo on branch main.
func repo(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("testdata", name))); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "add", ".")
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "app")
	return dir
}

type harness struct {
	api, proxy string
	token      string
}

func (h harness) call(t *testing.T, method, path string, in, out any) int {
	t.Helper()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.api+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		t.Fatalf("%s %s: %s %s", method, path, resp.Status, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
	return resp.StatusCode
}

func (h harness) text(t *testing.T, path string) string {
	t.Helper()
	req, _ := http.NewRequest("GET", h.api+path, nil)
	req.Header.Set("Authorization", "Bearer "+h.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// get asks the proxy for the app and returns the status and body.
func (h harness) get() (int, string, error) {
	req, _ := http.NewRequest("GET", h.proxy+"/", nil)
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

func (h harness) deploy(t *testing.T, path string, in any) store.Deploy {
	t.Helper()
	var dep store.Deploy
	if code := h.call(t, "POST", path, in, &dep); code != http.StatusAccepted {
		t.Fatalf("POST %s: %d", path, code)
	}
	deadline := time.Now().Add(5 * time.Minute) // the first build pulls node:24-alpine
	for time.Now().Before(deadline) {
		h.call(t, "GET", "/api/deploys/"+dep.ID, nil, &dep)
		switch dep.Status {
		case "live":
			return dep
		case "failed":
			t.Fatalf("deploy %s failed: %s\nbuild log:\n%s", dep.ID, dep.Error, h.text(t, "/api/deploys/"+dep.ID+"/logs?type=build"))
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("deploy %s still %s", dep.ID, dep.Status)
	return dep
}

// settle polls a deploy until it leaves building and starting.
func (h harness) settle(t *testing.T, dep store.Deploy) store.Deploy {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		h.call(t, "GET", "/api/deploys/"+dep.ID, nil, &dep)
		if dep.Status != "building" && dep.Status != "starting" {
			return dep
		}
	}
	t.Fatalf("deploy %s still %s", dep.ID, dep.Status)
	return dep
}

func (h harness) setEnv(t *testing.T, k, v string) {
	t.Helper()
	h.call(t, "PUT", "/api/projects/"+project+"/env/"+k, map[string]string{"value": v}, nil)
}

func expectVersion(t *testing.T, h harness, want string) {
	t.Helper()
	code, body, err := h.get()
	if err != nil || code != 200 || body != want {
		t.Fatalf("app = %d %q %v, want %q", code, body, err, want)
	}
}

// backSoon waits until host is served after a restart of serve, which is up
// before its apps are, and returns what it says. A healthy app whose container
// went on running needs a moment only: more than a few seconds is a fault.
func (h harness) backSoon(t *testing.T, host string) string {
	t.Helper()
	const limit = 5 * time.Second
	begun := time.Now()
	for {
		code, body := h.getHost(t, host)
		if code == http.StatusOK {
			t.Logf("%s is served %v after the API was up", host, time.Since(begun).Round(time.Millisecond))
			return body
		}
		if code != http.StatusServiceUnavailable || time.Since(begun) > limit {
			t.Fatalf("%s answers %d %q %v after a restart", host, code, body, time.Since(begun).Round(time.Millisecond))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// cleanup removes every container, image and network this test created.
// They carry the label hanrel=1; only the ones of this test's deploys go.
// It runs after serve has stopped and reads the deploys from its store.
//
//nolint:gosec // G204: fixed docker binary, no shell; args are store generated deploy IDs and IDs docker printed
func cleanup(t *testing.T, dir, projectID string) {
	st, err := store.Open(filepath.Join(dir, "hanrel.db"))
	if err != nil {
		t.Errorf("cleanup: %v", err)
		return
	}
	defer func() { _ = st.Close() }()
	ds, err := st.ListDeploys(projectID, "", -1)
	if err != nil {
		t.Errorf("cleanup: %v", err)
	}
	for _, d := range ds {
		out, _ := exec.Command("docker", "ps", "-aq", "--filter", "label=hanrel=1", "--filter", "label=hanrel.deploy="+d.ID).Output()
		for id := range strings.FieldsSeq(string(out)) {
			_ = exec.Command("docker", "rm", "-f", "-v", id).Run()
		}
		_ = exec.Command("docker", "rmi", "-f", "hanrel/"+project+":"+d.ID).Run()
	}
	_ = exec.Command("docker", "network", "rm", "hanrel-"+project).Run()
	pvs, _ := exec.Command("docker", "network", "ls", "-q", "--filter", "label=hanrel=1", "--filter", "name=hanrel-"+project+"_pv_").Output()
	for id := range strings.FieldsSeq(string(pvs)) {
		_ = exec.Command("docker", "network", "rm", id).Run()
	}
	_ = exec.Command("docker", "rm", "-f", "hanrel-bkp-"+projectID).Run()
	_ = exec.Command("docker", "volume", "rm", "-f", "hanrel-bkp-"+projectID+"-state").Run()
	_ = exec.Command("docker", "rm", "-f", teamBuilder).Run()
	_ = exec.Command("docker", "volume", "rm", "-f", teamBuilder+"-state").Run()
	if out, _ := exec.Command("docker", "ps", "-aq", "--filter", "label=hanrel=1", "--filter", "network=hanrel-"+project).Output(); len(bytes.TrimSpace(out)) != 0 {
		t.Errorf("containers left behind: %s", out)
	}
}

// startServe runs serve.Run on dir with fresh loopback listeners, with the
// --allow-rootful semantics (CI and Docker Desktop are rootful) and local
// repo builds, and waits until the API answers. stop shuts it down and
// returns Run's error; h holds an admin token on the first start of dir. onDeployer, if given, receives serve's deployer.
func startServe(t *testing.T, dir string, onDeployer ...func(*deploy.Deployer)) (h harness, stop func() error) {
	t.Helper()
	return startServeOpts(t, dir, nil, onDeployer...)
}

// startServeOpts is startServe with opts (if not nil) applied to the Options.
func startServeOpts(t *testing.T, dir string, opts func(*serve.Options), onDeployer ...func(*deploy.Deployer)) (h harness, stop func() error) {
	t.Helper()
	runtimetest.SkipIfBuildersBlocked(t) // every serve test builds, in a builder
	listen := func() net.Listener {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	httpLn, apiLn := listen(), listen()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var served *deploy.Deployer
	o := serve.Options{
		DataDir: dir, BaseDomain: "localtest",
		AllowRootful: true, // what `hanrel serve --allow-rootful` sets
		AllowLocal:   true, // test only: build from a local repo path
		HTTPListener: httpLn, APIListener: apiLn,
		Deployer: func(d *deploy.Deployer) {
			served = d
			for _, f := range onDeployer {
				f(d)
			}
		},
	}
	if opts != nil {
		opts(&o)
	}
	go func() { done <- serve.Run(ctx, o) }()
	stopped := false
	stop = func() error {
		if stopped {
			return nil
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(60 * time.Second):
			return errors.New("serve did not stop")
		}
	}
	h = harness{api: "http://" + apiLn.Addr().String(), proxy: "http://" + httpLn.Addr().String()}
	deadline := time.Now().Add(3 * time.Minute) // Restore waits for health checks
	for {
		select {
		case err := <-done:
			t.Fatalf("serve exited: %v", err)
		default:
		}
		if resp, err := http.Get(h.api + "/api/projects"); err == nil {
			_ = resp.Body.Close()
			// A restart on the same dir keeps the token of the first start.
			if h.token, _, err = serve.BootstrapToken(dir, false); err != nil && !errors.Is(err, serve.ErrTokenExists) {
				_ = stop()
				t.Fatal(err)
			}
			// Only now: the API looks into the real builder when it starts.
			// Nothing builds before the caller asks for it.
			served.Builder = ownBuilder{served.Builder}
			return h, stop
		}
		if time.Now().After(deadline) {
			_ = stop()
			t.Fatal("API not up")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestEndToEnd(t *testing.T) {
	dir := t.TempDir()
	h, stopServe := startServe(t, dir)
	t.Cleanup(func() {
		if err := stopServe(); err != nil {
			t.Errorf("serve: %v", err)
		}
	})

	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": repo(t, "app"), "port": 3000}, &p)
	// Cleanups run last in, first out: serve stops before this one runs.
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })
	h.setEnv(t, "VERSION", "1")
	h.setEnv(t, "ECHO_SECRET", secret)

	d1 := h.deploy(t, "/api/projects/"+project+"/deploys", map[string]string{})
	expectVersion(t, h, "version=1")
	if bl := h.text(t, "/api/deploys/"+d1.ID+"/logs?type=build"); !strings.Contains(bl, "hanrel: build container "+teamBuilder+"\n") {
		t.Fatalf("build did not run in the team builder %s:\n%s", teamBuilder, bl)
	}

	var logs string
	for range 20 { // the log line may lag the health check slightly
		if logs = h.text(t, "/api/deploys/"+d1.ID+"/logs"); strings.Contains(logs, "secret=[redacted]") {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !strings.Contains(logs, "data: secret=[redacted]") {
		t.Fatalf("runtime logs = %q", logs)
	}
	if strings.Contains(logs, secret) || strings.Contains(h.text(t, "/api/deploys/"+d1.ID+"/logs?type=build"), secret) {
		t.Fatal("secret value in a log stream")
	}

	// Redeploy under load: every request must succeed.
	h.setEnv(t, "VERSION", "2")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var bad []string
	n := 0
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			code, body, err := h.get()
			mu.Lock()
			n++
			if err != nil || code != 200 {
				bad = append(bad, body)
			}
			mu.Unlock()
			time.Sleep(10 * time.Millisecond)
		}
	})
	h.deploy(t, "/api/projects/"+project+"/deploys", nil)
	time.Sleep(3 * time.Second) // past the 2s drain of the old container
	close(stop)
	wg.Wait()
	if len(bad) != 0 || n == 0 {
		t.Fatalf("%d of %d requests failed during redeploy: %q", len(bad), n, bad)
	}
	t.Logf("%d requests during redeploy, all 200", n)
	expectVersion(t, h, "version=2")

	// A rollback restores d1 whole, including its sealed env snapshot
	// (VERSION=1), although the project env now says VERSION=2.
	rb := h.deploy(t, "/api/deploys/"+d1.ID+"/rollback", nil)
	if rb.ID == d1.ID || rb.Image != d1.Image || rb.Commit != d1.Commit {
		t.Fatalf("rollback deploy = %+v, from %+v", rb, d1)
	}
	expectVersion(t, h, "version=1")
	var ds []store.Deploy
	h.call(t, "GET", "/api/projects/"+project+"/deploys", nil, &ds)
	if len(ds) != 3 || ds[0].ID != rb.ID || ds[0].Status != "live" || ds[1].Status != "superseded" {
		t.Fatalf("deploys = %+v", ds)
	}

	// Restart serve on the same data dir: Restore routes the rolled back
	// deploy again, on a new proxy listener, and the first token still works.
	if err := stopServe(); err != nil {
		t.Fatalf("stop serve: %v", err)
	}
	h2, stop2 := startServe(t, dir)
	t.Cleanup(func() { _ = stop2() })
	h2.token = h.token
	if body := h2.backSoon(t, project+".localtest"); body != "version=1" {
		t.Fatalf("after a restart the app says %q", body)
	}
	h2.call(t, "GET", "/api/projects/"+project+"/deploys", nil, &ds)
	if len(ds) != 3 || ds[0].ID != rb.ID || ds[0].Status != "live" {
		t.Fatalf("deploys after restart = %+v", ds)
	}
	if err := stop2(); err != nil {
		t.Fatalf("stop serve after restart: %v", err)
	}
}
