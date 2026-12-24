package ghsync

import (
	"context"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/deploy/deploytest"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/github/githubtest"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// forkPR points fork PR pr (head branch on another repo) at s on the fake
// and handles its pull_request event.
func (f fixture) forkPR(t *testing.T, pr int, branch, s string) {
	t.Helper()
	f.gh.OpenPR(f.repo, github.Pull{Number: pr, HeadSHA: s, HeadRef: branch, HeadRepoID: 99, BaseRepoID: 42, Fork: true, User: "outsider"})
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: pr, Branch: "main", HeadRef: branch, SHA: s, Fork: true, Sender: "outsider"})
}

// clickApprove is the "Approve and build" button of check run cr, clicked by
// user. GitHub leaves pull_requests empty on check runs of fork PRs.
func (f fixture) clickApprove(t *testing.T, cr github.CheckRun, user string) {
	t.Helper()
	f.handle(t, github.Event{Kind: github.EventApprove, CheckRunID: cr.ID, SHA: cr.HeadSHA, Sender: user})
}

// lastRun is the newest check run on s.
func (f fixture) lastRun(t *testing.T, s string) github.CheckRun {
	t.Helper()
	runs := f.gh.CheckRuns(f.repo)
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].HeadSHA == s {
			return runs[i]
		}
	}
	t.Fatalf("no check run for %s", s)
	return github.CheckRun{}
}

func (f fixture) audits(t *testing.T) []string {
	t.Helper()
	es, err := f.c.Store.ListAudit(store.DefaultTeam, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		if e.Action == "previews:approve" {
			out = append(out, e.Actor+" "+e.Target)
		}
	}
	return out
}

func TestForkPRNeedsApproval(t *testing.T) {
	f := setup(t)
	f.forkPR(t, 6, "feat", sha("a"))
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 0 {
		t.Fatalf("%d builds before approval", n)
	}
	runs := f.gh.CheckRuns(f.repo)
	if len(runs) != 1 {
		t.Fatalf("check runs = %+v", runs)
	}
	cr := runs[0]
	want := []github.CheckAction{{Label: "Approve and build", Description: "Build this commit as a preview", Identifier: "approve"}}
	if cr.Status != "completed" || cr.Conclusion != "action_required" || cr.Title != "Approval needed" || cr.HeadSHA != sha("a") || !slices.Equal(cr.Actions, want) {
		t.Fatalf("check run = %+v", cr)
	}
	// Task 17: without a details URL GitHub links the App's homepage, the
	// API host. The PR page is where a maintainer reviews before approving.
	if want := "https://github.com/" + f.p.GitHubRepo + "/pull/6"; cr.DetailsURL != want {
		t.Fatalf("details URL = %q, want %q", cr.DetailsURL, want)
	}
	for _, s := range []string{"Fork PR from `outsider`", "A maintainer must approve", "hanrel previews approve web 6"} {
		if !strings.Contains(cr.Summary, s) {
			t.Fatalf("summary lacks %q:\n%s", s, cr.Summary)
		}
	}
	pv, err := f.c.Store.PreviewByPR(f.p.ID, 6, true)
	if err != nil || pv.Label != "web-git-pr-6" || pv.HeadSHA != sha("a") || pv.ApprovedSHA != "" || pv.CheckRunID != cr.ID {
		t.Fatalf("preview = %+v %v", pv, err)
	}
	if c := f.gh.Comments(f.repo, 6); len(c) != 1 || !strings.Contains(c[0], "approve") {
		t.Fatalf("comments = %q", c)
	}

	// A renamed fork branch is the same PR: still one preview, one comment.
	f.forkPR(t, 6, "feat-renamed", sha("b"))
	if pvs, _ := f.c.Store.ListPreviews(f.p.ID); len(pvs) != 1 {
		t.Fatalf("previews = %+v", pvs)
	}
	if c := f.gh.Comments(f.repo, 6); len(c) != 1 {
		t.Fatalf("comments = %q", c)
	}
	if cr := f.lastRun(t, sha("b")); cr.Conclusion != "action_required" || len(f.b.Requests()) != 0 {
		t.Fatalf("new head run = %+v", cr)
	}
}

func TestForkApproveReadUserDenied(t *testing.T) {
	f := setup(t)
	f.setEnv(t, store.EnvPreview, "TOKEN", "previewsecret123")
	for user, perm := range map[string]string{"reader": "read", "triager": "triage", "writer": "write"} {
		f.gh.SetPermission(f.repo, user, perm)
	}
	f.forkPR(t, 6, "feat", sha("a"))
	cr := f.run(t, sha("a"))
	for _, user := range []string{"reader", "triager", "stranger"} {
		f.clickApprove(t, cr, user)
		f.c.wg.Wait()
		if n := len(f.b.Requests()); n != 0 {
			t.Fatalf("%s's approval built %d times", user, n)
		}
		if got := f.lastRun(t, sha("a")); !strings.Contains(got.Summary, "refused") || !strings.Contains(got.Summary, "`"+user+"`") || got.Conclusion != "action_required" || len(got.Actions) != 1 {
			t.Fatalf("after %s: %+v", user, got)
		}
		if a := f.audits(t); len(a) == 0 || a[0] != "github:"+user+" web pr=6 sha="+sha("a")+" by=github:"+user+" refused: needs write access" {
			t.Fatalf("audit after %s = %q", user, a)
		}
	}
	if pv, _ := f.c.Store.PreviewByPR(f.p.ID, 6, true); pv.ApprovedSHA != "" {
		t.Fatalf("refused approval recorded: %+v", pv)
	}

	f.clickApprove(t, cr, "writer")
	f.c.wg.Wait()
	reqs := f.b.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %+v", reqs)
	}
	req := reqs[0]
	pv, _ := f.c.Store.PreviewByPR(f.p.ID, 6, true)
	live, err := f.c.Store.LivePreviewDeploy(pv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if req.FetchRef != "refs/pull/6/head" || req.WantCommit != sha("a") || req.Scope != (build.Scope{Kind: build.ScopeFork, ID: live.PreviewID + "_" + sha("a")[:12]}) || len(req.Env) != 2 || req.Env["HANREL_ENV"] != "preview" || req.GitToken == "" {
		t.Fatalf("request = %+v", req)
	}
	if pv.ApprovedSHA != sha("a") || pv.ApprovedBy != "github:writer" {
		t.Fatalf("preview = %+v", pv)
	}
	if a := f.audits(t); !strings.HasPrefix(a[0], "github:writer web pr=6 sha="+sha("a")+" by=github:writer deploys=d_") {
		t.Fatalf("audit = %q", a)
	}
	if got := f.lastRun(t, sha("a")); got.Conclusion != "success" || got.DetailsURL != "https://web-git-pr-6.preview.test" {
		t.Fatalf("check run = %+v", got)
	}
	// A second click on the approved commit builds nothing more.
	f.clickApprove(t, cr, "writer")
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 1 {
		t.Fatalf("%d builds after a repeated approval", n)
	}
}

func TestForkApprovalResetOnSynchronize(t *testing.T) {
	f := setup(t)
	f.gh.SetPermission(f.repo, "writer", "write")
	f.b.Block = make(chan struct{})
	release := sync.OnceFunc(func() { close(f.b.Block) })
	t.Cleanup(release)
	// Two branch builds hold both build slots.
	f.push(t, "x", sha("1"))
	f.push(t, "y", sha("2"))
	waitFor(t, "two builds", func() bool { return len(f.b.Requests()) == 2 })

	f.forkPR(t, 6, "feat", sha("a"))
	f.clickApprove(t, f.run(t, sha("a")), "writer")
	pv, _ := f.c.Store.PreviewByPR(f.p.ID, 6, true)
	queued, _ := f.c.Store.ListSlotDeploys(f.p.ID, pv.ID)
	if pv.ApprovedSHA != sha("a") || len(queued) != 1 {
		t.Fatalf("preview %+v, deploys %+v", pv, queued)
	}

	f.forkPR(t, 6, "feat", sha("b"))
	waitFor(t, "the queued build cancelled", func() bool {
		d, _ := f.c.Store.GetDeploy(queued[0].ID)
		return d.Status == "failed"
	})
	if pv, _ = f.c.Store.PreviewByPR(f.p.ID, 6, true); pv.ApprovedSHA != "" || pv.ApprovedBy != "" || pv.HeadSHA != sha("b") {
		t.Fatalf("approval not reset: %+v", pv)
	}
	if cr := f.lastRun(t, sha("b")); cr.Conclusion != "action_required" || cr.ID != pv.CheckRunID {
		t.Fatalf("new head run = %+v", cr)
	}
	waitFor(t, "a's run cancelled", func() bool { return f.lastRun(t, sha("a")).Conclusion == "cancelled" })
	release()
	f.c.wg.Wait()
	for _, r := range f.b.Requests() {
		if r.WantCommit == sha("a") || r.WantCommit == sha("b") {
			t.Fatalf("fork built without approval: %+v", r)
		}
	}

	// The old approval cannot be reused for b, and approving a is stale.
	if _, err := f.c.Approve(context.Background(), f.p, 6, sha("a"), "token:t1"); !errors.Is(err, ErrNotHead) {
		t.Fatalf("approve old head: %v", err)
	}
	if _, err := f.c.Approve(context.Background(), f.p, 6, "", "token:t1"); !errors.Is(err, validate.ErrInvalid) {
		t.Fatalf("approve without a sha: %v", err)
	}
	if got, err := f.c.Approve(context.Background(), f.p, 6, sha("b"), "token:t1"); err != nil || got != sha("b") {
		t.Fatalf("approve head: %s %v", got, err)
	}
	f.c.wg.Wait()
	if r := f.b.Requests(); r[len(r)-1].WantCommit != sha("b") {
		t.Fatalf("requests = %+v", r)
	}
}

// git runs git in dir with a fixed identity.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "-c", "init.defaultBranch=main"}, args...)...) //nolint:gosec // G204: test git in a temp dir
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestForkFetchMismatchFails(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	f := setupURL(t, func(gh *githubtest.Server) string { return gh.URL + "/acme/web.git" })
	f.gh.SetPermission(f.repo, "writer", "write")
	src := t.TempDir()
	git(t, src, "init", "-q")
	if err := os.WriteFile(filepath.Join(src, "f"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, src, "add", "f")
	git(t, src, "commit", "-q", "-m", "a")
	a := git(t, src, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(src, "f"), []byte("b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, src, "commit", "-q", "-am", "b")
	b := git(t, src, "rev-parse", "HEAD")
	bare := filepath.Join(t.TempDir(), "web.git")
	git(t, "", "clone", "-q", "--bare", src, bare)
	git(t, bare, "update-ref", "refs/pull/6/head", b) // the fork pushed b after the API said a
	f.gh.ServeGit(f.repo, bare)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.gh.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	f.c.Deployer.Builder = &build.Builder{AllowLocal: true, GitCAFile: ca}

	f.forkPR(t, 6, "feat", a)
	f.clickApprove(t, f.run(t, a), "writer")
	f.c.wg.Wait()
	pv, _ := f.c.Store.PreviewByPR(f.p.ID, 6, true)
	deps, _ := f.c.Store.ListSlotDeploys(f.p.ID, pv.ID)
	want := "fetched commit " + b + " is not the expected " + a
	if len(deps) != 1 || deps[0].Status != "failed" || !strings.Contains(deps[0].Error, want) {
		t.Fatalf("deploys = %+v", deps)
	}
	if _, err := f.c.Store.LivePreviewDeploy(pv.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("something went live: %v", err)
	}
	if f.c.Deployer.Router.Has("web-git-pr-6.preview.test") {
		t.Fatal("PR host routed")
	}
	if cr := f.lastRun(t, a); cr.Conclusion != "failure" || !strings.Contains(cr.Summary, want) {
		t.Fatalf("check run = %+v", cr)
	}
}

func TestForkApproveStaleCheckRun(t *testing.T) {
	f := setup(t)
	f.gh.SetPermission(f.repo, "writer", "write")
	f.forkPR(t, 6, "feat", sha("a"))
	old := f.run(t, sha("a"))
	f.forkPR(t, 6, "feat", sha("b"))
	f.clickApprove(t, old, "writer")
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 0 {
		t.Fatalf("stale approval built %d times", n)
	}
	if pv, _ := f.c.Store.PreviewByPR(f.p.ID, 6, true); pv.ApprovedSHA != "" {
		t.Fatalf("stale approval recorded: %+v", pv)
	}
	if a := f.audits(t); len(a) != 1 || !strings.Contains(a[0], "sha="+sha("a")) || !strings.Contains(a[0], "refused: not the current approval check run") {
		t.Fatalf("audit = %q", a)
	}
}

func TestForkNeverClaimsBranchHost(t *testing.T) {
	f := setup(t)
	f.gh.SetPermission(f.repo, "writer", "write")
	f.forkPR(t, 7, "main", sha("a"))
	f.clickApprove(t, f.run(t, sha("a")), "writer")
	f.c.wg.Wait()
	pv, err := f.c.Store.PreviewByPR(f.p.ID, 7, true)
	if err != nil || pv.Label != "web-git-pr-7" {
		t.Fatalf("preview = %+v %v", pv, err)
	}
	if _, err := f.c.Store.Route("web-git-main"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("branch host claimed: %v", err)
	}
	if _, err := f.c.Store.LiveDeploy(primary(t, f.c.Store, f.p.ID)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("production deployed: %v", err)
	}
	if !f.c.Deployer.Router.Has("web-git-pr-7.preview.test") || f.c.Deployer.Router.Has("web-git-main.preview.test") {
		t.Fatal("routes wrong")
	}
}

// A fork without the preview env has nothing to hide: what hanrel tells every
// service about itself is public, so the check run shows the build log.
func TestForkFailureShowsLogWithoutEnv(t *testing.T) {
	f := setup(t)
	f.gh.SetPermission(f.repo, "writer", "write")
	f.setEnv(t, store.EnvPreview, "TOKEN", "previewsecret123")
	f.b.Output = "npm error missing script\n"
	f.b.SetErr(errors.New("exit status 1"))
	f.forkPR(t, 6, "feat", sha("a"))
	f.clickApprove(t, f.run(t, sha("a")), "writer")
	f.c.wg.Wait()
	if cr := f.lastRun(t, sha("a")); cr.Conclusion != "failure" || !strings.Contains(cr.Summary, "npm error missing script") || strings.Contains(cr.Summary, "had the preview env") {
		t.Fatalf("check run = %+v", cr)
	}
}

// A fork whose project opted into the preview env shows no build log lines
// in its failed check run: fork code could print an env value encoded past
// the redactor.
func TestForkFailureHidesLogWithEnv(t *testing.T) {
	f := setup(t)
	f.gh.SetPermission(f.repo, "writer", "write")
	f.setEnv(t, store.EnvPreview, "TOKEN", "previewsecret123")
	_, tok, err := f.c.Store.CreateToken(store.Token{TeamID: store.DefaultTeam})
	if err != nil {
		t.Fatal(err)
	}
	on := true
	if _, err := f.c.Store.ChangeProject(store.Actor{TokenID: tok.ID, TeamID: tok.TeamID}, f.p.ID, store.ProjectChange{ForkPreviewEnv: &on}); err != nil {
		t.Fatal(err)
	}
	f.p.ForkPreviewEnv = true
	f.b.Output = "cHJldmlld3NlY3JldDEyMw==\n"
	f.b.SetErr(errors.New("exit status 1"))
	f.forkPR(t, 6, "feat", sha("a"))
	f.clickApprove(t, f.run(t, sha("a")), "writer")
	f.c.wg.Wait()
	if r := f.b.Requests(); len(r) != 1 || r[0].Env["TOKEN"] != "previewsecret123" {
		t.Fatal("opted in fork build lacks the env")
	}
	cr := f.lastRun(t, sha("a"))
	if cr.Conclusion != "failure" || strings.Contains(cr.Summary, "cHJl") || !strings.Contains(cr.Summary, "exit status 1") {
		t.Fatalf("check run = %+v", cr)
	}

	// The same when it builds and then does not come up.
	f.b.SetErr(nil)
	r := f.c.Deployer.Runner.(*deploytest.Runner)
	r.SetOutput("cHJldmlld3NlY3JldDEyMw==\n", runtime.Postmortem{Exited: true, Code: 1})
	r.SetHealthErr(errors.New("no"))
	f.forkPR(t, 6, "feat", sha("b"))
	f.clickApprove(t, f.run(t, sha("b")), "writer")
	f.c.wg.Wait()
	cr = f.lastRun(t, sha("b"))
	if cr.Conclusion != "failure" || strings.Contains(cr.Summary, "cHJl") || !strings.Contains(cr.Summary, "the app exited with code 1") {
		t.Fatalf("failed start: check run = %+v", cr)
	}
}

// Untrusted text becomes one inline code span, so GitHub renders it
// literally: no links, autolinks, mentions, issue refs, entities or HTML.
func TestMdEscapeInert(t *testing.T) {
	for _, in := range []string{
		"x](https://evil)", "www.evil.example", "https://evil.example/a", "mail me@evil.example",
		"&amp; &#64;everyone &lt;b&gt;", "@everyone", "#1 GH-2 acme/web#3", "<img src=x onerror=1>",
		"`", "``x``", "a ` b", " lead", "trail ", "*bold* _em_ ~~s~~ | table |", "line\nbreak\r\x00\u2028",
		"", "\\`escape",
	} {
		out := mdEscape(in)
		lit, ok := codeSpan(out)
		if !ok {
			t.Fatalf("mdEscape(%q) = %q is not one code span", in, out)
		}
		clean := strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f || r == '\u2028' || r == '\u2029' || (r >= 0x80 && r < 0xa0) {
				return -1
			}
			return r
		}, in)
		if clean == "" {
			clean = " "
		}
		if lit != clean {
			t.Fatalf("mdEscape(%q) renders %q", in, lit)
		}
	}
}

// codeSpan parses s as CommonMark would when s is exactly one code span: an
// opening backtick run, content with no run of the same length, the same
// closing run. It returns the rendered text (one leading and trailing space
// stripped when both are present and the content is not all spaces).
func codeSpan(s string) (string, bool) {
	n := len(s) - len(strings.TrimLeft(s, "`"))
	if n == 0 || len(s) < 2*n+1 || s[len(s)-n:] != strings.Repeat("`", n) || (len(s) > 2*n && s[len(s)-n-1] == '`') {
		return "", false
	}
	inner := s[n : len(s)-n]
	if strings.ContainsAny(inner, "\n\r") {
		return "", false
	}
	for i := 0; i < len(inner); {
		j := i
		for j < len(inner) && inner[j] == '`' {
			j++
		}
		if j-i == n {
			return "", false
		}
		i = max(j, i+1)
	}
	if len(inner) >= 2 && inner[0] == ' ' && inner[len(inner)-1] == ' ' && strings.Trim(inner, " ") != "" {
		inner = inner[1 : len(inner)-1]
	}
	return inner, true
}

// Two fork PRs on one head commit: a click on PR 6's run approves PR 6, never
// PR 7, whichever the store lists first.
func TestForkApproveTwoPRsOneSHA(t *testing.T) {
	for _, x := range []struct{ pr, other int }{{6, 7}, {7, 6}} {
		f2 := setup(t)
		f2.gh.SetPermission(f2.repo, "writer", "write")
		f2.forkPR(t, 6, "feat", sha("a"))
		f2.forkPR(t, 7, "copy", sha("a"))
		f2.clickApprove(t, f2.gh.CheckRuns(f2.repo)[x.pr-6], "writer")
		f2.c.wg.Wait()
		mine, _ := f2.c.Store.PreviewByPR(f2.p.ID, x.pr, true)
		other, _ := f2.c.Store.PreviewByPR(f2.p.ID, x.other, true)
		if mine.ApprovedSHA != sha("a") || other.ApprovedSHA != "" || len(f2.b.Requests()) != 1 || f2.b.Requests()[0].FetchRef != "refs/pull/"+strconv.Itoa(x.pr)+"/head" {
			t.Fatalf("click on PR %d: mine %+v other %+v requests %+v", x.pr, mine, other, f2.b.Requests())
		}
	}
	// A click on a run that is no fork preview's current run is refused.
	f := setup(t)
	f.gh.SetPermission(f.repo, "writer", "write")
	f.forkPR(t, 6, "feat", sha("a"))
	f.clickApprove(t, github.CheckRun{ID: 99999, HeadSHA: sha("a")}, "writer")
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 0 {
		t.Fatalf("unknown run built %d times", n)
	}
}

func TestForkApproveClosedPR(t *testing.T) {
	f := setup(t)
	f.gh.SetPermission(f.repo, "writer", "write")
	f.forkPR(t, 6, "feat", sha("a"))
	f.gh.OpenPR(f.repo, github.Pull{Number: 6, HeadSHA: sha("a"), HeadRef: "feat", HeadRepoID: 99, BaseRepoID: 42, Fork: true, User: "outsider", State: "closed"})
	if _, err := f.c.Approve(context.Background(), f.p, 6, sha("a"), "token:t1"); !errors.Is(err, ErrClosed) {
		t.Fatalf("approve closed PR: %v", err)
	}
	f.clickApprove(t, f.run(t, sha("a")), "writer")
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 0 {
		t.Fatalf("closed PR built %d times", n)
	}
	if a := f.audits(t); len(a) != 2 || !strings.HasSuffix(a[0], "refused: pull request is closed") {
		t.Fatalf("audit = %q", a)
	}
}

// A fork preview stopped at its approved head (idle, or closed and reopened)
// builds again when that head is approved again; a live one does not.
func TestForkReapproveStoppedPreview(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.forkPR(t, 6, "feat", sha("a"))
	if _, err := f.c.Approve(ctx, f.p, 6, sha("a"), "token:t1"); err != nil {
		t.Fatal(err)
	}
	f.c.wg.Wait()
	pv, _ := f.c.Store.PreviewByPR(f.p.ID, 6, true)
	pv.LastPushAt = time.Now().Add(-2 * time.Hour)
	if err := f.c.Store.UpdatePreview(pv); err != nil {
		t.Fatal(err)
	}
	f.c.IdleStop = time.Hour
	f.c.stopIdle(ctx)
	if pv, _ = f.c.Store.PreviewByPR(f.p.ID, 6, true); pv.State != "stopped" {
		t.Fatalf("state = %q", pv.State)
	}
	if _, err := f.c.Approve(ctx, f.p, 6, sha("a"), "token:t1"); err != nil {
		t.Fatal(err)
	}
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 2 {
		t.Fatalf("stopped preview re-approved: %d builds, want 2", n)
	}
	if _, err := f.c.Store.LivePreviewDeploy(pv.ID); err != nil {
		t.Fatalf("not live again: %v", err)
	}
	if _, err := f.c.Approve(ctx, f.p, 6, sha("a"), "token:t1"); err != nil {
		t.Fatal(err)
	}
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 2 {
		t.Fatalf("live preview rebuilt: %d builds", n)
	}
}

// A synchronize handled after GitHub's head moved on (or a pulls API that
// lags the webhook) gates the head GitHub reports, so the newest head always
// has an approval run; a replayed older delivery changes nothing.
func TestForkSynchronizeGatesGitHubHead(t *testing.T) {
	f := setup(t)
	f.forkPR(t, 6, "feat", sha("a"))
	f.gh.OpenPR(f.repo, github.Pull{Number: 6, HeadSHA: sha("c"), HeadRef: "feat", HeadRepoID: 99, BaseRepoID: 42, Fork: true, User: "outsider"})
	ev := github.Event{Kind: github.EventPROpen, PR: 6, Branch: "main", HeadRef: "feat", SHA: sha("b"), Fork: true, Sender: "outsider"}
	f.handle(t, ev)
	pv, _ := f.c.Store.PreviewByPR(f.p.ID, 6, true)
	cr := f.lastRun(t, sha("c"))
	if pv.HeadSHA != sha("c") || pv.ApprovedSHA != "" || pv.CheckRunID != cr.ID || cr.Conclusion != "action_required" {
		t.Fatalf("preview %+v, run %+v", pv, cr)
	}
	runs := len(f.gh.CheckRuns(f.repo))
	ev.SHA = sha("a")
	f.handle(t, ev)
	if got, _ := f.c.Store.PreviewByPR(f.p.ID, 6, true); got.HeadSHA != sha("c") || got.CheckRunID != cr.ID || len(f.gh.CheckRuns(f.repo)) != runs {
		t.Fatalf("replay changed the gate: %+v", got)
	}
	if n := len(f.b.Requests()); n != 0 {
		t.Fatalf("%d builds", n)
	}
}
