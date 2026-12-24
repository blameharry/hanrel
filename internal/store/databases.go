package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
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

// MaxDatabases caps the servers of one project: each holds memory all the time.
const MaxDatabases = 10

// ErrTooManyDatabases means the project has as many databases as it may.
var ErrTooManyDatabases = fmt.Errorf("a project may have at most %d databases", MaxDatabases)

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
	// RestoreFrom, given to CreateDatabase only, is the backup to fill a new
	// database from.
	RestoreFrom string `json:"-"`
	// SkipFinal deletes it without a final backup.
	SkipFinal bool `json:"-"`
	// Initialized is set once it has answered for the first time. Before that
	// its volume holds nothing; after, a missing volume is lost data.
	Initialized bool `json:"-"`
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

// DefaultBackups is how many scheduled backups are kept when Backups is 0.
const DefaultBackups = 7

// Kept is how many scheduled backups c keeps.
func (c DatabaseConfig) Kept() int64 {
	if c.Backups == 0 {
		return DefaultBackups
	}
	return c.Backups
}

// DatabaseChange is the part of a DatabaseConfig a hanrel.yaml names: what it
// leaves out (nil) stays as it is.
type DatabaseChange struct {
	CPUMillis   *int64 `yaml:"cpuMillis,omitempty"`
	MemoryMB    *int64 `yaml:"memoryMB,omitempty"`
	PIDs        *int64 `yaml:"pids,omitempty"`
	Backups     *int64 `yaml:"backups,omitempty"`
	PreviewCopy *bool  `yaml:"previewCopy,omitempty"`
}

// On returns c with the change made.
func (d DatabaseChange) On(c DatabaseConfig) DatabaseConfig {
	for _, x := range []struct{ to, from *int64 }{{&c.CPUMillis, d.CPUMillis}, {&c.MemoryMB, d.MemoryMB}, {&c.PIDs, d.PIDs}, {&c.Backups, d.Backups}} {
		if x.from != nil {
			*x.to = *x.from
		}
	}
	if d.PreviewCopy != nil {
		c.PreviewCopy = *d.PreviewCopy
	}
	return c
}

// ChangeTo is the change that names every setting of c that is not the default.
func ChangeTo(c DatabaseConfig) DatabaseChange {
	var d DatabaseChange
	for _, x := range []struct {
		to   **int64
		from int64
	}{{&d.CPUMillis, c.CPUMillis}, {&d.MemoryMB, c.MemoryMB}, {&d.PIDs, c.PIDs}, {&d.Backups, c.Backups}} {
		if x.from != 0 {
			*x.to = &x.from
		}
	}
	if c.PreviewCopy {
		d.PreviewCopy = &c.PreviewCopy
	}
	return d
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

// databaseVersions are the major versions hanrel offers, the default last.
// internal/data has an image for each.
var databaseVersions = map[string][]string{Postgres: {"16", "17", "18"}, Redis: {"7", "8"}}

// DatabaseVersion checks engine and v against what hanrel offers, and returns
// v or, when it is "", the engine's default.
func DatabaseVersion(engine, v string) (string, error) {
	vs, ok := databaseVersions[engine]
	if !ok {
		return "", fmt.Errorf("%w: engine: must be postgres or redis", validate.ErrInvalid)
	}
	if v == "" {
		return vs[len(vs)-1], nil
	}
	if !slices.Contains(vs, v) {
		return "", fmt.Errorf("%w: version: must be one of %s", validate.ErrInvalid, strings.Join(vs, ", "))
	}
	return v, nil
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
	// Managed links are hanrel.yaml's: read only in the API.
	Managed bool `json:"managed"`
}

// recheck checks by again inside a write's own transaction, and that projectID
// is still one it reaches: in its team, and the token's own if it is limited to
// one. A project out of reach is ErrNotFound, lost access ErrActor.
func recheck(tx *sql.Tx, by Actor, projectID string) error {
	if err := by.check(tx); err != nil {
		return err
	}
	var ok bool
	err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM projects WHERE id = ?1 AND team_id = ?2)
AND NOT EXISTS (SELECT 1 FROM tokens WHERE id = ?3 AND (team_id != ?2 OR project_id NOT IN ('', ?1)))`, projectID, by.TeamID, by.TokenID).Scan(&ok)
	if err == nil && !ok {
		return ErrNotFound
	}
	return err
}

// write runs f in a transaction after recheck.
func (s *Store) write(by Actor, projectID string, f func(*sql.Tx) error) error {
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

const databaseCols = `d.id, d.project_id, d.name, d.engine, d.version, d.config, d.password, d.volume, d.status, d.error, d.managed_by, d.created_at, d.initialized, d.skip_final`

func scanDatabase(row interface{ Scan(...any) error }, more ...any) (Database, error) {
	var d Database
	var cfg string
	var at int64
	err := row.Scan(append([]any{&d.ID, &d.ProjectID, &d.Name, &d.Engine, &d.Version, &cfg, &d.Password, &d.Volume, &d.Status, &d.Error, &d.ManagedBy, &at, &d.Initialized, &d.SkipFinal}, more...)...)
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
// already: ServiceLinks tells. The caller has checked engine and version. A
// name a service or database of the project has is ErrExists; one database
// over the cap is ErrTooManyDatabases.
func (s *Store) CreateDatabase(by Actor, d Database, services []string) (Database, error) {
	if err := validate.ServiceName(d.Name); err != nil {
		return Database{}, err
	}
	if err := d.Config.Validate(); err != nil {
		return Database{}, err
	}
	if d.Config.PreviewCopy && by.Role != RoleOwner {
		return Database{}, ErrActor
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
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM databases WHERE project_id = ?`, d.ProjectID).Scan(&n); err != nil {
			return err
		} else if n >= MaxDatabases {
			return ErrTooManyDatabases
		}
		if _, err := tx.Exec(`INSERT INTO databases (id, project_id, name, engine, version, config, password, volume, status, managed_by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			d.ID, d.ProjectID, d.Name, d.Engine, d.Version, string(cfg), d.Password, d.Volume, d.Status, d.ManagedBy, d.CreatedAt.UnixNano()); err != nil {
			return fmt.Errorf("create database: %w", err)
		}
		if d.RestoreFrom != "" {
			var kept bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM backups WHERE id = ? AND team_id != '')`, d.RestoreFrom).Scan(&kept); err != nil {
				return err
			}
			if kept && by.Role != RoleOwner { // another project's data
				return ErrActor
			}
			if _, err := insertRestore(tx, d, d.RestoreFrom, true); err != nil {
				return err
			}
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
	err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM services WHERE id = ? AND project_id = ? AND deleting = 0)`, serviceID, projectID).Scan(&ok)
	if err == nil && !ok {
		return ErrNotFound
	}
	return err
}

// GetDatabase finds a database by ID or name inside projectID only.
func (s *Store) GetDatabase(projectID, idOrName string) (Database, error) {
	return scanDatabase(s.db.QueryRow(`SELECT `+databaseCols+` FROM databases d WHERE d.project_id = ? AND (d.id = ? OR d.name = ?)`, projectID, idOrName, idOrName))
}

// DatabaseByID finds a database of any project, for hanrel's own use.
func (s *Store) DatabaseByID(id string) (Database, error) {
	return scanDatabase(s.db.QueryRow(`SELECT `+databaseCols+` FROM databases d WHERE d.id = ?`, id))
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

// NeedsOwner reports whether only an owner may change a database's config from
// c to next: it shows production's data to every branch's code, or keeps fewer
// backups, which deletes the oldest.
func (c DatabaseConfig) NeedsOwner(next DatabaseConfig) bool {
	return (next.PreviewCopy && !c.PreviewCopy) || next.Kept() < c.Kept()
}

// ChangeDatabaseConfig applies change to the config the database has now, in
// the same transaction: a request that took its time cannot bring back what
// another one changed meanwhile. It returns the new config. Of a database that
// hanrel.yaml declares only the retention can change (ErrManaged).
func (s *Store) ChangeDatabaseConfig(by Actor, d Database, change func(*DatabaseConfig) error) (DatabaseConfig, error) {
	var c DatabaseConfig
	err := s.write(by, d.ProjectID, func(tx *sql.Tx) error {
		var raw, managedBy string
		if err := tx.QueryRow(`SELECT config, managed_by FROM databases WHERE id = ? AND project_id = ? AND status != 'deleting'`, d.ID, d.ProjectID).Scan(&raw, &managedBy); err != nil {
			return notFound(err)
		}
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			return err
		}
		was := c
		if err := errors.Join(change(&c), c.Validate()); err != nil {
			return err
		}
		if others := c; managedBy != "" {
			if others.Backups = was.Backups; others != was {
				return ErrManaged
			}
		}
		if was.NeedsOwner(c) && by.Role != RoleOwner {
			return ErrActor
		}
		cfg, err := json.Marshal(c)
		if err != nil {
			return err
		}
		return mustAffect(tx.Exec(`UPDATE databases SET config = ? WHERE id = ?`, string(cfg), d.ID))
	})
	return c, err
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

// SetDatabaseVolume switches a database to the volume that holds its data.
func (s *Store) SetDatabaseVolume(id, volume string) error {
	return mustAffect(s.db.Exec(`UPDATE databases SET volume = ? WHERE id = ?`, volume, id))
}

// SetDatabaseInitialized records that a database has answered once.
func (s *Store) SetDatabaseInitialized(id string) error {
	return mustAffect(s.db.Exec(`UPDATE databases SET initialized = 1 WHERE id = ?`, id))
}

// BeginDeleteDatabase marks a database deleting and drops its links, so no
// later deploy gets its credentials. From here on it only goes away, after a
// final backup unless skipFinal. It may be called again to change skipFinal.
func (s *Store) BeginDeleteDatabase(by Actor, d Database, skipFinal bool) error {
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
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if _, err := tx.Exec(`UPDATE restores SET status = 'failed', error = 'the database was deleted', finished_at = ? WHERE database_id = ? AND status IN ('pending', 'running', 'switched')`, now(), id); err != nil {
		return err
	}
	if err := mustAffect(tx.Exec(`DELETE FROM databases WHERE id = ? AND status = 'deleting'`, id)); err != nil {
		return err
	}
	return tx.Commit()
}

// ServiceLinks returns a service's links by key.
func (s *Store) ServiceLinks(serviceID string) ([]Link, error) {
	rows, err := s.db.Query(`SELECT `+databaseCols+`, l.key, l.property, l.managed != 0 FROM database_links l JOIN databases d ON d.id = l.database_id WHERE l.service_id = ? ORDER BY l.key`, serviceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []Link{}
	for rows.Next() {
		var l Link
		if l.Database, err = scanDatabase(rows, &l.Key, &l.Property, &l.Managed); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// SetLink links key of svc to a property of db, replacing what key was linked
// to. Both must belong to one project. A link hanrel.yaml set is ErrManaged.
func (s *Store) SetLink(by Actor, svc Service, db Database, key, property string) error {
	if err := errors.Join(validate.EnvKey(key), CheckDatabaseKey(key)); err != nil {
		return err
	}
	if !slices.Contains(LinkProperties, property) {
		return fmt.Errorf("%w: property: must be one of %v", validate.ErrInvalid, LinkProperties)
	}
	return s.write(by, svc.ProjectID, func(tx *sql.Tx) error {
		if err := inProject(tx, db.ProjectID, svc.ID); err != nil {
			return err
		}
		if err := unmanaged(tx, svc.ID, key); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM service_links WHERE service_id = ? AND key = ?`, svc.ID, key); err != nil {
			return err
		}
		return mustAffect(tx.Exec(`INSERT INTO database_links (service_id, key, database_id, property)
SELECT ?, ?, id, ? FROM databases WHERE id = ? AND project_id = ? AND status != 'deleting'
ON CONFLICT (service_id, key) DO UPDATE SET database_id = excluded.database_id, property = excluded.property`, svc.ID, key, property, db.ID, svc.ProjectID))
	})
}

// unmanaged is ErrManaged if hanrel.yaml set the link of a service's key, to a
// database or a service.
func unmanaged(tx *sql.Tx, serviceID, key string) error {
	var managed bool
	err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM database_links WHERE service_id = ?1 AND key = ?2 AND managed != 0)
  OR EXISTS (SELECT 1 FROM service_links WHERE service_id = ?1 AND key = ?2 AND managed != 0)`, serviceID, key).Scan(&managed)
	if err == nil && managed {
		return ErrManaged
	}
	return err
}

// DeleteLink removes the link of svc's env var key, unless hanrel.yaml set it
// (ErrManaged).
func (s *Store) DeleteLink(by Actor, svc Service, key string) error {
	return s.write(by, svc.ProjectID, func(tx *sql.Tx) error {
		if err := unmanaged(tx, svc.ID, key); err != nil {
			return err
		}
		return mustAffect(tx.Exec(`DELETE FROM database_links WHERE service_id = ? AND key = ?`, svc.ID, key))
	})
}
