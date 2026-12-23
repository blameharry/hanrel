package data

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

func unfinished(r store.Restore) bool {
	return r.Status == store.RestorePending || r.Status == store.RestoreRunning || r.Status == store.RestoreSwitched
}

// unfilled is what to say about a database that was created from a backup and
// never got its contents, from its restores, newest first.
func unfilled(all []store.Restore) string {
	for _, r := range all {
		if r.Status == store.RestoreDone {
			return ""
		}
		if r.Fresh && r.Status == store.RestoreFailed {
			return "it was created from backup " + r.BackupID + ", but loading that failed, so it does not have its contents: " + r.Error
		}
	}
	return ""
}

// RestoreBackup replaces the contents of db with those of b, in the
// background, as a job that is on record and runs once. What it replaces is
// backed up first. If anything fails the database keeps its contents.
func (m *Manager) RestoreBackup(by store.Token, db store.Database, b store.Backup) (store.Restore, error) {
	if b.Status != store.BackupDone {
		return store.Restore{}, store.ErrBusy
	}
	if err := restorable(b, db.Engine, db.Version); err != nil {
		return store.Restore{}, err
	}
	r, err := m.Store.BeginRestore(by, db, b.ID)
	if err != nil {
		return store.Restore{}, err
	}
	m.background(func(ctx context.Context) { m.runRestore(ctx, r) })
	return r, nil
}

// runRestore claims a pending restore and carries it out. A claim is won once,
// so a restore is never loaded a second time.
func (m *Manager) runRestore(ctx context.Context, r store.Restore) {
	defer m.lock(r.DatabaseID)()
	r, err := m.Store.ClaimRestore(r.ID)
	if errors.Is(err, store.ErrBusy) {
		return
	}
	if err == nil {
		err = m.perform(ctx, r)
	}
	if ctx.Err() != nil {
		return // shutting down: resume sorts it out at the next start
	}
	m.endRestore(r, err)
}

// endRestore records how a restore ended, on it and on its database.
func (m *Manager) endRestore(r store.Restore, err error) {
	text := ""
	if err != nil {
		text = err.Error()
		slog.Error("restore database", "database", r.DatabaseID, "restore", r.ID, "backup", r.BackupID, "err", err)
	}
	if ferr := m.Store.FinishRestore(r.ID, text); ferr != nil && !errors.Is(ferr, store.ErrNotFound) {
		slog.Error("record restore", "restore", r.ID, "err", ferr)
	}
	switch {
	case err == nil:
		m.record(r.DatabaseID, "", nil)
	case !errors.As(err, new(errUnchanged)):
		m.record(r.DatabaseID, "", fmt.Errorf("restore of %s: %w", r.BackupID, err))
	case r.Fresh:
		r.Status, r.Error = store.RestoreFailed, text
		m.record(r.DatabaseID, unfilled([]store.Restore{r}), nil)
	default:
		m.record(r.DatabaseID, "restore of "+r.BackupID+" failed, and the data is unchanged: "+text, nil)
	}
}

// perform does the work of a claimed restore. The caller holds the lock.
func (m *Manager) perform(ctx context.Context, r store.Restore) error {
	db, err := m.Store.GetDatabase(r.ProjectID, r.DatabaseID)
	if err != nil {
		return err
	}
	if db.Status == store.DBDeleting {
		return store.ErrDeleting
	}
	b, err := m.Store.GetBackup(r.ProjectID, r.BackupID)
	if err != nil {
		return errUnchanged{fmt.Errorf("the backup: %w", err)}
	}
	// Nothing to save in a database just created for this restore, or in one
	// whose volume is lost: on a new box that is every database.
	save := !r.Fresh || r.Tries > 1
	if err = m.start(ctx, db); errors.Is(err, runtime.ErrVolumeMissing) {
		save, db.Volume, db.Initialized = false, newVolume(db.ID), false
		if err = m.Store.StartOver(db.ID, db.Volume); err == nil {
			err = m.start(ctx, db)
		}
	}
	if err != nil {
		return err
	}
	db.Initialized = true
	if save {
		before, err := m.Store.CreateBackup(db, store.BackupRestore)
		if err == nil {
			before, err = m.dump(ctx, before)
		}
		if err != nil {
			return errUnchanged{fmt.Errorf("back up the current data first: %w (a new database can still be created from the backup)", err)}
		}
		m.once("copy "+before.ID, func(ctx context.Context) { m.copyOut(ctx, before) })
	}
	f, done, err := m.open(ctx, b)
	if err != nil {
		return errUnchanged{err}
	}
	defer done()
	if err := m.room(4 * b.Size); err != nil { // a dump is compressed
		return errUnchanged{err}
	}
	if db.Engine == store.Redis {
		return m.loadRedis(ctx, r, db, f)
	}
	return m.loadPostgres(ctx, r, db, f)
}

// resume settles the restore a database still has on record, if any, after an
// attempt to start it that ended in upErr. What the server holds decides: a
// restore whose data is in place is done, whatever was recorded last; one that
// changed nothing yet is run (if it was never claimed, or has a database of
// its own to fill) or else marked failed.
func (m *Manager) resume(ctx context.Context, db store.Database, upErr error) {
	if ctx.Err() != nil || errors.Is(upErr, store.ErrDeleting) {
		return
	}
	all, err := m.Store.ListRestores(db.ID)
	if err != nil {
		slog.Error("read restores", "database", db.ID, "err", err)
		return
	}
	if len(all) == 0 || !unfinished(all[0]) {
		return
	}
	r := all[0]
	if upErr != nil && !errors.Is(upErr, runtime.ErrVolumeMissing) {
		m.resumeBroken(ctx, r, upErr)
		return
	}
	if r.Status == store.RestoreRunning {
		unlock := m.lock(db.ID)
		swapped, err := m.settlePostgres(ctx, db)
		unlock()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			m.endRestore(r, fmt.Errorf("a restart cut it off, and looking at what it did failed: %w", err))
			return
		case swapped:
			r.Status = store.RestoreSwitched
		case !r.Fresh:
			m.endRestore(r, errUnchanged{errors.New("a restart of hanrel cut it off; restore again")})
			return
		default:
			if err := m.Store.RequeueRestore(r.ID); err != nil {
				slog.Error("requeue restore", "restore", r.ID, "err", err)
				return
			}
		}
	}
	if r.Status == store.RestoreSwitched {
		m.endRestore(r, nil)
		return
	}
	m.runRestore(ctx, r)
}

// resumeBroken ends the restore of a database that does not start. If it had
// moved to a new volume, the database goes back to the old one.
func (m *Manager) resumeBroken(ctx context.Context, r store.Restore, upErr error) {
	if r.Status == store.RestoreSwitched && r.OldVolume != "" {
		if err := m.Store.SetDatabaseVolume(r.DatabaseID, r.OldVolume); err != nil {
			slog.Error("go back to the old volume", "database", r.DatabaseID, "err", err)
			return
		}
		if m.bringUp(ctx, r.DatabaseID, r.ProjectID) == nil {
			m.endRestore(r, errUnchanged{fmt.Errorf("the database did not start on the restored data: %w", upErr)})
			return
		}
	}
	if ctx.Err() == nil {
		m.endRestore(r, fmt.Errorf("the database did not start: %w", upErr))
	}
}
