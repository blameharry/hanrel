//go:build integration

package serve

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

// slowBase is pinned like every image hanrel names; it serves on 8080.
const slowBase = "nginxinc/nginx-unprivileged:1.31.7-alpine@sha256:b5047b9b76845eac124358373c6852377c52e4b05834a47647e955dd91cb8f1e"

func docker(t *testing.T, stdin string, args ...string) {
	t.Helper()
	cmd := exec.Command("docker", args...) //nolint:gosec // G204: fixed binary, no shell, args are test literals plus a random hex id
	cmd.Stdin = strings.NewReader(stdin)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("docker %v: %v\n%s", args, err, out)
	}
}

// The proxy answers while Restore is still waiting for a slow live app: a
// restart never turns every hosted app into connection refused or a hang
// until the slowest one is healthy.
func TestProxyServesDuringRestore(t *testing.T) {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	name, img := "slow"+id, "hanrel-test-slow:"+id
	docker(t, "FROM "+slowBase+"\nCMD [\"sh\",\"-c\",\"sleep 3; exec nginx -g 'daemon off;'\"]\n", "build", "-q", "-t", img, "-")

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: name, RepoURL: "https://example.com/slow.git", Port: 8080})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeploy(store.Deploy{ProjectID: p.ID, Ref: "main", Image: img, Status: "live"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, args := range [][]string{{"rm", "-f", "hanrel-" + name + "-" + dep.ID}, {"network", "rm", "hanrel-" + name}, {"rmi", img}} {
			_ = exec.Command("docker", args...).Run() //nolint:gosec // G204: fixed binary, args built from a random hex id
		}
	})

	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	apiLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{DataDir: dir, BaseDomain: "localtest", AllowRootful: true, HTTPListener: httpLn, APIListener: apiLn})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	}()

	// The listeners are open before Run starts, so a connection is accepted
	// either way; only a served request proves the server is up.
	quick := &http.Client{Timeout: 300 * time.Millisecond}
	get := func(url, host string) (int, error) {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Host = host
		resp, err := quick.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
	proxyURL, apiURL := "http://"+httpLn.Addr().String()+"/", "http://"+apiLn.Addr().String()+"/api/projects"
	host := name + ".localtest"
	deadline := time.Now().Add(30 * time.Second)
	code, err := 0, error(nil)
	for time.Now().Before(deadline) {
		if code, err = get(proxyURL, host); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("proxy never answered: %v", err)
	}
	// The API does not wait for the app either, which sleeps 3s before listening.
	apiCode := 0
	for end := time.Now().Add(2 * time.Second); apiCode != http.StatusUnauthorized && time.Now().Before(end); {
		apiCode, _ = get(apiURL, "api.localtest")
	}
	if again, err := get(proxyURL, host); apiCode != http.StatusUnauthorized || err != nil || again != http.StatusServiceUnavailable {
		t.Fatalf("the API answers %d while the app answers %d (%v), want 401 and 503", apiCode, again, err)
	}
	if code != http.StatusServiceUnavailable {
		t.Fatalf("a live app answers %d before it can be healthy, want 503", code)
	}
	t.Logf("proxy answered %d during Restore", code)

	// Restore then routes the app.
	for time.Now().Before(deadline) {
		if code, err = get(proxyURL, host); err == nil && code == http.StatusOK {
			break
		}
		if err == nil && code != http.StatusServiceUnavailable {
			t.Fatalf("a live app answers %d during Restore, want 503", code)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if code != http.StatusOK {
		t.Fatalf("app not routed after Restore: %d %v", code, err)
	}
	if code, err := get(proxyURL, "nobody.localtest"); err != nil || code != http.StatusNotFound {
		t.Fatalf("an unknown host after Restore: %d %v, want 404", code, err)
	}
	if apiCode, err := get(apiURL, "api.localtest"); err != nil || apiCode != http.StatusUnauthorized {
		t.Fatalf("API after Restore = %d %v", apiCode, err)
	}
	// The same address serves the dashboard, or says it was not built in,
	// under its own policy either way.
	resp, err := http.Get(strings.TrimSuffix(apiURL, "api/projects"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("dashboard: %d, policy %q", resp.StatusCode, csp)
	}
}
