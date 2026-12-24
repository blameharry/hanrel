package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/blameharry/hanrel/internal/validate"
)

// DeclaredDatabase is one database of a hanrel.yaml, checked by the blueprint
// package. Password is a sealed one for a database that does not exist yet.
type DeclaredDatabase struct {
	Name, Engine string
	Version      string // "" keeps what is there, or is the default for a new one
	Config       DatabaseChange
	Password     []byte
}

// DeclaredLink names a property of a database of the same file.
type DeclaredLink struct{ Database, Property string }

// applyDatabases makes a project's databases what decl declares and returns
// their IDs by name. One made through the API is taken over by its name.
func applyDatabases(tx *sql.Tx, projectID string, decl []DeclaredDatabase) (map[string]string, error) {
	if _, err := tx.Exec(`UPDATE databases SET managed_by = '' WHERE project_id = ? AND managed_by = ?`, projectID, ManagedBlueprint); err != nil {
		return nil, err
	}
	ids := map[string]string{}
	for _, d := range decl {
		id, err := applyDatabase(tx, projectID, d)
		if err != nil {
			return nil, fmt.Errorf("database %s: %w", d.Name, err)
		}
		ids[d.Name] = id
	}
	return ids, nil
}

// errFileCopies refuses previewCopy in a file unless it is on already: whoever
// can push would hand production's data to every branch.
var errFileCopies = fmt.Errorf("%w: previewCopy shows production's data to previews, so a file can only keep it on; an owner has to turn it on first, through the API (hanrel db create, then hanrel db set --preview-copy=true)", validate.ErrInvalid)

func applyDatabase(tx *sql.Tx, projectID string, d DeclaredDatabase) (string, error) {
	cur, err := scanDatabase(tx.QueryRow(`SELECT `+databaseCols+` FROM databases d WHERE d.project_id = ? AND d.name = ?`, projectID, d.Name))
	config := d.Config.On(cur.Config) // of a new one, on the defaults
	cfg, merr := json.Marshal(config)
	if merr != nil {
		return "", merr
	}
	if errors.Is(err, ErrNotFound) {
		if taken, err := nameTaken(tx, projectID, d.Name); err != nil {
			return "", err
		} else if taken {
			return "", ErrExists
		}
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM databases WHERE project_id = ?`, projectID).Scan(&n); err != nil {
			return "", err
		} else if n >= MaxDatabases {
			return "", ErrTooManyDatabases
		}
		v, err := DatabaseVersion(d.Engine, d.Version)
		if err != nil {
			return "", err
		}
		if config.PreviewCopy {
			return "", errFileCopies
		}
		id := newID("db_")
		_, err = tx.Exec(`INSERT INTO databases (id, project_id, name, engine, version, config, password, volume, status, managed_by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, projectID, d.Name, d.Engine, v, string(cfg), d.Password, "hanrel-"+id, DBCreating, ManagedBlueprint, time.Now().UnixNano())
		return id, err
	}
	if err != nil {
		return "", err
	}
	switch {
	case cur.Status == DBDeleting:
		return "", ErrDeleting
	case cur.Engine != d.Engine:
		return "", fmt.Errorf("%w: is %s; to make it %s, use another name", validate.ErrInvalid, cur.Engine, d.Engine)
	case d.Version != "" && d.Version != cur.Version:
		return "", fmt.Errorf("%w: is version %s, which cannot change; restore a backup of it into a new database of version %s", validate.ErrInvalid, cur.Version, d.Version)
	case config.PreviewCopy && !cur.Config.PreviewCopy:
		return "", errFileCopies
	case config.Kept() < cur.Config.Kept():
		return "", fmt.Errorf("%w: backups: %d is lower than the %d it keeps now, which would delete the oldest; a file can only raise it, so an owner has to lower it first, through the API (hanrel db set --backups %d)", validate.ErrInvalid, config.Kept(), cur.Config.Kept(), config.Kept())
	}
	_, err = tx.Exec(`UPDATE databases SET managed_by = ?, config = ?,
  status = CASE WHEN status = 'failed' OR (status = 'available' AND ?) THEN 'creating' ELSE status END WHERE id = ?`, ManagedBlueprint, string(cfg), cur.Config != config, cur.ID)
	return cur.ID, err
}

// Values of managed in database_links and service_links besides 0, a link of the API's.
const (
	linkOfFile   = 1 // hanrel.yaml made it
	linkRepeated = 2 // the API made it, and hanrel.yaml declares the same
)

// applyLinks makes a service's file links what d declares. Like a value, a
// link never overrides what someone set through the API for production: that is
// refused. A preview value set through the API stays, and wins in previews.
func applyLinks(tx *sql.Tx, serviceID string, d Declared, ids map[string]string) error {
	// A link the file made goes with its line; one the API made first, and the
	// file only repeated (linkRepeated), is then the API's again. A line that
	// changed replaces either: the file has spoken for that key since.
	if _, err := tx.Exec(`DELETE FROM database_links WHERE service_id = ? AND managed = ?`, serviceID, linkOfFile); err != nil {
		return err
	}
	repeated, err := keysWhere(tx, `SELECT key FROM database_links WHERE service_id = ? AND managed = ?`, serviceID, linkRepeated)
	if err != nil {
		return err
	}
	for _, key := range repeated {
		if _, ok := d.Links[key]; ok {
			continue
		}
		if _, err := tx.Exec(`UPDATE database_links SET managed = 0 WHERE service_id = ? AND key = ?`, serviceID, key); err != nil {
			return err
		}
	}
	for _, key := range slices.Sorted(maps.Keys(d.Links)) {
		l := d.Links[key]
		var value, link bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM env WHERE service_id = ?1 AND environment = 'production' AND key = ?2 AND generated = 0),
  EXISTS (SELECT 1 FROM database_links WHERE service_id = ?1 AND key = ?2 AND managed = 0 AND (database_id != ?3 OR property != ?4))
  OR EXISTS (SELECT 1 FROM service_links WHERE service_id = ?1 AND key = ?2 AND managed != 1)`, serviceID, key, ids[l.Database], l.Property).Scan(&value, &link); err != nil {
			return err
		}
		if value {
			return fmt.Errorf("%w: the file takes %s from database %s, but it already has a value set through the API; to keep that one, mark the key sync: false", validate.ErrInvalid, key, l.Database)
		}
		if link {
			return fmt.Errorf("%w: the file takes %s from database %s, but the API linked it to something else; remove that link (hanrel db unlink or hanrel env unlink) or change the file", validate.ErrInvalid, key, l.Database)
		}
		if _, err := tx.Exec(`DELETE FROM env WHERE service_id = ? AND key = ? AND generated = 1`, serviceID, key); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO database_links (service_id, key, database_id, property, managed) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (service_id, key) DO UPDATE SET database_id = excluded.database_id, property = excluded.property,
  managed = CASE WHEN database_id = excluded.database_id AND property = excluded.property THEN ? ELSE excluded.managed END`,
			serviceID, key, ids[l.Database], l.Property, linkOfFile, linkRepeated); err != nil {
			return err
		}
	}
	return nil
}

func keysWhere(tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}
