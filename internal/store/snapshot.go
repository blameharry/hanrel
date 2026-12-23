package store

import (
	"errors"
	"fmt"
	"os"
)

// Snapshot writes a consistent copy of the database, everything committed to
// the WAL included, to path: one new 0600 file that needs no -wal or -shm.
// On failure it leaves no file behind.
func (s *Store) Snapshot(path string) (err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: the admin's own choice, run as the database owner
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			err = errors.Join(fmt.Errorf("snapshot: %w", err), os.Remove(path))
		}
	}()
	// SQLite accepts an existing file here only while it is empty.
	if _, err := s.db.Exec(`VACUUM INTO ?`, path); err != nil {
		return err
	}
	return f.Sync()
}
