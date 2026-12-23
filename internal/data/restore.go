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
func (m *Manager) RestoreBackup(by store.Actor, db store.Database, b store.Backup) (store.Restore, error) {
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
	if errors.Is(err, errNotUndone) {
		m.record(r.DatabaseID, "", err)
		return // still running on record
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
	// On a new box every database's volume is missing. Then there is nothing to
	// save, and no failure leaves it "unchanged": it stays failed.
	err = up(m.start(ctx, db))
	lost := errors.Is(err, runtime.ErrVolumeMissing)
	if err != nil && !lost {
		return err
	}
	missing := err
	unchanged := func(err error) error {
		if lost {
			return fmt.Errorf("%s; the database is as it was: %w", err, missing) // not %w: err may say "unchanged"
		}
		return errUnchanged{err}
	}
	if !lost {
		db.Initialized = true
		if !r.Fresh || r.Tries > 1 { // else it was just created for this restore, and is empty
			before, err := m.Store.CreateBackup(db, store.BackupRestore)
			if err == nil {
				before, err = m.dump(ctx, before)
			}
			if err != nil {
				return errUnchanged{fmt.Errorf("back up the current data first: %w (a new database can still be created from the backup)", err)}
			}
			m.once("copy "+before.ID, func(ctx context.Context) { m.copyOut(ctx, before) })
		}
	}
	f, done, err := m.open(ctx, b)
	if err != nil {
		return unchanged(err)
	}
	defer done()
	if err := m.room(4 * b.Size); err != nil { // a dump is compressed
		return unchanged(err)
	}
	if db.Engine == store.Redis { // loads into a new volume in any case
		if err := m.loadRedis(ctx, r, db, f); lost && errors.As(err, new(errUnchanged)) {
			return unchanged(err)
		} else {
			return err
		}
	}
	if !lost {
		return m.loadPostgres(ctx, r, db, b, f)
	}
	// Only now, with a good backup in hand, does an empty server take the lost
	// one's place, and only until the restore has ended.
	r.OldVolume = db.Volume
	db.Volume, db.Initialized = newVolume(db.ID), false
	if err := m.Store.StartOver(r, db.Volume); err != nil {
		return unchanged(err)
	}
	if err = m.start(ctx, db); err == nil {
		db.Initialized = true
		err = m.loadPostgres(ctx, r, db, b, f)
	}
	if err == nil || ctx.Err() != nil {
		return err
	}
	err = unchanged(err)
	if uerr := m.undoStartOver(ctx, r, db.Volume, err.Error()); uerr != nil {
		return errors.Join(err, uerr)
	}
	return err
}

// up is err unless the server runs, if only as it was before a change that
// could not be made.
func up(err error) error {
	if still := (*runtime.ErrStillRunning)(nil); errors.As(err, &still) {
		return nil
	}
	return err
}

// errNotUndone means an empty server still stands where a lost one was. Its
// restore stays on record as running, so the next start undoes it first.
var errNotUndone = errors.New("could not set aside what a failed restore left; hanrel tries again before it next starts this database")

// undoStartOver ends a restore into a new, empty server that took a lost one's
// place. That server goes first, then the mark of its volume, so that it is not
// taken for the database, and the row last. The volume itself stays: the row can
// be older than it, in a hanrel.db that was put back, and then the restore has
// long finished and the volume is the database. Killed anywhere in between, or failing there, the restore is still running on record,
// and this is done again before the database is started.
func (m *Manager) undoStartOver(ctx context.Context, r store.Restore, volume, why string) error {
	err := m.Runner.Stop(ctx, Container(r.DatabaseID))
	if err == nil {
		var state runtime.VolumeState
		if state, err = m.Runner.InspectVolume(ctx, volume); err == nil && state != runtime.VolumeMissing {
			err = m.Runner.RetireVolume(ctx, volume)
			why += ". What was loaded is set aside in volume " + volume
		}
	}
	if err == nil {
		err = m.Store.UndoStartOver(r, why)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errNotUndone, err)
	}
	return nil
}

// undoCutOff does that for a restore of db that a restart, or an error, cut off.
// The caller holds the lock, so no restore is at work on db.
func (m *Manager) undoCutOff(ctx context.Context, db store.Database) (store.Database, error) {
	all, err := m.Store.ListRestores(db.ID)
	if err != nil || len(all) == 0 || all[0].Status != store.RestoreRunning || all[0].OldVolume == "" {
		return db, err
	}
	if err := m.undoStartOver(ctx, all[0], db.Volume, "it was cut off before it was done; restore again"); err != nil {
		return db, err
	}
	return m.Store.GetDatabase(db.ProjectID, db.ID)
}

// resume settles r, a restore that was not finished when its database was last
// started, which ended in upErr; before is the volume its row named until then. What the server holds decides: a restore whose
// data is in place is done, whatever was recorded last; one that changed nothing
// yet is run (if it was never claimed, or has a database of its own to fill) or
// else marked failed.
func (m *Manager) resume(ctx context.Context, r store.Restore, before string, upErr error) {
	if ctx.Err() != nil || errors.Is(upErr, store.ErrDeleting) || errors.Is(upErr, errNotUndone) || !unfinished(r) {
		return
	}
	upErr = up(upErr)
	db, err := m.Store.GetDatabase(r.ProjectID, r.DatabaseID)
	if err != nil {
		slog.Error("resume restore", "restore", r.ID, "err", err)
		return
	}
	switch {
	case r.Status == store.RestorePending:
		if upErr == nil || errors.Is(upErr, runtime.ErrVolumeMissing) {
			m.runRestore(ctx, r)
			return
		}
	case r.Status == store.RestoreSwitched && upErr == nil:
		unlock := m.lock(db.ID)
		if _, err := m.settleSwap(ctx, r, db); err != nil {
			slog.Warn("clean up after a restore", "restore", r.ID, "err", err)
		}
		m.setAside(ctx, r.OldVolume, db, false)
		unlock()
		if ctx.Err() == nil {
			m.endRestore(r, nil)
		}
		return
	case r.Status == store.RestoreSwitched && r.OldVolume != "" && r.OldVolume != db.Volume:
		unlock := m.lock(db.ID)
		defer unlock()
		state, err := m.Runner.InspectVolume(ctx, r.OldVolume)
		if err == nil && state != runtime.VolumeInitialized {
			// The old data was lost before the restore, so the restored one stays,
			// whatever keeps it from starting now.
			if err := m.Store.FinishRestore(r.ID, ""); err != nil {
				slog.Error("record restore", "restore", r.ID, "err", err)
			}
			m.record(db.ID, "", upErr)
			return
		}
		if err == nil {
			err = m.goBack(ctx, r, db, upErr)
		}
		if ctx.Err() == nil {
			m.endRestore(r, err)
		}
		return
	case r.Status == store.RestoreRunning && upErr == nil:
		m.resumeRunning(ctx, r, before, db)
		return
	}
	m.endRestore(r, fmt.Errorf("the database did not start: %w", upErr))
}

func (m *Manager) resumeRunning(ctx context.Context, r store.Restore, before string, db store.Database) {
	unlock := m.lock(db.ID)
	swapped, err := m.settleSwap(ctx, r, db)
	if err == nil && db.Engine == store.Redis {
		// Loaded and marked, but not recorded. If the old volume was lost, the
		// database has found the new one by its mark; else it is not needed.
		swapped = db.Volume != before
		err = m.eachVolume(ctx, db.ID, func(name string, state runtime.VolumeState) error {
			if name != db.Volume && state == runtime.VolumeInitialized {
				return m.Runner.RetireVolume(ctx, name)
			}
			return nil
		})
	}
	unlock()
	switch {
	case ctx.Err() != nil:
	case err != nil:
		m.endRestore(r, fmt.Errorf("a restart cut it off, and looking at what it did failed: %w", err))
	case swapped:
		m.endRestore(r, nil)
	case !r.Fresh:
		m.endRestore(r, errUnchanged{errors.New("a restart of hanrel cut it off; restore again")})
	default:
		if err := m.Store.RequeueRestore(r.ID); err != nil {
			slog.Error("requeue restore", "restore", r.ID, "err", err)
			return
		}
		m.runRestore(ctx, r)
	}
}
