package store

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"testing"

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
