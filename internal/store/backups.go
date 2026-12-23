package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/blameharry/hanrel/internal/secrets"
)

// Backup kinds.
const (
	BackupScheduled = "scheduled"
	BackupManual    = "manual"
	BackupFinal     = "final"   // taken while its database was being deleted
	BackupRestore   = "restore" // of what a restore replaced
)

// Backup statuses.
const (
	BackupRunning = "running"
	BackupDone    = "done"
	BackupFailed  = "failed"
)

// ErrBusy means the database is not in a state to be backed up or restored.
var ErrBusy = errors.New("the database is not available, or a backup of it is running")

// Backup is one dump of a database. It outlives the database.
type Backup struct {
	ID           string     `json:"id"`
	ProjectID    string     `json:"projectId"`
	DatabaseID   string     `json:"databaseId"`
	DatabaseName string     `json:"databaseName"`
	Engine       string     `json:"engine"`
	Version      string     `json:"version"`
	Kind         string     `json:"kind"`
	Status       string     `json:"status"`
	Error        string     `json:"error"` // set on a done backup too when its copy to the bucket failed
	Size         int64      `json:"size"`
	SHA256       string     `json:"sha256"`
	Local        bool       `json:"local"`  // a file on this box
	Remote       string     `json:"remote"` // the URL of its copy in a bucket, or ""
	Settings     []byte     `json:"-"`      // sealed: the ALTER DATABASE settings, see data.settings
	StartedAt    time.Time  `json:"startedAt"`
	FinishedAt   *time.Time `json:"finishedAt"`
	// ProjectName is the name its project had, once that is deleted, and
	// TeamID the team that keeps the backup from then on.
	ProjectName string `json:"projectName,omitempty"`
	TeamID      string `json:"-"`
}

const backupCols = `id, project_id, database_id, database_name, engine, version, kind, status, error, size, sha256, local, remote, settings, started_at, finished_at, project_name, team_id`

func scanBackup(row interface{ Scan(...any) error }) (Backup, error) {
	var b Backup
	var started int64
	var finished sql.NullInt64
	if err := row.Scan(&b.ID, &b.ProjectID, &b.DatabaseID, &b.DatabaseName, &b.Engine, &b.Version, &b.Kind, &b.Status, &b.Error, &b.Size, &b.SHA256, &b.Local, &b.Remote, &b.Settings, &started, &finished, &b.ProjectName, &b.TeamID); err != nil {
		return b, notFound(err)
	}
	b.StartedAt = time.Unix(0, started)
	if finished.Valid {
		at := time.Unix(0, finished.Int64)
		b.FinishedAt = &at
	}
	return b, nil
}

func insertBackup(q querier, d Database, kind string) (Backup, error) {
	b := Backup{ID: newID("bk_"), ProjectID: d.ProjectID, DatabaseID: d.ID, DatabaseName: d.Name, Engine: d.Engine, Version: d.Version, Kind: kind, Status: BackupRunning, StartedAt: time.Now()}
	_, err := q.Exec(`INSERT INTO backups (id, project_id, database_id, database_name, engine, version, kind, status, started_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.ID, b.ProjectID, b.DatabaseID, b.DatabaseName, b.Engine, b.Version, b.Kind, b.Status, b.StartedAt.UnixNano())
	return b, err
}

// CreateBackup records a running backup hanrel itself starts.
func (s *Store) CreateBackup(d Database, kind string) (Backup, error) {
	return insertBackup(s.db, d, kind)
}

// RequestBackup records a running manual backup asked for by a token, unless
// the database is not available or has one running (ErrBusy).
func (s *Store) RequestBackup(by Actor, d Database) (Backup, error) {
	var b Backup
	err := s.write(by, d.ProjectID, func(tx *sql.Tx) error {
		var ok bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM databases WHERE id = ? AND status = 'available') AND NOT EXISTS (SELECT 1 FROM backups WHERE database_id = ? AND status = 'running')`, d.ID, d.ID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrBusy
		}
		var err error
		b, err = insertBackup(tx, d, BackupManual)
		return err
	})
	return b, err
}

// FinishBackup records how a backup ended, and where it is.
func (s *Store) FinishBackup(b Backup) error {
	return mustAffect(s.db.Exec(`UPDATE backups SET status = ?, error = ?, size = ?, sha256 = ?, local = ?, remote = ?, settings = ?, finished_at = COALESCE(finished_at, ?) WHERE id = ?`,
		b.Status, b.Error, b.Size, b.SHA256, b.Local, b.Remote, b.Settings, now(), b.ID))
}

// RecordCopy records where a done backup's copy is, or why there is none. One
// that is gone or going away is ErrNotFound.
func (s *Store) RecordCopy(id, remote, errText string) error {
	return mustAffect(s.db.Exec(`UPDATE backups SET remote = ?, error = ? WHERE id = ? AND status = 'done'`, remote, errText, id))
}

// GetBackup finds a backup by ID inside projectID only.
func (s *Store) GetBackup(projectID, id string) (Backup, error) {
	return scanBackup(s.db.QueryRow(`SELECT `+backupCols+` FROM backups WHERE project_id = ? AND id = ?`, projectID, id))
}

// ListBackups returns a project's backups, or those of one database when
// databaseID is not "", newest first.
func (s *Store) ListBackups(projectID, databaseID string) ([]Backup, error) {
	return s.backups(`WHERE project_id = ? AND (? = '' OR database_id = ?) ORDER BY started_at DESC, rowid DESC`, projectID, databaseID, databaseID)
}

// RunningBackups returns the running backups of every project.
func (s *Store) RunningBackups() ([]Backup, error) { return s.backups(`WHERE status = 'running'`) }

// UncopiedBackups returns the done backups of every project started after
// since that have a bucket to be in and are not.
func (s *Store) UncopiedBackups(since time.Time) ([]Backup, error) {
	return s.backups(`WHERE status = 'done' AND local = 1 AND remote = '' AND started_at > ? AND project_id IN (SELECT project_id FROM backup_targets) ORDER BY started_at`, since.UnixNano())
}

func (s *Store) backups(query string, args ...any) ([]Backup, error) {
	rows, err := s.db.Query(`SELECT `+backupCols+` FROM backups `+query, args...) //nolint:gosec // backupCols and every query passed here are constants; values are bound as args
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []Backup{}
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// KeptBackups returns a team's backups whose project was deleted, newest first.
func (s *Store) KeptBackups(teamID string) ([]Backup, error) {
	return s.backups(`WHERE team_id = ? AND team_id != '' ORDER BY started_at DESC, rowid DESC`, teamID)
}

// KeptBackup finds one of KeptBackups by ID.
func (s *Store) KeptBackup(teamID, id string) (Backup, error) {
	return scanBackup(s.db.QueryRow(`SELECT `+backupCols+` FROM backups WHERE team_id = ? AND team_id != '' AND id = ?`, teamID, id))
}

// forProject is the condition for a backup a new database of project ?1 can be
// made from: the project's own, or one its team kept of a deleted project.
const forProject = `(project_id = ?1 OR (team_id != '' AND team_id = (SELECT team_id FROM projects WHERE id = ?1)))`

// BackupFor finds a backup a database of projectID can be loaded from.
func (s *Store) BackupFor(projectID, id string) (Backup, error) {
	return scanBackup(s.db.QueryRow(`SELECT `+backupCols+` FROM backups WHERE `+forProject+` AND id = ?2`, projectID, id))
}

// DeleteBackup removes the row of a backup whose files are gone, and with the
// last one of a deleted project its bucket settings.
func (s *Store) DeleteBackup(id string) error {
	return s.tx(func(tx *sql.Tx) error {
		var project string
		if err := tx.QueryRow(`DELETE FROM backups WHERE id = ? RETURNING project_id`, id).Scan(&project); err != nil {
			return notFound(err)
		}
		_, err := tx.Exec(`DELETE FROM backup_targets WHERE project_id = ?1 AND NOT EXISTS (SELECT 1 FROM projects WHERE id = ?1) AND NOT EXISTS (SELECT 1 FROM backups WHERE project_id = ?1)`, project)
		return err
	})
}

// ClaimBackupDeletion marks b as going away, so no restore of it can begin any
// more, unless it is running or a restore waits for it (ErrBusy). It does so in
// one transaction, after a recheck of by unless hanrel itself deletes it (nil).
// Its files go next, and its row last.
func (s *Store) ClaimBackupDeletion(by *Actor, b Backup) error {
	claim := func(tx *sql.Tx) error {
		err := mustAffect(tx.Exec(`UPDATE backups SET status = 'failed', error = 'being deleted' WHERE id = ? AND project_id = ? AND status != 'running'
  AND NOT EXISTS (SELECT 1 FROM restores WHERE backup_id = backups.id AND restores.status IN ('pending', 'running'))`, b.ID, b.ProjectID))
		if errors.Is(err, ErrNotFound) {
			return ErrBusy
		}
		return err
	}
	switch {
	case by != nil && b.TeamID != "": // its project is gone
		if b.TeamID != by.TeamID {
			return ErrNotFound
		}
		return s.as(*by, claim)
	case by != nil:
		return s.write(*by, b.ProjectID, claim)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := claim(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// BackupTarget is the bucket a project's backups are copied to. Secret is
// sealed and never serialized.
type BackupTarget struct {
	ProjectID string `json:"-"`
	Endpoint  string `json:"endpoint"`
	Region    string `json:"region"`
	Bucket    string `json:"bucket"`
	Prefix    string `json:"prefix"`
	AccessKey string `json:"accessKey"`
	Secret    []byte `json:"-"`
}

// SetBackupTarget stores a project's target, sealing secret under key.
func (s *Store) SetBackupTarget(by Actor, key []byte, t BackupTarget, secret string) error {
	sealed, err := secrets.Seal(key, []byte(secret))
	if err != nil {
		return fmt.Errorf("seal: %w", err)
	}
	return s.write(by, t.ProjectID, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO backup_targets (project_id, endpoint, region, bucket, prefix, access_key, secret) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (project_id) DO UPDATE SET endpoint = excluded.endpoint, region = excluded.region, bucket = excluded.bucket, prefix = excluded.prefix, access_key = excluded.access_key, secret = excluded.secret`,
			t.ProjectID, t.Endpoint, t.Region, t.Bucket, t.Prefix, t.AccessKey, sealed)
		return err
	})
}

// GetBackupTarget returns a project's target, or ErrNotFound.
func (s *Store) GetBackupTarget(projectID string) (BackupTarget, error) {
	t := BackupTarget{ProjectID: projectID}
	err := s.db.QueryRow(`SELECT endpoint, region, bucket, prefix, access_key, secret FROM backup_targets WHERE project_id = ?`, projectID).
		Scan(&t.Endpoint, &t.Region, &t.Bucket, &t.Prefix, &t.AccessKey, &t.Secret)
	return t, notFound(err)
}

// DeleteBackupTarget forgets a project's target; copies already made stay.
func (s *Store) DeleteBackupTarget(by Actor, projectID string) error {
	return s.write(by, projectID, func(tx *sql.Tx) error {
		return mustAffect(tx.Exec(`DELETE FROM backup_targets WHERE project_id = ?`, projectID))
	})
}
