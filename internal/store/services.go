package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/cron"
	"github.com/blameharry/hanrel/internal/validate"
)

// Service types.
const (
	TypeWeb     = "web"
	TypePrivate = "private"
	TypeWorker  = "worker"
	TypeCron    = "cron"
	TypeStatic  = "static"
)

// Values of ServiceConfig.Sleep besides "".
const (
	SleepOn  = "on"
	SleepOff = "off"
)

// ServiceTypes are all of them.
var ServiceTypes = []string{TypeWeb, TypePrivate, TypeWorker, TypeCron, TypeStatic}

// MaxServices is the most services a project, or its hanrel.yaml, has.
const MaxServices = 50

// PrimaryName is the name of the service every project is created with.
const PrimaryName = "web"

const defaultPort = 3000

// maxServiceHost is the longest host label of a non primary service, so its
// per-push preview host <label>-dpl-<10> still fits a 63 char label.
const maxServiceHost = 63 - len("-dpl-") - 10

// ErrPrimary means the operation is not allowed on a project's primary service.
var ErrPrimary = errors.New("the primary service cannot be deleted")

// Service is one thing a project runs. Host is the first label of its public
// host, "" when it has none. Exactly one service per project is Primary: its
// host is the project's name.
type Service struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	Host      string `json:"host"`
	Primary   bool   `json:"primary"`
	ManagedBy string `json:"managedBy"` // "" or ManagedBlueprint; ManagedPreview only in a preview
	// LeftBlueprint is the commit whose hanrel.yaml stopped declaring the
	// service: it runs on as it was, editable, and deploys again with a later
	// commit. "" once a file declares it, or if none ever did.
	LeftBlueprint string        `json:"leftBlueprint"`
	Config        ServiceConfig `json:"config"`
	CreatedAt     time.Time     `json:"createdAt"`
}

// ServiceConfig is how a service runs. A deploy keeps the copy it was made
// with. Zero values mean the default; never change what a zero means, since
// stored deploys rely on it.
type ServiceConfig struct {
	// Port is where the container listens, also given to it as PORT.
	Port int `json:"port" yaml:"port,omitempty"`
	// HealthPath must answer under 400 for a deploy to go live. "" accepts
	// any answer under 500 on "/".
	HealthPath string `json:"healthPath" yaml:"healthPath,omitempty"`
	// Command replaces the image's entrypoint and command. It is an argv, never
	// a shell string.
	Command []string `json:"command" yaml:"command,omitempty"`
	// Limits. 0 is runtime.DefaultLimits: 1 CPU, 1024 MB, 512 PIDs.
	CPUMillis int64 `json:"cpuMillis" yaml:"cpuMillis,omitempty"`
	MemoryMB  int64 `json:"memoryMB" yaml:"memoryMB,omitempty"`
	PIDs      int64 `json:"pids" yaml:"pids,omitempty"`
	// RootDir is the build context, a directory of the repo; "" is its root.
	RootDir string `json:"rootDir" yaml:"rootDir,omitempty"`
	// Dockerfile is a path below RootDir. "" detects how to build.
	Dockerfile string `json:"dockerfile" yaml:"dockerfile,omitempty"`
	// DrainSeconds is how long a replaced container gets to finish its open
	// requests, and then again after SIGTERM. 0 is 30 s, then 10 s.
	DrainSeconds int `json:"drainSeconds" yaml:"drainSeconds,omitempty"`
	// DiskPath mounts the service's persistent disk there; "" is no disk.
	DiskPath string `json:"diskPath" yaml:"diskPath,omitempty"`
	// Schedule is when a cron service runs: five cron fields, in UTC.
	Schedule string `json:"schedule" yaml:"schedule,omitempty"`
	// TimeoutSeconds ends a cron run; 0 is one hour.
	TimeoutSeconds int `json:"timeoutSeconds" yaml:"timeoutSeconds,omitempty"`
	// PublishPath is the directory below RootDir a static site is served from
	// (after its build, if it has one). "" is out, dist or build, or without a
	// build RootDir itself.
	PublishPath string `json:"publishPath" yaml:"publishPath,omitempty"`
	// Previews runs a cron service in previews too; every other type always
	// runs there.
	Previews bool `json:"previews" yaml:"previews,omitempty"`
	// PreviewSeed is run once in a new preview, in this service's image and
	// with its env, before the service first starts there: migrations and
	// sample data. It is an argv, and runs only if the preview has a database.
	PreviewSeed []string `json:"previewSeed" yaml:"previewSeed,omitempty"`
	// Sleep is when the service sleeps while nobody requests it: "" in
	// previews only, "on" in production too, "off" never.
	Sleep string `json:"sleep" yaml:"sleep,omitempty"`
	// NextCacheRedis names a managed Redis, linked to the service, for the
	// entries of a Next.js cache; "" keeps them in the cache volume. A full Redis
	// evicts any key with a TTL, so the cache can cost an app that shares it its
	// own, such as sessions: it should have a Redis to itself.
	NextCacheRedis string `json:"nextCacheRedis" yaml:"nextCacheRedis,omitempty"`
}

// Public reports whether services of type typ are served on a host.
func Public(typ string) bool { return typ == TypeWeb || typ == TypeStatic }

// listens reports whether services of type typ have a port.
func listens(typ string) bool { return Public(typ) || typ == TypePrivate }

var healthPathRe = regexp.MustCompile(`^/([A-Za-z0-9._~-][A-Za-z0-9._~/-]{0,254})?$`)

// Validate checks every field of a service of type typ against its
// allowlist. Zero values pass.
func (c ServiceConfig) Validate(typ string) error {
	bad := func(field, why string) error { return fmt.Errorf("%w: %s: %s", validate.ErrInvalid, field, why) }
	if !listens(typ) && (c.Port != 0 || c.HealthPath != "") {
		return bad("port", "a "+typ+" listens on no port, so it takes no port or healthPath")
	}
	if c.Port < 0 || c.Port > 65535 {
		return bad("port", "must be 1 to 65535")
	}
	if c.HealthPath != "" && !healthPathRe.MatchString(c.HealthPath) {
		return bad("healthPath", "must be an absolute path of [A-Za-z0-9._~/-], without a query")
	}
	for field, argv := range map[string][]string{"command": c.Command, "previewSeed": c.PreviewSeed} {
		if len(argv) > 64 || (len(argv) > 0 && argv[0] == "") {
			return bad(field, "must be a list of at most 64 arguments, the first not empty")
		}
		for _, a := range argv {
			if len(a) > 4096 || strings.ContainsRune(a, 0) {
				return bad(field, "each argument is at most 4096 bytes, without NUL")
			}
		}
	}
	if len(c.PreviewSeed) > 0 && (typ == TypeCron || typ == TypeStatic) {
		return bad("previewSeed", "a "+typ+" service takes none; set it on the service that owns the database")
	}
	switch {
	case typ == TypeCron:
		if _, err := cron.Parse(c.Schedule); err != nil {
			return err
		}
	case c.Schedule != "" || c.TimeoutSeconds != 0 || c.Previews:
		return bad("schedule", "only a cron service takes a schedule, timeoutSeconds and previews")
	}
	switch {
	case c.Sleep != "" && c.Sleep != SleepOn && c.Sleep != SleepOff:
		return bad("sleep", `must be "on", "off" or empty`)
	case c.Sleep != "" && !listens(typ):
		return bad("sleep", "a "+typ+" never sleeps")
	}
	if c.NextCacheRedis != "" {
		if typ != TypeWeb && typ != TypePrivate {
			return bad("nextCacheRedis", "only a web or private service takes one")
		}
		if err := validate.ServiceName(c.NextCacheRedis); err != nil {
			return bad("nextCacheRedis", "must be the name of a database of the project")
		}
	}
	if c.TimeoutSeconds < 0 || c.TimeoutSeconds > 24*60*60 {
		return bad("timeoutSeconds", "must be 1 to 86400, or 0 for the default")
	}
	if typ == TypeStatic && (len(c.Command) > 0 || c.Dockerfile != "" || c.DiskPath != "") {
		return bad("type", "a static site takes no command, dockerfile or diskPath; use a web service for those")
	}
	if typ != TypeStatic && c.PublishPath != "" {
		return bad("publishPath", "only a static site takes one")
	}
	for field, p := range map[string]string{"rootDir": c.RootDir, "dockerfile": c.Dockerfile, "publishPath": c.PublishPath} {
		if p == "" {
			continue
		}
		if err := validate.RepoPath(p); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
	}
	if c.DrainSeconds < 0 || c.DrainSeconds > 300 {
		return bad("drainSeconds", "must be 1 to 300, or 0 for the default")
	}
	if c.DiskPath != "" {
		if err := validate.MountPath(c.DiskPath); err != nil {
			return fmt.Errorf("diskPath: %w", err)
		}
	}
	for _, l := range []struct {
		field    string
		v        int64
		min, max int64
	}{{"cpuMillis", c.CPUMillis, 50, 256_000}, {"memoryMB", c.MemoryMB, 16, 1 << 20}, {"pids", c.PIDs, 8, 32768}} {
		if l.v != 0 && (l.v < l.min || l.v > l.max) {
			return bad(l.field, fmt.Sprintf("must be %d to %d, or 0 for the default", l.min, l.max))
		}
	}
	return nil
}

// withDefaults fills what a stored config of a service of type typ has
// explicitly.
func (c ServiceConfig) withDefaults(typ string) ServiceConfig {
	if c.Port == 0 && listens(typ) {
		c.Port = defaultPort
	}
	return c.normalize()
}

// normalize makes the JSON form uniform.
func (c ServiceConfig) normalize() ServiceConfig {
	if c.Command == nil {
		c.Command = []string{}
	}
	if c.PreviewSeed == nil {
		c.PreviewSeed = []string{}
	}
	return c
}

const serviceCols = `id, project_id, name, type, host, is_primary, managed_by, left_commit, config, created_at`

func scanService(row interface{ Scan(...any) error }) (Service, error) {
	var s Service
	var cfg string
	var at int64
	if err := row.Scan(&s.ID, &s.ProjectID, &s.Name, &s.Type, &s.Host, &s.Primary, &s.ManagedBy, &s.LeftBlueprint, &cfg, &at); err != nil {
		return s, notFound(err)
	}
	s.CreatedAt = time.Unix(0, at)
	if err := json.Unmarshal([]byte(cfg), &s.Config); err != nil {
		return s, fmt.Errorf("service config: %w", err)
	}
	s.Config = s.Config.normalize()
	return s, nil
}

// insertService validates and inserts svc with a new ID.
func insertService(q querier, svc Service) (Service, error) {
	if err := svc.Config.Validate(svc.Type); err != nil {
		return Service{}, err
	}
	svc.Config = svc.Config.withDefaults(svc.Type)
	cfg, err := json.Marshal(svc.Config)
	if err != nil {
		return Service{}, err
	}
	if taken, err := nameTaken(q, svc.ProjectID, svc.Name); err != nil {
		return Service{}, err
	} else if taken { // by a service, or by a database: they share the network's names
		return Service{}, ErrExists
	}
	var n int
	if err := q.QueryRow(`SELECT COUNT(*) FROM services WHERE project_id = ?`, svc.ProjectID).Scan(&n); err != nil {
		return Service{}, err
	}
	if n >= MaxServices {
		return Service{}, fmt.Errorf("%w: a project has at most %d services", validate.ErrInvalid, MaxServices)
	}
	svc.ID, svc.CreatedAt = newID("s_"), time.Now()
	_, err = q.Exec(`INSERT INTO services (id, project_id, name, type, host, is_primary, managed_by, config, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		svc.ID, svc.ProjectID, svc.Name, svc.Type, svc.Host, svc.Primary, svc.ManagedBy, string(cfg), svc.CreatedAt.UnixNano())
	switch {
	case err == nil:
		return svc, nil
	case strings.Contains(err.Error(), "services.host"):
		return Service{}, fmt.Errorf("%w: %s", ErrHostTaken, svc.Host)
	case strings.Contains(err.Error(), "services.project_id, services.name"):
		return Service{}, ErrExists
	}
	return Service{}, fmt.Errorf("create service: %w", err)
}

// CreateService adds a non primary service to svc.ProjectID. A public one is
// served at <project>-<name>; a label any project or service holds fails with
// ErrHostTaken, a name the project already has with ErrExists.
func (s *Store) CreateService(svc Service) (Service, error) {
	if err := validate.ServiceName(svc.Name); err != nil {
		return Service{}, err
	}
	p, err := s.ProjectByID(svc.ProjectID)
	if err != nil {
		return Service{}, err
	}
	svc.Primary = false
	if svc.Host, err = serviceHost(p.Name, svc.Name, svc.Type); err != nil {
		return Service{}, err
	}
	tx, err := s.db.Begin() // holds the write lock, so no database can take the name meanwhile
	if err != nil {
		return Service{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if svc, err = insertService(tx, svc); err != nil {
		return Service{}, err
	}
	return svc, tx.Commit()
}

// serviceHost is the production host label of a non primary service, "" for
// a type without one.
func serviceHost(project, name, typ string) (string, error) {
	if !Public(typ) {
		return "", nil
	}
	h := project + "-" + name
	// The project name rules also keep a service off every preview host:
	// service "git-x" of "shop" would be the preview of shop's branch x.
	if err := validate.ProjectName(h); err != nil || len(h) > maxServiceHost {
		return "", fmt.Errorf("%w: service name: %s must be at most %d characters and not a reserved preview form", validate.ErrInvalid, h, maxServiceHost)
	}
	return h, nil
}

// GetService finds a service by ID or name inside projectID only. One that is
// being deleted is not found, here and in ListServices.
func (s *Store) GetService(projectID, idOrName string) (Service, error) {
	return scanService(s.db.QueryRow(`SELECT `+serviceCols+` FROM services WHERE project_id = ? AND (id = ? OR name = ?) AND deleting = 0`, projectID, idOrName, idOrName))
}

// PrimaryService returns projectID's primary service.
func (s *Store) PrimaryService(projectID string) (Service, error) {
	return scanService(s.db.QueryRow(`SELECT `+serviceCols+` FROM services WHERE project_id = ? AND is_primary = 1`, projectID))
}

const whereProject = `WHERE project_id = ? AND deleting = 0 ORDER BY is_primary DESC, name`

// ListServices returns a project's services, the primary first, then by name.
func (s *Store) ListServices(projectID string) ([]Service, error) {
	return queryServices(s.db, whereProject, projectID)
}

func queryServices(q interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, where string, args ...any) ([]Service, error) {
	rows, err := q.Query(`SELECT `+serviceCols+` FROM services `+where, args...) //nolint:gosec // serviceCols and every where passed here are constants; values are bound as args
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []Service{}
	for rows.Next() {
		x, err := scanService(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// ChangeServiceConfig applies change to the config svc has now, in the same
// transaction: a request that took its time cannot bring back what another one
// changed meanwhile. ErrManaged if hanrel.yaml declares the service by now.
func (s *Store) ChangeServiceConfig(by Actor, svc Service, change func(*ServiceConfig) error) error {
	return s.write(by, svc.ProjectID, func(tx *sql.Tx) error {
		cur, err := scanService(tx.QueryRow(`SELECT `+serviceCols+` FROM services s WHERE s.id = ? AND s.project_id = ? AND s.deleting = 0`, svc.ID, svc.ProjectID))
		if err != nil {
			return err
		}
		if cur.ManagedBy != "" {
			return ErrManaged
		}
		c := cur.Config
		if err := change(&c); err != nil {
			return err
		}
		if err := c.Validate(cur.Type); err != nil {
			return err
		}
		b, err := json.Marshal(c.withDefaults(cur.Type))
		if err != nil {
			return err
		}
		return mustAffect(tx.Exec(`UPDATE services SET config = ? WHERE id = ?`, string(b), svc.ID))
	})
}

// SetServiceConfig replaces svc's config with c; it applies to later deploys.
func (s *Store) SetServiceConfig(svc Service, c ServiceConfig) error {
	if err := c.Validate(svc.Type); err != nil {
		return err
	}
	b, err := json.Marshal(c.withDefaults(svc.Type))
	if err != nil {
		return err
	}
	return mustAffect(s.db.Exec(`UPDATE services SET config = ? WHERE id = ?`, string(b), svc.ID))
}

// MarkServiceDeleting starts the deletion of a service: it is not found any
// more and none of its deploys is live, but its name and host stay taken until
// DeleteService, so nobody can claim them while it still serves.
func (s *Store) MarkServiceDeleting(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	var primary bool
	if err := tx.QueryRow(`SELECT is_primary FROM services WHERE id = ? AND deleting = 0`, id).Scan(&primary); err != nil {
		return notFound(err)
	}
	if primary {
		return ErrPrimary
	}
	if err := unreferenced(tx, id); err != nil {
		return err
	}
	for _, q := range []string{
		`UPDATE services SET deleting = 1 WHERE id = ?`,
		`UPDATE deploys SET status = 'superseded' WHERE service_id = ? AND status = 'live'`,
		`DELETE FROM database_links WHERE service_id = ?`,
		`DELETE FROM service_links WHERE service_id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeletingServices returns the services whose deletion has not finished,
// across all teams, for Restore.
func (s *Store) DeletingServices() ([]Service, error) {
	return queryServices(s.db, `WHERE deleting = 1`)
}

// DeleteService ends the deletion MarkServiceDeleting started: the service,
// its env and its run history go, in one transaction, and its name and host are free. Its deploys
// stay as history.
func (s *Store) DeleteService(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	for _, q := range []string{
		`UPDATE deploys SET status = 'superseded' WHERE service_id = ? AND status = 'live'`,
		`DELETE FROM env WHERE service_id = ? AND service_id IN (SELECT id FROM services WHERE deleting = 1)`,
		`DELETE FROM blueprint_env WHERE service_id = ? AND service_id IN (SELECT id FROM services WHERE deleting = 1)`,
		`DELETE FROM cron_runs WHERE service_id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	if err := mustAffect(tx.Exec(`DELETE FROM services WHERE id = ? AND deleting = 1`, id)); err != nil {
		return err
	}
	return tx.Commit()
}

// ErrServiceChanged means a service is not what the caller read any more.
var ErrServiceChanged = errors.New("the service changed meanwhile")

// CreateServiceDeploy is CreateDeploy for svc as the caller read it. If its
// name, type or config changed since (a hanrel.yaml took it over), nothing is
// recorded and it fails with ErrServiceChanged; a service that is gone is
// ErrNotFound. ApplyBlueprint decides whether a service ever deployed in one
// write transaction, so of the two one always sees the other.
func (s *Store) CreateServiceDeploy(svc Service, d Deploy) (Deploy, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Deploy{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	now, err := scanService(tx.QueryRow(`SELECT `+serviceCols+` FROM services WHERE id = ? AND deleting = 0`, svc.ID))
	if err != nil {
		return Deploy{}, err
	}
	if now.Name != svc.Name || now.Type != svc.Type || !reflect.DeepEqual(now.Config, svc.Config) {
		return Deploy{}, ErrServiceChanged
	}
	d.ProjectID, d.ServiceID, d.Config = svc.ProjectID, svc.ID, svc.Config
	if d, err = insertDeploy(tx, d); err != nil {
		return Deploy{}, err
	}
	return d, tx.Commit()
}

const everDeployed = `EXISTS (SELECT 1 FROM deploys WHERE service_id = ? AND preview_id = '' AND (status != 'failed' OR image != ''))`

// EverDeployed reports whether a production deploy of the service ever got as
// far as an image, or may be on its way there.
func (s *Store) EverDeployed(serviceID string) (yes bool, err error) {
	return yes, s.db.QueryRow(`SELECT `+everDeployed, serviceID).Scan(&yes)
}

// ListServiceDeploys returns every deploy of one service in one preview, or
// in production when previewID is "", newest first.
func (s *Store) ListServiceDeploys(serviceID, previewID string) ([]Deploy, error) {
	return s.deploys(`WHERE service_id = ? AND preview_id = ? ORDER BY created_at DESC, rowid DESC`, serviceID, previewID)
}

// LiveDeploy returns a service's newest live production deploy.
func (s *Store) LiveDeploy(serviceID string) (Deploy, error) { return s.LiveSlotDeploy(serviceID, "") }

// LiveSlotDeploy returns a service's newest live deploy in one preview, or in
// production when previewID is "".
func (s *Store) LiveSlotDeploy(serviceID, previewID string) (Deploy, error) {
	d, err := scanDeploy(s.db.QueryRow(`SELECT `+deployCols+` FROM deploys WHERE service_id = ? AND preview_id = ? AND status = 'live' ORDER BY created_at DESC, rowid DESC LIMIT 1`, serviceID, previewID))
	return d, notFound(err)
}

// LiveGroup returns the live deploys of a project in one preview, or in
// production when previewID is "".
func (s *Store) LiveGroup(projectID, previewID string) ([]Deploy, error) {
	return s.deploys(`WHERE project_id = ? AND preview_id = ? AND status = 'live' ORDER BY created_at, rowid`, projectID, previewID)
}

// SetContainer records the container a deploy runs in, and nothing else:
// unlike UpdateDeploy it cannot bring back a status that changed meanwhile.
func (s *Store) SetContainer(deployID, containerID, addr string) error {
	return mustAffect(s.db.Exec(`UPDATE deploys SET container_id = ?, addr = ? WHERE id = ?`, containerID, addr, deployID))
}

// LatestDeploy returns a service's newest production deploy, whatever became
// of it.
func (s *Store) LatestDeploy(serviceID string) (Deploy, error) {
	d, err := scanDeploy(s.db.QueryRow(`SELECT `+deployCols+` FROM deploys WHERE service_id = ? AND preview_id = '' ORDER BY created_at DESC, rowid DESC LIMIT 1`, serviceID))
	return d, notFound(err)
}

// migrateServices turns every project of an older database into one primary
// web service: its port and host, its deploys (each with a config snapshot)
// and its env. projects.port exists only before it has run; the whole change
// is one transaction. The service_id and config columns of deploys are
// already added.
func migrateServices(db *sql.DB) error {
	if ok, err := hasColumn(db, "projects", "port"); err != nil || !ok {
		return err
	}
	envByProject, err := hasColumn(db, "env", "project_id")
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if _, err := tx.Exec(`INSERT INTO services (id, project_id, name, type, host, is_primary, config, created_at)
  SELECT 's_' || lower(hex(randomblob(12))), id, 'web', 'web', name, 1, json_object('port', port), created_at FROM projects;
UPDATE deploys SET (service_id, config) = (SELECT id, config FROM services WHERE services.project_id = deploys.project_id);
ALTER TABLE projects DROP COLUMN port;`); err != nil {
		return fmt.Errorf("services: %w", err)
	}
	if envByProject {
		if _, err := tx.Exec(`CREATE TABLE env_new (
  service_id  TEXT NOT NULL REFERENCES services(id),
  environment TEXT NOT NULL DEFAULT 'production' CHECK (environment IN ('production', 'preview')),
  key         TEXT NOT NULL,
  sealed      BLOB NOT NULL,
  generated   INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (service_id, environment, key)
);
INSERT INTO env_new (service_id, environment, key, sealed)
  SELECT s.id, e.environment, e.key, e.sealed FROM env e JOIN services s ON s.project_id = e.project_id;
DROP TABLE env;
ALTER TABLE env_new RENAME TO env;`); err != nil {
			return fmt.Errorf("service env: %w", err)
		}
	}
	return tx.Commit()
}
