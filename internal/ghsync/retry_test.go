package ghsync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
)

// hook is a webhook event of the fixture's repo.
func hook(ev github.Event) github.Event {
	ev.InstallationID, ev.RepoID, ev.Repo = 7, 42, "acme/web"
	return ev
}

func (f fixture) isLive(branch string) bool {
	pv, err := f.c.Store.PreviewByBranch(f.p.ID, branch)
	if err != nil {
		return false
	}
	_, err = f.c.Store.LivePreviewDeploy(pv.ID)
	return err == nil
}

// A polled push and a polled PR close that GitHub's API failed are found
// again by the next cycle, though neither listing changed in between.
func TestPollRetriesFailedEvents(t *testing.T) {
	f := setup(t)
	f.gh.SetPollInterval(0)
	f.gh.OpenPR(f.repo, github.Pull{Number: 5, HeadSHA: sha("a"), HeadRef: "feat", HeadRepoID: 42, BaseRepoID: 42})
	k := startPoll(t, f, 10*time.Second)
	<-k.waits
	k.cycle(t) // seed

	f.gh.SetBranch(f.repo, "feat", sha("a"))
	f.gh.FailNext("GET", "/repos/acme/web/branches/feat", http.StatusBadGateway)
	k.cycle(t)
	if n := len(f.b.Requests()); n != 0 {
		t.Fatalf("%d builds though the head check failed", n)
	}
	k.cycle(t)
	waitFor(t, "the retried push", func() bool { return f.isLive("feat") })

	f.gh.ClosePR(f.repo, 5)
	f.gh.FailNext("GET", "/repos/acme/web/pulls/5", http.StatusBadGateway)
	k.cycle(t)
	if pv := f.preview(t, "feat"); pv.State != "active" {
		t.Fatalf("torn down without GitHub's answer: %s", pv.State)
	}
	k.cycle(t)
	if pv := f.preview(t, "feat"); pv.State != "closed" {
		t.Fatalf("the PR close was lost: preview %s", pv.State)
	}
}

// A rate limit hit while handling one event keeps that event and those after
// it, and backs the poll off.
func TestPollRateLimitedEvent(t *testing.T) {
	f := setup(t)
	f.gh.SetPollInterval(0)
	k := startPoll(t, f, 10*time.Second)
	<-k.waits
	k.cycle(t)
	f.gh.SetBranch(f.repo, "one", sha("a"))
	f.gh.SetBranch(f.repo, "two", sha("b"))
	f.gh.FailNext("GET", "/repos/acme/web/branches/one", http.StatusForbidden) // Retry-After: 60
	if d := k.cycle(t); d != time.Minute {
		t.Fatalf("waited %s, want GitHub's 60 s", d)
	}
	k.cycle(t)
	waitFor(t, "both pushes", func() bool { return f.isLive("one") && f.isLive("two") })
}

// Events found but not handled when hanrel stops are found again.
func TestPollStoppedBeforeHandling(t *testing.T) {
	f := setup(t)
	f.c.init() // as Poll does
	f.reconcile(t)
	f.gh.SetBranch(f.repo, "feat", sha("a"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := f.c.cycle(ctx, false); done <- err }() // no Start: nothing handles events
	waitFor(t, "the listing", func() bool { return len(f.gh.Calls("GET", "/repos/acme/web/pulls")) == 2 })
	cancel()
	<-done
	if evs, err := f.c.Reconcile(context.Background(), f.p); err != nil || len(evs) != 1 || evs[0].SHA != sha("a") {
		t.Fatalf("after a stop: %+v %v", evs, err)
	}
}

// A listing with more changes than the queue holds leaves room for webhooks.
func TestPollLeavesWebhookQueueFree(t *testing.T) {
	f := setup(t)
	f.c.init() // as Poll does
	f.reconcile(t)
	for i := range queueSize + 10 {
		f.gh.SetBranch(f.repo, fmt.Sprintf("b%d", i), sha("a"))
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _, _ = f.c.cycle(ctx, false); close(done) }()
	waitFor(t, "the listing", func() bool { return len(f.gh.Calls("GET", "/repos/acme/web/pulls")) == 2 })
	time.Sleep(50 * time.Millisecond) // let the cycle offer its events
	if !f.c.Enqueue(hook(github.Event{Kind: github.EventPush, Branch: "x", SHA: sha("a")})) {
		t.Error("polled events filled the webhook queue")
	}
	cancel()
	<-done
}

// A webhook event GitHub's API failed is retried; a refusal is not.
func TestWebhookEventRetried(t *testing.T) {
	f := setup(t)
	f.c.retryIn = time.Millisecond
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	ctx, cancel := context.WithCancel(context.Background())
	done := f.c.Start(ctx)
	defer func() { cancel(); <-done }()

	f.gh.FailNext("GET", "/repos/acme/web/pulls/5", http.StatusBadGateway)
	f.c.Enqueue(hook(github.Event{Kind: github.EventPRClosed, PR: 5, HeadRef: "feat", SHA: sha("a")}))
	waitFor(t, "the retried close", func() bool { return f.preview(t, "feat").State == "closed" })

	f.gh.FailNextHeader("GET", "/repos/acme/web/pulls/6", http.StatusForbidden, http.Header{})
	f.c.Enqueue(hook(github.Event{Kind: github.EventPRClosed, PR: 6, HeadRef: "feat", SHA: sha("a")}))
	waitFor(t, "the refused close", func() bool { return len(f.gh.Calls("GET", "/repos/acme/web/pulls/6")) == 1 })
	time.Sleep(50 * time.Millisecond)
	if n := len(f.gh.Calls("GET", "/repos/acme/web/pulls/6")); n != 1 {
		t.Fatalf("a permission 403 was tried %d times", n)
	}
}

// A late or replayed "opened" of a PR closed since does not mark it open.
func TestLatePROpenIgnored(t *testing.T) {
	f := setup(t)
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	f.gh.OpenPR(f.repo, github.Pull{Number: 5, HeadSHA: sha("a"), HeadRef: "feat", HeadRepoID: 42, BaseRepoID: 42, State: "closed"})
	f.handle(t, github.Event{Kind: github.EventPROpen, PR: 5, HeadRef: "feat", SHA: sha("a")})
	if prs, err := f.c.Store.PreviewPRs(f.preview(t, "feat").ID); err != nil || len(prs) != 0 || len(f.gh.Comments(f.repo, 5)) != 0 {
		t.Fatalf("closed PR recorded: %+v %v", prs, err)
	}
}

// The full listing notices a rename nobody reported, even when the old name
// belongs to another repo by now, and builds clone the new URL.
func TestPollFollowsRename(t *testing.T) {
	f := setup(t)
	f.gh.SetPollInterval(0)
	f.gh.Rename(f.repo, "acme", "shop")
	f.gh.AddRepo("acme", "web", 43, 7)
	k := startPoll(t, f, 10*time.Second)
	<-k.waits
	k.cycle(t)
	p, err := f.c.Store.ProjectByID(f.p.ID)
	if err != nil || p.GitHubRepo != "acme/shop" || p.RepoURL != "https://github.com/acme/shop" {
		t.Fatalf("after the rename: %+v %v", p, err)
	}
	f.gh.SetBranch(f.repo, "feat", sha("a"))
	k.cycle(t)
	waitFor(t, "a build", func() bool { return len(f.b.Requests()) == 1 })
	if u := f.b.Requests()[0].RepoURL; u != "https://github.com/acme/shop" {
		t.Fatalf("cloned %s", u)
	}
}

// Reassigning an installation tears down the previews of the team that lost
// it, and leaves its production and another team's projects alone.
func TestReassignTearsDownPreviews(t *testing.T) {
	f := setup(t)
	f.push(t, "main", sha("a"))
	f.push(t, "feat", sha("b"))
	f.c.wg.Wait()
	pv := f.preview(t, "feat")
	teamB, err := f.c.Store.CreateTeam("b")
	if err != nil {
		t.Fatal(err)
	}
	running := len(f.runner().Running())

	// Assigned to the team that has it: nothing changes.
	if _, n, err := f.c.Reassign(context.Background(), 7, store.DefaultTeam, "acme"); err != nil || n != 0 || !f.isLive("feat") {
		t.Fatalf("same team: %d unlinked, %v", n, err)
	}
	prev, n, err := f.c.Reassign(context.Background(), 7, teamB, "acme")
	if err != nil || prev != store.DefaultTeam || n != 1 {
		t.Fatalf("reassign: %q %d %v", prev, n, err)
	}
	f.gone(t, pv)
	if got := f.preview(t, "feat"); got.State != "closed" {
		t.Fatalf("preview still %s", got.State)
	}
	if got := len(f.runner().Running()); got != running-1 {
		t.Fatalf("%d containers running, want only production's %d", got, running-1)
	}
	if !f.audited(t, "box owner", "previews:teardown", "reason=installation reassigned") {
		t.Fatal("teardown not audited")
	}
}

// An approval that read the project before its installation went away (or
// went to another team) does not bring the fork preview back.
func TestApproveAfterUnlink(t *testing.T) {
	for name, unlink := range map[string]func(*testing.T, fixture){
		"uninstalled": func(t *testing.T, f fixture) { f.handle(t, github.Event{Kind: github.EventInstallGone}) },
		"reassigned": func(t *testing.T, f fixture) {
			teamB, err := f.c.Store.CreateTeam("b")
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.c.Reassign(context.Background(), 7, teamB, "acme"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.forkPR(t, 6, "feat", sha("a"))
			unlink(t, f)
			calls := len(f.gh.Calls("GET", "/repos/acme/web/pulls/6"))
			if _, err := f.c.Approve(context.Background(), f.p, 6, sha("a"), "token:t1"); !errors.Is(err, ErrUnlinked) {
				t.Fatalf("approve = %v, want ErrUnlinked", err)
			}
			f.c.wg.Wait()
			pv, err := f.c.Store.PreviewByPR(f.p.ID, 6, true)
			if err != nil || pv.State != "closed" || len(f.b.Requests()) != 0 {
				t.Fatalf("preview %+v %v, %d builds", pv, err, len(f.b.Requests()))
			}
			if n := len(f.gh.Calls("GET", "/repos/acme/web/pulls/6")); n != calls {
				t.Fatal("used an installation the team no longer has")
			}
		})
	}
}

// A refused click on a replaced check run has no PR number to show (GitHub
// names none for forks), so the run is left as it is.
func TestForkRefusalNamesNoPRZero(t *testing.T) {
	f := setup(t)
	f.gh.SetPermission(f.repo, "reader", "read")
	f.forkPR(t, 6, "feat", sha("a"))
	old := f.run(t, sha("a"))
	f.forkPR(t, 6, "feat", sha("b"))
	f.clickApprove(t, old, "reader")
	if s := f.run(t, sha("a")).Summary; strings.Contains(s, "approve web 0") {
		t.Fatalf("summary: %s", s)
	}
}
