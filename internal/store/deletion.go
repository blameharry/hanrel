package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/blameharry/hanrel/internal/validate"
)

// ErrProjectDeleting means a project is being deleted, so nothing about it
// changes any more.
var ErrProjectDeleting = errors.New("the project is being deleted")

// How far the deletion of a project is (projects.deleting). While its
// databases are backed up everything runs on, and a failure ends the deletion.
// From DeleteRemoving on there is no way back, only on.
const (
	DeleteNone = iota
	DeleteBackingUp
	DeleteRemoving
)

// deletionTriggers keep anything new from starting in a project that is being
// deleted, whichever way it comes: the deletion walks what is there once.
const deletionTriggers = `
CREATE TRIGGER IF NOT EXISTS deleting_deploys BEFORE INSERT ON deploys WHEN (SELECT deleting FROM projects WHERE id = NEW.project_id) != 0
BEGIN SELECT RAISE(ABORT, 'the project is being deleted'); END;
CREATE TRIGGER IF NOT EXISTS deleting_services BEFORE INSERT ON services WHEN (SELECT deleting FROM projects WHERE id = NEW.project_id) != 0
BEGIN SELECT RAISE(ABORT, 'the project is being deleted'); END;
CREATE TRIGGER IF NOT EXISTS deleting_previews BEFORE INSERT ON previews WHEN (SELECT deleting FROM projects WHERE id = NEW.project_id) != 0
BEGIN SELECT RAISE(ABORT, 'the project is being deleted'); END;
CREATE TRIGGER IF NOT EXISTS deleting_revive BEFORE UPDATE OF state ON previews WHEN NEW.state = 'active' AND OLD.state != 'active' AND (SELECT deleting FROM projects WHERE id = NEW.project_id) != 0
BEGIN SELECT RAISE(ABORT, 'the project is being deleted'); END;
CREATE TRIGGER IF NOT EXISTS deleting_databases BEFORE INSERT ON databases WHEN (SELECT deleting FROM projects WHERE id = NEW.project_id) != 0
BEGIN SELECT RAISE(ABORT, 'the project is being deleted'); END;
CREATE TRIGGER IF NOT EXISTS deleting_domains BEFORE INSERT ON domains WHEN (SELECT deleting FROM projects WHERE id = NEW.project_id) != 0
BEGIN SELECT RAISE(ABORT, 'the project is being deleted'); END;
CREATE TRIGGER IF NOT EXISTS deleting_runs BEFORE INSERT ON cron_runs WHEN (SELECT deleting FROM projects WHERE id = NEW.project_id) = 2
BEGIN SELECT RAISE(ABORT, 'the project is being deleted'); END;
CREATE TRIGGER IF NOT EXISTS deleting_preview_servers BEFORE INSERT ON preview_servers WHEN (SELECT deleting FROM projects WHERE id = NEW.project_id) = 2
BEGIN SELECT RAISE(ABORT, 'the project is being deleted'); END;
CREATE TRIGGER IF NOT EXISTS deleting_preview_databases BEFORE INSERT ON preview_databases WHEN (SELECT p.deleting FROM projects p JOIN previews v ON v.project_id = p.id WHERE v.id = NEW.preview_id) = 2
BEGIN SELECT RAISE(ABORT, 'the project is being deleted'); END;
CREATE TRIGGER IF NOT EXISTS deleting_live BEFORE UPDATE OF status ON deploys WHEN NEW.status = 'live' AND OLD.status != 'live' AND (SELECT deleting FROM projects WHERE id = NEW.project_id) = 2
BEGIN SELECT RAISE(ABORT, 'the project is being deleted'); END;`

// migrateBackups rebuilds backups and backup_targets of an older database
// without their foreign key to projects, which SQLite cannot drop in place: a
// backup outlives its project.
func migrateBackups(db *sql.DB) error {
	var bound bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM pragma_foreign_key_list('backups')) OR EXISTS (SELECT 1 FROM pragma_foreign_key_list('backup_targets'))`).Scan(&bound); err != nil || !bound {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	const cols = `id, project_id, database_id, database_name, engine, version, kind, status, error, size, sha256, local, remote, settings, started_at, finished_at`
	const target = `project_id, endpoint, region, bucket, prefix, access_key, secret`
	for _, q := range []string{
		`ALTER TABLE backups RENAME TO backups_old`,
		`ALTER TABLE backup_targets RENAME TO backup_targets_old`,
		`DROP INDEX IF EXISTS backups_project`,
		schema, // makes both anew, and the index
		`INSERT INTO backups (` + cols + `) SELECT ` + cols + ` FROM backups_old`,
		`INSERT INTO backup_targets (` + target + `) SELECT ` + target + ` FROM backup_targets_old`,
		`DROP TABLE backups_old`,
		`DROP TABLE backup_targets_old`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// BeginDeleteProject starts the deletion of a project, or tries one again that
// stopped. From here on nothing new starts in it. skipFinal stays set until
// the deletion ends.
func (s *Store) BeginDeleteProject(by Actor, projectID string, skipFinal bool) error {
	return s.write(by, projectID, func(tx *sql.Tx) error {
		return mustAffect(tx.Exec(`UPDATE projects SET deleting = MAX(deleting, 1), delete_error = '', skip_final = (skip_final AND deleting != 0) OR ? WHERE id = ?`, skipFinal, projectID))
	})
}

// StartRemoving takes a deletion past its backups: nothing of the project is
// live any more, in one step, and a restart brings nothing back.
func (s *Store) StartRemoving(projectID string) error {
	return s.tx(func(tx *sql.Tx) error {
		if err := mustAffect(tx.Exec(`UPDATE projects SET deleting = 2 WHERE id = ? AND deleting != 0`, projectID)); err != nil {
			return err
		}
		for _, q := range []string{
			`UPDATE previews SET state = 'closed' WHERE project_id = ?`,
			`UPDATE deploys SET status = 'superseded' WHERE project_id = ? AND status = 'live'`,
			`DELETE FROM routes WHERE project_id = ? AND deploy_id != ''`,
		} {
			if _, err := tx.Exec(q, projectID); err != nil {
				return err
			}
		}
		return nil
	})
}

// StopDelete records why a deletion stopped. Before StartRemoving that ends
// it, and the project is as it was.
func (s *Store) StopDelete(projectID, text string) error {
	return mustAffect(s.db.Exec(`UPDATE projects SET delete_error = ?, skip_final = 0, deleting = CASE deleting WHEN 2 THEN 2 ELSE 0 END WHERE id = ?`, text, projectID))
}

// DeletingProjects returns the projects of every team whose deletion has not
// ended.
func (s *Store) DeletingProjects() ([]Project, error) {
	return s.projects(`WHERE deleting != 0 ORDER BY name`)
}

// EveryService returns a project's services, those being deleted too.
func (s *Store) EveryService(projectID string) ([]Service, error) {
	return queryServices(s.db, `WHERE project_id = ?`, projectID)
}

// ProjectDeploys returns every deploy a project ever had.
func (s *Store) ProjectDeploys(projectID string) ([]Deploy, error) {
	return s.deploys(`WHERE project_id = ?`, projectID)
}

// ProjectRuns returns every cron run of a project.
func (s *Store) ProjectRuns(projectID string) ([]Run, error) {
	return s.runs(`WHERE project_id = ?`, projectID)
}

// ProjectRoutes returns the first labels of every preview host of a project.
func (s *Store) ProjectRoutes(projectID string) ([]string, error) {
	rows, err := s.db.Query(`SELECT host FROM routes WHERE project_id = ?`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// DropDatabase marks a database of a project past StartRemoving as deleting,
// without another final backup.
func (s *Store) DropDatabase(id string) error {
	return s.tx(func(tx *sql.Tx) error {
		if err := mustAffect(tx.Exec(`UPDATE databases SET status = 'deleting', error = '', skip_final = 1 WHERE id = ? AND project_id IN (SELECT id FROM projects WHERE deleting = 2)`, id)); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM database_links WHERE database_id = ?`, id)
		return err
	})
}

// DeleteProject ends a deletion: every row of the project goes, in one
// transaction, which frees its name, hosts, domains and repo. Its backups
// stay with their team, and the bucket settings as long as it has any. It
// refuses while a row says that something of the project still exists outside
// this database.
func (s *Store) DeleteProject(projectID string) error {
	return s.tx(func(tx *sql.Tx) error {
		var left string
		if err := tx.QueryRow(`SELECT COALESCE(group_concat(what, ', '), '') FROM (
  SELECT 'database ' || name AS what FROM databases WHERE project_id = ?1
  UNION ALL SELECT 'preview server ' || id FROM preview_servers WHERE project_id = ?1
  UNION ALL SELECT 'preview database ' || id FROM preview_databases WHERE preview_id IN (SELECT id FROM previews WHERE project_id = ?1)
  UNION ALL SELECT 'deploy ' || id FROM deploys WHERE project_id = ?1 AND (container_id != '' OR image != ''))`, projectID).Scan(&left); err != nil {
			return err
		}
		if left != "" {
			return fmt.Errorf("not everything of the project is gone: %s", left)
		}
		for _, q := range []string{
			`UPDATE backups SET team_id = (SELECT team_id FROM projects WHERE id = ?1), project_name = (SELECT name FROM projects WHERE id = ?1) WHERE project_id = ?1`,
			`DELETE FROM backups WHERE project_id = ?1 AND status = 'failed' AND local = 0 AND remote = ''`,
			`DELETE FROM backup_targets WHERE project_id = ?1 AND NOT EXISTS (SELECT 1 FROM backups WHERE project_id = ?1)`,
			`DELETE FROM database_links WHERE service_id IN (SELECT id FROM services WHERE project_id = ?1)`,
			`DELETE FROM service_links WHERE service_id IN (SELECT id FROM services WHERE project_id = ?1)`,
			`DELETE FROM env WHERE service_id IN (SELECT id FROM services WHERE project_id = ?1)`,
			`DELETE FROM blueprint_env WHERE service_id IN (SELECT id FROM services WHERE project_id = ?1)`,
			`DELETE FROM preview_seeds WHERE preview_id IN (SELECT id FROM previews WHERE project_id = ?1)`,
			`DELETE FROM preview_prs WHERE preview_id IN (SELECT id FROM previews WHERE project_id = ?1)`,
			`DELETE FROM preview_services WHERE project_id = ?1`,
			`DELETE FROM restores WHERE project_id = ?1`,
			`DELETE FROM cron_runs WHERE project_id = ?1`,
			`DELETE FROM deploys WHERE project_id = ?1`,
			`DELETE FROM routes WHERE project_id = ?1`,
			`DELETE FROM previews WHERE project_id = ?1`,
			`DELETE FROM domains WHERE project_id = ?1`,
			`DELETE FROM tokens WHERE project_id = ?1`,
			`DELETE FROM github_poll WHERE repo_id = (SELECT github_repo_id FROM projects WHERE id = ?1 AND github_repo_id != 0)`,
			`DELETE FROM services WHERE project_id = ?1`,
			`DELETE FROM alerts WHERE project_id = ?1`,
		} {
			if _, err := tx.Exec(q, projectID); err != nil {
				return err
			}
		}
		return mustAffect(tx.Exec(`DELETE FROM projects WHERE id = ? AND deleting = 2`, projectID))
	})
}

// setBranch makes branch the project's production branch. A preview of it is
// closed in the same step, since it is production from now on; the caller tears
// it down.
func (s *Store) setBranch(tx *sql.Tx, projectID, branch string) error {
	if err := validate.Ref(branch); err != nil {
		return err
	}
	if err := mustAffect(tx.Exec(`UPDATE projects SET branch = ? WHERE id = ?`, branch, projectID)); err != nil {
		return err
	}
	const of = `(SELECT id FROM previews WHERE project_id = ?1 AND branch = ?2 AND fork = 0)`
	for _, q := range []string{
		`UPDATE deploys SET status = 'superseded' WHERE status = 'live' AND preview_id IN ` + of,
		`DELETE FROM routes WHERE deploy_id != '' AND preview_id IN ` + of,
		`UPDATE previews SET state = 'closed', head_sha = '' WHERE project_id = ?1 AND branch = ?2 AND fork = 0`,
	} {
		if _, err := tx.Exec(q, projectID, branch); err != nil {
			return err
		}
	}
	return nil
}

// ErrTeamInUse means a team still has something only an owner may give up.
var ErrTeamInUse = errors.New("the team is not empty")

// ErrDefaultTeam refuses to delete the team that owns the box.
var ErrDefaultTeam = errors.New("the team that owns this server cannot be deleted")

// DeleteTeam deletes the actor's team with its members, invites and tokens,
// and unbinds its GitHub installations. It refuses with ErrTeamInUse while the
// team has a project or a kept backup. Accounts stay, and so does the audit log.
func (s *Store) DeleteTeam(a Actor) error {
	if a.TeamID == DefaultTeam {
		return ErrDefaultTeam
	}
	return s.as(a, func(tx *sql.Tx) error {
		var projects, backups int
		if err := tx.QueryRow(`SELECT (SELECT COUNT(*) FROM projects WHERE team_id = ?1), (SELECT COUNT(*) FROM backups WHERE team_id = ?1)`, a.TeamID).Scan(&projects, &backups); err != nil {
			return err
		}
		var has []string
		if projects > 0 {
			has = append(has, fmt.Sprintf("projects: %d", projects))
		}
		if backups > 0 {
			has = append(has, fmt.Sprintf("backups of deleted projects: %d", backups))
		}
		if len(has) > 0 {
			return fmt.Errorf("%w. Delete these first: %s", ErrTeamInUse, strings.Join(has, ", "))
		}
		for _, q := range []string{
			`DELETE FROM invites WHERE team_id = ?`,
			`DELETE FROM tokens WHERE team_id = ?`,
			`DELETE FROM github_installations WHERE team_id = ?`,
			`DELETE FROM memberships WHERE team_id = ?`,
			`DELETE FROM alerts WHERE team_id = ?`,
			`DELETE FROM webhooks WHERE team_id = ?`,
		} {
			if _, err := tx.Exec(q, a.TeamID); err != nil {
				return err
			}
		}
		return mustAffect(tx.Exec(`DELETE FROM teams WHERE id = ?`, a.TeamID))
	})
}

// TeamName returns a team's name.
func (s *Store) TeamName(id string) (name string, err error) {
	return name, notFound(s.db.QueryRow(`SELECT name FROM teams WHERE id = ?`, id).Scan(&name))
}

// tx runs f in one transaction.
func (s *Store) tx(f func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}
