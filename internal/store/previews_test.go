package store

import (
	"bytes"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

// A Phase 2 database (env keyed by project and key) opens with every
// existing key in production and an empty preview environment.
func TestEnvMigrationKeepsProduction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hanrel.db")
	old, err := sql.Open("sqlite", "file:"+path)
	require(t, err == nil, "open raw: %v", err)
	_, err = old.Exec(`CREATE TABLE teams (id TEXT PRIMARY KEY, name TEXT NOT NULL, created_at INTEGER NOT NULL);
CREATE TABLE projects (id TEXT PRIMARY KEY, team_id TEXT NOT NULL REFERENCES teams(id), name TEXT NOT NULL UNIQUE,
  repo_url TEXT NOT NULL, branch TEXT NOT NULL, port INTEGER NOT NULL, created_at INTEGER NOT NULL);
CREATE TABLE deploys (id TEXT PRIMARY KEY, project_id TEXT NOT NULL REFERENCES projects(id), ref TEXT NOT NULL,
  commit_sha TEXT NOT NULL DEFAULT '', image TEXT NOT NULL DEFAULT '', container_id TEXT NOT NULL DEFAULT '',
  addr TEXT NOT NULL DEFAULT '', status TEXT NOT NULL, error TEXT NOT NULL DEFAULT '', env TEXT NOT NULL DEFAULT '{}', created_at INTEGER NOT NULL);
CREATE TABLE env (project_id TEXT NOT NULL REFERENCES projects(id), key TEXT NOT NULL, sealed BLOB NOT NULL, PRIMARY KEY (project_id, key));
INSERT INTO teams VALUES ('default', 'default', 1);
INSERT INTO projects VALUES ('p_old', 'default', 'old', 'https://github.com/a/b', 'main', 3000, 1);
INSERT INTO deploys (id, project_id, ref, status, created_at) VALUES ('d_old', 'p_old', 'main', 'live', 1);
INSERT INTO env VALUES ('p_old', 'A', x'01'), ('p_old', 'B', x'02');`)
	require(t, err == nil, "phase 2 schema: %v", err)
	require(t, old.Close() == nil, "close raw")

	for range 2 { // the second open finds the database migrated already
		s, err := Open(path)
		require(t, err == nil, "open: %v", err)
		prod, err := s.Env(primary(t, s, "p_old"), EnvProduction)
		require(t, err == nil && len(prod) == 2 && bytes.Equal(prod["A"], []byte{1}) && bytes.Equal(prod["B"], []byte{2}), "production: %v %v", prod, err)
		pv, err := s.Env(primary(t, s, "p_old"), EnvPreview)
		require(t, err == nil && len(pv) == 0, "preview: %v %v", pv, err)
		live, err := s.LiveDeploy(primary(t, s, "p_old"))
		require(t, err == nil && live.ID == "d_old" && live.PreviewID == "", "old deploy is production: %+v %v", live, err)
		require(t, s.Close() == nil, "close")
	}
}

func TestEnvEnvironments(t *testing.T) {
	s, _ := open(t)
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "web", RepoURL: "https://github.com/a/b"})
	require(t, s.SetEnv(primary(t, s, p.ID), EnvProduction, "K", []byte("prod")) == nil && s.SetEnv(primary(t, s, p.ID), EnvPreview, "K", []byte("pv")) == nil, "set")
	require(t, s.SetEnv(primary(t, s, p.ID), "staging", "K", []byte("x")) != nil, "unknown environment must fail")
	prod, _ := s.Env(primary(t, s, p.ID), EnvProduction)
	pv, _ := s.Env(primary(t, s, p.ID), EnvPreview)
	require(t, string(prod["K"]) == "prod" && string(pv["K"]) == "pv" && len(prod) == 1 && len(pv) == 1, "env: %v %v", prod, pv)
	_, err := s.Env(primary(t, s, p.ID), "staging")
	require(t, err != nil, "unknown environment read must fail")
}

func TestPreviewCRUD(t *testing.T) {
	s, _ := open(t)
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "web", RepoURL: "https://github.com/a/b"})
	pv, err := s.EnsurePreview(Preview{ProjectID: p.ID, Branch: "feat", Label: "web-git-feat"})
	require(t, err == nil && pv.ID != "" && pv.State == "active" && !pv.CreatedAt.IsZero(), "ensure: %+v %v", pv, err)
	again, err := s.EnsurePreview(Preview{ProjectID: p.ID, Branch: "feat", Label: "web-git-feat"})
	require(t, err == nil && again.ID == pv.ID, "ensure is idempotent: %+v %v", again, err)
	fork, err := s.EnsurePreview(Preview{ProjectID: p.ID, Branch: "feat", PR: 7, Fork: true, Label: "web-git-pr-7"})
	require(t, err == nil && fork.ID != pv.ID && fork.Fork && fork.PR == 7, "fork: %+v %v", fork, err)

	got, err := s.PreviewByBranch(p.ID, "feat")
	require(t, err == nil && got.ID == pv.ID, "by branch: %+v %v", got, err)
	got, err = s.PreviewByPR(p.ID, 7, true)
	require(t, err == nil && got.ID == fork.ID, "by pr: %+v %v", got, err)
	_, err = s.PreviewByPR(p.ID, 7, false)
	require(t, errors.Is(err, ErrNotFound), "same repo pr 7: %v", err)
	got, err = s.GetPreview(DefaultTeam, "web", pv.ID)
	require(t, err == nil && got.Label == "web-git-feat", "get: %+v %v", got, err)
	teamB, _ := s.CreateTeam("b")
	_, err = s.GetPreview(teamB, "web", pv.ID)
	require(t, errors.Is(err, ErrNotFound), "other team: %v", err)
	ps, err := s.ListPreviews(p.ID)
	require(t, err == nil && len(ps) == 2, "list: %+v %v", ps, err)

	pv.HeadSHA, pv.State, pv.CheckRunID = "abc", "stopped", 9
	require(t, s.UpdatePreview(pv) == nil, "update")
	got, _ = s.PreviewByBranch(p.ID, "feat")
	require(t, got.HeadSHA == "abc" && got.State == "active" && got.CheckRunID == 9, "updated (state untouched): %+v", got)

	// Production and the preview have separate live deploys.
	prod, _ := s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main"})
	pd, _ := s.CreateDeploy(Deploy{ProjectID: p.ID, PreviewID: pv.ID, Ref: "feat"})
	require(t, s.PromoteDeploy(prod.ID, "") == nil && s.PromoteDeploy(pd.ID, "") == nil, "promote")
	live, err := s.LiveDeploy(primary(t, s, p.ID))
	require(t, err == nil && live.ID == prod.ID, "production live: %+v %v", live, err)
	live, err = s.LivePreviewDeploy(pv.ID)
	require(t, err == nil && live.ID == pd.ID && live.PreviewID == pv.ID, "preview live: %+v %v", live, err)
	ds, err := s.ListSlotDeploys(p.ID, pv.ID)
	require(t, err == nil && len(ds) == 1 && ds[0].ID == pd.ID, "preview deploys: %+v %v", ds, err)
	ds, err = s.ListSlotDeploys(p.ID, "")
	require(t, err == nil && len(ds) == 1 && ds[0].ID == prod.ID, "production deploys: %+v %v", ds, err)
}

// Review focus 3: a host label is held by exactly one preview, deploy or
// project. A colliding claim fails and never moves the route.
func TestRouteHostUnique(t *testing.T) {
	s, _ := open(t)
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "web", RepoURL: "https://github.com/a/b"})
	q, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "other", RepoURL: "https://github.com/a/c"})

	// Two branches whose labels collide (the label is the test hook: the
	// deploy package derives it, a 24 bit hash can be ground).
	first, err := s.EnsurePreview(Preview{ProjectID: p.ID, Branch: "Feat/A", Label: "web-git-feat-a-abcdef"})
	require(t, err == nil, "first: %v", err)
	_, err = s.EnsurePreview(Preview{ProjectID: p.ID, Branch: "feat-a", Label: "web-git-feat-a-abcdef"})
	require(t, errors.Is(err, ErrHostTaken), "second branch: %v", err)
	_, err = s.EnsurePreview(Preview{ProjectID: q.ID, Branch: "x", Label: "web-git-feat-a-abcdef"})
	require(t, errors.Is(err, ErrHostTaken), "other project: %v", err)
	_, err = s.PreviewByBranch(p.ID, "feat-a")
	require(t, errors.Is(err, ErrNotFound), "the refused preview must not exist: %v", err)
	r, err := s.Route("web-git-feat-a-abcdef")
	require(t, err == nil && r.PreviewID == first.ID && r.ProjectID == p.ID && r.DeployID == "", "first keeps its route: %+v %v", r, err)

	// Per-push hosts: one deploy each, never reassigned.
	require(t, s.ClaimRoute(Route{Host: "web-dpl-aaaaaaaaaa", ProjectID: p.ID, PreviewID: first.ID, DeployID: "d_1"}) == nil, "claim deploy host")
	require(t, s.ClaimRoute(Route{Host: "web-dpl-aaaaaaaaaa", ProjectID: p.ID, PreviewID: first.ID, DeployID: "d_1"}) == nil, "reclaim by the same deploy")
	err = s.ClaimRoute(Route{Host: "web-dpl-aaaaaaaaaa", ProjectID: p.ID, PreviewID: first.ID, DeployID: "d_2"})
	require(t, errors.Is(err, ErrHostTaken), "another deploy: %v", err)
	err = s.ClaimRoute(Route{Host: "web-git-feat-a-abcdef", ProjectID: p.ID, PreviewID: first.ID, DeployID: "d_2"})
	require(t, errors.Is(err, ErrHostTaken), "deploy on a branch host: %v", err)
	r, _ = s.Route("web-dpl-aaaaaaaaaa")
	require(t, r.DeployID == "d_1", "deploy route moved: %+v", r)

	// A preview host can never equal a production host. New project names
	// cannot contain the preview infixes, and a legacy project that already
	// has such a name keeps its host: the preview is refused.
	_, err = s.CreateProject(Project{TeamID: DefaultTeam, Name: "web-git-feat-a-abcdef", RepoURL: "https://github.com/a/d"})
	require(t, err != nil, "a project named like a preview host must be refused")
	_, err = s.db.Exec(`INSERT INTO projects (id, team_id, name, repo_url, branch, created_at) VALUES ('p_legacy', 'default', 'foo-git-bar', 'https://github.com/a/e', 'main', 1);
INSERT INTO services (id, project_id, name, type, host, is_primary, created_at) VALUES ('s_legacy', 'p_legacy', 'web', 'web', 'foo-git-bar', 1, 1)`)
	require(t, err == nil, "legacy project: %v", err)
	foo, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "foo", RepoURL: "https://github.com/a/f"})
	_, err = s.EnsurePreview(Preview{ProjectID: foo.ID, Branch: "bar", Label: "foo-git-bar"})
	require(t, errors.Is(err, ErrHostTaken), "preview on a legacy production host: %v", err)
	err = s.ClaimRoute(Route{Host: "foo-git-bar", ProjectID: foo.ID, DeployID: "d_3"})
	require(t, errors.Is(err, ErrHostTaken), "deploy host on a legacy production host: %v", err)
	_, err = s.Route("foo-git-bar")
	require(t, errors.Is(err, ErrNotFound), "no route row for a refused host: %v", err)
}

func TestPreviewPRs(t *testing.T) {
	s, _ := open(t)
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "web", RepoURL: "https://github.com/a/b"})
	pv, _ := s.EnsurePreview(Preview{ProjectID: p.ID, Branch: "feat", Label: "web-git-feat"})
	x, err := s.OpenPreviewPR(pv.ID, 5)
	require(t, err == nil && x == PreviewPR{PR: 5, Open: true}, "open 5: %+v %v", x, err)
	require(t, s.SetPreviewPRComment(pv.ID, 5, 900) == nil, "comment 5")
	require(t, s.SetPreviewPRComment(pv.ID, 6, 901) != nil, "comment on an unknown PR must fail")
	_, err = s.OpenPreviewPR(pv.ID, 6)
	require(t, err == nil, "open 6: %v", err)
	require(t, s.ClosePreviewPR(pv.ID, 5) == nil, "close 5")
	prs, err := s.PreviewPRs(pv.ID)
	require(t, err == nil && len(prs) == 2 && prs[0] == PreviewPR{5, 900, false} && prs[1] == PreviewPR{6, 0, true}, "prs: %+v %v", prs, err)
	x, err = s.OpenPreviewPR(pv.ID, 5)
	require(t, err == nil && x == PreviewPR{5, 900, true}, "reopen keeps the comment: %+v %v", x, err)
	_, err = s.OpenPreviewPR(pv.ID, 0)
	require(t, err != nil, "PR 0 must fail")
}

// RetirePreview retires the live deploy and the per-push claims of one
// preview only; the branch host claim stays, closed is never downgraded.
func TestRetirePreview(t *testing.T) {
	s, _ := open(t)
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "web", RepoURL: "https://github.com/a/b"})
	a, _ := s.EnsurePreview(Preview{ProjectID: p.ID, Branch: "a", Label: "web-git-a"})
	b, _ := s.EnsurePreview(Preview{ProjectID: p.ID, Branch: "b", Label: "web-git-b"})
	prod, _ := s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main"})
	da, _ := s.CreateDeploy(Deploy{ProjectID: p.ID, PreviewID: a.ID, Ref: "a"})
	db, _ := s.CreateDeploy(Deploy{ProjectID: p.ID, PreviewID: b.ID, Ref: "b"})
	for _, d := range []Deploy{prod, da, db} {
		require(t, s.PromoteDeploy(d.ID, "") == nil, "promote")
	}
	require(t, s.ClaimRoute(Route{Host: "web-dpl-a", ProjectID: p.ID, PreviewID: a.ID, DeployID: da.ID}) == nil, "claim a")
	require(t, s.ClaimRoute(Route{Host: "web-dpl-b", ProjectID: p.ID, PreviewID: b.ID, DeployID: db.ID}) == nil, "claim b")

	require(t, s.RetirePreview(a.ID, "closed") == nil, "retire")
	got, _ := s.PreviewByID(a.ID)
	require(t, got.State == "closed", "state %q", got.State)
	_, err := s.LivePreviewDeploy(a.ID)
	require(t, errors.Is(err, ErrNotFound), "a still live: %v", err)
	_, err = s.Route("web-dpl-a")
	require(t, errors.Is(err, ErrNotFound), "a per-push claim kept: %v", err)
	r, err := s.Route("web-git-a")
	require(t, err == nil && r.PreviewID == a.ID, "branch claim dropped: %+v %v", r, err)
	_, err = s.EnsurePreview(Preview{ProjectID: p.ID, Branch: "other", Label: "web-git-a"})
	require(t, errors.Is(err, ErrHostTaken), "closed preview's host taken by another: %v", err)
	if _, err := s.LivePreviewDeploy(b.ID); err != nil {
		t.Fatalf("other preview touched: %v", err)
	}
	if _, err := s.LiveDeploy(primary(t, s, p.ID)); err != nil {
		t.Fatalf("production touched: %v", err)
	}
	_, err = s.Route("web-dpl-b")
	require(t, err == nil, "other preview's claim dropped: %v", err)

	require(t, s.RetirePreview(a.ID, "stopped") == nil, "stop closed")
	got, _ = s.PreviewByID(a.ID)
	require(t, got.State == "closed", "closed downgraded to %q", got.State)
	require(t, s.ActivatePreview(a.ID) == nil, "activate")
	got, _ = s.PreviewByID(a.ID)
	require(t, got.State == "active", "activated: %q", got.State)
	require(t, s.RetirePreview(a.ID, "gone") != nil, "bad state accepted")
}
