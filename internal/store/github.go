package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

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

// GitHubSlug returns the App's slug.
func (s *Store) GitHubSlug() (string, error) {
	var slug string
	err := s.db.QueryRow(`SELECT slug FROM github_app WHERE id = 1`).Scan(&slug)
	return slug, notFound(err)
}

// GitHubOAuth opens the App's client id and secret, for signing users in.
func (s *Store) GitHubOAuth(key []byte) (clientID, clientSecret string, err error) {
	var sealed []byte
	if err := s.db.QueryRow(`SELECT client_id, client_secret FROM github_app WHERE id = 1`).Scan(&clientID, &sealed); err != nil {
		return "", "", notFound(err)
	}
	b, err := secrets.Open(key, sealed)
	if err != nil {
		return "", "", fmt.Errorf("open github client secret: %w", err)
	}
	return clientID, string(b), nil
}

// LinkRepo links project (id or name, inside teamID) to r. r's installation
// must be bound to teamID (AssignInstallation); with bindUnbound (the box
// owner linking) an unbound installation is bound to teamID in the same
// transaction. A project of another team, or an installation unbound or
// bound to another team, is ErrNotFound. A repo already linked to another
// project is ErrExists.
func (s *Store) LinkRepo(teamID, project string, r github.Repo, bindUnbound bool) (Project, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Project{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	p, err := linkRepo(tx, teamID, project, r, bindUnbound)
	if err != nil {
		return Project{}, err
	}
	return p, tx.Commit()
}

// ImportProject creates p in the actor's team linked to r and audits both
// steps, all or nothing. The errors are CreateProject's and LinkRepo's.
func (s *Store) ImportProject(a Actor, p Project, r github.Repo, bindUnbound bool, ip string) (Project, error) {
	p.TeamID = a.TeamID
	err := s.as(a, func(tx *sql.Tx) error {
		created, err := createProject(tx, p)
		if err != nil {
			return err
		}
		if p, err = linkRepo(tx, a.TeamID, created.ID, r, bindUnbound); err != nil {
			return err
		}
		who := a.TokenID
		if who == "" {
			who = a.UserID
		}
		for action, target := range map[string]string{
			"projects:create": p.Name,
			"projects:github": fmt.Sprintf("%s repo=%s id=%d installation=%d", p.Name, p.GitHubRepo, r.ID, r.Installation),
		} {
			if err := audit(tx, AuditEntry{TeamID: a.TeamID, Actor: who, Action: action, Target: target, IP: ip}); err != nil {
				return err
			}
		}
		return nil
	})
	return p, err
}

func linkRepo(tx *sql.Tx, teamID, project string, r github.Repo, bindUnbound bool) (Project, error) {
	if r.ID <= 0 || r.Installation <= 0 {
		return Project{}, errors.New("link repo: repo and installation ids are required")
	}
	p, err := scanProject(tx.QueryRow(`SELECT `+projectCols+` FROM projects WHERE team_id = ? AND (id = ? OR name = ?)`, teamID, project, project))
	if err != nil {
		return Project{}, notFound(err)
	}
	if bindUnbound {
		if _, err := tx.Exec(`INSERT INTO github_installations (id, team_id, account) VALUES (?, ?, ?) ON CONFLICT (id) DO NOTHING`, r.Installation, teamID, r.Owner); err != nil {
			return Project{}, err
		}
	}
	var owner string
	if err := tx.QueryRow(`SELECT team_id FROM github_installations WHERE id = ?`, r.Installation).Scan(&owner); err != nil {
		return Project{}, notFound(err)
	}
	if owner != teamID {
		return Project{}, ErrNotFound
	}
	var taken int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM projects WHERE github_repo_id = ? AND id != ?`, r.ID, p.ID).Scan(&taken); err != nil {
		return Project{}, err
	}
	if taken > 0 {
		return Project{}, ErrExists
	}
	// A fresh link starts from a fresh listing (the first only records), for
	// the new repo and the one it replaces, so changes made while unlinked
	// never build.
	if _, err := tx.Exec(`DELETE FROM github_poll WHERE repo_id IN (?, ?)`, r.ID, p.GitHubRepoID); err != nil {
		return Project{}, err
	}
	p.GitHubRepoID, p.GitHubRepo, p.InstallationID = r.ID, r.Owner+"/"+r.Name, r.Installation
	if err := mustAffect(tx.Exec(`UPDATE projects SET github_repo_id = ?, github_repo = ?, installation_id = ? WHERE id = ? AND team_id = ?`,
		p.GitHubRepoID, p.GitHubRepo, p.InstallationID, p.ID, teamID)); err != nil {
		return Project{}, fmt.Errorf("link repo: %w", err) // the unique index still guards a concurrent link
	}
	return p, nil
}

// InstallationTeam returns the team an installation is bound to; unbound is
// ErrNotFound.
func (s *Store) InstallationTeam(id int64) (string, error) {
	var team string
	err := s.db.QueryRow(`SELECT team_id FROM github_installations WHERE id = ?`, id).Scan(&team)
	return team, notFound(err)
}

// AssignInstallation binds installation id to teamID (the box owner's call),
// replacing any earlier binding. Projects of other teams linked to repos of
// that installation are unlinked, so the previous team loses access; their
// number is returned with the previous team ("" if unbound). An unknown team
// is ErrNotFound.
func (s *Store) AssignInstallation(id int64, teamID, account string) (prevTeam string, unlinked int64, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM teams WHERE id = ?`, teamID).Scan(&n); err != nil {
		return "", 0, err
	}
	if n == 0 {
		return "", 0, ErrNotFound
	}
	if err := tx.QueryRow(`SELECT team_id FROM github_installations WHERE id = ?`, id).Scan(&prevTeam); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", 0, err
	}
	if _, err := tx.Exec(`INSERT INTO github_installations (id, team_id, account) VALUES (?, ?, ?) ON CONFLICT (id) DO UPDATE SET team_id = excluded.team_id, account = excluded.account`, id, teamID, account); err != nil {
		return "", 0, err
	}
	if _, err := tx.Exec(`DELETE FROM github_poll WHERE repo_id IN (SELECT github_repo_id FROM projects WHERE installation_id = ? AND team_id != ?)`, id, teamID); err != nil {
		return "", 0, err
	}
	res, err := tx.Exec(`UPDATE projects SET github_repo_id = 0, github_repo = '', installation_id = 0 WHERE installation_id = ? AND team_id != ?`, id, teamID)
	if err != nil {
		return "", 0, err
	}
	if unlinked, err = res.RowsAffected(); err != nil {
		return "", 0, err
	}
	return prevTeam, unlinked, tx.Commit()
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

// InstallationProjects returns the projects linked through installation id
// that belong to the team it is bound to (an unbound installation has none).
func (s *Store) InstallationProjects(id int64) ([]Project, error) {
	return s.projects(`WHERE installation_id = ? AND team_id = (SELECT team_id FROM github_installations WHERE id = ?) ORDER BY name`, id, id)
}

// UnlinkProject drops project id's link to its GitHub repo, and the repo's
// last listing.
func (s *Store) UnlinkProject(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if _, err := tx.Exec(`DELETE FROM github_poll WHERE repo_id = (SELECT github_repo_id FROM projects WHERE id = ?)`, id); err != nil {
		return err
	}
	if err := mustAffect(tx.Exec(`UPDATE projects SET github_repo_id = 0, github_repo = '', installation_id = 0 WHERE id = ?`, id)); err != nil {
		return err
	}
	return tx.Commit()
}

// InstallationSuspended reports whether installation id is suspended; an
// unknown installation is ErrNotFound.
func (s *Store) InstallationSuspended(id int64) (bool, error) {
	var on bool
	err := s.db.QueryRow(`SELECT suspended FROM github_installations WHERE id = ?`, id).Scan(&on)
	return on, notFound(err)
}

// SetInstallationSuspended records an installation suspended or not.
func (s *Store) SetInstallationSuspended(id int64, on bool) error {
	return mustAffect(s.db.Exec(`UPDATE github_installations SET suspended = ? WHERE id = ?`, on, id))
}

// RecordDelivery records a webhook delivery id; fresh is false if it was
// already recorded.
func (s *Store) RecordDelivery(id string) (fresh bool, err error) {
	res, err := s.db.Exec(`INSERT INTO github_deliveries (id, received_at) VALUES (?, ?) ON CONFLICT (id) DO NOTHING`, id, now())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ForgetDelivery drops a recorded delivery id, so a redelivery of an event
// that could not be queued is processed.
func (s *Store) ForgetDelivery(id string) error {
	_, err := s.db.Exec(`DELETE FROM github_deliveries WHERE id = ?`, id)
	return err
}

// PruneDeliveries drops delivery ids received before before.
func (s *Store) PruneDeliveries(before time.Time) error {
	_, err := s.db.Exec(`DELETE FROM github_deliveries WHERE received_at < ?`, before.UnixNano())
	return err
}

// RefreshRepoInstallation checks a repo event's installation against the
// project linked to repoID and, when it may act, applies the installation id
// and owner/name to the link (a repo can move between installations or be
// renamed). A github.com clone URL that no longer names the repo follows, since
// clones refuse GitHub's redirect from the old name. ok is true only when a project is linked to repoID, installation
// is bound to that project's team, and installation is not suspended. Any
// other installation leaves the link alone, so its tokens never reach
// another team's project.
func (s *Store) RefreshRepoInstallation(repoID, installation int64, repo string) (ok bool, err error) {
	if repoID <= 0 || installation <= 0 {
		return false, errors.New("refresh repo installation: repo and installation ids are required")
	}
	var suspended bool
	err = s.db.QueryRow(`SELECT i.suspended FROM projects p JOIN github_installations i ON i.team_id = p.team_id
		WHERE p.github_repo_id = ? AND i.id = ?`, repoID, installation).Scan(&suspended)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// GitHub names are case insensitive.
	if _, err := s.db.Exec(`UPDATE projects SET installation_id = ?1, github_repo = ?2,
		repo_url = CASE WHEN lower(repo_url) LIKE 'https://github.com/%' AND lower(repo_url) NOT IN (lower('https://github.com/' || ?2), lower('https://github.com/' || ?2 || '.git'))
			THEN 'https://github.com/' || ?2 ELSE repo_url END
		WHERE github_repo_id = ?3 AND team_id = (SELECT team_id FROM github_installations WHERE id = ?1)`,
		installation, repo, repoID); err != nil {
		return false, err
	}
	return !suspended, nil
}

// GitHubWebhook returns only the App id and the opened webhook secret, for
// the unauthenticated webhook route: the private key is never opened there.
// No App is ErrNotFound.
func (s *Store) GitHubWebhook(key []byte) (appID int64, secret []byte, err error) {
	var hook []byte
	if err := s.db.QueryRow(`SELECT app_id, webhook_secret FROM github_app WHERE id = 1`).Scan(&appID, &hook); err != nil {
		return 0, nil, notFound(err)
	}
	if secret, err = secrets.Open(key, hook); err != nil {
		return 0, nil, fmt.Errorf("open github webhook secret: %w", err)
	}
	return appID, secret, nil
}

// GitHubPoll is the last listing of a linked repo (see the github_poll table).
type GitHubPoll struct {
	RepoID                  int64
	BranchesETag, PullsETag string
	Branches, Pulls         string // JSON
}

// GitHubPoll returns repo repoID's last listing; none yet is ErrNotFound.
func (s *Store) GitHubPoll(repoID int64) (GitHubPoll, error) {
	g := GitHubPoll{RepoID: repoID}
	err := s.db.QueryRow(`SELECT branches_etag, pulls_etag, branches, pulls FROM github_poll WHERE repo_id = ?`, repoID).
		Scan(&g.BranchesETag, &g.PullsETag, &g.Branches, &g.Pulls)
	return g, notFound(err)
}

// SaveGitHubPoll stores g as its repo's last listing.
func (s *Store) SaveGitHubPoll(g GitHubPoll) error {
	_, err := s.db.Exec(`INSERT INTO github_poll (repo_id, branches_etag, pulls_etag, branches, pulls) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (repo_id) DO UPDATE SET branches_etag = excluded.branches_etag, pulls_etag = excluded.pulls_etag, branches = excluded.branches, pulls = excluded.pulls`,
		g.RepoID, g.BranchesETag, g.PullsETag, g.Branches, g.Pulls)
	return err
}

// BoundInstallations lists the installations bound to a team (Account is
// the stored account login).
func (s *Store) BoundInstallations() ([]github.Installation, error) {
	rows, err := s.db.Query(`SELECT id, account, suspended FROM github_installations ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []github.Installation
	for rows.Next() {
		var i github.Installation
		if err := rows.Scan(&i.ID, &i.Account, &i.Suspended); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}
