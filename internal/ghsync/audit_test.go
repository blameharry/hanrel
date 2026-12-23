package ghsync

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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

// Without its entry nothing deploys.
func TestNoDeployWithoutAudit(t *testing.T) {
	f := setup(t)
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(f.dir, "hanrel.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec(`CREATE TRIGGER full BEFORE INSERT ON audit BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{"main", "feat"} {
		f.gh.SetBranch(f.repo, branch, sha("a"))
		if err := f.c.Handle(context.Background(), github.Event{Kind: github.EventPush, Branch: branch, SHA: sha("a"), InstallationID: 7, RepoID: 42, Repo: "acme/web"}); err == nil {
			t.Fatalf("%s: deployed without an entry", branch)
		}
	}
	f.c.wg.Wait()
	if n := len(f.b.Requests()); n != 0 {
		t.Fatalf("%d builds", n)
	}
	deps, err := f.c.Store.ListDeploys(f.p.ID, "", -1)
	if err != nil || len(deps) != 2 {
		t.Fatalf("%+v %v", deps, err)
	}
	for _, d := range deps {
		if d.Status != "failed" || d.Error != "audit write failed" {
			t.Fatalf("left as %s %q", d.Status, d.Error)
		}
	}
}
