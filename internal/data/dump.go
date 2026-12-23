package data

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// dumpCommand writes a dump of db to stdout, in a format the stock tools read:
// pg_restore's custom format, or a Redis RDB file. Previews' databases on the
// same Postgres server are not in it.
func dumpCommand(db store.Database, password string) runtime.ExecSpec {
	if db.Engine == store.Redis {
		return runtime.ExecSpec{Cmd: []string{"sh", "-c", redisDump}, Env: []string{"REDISCLI_AUTH=" + password}}
	}
	// As the superuser, so row level security the app forces on itself does
	// not cut rows out of the dump.
	return runtime.ExecSpec{Cmd: []string{"pg_dump", "-w", "-U", deploy.PostgresAdmin, "-d", deploy.PostgresApp, "-Fc", "--no-owner", "--no-acl"}}
}

// redisDump streams a snapshot. Diskless sync, the default, would end it with
// the replication protocol's 40 byte end marker, which redis-cli leaves on
// stdout and Redis 8 then refuses to load; it would also wait 5 s for more
// replicas. It is constant text.
const redisDump = `redis-cli -e CONFIG SET repl-diskless-sync no >/dev/null && exec redis-cli -e --rdb -`

// loadPostgres restores a dump into a new database beside the current one, in
// one transaction, and only then swaps their names, in another. Until that
// one commits the current data is untouched.
func (m *Manager) loadPostgres(ctx context.Context, db store.Database, dump io.Reader) error {
	name := Container(db.ID)
	err := m.Runner.Exec(ctx, name, psql(`DROP DATABASE IF EXISTS app_restore WITH (FORCE);
CREATE DATABASE app_restore OWNER app;
REVOKE ALL ON DATABASE app_restore FROM PUBLIC;
`))
	if err == nil {
		// As the app's role, never the superuser: a dump runs the app's own
		// functions while it loads.
		err = m.Runner.Exec(ctx, name, runtime.ExecSpec{
			Cmd:   []string{"pg_restore", "-w", "-U", deploy.PostgresApp, "-d", "app_restore", "--no-owner", "--no-acl", "--exit-on-error", "--single-transaction"},
			Stdin: dump,
		})
	}
	if err == nil {
		// A rename needs the database without connections, so new ones are
		// refused until the swap is done.
		err = m.Runner.Exec(ctx, name, psql(`ALTER DATABASE app WITH ALLOW_CONNECTIONS false;
SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'app';
BEGIN;
ALTER DATABASE app RENAME TO app_old;
ALTER DATABASE app_restore RENAME TO app;
COMMIT;
`))
	}
	// Either way: let connections in again and drop whichever database is not
	// in use. The swap may have committed even if its answer was lost.
	raw, oerr := secrets.Open(m.Key, db.Password)
	if oerr != nil {
		return oerr
	}
	if serr := m.setupPostgres(ctx, db, string(raw)); serr != nil {
		return errors.Join(err, fmt.Errorf("set up after the restore: %w", serr))
	}
	if err != nil {
		return errUnchanged{errors.New(redact(err.Error(), string(raw)))}
	}
	return nil
}

// redisLoad fills an empty /data from an RDB file on stdin, the way a server
// with an append only file needs it: such a server ignores an RDB file, so
// one without loads it and then turns the append only file on. It listens on
// a socket only and is constant text.
const redisLoad = `set -e
umask 077
cat > /data/dump.rdb
redis-server --dir /data --port 0 --unixsocket /tmp/load.sock --appendonly no --save '' > /tmp/load.log 2>&1 &
pid=$!
r() { redis-cli -e -s /tmp/load.sock "$@"; }
alive() { kill -0 $pid 2>/dev/null || { tail -n 5 /tmp/load.log >&2; exit 1; }; }
until r PING >/dev/null 2>&1; do alive; sleep 0.1; done
r CONFIG SET appendonly yes >/dev/null
while :; do
  alive
  info=$(r INFO persistence | tr -d '\r')
  case "$info" in *aof_rewrite_in_progress:0*) case "$info" in *aof_rewrite_scheduled:0*) break ;; esac ;; esac
  sleep 0.1
done
case "$info" in *aof_last_bgrewrite_status:ok*) ;; *) tail -n 5 /tmp/load.log >&2; exit 1 ;; esac
r SHUTDOWN NOSAVE >/dev/null 2>&1 || true
wait $pid
rm /data/dump.rdb
ls /data/appendonlydir >/dev/null`

func loaderContainer(databaseID string) string { return Container(databaseID) + "-load" }

// spareVolume is the volume db's data is not in. A database alternates between
// two names, so a volume a crash left behind is always found again.
func spareVolume(db store.Database) string {
	first := Container(db.ID)
	if db.Volume == first {
		return first + "-b"
	}
	return first
}

// clearSpare removes what a restore left behind.
func (m *Manager) clearSpare(ctx context.Context, db store.Database) error {
	if err := m.Runner.Stop(ctx, loaderContainer(db.ID)); err != nil {
		return err
	}
	return m.Runner.RemoveVolume(ctx, spareVolume(db))
}

// loadRedis loads an RDB file into a new volume, in a container without a
// network, and only then moves the database to that volume. If the server does
// not come up on it, the database goes back to its old volume.
func (m *Manager) loadRedis(ctx context.Context, db store.Database, dump io.Reader) error {
	if err := m.clearSpare(ctx, db); err != nil {
		return errUnchanged{err}
	}
	old, next := db.Volume, spareVolume(db)
	db.Volume = next
	spec, err := containerSpec(db, "", "")
	if err != nil {
		return errUnchanged{err}
	}
	spec.Name, spec.Alias, spec.Env, spec.StopGrace = loaderContainer(db.ID), "", nil, 0
	spec.Entrypoint = []string{"sleep", "86400"}
	err = m.Runner.StartDatabase(ctx, spec)
	if err == nil {
		err = m.Runner.Exec(ctx, spec.Name, runtime.ExecSpec{Cmd: []string{"sh", "-c", redisLoad}, Stdin: dump})
	}
	if serr := m.Runner.Stop(context.WithoutCancel(ctx), spec.Name); err == nil {
		err = serr // it still has the volume
	}
	if err == nil {
		err = m.Store.SetDatabaseVolume(db.ID, next)
	}
	if err != nil {
		db.Volume = old
		return errUnchanged{errors.Join(err, m.clearSpare(context.WithoutCancel(ctx), db))}
	}
	if err := m.start(ctx, db); err != nil {
		if ctx.Err() != nil {
			return err // the row names the loaded volume, and so does the next start
		}
		db.Volume = old
		if berr := errors.Join(m.Store.SetDatabaseVolume(db.ID, old), m.start(ctx, db)); berr != nil {
			return errors.Join(err, fmt.Errorf("go back to the old data: %w", berr))
		}
		return errUnchanged{errors.Join(err, m.clearSpare(ctx, db))}
	}
	if err := m.clearSpare(ctx, db); err != nil {
		slog.Warn("remove the volume a restore replaced", "database", db.ID, "err", err) // the next start tries again
	}
	return nil
}
