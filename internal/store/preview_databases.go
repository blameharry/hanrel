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

// PreviewDatabaseReady records that pd can be used.
func (s *Store) PreviewDatabaseReady(pd PreviewDatabase) error {
	return mustAffect(s.db.Exec(`UPDATE preview_databases SET ready = 1 WHERE preview_id = ? AND database_id = ?`, pd.PreviewID, pd.DatabaseID))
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
