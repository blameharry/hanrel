package ghsync

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/deploy/deploytest"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
)

func (f fixture) runner() *deploytest.Runner { return f.c.Deployer.Runner.(*deploytest.Runner) }

// audited reports whether the audit log has an entry of actor and action
// whose target contains target.
func (f fixture) audited(t *testing.T, actor, action, target string) bool {
	t.Helper()
	es, err := f.c.Store.ListAudit(store.DefaultTeam, 100)
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(es, func(e store.AuditEntry) bool {
		return e.Actor == actor && e.Action == action && strings.Contains(e.Target, target)
	})
}

func (f fixture) preview(t *testing.T, branch string) store.Preview {
	t.Helper()
	pv, err := f.c.Store.PreviewByBranch(f.p.ID, branch)
	if err != nil {
		t.Fatalf("preview %s: %v", branch, err)
	}
	return pv
}

// gone fails unless no host of preview pv (branch host, any deploy's
// per-push host) is routed or claimed per push and no deploy of it is live
// or holds a container (cleared only once the runner stopped it).
func (f fixture) gone(t *testing.T, pv store.Preview) {
	t.Helper()
	d := f.c.Deployer
	hosts := []string{deploy.PreviewHost(pv.Label, "preview.test")}
	deps, err := f.c.Store.ListSlotDeploys(f.p.ID, pv.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range deps {
		l, _ := deploy.DeployLabel(f.p.Name, x.ID)
		hosts = append(hosts, deploy.PreviewHost(l, "preview.test"))
		if x.Status == "live" || x.ContainerID != "" {
			t.Fatalf("deploy %s still %s with container %q", x.ID, x.Status, x.ContainerID)
		}
		if _, err := f.c.Store.Route(l); err == nil {
			t.Fatalf("per-push claim of %s kept", x.ID)
		}
	}
	for _, h := range hosts {
		if d.Router.Has(h) {
			t.Fatalf("%s still routed", h)
		}
	}
}

func TestBranchDeleteTeardown(t *testing.T) {
	f := setup(t)
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	f.push(t, "feat", sha("b"))
	f.c.wg.Wait()
	pv := f.preview(t, "feat")
	live, err := f.c.Store.LivePreviewDeploy(pv.ID)
	if err != nil {
		t.Fatal(err)
	}
	running := len(f.runner().Running())

	f.gh.DeleteBranch(f.repo, "feat")
	f.handle(t, github.Event{Kind: github.EventBranchDeleted, Branch: "feat"})
	f.gone(t, pv)
	if n := len(f.runner().Running()); n != running-1 {
		t.Fatalf("%d containers running, want %d", n, running-1)
	}
	if !slices.Contains(f.runner().RemovedImages(), live.Image) {
		t.Fatalf("image %s not removed: %v", live.Image, f.runner().RemovedImages())
	}
	if got := f.preview(t, "feat"); got.State != "closed" {
		t.Fatalf("state = %q", got.State)
	}
	if !f.audited(t, "github:unknown", "previews:teardown", "web preview=web-git-feat reason=branch deleted") {
		t.Fatal("teardown not audited")
	}

	// The branch restored at the same commit builds again.
	f.push(t, "feat", sha("b"))
	f.c.wg.Wait()
	if got := f.preview(t, "feat"); got.State != "active" {
		t.Fatalf("restored branch: state %q", got.State)
	}
	if _, err := f.c.Store.LivePreviewDeploy(pv.ID); err != nil {
		t.Fatalf("restored branch not live: %v", err)
	}
}

func TestPRCloseTeardownThenRebuild(t *testing.T) {
	f := setup(t)
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("a")})
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 6, Branch: "main", HeadRef: "feat", SHA: sha("a")})
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	pv := f.preview(t, "feat")

	// Another PR from the branch is still open: the preview stays.
	f.handle(t, github.Event{Kind: github.EventPRClosed, PR: 6, Branch: "main", HeadRef: "feat", SHA: sha("a")})
	if got := f.preview(t, "feat"); got.State != "active" {
		t.Fatalf("closing one of two PRs: state %q", got.State)
	}
	f.handle(t, github.Event{Kind: github.EventPRClosed, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("a")})
	f.gone(t, pv)
	if got := f.preview(t, "feat"); got.State != "closed" {
		t.Fatalf("state = %q", got.State)
	}
	if c := f.gh.Comments(f.repo, 5); len(c) != 1 || c[0] != "Preview removed (PR closed)." {
		t.Fatalf("comment = %q", c)
	}

	f.push(t, "feat", sha("b"))
	f.c.wg.Wait()
	got := f.preview(t, "feat")
	live, err := f.c.Store.LivePreviewDeploy(pv.ID)
	if got.State != "active" || err != nil || live.Commit != sha("b") {
		t.Fatalf("after a new push: state %q live %+v %v", got.State, live, err)
	}
	if !f.c.Deployer.Router.Has(deploy.PreviewHost(pv.Label, "preview.test")) {
		t.Fatal("branch host not routed again")
	}
}

func TestForkPRCloseTeardown(t *testing.T) {
	f := setup(t)
	f.gh.SetPermission(f.repo, "maint", "write")
	f.forkPR(t, 6, "feat", sha("a"))
	f.clickApprove(t, f.lastRun(t, sha("a")), "maint")
	f.c.wg.Wait()
	pv, err := f.c.Store.PreviewByPR(f.p.ID, 6, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Store.LivePreviewDeploy(pv.ID); err != nil {
		t.Fatalf("fork preview not live: %v", err)
	}
	f.gh.ClosePR(f.repo, 6)
	f.handle(t, github.Event{Kind: github.EventPRClosed, PR: 6, Branch: "main", HeadRef: "feat", SHA: sha("a"), Fork: true})
	f.gone(t, pv)
	if pv, _ = f.c.Store.PreviewByPR(f.p.ID, 6, true); pv.State != "closed" {
		t.Fatalf("state = %q", pv.State)
	}
	if c := f.gh.Comments(f.repo, 6); len(c) != 1 || c[0] != "Preview removed (PR closed)." {
		t.Fatalf("comment = %q", c)
	}
}

// Review focus 5: a PR closed while its build runs leaves no container,
// route or image behind once the build ends, even a build that finishes
// instead of stopping when cancelled.
func TestTeardownDuringBuild(t *testing.T) {
	f := setup(t)
	f.b.Block, f.b.Uncancellable = make(chan struct{}), true
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("a")})
	f.push(t, "feat", sha("a"))
	waitFor(t, "the build", func() bool { return len(f.b.Requests()) == 1 })
	pv := f.preview(t, "feat")

	done := make(chan error, 1)
	go func() {
		done <- f.c.Handle(context.Background(), github.Event{Kind: github.EventPRClosed, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("a"),
			InstallationID: 7, RepoID: 42, Repo: "acme/web"})
	}()
	waitFor(t, "the closed state", func() bool {
		got, _ := f.c.Store.PreviewByBranch(f.p.ID, "feat")
		return got.State == "closed"
	})
	close(f.b.Block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.c.wg.Wait()

	f.gone(t, pv)
	if n := len(f.runner().Specs()); n != 0 {
		t.Fatalf("%d containers started", n)
	}
	deps, _ := f.c.Store.ListSlotDeploys(f.p.ID, pv.ID)
	if len(deps) != 1 || deps[0].Status != "failed" || !strings.Contains(deps[0].Error, "preview closed") || deps[0].Image != "" {
		t.Fatalf("deploys = %+v", deps)
	}
	if img := f.b.Requests()[0].ImageTag; !slices.Contains(f.runner().RemovedImages(), img) {
		t.Fatalf("image %s not removed: %v", img, f.runner().RemovedImages())
	}
}

func TestMaxLivePreviews(t *testing.T) {
	f := setup(t)
	f.c.MaxLive = 2
	for i, b := range []string{"one", "two", "three"} {
		f.push(t, b, sha(string(rune('a'+i))))
		f.c.wg.Wait()
	}
	first := f.preview(t, "one")
	if first.State != "stopped" || !f.audited(t, "hanrel", "previews:stop", "preview=web-git-one reason=live preview limit") {
		t.Fatalf("oldest preview state %q, or its stop not audited", first.State)
	}
	f.gone(t, first)
	deps, _ := f.c.Store.ListSlotDeploys(f.p.ID, first.ID)
	if len(deps) != 1 || deps[0].Image != "" {
		t.Fatalf("stopped preview lost its deploy or kept its image: %+v", deps)
	}
	for _, b := range []string{"two", "three"} {
		pv := f.preview(t, b)
		if _, err := f.c.Store.LivePreviewDeploy(pv.ID); pv.State != "active" || err != nil {
			t.Fatalf("%s: state %q, %v", b, pv.State, err)
		}
	}

	// A push to the stopped preview rebuilds it; now "two" is the oldest.
	f.push(t, "one", sha("d"))
	f.c.wg.Wait()
	if got := f.preview(t, "one"); got.State != "active" {
		t.Fatalf("pushed stopped preview: %q", got.State)
	}
	if got := f.preview(t, "two"); got.State != "stopped" {
		t.Fatalf("second oldest: %q", got.State)
	}
}

func TestIdleStop(t *testing.T) {
	f := setup(t)
	f.c.IdleStop = 7 * 24 * time.Hour
	f.push(t, "old", sha("a"))
	f.push(t, "new", sha("b"))
	f.c.wg.Wait()
	for b, ago := range map[string]time.Duration{"old": 8 * 24 * time.Hour, "new": 24 * time.Hour} {
		pv := f.preview(t, b)
		pv.LastPushAt = time.Now().Add(-ago)
		if err := f.c.Store.UpdatePreview(pv); err != nil {
			t.Fatal(err)
		}
	}
	f.c.stopIdle(context.Background())
	old, recent := f.preview(t, "old"), f.preview(t, "new")
	if old.State != "stopped" || recent.State != "active" {
		t.Fatalf("states: old %q new %q", old.State, recent.State)
	}
	f.gone(t, old)
	if _, err := f.c.Store.LivePreviewDeploy(recent.ID); err != nil {
		t.Fatalf("recent preview: %v", err)
	}
}

// The preview of an upload has no branch whose end could close it, so being idle
// does, and the next upload opens it again.
func TestIdleUploadCloses(t *testing.T) {
	f := setup(t)
	f.c.IdleStop = 7 * 24 * time.Hour
	upload := func() store.Preview {
		t.Helper()
		deps, err := f.c.Deployer.PreparePreview(context.Background(), f.p.ID, deploy.PreviewDeploy{Upload: &deploy.Upload{Dir: t.TempDir(), Who: "ana@example.test", WhoID: "u_1"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.c.Deployer.ExecuteUpload(context.Background(), deps[0]); err != nil {
			t.Fatal(err)
		}
		pv, err := f.c.Store.PreviewByID(deps[0].PreviewID)
		if err != nil || pv.State != "active" || !deploy.IsUploadBranch(pv.Branch) {
			t.Fatalf("preview %+v %v", pv, err)
		}
		return pv
	}
	pv := upload()
	f.c.stopIdle(context.Background())
	if got, _ := f.c.Store.PreviewByID(pv.ID); got.State != "active" {
		t.Fatalf("closed at once: %q", got.State)
	}
	pv.LastPushAt = time.Now().Add(-8 * 24 * time.Hour)
	if err := f.c.Store.UpdatePreview(pv); err != nil {
		t.Fatal(err)
	}
	f.c.stopIdle(context.Background())
	if got, _ := f.c.Store.PreviewByID(pv.ID); got.State != "closed" {
		t.Fatalf("idle: %q", got.State)
	}
	f.gone(t, pv)
	if again := upload(); again.ID != pv.ID {
		t.Errorf("another preview: %+v", again)
	}
}

func TestInstallationRemoved(t *testing.T) {
	for _, ev := range []github.Event{
		{Kind: github.EventReposRemoved, RepoIDs: []int64{42}},
		{Kind: github.EventInstallGone},
	} {
		t.Run(string(ev.Kind), func(t *testing.T) {
			f := setup(t)
			f.push(t, "main", sha("a"))
			f.push(t, "feat", sha("b"))
			f.c.wg.Wait()
			pv := f.preview(t, "feat")
			f.handle(t, ev)
			f.gone(t, pv)
			if got := f.preview(t, "feat"); got.State != "closed" {
				t.Fatalf("state %q", got.State)
			}
			p, err := f.c.Store.ProjectByID(f.p.ID)
			if err != nil || p.GitHubRepoID != 0 || p.InstallationID != 0 {
				t.Fatalf("project still linked: %+v %v", p, err)
			}
			if _, err := f.c.Store.LiveDeploy(primary(t, f.c.Store, f.p.ID)); err != nil {
				t.Fatalf("production touched: %v", err)
			}
			if !f.audited(t, "github:unknown", "previews:teardown", "web preview=web-git-feat") || !f.audited(t, "github:unknown", "github:unlink", "web repo=acme/web") {
				t.Fatal("teardown or unlink not audited")
			}
		})
	}
}

// Another installation's removal events touch nothing.
func TestInstallationRemovedOtherInstallation(t *testing.T) {
	f := setup(t)
	f.push(t, "feat", sha("b"))
	f.c.wg.Wait()
	// Installation 8 is bound, to another team, so its events are acted on.
	teamB, err := f.c.Store.CreateTeam("b")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.c.Store.AssignInstallation(8, teamB, "other"); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Handle(context.Background(), github.Event{Kind: github.EventInstallGone, InstallationID: 8}); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Handle(context.Background(), github.Event{Kind: github.EventReposRemoved, InstallationID: 8, RepoIDs: []int64{42}}); err != nil {
		t.Fatal(err)
	}
	if got := f.preview(t, "feat"); got.State != "active" {
		t.Fatalf("state %q", got.State)
	}
	if p, _ := f.c.Store.ProjectByID(f.p.ID); p.GitHubRepoID != 42 {
		t.Fatalf("unlinked: %+v", p)
	}
}

func TestInstallationSuspended(t *testing.T) {
	f := setup(t)
	f.handle(t, github.Event{Kind: github.EventInstallSuspended})
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 0 {
		t.Fatalf("%d builds while suspended", n)
	}
	if _, err := f.c.Token(context.Background(), f.p); err == nil {
		t.Fatal("token minted while suspended")
	}
	f.handle(t, github.Event{Kind: github.EventInstallUnsuspended})
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 1 {
		t.Fatalf("%d builds after unsuspend", n)
	}
	if !f.audited(t, "github:unknown", "github:suspend", "installation=7") || !f.audited(t, "github:unknown", "github:unsuspend", "installation=7") {
		t.Fatal("suspension not audited")
	}
}

// A branch delete GitHub does not confirm tears nothing down: the branch
// still exists (a shifted listing, or deleted and pushed again), or GitHub
// failed to answer (the event fails and is retried by the next reconcile).
func TestBranchDeleteConfirmed(t *testing.T) {
	f := setup(t)
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	pv := f.preview(t, "feat")
	f.handle(t, github.Event{Kind: github.EventBranchDeleted, Branch: "feat"})
	f.gh.FailNext("GET", "/repos/acme/web/branches/feat", 500)
	err := f.c.Handle(context.Background(), github.Event{Kind: github.EventBranchDeleted, Branch: "feat", InstallationID: 7, RepoID: 42, Repo: "acme/web"})
	if err == nil {
		t.Fatal("a GitHub failure was not returned")
	}
	if got := f.preview(t, "feat"); got.State != "active" || got.HeadSHA != sha("a") {
		t.Fatalf("preview = %+v", got)
	}
	if _, err := f.c.Store.LivePreviewDeploy(pv.ID); err != nil {
		t.Fatalf("not live: %v", err)
	}
	if f.audited(t, "github:unknown", "previews:teardown", "web-git-feat") {
		t.Fatal("teardown audited")
	}
}

// A project being deleted takes no events, and its open PRs are told.
func TestProjectGone(t *testing.T) {
	f := setup(t)
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 5, Branch: "main", HeadRef: "feat", SHA: sha("a")})
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	_, saved, err := f.c.Store.CreateToken(store.Token{TeamID: f.p.TeamID, Actions: []string{store.AdminAction}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.c.Store.BeginDeleteProject(store.Actor{TokenID: saved.ID, TeamID: f.p.TeamID, Role: store.RoleOwner}, f.p.ID, true); err != nil {
		t.Fatal(err)
	}
	n := len(f.b.Requests())
	f.push(t, "feat", sha("b"))
	f.push(t, "main", sha("c"))
	f.c.wg.Wait()
	if got := len(f.b.Requests()); got != n {
		t.Errorf("%d builds of a project being deleted", got-n)
	}
	if ok, err := f.c.mayPoll(mustProject(t, f)); ok || err != nil {
		t.Errorf("polled: %v %v", ok, err)
	}
	f.c.ProjectGone(t.Context(), mustProject(t, f))
	if c := f.gh.Comments(f.repo, 5); len(c) != 1 || c[0] != goneComment {
		t.Errorf("comment = %q", c)
	}
}

func mustProject(t *testing.T, f fixture) store.Project {
	t.Helper()
	p, err := f.c.Store.ProjectByID(f.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A preview closed by hand while it built, or after its build failed, stays
// closed: the listing every ten minutes reports the same commit once more, which
// is no push. A new commit makes it again.
func TestClosedByHandStaysClosed(t *testing.T) {
	f := setup(t)
	f.c.Deployer.Builder.(*deploytest.Builder).SetErr(context.Canceled)
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	f.c.Deployer.Builder.(*deploytest.Builder).SetErr(nil)
	pv := f.preview(t, "feat")
	if err := f.c.Deployer.TeardownPreview(t.Context(), pv.ID); err != nil {
		t.Fatal(err)
	}
	for _, polled := range []bool{true, false} {
		f.handle(t, github.Event{Kind: github.EventPush, Branch: "feat", SHA: sha("a"), Polled: polled})
		f.c.wg.Wait()
		if got := f.preview(t, "feat"); got.State != "closed" {
			t.Fatalf("polled %v: the same commit made it %s", polled, got.State)
		}
	}
	f.push(t, "feat", sha("b"))
	f.c.wg.Wait()
	if got := f.preview(t, "feat"); got.State != "active" {
		t.Fatalf("a push: %s", got.State)
	}
}

// The comment of an open PR says that its preview was closed by hand.
func TestClosedByHandComment(t *testing.T) {
	f := setup(t)
	f.push(t, "feat", sha("a"))
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 5, HeadRef: "feat", SHA: sha("a")})
	f.c.wg.Wait()
	pv := f.preview(t, "feat")
	if err := f.c.Deployer.TeardownPreview(t.Context(), pv.ID); err != nil {
		t.Fatal(err)
	}
	f.c.PreviewClosed(t.Context(), f.p, pv)
	if got := f.gh.Comments(f.repo, 5); len(got) != 1 || !strings.Contains(got[0], "Removed; a push rebuilds it") {
		t.Fatalf("%q", got)
	}
}
