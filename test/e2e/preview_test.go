//go:build integration

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/github/githubtest"
	"github.com/blameharry/hanrel/internal/store"
)

// getHost asks the proxy for host and returns the status and body.
func (h harness) getHost(t *testing.T, host string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", h.proxy+"/", nil)
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// featBranch commits branch feat to src (its app answers "feat version=")
// and returns its head, leaving main checked out.
func featBranch(t *testing.T, src string) string {
	t.Helper()
	git(t, src, "checkout", "-q", "-b", "feat")
	js, err := os.ReadFile(filepath.Join(src, "server.js")) //nolint:gosec // G304: the test's own temp repo
	if err != nil {
		t.Fatal(err)
	}
	feat := strings.Replace(string(js), "`version=", "`feat version=", 1)
	if err := os.WriteFile(filepath.Join(src, "server.js"), []byte(feat), 0o600); err != nil { //nolint:gosec // G703: the test's own temp repo
		t.Fatal(err)
	}
	git(t, src, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-am", "feat")
	head, err := exec.Command("git", "-C", src, "rev-parse", "HEAD").Output() //nolint:gosec // G204: fixed binary, test temp dir
	if err != nil {
		t.Fatal(err)
	}
	git(t, src, "checkout", "-q", "main")
	return strings.TrimSpace(string(head))
}

// A preview of branch feat, deployed through serve's own deployer, serves
// the branch's code with the preview env on its branch host, while the
// production host keeps serving main with production env.
func TestPreviewEndToEnd(t *testing.T) {
	dir := t.TempDir()
	var d *deploy.Deployer
	h, out, stopServe := startServe(t, dir, func(x *deploy.Deployer) { d = x })
	t.Cleanup(func() { _ = stopServe() })
	h.token = strings.Split(out.String(), "\n")[1]

	src := repo(t, "app")
	head := featBranch(t, src)

	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": src, "port": 3000}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })
	h.setEnv(t, "VERSION", "prod")
	h.call(t, "PUT", "/api/projects/"+project+"/env/VERSION?environment=preview", map[string]string{"value": "pv"}, nil)

	h.deploy(t, "/api/projects/"+project+"/deploys", map[string]string{})
	deps, err := d.PreparePreview(p.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: head})
	if err != nil {
		t.Fatal(err)
	}
	dep := deps[0]
	if dep, err = d.Execute(context.Background(), dep); err != nil {
		bl, _ := os.ReadFile(deploy.BuildLogPath(dir, dep.ID))
		t.Fatalf("preview deploy: %v\nbuild log:\n%s", err, bl)
	}
	label, err := deploy.PreviewLabel(project, "feat")
	if err != nil {
		t.Fatal(err)
	}
	if code, body := h.getHost(t, deploy.PreviewHost(label, "localtest")); code != 200 || body != "feat version=pv" {
		t.Fatalf("branch host = %d %q", code, body)
	}
	if code, body := h.getHost(t, host); code != 200 || body != "version=prod" {
		t.Fatalf("production host = %d %q", code, body)
	}
	bl, _ := os.ReadFile(deploy.BuildLogPath(dir, dep.ID))
	if !strings.Contains(string(bl), "hanrel: build container hanrel-bkp-"+p.ID+"\n") {
		t.Fatalf("preview did not build in the project's preview builder:\n%s", bl)
	}
}

// sendHook delivers a signed webhook of kind event to serve.
func sendHook(t *testing.T, h harness, gh *githubtest.Server, event, delivery string, payload any) {
	t.Helper()
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest("POST", h.api+"/api/github/webhook", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	req.Header.Set("X-Hub-Signature-256", gh.Sign(body))
	req.Header.Set("X-GitHub-Hook-Installation-Target-Type", "integration")
	req.Header.Set("X-GitHub-Hook-Installation-Target-ID", strconv.FormatInt(gh.AppID, 10))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("webhook: %s", resp.Status)
	}
}
