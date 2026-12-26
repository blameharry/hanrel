package ghsync

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/deploy/deploytest"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/github/githubtest"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

type fixture struct {
	c    *Controller
	gh   *githubtest.Server
	repo github.Repo
	p    store.Project
	b    *deploytest.Builder
	dir  string // holds hanrel.db
}

func setup(t *testing.T) fixture {
	t.Helper()
	return setupURL(t, func(*githubtest.Server) string { return "https://github.com/acme/web" })
}

// setupURL is setup with the project's repo URL taken from the fake.
func setupURL(t *testing.T, repoURL func(*githubtest.Server) string) fixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	gh := githubtest.New(t)
	r := gh.AddRepo("acme", "web", 42, 7)
	p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "web", RepoURL: repoURL(gh), Branch: "main", Port: 3000})
	if err != nil {
		t.Fatal(err)
	}
	if p, err = st.LinkRepo(store.DefaultTeam, p.ID, r, true); err != nil {
		t.Fatal(err)
	}
	b, run := &deploytest.Builder{}, &deploytest.Runner{}
	t.Cleanup(run.Close)
	d := &deploy.Deployer{Store: st, Builder: b, Runner: run, Router: proxy.NewRouter(), Key: make([]byte, 32), BaseDomain: "example.test", PreviewDomain: "preview.test", DataDir: dir}
	c := &Controller{Store: st, Deployer: d, GitHub: gh.Client(), PreviewDomain: "preview.test", MaxBuilds: 2}
	d.Tokens = c.Token
	t.Cleanup(c.wg.Wait)
	return fixture{c: c, gh: gh, repo: r, p: p, b: b, dir: dir}
}

func sha(ch string) string { return strings.Repeat(ch, 40) }

// push moves branch to s on the fake and handles its push event.
func (f fixture) push(t *testing.T, branch, s string) {
	t.Helper()
	f.gh.SetBranch(f.repo, branch, s)
	f.handle(t, github.Event{Kind: github.EventPush, Branch: branch, SHA: s})
}

func (f fixture) handle(t *testing.T, ev github.Event) {
	t.Helper()
	ev.InstallationID, ev.RepoID, ev.Repo = 7, 42, "acme/web"
	if err := f.c.Handle(context.Background(), ev); err != nil {
		t.Fatalf("handle %s: %v", ev.Kind, err)
	}
}

func (f fixture) setEnv(t *testing.T, environment, k, v string) {
	t.Helper()
	sealed, err := secrets.Seal(f.c.Deployer.Key, []byte(v))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.c.Store.SetEnv(primary(t, f.c.Store, f.p.ID), environment, k, sealed); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (f fixture) run(t *testing.T, s string) github.CheckRun {
	t.Helper()
	for _, cr := range f.gh.CheckRuns(f.repo) {
		if cr.HeadSHA == s {
			return cr
		}
	}
	t.Fatalf("no check run for %s", s)
	return github.CheckRun{}
}

func TestPushMainDeploysProduction(t *testing.T) {
	f := setup(t)
	f.push(t, "main", sha("a"))
	f.c.wg.Wait()
	reqs := f.b.Requests()
	if len(reqs) != 1 || reqs[0].Ref != sha("a") || reqs[0].WantCommit != sha("a") || reqs[0].GitToken == "" {
		t.Fatalf("requests = %+v", reqs)
	}
	// The token is one the fake minted for this repo.
	req, _ := http.NewRequest("GET", f.gh.URL+"/repos/acme/web/branches/main", nil)
	req.Header.Set("Authorization", "Bearer "+reqs[0].GitToken)
	resp, err := f.gh.Client().HTTP.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("token not from the fake: %v %v", resp, err)
	}
	_ = resp.Body.Close()
	live, err := f.c.Store.LiveDeploy(primary(t, f.c.Store, f.p.ID))
	if err != nil || live.Ref != sha("a") {
		t.Fatalf("live = %+v %v", live, err)
	}
	if pvs, _ := f.c.Store.ListPreviews(f.p.ID); len(pvs) != 0 {
		t.Fatalf("previews = %+v", pvs)
	}
	if runs := f.gh.CheckRuns(f.repo); len(runs) != 0 {
		t.Fatalf("production push made check runs %+v", runs)
	}

	// The same push again, and a replayed older push (no longer the head),
	// deploy nothing.
	f.push(t, "main", sha("a"))
	f.handle(t, github.Event{Kind: github.EventPush, Branch: "main", SHA: sha("9")})
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 1 {
		t.Fatalf("%d builds after a duplicate and a stale push", n)
	}
}

func TestPushBranchCreatesPreview(t *testing.T) {
	f := setup(t)
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	pv, err := f.c.Store.PreviewByBranch(f.p.ID, "feat")
	if err != nil || pv.HeadSHA != sha("a") || pv.CheckRunID == 0 {
		t.Fatalf("preview = %+v %v", pv, err)
	}
	created := f.gh.Calls("POST", "/repos/acme/web/check-runs")
	if len(created) != 1 || !strings.Contains(string(created[0].Body), `"status":"in_progress"`) {
		t.Fatalf("check run creates = %+v", created)
	}
	cr := f.run(t, sha("a"))
	if cr.Name != "hanrel / web" || cr.Status != "completed" || cr.Conclusion != "success" || cr.DetailsURL != "https://web-git-feat.preview.test" {
		t.Fatalf("check run = %+v", cr)
	}
	req := f.b.Requests()[0]
	if req.Ref != "feat" || req.WantCommit != sha("a") || req.GitToken == "" {
		t.Fatalf("request = %+v", req)
	}

	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	if deps, _ := f.c.Store.ListSlotDeploys(f.p.ID, pv.ID); len(deps) != 1 || len(f.b.Requests()) != 1 {
		t.Fatalf("same push deployed again: %d deploys", len(deps))
	}
}

func TestPROpenCommentOnce(t *testing.T) {
	f := setup(t)
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("a")})
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	f.push(t, "feat", sha("b"))
	f.c.wg.Wait()
	creates := f.gh.Calls("POST", "/repos/acme/web/issues/5/comments")
	edits := f.gh.Calls("PATCH", "/repos/acme/web/issues/comments/")
	if len(creates) != 1 || len(edits) != 2 {
		t.Fatalf("%d creates, %d edits", len(creates), len(edits))
	}
	pv, _ := f.c.Store.PreviewByBranch(f.p.ID, "feat")
	live, err := f.c.Store.LivePreviewDeploy(pv.ID)
	if err != nil {
		t.Fatal(err)
	}
	push, _ := deploy.DeployLabel("web", live.ID)
	body := f.gh.Comments(f.repo, 5)[0]
	for _, want := range []string{"https://web-git-feat.preview.test", "https://" + push + ".preview.test", sha("b"), "Ready"} {
		if !strings.Contains(body, want) {
			t.Fatalf("comment lacks %q:\n%s", want, body)
		}
	}
}

// A fork PR event GitHub does not confirm (PR gone, or head moved on) is
// a replay: nothing is recorded.
func TestForkPRUnconfirmedIgnored(t *testing.T) {
	f := setup(t)
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 6, Branch: "main", HeadRef: "feat", SHA: sha("a"), Fork: true})
	f.c.wg.Wait()
	if pvs, _ := f.c.Store.ListPreviews(f.p.ID); len(pvs) != 0 || len(f.b.Requests()) != 0 || len(f.gh.Comments(f.repo, 6)) != 0 {
		t.Fatalf("fork PR acted on: previews %+v", pvs)
	}
}

func TestCommentEscapesBranch(t *testing.T) {
	f := setup(t)
	// hanrel's ref allowlist refuses this branch, so nothing is posted.
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 7, HeadRef: "x](https://evil)", SHA: sha("a"), Sender: "@everyone"})
	if n := len(f.gh.Calls("POST", "/repos/acme/web/issues")); n != 0 {
		t.Fatalf("%d comments for a refused branch", n)
	}
	// Were such text ever to reach Markdown, it is one inert code span.
	branch := "x](https://evil) @everyone <b>|#!*_`\n"
	body := f.c.commentBody(f.p, store.Preview{ID: "pv_x", Branch: branch, Label: "web-git-x"})
	if !strings.Contains(body, "branch ``"+` x](https://evil) @everyone <b>|#!*_`+"` ``") {
		t.Fatalf("unescaped:\n%s", body)
	}
	if got := fence("x ```` y"); !strings.HasPrefix(got, "`````\n") {
		t.Fatalf("fence = %q", got)
	}
}

func TestBuildSlotsAndCoalescing(t *testing.T) {
	f := setup(t)
	f.b.Block = make(chan struct{})
	release := sync.OnceFunc(func() { close(f.b.Block) })
	t.Cleanup(release) // a failed test must not leave builds blocked
	f.push(t, "a", sha("a"))
	f.push(t, "b", sha("b"))
	f.push(t, "c", sha("1"))
	waitFor(t, "two builds", func() bool { return len(f.b.Requests()) == 2 })
	time.Sleep(50 * time.Millisecond)
	if n := len(f.b.Requests()); n != 2 {
		t.Fatalf("%d builds with 2 slots", n)
	}
	pv, _ := f.c.Store.PreviewByBranch(f.p.ID, "c")
	first, _ := f.c.Store.ListSlotDeploys(f.p.ID, pv.ID)

	f.push(t, "c", sha("2"))
	waitFor(t, "the queued build cancelled", func() bool {
		d, _ := f.c.Store.GetDeploy(first[0].ID)
		return d.Status == "failed"
	})
	if d, _ := f.c.Store.GetDeploy(first[0].ID); !strings.Contains(d.Error, "superseded by "+sha("2")) {
		t.Fatalf("cancelled deploy = %+v", d)
	}
	waitFor(t, "the check run cancelled", func() bool { return f.run(t, sha("1")).Conclusion == "cancelled" })
	release()
	f.c.wg.Wait()
	reqs := f.b.Requests()
	if len(reqs) != 3 || reqs[2].Ref != "c" || reqs[2].WantCommit != sha("2") {
		t.Fatalf("requests = %+v", reqs)
	}
	if cr := f.run(t, sha("2")); cr.Conclusion != "success" {
		t.Fatalf("newer check run = %+v", cr)
	}
}

func TestFailureCheckRedacted(t *testing.T) {
	f := setup(t)
	f.setEnv(t, store.EnvPreview, "TOKEN", "previewsecret123")
	f.setEnv(t, store.EnvProduction, "PROD", "productionguess9")
	f.b.Output = "step 1\nleaking previewsecret123\nguess productionguess9\n"
	f.b.SetErr(errors.New("exit status 1"))
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	cr := f.run(t, sha("a"))
	if cr.Conclusion != "failure" || !strings.Contains(cr.Summary, "leaking [redacted]") || strings.Contains(cr.Summary, "previewsecret123") {
		t.Fatalf("check run = %+v", cr)
	}
	// Production values are not redacted in a preview's output: a "[redacted]"
	// there would confirm a guessed production secret.
	if !strings.Contains(cr.Summary, "guess productionguess9") || !strings.Contains(cr.Summary, "exit status 1") {
		t.Fatalf("summary:\n%s", cr.Summary)
	}
}

// The check run and the PR comment can be public: a deploy refused for the
// egress policy shows there as the plain sentence only.
func TestPausedDeployOnGitHub(t *testing.T) {
	f := setup(t)
	f.c.Deployer.Egress = func(context.Context) error {
		return errors.New("table inet hanrel_host_egress: run sudo systemctl reload-or-restart hanrel-egress")
	}
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("a")})
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	cr, comments := f.run(t, sha("a")), f.gh.Comments(f.repo, 5)
	if cr.Conclusion != "failure" || !strings.Contains(cr.Summary, deploy.ErrPaused.Error()) || len(comments) != 1 {
		t.Fatalf("check run %+v, comments %q", cr, comments)
	}
	for _, public := range []string{cr.Title, cr.Summary, comments[0]} {
		if strings.Contains(public, "egress") || strings.Contains(public, "systemctl") {
			t.Errorf("public text gives the details away: %s", public)
		}
	}
}

// What an app prints is not for GitHub, where anyone may read it: an app that
// does not come up shows there as a sentence and the way to its output.
func TestFailedStartOnGitHub(t *testing.T) {
	f := setup(t)
	f.c.DashboardURL = "https://api.example.test"
	r := f.c.Deployer.Runner.(*deploytest.Runner)
	r.SetOutput("customer jane@example.org paid 42\n", runtime.Postmortem{Exited: true, Code: 1, After: time.Second})
	r.SetHealthErr(errors.New("container exited before becoming healthy"))
	f.b.Output = "BUILD OUTPUT\nhanrel: running previewSeed\nseeded jane@example.org\n"
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("a")})
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	cr, comments := f.run(t, sha("a")), f.gh.Comments(f.repo, 5)
	if cr.Conclusion != "failure" || len(comments) != 1 {
		t.Fatalf("check run %+v, comments %q", cr, comments)
	}
	for _, public := range []string{cr.Title, cr.Summary, comments[0]} {
		if strings.Contains(public, "jane") || strings.Contains(public, "BUILD OUTPUT") || strings.Contains(public, "127.0.0.1") {
			t.Errorf("the app's output is on GitHub: %s", public)
		}
	}
	ds, err := f.c.Store.ListDeploys(f.p.ID, "", 1)
	if err != nil || len(ds) != 1 {
		t.Fatal(ds, err)
	}
	for _, want := range []string{"the app exited with code 1 after 1.0 s, before it answered on port ", "hanrel logs " + ds[0].ID, "https://api.example.test/projects/" + f.p.Name + "/deploys/" + ds[0].ID} {
		if !strings.Contains(cr.Summary, want) {
			t.Errorf("no %q in:\n%s", want, cr.Summary)
		}
	}
	if log, err := os.ReadFile(deploy.RuntimeLogPath(f.c.Deployer.DataDir, ds[0].ID)); err != nil || !strings.Contains(string(log), "jane@example.org paid 42") {
		t.Errorf("hanrel's own log: %q %v", log, err)
	}
}

// The PR comment says which step failed, as the check run does.
func TestCommentNamesTheFailure(t *testing.T) {
	const noBuild, noStart = "(build failed)", "(built, but it did not start)"
	for _, tc := range []struct {
		name            string
		build, start    error
		multi           bool
		push, checkSays string
	}{
		{"one service, no build", errors.New("exit status 1"), nil, false, noBuild, "Last build log lines:"},
		{"one service, no start", nil, errors.New("unhealthy"), false, noStart, "Built, but it did not start:"},
		{"two services, no build", errors.New("exit status 1"), nil, true, noBuild, "Last build log lines:"},
		{"two services, no start", nil, errors.New("unhealthy"), true, noStart, "Built, but it did not start:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			want := []string{"- This push: " + tc.push + "\n"}
			if tc.multi {
				if _, err := f.c.Store.CreateService(store.Service{ProjectID: f.p.ID, Name: "api", Type: store.TypeWeb}); err != nil {
					t.Fatal(err)
				}
				want = []string{"https://web-git-feat.preview.test (this push: " + tc.push + ")\n", "https://web-api-git-feat.preview.test (this push: " + tc.push + ")\n"}
			}
			f.b.SetErr(tc.build)
			f.c.Deployer.Runner.(*deploytest.Runner).SetHealthErr(tc.start)
			f.handle(t, github.Event{Kind: github.EventPROpen, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("a")})
			f.push(t, "feat", sha("a"))
			f.c.wg.Wait()
			if cr := f.run(t, sha("a")); !strings.Contains(cr.Summary, tc.checkSays) {
				t.Fatalf("check run has no %q:\n%s", tc.checkSays, cr.Summary)
			}
			comments := f.gh.Comments(f.repo, 5)
			if len(comments) != 1 {
				t.Fatalf("comments %q", comments)
			}
			for _, w := range want {
				if !strings.Contains(comments[0], w) {
					t.Errorf("comment has no %q:\n%s", w, comments[0])
				}
			}
		})
	}
}

// Each PR from one branch gets and edits its own comment; a closed PR's
// comment is left alone, and a reopen edits it again.
func TestTwoPRsOneBranch(t *testing.T) {
	f := setup(t)
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("a")})
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 6, Branch: "release", HeadRef: "feat", SHA: sha("a")})
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	count := func(path string) int { return len(f.gh.Calls("POST", path)) }
	if count("/repos/acme/web/issues/5/comments") != 1 || count("/repos/acme/web/issues/6/comments") != 1 {
		t.Fatal("each PR needs exactly one comment")
	}
	edits := func() int { return len(f.gh.Calls("PATCH", "/repos/acme/web/issues/comments/")) }
	if n := edits(); n != 2 {
		t.Fatalf("%d edits after one build, want one per PR", n)
	}
	if c5, c6 := f.gh.Comments(f.repo, 5), f.gh.Comments(f.repo, 6); len(c5) != 1 || len(c6) != 1 || !strings.Contains(c5[0], "Ready") || !strings.Contains(c6[0], "Ready") {
		t.Fatalf("comments: %q %q", c5, c6)
	}

	f.handle(t, github.Event{Kind: github.EventPRClosed, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("a")})
	f.push(t, "feat", sha("b"))
	f.c.wg.Wait()
	if n := edits(); n != 3 {
		t.Fatalf("%d edits, want only PR 6's", n)
	}
	if c5 := f.gh.Comments(f.repo, 5)[0]; strings.Contains(c5, sha("b")) {
		t.Fatal("closed PR's comment edited")
	}
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("b")})
	if count("/repos/acme/web/issues/5/comments") != 1 || !strings.Contains(f.gh.Comments(f.repo, 5)[0], sha("b")) {
		t.Fatal("reopen must edit its own comment, not post a new one")
	}
}

func TestPROpenFromProductionBranch(t *testing.T) {
	f := setup(t)
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 8, Branch: "release", HeadRef: "main", SHA: sha("a")})
	if pvs, _ := f.c.Store.ListPreviews(f.p.ID); len(pvs) != 0 || len(f.gh.Comments(f.repo, 8)) != 0 {
		t.Fatalf("production branch PR made previews %+v", pvs)
	}
}

// A long failed log keeps its newest lines and a closed fence.
func TestFailureSummaryKeepsTail(t *testing.T) {
	f := setup(t)
	f.b.Output = strings.Repeat(strings.Repeat("x", 3000)+"\n", 49) + "LASTLINE\n"
	f.b.SetErr(errors.New("exit status 1"))
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	s := f.run(t, sha("a")).Summary
	if len(s) > maxSummary || !strings.HasSuffix(s, "LASTLINE\n```\n") || !strings.Contains(s, "exit status 1") {
		t.Fatalf("summary: %d bytes, ends %q", len(s), s[max(0, len(s)-40):])
	}
}

// A failed branch preview build is retried when the same commit comes again
// (as production's is); a live one is not rebuilt.
func TestPreviewRetryAfterFailure(t *testing.T) {
	f := setup(t)
	f.b.Err = errors.New("boom")
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	f.b.Err = nil
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	pv, _ := f.c.Store.PreviewByBranch(f.p.ID, "feat")
	if live, err := f.c.Store.LivePreviewDeploy(pv.ID); err != nil || live.Commit != sha("a") || len(f.b.Requests()) != 2 {
		t.Fatalf("retry: live %+v %v, %d builds", live, err, len(f.b.Requests()))
	}
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 2 {
		t.Fatalf("live preview rebuilt: %d builds", n)
	}
}

// Start binds builds to its context before it returns, so an approval that
// comes in as soon as the API serves is cancelled with it; once that context
// ends no build starts.
func TestStartLifecycle(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := f.c.Start(ctx)
	if f.c.lifetime(context.Background()) != ctx {
		t.Fatal("Start returned before binding its context")
	}
	f.forkPR(t, 6, "feat", sha("a"))
	cancel()
	<-done
	if _, err := f.c.Approve(context.Background(), f.p, 6, sha("a"), "token:t1"); err == nil {
		t.Fatal("approved after shutdown")
	}
	f.gh.SetBranch(f.repo, "feat", sha("b"))
	if err := f.c.Handle(context.Background(), github.Event{Kind: github.EventPush, Branch: "feat", SHA: sha("b"), InstallationID: 7, RepoID: 42, Repo: "acme/web"}); err == nil {
		t.Fatal("push queued a build after shutdown")
	}
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 0 {
		t.Fatalf("%d builds after shutdown", n)
	}
}

// primary is the ID of a project's primary service.
func primary(t *testing.T, st *store.Store, projectID string) string {
	t.Helper()
	svc, err := st.PrimaryService(projectID)
	if err != nil {
		t.Fatal(err)
	}
	return svc.ID
}

// A push to the production branch deploys every service, once each.
func TestPushMainDeploysEveryService(t *testing.T) {
	f := setup(t)
	api, err := f.c.Store.CreateService(store.Service{ProjectID: f.p.ID, Name: "api", Type: store.TypeWeb})
	if err != nil {
		t.Fatal(err)
	}
	f.push(t, "main", sha("a"))
	f.c.wg.Wait()
	for _, id := range []string{primary(t, f.c.Store, f.p.ID), api.ID} {
		if live, err := f.c.Store.LiveDeploy(id); err != nil || live.Ref != sha("a") {
			t.Fatalf("service %s: %+v %v", id, live, err)
		}
	}
	f.push(t, "main", sha("a"))
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 2 {
		t.Fatalf("%d builds after a repeated push, want 2", n)
	}
	// A service added later catches up on the next event for the same commit.
	if _, err := f.c.Store.CreateService(store.Service{ProjectID: f.p.ID, Name: "docs", Type: store.TypeWeb}); err != nil {
		t.Fatal(err)
	}
	f.push(t, "main", sha("a"))
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 3 {
		t.Fatalf("%d builds, want 3", n)
	}
}

// One push to a branch builds every service under one check run and one
// comment; the check passes only when all of them are live.
func TestFullStackPreviewReport(t *testing.T) {
	f := setup(t)
	for name, typ := range map[string]string{"docs": store.TypeStatic, "api": store.TypePrivate} {
		if _, err := f.c.Store.CreateService(store.Service{ProjectID: f.p.ID, Name: name, Type: typ}); err != nil {
			t.Fatal(err)
		}
	}
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("a")})
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 3 {
		t.Fatalf("%d builds, want 3", n)
	}
	cr := f.run(t, sha("a"))
	for _, want := range []string{"**web**", "https://web-git-feat.preview.test", "**docs**", "https://web-docs-git-feat.preview.test", "**api**\n\nRunning, no public URL."} {
		if cr.Conclusion != "success" || !strings.Contains(cr.Summary, want) {
			t.Fatalf("check run has no %q: %+v", want, cr)
		}
	}
	pv, _ := f.c.Store.PreviewByBranch(f.p.ID, "feat")
	body := f.c.commentBody(f.p, pv)
	for _, want := range []string{"Status: Ready", "- web: Ready, https://web-git-feat.preview.test", "- docs: Ready, https://web-docs-git-feat.preview.test", "- api: Ready\n"} {
		if !strings.Contains(body, want) {
			t.Fatalf("comment has no %q:\n%s", want, body)
		}
	}
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 3 {
		t.Fatalf("the same push built again: %d", n)
	}

	f.b.SetErr(errors.New("exit status 1"))
	f.push(t, "feat", sha("b"))
	f.c.wg.Wait()
	if cr := f.run(t, sha("b")); cr.Conclusion != "failure" || !strings.Contains(cr.Summary, "**api** failed.") || !strings.Contains(cr.Summary, "**docs** failed.") {
		t.Fatalf("failed check run = %+v", cr)
	}
	if body := f.c.commentBody(f.p, pv); !strings.Contains(body, "Status: Failed") {
		t.Fatalf("comment:\n%s", body)
	}
}

func TestStackStatus(t *testing.T) {
	mk := func(statuses ...string) (out []store.Deploy) {
		for i, s := range statuses {
			out = append(out, store.Deploy{ServiceID: string(rune('a' + i)), Commit: "x", Status: s})
		}
		return out
	}
	for want, stacks := range map[string][][]string{
		"":           {{}},
		"live":       {{"live"}, {"live", "live"}},
		"failed":     {{"live", "failed"}, {"failed", "building"}},
		"building":   {{"live", "starting"}, {"building", "superseded"}, {"superseded", "building"}},
		"superseded": {{"live", "superseded"}, {"superseded", "live"}},
	} {
		for _, st := range stacks {
			if got := stackStatus(mk(st...)); got != want {
				t.Errorf("%v = %q, want %q", st, got, want)
			}
		}
	}
}

// A push to the production branch releases what its hanrel.yaml declares,
// once; a broken file is one failed deploy, retried by the next event.
func TestPushAppliesBlueprint(t *testing.T) {
	f := setup(t)
	f.b.SetFile(sha("a"), "services: [{name: web, type: web}, {name: jobs, type: worker}]")
	f.push(t, "main", sha("a"))
	f.c.wg.Wait()
	jobs, err := f.c.Store.GetService(f.p.ID, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	if live, err := f.c.Store.LiveDeploy(jobs.ID); err != nil || live.Ref != sha("a") {
		t.Fatalf("jobs = %+v %v", live, err)
	}
	f.push(t, "main", sha("a"))
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 2 {
		t.Fatalf("%d builds, want 2", n)
	}

	f.b.SetFile(sha("b"), "nope: 1")
	f.push(t, "main", sha("b"))
	f.c.wg.Wait()
	deps, _ := f.c.Store.ListDeploys(f.p.ID, "", 1)
	if deps[0].Status != "failed" || !strings.Contains(deps[0].Error, "hanrel.yaml") || len(f.b.Requests()) != 2 {
		t.Fatalf("broken file: %+v", deps[0])
	}

	// On a branch it is the check run that says so.
	f.b.SetFile(sha("c"), "nope: 1")
	f.push(t, "feat", sha("c"))
	f.c.wg.Wait()
	if cr := f.run(t, sha("c")); cr.Conclusion != "failure" || !strings.Contains(cr.Summary, "hanrel.yaml") {
		t.Fatalf("check run = %+v", cr)
	}
}
