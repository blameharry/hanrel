//go:build integration && browser

package e2e

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/github/githubtest"
	"github.com/blameharry/hanrel/internal/serve"
	"github.com/blameharry/hanrel/internal/store"
)

// fakeGitHub fetches from the fake at url what the dashboard imported from
// github.com. All else about the build is real.
type fakeGitHub struct {
	deploy.Builder
	url string
}

func (b fakeGitHub) at(r build.Request) build.Request {
	if path, ok := strings.CutPrefix(r.RepoURL, "https://github.com/"); ok {
		r.RepoURL = b.url + "/" + path + ".git"
	}
	return r
}

func (b fakeGitHub) Build(ctx context.Context, r build.Request) (build.Result, error) {
	return b.Builder.Build(ctx, b.at(r))
}

func (b fakeGitHub) ReadFile(ctx context.Context, r build.Request, name string, limit int64) ([]byte, string, bool, error) {
	return b.Builder.ReadFile(ctx, b.at(r), name, limit)
}

// A person's first visit, in Chromium, with the dashboard that is built into
// the binary: become the owner, sign in, import a repo, watch it go live, open
// it, add a variable, roll back, create a database, sign out. The steps are in
// web/smoke.mjs. Every other browser check of the dashboard is by hand, and
// its own tests (web/src) talk to a fake API.
//
// Needs web/ built before the test binary, and playwright-core with its
// Chromium next to smoke.mjs. HANREL_SMOKE is that directory, if it is not
// web/; HANREL_SMOKE_SHOTS is where a failed step leaves its picture.
func TestDashboard(t *testing.T) {
	gh := githubtest.New(t)
	r := gh.AddRepo("acme", project, 42, 7)
	src := repo(t, "app")
	head, err := exec.Command("git", "-C", src, "rev-parse", "main").Output() //nolint:gosec // G204: fixed binary, the test's own repo
	if err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(t.TempDir(), project+".git")
	git(t, "", "clone", "-q", "--bare", src, bare)
	gh.ServeGit(r, bare)
	gh.SetBranch(r, "main", strings.TrimSpace(string(head)))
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
		p, err := d.Store.GetProject(store.DefaultTeam, project)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Errorf("cleanup: %v", err)
		}
		if err := stopServe(); err != nil {
			t.Errorf("serve: %v", err)
		}
		removeDatabases(t, dir)
		if p.ID != "" {
			cleanup(t, dir, p.ID)
		}
	})
	d.Builder = fakeGitHub{d.Builder, gh.URL}
	h.call(t, "POST", "/api/github/app", map[string]string{"code": "e2e-code"}, nil)

	shots, err := filepath.Abs(cmp.Or(os.Getenv("HANREL_SMOKE_SHOTS"), os.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal(map[string]string{
		// By name: Chromium keeps Secure cookies of http://localhost.
		"url":   strings.Replace(h.api, "127.0.0.1", "localhost", 1),
		"token": h.token, "project": project, "repo": "acme/" + project, "shots": shots,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "smoke.mjs", string(config)) //nolint:gosec // G204: fixed binary and script, the test's own values
	cmd.Dir = cmp.Or(os.Getenv("HANREL_SMOKE"), "../../web")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("the walk through the dashboard: %v", err)
	}
}
