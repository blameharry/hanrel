package ghsync

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
)

// entries runs do, waits for its builds and returns the entries it left, oldest
// first.
func (f fixture) entries(t *testing.T, do func()) []store.AuditEntry {
	t.Helper()
	list := func() []store.AuditEntry {
		es, err := f.c.Store.ListAudit(store.DefaultTeam, 500)
		if err != nil {
			t.Fatal(err)
		}
		return es
	}
	n := len(list())
	do()
	f.c.wg.Wait()
	all := list()
	out := all[:len(all)-n]
	slices.Reverse(out)
	return out
}

// one is the only entry do left, for deploys that exist.
func (f fixture) one(t *testing.T, what string, do func()) store.AuditEntry {
	t.Helper()
	es := f.entries(t, do)
	if len(es) != 1 {
		t.Fatalf("%s left %d entries: %+v", what, len(es), es)
	}
	_, rest, ok := strings.Cut(es[0].Target, " deploys=")
	id, _, _ := strings.Cut(rest, " ")
	if ok {
		if _, err := f.c.Store.GetDeploy(id); err != nil {
			t.Fatalf("%s names deploy %q: %v", what, id, err)
		}
	}
	return es[0]
}

// A push to production, one to a branch and the approval of a fork each leave
// one entry that says who, what and which deploys.
func TestDeploysFromGitHubAreAudited(t *testing.T) {
	f := setup(t)
	f.gh.SetAuthor("Somebody Else")
	ev := func(kind github.EventKind, branch, s string) github.Event {
		f.gh.SetBranch(f.repo, branch, s)
		return github.Event{Kind: kind, Branch: branch, SHA: s, Sender: "ada"}
	}
	want := func(e store.AuditEntry, actor, action string, parts ...string) {
		t.Helper()
		if e.Actor != actor || e.Action != action || e.IP != "github" {
			t.Fatalf("%+v, want %s by %s", e, action, actor)
		}
		for _, p := range parts {
			if !strings.Contains(e.Target, p) {
				t.Fatalf("target %q lacks %q", e.Target, p)
			}
		}
	}
	push := ev(github.EventPush, "main", sha("a"))
	e := f.one(t, "a push", func() { f.handle(t, push) })
	want(e, "github:ada", "deploys:push", "web branch=main commit="+sha("a")+" deploys=d_")
	if strings.Contains(e.Target, "claimed") {
		t.Fatalf("a proven sender needs no claim: %s", e.Target)
	}
	if es := f.entries(t, func() { f.handle(t, push) }); len(es) != 0 {
		t.Fatalf("the same push again deployed nothing, and left %+v", es)
	}
	want(f.one(t, "a preview", func() { f.handle(t, ev(github.EventPush, "feat", sha("b"))) }),
		"github:ada", "previews:deploy", "web preview=web-git-feat branch=feat commit="+sha("b")+" deploys=d_")

	// Polling cannot know who pushed. What the commit says is a claim, and any
	// text: here it tries to look like another entry.
	f.gh.SetAuthor("ada\ndeploys:push by=github:root \u202e" + strings.Repeat("x", 100))
	polled := ev(github.EventPush, "main", sha("c"))
	polled.Polled, polled.Sender = true, "ada"
	e = f.one(t, "a polled push", func() { f.handle(t, polled) })
	want(e, "github:unknown", "deploys:push", `claimed_author="ada\ndeploys:push by=github:root \u202e`)
	if strings.ContainsAny(e.Target, "\n\u202e") || len(e.Target) > 300 {
		t.Fatalf("not cleaned: %q", e.Target)
	}
	// So is a sender that is no login, whoever signed it.
	odd := ev(github.EventPush, "main", sha("d"))
	odd.Sender = "ada by=github:root"
	want(f.one(t, "an odd sender", func() { f.handle(t, odd) }), "github:unknown", "deploys:push")

	// A hanrel.yaml the push applies is that person's change too.
	f.b.SetFile("", "services: [{name: web, type: web, memoryMB: 512}]")
	es := f.entries(t, func() { f.handle(t, ev(github.EventPush, "main", sha("f"))) })
	if len(es) != 2 || es[0].Action != "blueprint:apply" || es[1].Action != "deploys:push" || es[0].Actor != "github:ada" || es[0].IP != "github" {
		t.Fatalf("a push with a file: %+v", es)
	}

	// The teardown of a preview.
	f.gh.DeleteBranch(f.repo, "feat")
	want(f.one(t, "a deleted branch", func() {
		f.handle(t, github.Event{Kind: github.EventBranchDeleted, Branch: "feat", Sender: "ada"})
	}), "github:ada", "previews:teardown", "reason=branch deleted")

	// A fork builds only once approved, and that is one entry.
	f.gh.SetPermission(f.repo, "writer", "write")
	if es := f.entries(t, func() { f.forkPR(t, 5, "feat", sha("e")) }); len(es) != 0 {
		t.Fatalf("an unapproved fork left %+v", es)
	}
	want(f.one(t, "an approval", func() { f.clickApprove(t, f.lastRun(t, sha("e")), "writer") }),
		"github:writer", "previews:approve", "web pr=5 sha="+sha("e")+" by=github:writer deploys=d_")
}

// noAudit makes the audit writes fail that when (SQL about NEW) names, until
// the returned func is called.
func (f fixture) noAudit(t *testing.T, when string) (again func()) {
	t.Helper()
	exec := func(q string) {
		raw, err := sql.Open("sqlite", "file:"+filepath.Join(f.dir, "hanrel.db")+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = raw.Close() }()
		if _, err := raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TRIGGER full BEFORE INSERT ON audit WHEN ` + when + ` BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	return func() { exec(`DROP TRIGGER full`) }
}

// Without its entry nothing deploys, and the push is not lost: it is tried
// again, and then leaves one build and one entry, as from the same person.
func TestPushSurvivesAFailedAudit(t *testing.T) {
	f := setup(t)
	for branch, action := range map[string]string{"main": "deploys:push", "feat": "previews:deploy"} {
		again := f.noAudit(t, `1`)
		f.gh.SetBranch(f.repo, branch, sha("a"))
		ev := hook(github.Event{Kind: github.EventPush, Branch: branch, SHA: sha("a"), Sender: "ada"})
		builds := len(f.b.Requests())
		err := f.c.Handle(context.Background(), ev)
		f.c.wg.Wait()
		if !errors.Is(err, store.ErrAudit) || !passing(err) || len(f.b.Requests()) != builds {
			t.Fatalf("%s: %v, %d builds", branch, err, len(f.b.Requests())-builds)
		}
		deps, err := f.c.Store.ListDeploys(f.p.ID, "", 1)
		if err != nil || len(deps) != 1 || deps[0].Status != "failed" || deps[0].Error != store.ErrAudit.Error() {
			t.Fatalf("%s: left as %+v %v", branch, deps, err)
		}
		again()
		if e := f.one(t, branch, func() { f.handle(t, ev) }); e.Actor != "github:ada" || e.Action != action || len(f.b.Requests()) != builds+1 {
			t.Fatalf("%s: %+v, %d builds", branch, e, len(f.b.Requests())-builds)
		}
	}

	// The entry of the file a push applies is no different: the push did not
	// fail for anything in the file.
	f.b.SetFile("", "services: [{name: web, type: web, memoryMB: 512}]")
	f.gh.SetBranch(f.repo, "main", sha("b"))
	ev := hook(github.Event{Kind: github.EventPush, Branch: "main", SHA: sha("b"), Sender: "ada"})
	again := f.noAudit(t, `NEW.action = 'blueprint:apply'`) // only that one
	if err := f.c.Handle(context.Background(), ev); !passing(err) {
		t.Fatalf("blueprint:apply: %v", err)
	}
	again()
	if es := f.entries(t, func() { f.handle(t, ev) }); len(es) != 2 || es[0].Action != "blueprint:apply" || es[1].Action != "deploys:push" {
		t.Fatalf("%+v", es)
	}

	// A preview goes even so, and its entry follows.
	again = f.noAudit(t, `1`)
	f.gh.DeleteBranch(f.repo, "feat")
	gone := hook(github.Event{Kind: github.EventBranchDeleted, Branch: "feat", Sender: "ada"})
	if err := f.c.Handle(context.Background(), gone); !passing(err) || f.preview(t, "feat").State != "closed" {
		t.Fatalf("teardown: %v, %s", err, f.preview(t, "feat").State)
	}
	again()
	if e := f.one(t, "the teardown again", func() { f.handle(t, gone) }); e.Action != "previews:teardown" {
		t.Fatalf("%+v", e)
	}
}

// An uninstalled App unlinks its projects only with the entries that say so, so
// that the event tried again still finds what it has to record.
func TestUninstallKeepsItsEntries(t *testing.T) {
	f := setup(t)
	f.push(t, "feat", sha("a"))
	f.c.wg.Wait()
	gone := github.Event{Kind: github.EventInstallGone, InstallationID: 7, Sender: "ada"}
	again := f.noAudit(t, `NEW.action = 'github:unlink'`) // the last of them
	err := f.c.Handle(context.Background(), gone)
	p, perr := f.c.Store.ProjectByID(f.p.ID)
	if !passing(err) || perr != nil || p.GitHubRepoID == 0 || f.preview(t, "feat").State != "active" {
		t.Fatalf("%v; linked to %d, preview %s", err, p.GitHubRepoID, f.preview(t, "feat").State)
	}
	again()
	es := f.entries(t, func() {
		if err := f.c.Handle(context.Background(), gone); err != nil {
			t.Fatal(err)
		}
	})
	if p, err = f.c.Store.ProjectByID(f.p.ID); err != nil || p.GitHubRepoID != 0 || f.preview(t, "feat").State != "closed" {
		t.Fatalf("%v; linked to %d, preview %s", err, p.GitHubRepoID, f.preview(t, "feat").State)
	}
	if len(es) != 2 || es[0].Action != "previews:teardown" || es[1].Action != "github:unlink" || es[0].Actor != "github:ada" || es[0].IP != "github" {
		t.Fatalf("%+v", es)
	}
}

// Both ways an event arrives keep it: a webhook waits and tries again, polling
// does not record the new head.
func TestFailedAuditIsRetried(t *testing.T) {
	for _, polled := range []bool{false, true} {
		f := setup(t)
		f.gh.SetPollInterval(0)
		f.c.retryIn = 30 * time.Millisecond
		k := startPoll(t, f, 10*time.Second)
		<-k.waits
		k.cycle(t) // seed
		f.gh.SetBranch(f.repo, "main", sha("a"))
		again := f.noAudit(t, `1`)
		actor := "github:ada"
		if polled {
			actor = "github:unknown"
			k.cycle(t)
		} else {
			f.c.Enqueue(hook(github.Event{Kind: github.EventPush, Branch: "main", SHA: sha("a"), Sender: "ada"}))
			waitFor(t, "the first try", func() bool { return f.failedDeploys(t) > 0 })
		}
		if len(f.b.Requests()) != 0 {
			t.Fatalf("polled %v: built without an entry", polled)
		}
		again()
		if polled {
			k.cycle(t)
		}
		waitFor(t, "the build", func() bool { return len(f.b.Requests()) == 1 })
		waitFor(t, "the entry", func() bool { return f.audited(t, actor, "deploys:push", sha("a")) })
	}
}

func (f fixture) failedDeploys(t *testing.T) (n int) {
	t.Helper()
	deps, err := f.c.Store.ListDeploys(f.p.ID, "", -1)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range deps {
		if d.Status == "failed" {
			n++
		}
	}
	return n
}
