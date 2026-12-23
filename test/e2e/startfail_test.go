//go:build integration

package e2e

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// Every kind of service that does not come up says why in plain words, and
// keeps what it printed, without the values hanrel knows.
func TestStartFailures(t *testing.T) {
	dir := t.TempDir()
	var d *deploy.Deployer
	h, stopServe := startServe(t, dir, func(x *deploy.Deployer) { d = x })
	t.Cleanup(func() { _ = stopServe() })
	src := repo(t, "app")
	head := featBranch(t, src)
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": src}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })
	base := "/api/projects/" + project + "/services"
	h.setEnv(t, "API_KEY", secret)
	h.setEnv(t, "VERSION", "1")

	// failed deploys path and wants it to fail with exactly want (a trailing "~"
	// matches the rest), and each of printed in its runtime log.
	check := func(t *testing.T, dep store.Deploy, want string, printed ...string) {
		t.Helper()
		if dep.Status != "failed" {
			t.Fatalf("deploy is %s", dep.Status)
		}
		if pre, open := strings.CutSuffix(want, "~"); dep.Error != want && (!open || !strings.HasPrefix(dep.Error, pre)) {
			t.Errorf("error = %q, want %q", dep.Error, want)
		}
		log := h.text(t, "/api/deploys/"+dep.ID+"/logs")
		for _, s := range append(printed, "hanrel: "+dep.Error) {
			if !strings.Contains(log, s) {
				t.Errorf("no %q in the runtime log:\n%s", s, log)
			}
		}
		if strings.Contains(log+dep.Error, secret) || strings.Contains(dep.Error, "127.0.0.1") {
			t.Errorf("error %q, log:\n%s", dep.Error, log)
		}
		if left := dockerOut(t, "ps", "-aq", "--filter", "label=hanrel.deploy="+dep.ID); left != "" {
			t.Errorf("container left: %s", left)
		}
	}
	run := func(t *testing.T, service string, config map[string]any) store.Deploy {
		t.Helper()
		h.call(t, "PATCH", base+"/"+service, config, nil)
		var dep store.Deploy
		h.call(t, "POST", base+"/"+service+"/deploys", map[string]any{}, &dep)
		return h.settle(t, dep)
	}
	crash := []string{"node", "-e", "console.log('key ' + process.env.API_KEY); console.error('Error: DATABASE_URL is not set'); process.exit(3)"}

	t.Run("web exits", func(t *testing.T) {
		check(t, run(t, "web", map[string]any{"command": crash}), "the app exited with code 3 after ~", "key [redacted]", "Error: DATABASE_URL is not set")
	})
	t.Run("web command not found", func(t *testing.T) {
		check(t, run(t, "web", map[string]any{"command": []string{"nod", "server.js"}}), `command not found: the image has no "nod"`)
	})
	t.Run("a script's command not found", func(t *testing.T) {
		check(t, run(t, "web", map[string]any{"command": []string{"sh", "-c", "nod server.js"}}), "command not found: the app exited with code 127 after ~", "nod: not found")
	})
	t.Run("web on another port", func(t *testing.T) {
		cmd := []string{"node", "-e", "require('http').createServer((q, r) => r.end()).listen(8080, () => console.log('listening on 8080'))"}
		check(t, run(t, "web", map[string]any{"command": cmd}), "the app runs, but nothing answered on port 3000 for 60 s; it listens on port 8080: ~", "listening on 8080")
	})
	t.Run("private exits", func(t *testing.T) {
		h.call(t, "POST", base, map[string]any{"name": "api", "type": "private", "config": map[string]any{"port": 4000}}, nil)
		check(t, run(t, "api", map[string]any{"command": crash}), "the app exited with code 3 after ~", "Error: DATABASE_URL is not set")
	})
	t.Run("worker exits at once", func(t *testing.T) {
		h.call(t, "POST", base, map[string]any{"name": "jobs", "type": "worker"}, nil)
		cmd := []string{"node", "-e", "console.log('nothing to do')"}
		dep := run(t, "jobs", map[string]any{"command": cmd})
		check(t, dep, "the app exited with code 0 after ~", "nothing to do")
		if !strings.HasSuffix(dep.Error, "; a worker has to keep running") {
			t.Errorf("error = %q", dep.Error)
		}
	})
	t.Run("preview exits", func(t *testing.T) {
		run(t, "web", map[string]any{"command": crash})
		deps, err := d.PreparePreview(context.Background(), p.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: head})
		if err != nil {
			t.Fatal(err)
		}
		for _, dep := range deps {
			if s, err := d.Store.GetService(p.ID, dep.ServiceID); err != nil || !s.Primary {
				continue
			}
			dep, _ = d.Execute(context.Background(), dep)
			check(t, dep, "the app exited with code 3 after ~", "key undefined", "Error: DATABASE_URL is not set") // production's key is not its
		}
	})
	t.Run("cron command not found", func(t *testing.T) {
		h.call(t, "POST", base, map[string]any{"name": "nightly", "type": "cron", "config": map[string]any{"schedule": "0 0 1 1 *", "command": []string{"nod", "x.js"}}}, nil)
		h.deploy(t, base+"/nightly/deploys", map[string]any{})
		var r store.Run
		h.call(t, "POST", base+"/nightly/runs", nil, &r)
		for end := time.Now().Add(time.Minute); r.Status == store.RunRunning && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			h.call(t, "GET", "/api/runs/"+r.ID, nil, &r)
		}
		if r.Status != store.RunFailed || r.Error != `command not found: the image has no "nod"` {
			t.Errorf("run = %+v", r)
		}
	})
}

// A function that does not load fails its own requests only, and the runtime
// log of the live deploy says why.
func TestFunctionThatDoesNotLoad(t *testing.T) {
	dir := t.TempDir()
	h, stopServe := startServe(t, dir)
	t.Cleanup(func() { _ = stopServe() })
	src := t.TempDir()
	write(t, src, map[string]string{
		"package.json":  `{"name":"fn","private":true}`,
		"api/good.js":   "export default (req, res) => res.end('good');\n",
		"api/broken.js": "import 'no-such-package';\nexport default (req, res) => res.end('x');\n",
	})
	git(t, src, "init", "-q", "-b", "main")
	git(t, src, "add", ".")
	git(t, src, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "x")
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": src}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })
	dep := h.deploy(t, "/api/projects/"+project+"/deploys", map[string]any{})
	if code, body := h.getPath(t, "/api/good"); code != 200 || body != "good" {
		t.Errorf("good: %d %q", code, body)
	}
	if code, body := h.getPath(t, "/api/broken"); code != 500 || strings.Contains(body, "no-such-package") {
		t.Errorf("broken: %d %q", code, body)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if log := h.text(t, "/api/deploys/"+dep.ID+"/logs"); strings.Contains(log, "no-such-package") {
			break
		} else if time.Now().After(end) {
			t.Fatalf("runtime log:\n%s", log)
		}
	}
}

// getPath asks the proxy for path of the project's own host.
func (h harness) getPath(t *testing.T, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("GET", h.proxy+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
