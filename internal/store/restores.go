package store

import (
	"database/sql"
	"errors"
	"time"
)

// Restore statuses. A restore goes through them once, in this order, and ends
// done or failed.
const (
	RestorePending  = "pending"
	RestoreRunning  = "running"  // claimed: nothing in the database has changed yet
	RestoreSwitched = "switched" // the restored data is in place of the old
	RestoreDone     = "done"
	RestoreFailed   = "failed"
)

// Restore is one request to put a backup's contents into a database. It is a
// job of its own, consumed once: nothing about a database itself ever says to
// load a backup.
type Restore struct {
	ID         string `json:"id"`
	ProjectID  string `json:"projectId"`
	DatabaseID string `json:"databaseId"`
	BackupID   string `json:"backupId"`
	Status     string `json:"status"`
	Error      string `json:"error"`
	// Fresh is a restore into the database that was created for it.
	Fresh bool `json:"fresh"`
	// Tries counts claims: over one means a restart cut the first off.
	Tries int `json:"-"`
	// OldVolume is the volume the database had before the switch, or, while the
	// restore is running, the lost one it is to replace.
	OldVolume  string     `json:"-"`
	CreatedAt  time.Time  `json:"createdAt"`
	FinishedAt *time.Time `json:"finishedAt"`
}

const restoreCols = `id, project_id, database_id, backup_id, status, error, fresh, tries, old_volume, created_at, finished_at`

func scanRestore(row interface{ Scan(...any) error }) (Restore, error) {
	var r Restore
	var at int64
	var finished sql.NullInt64
	if err := row.Scan(&r.ID, &r.ProjectID, &r.DatabaseID, &r.BackupID, &r.Status, &r.Error, &r.Fresh, &r.Tries, &r.OldVolume, &at, &finished); err != nil {
		return r, notFound(err)
	}
	r.CreatedAt = time.Unix(0, at)
	if finished.Valid {
		t := time.Unix(0, finished.Int64)
		r.FinishedAt = &t
	}
	return r, nil
}

// insertRestore records a pending restore of a finished backup of the same
// project, or into a new database (fresh) one its team kept of a deleted
// project; ErrNotFound if there is no such backup.
func insertRestore(tx *sql.Tx, d Database, backupID string, fresh bool) (Restore, error) {
	r := Restore{ID: newID("rs_"), ProjectID: d.ProjectID, DatabaseID: d.ID, BackupID: backupID, Status: RestorePending, Fresh: fresh, CreatedAt: time.Now()}
	return r, mustAffect(tx.Exec(`INSERT INTO restores (id, project_id, database_id, backup_id, status, fresh, created_at)
SELECT ?2, ?1, ?3, id, ?4, ?5, ?6 FROM backups WHERE id = ?7 AND `+forProject+` AND (project_id = ?1 OR ?5) AND status = 'done'`, d.ProjectID, r.ID, r.DatabaseID, r.Status, r.Fresh, r.CreatedAt.UnixNano(), backupID))
}

// BeginRestore marks an available or failed database restoring and records
// the restore, in one transaction. ErrBusy if it is in any other state.
func (s *Store) BeginRestore(by Actor, d Database, backupID string) (Restore, error) {
	var r Restore
	err := s.write(by, d.ProjectID, func(tx *sql.Tx) error {
		err := mustAffect(tx.Exec(`UPDATE databases SET status = 'restoring', error = '' WHERE id = ? AND project_id = ? AND status IN ('available', 'failed')
AND NOT EXISTS (SELECT 1 FROM restores WHERE database_id = databases.id AND status IN ('pending', 'running', 'switched'))`, d.ID, d.ProjectID))
		if errors.Is(err, ErrNotFound) {
			return ErrBusy
		}
		if err == nil {
			r, err = insertRestore(tx, d, backupID, false)
		}
		return err
	})
	return r, err
}

// IdleDatabase returns d as it is now, if by may still change it and nothing is
// under way that decides which volume holds its data: else ErrBusy, or
// ErrDeleting.
func (s *Store) IdleDatabase(by Actor, d Database) (Database, error) {
	err := s.write(by, d.ProjectID, func(tx *sql.Tx) error {
		var err error
		if d, err = scanDatabase(tx.QueryRow(`SELECT `+databaseCols+` FROM databases d WHERE d.id = ? AND d.project_id = ?`, d.ID, d.ProjectID)); err != nil {
			return err
		}
		if d.Status == DBDeleting {
			return ErrDeleting
		}
		var busy bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM restores WHERE database_id = ? AND status IN ('pending', 'running', 'switched'))`, d.ID).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return ErrBusy
		}
		return nil
	})
	return d, err
}

// ClaimRestore takes a pending restore to run it. Only one caller ever gets
// it; everyone else gets ErrBusy.
func (s *Store) ClaimRestore(id string) (Restore, error) {
	err := mustAffect(s.db.Exec(`UPDATE restores SET status = 'running', tries = tries + 1 WHERE id = ? AND status = 'pending'`, id))
	if errors.Is(err, ErrNotFound) {
		return Restore{}, ErrBusy
	}
	if err != nil {
		return Restore{}, err
	}
	return scanRestore(s.db.QueryRow(`SELECT `+restoreCols+` FROM restores WHERE id = ?`, id))
}

// RequeueRestore gives back a claimed restore a restart cut off before it
// changed anything.
func (s *Store) RequeueRestore(id string) error {
	return mustAffect(s.db.Exec(`UPDATE restores SET status = 'pending' WHERE id = ? AND status = 'running'`, id))
}

// SwitchRestore records that the restored data is in place, and with it, in
// one transaction, the volume it is in.
func (s *Store) SwitchRestore(r Restore, volume string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := mustAffect(tx.Exec(`UPDATE restores SET status = 'switched', old_volume = CASE WHEN old_volume = '' THEN (SELECT volume FROM databases WHERE id = database_id) ELSE old_volume END WHERE id = ? AND status = 'running'`, r.ID)); err != nil {
		return err
	}
	if err := mustAffect(tx.Exec(`UPDATE databases SET volume = ? WHERE id = ?`, volume, r.DatabaseID)); err != nil {
		return err
	}
	return tx.Commit()
}

// UndoSwitch takes back SwitchRestore, and ends the restore as failed, in one
// transaction: killed at any point, the two never disagree.
func (s *Store) UndoSwitch(r Restore, errText string) error {
	return s.undo(r, errText, `UPDATE databases SET volume = (SELECT old_volume FROM restores WHERE id = ?1) WHERE id = ?2`)
}

// StartOver gives a database whose volume is lost a new, empty one for the
// restore r to fill, and remembers the lost one's name with r.
func (s *Store) StartOver(r Restore, volume string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := mustAffect(tx.Exec(`UPDATE restores SET old_volume = (SELECT volume FROM databases WHERE id = database_id) WHERE id = ? AND status = 'running'`, r.ID)); err != nil {
		return err
	}
	if err := mustAffect(tx.Exec(`UPDATE databases SET volume = ?, initialized = 0 WHERE id = ?`, volume, r.DatabaseID)); err != nil {
		return err
	}
	return tx.Commit()
}

// UndoStartOver points the database back at its lost volume, so that is what it
// waits for again, and ends the restore as failed, in one transaction.
func (s *Store) UndoStartOver(r Restore, errText string) error {
	return s.undo(r, errText, `UPDATE databases SET volume = (SELECT old_volume FROM restores WHERE id = ?1), initialized = 1 WHERE id = ?2`)
}

func (s *Store) undo(r Restore, errText, query string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := mustAffect(tx.Exec(`UPDATE restores SET status = 'failed', error = ?, finished_at = ? WHERE id = ? AND old_volume != '' AND status IN ('running', 'switched')`, errText, now(), r.ID)); err != nil {
		return err
	}
	if err := mustAffect(tx.Exec(query, r.ID, r.DatabaseID)); err != nil {
		return err
	}
	return tx.Commit()
}

// FinishRestore ends a restore, once: errText "" is success.
func (s *Store) FinishRestore(id, errText string) error {
	status := RestoreDone
	if errText != "" {
		status = RestoreFailed
	}
	return mustAffect(s.db.Exec(`UPDATE restores SET status = ?, error = ?, finished_at = ? WHERE id = ? AND status IN ('pending', 'running', 'switched')`, status, errText, now(), id))
}

// ListRestores returns a database's restores, newest first.
func (s *Store) ListRestores(databaseID string) ([]Restore, error) {
	rows, err := s.db.Query(`SELECT `+restoreCols+` FROM restores WHERE database_id = ? ORDER BY created_at DESC, rowid DESC`, databaseID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []Restore{}
	for rows.Next() {
		r, err := scanRestore(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
