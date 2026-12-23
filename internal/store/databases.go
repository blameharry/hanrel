package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/blameharry/hanrel/internal/validate"
)

// Database engines.
const (
	Postgres = "postgres"
	Redis    = "redis"
)

// Database statuses.
const (
	DBCreating  = "creating"  // its container is being made; a restart resumes it
	DBAvailable = "available" // it answered when hanrel last started or changed it
	DBRestoring = "restoring"
	DBFailed    = "failed"   // see Error; a change or a restart of hanrel tries again
	DBDeleting  = "deleting" // a restart resumes it
)

// ErrDeleting means the database is being deleted.
var ErrDeleting = errors.New("the database is being deleted")

// Database is a managed Postgres or Redis server of one project. Name is its
// host name on the project network.
type Database struct {
	ID        string         `json:"id"`
	ProjectID string         `json:"projectId"`
	Name      string         `json:"name"`
	Engine    string         `json:"engine"`
	Version   string         `json:"version"`
	Config    DatabaseConfig `json:"config"`
	Password  []byte         `json:"-"` // sealed
	Volume    string         `json:"-"`
	Status    string         `json:"status"`
	Error     string         `json:"error"`
	ManagedBy string         `json:"managedBy"` // "blueprint": read only in the API
	CreatedAt time.Time      `json:"createdAt"`
	// RestoreFrom is the backup a new database is still to be filled from.
	RestoreFrom string `json:"restoreFrom"`
	// SkipFinal deletes it without a final backup.
	SkipFinal bool `json:"-"`
}

// DatabaseConfig holds a database's limits and how many scheduled backups to
// keep. 0 is the default: 1 CPU, 1024 MB, 512 PIDs, 7 backups.
type DatabaseConfig struct {
	CPUMillis int64 `json:"cpuMillis"`
	MemoryMB  int64 `json:"memoryMB"`
	PIDs      int64 `json:"pids"`
	Backups   int64 `json:"backups"`
	// PreviewCopy fills a new preview's database from the newest backup of
	// production instead of leaving it empty. Never for a fork.
	PreviewCopy bool `json:"previewCopy"`
}

// Validate checks every field against its range.
func (c DatabaseConfig) Validate() error {
	for _, l := range []struct {
		field       string
		v, min, max int64
	}{{"cpuMillis", c.CPUMillis, 100, 256_000}, {"memoryMB", c.MemoryMB, 128, 1 << 20}, {"pids", c.PIDs, 128, 32768}, {"backups", c.Backups, 1, 365}} {
		if l.v != 0 && (l.v < l.min || l.v > l.max) {
			return fmt.Errorf("%w: %s: must be %d to %d, or 0 for the default", validate.ErrInvalid, l.field, l.min, l.max)
		}
	}
	return nil
}

// LinkProperties are the parts of a database's address a link can name.
var LinkProperties = []string{"url", "host", "port", "user", "password", "database"}

// DefaultLinkKey is the env key a database's URL usually has.
func DefaultLinkKey(engine string) string {
	if engine == Redis {
		return "REDIS_URL"
	}
	return "DATABASE_URL"
}

// Link gives a service one property of a database as the env var Key, from its
// next deploy on.
type Link struct {
	Key      string   `json:"key"`
	Property string   `json:"property"`
	Database Database `json:"database"`
}

// recheck refuses a write inside its own transaction unless by is still valid
// and still covers projectID: the request's first check can be as old as its
// body took to arrive. The caller sees ErrNotFound, as for a foreign project.
// ponytail: knows API tokens only. Browser sessions (phase 9) act with a user
// ID and are refused here until this also reads their membership.
func recheck(tx *sql.Tx, by Token, projectID string) error {
	var ok bool
	err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM tokens t JOIN projects p ON p.team_id = t.team_id
WHERE t.id = ? AND t.revoked_at IS NULL AND t.expires_at > ? AND p.id = ? AND (t.project_id = '' OR t.project_id = p.id))`,
		by.ID, now(), projectID).Scan(&ok)
	if err == nil && !ok {
		return ErrNotFound
	}
	return err
}

// write runs f in a transaction after recheck.
func (s *Store) write(by Token, projectID string, f func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := recheck(tx, by, projectID); err != nil {
		return err
	}
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

const databaseCols = `d.id, d.project_id, d.name, d.engine, d.version, d.config, d.password, d.volume, d.status, d.error, d.managed_by, d.created_at, d.restore_from, d.skip_final`

func scanDatabase(row interface{ Scan(...any) error }, more ...any) (Database, error) {
	var d Database
	var cfg string
	var at int64
	err := row.Scan(append([]any{&d.ID, &d.ProjectID, &d.Name, &d.Engine, &d.Version, &cfg, &d.Password, &d.Volume, &d.Status, &d.Error, &d.ManagedBy, &at, &d.RestoreFrom, &d.SkipFinal}, more...)...)
	if err != nil {
		return d, notFound(err)
	}
	d.CreatedAt = time.Unix(0, at)
	if err := json.Unmarshal([]byte(cfg), &d.Config); err != nil {
		return d, fmt.Errorf("database config: %w", err)
	}
	return d, nil
}

// nameTaken reports whether a service or database of the project has name:
// both are host names on its network.
func nameTaken(q querier, projectID, name string) (bool, error) {
	var taken bool
	err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM services WHERE project_id = ? AND name = ?) OR EXISTS (SELECT 1 FROM databases WHERE project_id = ? AND name = ?)`,
		projectID, name, projectID, name).Scan(&taken)
	return taken, err
}

// CreateDatabase records a database in status creating and links its URL to
// each of services (IDs) under DefaultLinkKey, except where that key is linked
// already. The caller has checked engine and version. A name a service or
// database of the project has is ErrExists.
func (s *Store) CreateDatabase(by Token, d Database, services []string) (Database, error) {
	if err := validate.ServiceName(d.Name); err != nil {
		return Database{}, err
	}
	if err := d.Config.Validate(); err != nil {
		return Database{}, err
	}
	cfg, err := json.Marshal(d.Config)
	if err != nil {
		return Database{}, err
	}
	d.ID, d.CreatedAt, d.Status, d.Error = newID("db_"), time.Now(), DBCreating, ""
	d.Volume = "hanrel-" + d.ID
	err = s.write(by, d.ProjectID, func(tx *sql.Tx) error {
		if taken, err := nameTaken(tx, d.ProjectID, d.Name); err != nil {
			return err
		} else if taken {
			return ErrExists
		}
		if d.RestoreFrom != "" { // it could have been deleted since the caller read it
			var ok bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM backups WHERE id = ? AND project_id = ? AND status = 'done')`, d.RestoreFrom, d.ProjectID).Scan(&ok); err != nil {
				return err
			} else if !ok {
				return ErrNotFound
			}
		}
		if _, err := tx.Exec(`INSERT INTO databases (id, project_id, name, engine, version, config, password, volume, status, managed_by, created_at, restore_from) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			d.ID, d.ProjectID, d.Name, d.Engine, d.Version, string(cfg), d.Password, d.Volume, d.Status, d.ManagedBy, d.CreatedAt.UnixNano(), d.RestoreFrom); err != nil {
			return fmt.Errorf("create database: %w", err)
		}
		for _, id := range services {
			if err := inProject(tx, d.ProjectID, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO database_links (service_id, key, database_id, property) VALUES (?, ?, ?, 'url') ON CONFLICT (service_id, key) DO NOTHING`, id, DefaultLinkKey(d.Engine), d.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Database{}, err
	}
	return d, nil
}

// inProject is ErrNotFound unless serviceID is a service of projectID.
func inProject(tx *sql.Tx, projectID, serviceID string) error {
	var ok bool
	err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM services WHERE id = ? AND project_id = ?)`, serviceID, projectID).Scan(&ok)
	if err == nil && !ok {
		return ErrNotFound
	}
	return err
}

// GetDatabase finds a database by ID or name inside projectID only.
func (s *Store) GetDatabase(projectID, idOrName string) (Database, error) {
	return scanDatabase(s.db.QueryRow(`SELECT `+databaseCols+` FROM databases d WHERE d.project_id = ? AND (d.id = ? OR d.name = ?)`, projectID, idOrName, idOrName))
}

// ListDatabases returns a project's databases by name, or every project's when
// projectID is "".
func (s *Store) ListDatabases(projectID string) ([]Database, error) {
	rows, err := s.db.Query(`SELECT `+databaseCols+` FROM databases d WHERE ? = '' OR d.project_id = ? ORDER BY d.name, d.id`, projectID, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []Database{}
	for rows.Next() {
		d, err := scanDatabase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SetDatabaseConfig replaces a database's limits.
func (s *Store) SetDatabaseConfig(by Token, d Database, c DatabaseConfig) error {
	if err := c.Validate(); err != nil {
		return err
	}
	cfg, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return s.write(by, d.ProjectID, func(tx *sql.Tx) error {
		return mustAffect(tx.Exec(`UPDATE databases SET config = ? WHERE id = ? AND project_id = ? AND status != 'deleting'`, string(cfg), d.ID, d.ProjectID))
	})
}

// SetDatabaseStatus records what hanrel is doing with a database, or how that
// ended. It never brings one back from deleting: ErrDeleting.
func (s *Store) SetDatabaseStatus(id, status, errText string) error {
	err := mustAffect(s.db.Exec(`UPDATE databases SET status = ?, error = ? WHERE id = ? AND (status != 'deleting' OR ? = 'deleting')`, status, errText, id, status))
	if errors.Is(err, ErrNotFound) {
		return ErrDeleting // or already deleted
	}
	return err
}

// BeginDeleteDatabase marks a database deleting and drops its links, so no
// later deploy gets its credentials. From here on it only goes away, after a
// final backup unless skipFinal. It may be called again to change skipFinal.
func (s *Store) BeginDeleteDatabase(by Token, d Database, skipFinal bool) error {
	return s.write(by, d.ProjectID, func(tx *sql.Tx) error {
		if err := mustAffect(tx.Exec(`UPDATE databases SET status = 'deleting', error = '', skip_final = ? WHERE id = ? AND project_id = ?`, skipFinal, d.ID, d.ProjectID)); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM database_links WHERE database_id = ?`, d.ID)
		return err
	})
}

// DeleteDatabase removes the row of a database in status deleting.
func (s *Store) DeleteDatabase(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()                                                          // no-op after Commit
	if _, err := tx.Exec(`DELETE FROM preview_databases WHERE database_id = ?`, id); err != nil { // gone with the server's volume
		return err
	}
	if err := mustAffect(tx.Exec(`DELETE FROM databases WHERE id = ? AND status = 'deleting'`, id)); err != nil {
		return err
	}
	return tx.Commit()
}

// ServiceLinks returns a service's links by key.
func (s *Store) ServiceLinks(serviceID string) ([]Link, error) {
	rows, err := s.db.Query(`SELECT `+databaseCols+`, l.key, l.property FROM database_links l JOIN databases d ON d.id = l.database_id WHERE l.service_id = ? ORDER BY l.key`, serviceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []Link{}
	for rows.Next() {
		var l Link
		if l.Database, err = scanDatabase(rows, &l.Key, &l.Property); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// SetLink links key of svc to a property of db, replacing what key was linked
// to. Both must belong to one project.
func (s *Store) SetLink(by Token, svc Service, db Database, key, property string) error {
	if err := validate.EnvKey(key); err != nil {
		return err
	}
	if !slices.Contains(LinkProperties, property) {
		return fmt.Errorf("%w: property: must be one of %v", validate.ErrInvalid, LinkProperties)
	}
	return s.write(by, svc.ProjectID, func(tx *sql.Tx) error {
		if err := inProject(tx, db.ProjectID, svc.ID); err != nil {
			return err
		}
		return mustAffect(tx.Exec(`INSERT INTO database_links (service_id, key, database_id, property)
SELECT ?, ?, id, ? FROM databases WHERE id = ? AND project_id = ? AND status != 'deleting'
ON CONFLICT (service_id, key) DO UPDATE SET database_id = excluded.database_id, property = excluded.property`, svc.ID, key, property, db.ID, svc.ProjectID))
	})
}

// DeleteLink removes the link of svc's env var key.
func (s *Store) DeleteLink(by Token, svc Service, key string) error {
	return s.write(by, svc.ProjectID, func(tx *sql.Tx) error {
		return mustAffect(tx.Exec(`DELETE FROM database_links WHERE service_id = ? AND key = ?`, svc.ID, key))
	})
}
