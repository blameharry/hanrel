//go:build integration

// Package e2e runs hanrel's API, deployer, proxy and a real Docker daemon
// together in process: create a project, deploy, redeploy with no failed
// requests, read redacted logs, and roll back.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/api"
	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

const (
	project = "app"
	host    = "app.localtest"
	secret  = "topsecretvalue"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...) //nolint:gosec // G204: fixed binary, no shell, args are test literals
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// repo commits testdata/app to a fresh local git repo on branch main.
func repo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range []string{"Dockerfile", "server.js"} {
		b, err := os.ReadFile(filepath.Join("testdata", "app", f)) //nolint:gosec // G304: constant testdata file names
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil { //nolint:gosec // G703: constant file names in a test TempDir
			t.Fatal(err)
		}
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

// cleanup removes every container, image and network this test created.
// They carry the label hanrel=1; only the ones of this test's deploys go.
//
//nolint:gosec // G204: fixed docker binary, no shell; args are store generated deploy IDs and IDs docker printed
func cleanup(t *testing.T, st *store.Store, projectID string) {
	ds, err := st.ListDeploys(projectID, -1)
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
	if out, _ := exec.Command("docker", "ps", "-aq", "--filter", "label=hanrel=1", "--filter", "network=hanrel-"+project).Output(); len(bytes.TrimSpace(out)) != 0 {
		t.Errorf("containers left behind: %s", out)
	}
}

func TestEndToEnd(t *testing.T) {
	ctx := context.Background()
	rt, err := runtime.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// This is hanrel serve's --allow-rootful path: CI and dev Docker are rootful.
	if !rt.Rootless() || rt.SeccompProfile() == "" || rt.SeccompProfile() == "unconfined" {
		t.Logf("allow-rootful: %s daemon, rootless=%v seccomp=%q", goruntime.GOOS, rt.Rootless(), rt.SeccompProfile())
	}

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	key, err := secrets.LoadOrCreateKey(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	router := proxy.NewRouter()
	d := &deploy.Deployer{
		Store:      st,
		Builder:    &build.Builder{Resolve: validate.SystemResolver, AllowLocal: true}, // only tests set AllowLocal
		Runner:     rt,
		Router:     router,
		Key:        key,
		BaseDomain: "localtest",
		DataDir:    dir,
		DrainDelay: 2 * time.Second,
	}
	srv := api.New(d, rt)
	apiSrv, proxySrv := httptest.NewServer(srv), httptest.NewServer(router)
	t.Cleanup(proxySrv.Close)
	t.Cleanup(apiSrv.Close)
	t.Cleanup(srv.Wait)
	plain, _, err := st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: api.AllActions()})
	if err != nil {
		t.Fatal(err)
	}
	h := harness{api: apiSrv.URL, proxy: proxySrv.URL, token: plain}

	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": repo(t), "port": 3000}, &p)
	t.Cleanup(func() { cleanup(t, st, p.ID) })
	h.setEnv(t, "VERSION", "1")
	h.setEnv(t, "ECHO_SECRET", secret)

	d1 := h.deploy(t, "/api/projects/"+project+"/deploys", map[string]string{})
	expectVersion(t, h, "version=1")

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

	// Env is read when a container starts, not captured per deploy, so a
	// rollback reruns d1's image with the env current at rollback time. Both
	// builds come from one commit, so VERSION is set back before rolling back.
	h.setEnv(t, "VERSION", "1")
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
}
