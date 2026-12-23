package store

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/github"
)

func TestGitHubAppSealed(t *testing.T) {
	s, _ := open(t)
	key := bytes.Repeat([]byte{7}, 32)
	_, _, _, err := s.GitHubApp(key)
	require(t, errors.Is(err, ErrNotFound), "no app yet: %v", err)
	has, err := s.HasSealedData()
	require(t, err == nil && !has, "sealed data before save: %v %v", has, err)

	c := github.Conversion{ID: 1001, Slug: "hanrel-x", ClientID: "Iv1abc", ClientSecret: "client-secret-plain",
		WebhookSecret: "webhook-secret-plain", PEM: testPEM(t)} // GitHubApp parses the key, so it must be real
	require(t, s.SaveGitHubApp(key, c) == nil, "save")
	require(t, errors.Is(s.SaveGitHubApp(key, c), ErrExists), "second save must be refused")
	has, err = s.HasSealedData()
	require(t, err == nil && has, "a sealed app must count as sealed data: %v %v", has, err)

	var rawPEM, hook, client []byte
	require(t, s.db.QueryRow(`SELECT pem, webhook_secret, client_secret FROM github_app`).Scan(&rawPEM, &hook, &client) == nil, "raw row")
	for _, raw := range [][]byte{rawPEM, hook, client} {
		for _, plain := range []string{c.PEM, "BEGIN", c.WebhookSecret, c.ClientSecret} {
			require(t, !bytes.Contains(raw, []byte(plain)), "raw column holds plaintext %q", plain)
		}
	}

	app, secret, slug, err := s.GitHubApp(key)
	require(t, err == nil, "load: %v", err)
	require(t, app.ID == 1001 && app.ClientID == "Iv1abc" && app.Key != nil && slug == "hanrel-x" && string(secret) == c.WebhookSecret,
		"round trip: %+v %q %q", app, secret, slug)

	_, _, _, err = s.GitHubApp(bytes.Repeat([]byte{8}, 32))
	require(t, err != nil, "wrong key opened the app")
}

func TestLinkRepoTeamBinding(t *testing.T) {
	s, _ := open(t)
	teamB, err := s.CreateTeam("b")
	require(t, err == nil, "team: %v", err)
	mk := func(team, name string) Project {
		p, err := s.CreateProject(Project{TeamID: team, Name: name, RepoURL: "https://github.com/acme/" + name})
		require(t, err == nil, "project: %v", err)
		return p
	}
	a1, a2, b1 := mk(DefaultTeam, "a1"), mk(DefaultTeam, "a2"), mk(teamB, "b1")
	repo := github.Repo{ID: 42, Owner: "acme", Name: "web", Installation: 7}

	// The owner's link binds an unbound installation to its team.
	p, err := s.LinkRepo(DefaultTeam, "a1", repo, true)
	require(t, err == nil && p.GitHubRepoID == 42 && p.GitHubRepo == "acme/web" && p.InstallationID == 7, "link: %+v %v", p, err)
	team, err := s.InstallationTeam(7)
	require(t, err == nil && team == DefaultTeam, "bound to %q, %v", team, err)
	got, err := s.ProjectByRepo(42)
	require(t, err == nil && got.ID == a1.ID && got.InstallationID == 7, "by repo: %+v %v", got, err)
	_, err = s.ProjectByRepo(0)
	require(t, errors.Is(err, ErrNotFound), "repo 0 must match nothing: %v", err)

	// Team B cannot use installation 7, for any repo.
	_, err = s.LinkRepo(teamB, "b1", repo, false)
	require(t, errors.Is(err, ErrNotFound), "team B same repo: %v", err)
	_, err = s.LinkRepo(teamB, "b1", github.Repo{ID: 43, Owner: "acme", Name: "api", Installation: 7}, false)
	require(t, errors.Is(err, ErrNotFound), "team B other repo: %v", err)
	// Nor an unbound installation, which stays unbound.
	_, err = s.LinkRepo(teamB, "b1", github.Repo{ID: 45, Owner: "b", Name: "y", Installation: 8}, false)
	require(t, errors.Is(err, ErrNotFound), "team B unbound installation: %v", err)
	_, err = s.InstallationTeam(8)
	require(t, errors.Is(err, ErrNotFound), "installation 8 got bound: %v", err)
	// Nor link another team's project.
	_, err = s.LinkRepo(teamB, a2.ID, github.Repo{ID: 44, Owner: "b", Name: "x", Installation: 8}, true)
	require(t, errors.Is(err, ErrNotFound), "team B, team A project: %v", err)
	got, err = s.GetProject(teamB, b1.ID)
	require(t, err == nil && got.GitHubRepoID == 0 && got.InstallationID == 0, "b1 changed: %+v %v", got, err)

	// One repo, one project.
	_, err = s.LinkRepo(DefaultTeam, "a2", repo, true)
	require(t, errors.Is(err, ErrExists), "repo 42 linked twice: %v", err)
	got, err = s.GetProject(DefaultTeam, a2.ID)
	require(t, err == nil && got.GitHubRepoID == 0, "a2 changed: %+v %v", got, err)

	// The owner reassigns installation 7 to team B: team A's link is cut and
	// team B can link.
	prev, unlinked, err := s.AssignInstallation(7, teamB, "acme")
	require(t, err == nil && prev == DefaultTeam && unlinked == 1, "assign: %q %d %v", prev, unlinked, err)
	got, err = s.GetProject(DefaultTeam, a1.ID)
	require(t, err == nil && got.GitHubRepoID == 0 && got.InstallationID == 0, "a1 still linked: %+v %v", got, err)
	p, err = s.LinkRepo(teamB, "b1", repo, false)
	require(t, err == nil && p.GitHubRepoID == 42, "team B after assign: %+v %v", p, err)
	_, _, err = s.AssignInstallation(9, "tm_nope", "x")
	require(t, errors.Is(err, ErrNotFound), "unknown team: %v", err)

	require(t, s.SetInstallationSuspended(7, true) == nil, "suspend")
	var susp bool
	require(t, s.db.QueryRow(`SELECT suspended FROM github_installations WHERE id = 7`).Scan(&susp) == nil && susp, "not suspended")
	require(t, errors.Is(s.SetInstallationSuspended(99, true), ErrNotFound), "unknown installation")
}

func testPEM(t *testing.T) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	require(t, err == nil, "key: %v", err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
}

func TestDeliveries(t *testing.T) {
	s, _ := open(t)
	const id = "72d3162e-cc78-11e3-81ab-4c9367dc0958"
	fresh, err := s.RecordDelivery(id)
	require(t, err == nil && fresh, "first: %v %v", fresh, err)
	fresh, err = s.RecordDelivery(id)
	require(t, err == nil && !fresh, "duplicate must not be fresh: %v %v", fresh, err)
	require(t, s.ForgetDelivery(id) == nil, "forget")
	fresh, err = s.RecordDelivery(id)
	require(t, err == nil && fresh, "after forget: %v %v", fresh, err)
	require(t, s.PruneDeliveries(time.Now().Add(-time.Hour)) == nil, "prune old")
	fresh, _ = s.RecordDelivery(id)
	require(t, !fresh, "a recent delivery must survive pruning")
	require(t, s.PruneDeliveries(time.Now().Add(time.Second)) == nil, "prune all")
	fresh, _ = s.RecordDelivery(id)
	require(t, fresh, "a pruned delivery is fresh again")
}

func TestRefreshRepoInstallation(t *testing.T) {
	s, _ := open(t)
	teamB, err := s.CreateTeam("b")
	require(t, err == nil, "team: %v", err)
	_, err = s.CreateProject(Project{TeamID: DefaultTeam, Name: "a1", RepoURL: "https://github.com/acme/web"})
	require(t, err == nil, "project: %v", err)
	_, err = s.LinkRepo(DefaultTeam, "a1", github.Repo{ID: 42, Owner: "acme", Name: "web", Installation: 7}, true)
	require(t, err == nil, "link: %v", err)
	_, _, err = s.AssignInstallation(8, DefaultTeam, "acme2")
	require(t, err == nil, "assign 8: %v", err)
	_, _, err = s.AssignInstallation(9, teamB, "evil")
	require(t, err == nil, "assign 9: %v", err)
	inst := func() (int64, string) {
		p, err := s.ProjectByRepo(42)
		require(t, err == nil, "by repo: %v", err)
		return p.InstallationID, p.GitHubRepo
	}

	// Moved to another installation of the same team: follow it, and the rename.
	ok, err := s.RefreshRepoInstallation(42, 8, "acme2/web")
	require(t, err == nil && ok, "refresh: %v %v", ok, err)
	id, name := inst()
	require(t, id == 8 && name == "acme2/web", "after move: %d %s", id, name)

	// Another team's installation or an unbound one never takes the link,
	// and the event may not be acted on.
	for _, other := range []int64{9, 10} {
		ok, err = s.RefreshRepoInstallation(42, other, "evil/web")
		require(t, err == nil && !ok, "refresh %d: %v %v", other, ok, err)
		id, name = inst()
		require(t, id == 8 && name == "acme2/web", "installation %d took the link: %d %s", other, id, name)
	}
	// An unlinked repo is not acted on.
	ok, err = s.RefreshRepoInstallation(77, 8, "acme2/other")
	require(t, err == nil && !ok, "unlinked repo: %v %v", ok, err)

	require(t, s.SetInstallationSuspended(8, true) == nil, "suspend")
	ok, err = s.RefreshRepoInstallation(42, 8, "acme2/web")
	require(t, err == nil && !ok, "suspended must not be acted on: %v %v", ok, err)
}

func TestGitHubWebhookSecretOnly(t *testing.T) {
	s, _ := open(t)
	key := bytes.Repeat([]byte{7}, 32)
	_, _, err := s.GitHubWebhook(key)
	require(t, errors.Is(err, ErrNotFound), "no app: %v", err)
	// A PEM that does not parse proves the key is never opened or parsed here.
	c := github.Conversion{ID: 1001, Slug: "x", ClientID: "c", WebhookSecret: "hook", ClientSecret: "cs", PEM: "not a key"}
	require(t, s.SaveGitHubApp(key, c) == nil, "save")
	id, secret, err := s.GitHubWebhook(key)
	require(t, err == nil && id == 1001 && string(secret) == "hook", "webhook: %d %q %v", id, secret, err)
	_, _, err = s.GitHubWebhook(bytes.Repeat([]byte{8}, 32))
	require(t, err != nil, "wrong key must fail")
}

// InstallationProjects lists only projects of the team the installation is
// bound to, even if a project of another team still names it.
func TestInstallationProjects(t *testing.T) {
	s, _ := open(t)
	teamB, _ := s.CreateTeam("b")
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "a1", RepoURL: "https://github.com/acme/web"})
	if _, err := s.LinkRepo(DefaultTeam, p.ID, github.Repo{ID: 42, Owner: "acme", Name: "web", Installation: 7}, true); err != nil {
		t.Fatal(err)
	}
	ps, err := s.InstallationProjects(7)
	require(t, err == nil && len(ps) == 1 && ps[0].ID == p.ID, "bound team: %+v %v", ps, err)
	// A stale link: the installation now belongs to team b.
	if _, err := s.db.Exec(`UPDATE github_installations SET team_id = ? WHERE id = 7`, teamB); err != nil {
		t.Fatal(err)
	}
	ps, err = s.InstallationProjects(7)
	require(t, err == nil && len(ps) == 0, "other team's project listed: %+v %v", ps, err)
	ps, err = s.InstallationProjects(9)
	require(t, err == nil && len(ps) == 0, "unbound: %+v %v", ps, err)
}

func TestGitHubPollSnapshot(t *testing.T) {
	s, _ := open(t)
	if _, err := s.GitHubPoll(42); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no snapshot yet: %v", err)
	}
	g := GitHubPoll{RepoID: 42, BranchesETag: `W/"a"`, Branches: `{"main":"x"}`, Pulls: `{}`}
	for range 2 { // insert, then update in place
		if err := s.SaveGitHubPoll(g); err != nil {
			t.Fatal(err)
		}
		got, err := s.GitHubPoll(42)
		if err != nil || got != g {
			t.Fatalf("snapshot = %+v %v, want %+v", got, err, g)
		}
		g.PullsETag, g.Pulls = `W/"b"`, `{"5":{"sha":"y"}}`
	}
	if _, _, err := s.AssignInstallation(7, DefaultTeam, "acme"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetInstallationSuspended(7, true); err != nil {
		t.Fatal(err)
	}
	is, err := s.BoundInstallations()
	if err != nil || len(is) != 1 || is[0].ID != 7 || is[0].Account != "acme" || !is[0].Suspended {
		t.Fatalf("installations = %+v %v", is, err)
	}
}

// Linking, unlinking and reassigning drop the repo's last listing, so a
// relinked repo starts from a fresh (recording only) listing.
func TestGitHubPollDroppedOnLinkChanges(t *testing.T) {
	s, _ := open(t)
	teamB, err := s.CreateTeam("b")
	require(t, err == nil, "team: %v", err)
	_, err = s.CreateProject(Project{TeamID: DefaultTeam, Name: "web", RepoURL: "https://github.com/acme/web"})
	require(t, err == nil, "project: %v", err)
	pb, err := s.CreateProject(Project{TeamID: teamB, Name: "bweb", RepoURL: "https://github.com/acme/other"})
	require(t, err == nil, "project: %v", err)
	saved := func(repo int64) {
		require(t, s.SaveGitHubPoll(GitHubPoll{RepoID: repo, Branches: `{"feat":"x"}`, Pulls: `{}`}) == nil, "save")
	}
	gone := func(what string, repo int64) {
		_, err := s.GitHubPoll(repo)
		require(t, errors.Is(err, ErrNotFound), "%s: listing of %d kept: %v", what, repo, err)
	}
	repo := github.Repo{ID: 42, Owner: "acme", Name: "web", Installation: 7}

	saved(42) // left over from an earlier link
	p, err := s.LinkRepo(DefaultTeam, "web", repo, true)
	require(t, err == nil, "link: %v", err)
	gone("link", 42)

	saved(42)
	saved(43)
	_, err = s.LinkRepo(DefaultTeam, "web", github.Repo{ID: 43, Owner: "acme", Name: "api", Installation: 7}, true)
	require(t, err == nil, "relink: %v", err)
	gone("relink, old repo", 42)
	gone("relink, new repo", 43)

	saved(43)
	require(t, s.UnlinkProject(p.ID) == nil, "unlink")
	gone("unlink", 43)

	_, _, err = s.AssignInstallation(8, teamB, "acme")
	require(t, err == nil, "assign: %v", err)
	_, err = s.LinkRepo(teamB, pb.ID, github.Repo{ID: 44, Owner: "acme", Name: "other", Installation: 8}, false)
	require(t, err == nil, "link b: %v", err)
	saved(44)
	saved(42) // another repo's listing is untouched
	_, _, err = s.AssignInstallation(8, DefaultTeam, "acme")
	require(t, err == nil, "reassign: %v", err)
	gone("reassign", 44)
	_, err = s.GitHubPoll(42)
	require(t, err == nil, "unrelated listing dropped: %v", err)
}

// A rename rewrites a github.com clone URL that no longer names the repo, and
// only that.
func TestRefreshRepoInstallationRename(t *testing.T) {
	s, _ := open(t)
	for i, c := range []struct{ url, name, want string }{
		{"https://github.com/acme/web", "acme/shop", "https://github.com/acme/shop"},
		{"https://github.com/acme/web.git", "acme/shop", "https://github.com/acme/shop"},
		{"https://github.com/Acme/Web.git", "acme/web", "https://github.com/Acme/Web.git"},
		{"https://127.0.0.1:9/acme/web.git", "acme/shop", "https://127.0.0.1:9/acme/web.git"},
	} {
		id := int64(100 + i)
		p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "a" + string(rune('0'+i)), RepoURL: c.url})
		require(t, err == nil, "project: %v", err)
		_, err = s.LinkRepo(DefaultTeam, p.ID, github.Repo{ID: id, Owner: "acme", Name: "web", Installation: 7}, true)
		require(t, err == nil, "link: %v", err)
		ok, err := s.RefreshRepoInstallation(id, 7, c.name)
		require(t, err == nil && ok, "refresh: %v %v", ok, err)
		p, err = s.ProjectByRepo(id)
		require(t, err == nil && p.RepoURL == c.want && p.GitHubRepo == c.name, "%s renamed %s: %+v %v", c.url, c.name, p, err)
	}
}
