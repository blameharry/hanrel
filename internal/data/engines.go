package data

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// version is one selectable major version: its image, pinned by digest, and
// where that image declares its VOLUME (the data must be mounted right there,
// or Docker adds an anonymous volume of its own).
type version struct{ image, volume string }

const pgVolume = "/var/lib/postgresql/data"

// images are the official alpine images. Bump a pin here and every database
// of that version is recreated on it when hanrel next starts.
var images = map[string]map[string]version{
	store.Postgres: {
		"16": {"postgres:16.16-alpine@sha256:e7642ac3e515e24afb33f63eb6a21f3326e4c0ae6110129f5ef206ee48502c93", pgVolume},
		"17": {"postgres:17.12-alpine@sha256:84962f84a57fd2e6333de040999ad81cb6497e10bbf428579955fec06c5db325", pgVolume},
		"18": {"postgres:18.7-alpine@sha256:8b91ad9fee480dd9c050dd82285299bd6922db2a7cf19afb00fdb936ec561ce5", "/var/lib/postgresql"},
	},
	store.Redis: {
		"7": {"redis:7.4.12-alpine@sha256:7f7d30b7fdd09467bac58198a1f166dd69789d348d4fe859cccb20e0cf287fbe", "/data"},
		"8": {"redis:8.12.2-alpine@sha256:7c001f908c1ff6b7cb87fabf75dce17abea4de0f4a4a1e26d94a43a7c2a4ddb2", "/data"},
	},
}

var defaultVersion = map[string]string{store.Postgres: "18", store.Redis: "8"}

// Version checks engine and v against the versions hanrel offers, and returns
// v or, when it is "", the engine's default.
func Version(engine, v string) (string, error) {
	vs, ok := images[engine]
	if !ok {
		return "", fmt.Errorf("%w: engine: must be postgres or redis", validate.ErrInvalid)
	}
	if v == "" {
		v = defaultVersion[engine]
	}
	if _, ok := vs[v]; !ok {
		return "", fmt.Errorf("%w: version: %s", validate.ErrInvalid, map[string]string{store.Postgres: "must be 16, 17 or 18", store.Redis: "must be 7 or 8"}[engine])
	}
	return v, nil
}

func limits(c store.DatabaseConfig) runtime.Limits {
	l := runtime.DefaultLimits
	if c.CPUMillis > 0 {
		l.NanoCPUs = c.CPUMillis * 1e6
	}
	if c.MemoryMB > 0 {
		l.MemoryBytes = c.MemoryMB << 20
	}
	if c.PIDs > 0 {
		l.PIDs = c.PIDs
	}
	return l
}

// redisScript writes the config to tmpfs, so the password is never in an
// argv, then becomes the server. It is constant; everything that varies comes
// from the env.
const redisScript = `umask 077
printf 'requirepass %s\nmaxmemory %s\nmaxmemory-policy volatile-lru\nappendonly yes\ndir /data\n' "$REDIS_PASSWORD" "$REDIS_MAXMEMORY" > /tmp/redis.conf
exec redis-server /tmp/redis.conf`

// containerSpec is db's server on network.
func containerSpec(db store.Database, network, password string) (runtime.DatabaseSpec, error) {
	v, ok := images[db.Engine][db.Version]
	if !ok {
		return runtime.DatabaseSpec{}, fmt.Errorf("no image for %s %s", db.Engine, db.Version)
	}
	l := limits(db.Config)
	s := runtime.DatabaseSpec{
		Name: Container(db.ID), Image: v.image, Network: network, Alias: db.Name,
		Volume: runtime.Volume{Name: db.Volume, Path: v.volume}, Limits: l,
		StopGrace: time.Minute, // a large Postgres writes a checkpoint first
		Tmpfs:     map[string]string{"/tmp": "size=64m,mode=1777"},
	}
	if db.Engine == store.Redis {
		s.User = "999:1000"
		s.Entrypoint = []string{"sh", "-c", redisScript}
		// The rest of the memory limit is for the copy on write of a snapshot
		// or an append only file rewrite.
		s.Env = []string{"REDIS_PASSWORD=" + password, "REDIS_MAXMEMORY=" + strconv.FormatInt(l.MemoryBytes/2, 10)}
		return s, nil
	}
	s.User = "70:70"
	s.Tmpfs["/var/run/postgresql"] = "size=1m,mode=1777"
	s.ShmBytes = l.MemoryBytes / 4 // parallel queries; Docker's 64 MB default fails them
	s.Cmd = []string{"postgres", "-c", fmt.Sprintf("shared_buffers=%dMB", l.MemoryBytes>>20/4)}
	// POSTGRES_PASSWORD is the superuser's only until setup removes it. PGDATA
	// is below the mount, because initdb wants a directory it owns.
	s.Env = []string{"POSTGRES_PASSWORD=" + password, "PGDATA=" + v.volume + "/pgdata"}
	return s, nil
}

// ready is a command that succeeds once db answers over TCP: the Postgres
// image runs a socket only server while it initializes.
func ready(db store.Database, password string) runtime.ExecSpec {
	if db.Engine == store.Redis {
		return redisCLI(password, "PING")
	}
	return runtime.ExecSpec{Cmd: []string{"pg_isready", "-q", "-h", "127.0.0.1", "-U", deploy.PostgresAdmin}}
}

func redisCLI(password string, args ...string) runtime.ExecSpec {
	return runtime.ExecSpec{Cmd: append([]string{"redis-cli", "-e"}, args...), Env: []string{"REDISCLI_AUTH=" + password}}
}

// psql runs script as the superuser over the container's local socket,
// stopping at the first error. The first line keeps a failing statement, and
// any password in it, out of the server's log.
func psql(script string) runtime.ExecSpec {
	return runtime.ExecSpec{
		Cmd:   []string{"psql", "-X", "-q", "-w", "-v", "ON_ERROR_STOP=1", "-U", deploy.PostgresAdmin, "-d", "postgres", "-f", "-"},
		Stdin: strings.NewReader("SET log_min_error_statement = panic; SET log_statement = 'none'; SET log_min_duration_statement = -1;\n" + script),
	}
}

// sqlSecret returns s as an SQL string literal. s is one of hanrel's own hex
// passwords; anything else is refused rather than quoted.
func sqlSecret(s string) (string, error) {
	if s == "" || strings.Trim(s, "0123456789abcdef") != "" {
		return "", errors.New("the stored database password is not in hanrel's format")
	}
	return "'" + s + "'", nil
}

// setupPostgres makes the app's role and database, or repairs them. The role
// owns its database and nothing else, and only it may connect there. The
// superuser loses its password, so it can log in only from inside the
// container. What a restore left behind goes: app exists before and after its
// swap commits, so app_old and app_restore are never the only copy.
func (m *Manager) setupPostgres(ctx context.Context, db store.Database, password string) error {
	pw, err := sqlSecret(password)
	if err != nil {
		return err
	}
	return m.Runner.Exec(ctx, Container(db.ID), psql(`SELECT 'CREATE ROLE app' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'app') \gexec
ALTER ROLE app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD `+pw+`;
SELECT 'CREATE DATABASE app OWNER app' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'app') \gexec
ALTER DATABASE app WITH ALLOW_CONNECTIONS true;
DROP DATABASE IF EXISTS app_old WITH (FORCE);
DROP DATABASE IF EXISTS app_restore WITH (FORCE);
REVOKE ALL ON DATABASE app, postgres, template1 FROM PUBLIC;
ALTER ROLE postgres PASSWORD NULL;
`))
}
