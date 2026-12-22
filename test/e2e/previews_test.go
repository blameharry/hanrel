//go:build rootless && integration

package e2e

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/github"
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

// A fork PR webhook builds nothing until a maintainer reads its head and
// approves that exact commit through the API; then the PR host serves the fork's code (fetched as
// refs/pull/9/head from the base repo) without the project's preview env.
func TestForkPreviewFlow(t *testing.T) {
	gh := githubtest.New(t)
	r := gh.AddRepo("acme", project, 42, 7)
	src := repo(t, "app")
	head := featBranch(t, src)
	bare := filepath.Join(t.TempDir(), project+".git")
	git(t, "", "clone", "-q", "--bare", src, bare)
	// The fork's commit lives only under the PR ref, on no branch of the base.
	git(t, bare, "update-ref", "refs/pull/9/head", head)
	git(t, bare, "update-ref", "-d", "refs/heads/feat")
	gh.ServeGit(r, bare)
	gh.OpenPR(r, github.Pull{Number: 9, HeadSHA: head, HeadRef: "main", HeadRepoID: 99, BaseRepoID: 42, Fork: true, User: "outsider"})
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
	p, err := d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: project, RepoURL: gh.URL + "/acme/" + project + ".git", Branch: "main", Port: 3000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })
	if _, err := d.Store.LinkRepo(store.DefaultTeam, p.ID, r, true); err != nil {
		t.Fatal(err)
	}
	h.call(t, "PUT", "/api/projects/"+project+"/env/VERSION?environment=preview", map[string]string{"value": "previewleak42"}, nil)

	sendHook(t, h, gh, "pull_request", "0b5c2f9e-2222-4222-8333-444455556666", map[string]any{
		"action": "opened", "number": 9,
		"pull_request": map[string]any{
			"head": map[string]any{"ref": "main", "sha": head, "repo": map[string]any{"id": 99, "full_name": "outsider/" + project}},
			"base": map[string]any{"ref": "main", "repo": map[string]any{"id": 42, "full_name": "acme/" + project}},
		},
		"installation": map[string]any{"id": 7},
		"repository":   map[string]any{"id": 42, "full_name": "acme/" + project},
		"sender":       map[string]any{"login": "outsider"},
	})
	deadline := time.Now().Add(time.Minute)
	for runs := gh.CheckRuns(r); len(runs) == 0 || runs[0].Conclusion != "action_required"; runs = gh.CheckRuns(r) {
		if time.Now().After(deadline) {
			t.Fatalf("no approval check run: %+v", runs)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if deps, _ := d.Store.ListDeploys(p.ID, 10); len(deps) != 0 {
		t.Fatalf("fork PR deployed before approval: %+v", deps)
	}

	// The maintainer reads the head, then approves exactly that commit (what
	// hanrel previews approve does after its prompt).
	var shown struct{ SHA, User string }
	h.call(t, "GET", "/api/projects/"+project+"/previews/9", nil, &shown)
	if shown.SHA != head || shown.User != "outsider" {
		t.Fatalf("fork PR shown as %+v", shown)
	}
	var approved struct{ SHA string }
	h.call(t, "POST", "/api/projects/"+project+"/previews/9/approve", map[string]string{"sha": shown.SHA}, &approved)
	if approved.SHA != head {
		t.Fatalf("approved %q, want %s", approved.SHA, head)
	}
	label, err := deploy.PRLabel(project, 9)
	if err != nil {
		t.Fatal(err)
	}
	prHost := deploy.PreviewHost(label, "localtest")
	deadline = time.Now().Add(5 * time.Minute)
	for {
		runs := gh.CheckRuns(r)
		if len(runs) == 2 && runs[1].Status == "completed" {
			last := runs[1]
			if last.Conclusion != "success" || last.DetailsURL != "https://"+prHost || last.HeadSHA != head {
				t.Fatalf("check run = %+v", last)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no completed build check run: %+v", runs)
		}
		time.Sleep(time.Second)
	}
	// The fork's code, and VERSION from the preview env is not set in it.
	if code, got := h.getHost(t, prHost); code != 200 || got != "feat version=undefined" {
		t.Fatalf("PR host = %d %q", code, got)
	}
	if code, _ := h.getHost(t, deploy.PreviewHost(mustLabel(t, "main"), "localtest")); code == 200 {
		t.Fatal("fork PR from main claimed the main branch host")
	}
}

func mustLabel(t *testing.T, branch string) string {
	t.Helper()
	l, err := deploy.PreviewLabel(project, branch)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// A live branch preview, then a signed push with deleted: true: the branch
// host answers 404 from the proxy and no container of the deploy exists.
func TestTeardownFlow(t *testing.T) {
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
	h.token = strings.Split(out.String(), "\n")[1]
	h.call(t, "POST", "/api/github/app", map[string]string{"code": "e2e-code"}, nil)
	p, err := d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: project, RepoURL: gh.URL + "/acme/" + project + ".git", Branch: "main", Port: 3000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() }) // runs first: serve stops before cleanup
	if _, err := d.Store.LinkRepo(store.DefaultTeam, p.ID, r, true); err != nil {
		t.Fatal(err)
	}
	hook := func(delivery string, extra map[string]any) {
		payload := map[string]any{
			"ref": "refs/heads/feat", "after": head,
			"installation": map[string]any{"id": 7},
			"repository":   map[string]any{"id": 42, "full_name": "acme/" + project},
			"sender":       map[string]any{"login": "dev"},
		}
		for k, v := range extra {
			payload[k] = v
		}
		sendHook(t, h, gh, "push", delivery, payload)
	}
	hook("0b5c2f9e-3333-4222-8333-444455556666", nil)

	branchHost := deploy.PreviewHost(mustLabel(t, "feat"), "localtest")
	deadline := time.Now().Add(5 * time.Minute)
	for code, _ := h.getHost(t, branchHost); code != 200; code, _ = h.getHost(t, branchHost) {
		if time.Now().After(deadline) {
			t.Fatalf("branch host never served: %+v", gh.CheckRuns(r))
		}
		time.Sleep(time.Second)
	}
	pv, err := d.Store.PreviewByBranch(p.ID, "feat")
	if err != nil {
		t.Fatal(err)
	}
	live, err := d.Store.LivePreviewDeploy(pv.ID)
	if err != nil {
		t.Fatal(err)
	}

	gh.DeleteBranch(r, "feat")
	hook("0b5c2f9e-4444-4222-8333-444455556666", map[string]any{"deleted": true, "after": strings.Repeat("0", 40)})
	deadline = time.Now().Add(time.Minute)
	for code, _ := h.getHost(t, branchHost); code != http.StatusNotFound; code, _ = h.getHost(t, branchHost) {
		if time.Now().After(deadline) {
			t.Fatalf("branch host still answers %d", code)
		}
		time.Sleep(200 * time.Millisecond)
	}
	// The host is unrouted first; the container stop (up to its 10 s grace) follows.
	for {
		ids, err := exec.Command("docker", "ps", "-aq", "--filter", "label=hanrel=1", "--filter", "label=hanrel.deploy="+live.ID).Output() //nolint:gosec // G204: fixed docker binary, no shell, store generated deploy ID
		if err == nil && strings.TrimSpace(string(ids)) == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("containers of the torn down deploy: %q %v", ids, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if got, _ := d.Store.PreviewByID(pv.ID); got.State != "closed" {
		t.Fatalf("state %q", got.State)
	}
}

// In poll mode (no webhooks), a branch pushed after the first listing gets a
// preview, and moving the branch on the fake GitHub makes the branch host
// serve the new commit within 25 s (a 10 s interval plus the rebuild).
func TestPollingFlow(t *testing.T) {
	gh := githubtest.New(t)
	gh.SetPollInterval(0) // GitHub's 60 s hint would stretch the 10 s interval
	r := gh.AddRepo("acme", project, 42, 7)
	src := repo(t, "app")
	head := featBranch(t, src)
	bare := filepath.Join(t.TempDir(), project+".git")
	git(t, "", "clone", "-q", "--bare", src, bare)
	gh.ServeGit(r, bare)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gh.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var d *deploy.Deployer
	h, out, stopServe := startServeOpts(t, dir, func(o *serve.Options) {
		o.GitHubAPI, o.GitCAFile = gh.Client(), ca
		o.GitHubPoll, o.GitHubPollInterval = true, 10*time.Second
	}, func(x *deploy.Deployer) { d = x })
	h.token = strings.Split(out.String(), "\n")[1]
	h.call(t, "POST", "/api/github/app", map[string]string{"code": "e2e-code"}, nil)
	p, err := d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: project, RepoURL: gh.URL + "/acme/" + project + ".git", Branch: "main", Port: 3000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() }) // runs first: serve stops before cleanup
	if _, err := d.Store.LinkRepo(store.DefaultTeam, p.ID, r, true); err != nil {
		t.Fatal(err)
	}
	// The first listing of the repo only records it.
	deadline := time.Now().Add(30 * time.Second)
	for _, err := d.Store.GitHubPoll(42); err != nil; _, err = d.Store.GitHubPoll(42) {
		if time.Now().After(deadline) {
			t.Fatalf("repo never listed: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}

	gh.SetBranch(r, "feat", head)
	branchHost := deploy.PreviewHost(mustLabel(t, "feat"), "localtest")
	serves := func(want string, within time.Duration) {
		t.Helper()
		deadline := time.Now().Add(within)
		for code, got := h.getHost(t, branchHost); code != 200 || got != want; code, got = h.getHost(t, branchHost) {
			if time.Now().After(deadline) {
				t.Fatalf("branch host = %d %q, want %q; check runs %+v", code, got, want, gh.CheckRuns(r))
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	serves("feat version=undefined", 5*time.Minute)

	git(t, src, "checkout", "-q", "feat")
	js, err := os.ReadFile(filepath.Join(src, "server.js")) //nolint:gosec // G304: the test's own temp repo
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "server.js"), []byte(strings.Replace(string(js), "`feat version=", "`moved version=", 1)), 0o600); err != nil { //nolint:gosec // G703: the test's own temp repo
		t.Fatal(err)
	}
	git(t, src, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-am", "moved")
	git(t, src, "push", "-q", bare, "feat")
	moved, err := exec.Command("git", "-C", src, "rev-parse", "HEAD").Output() //nolint:gosec // G204: fixed binary, test temp dir
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	gh.SetBranch(r, "feat", strings.TrimSpace(string(moved)))
	serves("moved version=undefined", 25*time.Second)
	t.Logf("moved branch served after %s", time.Since(start).Round(time.Second))
}
