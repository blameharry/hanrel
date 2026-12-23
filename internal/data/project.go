package data

import (
	"context"
	"errors"
	"fmt"

	"github.com/blameharry/hanrel/internal/store"
)

// FinalBackups takes the last backup of every database of a project that is
// about to be deleted, one after the other, while its apps still run. It
// deletes nothing, and the first that fails ends it.
func (m *Manager) FinalBackups(ctx context.Context, projectID string) error {
	dbs, err := m.Store.ListDatabases(projectID)
	if err != nil {
		return err
	}
	for _, db := range dbs {
		if err := m.finalOf(ctx, db); err != nil {
			return fmt.Errorf("database %s: %w", db.Name, err)
		}
	}
	return nil
}

func (m *Manager) finalOf(ctx context.Context, db store.Database) error {
	unlock, err := m.lockCtx(ctx, db.ID)
	if err != nil {
		return err
	}
	defer unlock()
	db, err = m.Store.GetDatabase(db.ProjectID, db.ID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && db.Status == store.DBDeleting && db.SkipFinal) {
		return nil // it was deleted on its own
	}
	if err != nil {
		return err
	}
	if db, _, err = m.settleVolume(ctx, db); err != nil || !db.Initialized { // one that never started holds nothing
		return err
	}
	return m.final(ctx, db)
}

// RemoveAll deletes every database of a project with its data, and what its
// previews shared, without another backup. Their backups stay. Call it once
// the previews are gone; it can be repeated.
func (m *Manager) RemoveAll(ctx context.Context, projectID string) error {
	dbs, err := m.Store.ListDatabases(projectID)
	if err != nil {
		return err
	}
	var errs []error
	for _, db := range dbs {
		if err := m.Store.DropDatabase(db.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		m.remove(ctx, db.ID, projectID)
		now, err := m.Store.GetDatabase(projectID, db.ID)
		if err == nil {
			err = fmt.Errorf("delete database %s: %s", db.Name, now.Error)
		} else if errors.Is(err, store.ErrNotFound) {
			err = nil
		}
		errs = append(errs, err)
	}
	servers, err := m.Store.PreviewServers()
	errs = append(errs, err)
	for _, sv := range servers {
		if sv.ProjectID == projectID {
			errs = append(errs, m.dropServer(ctx, sv.ID))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) dropServer(ctx context.Context, id string) error {
	unlock, err := m.lockCtx(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	if on, err := m.Store.ServerDatabases(id); err != nil || len(on) > 0 {
		return errors.Join(err, fmt.Errorf("preview server %s still has %d databases", id, len(on)))
	}
	if err := m.removeServer(ctx, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}
