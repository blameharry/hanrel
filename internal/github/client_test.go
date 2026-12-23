package github_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/github/githubtest"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

func TestInstallationTokenScopedAndCached(t *testing.T) {
	ctx := context.Background()
	s := githubtest.New(t)
	s.AddRepo("acme", "web", 42, 7)
	c := s.Client()

	read := map[string]string{"contents": "read"}
	tok, err := c.InstallationToken(ctx, 7, 42, read)
	if err != nil {
		t.Fatal(err)
	}
	calls := s.Calls("POST", "/app/installations/7/access_tokens")
	if len(calls) != 1 || string(calls[0].Body) != `{"repository_ids":[42],"permissions":{"contents":"read"}}` {
		t.Fatalf("calls %+v", calls)
	}
	if time.Until(tok.Expires) < 50*time.Minute {
		t.Fatalf("expires %v", tok.Expires)
	}
	again, err := c.InstallationToken(ctx, 7, 42, read)
	if err != nil || again != tok || len(s.Calls("POST", "/app/installations/")) != 1 {
		t.Fatalf("not cached: %v, %d calls", err, len(s.Calls("POST", "/app/installations/")))
	}

	s.SetTokenTTL(4 * time.Minute)
	meta := map[string]string{"metadata": "read"}
	a, err := c.InstallationToken(ctx, 7, 42, meta)
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.InstallationToken(ctx, 7, 42, meta)
	if err != nil || a == b || len(s.Calls("POST", "/app/installations/")) != 3 {
		t.Fatalf("not refreshed: %v, %d calls", err, len(s.Calls("POST", "/app/installations/")))
	}

	// Unscoped tokens are refused before any request.
	if _, err := c.InstallationToken(ctx, 7, 0, read); err == nil {
		t.Fatal("token without repo")
	}
	if _, err := c.InstallationToken(ctx, 7, 42, nil); err == nil {
		t.Fatal("token without permissions")
	}
	// The fake refuses a token for a repo outside the installation.
	if _, err := c.InstallationToken(ctx, 8, 42, read); err == nil {
		t.Fatal("token for a foreign installation")
	}
}

func TestBranchesETag(t *testing.T) {
	ctx := context.Background()
	s := githubtest.New(t)
	r := s.AddRepo("acme", "web", 42, 7)
	for i := range 150 {
		s.SetBranch(r, fmt.Sprintf("b%03d", i), sha)
	}
	c := s.Client()

	bs, etag, nm, poll, err := c.Branches(ctx, r, "")
	if err != nil || nm || etag == "" || len(bs) != 150 || poll != 60*time.Second {
		t.Fatalf("first: %d branches, etag %q, nm %v, poll %v, %v", len(bs), etag, nm, poll, err)
	}
	if bs[149] != (github.Branch{Name: "b149", SHA: sha}) {
		t.Fatalf("last %+v", bs[149])
	}
	bs, etag2, nm, poll, err := c.Branches(ctx, r, etag)
	if err != nil || !nm || bs != nil || etag2 != etag || poll != 60*time.Second {
		t.Fatalf("second: nm %v, etag %q, poll %v, %v", nm, etag2, poll, err)
	}
	// A change on page 2 only is still seen.
	s.SetBranch(r, "b149", strings.Repeat("f", 40))
	bs, etag3, nm, _, err := c.Branches(ctx, r, etag)
	if err != nil || nm || etag3 == etag || len(bs) != 150 || bs[149].SHA != strings.Repeat("f", 40) {
		t.Fatalf("third: nm %v, %d branches, %v", nm, len(bs), err)
	}
	s.DeleteBranch(r, "b000")
	if bs, _, _, _, err := c.Branches(ctx, r, etag3); err != nil || len(bs) != 149 {
		t.Fatalf("after delete: %d, %v", len(bs), err)
	}
}

func TestClientErrorsOmitToken(t *testing.T) {
	ctx := context.Background()
	s := githubtest.New(t)
	r := s.AddRepo("acme", "web", 42, 7)
	c := s.Client()
	tok, err := c.InstallationToken(ctx, 7, 42, map[string]string{"contents": "read"})
	if err != nil {
		t.Fatal(err)
	}
	s.FailNext("GET", "/repos/acme/web/branches", 500)
	// The fake echoes the token across the 200 byte cut, so a fragment
	// would survive truncating before scrubbing.
	_, _, _, _, err = c.Branches(ctx, r, "")
	if err == nil {
		t.Fatal("no error")
	}
	if msg := err.Error(); strings.Contains(msg, tok.Value[:6]) || strings.Contains(msg, "Authorization") || !strings.Contains(msg, "500") || !strings.Contains(msg, "[redac") {
		t.Fatalf("error %q", msg)
	}
	if calls := s.Calls("GET", "/repos/acme/web/branches"); len(calls) != 1 || calls[0].Token != tok.Value {
		t.Fatalf("branches did not reuse the cached contents:read token: %+v", calls)
	}

	// The manifest code is a credential: never in an error, whether GitHub
	// fails or the request never completes.
	s.FailNext("POST", "/app-manifests/", 500)
	_, err = c.ConvertManifest(ctx, "code-secret-123")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err2 := c.ConvertManifest(cancelled, "code-secret-123")
	for _, e := range []error{err, err2} {
		if e == nil || strings.Contains(e.Error(), "code-secret") {
			t.Fatalf("manifest error %v", e)
		}
	}
	if calls := s.Calls("POST", "/app-manifests/code-secret-123/"); len(calls) != 1 {
		t.Fatalf("manifest calls %d", len(calls))
	}
}

func TestCreateCheckRunActions(t *testing.T) {
	ctx := context.Background()
	s := githubtest.New(t)
	r := s.AddRepo("acme", "web", 42, 7)
	c := s.Client()

	cr := github.CheckRun{
		Name: "hanrel / web", HeadSHA: sha, Status: "completed", Conclusion: "action_required",
		Title: "Approval needed", Summary: "Fork PR from @eve.",
		Actions: []github.CheckAction{{Label: "Approve and build", Description: "Build this fork PR head commit", Identifier: "approve"}},
	}
	id, err := c.CreateCheckRun(ctx, r, cr)
	if err != nil {
		t.Fatal(err)
	}
	calls := s.Calls("POST", "/repos/acme/web/check-runs")
	if len(calls) != 1 {
		t.Fatalf("calls %d", len(calls))
	}
	var body struct {
		HeadSHA string `json:"head_sha"`
		Actions []struct{ Label, Description, Identifier string }
	}
	if err := json.Unmarshal(calls[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	a := body.Actions[0]
	if body.HeadSHA != sha || a.Identifier != "approve" || len(a.Label) > 20 || len(a.Description) > 40 {
		t.Fatalf("body %s", calls[0].Body)
	}

	cr.ID, cr.Status, cr.Conclusion, cr.Actions = id, "in_progress", "", nil
	if err := c.UpdateCheckRun(ctx, r, cr); err != nil {
		t.Fatal(err)
	}
	runs := s.CheckRuns(r)
	if len(runs) != 1 || runs[0].ID != id || runs[0].Status != "in_progress" || runs[0].HeadSHA != sha {
		t.Fatalf("runs %+v", runs)
	}

	cr.Actions = []github.CheckAction{{Label: strings.Repeat("x", 21), Identifier: "approve"}}
	if _, err := c.CreateCheckRun(ctx, r, cr); err == nil {
		t.Fatal("long label accepted")
	}
	if len(s.Calls("POST", "/repos/acme/web/check-runs")) != 1 {
		t.Fatal("invalid check run was sent")
	}
}

// TestRepoCalls drives the rest of the surface through the fake, which checks
// that each call carries a token scoped to the repo and the permission it needs.
func TestRepoCalls(t *testing.T) {
	ctx := context.Background()
	s := githubtest.New(t)
	r := s.AddRepo("acme", "web", 42, 7)
	c := s.Client()

	got, err := c.RepoInstallation(ctx, "acme", "web")
	if err != nil || got != r {
		t.Fatalf("repo %+v, %v", got, err)
	}
	if _, err := c.RepoInstallation(ctx, "acme", "nope"); err == nil {
		t.Fatal("missing repo found")
	}
	if _, err := c.RepoInstallation(ctx, "acme", ".."); err == nil {
		t.Fatal("dot-dot name accepted")
	}
	insts, err := c.Installations(ctx)
	if err != nil || len(insts) != 1 || insts[0] != (github.Installation{ID: 7, Account: "acme"}) {
		t.Fatalf("installations %+v, %v", insts, err)
	}

	conv, err := c.ConvertManifest(ctx, "abc123")
	if err != nil || conv.ID != s.AppID || conv.WebhookSecret != s.WebhookSecret {
		t.Fatalf("conversion %+v, %v", conv.ID, err)
	}
	if k, err := github.ParseKey([]byte(conv.PEM)); err != nil || !k.Equal(s.Key) {
		t.Fatalf("pem: %v", err)
	}

	id, err := c.CreateComment(ctx, r, 5, "building")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.UpdateComment(ctx, r, id, "ready"); err != nil {
		t.Fatal(err)
	}
	if cs := s.Comments(r, 5); len(cs) != 1 || cs[0] != "ready" {
		t.Fatalf("comments %q", cs)
	}

	s.SetPermission(r, "maya", "maintain")
	for user, want := range map[string]string{"maya": "write", "eve": "none"} {
		if p, err := c.Permission(ctx, r, user); err != nil || p != want {
			t.Errorf("%s: %q, %v", user, p, err)
		}
	}

	same := github.Pull{Number: 5, HeadSHA: sha, HeadRef: "feat", HeadRepoID: 42, BaseRepoID: 42, HeadRepo: "acme/web", User: "maya", Title: "Add feat", State: "open"}
	fork := github.Pull{Number: 6, HeadSHA: sha, HeadRef: "main", HeadRepoID: 99, BaseRepoID: 42, HeadRepo: "eve/web", Fork: true, User: "eve", Title: "Fix <b>", State: "open"}
	s.OpenPR(r, same)
	s.OpenPR(r, fork)
	if p, err := c.Pull(ctx, r, 6); err != nil || p != fork {
		t.Fatalf("pull %+v, %v", p, err)
	}
	ps, etag, nm, _, err := c.OpenPulls(ctx, r, "")
	if err != nil || nm || len(ps) != 2 || ps[0] != fork || ps[1] != same {
		t.Fatalf("pulls %+v, %v", ps, err)
	}
	closed := fork
	closed.State = "closed"
	s.OpenPR(r, closed)
	if p, err := c.Pull(ctx, r, 6); err != nil || p != closed {
		t.Fatalf("closed pull %+v, %v", p, err)
	}
	if ps, _, nm, _, err := c.OpenPulls(ctx, r, etag); err != nil || nm || len(ps) != 1 || ps[0] != same {
		t.Fatalf("after close %+v, %v", ps, err)
	}

	s.FailNext("PATCH", "/repos/acme/web/issues/comments/", 403)
	if err := c.UpdateComment(ctx, r, id, "x"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("secondary limit: %v", err)
	}
}

func TestServeGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	s := githubtest.New(t)
	r := s.AddRepo("acme", "web", 42, 7)
	dir, home := t.TempDir(), t.TempDir()
	// A clean env: no inherited askpass or credential helper may prompt.
	base := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	git := func(dir string, env []string, args ...string) error {
		cmd := exec.Command("git", args...) //nolint:gosec // G204: test-only, fixed binary, no shell
		cmd.Dir = dir
		cmd.Env = append(slices.Clone(base), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %v: %v: %s", args, err, out)
		}
		return nil
	}
	work := filepath.Join(dir, "work")
	for _, a := range [][]string{{"init", "-q", "-b", "main", work}, {"-C", work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x"}, {"clone", "-q", "--bare", work, filepath.Join(dir, "bare.git")}} {
		if err := git(dir, nil, a...); err != nil {
			t.Fatal(err)
		}
	}
	s.ServeGit(r, filepath.Join(dir, "bare.git"))

	fetch := func(tok string) error {
		dst := t.TempDir()
		env := []string{"GIT_SSL_NO_VERIFY=1", "GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic " + basic(tok)}
		if err := git(dst, nil, "init", "-q"); err != nil {
			return err
		}
		return git(dst, env, "fetch", "-q", s.URL+"/acme/web.git", "main")
	}
	c := s.Client()
	tok, err := c.InstallationToken(ctx, 7, 42, map[string]string{"contents": "read"})
	if err != nil {
		t.Fatal(err)
	}
	if err := fetch(tok.Value); err != nil {
		t.Fatal(err)
	}
	meta, err := c.InstallationToken(ctx, 7, 42, map[string]string{"metadata": "read"})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{meta.Value, "ghs_forged"} {
		if fetch(bad) == nil {
			t.Fatalf("fetch with %q succeeded", bad)
		}
	}
}

func basic(tok string) string {
	return base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
}

func TestBranchHead(t *testing.T) {
	ctx := context.Background()
	s := githubtest.New(t)
	r := s.AddRepo("acme", "web", 42, 7)
	s.SetBranch(r, "feat/x", sha)
	s.SetAuthor("Ada")
	c := s.Client()
	if got, err := c.BranchHead(ctx, r, "feat/x"); err != nil || got.SHA != sha || got.Author != "Ada" {
		t.Fatalf("feat/x = %+v %v", got, err)
	}
	if got, err := c.BranchHead(ctx, r, "gone"); err != nil || got.SHA != "" {
		t.Fatalf("missing branch = %+v %v", got, err)
	}
	if _, err := c.BranchHead(ctx, r, "a/../b"); err == nil {
		t.Fatal("dot segment accepted")
	}
}

// A 429, or a 403 with Retry-After or X-RateLimit-Remaining: 0, is
// ErrRateLimited with its wait; a bare 403 (a missing permission) is not.
func TestRateLimit(t *testing.T) {
	s := githubtest.New(t)
	r := s.AddRepo("acme", "web", 42, 7)
	c := s.Client()
	reset := strconv.FormatInt(time.Now().Add(2*time.Minute).Unix(), 10)
	for _, tc := range []struct {
		name    string
		status  int
		h       http.Header
		limited bool
		min     time.Duration
		max     time.Duration
	}{
		{"permission", 403, http.Header{}, false, 0, 0},
		{"429", 429, http.Header{}, true, 0, 0},
		{"secondary", 403, http.Header{"Retry-After": {"60"}}, true, time.Minute, time.Minute},
		{"primary", 403, http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {reset}}, true, 110 * time.Second, 2 * time.Minute},
		{"remaining", 403, http.Header{"X-Ratelimit-Remaining": {"12"}, "X-Ratelimit-Reset": {reset}}, false, 0, 0},
		{"not found", 404, http.Header{"Retry-After": {"60"}}, false, 0, 0},
	} {
		s.FailNextHeader("GET", "/repos/acme/web/branches", tc.status, tc.h)
		_, _, _, _, err := c.Branches(context.Background(), r, "")
		if d := github.RetryAfter(err); err == nil || errors.Is(err, github.ErrRateLimited) != tc.limited || d < tc.min || d > tc.max {
			t.Errorf("%s: err %v, wait %s", tc.name, err, d)
		}
	}
}

// The current name comes from the repo's id, even when another repo has the
// stored name by now.
func TestRepoFullName(t *testing.T) {
	s := githubtest.New(t)
	r := s.AddRepo("acme", "web", 42, 7)
	s.Rename(r, "acme", "shop")
	s.AddRepo("acme", "web", 43, 7)
	c := s.Client()
	if name, err := c.RepoFullName(t.Context(), r); err != nil || name != "acme/shop" {
		t.Fatalf("name = %q %v", name, err)
	}
	s.FailNext("GET", "/installation/repositories", 502)
	if _, err := c.RepoFullName(t.Context(), r); !errors.Is(err, github.ErrTemporary) {
		t.Fatalf("a 502 is not temporary: %v", err)
	}
	s.Close()
	if _, err := c.RepoFullName(t.Context(), r); !errors.Is(err, github.ErrTemporary) {
		t.Fatalf("no answer is not temporary: %v", err)
	}
}
