// Package store is hanrel's SQLite state: teams, projects, deploys, sealed
// env, hashed API tokens, and the append-only audit log. All SQL is parameterized.
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"os"
	"time"

	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/validate"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

// ErrNotFound is returned for missing rows, and for rows in another team.
var ErrNotFound = errors.New("not found")

// DefaultTeam is the ID of the team Open creates.
const DefaultTeam = "default"

const defaultTokenTTL = 90 * 24 * time.Hour

type Project struct {
	ID      string `json:"id"`
	TeamID  string `json:"teamId"`
	Name    string `json:"name"`
	RepoURL string `json:"repoUrl"`
	Branch  string `json:"branch"`
	// Port is the primary service's port: set by CreateProject, then only read.
	Port int `json:"port"`
	// PrivateEgress lets the project's runtime containers (never its builds)
	// reach private network ranges; see egress.NS.SyncOptIn.
	PrivateEgress bool `json:"privateEgress"`
	// GitHubRepoID is the linked repo's immutable id (0: not linked),
	// GitHubRepo its owner/name, InstallationID the App installation.
	GitHubRepoID   int64  `json:"githubRepoId"`
	GitHubRepo     string `json:"githubRepo"`
	InstallationID int64  `json:"installationId"`
	// ForkPreviewEnv gives fork PR previews the preview env.
	ForkPreviewEnv bool      `json:"forkPreviewEnv"`
	CreatedAt      time.Time `json:"createdAt"`
	// Deleting is set while the project is being deleted, DeleteError once a
	// deletion stopped: without Deleting, before anything was deleted.
	Deleting    bool   `json:"deleting"`
	DeleteError string `json:"deleteError,omitempty"`
	DeleteStage int    `json:"-"` // DeleteNone, DeleteBackingUp or DeleteRemoving
	SkipFinal   bool   `json:"-"` // deleting: without final backups
}

// Deploy.Status is one of "building", "starting", "live", "failed", "superseded".
// ContainerID, Addr and Env are internal and never serialized.
type Deploy struct {
	ID          string `json:"id"`
	ProjectID   string `json:"projectId"`
	Ref         string `json:"ref"`
	Commit      string `json:"commit"`
	Image       string `json:"image"`
	ContainerID string `json:"-"`
	Addr        string `json:"-"`
	Status      string `json:"status"`
	Error       string `json:"error"`
	// Env is the project's sealed env (key to ciphertext) when the deploy was
	// made. It is set by CreateDeploy only: a deploy is immutable.
	Env       map[string][]byte `json:"-"`
	CreatedAt time.Time         `json:"createdAt"`
	// PreviewID is the preview the deploy belongs to; "" is production.
	PreviewID string `json:"previewId"`
	// ServiceID is the service it deploys, and Config how that service ran
	// when the deploy was made. Both are set by CreateDeploy only.
	ServiceID string        `json:"serviceId"`
	Config    ServiceConfig `json:"config"`
	// PlainEnv are the keys of Env whose value hanrel.yaml set: it is in the
	// repo, so it is not redacted. Set by CreateDeploy only.
	PlainEnv []string `json:"-"`
	// BuiltAt is when the build ended (nil for a rollback: nothing is built),
	// FinishedAt when the deploy first went live or failed. The store sets
	// both; nil also means the deploy predates them.
	BuiltAt    *time.Time `json:"builtAt"`
	FinishedAt *time.Time `json:"finishedAt"`
	// Restarts is nil until the app ends by itself while live. RecordRestarts
	// sets it.
	Restarts *Restarts `json:"restarts,omitempty"`
}

// Restarts is how often a live app ended by itself and Docker started it again,
// and when and why it last did.
type Restarts struct {
	Count       int       `json:"count"`
	OutOfMemory int       `json:"outOfMemory"` // how many of them were for memory
	Killed      int       `json:"killed"`      // how many more were killed and Docker did not say why: probably for memory
	At          time.Time `json:"at"`
	Reason      string    `json:"reason"`
}

// Token.ProjectID "" means the token covers the whole team.
type Token struct {
	ID        string    `json:"id"`
	TeamID    string    `json:"teamId"`
	ProjectID string    `json:"projectId"`
	Actions   []string  `json:"actions"`
	ExpiresAt time.Time `json:"expiresAt"`
	// UserID is the user who made the token ("" is none, as for a bootstrap
	// token), Role that user's current role in the team, set by AuthToken.
	UserID string `json:"userId"`
	Role   string `json:"-"`
	Name   string `json:"name"`
	// Admin is an admin token (AdminAction) of no user, set by the API.
	Admin bool `json:"-"`
}

// AuditEntry.ActorName is the name of the user or token Actor is, if known.
type AuditEntry struct {
	ID        int64  `json:"id"`
	TeamID    string `json:"teamId"`
	Actor     string `json:"actor"`
	ActorName string `json:"actorName"`

	Action string    `json:"action"`
	Target string    `json:"target"`
	IP     string    `json:"ip"`
	At     time.Time `json:"at"`
}

type Store struct{ db *sql.DB }

// Open opens (creating if needed, mode 0600) the database at path, applies
// the schema, and ensures the default team exists.
func Open(path string) (*Store, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // path is the operator configured database file, not user input
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	// _txlock=immediate: a transaction takes the write lock at BEGIN, where
	// busy_timeout waits for it. A deferred one that reads, then writes after
	// another connection committed (the GitHub poll loop writes while the API
	// does) fails at once with SQLITE_BUSY instead.
	dsn := (&url.URL{Scheme: "file", Opaque: url.PathEscape(path), RawQuery: "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_txlock=immediate"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close() // already failing; the original error is returned
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := migrate(db); err != nil {
		_ = db.Close() // already failing; the original error is returned
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO teams (id, name, created_at) VALUES (?, ?, ?)`, DefaultTeam, DefaultTeam, now()); err != nil {
		_ = db.Close() // already failing; the original error is returned
		return nil, fmt.Errorf("create default team: %w", err)
	}
	return &Store{db: db}, nil
}

// migrate adds the columns later phases introduced to a database made by an
// earlier one. schema.sql only creates missing tables.
func migrate(db *sql.DB) error {
	if err := addColumns(db, []column{
		{"projects", "private_egress", "INTEGER NOT NULL DEFAULT 0"},
		{"projects", "github_repo_id", "INTEGER NOT NULL DEFAULT 0"},
		{"projects", "github_repo", "TEXT NOT NULL DEFAULT ''"},
		{"projects", "installation_id", "INTEGER NOT NULL DEFAULT 0"},
		{"projects", "fork_preview_env", "INTEGER NOT NULL DEFAULT 0"},
		{"projects", "deleting", "INTEGER NOT NULL DEFAULT 0"},
		{"projects", "delete_error", "TEXT NOT NULL DEFAULT ''"},
		{"projects", "skip_final", "INTEGER NOT NULL DEFAULT 0"},
		{"deploys", "preview_id", "TEXT NOT NULL DEFAULT ''"},
		{"deploys", "service_id", "TEXT NOT NULL DEFAULT ''"},
		{"deploys", "config", "TEXT NOT NULL DEFAULT '{}'"},
		{"databases", "skip_final", "INTEGER NOT NULL DEFAULT 0"},
		{"database_links", "managed", "INTEGER NOT NULL DEFAULT 0"},
		{"deploys", "built_at", "INTEGER NOT NULL DEFAULT 0"},
		{"deploys", "finished_at", "INTEGER NOT NULL DEFAULT 0"},
		{"tokens", "name", "TEXT NOT NULL DEFAULT ''"},
		{"tokens", "created_at", "INTEGER NOT NULL DEFAULT 0"},
		{"users", "totp_secret", "BLOB"},
		{"users", "totp_step", "INTEGER NOT NULL DEFAULT 0"},
		{"users", "github_id", "INTEGER NOT NULL DEFAULT 0"},
		{"users", "github_login", "TEXT NOT NULL DEFAULT ''"},
	}); err != nil {
		return err
	}
	if err := migrateEnv(db); err != nil {
		return err
	}
	if err := migrateTokens(db); err != nil {
		return err
	}
	if err := migrateServices(db); err != nil {
		return err
	}
	if err := addColumns(db, []column{
		{"env", "generated", "INTEGER NOT NULL DEFAULT 0"},
		{"services", "left_commit", "TEXT NOT NULL DEFAULT ''"},
		{"deploys", "plain_env", "TEXT NOT NULL DEFAULT '[]'"},
		{"domains", "reaches", "INTEGER NOT NULL DEFAULT 0"},
		{"deploys", "restarts", "INTEGER NOT NULL DEFAULT 0"},
		{"deploys", "restarts_oom", "INTEGER NOT NULL DEFAULT 0"},
		{"deploys", "restarts_killed", "INTEGER NOT NULL DEFAULT 0"},
		{"deploys", "restarted_at", "INTEGER NOT NULL DEFAULT 0"},
		{"deploys", "restart_reason", "TEXT NOT NULL DEFAULT ''"},
		{"databases", "restarts", "INTEGER NOT NULL DEFAULT 0"},
		{"databases", "restarted_at", "INTEGER NOT NULL DEFAULT 0"},
		{"databases", "restart_reason", "TEXT NOT NULL DEFAULT ''"},
	}); err != nil {
		return err
	}
	if err := migrateBackups(db); err != nil {
		return err
	}
	_, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS projects_github_repo ON projects(github_repo_id) WHERE github_repo_id != 0;
CREATE UNIQUE INDEX IF NOT EXISTS users_github ON users(github_id) WHERE github_id != 0;
CREATE INDEX IF NOT EXISTS deploys_preview ON deploys(preview_id, created_at);
CREATE INDEX IF NOT EXISTS deploys_service ON deploys(service_id, preview_id, created_at);` + deletionTriggers)
	return err
}

type column struct{ table, name, def string }

// addColumns adds the columns a table does not have yet. Every field is a
// constant of migrate.
func addColumns(db *sql.DB, cols []column) error {
	for _, c := range cols {
		ok, err := hasColumn(db, c.table, c.name)
		if err != nil {
			return err
		}
		if !ok {
			if _, err := db.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.name + ` ` + c.def); err != nil { //nolint:gosec // constants, see above
				return err
			}
		}
	}
	return nil
}

func hasColumn(db *sql.DB, table, column string) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n)
	return n > 0, err
}

// migrateEnv rebuilds a Phase 2 env table (keyed by project and key) with
// the environment column, every existing key in production. SQLite cannot
// change a primary key in place.
func migrateEnv(db *sql.DB) error {
	if ok, err := hasColumn(db, "env", "environment"); err != nil || ok { // also every env table keyed by service
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if _, err := tx.Exec(`CREATE TABLE env_new (
  project_id  TEXT NOT NULL REFERENCES projects(id),
  environment TEXT NOT NULL DEFAULT 'production' CHECK (environment IN ('production', 'preview')),
  key         TEXT NOT NULL,
  sealed      BLOB NOT NULL,
  PRIMARY KEY (project_id, environment, key)
);
INSERT INTO env_new (project_id, environment, key, sealed) SELECT project_id, 'production', key, sealed FROM env;
DROP TABLE env;
ALTER TABLE env_new RENAME TO env;`); err != nil {
		return fmt.Errorf("env environments: %w", err)
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

func now() int64 { return time.Now().UnixNano() }

func newID(prefix string) string {
	b := make([]byte, 12)
	rand.Read(b)
	return prefix + hex.EncodeToString(b) // the '_' keeps IDs disjoint from project names
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func mustAffect(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) CreateTeam(name string) (string, error) {
	id := newID("tm_")
	_, err := s.db.Exec(`INSERT INTO teams (id, name, created_at) VALUES (?, ?, ?)`, id, name, now())
	return id, err
}

// CreateProject validates the name, which is globally unique because it is the
// subdomain, and creates the project with its primary service (p.Port, 3000
// if 0). A name another service's host uses is ErrHostTaken.
func (s *Store) CreateProject(p Project) (Project, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Project{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if p, err = createProject(tx, p); err != nil {
		return Project{}, err
	}
	return p, tx.Commit()
}

func createProject(tx *sql.Tx, p Project) (Project, error) {
	if err := validate.ProjectName(p.Name); err != nil {
		return Project{}, err
	}
	if p.Branch == "" {
		p.Branch = "main"
	}
	if err := validate.Ref(p.Branch); err != nil {
		return Project{}, err
	}
	p.ID, p.CreatedAt = newID("p_"), time.Now()
	if _, err := tx.Exec(`INSERT INTO projects (id, team_id, name, repo_url, branch, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		p.ID, p.TeamID, p.Name, p.RepoURL, p.Branch, p.CreatedAt.UnixNano()); err != nil {
		return Project{}, fmt.Errorf("create project: %w", err)
	}
	svc, err := insertService(tx, Service{ProjectID: p.ID, Name: PrimaryName, Type: TypeWeb, Host: p.Name, Primary: true, Config: ServiceConfig{Port: p.Port}})
	if err != nil {
		return Project{}, err
	}
	p.Port = svc.Config.Port
	return p, nil
}

const projectCols = `id, team_id, name, repo_url, branch, COALESCE((SELECT json_extract(config, '$.port') FROM services WHERE project_id = projects.id AND is_primary = 1), 0), private_egress, github_repo_id, github_repo, installation_id, fork_preview_env, deleting, delete_error, skip_final, created_at`

func scanProject(row interface{ Scan(...any) error }) (Project, error) {
	var p Project
	var at int64
	err := row.Scan(&p.ID, &p.TeamID, &p.Name, &p.RepoURL, &p.Branch, &p.Port, &p.PrivateEgress, &p.GitHubRepoID, &p.GitHubRepo, &p.InstallationID, &p.ForkPreviewEnv, &p.DeleteStage, &p.DeleteError, &p.SkipFinal, &at)
	p.CreatedAt, p.Deleting = time.Unix(0, at), p.DeleteStage != DeleteNone
	return p, err
}

// GetProject finds a project by ID or name inside teamID only.
func (s *Store) GetProject(teamID, idOrName string) (Project, error) {
	p, err := scanProject(s.db.QueryRow(`SELECT `+projectCols+` FROM projects WHERE team_id = ? AND (id = ? OR name = ?)`, teamID, idOrName, idOrName))
	return p, notFound(err)
}

// ProjectByID finds a project by ID in any team. It is not team scoped:
// callers must have authorized the request already (deploy, restore).
func (s *Store) ProjectByID(id string) (Project, error) {
	p, err := scanProject(s.db.QueryRow(`SELECT `+projectCols+` FROM projects WHERE id = ?`, id))
	return p, notFound(err)
}

// ProjectChange names what a request changes of a project; nil stays.
type ProjectChange struct {
	// PrivateEgress lets the project's production containers reach private
	// networks.
	PrivateEgress *bool `json:"privateEgress"`
	// ForkPreviewEnv gives fork pull request previews the preview env, and a
	// Postgres of their own.
	ForkPreviewEnv *bool `json:"forkPreviewEnv"`
	// Branch is the production branch. An owner's to change.
	Branch *string `json:"branch"`
}

// ChangeProject writes what c names, all of it or nothing.
func (s *Store) ChangeProject(by Actor, projectID string, c ProjectChange) (Project, error) {
	if err := s.write(by, projectID, func(tx *sql.Tx) error {
		if c.Branch != nil {
			if err := s.setBranch(tx, projectID, *c.Branch); err != nil {
				return err
			}
		}
		return mustAffect(tx.Exec(`UPDATE projects SET private_egress = COALESCE(?, private_egress), fork_preview_env = COALESCE(?, fork_preview_env) WHERE id = ?`, c.PrivateEgress, c.ForkPreviewEnv, projectID))
	}); err != nil {
		return Project{}, err
	}
	return s.ProjectByID(projectID)
}

func (s *Store) ListProjects(teamID string) ([]Project, error) {
	return s.projects(`WHERE team_id = ? ORDER BY name`, teamID)
}

// AllProjects returns the projects of every team.
func (s *Store) AllProjects() ([]Project, error) { return s.projects(`ORDER BY name`) }

// PrivateEgressProjects returns the opted in projects of every team, for
// the egress sync.
func (s *Store) PrivateEgressProjects() ([]Project, error) {
	return s.projects(`WHERE private_egress = 1 ORDER BY name`)
}

func (s *Store) projects(query string, args ...any) ([]Project, error) {
	rows, err := s.db.Query(`SELECT `+projectCols+` FROM projects `+query, args...) //nolint:gosec // projectCols and every query passed here are constants; values are bound as args
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CreateDeploy records a deploy. Without a ServiceID it is one of the
// project's primary service, with that service's current config.
func (s *Store) CreateDeploy(d Deploy) (Deploy, error) {
	if d.ServiceID == "" {
		svc, err := s.PrimaryService(d.ProjectID)
		if err != nil {
			return Deploy{}, fmt.Errorf("primary service: %w", err)
		}
		d.ServiceID, d.Config = svc.ID, svc.Config
	}
	return insertDeploy(s.db, d)
}

func insertDeploy(q querier, d Deploy) (Deploy, error) {
	d.Config = d.Config.normalize()
	cfg, err := json.Marshal(d.Config)
	if err != nil {
		return Deploy{}, err
	}
	if d.PlainEnv == nil {
		d.PlainEnv = []string{}
	}
	plain, err := json.Marshal(d.PlainEnv)
	if err != nil {
		return Deploy{}, err
	}
	if d.Status == "" {
		d.Status = "building"
	}
	if d.Env == nil {
		d.Env = map[string][]byte{}
	}
	env, err := json.Marshal(d.Env)
	if err != nil {
		return Deploy{}, err
	}
	d.ID, d.CreatedAt = newID("d_"), time.Now()
	_, err = q.Exec(`INSERT INTO deploys (id, project_id, ref, commit_sha, image, container_id, addr, status, error, env, created_at, preview_id, service_id, config, plain_env) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.ProjectID, d.Ref, d.Commit, d.Image, d.ContainerID, d.Addr, d.Status, d.Error, string(env), d.CreatedAt.UnixNano(), d.PreviewID, d.ServiceID, string(cfg), string(plain))
	if err != nil {
		return Deploy{}, fmt.Errorf("create deploy: %w", err)
	}
	return d, nil
}

// PromoteDeploy marks newID live and, when prevID is not empty, prevID
// superseded, in one transaction: either both change or neither does.
func (s *Store) PromoteDeploy(newID, prevID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if prevID != "" {
		if err := mustAffect(tx.Exec(`UPDATE deploys SET status = 'superseded' WHERE id = ?`, prevID)); err != nil {
			return err
		}
	}
	if err := mustAffect(tx.Exec(`UPDATE deploys SET status = 'live', error = '', finished_at = CASE WHEN finished_at = 0 THEN ? ELSE finished_at END WHERE id = ?`, now(), newID)); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateDeploy overwrites every mutable field of the deploy with ID d.ID.
// Env is not mutable. The step from building to starting stamps built_at, and
// the first live or failed one finished_at.
func (s *Store) UpdateDeploy(d Deploy) error {
	t := now()
	return mustAffect(s.db.Exec(`UPDATE deploys SET
  built_at = CASE WHEN status = 'building' AND ? = 'starting' THEN ? ELSE built_at END,
  finished_at = CASE WHEN finished_at = 0 AND status IN ('building', 'starting') AND ? IN ('live', 'failed') THEN ? ELSE finished_at END,
  commit_sha = ?, image = ?, container_id = ?, addr = ?, status = ?, error = ? WHERE id = ?`,
		d.Status, t, d.Status, t, d.Commit, d.Image, d.ContainerID, d.Addr, d.Status, d.Error, d.ID))
}

// RecordRestarts adds how often container, a live deploy's, ended by itself, and
// keeps when and why it last did. It reports false, and changes nothing, if the deploy is
// not live in that container or this was recorded before.
func (s *Store) RecordRestarts(deployID, container string, r Restarts) (bool, error) {
	err := mustAffect(s.db.Exec(`UPDATE deploys SET restarts = restarts + ?5, restarts_oom = restarts_oom + ?6, restarts_killed = restarts_killed + ?7, restarted_at = ?1, restart_reason = ?2
  WHERE id = ?3 AND container_id = ?4 AND status = 'live' AND restarted_at < ?1`, r.At.UnixNano(), r.Reason, deployID, container, r.Count, r.OutOfMemory, r.Killed))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

const deployCols = `id, project_id, ref, commit_sha, image, container_id, addr, status, error, env, created_at, preview_id, service_id, config, plain_env, built_at, finished_at, restarts, restarts_oom, restarts_killed, restarted_at, restart_reason`

func scanDeploy(row interface{ Scan(...any) error }) (Deploy, error) {
	var d Deploy
	var at, built, finished, restarted int64
	var re Restarts
	var env, cfg, plain string
	if err := row.Scan(&d.ID, &d.ProjectID, &d.Ref, &d.Commit, &d.Image, &d.ContainerID, &d.Addr, &d.Status, &d.Error, &env, &at, &d.PreviewID, &d.ServiceID, &cfg, &plain, &built, &finished, &re.Count, &re.OutOfMemory, &re.Killed, &restarted, &re.Reason); err != nil {
		return d, err
	}
	d.CreatedAt, d.BuiltAt, d.FinishedAt = time.Unix(0, at), optionalTime(built), optionalTime(finished)
	if re.Count > 0 {
		re.At = time.Unix(0, restarted)
		d.Restarts = &re
	}
	if err := json.Unmarshal([]byte(env), &d.Env); err != nil {
		return d, fmt.Errorf("deploy env snapshot: %w", err)
	}
	if err := json.Unmarshal([]byte(cfg), &d.Config); err != nil {
		return d, fmt.Errorf("deploy config: %w", err)
	}
	if err := json.Unmarshal([]byte(plain), &d.PlainEnv); err != nil {
		return d, fmt.Errorf("deploy plain env: %w", err)
	}
	d.Config = d.Config.normalize()
	return d, nil
}

// optionalTime is a stored time, nil for 0.
func optionalTime(ns int64) *time.Time {
	if ns == 0 {
		return nil
	}
	t := time.Unix(0, ns)
	return &t
}

func (s *Store) deploys(query string, args ...any) ([]Deploy, error) {
	rows, err := s.db.Query(`SELECT `+deployCols+` FROM deploys `+query, args...) //nolint:gosec // deployCols and every query passed here are constants; values are bound as args
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []Deploy
	for rows.Next() {
		d, err := scanDeploy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) GetDeploy(id string) (Deploy, error) {
	d, err := scanDeploy(s.db.QueryRow(`SELECT `+deployCols+` FROM deploys WHERE id = ?`, id))
	return d, notFound(err)
}

// ListDeploys returns up to limit deploys of a project, or of one of its
// services (see servicesAnywhere) when idOrName is not empty, newest first.
func (s *Store) ListDeploys(projectID, idOrName string, limit int) ([]Deploy, error) {
	return s.deploys(`WHERE project_id = ?1 AND (?2 = '' OR service_id IN (`+servicesAnywhere+`)) ORDER BY created_at DESC, rowid DESC LIMIT ?3`, projectID, idOrName, limit)
}

// ListSlotDeploys returns every deploy, of every service, of one preview of a
// project, or of its production when previewID is "", newest first.
func (s *Store) ListSlotDeploys(projectID, previewID string) ([]Deploy, error) {
	return s.deploys(`WHERE project_id = ? AND preview_id = ? ORDER BY created_at DESC, rowid DESC`, projectID, previewID)
}

// ListLiveDeploys returns live deploys across all teams, for Restore.
func (s *Store) ListLiveDeploys() ([]Deploy, error) {
	return s.deploys(`WHERE status = 'live' ORDER BY created_at, rowid`)
}

// InterruptedDeploys returns deploys left in building or starting across all
// teams, for Restore.
func (s *Store) InterruptedDeploys() ([]Deploy, error) {
	return s.deploys(`WHERE status IN ('building', 'starting') ORDER BY created_at, rowid`)
}

// RetiredWithContainer returns superseded and failed deploys that still
// record a container, across all teams, for Restore to stop.
func (s *Store) RetiredWithContainer() ([]Deploy, error) {
	return s.deploys(`WHERE status IN ('superseded', 'failed') AND container_id != '' ORDER BY created_at, rowid`)
}

// HasSealedData reports whether any env value, deploy env snapshot, GitHub
// App, setting or TOTP secret is stored, so a missing master key would lose data.
func (s *Store) HasSealedData() (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM env) OR EXISTS (SELECT 1 FROM blueprint_env) OR EXISTS (SELECT 1 FROM deploys WHERE env NOT IN ('', '{}', 'null')) OR EXISTS (SELECT 1 FROM github_app) OR EXISTS (SELECT 1 FROM settings) OR EXISTS (SELECT 1 FROM users WHERE totp_secret IS NOT NULL) OR EXISTS (SELECT 1 FROM databases) OR EXISTS (SELECT 1 FROM backup_targets) OR EXISTS (SELECT 1 FROM webhooks)`).Scan(&n)
	return n == 1, err
}

// SettingDNS is the DNS provider setting: JSON {"provider", "token"}.
const SettingDNS = "dns"

// SetSetting stores value sealed under key as setting name, replacing it.
func (s *Store) SetSetting(key []byte, name string, value []byte) error {
	sealed, err := secrets.Seal(key, value)
	if err != nil {
		return fmt.Errorf("seal setting: %w", err)
	}
	_, err = s.db.Exec(`INSERT INTO settings (key, sealed) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET sealed = excluded.sealed`, name, sealed)
	return err
}

// DropSetting removes setting name, if it is set.
func (s *Store) DropSetting(name string) error {
	_, err := s.db.Exec(`DELETE FROM settings WHERE key = ?`, name)
	return err
}

// Setting opens setting name; ErrNotFound if it is not set.
func (s *Store) Setting(key []byte, name string) ([]byte, error) {
	var sealed []byte
	if err := s.db.QueryRow(`SELECT sealed FROM settings WHERE key = ?`, name).Scan(&sealed); err != nil {
		return nil, notFound(err)
	}
	v, err := secrets.Open(key, sealed)
	if err != nil {
		return nil, fmt.Errorf("open setting %s: %w", name, err)
	}
	return v, nil
}

// The environments env values live in. Production deploys read only
// production; previews read only preview.
const (
	EnvProduction = "production"
	EnvPreview    = "preview"
)

func checkEnvironment(environment string) error {
	if environment != EnvProduction && environment != EnvPreview {
		return fmt.Errorf("%w: environment: must be %s or %s", validate.ErrInvalid, EnvProduction, EnvPreview)
	}
	return nil
}

// ErrManaged means hanrel.yaml sets this value, so the API cannot.
var ErrManaged = errors.New("set by hanrel.yaml")

// SetEnv stores a sealed value under a validated key in one environment of a
// service, replacing any previous value there. It is refused with ErrManaged
// while hanrel.yaml sets the key, since the file's value would hide it.
func (s *Store) SetEnv(serviceID, environment, key string, sealed []byte) error {
	if err := checkEnvironment(environment); err != nil {
		return err
	}
	if err := validate.EnvKey(key); err != nil {
		return err
	}
	res, err := s.db.Exec(`INSERT INTO env (service_id, environment, key, sealed) SELECT ?1, ?2, ?3, ?4
  WHERE NOT EXISTS (SELECT 1 FROM blueprint_env WHERE service_id = ?1 AND environment = ?2 AND key = ?3)
    AND NOT EXISTS (SELECT 1 FROM database_links WHERE service_id = ?1 AND ?2 = 'production' AND key = ?3 AND managed != 0)
    AND NOT EXISTS (SELECT 1 FROM service_links WHERE service_id = ?1 AND ?2 = 'production' AND key = ?3 AND managed != 0)
  ON CONFLICT (service_id, environment, key) DO UPDATE SET sealed = excluded.sealed, generated = 0`, serviceID, environment, key, sealed)
	if err := mustAffect(res, err); errors.Is(err, ErrNotFound) {
		return ErrManaged
	} else if err != nil {
		return err
	}
	return nil
}

// Env returns the sealed values one environment of a service runs with, by
// key: the ones set through the API with hanrel.yaml's on top.
func (s *Store) Env(serviceID, environment string) (map[string][]byte, error) {
	out, err := s.OwnEnv(serviceID, environment)
	if err != nil {
		return nil, err
	}
	file, err := s.BlueprintEnv(serviceID, environment)
	if err != nil {
		return nil, err
	}
	maps.Copy(out, file)
	return out, nil
}

// OwnEnv returns the values set through the API, or generated, alone: what a
// preview starts from, since its branch's file may set others.
func (s *Store) OwnEnv(serviceID, environment string) (map[string][]byte, error) {
	return s.envOf(`SELECT key, sealed FROM env WHERE service_id = ? AND environment = ?`, serviceID, environment)
}

// GeneratedEnv returns those of OwnEnv that hanrel made up and nobody replaced.
func (s *Store) GeneratedEnv(serviceID, environment string) (map[string][]byte, error) {
	return s.envOf(`SELECT key, sealed FROM env WHERE service_id = ? AND environment = ? AND generated = 1`, serviceID, environment)
}

// BlueprintEnv returns the values the production branch's hanrel.yaml sets.
func (s *Store) BlueprintEnv(serviceID, environment string) (map[string][]byte, error) {
	return s.envOf(`SELECT key, sealed FROM blueprint_env WHERE service_id = ? AND environment = ?`, serviceID, environment)
}

func (s *Store) envOf(query, serviceID, environment string) (map[string][]byte, error) {
	if err := checkEnvironment(environment); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(query, serviceID, environment)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := map[string][]byte{}
	for rows.Next() {
		var k string
		var v []byte
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func hashToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// CreateToken makes a token from 32 random bytes and stores only its SHA-256
// hash. The plaintext is returned once. A zero ExpiresAt means 90 days.
func (s *Store) CreateToken(t Token) (plaintext string, saved Token, err error) {
	return createToken(s.db, t)
}

func createToken(q querier, t Token) (plaintext string, saved Token, err error) {
	raw := make([]byte, 32)
	rand.Read(raw)
	plaintext = hex.EncodeToString(raw)
	if t.ExpiresAt.IsZero() {
		t.ExpiresAt = time.Now().Add(defaultTokenTTL)
	}
	if t.Actions == nil {
		t.Actions = []string{}
	}
	actions, err := json.Marshal(t.Actions)
	if err != nil {
		return "", Token{}, err
	}
	t.ID = newID("t_")
	_, err = q.Exec(`INSERT INTO tokens (id, team_id, project_id, actions, hash, expires_at, user_id, name, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.TeamID, t.ProjectID, string(actions), hashToken(plaintext), t.ExpiresAt.UnixNano(), t.UserID, t.Name, now())
	if err != nil {
		return "", Token{}, fmt.Errorf("create token: %w", err)
	}
	return plaintext, t, nil
}

// AuthToken returns the token for plaintext, or ErrNotFound if it is unknown,
// revoked or expired, or its user is no longer in the team. A token with a
// user comes back with that user's current role.
func (s *Store) AuthToken(plaintext string) (Token, error) {
	var t Token
	var actions string
	var exp int64
	err := s.db.QueryRow(`SELECT t.id, t.team_id, t.project_id, t.actions, t.expires_at, t.user_id, COALESCE(m.role, '')
FROM tokens t LEFT JOIN memberships m ON m.user_id = t.user_id AND m.team_id = t.team_id
WHERE t.hash = ? AND t.revoked_at IS NULL AND t.expires_at > ? AND (t.user_id = '' OR m.role IS NOT NULL)`,
		hashToken(plaintext), now()).Scan(&t.ID, &t.TeamID, &t.ProjectID, &actions, &exp, &t.UserID, &t.Role)
	if err != nil {
		return Token{}, notFound(err)
	}
	if err := json.Unmarshal([]byte(actions), &t.Actions); err != nil {
		return Token{}, fmt.Errorf("token actions: %w", err)
	}
	t.ExpiresAt = time.Unix(0, exp)
	return t, nil
}

// RevokeToken marks a token of teamID revoked. A non empty projectID limits
// it to tokens scoped to that project. Revoking twice keeps the first time.
func (s *Store) RevokeToken(teamID, projectID, id string) error {
	return mustAffect(s.db.Exec(`UPDATE tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ? AND team_id = ? AND (? = '' OR project_id = ?)`,
		now(), id, teamID, projectID, projectID))
}

// HasValidToken reports whether any token is unrevoked and unexpired.
func (s *Store) HasValidToken() (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM tokens WHERE revoked_at IS NULL AND expires_at > ?)`, now()).Scan(&n)
	return n == 1, err
}

// Audit appends an entry. Triggers reject any UPDATE or DELETE on the table.
func (s *Store) Audit(e AuditEntry) error { return audit(s.db, e) }

// ErrAudit means an audit entry could not be written, so what it was for did
// not happen. The database was busy or full: trying again later can work.
var ErrAudit = errors.New("audit write failed")

func audit(q querier, e AuditEntry) error {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	_, err := q.Exec(`INSERT INTO audit (team_id, actor, action, target, ip, at) VALUES (?, ?, ?, ?, ?, ?)`,
		e.TeamID, e.Actor, e.Action, e.Target, e.IP, e.At.UnixNano())
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAudit, err)
	}
	return nil
}

// ListAudit returns up to limit entries of a team, newest first.
func (s *Store) ListAudit(teamID string, limit int) ([]AuditEntry, error) {
	return s.ListAuditBefore(teamID, 0, limit)
}

// ListAuditBefore is ListAudit from the entry before entry before (0: from
// the newest).
func (s *Store) ListAuditBefore(teamID string, before int64, limit int) ([]AuditEntry, error) {
	if before <= 0 {
		before = math.MaxInt64
	}
	rows, err := s.db.Query(`SELECT a.id, a.team_id, a.actor, COALESCE(u.name, t.name, ''), a.action, a.target, a.ip, a.at
FROM audit a LEFT JOIN users u ON u.id = a.actor LEFT JOIN tokens t ON t.id = a.actor
WHERE a.team_id = ? AND a.id < ? ORDER BY a.id DESC LIMIT ?`, teamID, before, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var at int64
		if err := rows.Scan(&e.ID, &e.TeamID, &e.Actor, &e.ActorName, &e.Action, &e.Target, &e.IP, &at); err != nil {
			return nil, err
		}
		e.At = time.Unix(0, at)
		out = append(out, e)
	}
	return out, rows.Err()
}
