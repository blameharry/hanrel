//go:build rootless && integration

package e2e

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/github/githubtest"
	"github.com/blameharry/hanrel/internal/serve"
	"github.com/blameharry/hanrel/internal/store"
)

// A signed push webhook for branch feat of a linked private repo (served by
// the fake GitHub, fetched with an installation token) makes the branch host
// serve the branch's code through the proxy, and the fake records a success
// check run.
func TestGitHubPreviewFlow(t *testing.T) {
	gh := githubtest.New(t)
	r := gh.AddRepo("acme", project, 42, 7)
	src := repo(t, "app")
	head := featBranch(t, src)
	bare := filepath.Join(t.TempDir(), project+".git")
	git(t, "", "clone", "-q", "--bare", src, bare)
	gh.ServeGit(r, bare)
	gh.SetBranch(r, "feat", head)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gh.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	var d *deploy.Deployer
	h, out, stopServe := startServeOpts(t, dir, func(o *serve.Options) {
		o.GitHubAPI, o.GitCAFile = gh.Client(), ca
	}, func(x *deploy.Deployer) { d = x })
	t.Cleanup(func() { _ = stopServe() })
	h.token = strings.Split(out.String(), "\n")[1]
	h.call(t, "POST", "/api/github/app", map[string]string{"code": "e2e-code"}, nil)

	// The repo URL is the fake's, which the link route refuses (it wants
	// github.com), so the test links in the store.
	p, err := d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: project, RepoURL: gh.URL + "/acme/" + project + ".git", Branch: "main", Port: 3000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })
	if _, err := d.Store.LinkRepo(store.DefaultTeam, p.ID, r, true); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]any{
		"ref": "refs/heads/feat", "after": head,
		"installation": map[string]any{"id": 7},
		"repository":   map[string]any{"id": 42, "full_name": "acme/" + project},
		"sender":       map[string]any{"login": "dev"},
	})
	req, _ := http.NewRequest("POST", h.api+"/api/github/webhook", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", "0b5c2f9e-1111-4222-8333-444455556666")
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

	label, err := deploy.PreviewLabel(project, "feat")
	if err != nil {
		t.Fatal(err)
	}
	branchHost := deploy.PreviewHost(label, "localtest")
	deadline := time.Now().Add(5 * time.Minute)
	for {
		runs := gh.CheckRuns(r)
		if len(runs) == 1 && runs[0].Status == "completed" {
			if runs[0].Conclusion != "success" || runs[0].DetailsURL != "https://"+branchHost || runs[0].HeadSHA != head {
				t.Fatalf("check run = %+v", runs[0])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no completed check run: %+v", runs)
		}
		time.Sleep(time.Second)
	}
	if code, got := h.getHost(t, branchHost); code != 200 || got != "feat version=undefined" {
		t.Fatalf("branch host = %d %q", code, got)
	}
	// The fetch used an installation token the fake minted for this repo.
	if len(gh.Calls("POST", "/app/installations/7/access_tokens")) == 0 {
		t.Fatal("no installation token minted")
	}
}
