//go:build integration

package e2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// visit asks for a URL hanrel handed out, as a page of origin would ("" is
// typing it in): over the network to the proxy, which finds the service by the
// URL's own host and port.
func visit(t *testing.T, h harness, target, origin string) (code int, allowed, body string) {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.TrimPrefix(h.proxy, "http://127.0.0.1"); u.Scheme != "http" || ":"+u.Port() != want {
		t.Fatalf("%q is not where the proxy listens (%s)", target, want)
	}
	req, err := http.NewRequest("GET", h.proxy+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = u.Host
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"), string(b)
}

// A static site that is built with its API's address, and an API that lets in
// only its site, work together in production and in two previews at once, with
// nothing set by hand. Each API refuses the pages of the other two sites.
func TestServiceAddresses(t *testing.T) {
	dir := t.TempDir()
	var d *deploy.Deployer
	h, stopServe := startServe(t, dir, func(x *deploy.Deployer) { d = x })
	t.Cleanup(func() { _ = stopServe() })
	src := repo(t, "addresses")
	out, err := exec.Command("git", "-C", src, "rev-parse", "HEAD").Output() //nolint:gosec // G204: fixed binary, test temp dir
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(string(out))
	// The second name is too long for a host, so it is cut and gets a hash.
	branches := []string{"feat", "Feature/" + strings.Repeat("quite-a-long-name-", 4)}
	for _, b := range branches {
		git(t, src, "branch", b)
	}
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": src}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })

	var res struct{ Deploys []store.Deploy }
	h.call(t, "POST", "/api/projects/"+project+"/releases", map[string]any{}, &res)
	if len(res.Deploys) != 2 {
		t.Fatalf("deploys = %+v", res.Deploys)
	}
	for _, dep := range res.Deploys {
		if dep = h.settle(t, dep); dep.Status != "live" {
			t.Fatalf("deploy %s: %s\n%s", dep.ID, dep.Error, h.text(t, "/api/deploys/"+dep.ID+"/logs?type=build"))
		}
	}
	var wg sync.WaitGroup
	for _, branch := range branches {
		deps, err := d.PreparePreview(context.Background(), p.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: branch}, SHA: head})
		if err != nil || len(deps) != 2 {
			t.Fatalf("%s: %+v %v", branch, deps, err)
		}
		for _, dep := range deps {
			wg.Go(func() {
				if dep, err := d.Execute(context.Background(), dep); err != nil {
					bl, _ := os.ReadFile(deploy.BuildLogPath(dir, dep.ID))
					t.Errorf("%s: %v\n%s", branch, err, bl)
				}
			})
		}
	}
	wg.Wait()
	if t.Failed() {
		return
	}

	type told struct{ API, Self, Env string }
	_, port, _ := strings.Cut(strings.TrimPrefix(h.proxy, "http://"), ":")
	sites := []told{}
	for i, where := range append([]string{""}, branches...) {
		label, env := project, "production"
		if i > 0 {
			env = "preview"
			if label, err = deploy.PreviewLabel(project, where); err != nil {
				t.Fatal(err)
			}
		}
		home := "http://" + label + ".localtest:" + port
		code, _, body := visit(t, h, home, "")
		var site told
		if err := json.Unmarshal([]byte(body), &site); err != nil || code != 200 || site.Self != home || site.Env != env {
			t.Fatalf("the site on %s: %d %q %v", home, code, body, err)
		}
		code, allowed, body := visit(t, h, site.API, site.Self)
		var api told
		if err := json.Unmarshal([]byte(body), &api); err != nil || code != 200 || allowed != site.Self || api.Self != site.API || api.Env != env {
			t.Fatalf("a page of %s asking %s: %d, allows %q: %q", site.Self, site.API, code, allowed, body)
		}
		sites = append(sites, site)
	}
	for i, a := range sites {
		for j, b := range sites {
			if i == j {
				continue
			}
			if a.API == b.API {
				t.Fatalf("%s and %s share the API %s", a.Self, b.Self, a.API)
			}
			if code, allowed, body := visit(t, h, a.API, b.Self); code != 403 || allowed != "" {
				t.Errorf("a page of %s asking %s: %d, allows %q: %q", b.Self, a.API, code, allowed, body)
			}
		}
	}
}
