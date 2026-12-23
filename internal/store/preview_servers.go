package store

import (
	"errors"
	"time"
)

// PreviewServer is a database server of one preview's own: every Redis, and a
// Postgres that only the preview's branch declares. It holds nothing of
// production's and goes with the preview.
type PreviewServer struct {
	ID, PreviewID, Name string // Name is its host name on the preview's network
	Engine, Version     string
	Password            []byte // sealed
	Network             string
	// Ready means it has started once with its current engine and version.
	Ready bool
}

const previewServerCols = `id, preview_id, name, engine, version, password, network, ready`

func scanPreviewServer(row interface{ Scan(...any) error }) (PreviewServer, error) {
	var p PreviewServer
	err := row.Scan(&p.ID, &p.PreviewID, &p.Name, &p.Engine, &p.Version, &p.Password, &p.Network, &p.Ready)
	return p, notFound(err)
}

// ErrTooManyServers means a preview would have more servers than it may.
var ErrTooManyServers = errors.New("a preview may have at most 3 database servers of its own")

// AddPreviewServer records p, or returns the row its preview has under that
// name, which keeps its password. One of another engine or version is made
// anew.
func (s *Store) AddPreviewServer(p PreviewServer) (PreviewServer, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return PreviewServer{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	var others int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM preview_servers WHERE preview_id = ? AND name != ?`, p.PreviewID, p.Name).Scan(&others); err != nil {
		return PreviewServer{}, err
	}
	if others >= 3 {
		return PreviewServer{}, ErrTooManyServers
	}
	if _, err := tx.Exec(`INSERT INTO preview_servers (id, preview_id, name, engine, version, password, network, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (preview_id, name) DO UPDATE SET engine = excluded.engine, version = excluded.version, ready = 0 WHERE engine != excluded.engine OR version != excluded.version`,
		newID("pd_"), p.PreviewID, p.Name, p.Engine, p.Version, p.Password, p.Network, time.Now().UnixNano()); err != nil {
		return PreviewServer{}, err
	}
	p, err = scanPreviewServer(tx.QueryRow(`SELECT `+previewServerCols+` FROM preview_servers WHERE preview_id = ? AND name = ?`, p.PreviewID, p.Name))
	if err != nil {
		return PreviewServer{}, err
	}
	return p, tx.Commit()
}

// GetPreviewServer finds one by ID.
func (s *Store) GetPreviewServer(id string) (PreviewServer, error) {
	return scanPreviewServer(s.db.QueryRow(`SELECT `+previewServerCols+` FROM preview_servers WHERE id = ?`, id))
}

// SetPreviewServerReady records that p has started, or (false) that it has to
// be made anew. For a new Postgres its preview is to be seeded.
func (s *Store) SetPreviewServerReady(p PreviewServer, ready bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := mustAffect(tx.Exec(`UPDATE preview_servers SET ready = ? WHERE id = ?`, ready, p.ID)); err != nil {
		return err
	}
	if p.Engine == Postgres {
		if _, err := tx.Exec(`DELETE FROM preview_seeds WHERE preview_id = ?`, p.PreviewID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeletePreviewServer removes the row of one that is gone.
func (s *Store) DeletePreviewServer(id string) error {
	_, err := s.db.Exec(`DELETE FROM preview_servers WHERE id = ?`, id)
	return err
}

// PreviewServers returns those of one preview, or of all when previewID is "".
func (s *Store) PreviewServers(previewID string) ([]PreviewServer, error) {
	rows, err := s.db.Query(`SELECT `+previewServerCols+` FROM preview_servers WHERE ? = '' OR preview_id = ? ORDER BY created_at`, previewID, previewID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []PreviewServer
	for rows.Next() {
		p, err := scanPreviewServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
