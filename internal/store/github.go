package store

import (
	"errors"
	"fmt"

	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/secrets"
)

// ErrExists is returned when saving a second GitHub App.
var ErrExists = errors.New("already exists")

// SaveGitHubApp stores the box's one GitHub App with its PEM, webhook secret
// and client secret sealed under key. A second App is ErrExists.
func (s *Store) SaveGitHubApp(key []byte, c github.Conversion) error {
	var sealed [3][]byte
	for i, v := range []string{c.PEM, c.WebhookSecret, c.ClientSecret} {
		b, err := secrets.Seal(key, []byte(v))
		if err != nil {
			return fmt.Errorf("seal github app: %w", err)
		}
		sealed[i] = b
	}
	err := mustAffect(s.db.Exec(`INSERT INTO github_app (id, app_id, slug, client_id, pem, webhook_secret, client_secret, created_at) VALUES (1, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
		c.ID, c.Slug, c.ClientID, sealed[0], sealed[1], sealed[2], now()))
	if errors.Is(err, ErrNotFound) {
		return ErrExists
	}
	return err
}

// GitHubApp opens the stored App: its id, client id and parsed private key
// (github.ParseKey, so under 2048 bits is refused), the webhook secret and
// the slug. No App is ErrNotFound; a wrong key fails to open.
func (s *Store) GitHubApp(key []byte) (app github.App, webhookSecret []byte, slug string, err error) {
	var pem, hook []byte
	err = s.db.QueryRow(`SELECT app_id, slug, client_id, pem, webhook_secret FROM github_app WHERE id = 1`).Scan(&app.ID, &slug, &app.ClientID, &pem, &hook)
	if err != nil {
		return github.App{}, nil, "", notFound(err)
	}
	plain, err := secrets.Open(key, pem)
	if err != nil {
		return github.App{}, nil, "", fmt.Errorf("open github app key: %w", err)
	}
	if app.Key, err = github.ParseKey(plain); err != nil {
		return github.App{}, nil, "", err
	}
	if webhookSecret, err = secrets.Open(key, hook); err != nil {
		return github.App{}, nil, "", fmt.Errorf("open github webhook secret: %w", err)
	}
	return app, webhookSecret, slug, nil
}

// LinkRepo links project (id or name, inside teamID) to r. r's installation
// is bound to teamID the first time any of its repos is linked; a project or
// installation of another team is ErrNotFound. A repo already linked to
// another project fails on the unique index.
func (s *Store) LinkRepo(teamID, project string, r github.Repo) (Project, error) {
	if r.ID <= 0 || r.Installation <= 0 {
		return Project{}, errors.New("link repo: repo and installation ids are required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Project{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	p, err := scanProject(tx.QueryRow(`SELECT `+projectCols+` FROM projects WHERE team_id = ? AND (id = ? OR name = ?)`, teamID, project, project))
	if err != nil {
		return Project{}, notFound(err)
	}
	if _, err := tx.Exec(`INSERT INTO github_installations (id, team_id, account) VALUES (?, ?, ?) ON CONFLICT (id) DO NOTHING`, r.Installation, teamID, r.Owner); err != nil {
		return Project{}, err
	}
	var owner string
	if err := tx.QueryRow(`SELECT team_id FROM github_installations WHERE id = ?`, r.Installation).Scan(&owner); err != nil {
		return Project{}, err
	}
	if owner != teamID {
		return Project{}, ErrNotFound
	}
	p.GitHubRepoID, p.GitHubRepo, p.InstallationID = r.ID, r.Owner+"/"+r.Name, r.Installation
	if err := mustAffect(tx.Exec(`UPDATE projects SET github_repo_id = ?, github_repo = ?, installation_id = ? WHERE id = ? AND team_id = ?`,
		p.GitHubRepoID, p.GitHubRepo, p.InstallationID, p.ID, teamID)); err != nil {
		return Project{}, fmt.Errorf("link repo: %w", err)
	}
	return p, tx.Commit()
}

// ProjectByRepo finds the project linked to a repo id, in any team. Callers
// act for GitHub (events), not for a token.
func (s *Store) ProjectByRepo(repoID int64) (Project, error) {
	if repoID == 0 {
		return Project{}, ErrNotFound
	}
	p, err := scanProject(s.db.QueryRow(`SELECT `+projectCols+` FROM projects WHERE github_repo_id = ?`, repoID))
	return p, notFound(err)
}

// SetInstallationSuspended records an installation suspended or not.
func (s *Store) SetInstallationSuspended(id int64, on bool) error {
	return mustAffect(s.db.Exec(`UPDATE github_installations SET suspended = ? WHERE id = ?`, on, id))
}
