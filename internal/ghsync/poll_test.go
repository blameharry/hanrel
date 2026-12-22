package ghsync

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
)

func TestDiff(t *testing.T) {
	a, b := sha("a"), sha("b")
	same := pullState{SHA: a, Ref: "feat"}
	fork := pullState{SHA: a, Ref: "patch", Fork: true}
	cases := []struct {
		name       string
		oldB, newB map[string]string
		oldP, newP map[int]pullState
		want       []github.Event
	}{
		{"nothing", map[string]string{"main": a}, map[string]string{"main": a}, map[int]pullState{5: same}, map[int]pullState{5: same}, nil},
		{"new branch", map[string]string{}, map[string]string{"feat": a},
			nil, nil, []github.Event{{Kind: github.EventPush, Branch: "feat", SHA: a}}},
		{"moved branch", map[string]string{"feat": a}, map[string]string{"feat": b},
			nil, nil, []github.Event{{Kind: github.EventPush, Branch: "feat", SHA: b}}},
		{"deleted branch", map[string]string{"feat": a}, map[string]string{},
			nil, nil, []github.Event{{Kind: github.EventBranchDeleted, Branch: "feat"}}},
		{"new same repo PR", nil, nil, map[int]pullState{}, map[int]pullState{5: same},
			[]github.Event{{Kind: github.EventPROpen, PR: 5, HeadRef: "feat", SHA: a}}},
		{"new fork PR", nil, nil, map[int]pullState{}, map[int]pullState{9: fork},
			[]github.Event{{Kind: github.EventPROpen, PR: 9, HeadRef: "patch", SHA: a, Fork: true}}},
		{"fork head change", nil, nil, map[int]pullState{9: fork}, map[int]pullState{9: {SHA: b, Ref: "patch", Fork: true}},
			[]github.Event{{Kind: github.EventPROpen, PR: 9, HeadRef: "patch", SHA: b, Fork: true}}},
		{"closed PR", nil, nil, map[int]pullState{5: same, 9: fork}, map[int]pullState{},
			[]github.Event{{Kind: github.EventPRClosed, PR: 5, HeadRef: "feat", SHA: a}, {Kind: github.EventPRClosed, PR: 9, HeadRef: "patch", SHA: a, Fork: true}}},
		{"order: push, open, close, delete",
			map[string]string{"old": a, "feat": a}, map[string]string{"feat": b, "new": a},
			map[int]pullState{5: same}, map[int]pullState{9: fork},
			[]github.Event{
				{Kind: github.EventPush, Branch: "feat", SHA: b}, {Kind: github.EventPush, Branch: "new", SHA: a},
				{Kind: github.EventPROpen, PR: 9, HeadRef: "patch", SHA: a, Fork: true},
				{Kind: github.EventPRClosed, PR: 5, HeadRef: "feat", SHA: a},
				{Kind: github.EventBranchDeleted, Branch: "old"},
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := diff(tc.oldB, tc.newB, tc.oldP, tc.newP); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("diff =\n%+v\nwant\n%+v", got, tc.want)
			}
		})
	}
}

// reconcile runs Reconcile and handles its events, as Run would.
func (f fixture) reconcile(t *testing.T) []github.Event {
	t.Helper()
	evs, err := f.c.Reconcile(context.Background(), f.p)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.InstallationID != 7 || ev.RepoID != 42 || ev.Repo != "acme/web" {
			t.Fatalf("event not scoped to the project's repo: %+v", ev)
		}
		if err := f.c.Handle(context.Background(), ev); err != nil {
			t.Fatalf("handle %s: %v", ev.Kind, err)
		}
	}
	f.c.wg.Wait()
	return evs
}

func TestReconcileETag(t *testing.T) {
	f := setup(t)
	f.gh.SetBranch(f.repo, "main", sha("1"))
	if evs := f.reconcile(t); len(evs) != 0 { // the first listing only records
		t.Fatalf("seed events = %+v", evs)
	}
	f.gh.SetBranch(f.repo, "feat", sha("a"))
	if evs := f.reconcile(t); len(evs) != 1 || evs[0].Kind != github.EventPush {
		t.Fatalf("events = %+v", evs)
	}
	builds := len(f.b.Requests())
	n := len(f.gh.Calls("GET", "/repos/acme/web/branches"))

	if evs := f.reconcile(t); len(evs) != 0 {
		t.Fatalf("unchanged repo gave events %+v", evs)
	}
	if got := len(f.b.Requests()); got != builds {
		t.Fatalf("unchanged repo built: %d builds, want %d", got, builds)
	}
	for _, path := range []string{"/repos/acme/web/branches", "/repos/acme/web/pulls"} {
		calls := f.gh.Calls("GET", path)
		last := calls[len(calls)-1]
		if last.Path != path || last.IfNoneMatch == "" {
			t.Fatalf("last %s call sent no If-None-Match: %+v", path, last)
		}
	}
	if got := len(f.gh.Calls("GET", "/repos/acme/web/branches")); got != n+1 {
		t.Fatalf("%d branch list calls, want %d (one revalidated page)", got, n+1)
	}
}

// state is what a scenario leaves behind, without ids that differ between
// runs (deploy ids, check run ids).
func (f fixture) state(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	pvs, err := f.c.Store.ListPreviews(f.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, pv := range pvs {
		live := ""
		if d, err := f.c.Store.LivePreviewDeploy(pv.ID); err == nil {
			live = d.Commit
		}
		prs, _ := f.c.Store.PreviewPRs(pv.ID)
		routed := f.c.Deployer.Router.Has(deploy.PreviewHost(pv.Label, "preview.test"))
		fmt.Fprintf(&b, "preview %s branch=%s pr=%d fork=%v state=%s head=%s approved=%q live=%s routed=%v prs=%+v\n",
			pv.Label, pv.Branch, pv.PR, pv.Fork, pv.State, pv.HeadSHA, pv.ApprovedSHA, live, routed, prs)
	}
	for _, cr := range f.gh.CheckRuns(f.repo) {
		fmt.Fprintf(&b, "check %s %s %s %s %q\n", cr.Name, cr.HeadSHA, cr.Status, cr.Conclusion, cr.Title)
	}
	for _, pr := range []int{5, 9} {
		cs := f.gh.Comments(f.repo, pr)
		fmt.Fprintf(&b, "comments %d: %d", pr, len(cs))
		if len(cs) > 0 {
			fmt.Fprintf(&b, " removed=%v", cs[len(cs)-1] == removedComment)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "builds %d\n", len(f.b.Requests()))
	return b.String()
}

// The same history driven by webhooks and by polling ends in the same
// previews, routes, check runs and comments, and polling never approves a
// fork PR.
func TestReconcileMatchesWebhook(t *testing.T) {
	samePR := github.Pull{Number: 5, HeadSHA: sha("a"), HeadRef: "feat", HeadRepoID: 42, BaseRepoID: 42, User: "dev"}
	forkPR := github.Pull{Number: 9, HeadSHA: sha("c"), HeadRef: "patch", HeadRepoID: 99, BaseRepoID: 42, Fork: true, User: "outsider"}
	moved := samePR
	moved.HeadSHA = sha("b")
	steps := []struct {
		change func(f fixture)
		hook   github.Event
	}{
		{func(f fixture) { f.gh.SetBranch(f.repo, "feat", sha("a")) }, github.Event{Kind: github.EventPush, Branch: "feat", SHA: sha("a")}},
		{func(f fixture) { f.gh.OpenPR(f.repo, samePR) }, github.Event{Kind: github.EventPROpen, PR: 5, HeadRef: "feat", SHA: sha("a")}},
		{func(f fixture) { f.gh.OpenPR(f.repo, forkPR) }, github.Event{Kind: github.EventPROpen, PR: 9, HeadRef: "patch", SHA: sha("c"), Fork: true}},
		{func(f fixture) { f.gh.SetBranch(f.repo, "feat", sha("b")); f.gh.OpenPR(f.repo, moved) }, github.Event{Kind: github.EventPush, Branch: "feat", SHA: sha("b")}},
		{func(f fixture) { f.gh.ClosePR(f.repo, 5) }, github.Event{Kind: github.EventPRClosed, PR: 5, HeadRef: "feat", SHA: sha("b")}},
		{func(f fixture) { f.gh.DeleteBranch(f.repo, "feat") }, github.Event{Kind: github.EventBranchDeleted, Branch: "feat"}},
	}
	hooks, polls := setup(t), setup(t)
	for _, f := range []fixture{hooks, polls} {
		f.gh.SetBranch(f.repo, "main", sha("1"))
	}
	polls.reconcile(t) // seed
	for i, s := range steps {
		s.change(hooks)
		hooks.handle(t, s.hook)
		hooks.c.wg.Wait()
		s.change(polls)
		polls.reconcile(t)
		if h, p := hooks.state(t), polls.state(t); h != p {
			t.Fatalf("step %d: webhooks left\n%s\npolling left\n%s", i, h, p)
		}
	}
	// Both ended with the fork PR gated, never approved or built.
	pv, err := polls.c.Store.PreviewByPR(polls.p.ID, 9, true)
	if err != nil || pv.ApprovedSHA != "" || pv.HeadSHA != sha("c") {
		t.Fatalf("fork preview = %+v %v", pv, err)
	}
	if run := polls.lastRun(t, sha("c")); run.Conclusion != "action_required" {
		t.Fatalf("fork check run = %+v", run)
	}
	for _, r := range polls.b.Requests() {
		if r.Ref == sha("c") {
			t.Fatalf("fork commit built: %+v", r)
		}
	}
}

// A stale listing cannot deploy an old commit: the push it synthesises
// still goes through Handle's branch head check.
func TestReconcileStaleHeadSkipped(t *testing.T) {
	f := setup(t)
	f.reconcile(t)
	f.gh.SetBranch(f.repo, "feat", sha("a"))
	evs, err := f.c.Reconcile(context.Background(), f.p)
	if err != nil || len(evs) != 1 {
		t.Fatalf("events = %+v %v", evs, err)
	}
	f.gh.SetBranch(f.repo, "feat", sha("b")) // moved before the event is handled
	f.handle(t, evs[0])
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 0 {
		t.Fatalf("stale commit built: %+v", f.b.Requests())
	}
}

// fakeClock is Poll's time.After: each wait is recorded and fires only when
// the test ticks.
type fakeClock struct {
	waits chan time.Duration
	fire  chan time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{waits: make(chan time.Duration, 16), fire: make(chan time.Time)}
}

func (k *fakeClock) after(d time.Duration) <-chan time.Time {
	k.waits <- d
	return k.fire
}

// startPoll runs Run and Poll on f with a fake clock until the test ends.
func startPoll(t *testing.T, f fixture, interval time.Duration) *fakeClock {
	t.Helper()
	k := newFakeClock()
	f.c.after = k.after
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	go func() { f.c.Run(ctx); done <- struct{}{} }()
	go func() { f.c.Poll(ctx, interval); done <- struct{}{} }()
	t.Cleanup(func() { cancel(); <-done; <-done })
	return k
}

// cycle lets one poll cycle run and returns the wait Poll asks for after it.
func (k *fakeClock) cycle(t *testing.T) time.Duration {
	t.Helper()
	k.fire <- time.Now()
	select {
	case d := <-k.waits:
		return d
	case <-time.After(10 * time.Second):
		t.Fatal("poll cycle did not finish")
		return 0
	}
}

func TestPollIntervalHonoursHeader(t *testing.T) {
	f := setup(t)
	f.gh.SetPollInterval(90)
	k := startPoll(t, f, 30*time.Second)
	if d := <-k.waits; d != 0 {
		t.Fatalf("first wait %s, want 0 (reconcile at startup)", d)
	}
	if d := k.cycle(t); d != 90*time.Second {
		t.Fatalf("wait after X-Poll-Interval 90 = %s", d)
	}
	f.gh.SetPollInterval(5)
	if d := k.cycle(t); d != 30*time.Second {
		t.Fatalf("wait after X-Poll-Interval 5 = %s, want the 30 s interval", d)
	}
}

func TestPollWebhookModeEveryTenMinutes(t *testing.T) {
	f := setup(t)
	k := startPoll(t, f, 0)
	<-k.waits
	f.gh.SetPollInterval(0)
	if d := k.cycle(t); d != 10*time.Minute {
		t.Fatalf("webhook mode wait = %s", d)
	}
}

// A rate limited cycle backs off, doubling up to 15 minutes, and a good
// cycle resets the wait.
func TestPollBacksOffOnRateLimit(t *testing.T) {
	f := setup(t)
	f.gh.SetPollInterval(0)
	k := startPoll(t, f, 10*time.Second)
	<-k.waits
	k.cycle(t) // seed
	var got []time.Duration
	for range 8 {
		f.gh.FailNext("GET", "/app/installations", http.StatusTooManyRequests)
		got = append(got, k.cycle(t))
	}
	want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 320 * time.Second, 640 * time.Second, 15 * time.Minute}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("backoff waits = %v, want %v", got, want)
	}
	if d := k.cycle(t); d != 10*time.Second {
		t.Fatalf("good cycle waited %s", d)
	}
	f.gh.FailNext("GET", "/repos/acme/web/branches", http.StatusForbidden)
	if d := k.cycle(t); d != 10*time.Second {
		t.Fatalf("first 403 after recovery waited %s", d)
	}
	f.gh.FailNext("GET", "/repos/acme/web/pulls", http.StatusForbidden)
	if d := k.cycle(t); d != 20*time.Second {
		t.Fatalf("second 403 waited %s", d)
	}
}

// Poll feeds Run's queue: a moved branch is built through Handle.
func TestPollBuildsMovedBranch(t *testing.T) {
	f := setup(t)
	f.gh.SetPollInterval(0)
	k := startPoll(t, f, 10*time.Second)
	<-k.waits
	k.cycle(t) // seed
	f.gh.SetBranch(f.repo, "feat", sha("a"))
	k.cycle(t)
	waitFor(t, "preview build", func() bool {
		pv, err := f.c.Store.PreviewByBranch(f.p.ID, "feat")
		if err != nil {
			return false
		}
		_, err = f.c.Store.LivePreviewDeploy(pv.ID)
		return err == nil
	})
}

// Suspended installations are not listed, and GitHub's suspension or
// removal of an installation reaches the store as the webhook would.
func TestPollInstallations(t *testing.T) {
	f := setup(t)
	f.gh.SetPollInterval(0)
	k := startPoll(t, f, 10*time.Second)
	<-k.waits
	k.cycle(t)

	f.gh.Suspend(7, true)
	k.cycle(t)
	waitFor(t, "suspension recorded", func() bool {
		on, _ := f.c.Store.InstallationSuspended(7)
		return on
	})
	before := len(f.gh.Calls("GET", "/repos/acme/web/branches"))
	f.gh.SetBranch(f.repo, "feat", sha("a"))
	k.cycle(t)
	if n := len(f.gh.Calls("GET", "/repos/acme/web/branches")); n != before {
		t.Fatalf("suspended installation's repo was listed (%d calls, want %d)", n, before)
	}

	f.gh.Suspend(7, false)
	k.cycle(t)
	waitFor(t, "unsuspension recorded", func() bool {
		on, _ := f.c.Store.InstallationSuspended(7)
		return !on
	})

	// An installation bound here that GitHub no longer lists is gone: its
	// projects are unlinked.
	if _, _, err := f.c.Store.AssignInstallation(8, store.DefaultTeam, "gone"); err != nil {
		t.Fatal(err)
	}
	other, err := f.c.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "other", RepoURL: "https://github.com/gone/other", Branch: "main", Port: 3000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Store.LinkRepo(store.DefaultTeam, other.ID, github.Repo{ID: 77, Owner: "gone", Name: "other", Installation: 8}, false); err != nil {
		t.Fatal(err)
	}
	k.cycle(t)
	waitFor(t, "gone installation unlinked", func() bool {
		p, err := f.c.Store.GetProject(store.DefaultTeam, other.ID)
		return err == nil && p.GitHubRepoID == 0
	})
	if p, err := f.c.Store.GetProject(store.DefaultTeam, f.p.ID); err != nil || p.GitHubRepoID != 42 {
		t.Fatalf("listed installation's project = %+v %v", p, err)
	}
}

// The poll loop prunes webhook delivery ids older than 30 days and keeps
// newer ones.
func TestPollPrunesDeliveries(t *testing.T) {
	f := setup(t)
	for _, id := range []string{"old", "new"} {
		if _, err := f.c.Store.RecordDelivery(id); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(f.dir, "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`UPDATE github_deliveries SET received_at = ? WHERE id = 'old'`, time.Now().Add(-31*24*time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	k := startPoll(t, f, 10*time.Second)
	<-k.waits
	k.cycle(t)
	for id, want := range map[string]bool{"old": true, "new": false} {
		if fresh, err := f.c.Store.RecordDelivery(id); err != nil || fresh != want {
			t.Fatalf("delivery %s fresh = %v %v, want %v", id, fresh, err, want)
		}
	}
}
