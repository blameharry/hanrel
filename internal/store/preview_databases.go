package store

import (
	"database/sql"
	"errors"
	"time"
)

// PreviewServer is the one Postgres a project's previews share, for one major
// version. It is never production's, and goes with the last preview that has a
// database on it.
type PreviewServer struct {
	ID, ProjectID, Version string
	Password               []byte // sealed, of the superuser until the first setup removes it
	// Ready means it has started once, so its volume holds the previews' data.
	Ready bool
	// Error is why hanrel stopped it, "" if it did not.
	Error string
}

// PreviewDatabase is what one preview has for the database called Name: a
// Redis of its own (ServerID ""), or a database and role, both called ID, on
// the project's preview server.
type PreviewDatabase struct {
	ID, PreviewID, Name string // Name is the host name on the preview's network
	Engine, Version     string
	ServerID            string
	Password            []byte // sealed
	Network             string // the preview's
	// CopyFrom is the production database it stands for, whose newest backup
	// fills it if PreviewCopy is on at that moment; "" in a fork, and for one
	// only the branch declares.
	CopyFrom string
	// Ready means it was made and, if asked for, filled.
	Ready bool
	// Replaced means a later push asked for another engine or version under
	// this name: it is only still here to be removed.
	Replaced bool
}

// ErrTooManyPreviewDatabases means a preview would have more than it may.
var ErrTooManyPreviewDatabases = errors.New("a preview may have at most 5 databases")

const previewDatabaseCols = `id, preview_id, name, engine, version, server_id, password, network, copy_from, ready, replaced`

func scanPreviewDatabase(row interface{ Scan(...any) error }) (PreviewDatabase, error) {
	var p PreviewDatabase
	err := row.Scan(&p.ID, &p.PreviewID, &p.Name, &p.Engine, &p.Version, &p.ServerID, &p.Password, &p.Network, &p.CopyFrom, &p.Ready, &p.Replaced)
	return p, notFound(err)
}

// AddPreviewDatabase records p before anything is made, with the project's
// server for a Postgres (serverPassword is for a new one), or returns the row
// its preview has under that name, which keeps its password and data. old is
// set, and to be removed by the caller, when that one is of another engine or
// version and p took its place.
func (s *Store) AddPreviewDatabase(projectID string, p PreviewDatabase, serverPassword []byte) (_ PreviewDatabase, old *PreviewDatabase, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return PreviewDatabase{}, nil, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	cur, err := scanPreviewDatabase(tx.QueryRow(`SELECT `+previewDatabaseCols+` FROM preview_databases WHERE preview_id = ? AND name = ? AND replaced = 0`, p.PreviewID, p.Name))
	switch {
	case err == nil && cur.Engine == p.Engine && cur.Version == p.Version:
		return cur, nil, nil
	case err == nil:
		if _, err := tx.Exec(`UPDATE preview_databases SET replaced = 1 WHERE id = ?`, cur.ID); err != nil {
			return PreviewDatabase{}, nil, err
		}
		old = &cur
	case !errors.Is(err, ErrNotFound):
		return PreviewDatabase{}, nil, err
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM preview_databases WHERE preview_id = ? AND replaced = 0`, p.PreviewID).Scan(&n); err != nil {
		return PreviewDatabase{}, nil, err
	}
	if n >= 5 {
		return PreviewDatabase{}, nil, ErrTooManyPreviewDatabases
	}
	if p.Engine == Postgres {
		if _, err := tx.Exec(`INSERT INTO preview_servers (id, project_id, version, password, created_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT (project_id, version) DO NOTHING`,
			newID("ps_"), projectID, p.Version, serverPassword, time.Now().UnixNano()); err != nil {
			return PreviewDatabase{}, nil, err
		}
		if err := tx.QueryRow(`SELECT id FROM preview_servers WHERE project_id = ? AND version = ?`, projectID, p.Version).Scan(&p.ServerID); err != nil {
			return PreviewDatabase{}, nil, err
		}
	}
	p.ID, p.Ready = newID("pd_"), false
	if _, err := tx.Exec(`INSERT INTO preview_databases (id, preview_id, name, engine, version, server_id, password, network, copy_from, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.PreviewID, p.Name, p.Engine, p.Version, p.ServerID, p.Password, p.Network, p.CopyFrom, time.Now().UnixNano()); err != nil {
		return PreviewDatabase{}, nil, err
	}
	return p, old, tx.Commit()
}

// GetPreviewDatabase finds one by ID.
func (s *Store) GetPreviewDatabase(id string) (PreviewDatabase, error) {
	return scanPreviewDatabase(s.db.QueryRow(`SELECT `+previewDatabaseCols+` FROM preview_databases WHERE id = ?`, id))
}

// PreviewDatabases returns those of a preview, or every one when previewID is
// "", the replaced ones included.
func (s *Store) PreviewDatabases(previewID string) ([]PreviewDatabase, error) {
	return s.previewDatabases(`WHERE ? = '' OR preview_id = ? ORDER BY created_at, id`, previewID, previewID)
}

// ServerDatabases returns those on one preview server.
func (s *Store) ServerDatabases(serverID string) ([]PreviewDatabase, error) {
	return s.previewDatabases(`WHERE server_id = ? ORDER BY created_at, id`, serverID)
}

func (s *Store) previewDatabases(query string, args ...any) ([]PreviewDatabase, error) {
	rows, err := s.db.Query(`SELECT `+previewDatabaseCols+` FROM preview_databases `+query, args...) //nolint:gosec // previewDatabaseCols and every query passed here are constants; values are bound as args
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []PreviewDatabase
	for rows.Next() {
		p, err := scanPreviewDatabase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SetPreviewDatabaseReady records that p can be used, or (false) that it has to
// be made again. Unless it is a Redis, its preview is then to be seeded.
func (s *Store) SetPreviewDatabaseReady(p PreviewDatabase, ready bool) error {
	return s.inTx(func(tx *sql.Tx) error {
		if err := mustAffect(tx.Exec(`UPDATE preview_databases SET ready = ? WHERE id = ?`, ready, p.ID)); err != nil {
			return err
		}
		if p.Engine != Postgres {
			return nil
		}
		_, err := tx.Exec(`DELETE FROM preview_seeds WHERE preview_id = ?`, p.PreviewID)
		return err
	})
}

// DeletePreviewDatabase removes the row of one that is gone.
func (s *Store) DeletePreviewDatabase(id string) error {
	_, err := s.db.Exec(`DELETE FROM preview_databases WHERE id = ?`, id)
	return err
}

func scanPreviewServer(row interface{ Scan(...any) error }) (PreviewServer, error) {
	var p PreviewServer
	err := row.Scan(&p.ID, &p.ProjectID, &p.Version, &p.Password, &p.Ready, &p.Error)
	return p, notFound(err)
}

// GetPreviewServer finds a project's preview server by ID.
func (s *Store) GetPreviewServer(id string) (PreviewServer, error) {
	return scanPreviewServer(s.db.QueryRow(`SELECT id, project_id, version, password, ready, error FROM preview_servers WHERE id = ?`, id))
}

// PreviewServers returns the preview servers of every project.
func (s *Store) PreviewServers() ([]PreviewServer, error) {
	rows, err := s.db.Query(`SELECT id, project_id, version, password, ready, error FROM preview_servers ORDER BY created_at`)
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

// SetPreviewServerReady records that a server has its volume, or (false) that
// it starts from nothing, and with it every database on it.
func (s *Store) SetPreviewServerReady(id string, ready bool) error {
	return s.inTx(func(tx *sql.Tx) error {
		if err := mustAffect(tx.Exec(`UPDATE preview_servers SET ready = ? WHERE id = ?`, ready, id)); err != nil || ready {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM preview_seeds WHERE preview_id IN (SELECT preview_id FROM preview_databases WHERE server_id = ?)`, id); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE preview_databases SET ready = 0 WHERE server_id = ?`, id)
		return err
	})
}

// SetPreviewServerError records why hanrel stopped a server, or clears it.
func (s *Store) SetPreviewServerError(id, text string) error {
	return mustAffect(s.db.Exec(`UPDATE preview_servers SET error = ? WHERE id = ?`, text, id))
}

// DeletePreviewServer removes the row of a server that is gone, unless a
// preview has been given a database on it meanwhile.
func (s *Store) DeletePreviewServer(id string) error {
	_, err := s.db.Exec(`DELETE FROM preview_servers WHERE id = ? AND NOT EXISTS (SELECT 1 FROM preview_databases WHERE server_id = preview_servers.id)`, id)
	return err
}

func (s *Store) inTx(f func(*sql.Tx) error) error {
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
