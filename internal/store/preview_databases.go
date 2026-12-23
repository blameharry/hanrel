package store

import "time"

// PreviewDatabase is a preview's own part of a managed database. Its database
// and role inside a Postgres server are both named by the preview's ID.
type PreviewDatabase struct {
	PreviewID, DatabaseID string
	Password              []byte // sealed
	// Network is the preview's network, which the server must be on.
	Network string
	// Ready means it was created and, if asked for, filled.
	Ready bool
}

// AddPreviewDatabase records pd before it is made, or returns the row that is
// there already, so a retry goes on with the same password.
func (s *Store) AddPreviewDatabase(pd PreviewDatabase) (PreviewDatabase, error) {
	if _, err := s.db.Exec(`INSERT INTO preview_databases (preview_id, database_id, password, network, created_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT (preview_id, database_id) DO NOTHING`,
		pd.PreviewID, pd.DatabaseID, pd.Password, pd.Network, time.Now().UnixNano()); err != nil {
		return PreviewDatabase{}, err
	}
	err := s.db.QueryRow(`SELECT password, network, ready FROM preview_databases WHERE preview_id = ? AND database_id = ?`, pd.PreviewID, pd.DatabaseID).Scan(&pd.Password, &pd.Network, &pd.Ready)
	return pd, notFound(err)
}

// SetPreviewDatabaseReady records that pd can be used, or (false) that it has
// to be made again. Either way its preview is to be seeded.
func (s *Store) SetPreviewDatabaseReady(pd PreviewDatabase, ready bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := mustAffect(tx.Exec(`UPDATE preview_databases SET ready = ? WHERE preview_id = ? AND database_id = ?`, ready, pd.PreviewID, pd.DatabaseID)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM preview_seeds WHERE preview_id = ?`, pd.PreviewID); err != nil {
		return err
	}
	return tx.Commit()
}

// Seeded reports whether a service's seed command ran in a preview.
func (s *Store) Seeded(previewID, serviceID string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM preview_seeds WHERE preview_id = ? AND service_id = ?)`, previewID, serviceID).Scan(&ok)
	return ok, err
}

// SetSeeded records that it did.
func (s *Store) SetSeeded(previewID, serviceID string) error {
	_, err := s.db.Exec(`INSERT INTO preview_seeds (preview_id, service_id) VALUES (?, ?) ON CONFLICT DO NOTHING`, previewID, serviceID)
	return err
}

// DeletePreviewDatabase removes the row of one that is gone.
func (s *Store) DeletePreviewDatabase(pd PreviewDatabase) error {
	_, err := s.db.Exec(`DELETE FROM preview_databases WHERE preview_id = ? AND database_id = ?`, pd.PreviewID, pd.DatabaseID)
	return err
}

// PreviewDatabases returns those of one preview, or of one database when
// previewID is "".
func (s *Store) PreviewDatabases(previewID, databaseID string) ([]PreviewDatabase, error) {
	rows, err := s.db.Query(`SELECT preview_id, database_id, password, network, ready FROM preview_databases WHERE (? = '' OR preview_id = ?) AND (? = '' OR database_id = ?) ORDER BY created_at`,
		previewID, previewID, databaseID, databaseID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []PreviewDatabase
	for rows.Next() {
		var pd PreviewDatabase
		if err := rows.Scan(&pd.PreviewID, &pd.DatabaseID, &pd.Password, &pd.Network, &pd.Ready); err != nil {
			return nil, err
		}
		out = append(out, pd)
	}
	return out, rows.Err()
}
