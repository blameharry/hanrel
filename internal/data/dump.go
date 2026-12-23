package data

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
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
	return runtime.ExecSpec{Cmd: []string{"pg_dump", "-w", "-U", deploy.PostgresAdmin, "-d", deploy.PostgresApp, "-Fc", "--no-owner", "--no-acl", "--lock-wait-timeout=60s"}}
}

// redisDump streams a snapshot. Diskless sync, the default, would end it with
// the replication protocol's 40 byte end marker, which redis-cli leaves on
// stdout and Redis 8 then refuses to load; it would also wait 5 s for more
// replicas. It is constant text.
const redisDump = `redis-cli -e CONFIG SET repl-diskless-sync no >/dev/null && exec redis-cli -e --rdb -`

// restoreScript loads a dump from stdin into database $2 as its owner $1,
// never the superuser: a dump runs the app's own functions while it
// loads. psql, unlike pg_restore, can report an error by its code alone.
// A dump that is cut short fails pg_restore, and so the script, even though
// psql has committed what came before: that database is then dropped.
const restoreScript = `set -o pipefail
pg_restore --no-owner --no-acl -f - | psql -X -q -w -v ON_ERROR_STOP=1 -v VERBOSITY=sqlstate -U "$1" -d "$2" --single-transaction -f - >/dev/null`

// settingsScript applies the settings ALTER DATABASE gave the dumped database
// (timezone, search_path and the like) to database $2, as its owner $1. One
// that role may not set is left out.
const settingsScript = `{ pg_restore -C -s -f - 2>/dev/null; cat >/dev/null; } | grep '^ALTER DATABASE app SET ' | sed "s/^ALTER DATABASE app SET /ALTER DATABASE $2 SET /" | psql -X -q -w -U "$1" -d "$2" -f - >/dev/null 2>&1
exit 0`

// keepSettings gives app_restore the settings app has now, exactly, and leaves
// those of the dump if app has none.
const keepSettings = `DELETE FROM pg_db_role_setting WHERE setdatabase = (SELECT oid FROM pg_database WHERE datname = 'app_restore')
  AND EXISTS (SELECT FROM pg_db_role_setting WHERE setdatabase = (SELECT oid FROM pg_database WHERE datname = 'app'));
INSERT INTO pg_db_role_setting (setdatabase, setrole, setconfig)
  SELECT (SELECT oid FROM pg_database WHERE datname = 'app_restore'), setrole, setconfig
  FROM pg_db_role_setting WHERE setdatabase = (SELECT oid FROM pg_database WHERE datname = 'app');
`

// loadDump loads a dump and its database settings into an empty database, as
// its owner. role and database are hanrel's own names.
func (m *Manager) loadDump(ctx context.Context, container, role, database string, dump io.ReadSeeker) error {
	for _, script := range []string{restoreScript, settingsScript} {
		if _, err := dump.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := m.exec(ctx, container, runtime.ExecSpec{Cmd: []string{"sh", "-c", script, "sh", role, database}, Stdin: dump}); err != nil {
			return err
		}
	}
	return nil
}

// loadPostgres restores a dump into a new database beside the current one, and
// only then swaps their names, in one transaction. Until that commits the
// current data is untouched.
func (m *Manager) loadPostgres(ctx context.Context, r store.Restore, db store.Database, dump io.ReadSeeker) error {
	name := Container(db.ID)
	wctx, moved, stop := m.watch(ctx, dumpTimeout)
	defer stop()
	err := m.exec(wctx, name, psql(`DROP DATABASE IF EXISTS app_old WITH (FORCE);
DROP DATABASE IF EXISTS app_restore WITH (FORCE);
CREATE DATABASE app_restore OWNER app;
REVOKE ALL ON DATABASE app_restore FROM PUBLIC;
`))
	if err == nil {
		err = m.loadDump(wctx, name, deploy.PostgresApp, "app_restore", movingReadSeeker{dump, moved})
	}
	if err == nil {
		err = m.exec(wctx, name, psql(keepSettings))
	}
	if err == nil {
		// A rename needs the database without connections, so new ones are
		// refused until the swap is done.
		err = m.exec(wctx, name, psql(`ALTER DATABASE app WITH ALLOW_CONNECTIONS false;
SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'app';
BEGIN;
ALTER DATABASE app RENAME TO app_old;
ALTER DATABASE app_restore RENAME TO app;
COMMIT;
`))
	}
	err = cause(wctx, err)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Whatever the answer was, or if it was lost, the server knows.
	swapped, serr := m.settlePostgres(ctx, db)
	switch {
	case serr != nil:
		return errors.Join(err, fmt.Errorf("after the restore: %w", serr))
	case !swapped && err == nil:
		return errUnchanged{errors.New("the restored data did not take the old data's place")}
	case !swapped:
		return errUnchanged{err}
	}
	return m.Store.SwitchRestore(r, db.Volume)
}

// settlePostgres reports whether a restore's swap is in place, lets
// connections in again and drops whichever of the two databases is not in
// use: app_old exists only between a swap and this. It does nothing for Redis,
// whose switch is recorded with the volume.
func (m *Manager) settlePostgres(ctx context.Context, db store.Database) (swapped bool, err error) {
	if db.Engine != store.Postgres {
		return false, nil
	}
	name := Container(db.ID)
	var out strings.Builder
	q := psql(`\pset format unaligned
\pset tuples_only on
SELECT 'swapped' FROM pg_database WHERE datname = 'app_old';
`)
	q.Stdout = &out
	if err := m.exec(ctx, name, q); err != nil {
		return false, err
	}
	return strings.Contains(out.String(), "swapped"), m.exec(ctx, name, psql(`ALTER DATABASE app WITH ALLOW_CONNECTIONS true;
DROP DATABASE IF EXISTS app_restore WITH (FORCE);
DROP DATABASE IF EXISTS app_old WITH (FORCE);
`))
}

// redisLoad fills an empty /data from an RDB file on stdin, the way a server
// with an append only file needs it: such a server ignores an RDB file, so
// one without loads it and then turns the append only file on. It listens on
// a socket only, prints nothing and is constant text. Exit code 4: the server
// refused the file. 5: it could not write the append only file.
const redisLoad = `set -e
umask 077
cat > /data/dump.rdb
redis-server --dir /data --port 0 --unixsocket /tmp/load.sock --appendonly no --save '' > /dev/null 2>&1 &
pid=$!
r() { redis-cli -e -s /tmp/load.sock "$@"; }
until r PING >/dev/null 2>&1; do kill -0 $pid 2>/dev/null || exit 4; sleep 0.1; done
r CONFIG SET appendonly yes >/dev/null
while :; do
  kill -0 $pid 2>/dev/null || exit 5
  info=$(r INFO persistence | tr -d '\r')
  case "$info" in *aof_rewrite_in_progress:0*) case "$info" in *aof_rewrite_scheduled:0*) break ;; esac ;; esac
  sleep 0.1
done
case "$info" in *aof_last_bgrewrite_status:ok*) ;; *) exit 5 ;; esac
r SHUTDOWN NOSAVE >/dev/null 2>&1 || true
wait $pid
rm /data/dump.rdb
ls /data/appendonlydir >/dev/null`

func loaderContainer(databaseID string) string { return Container(databaseID) + "-load" }

// loadRedis loads an RDB file into a new volume, in a container without a
// network, and only then moves the database to that volume. If the server does
// not come up on it, the database goes back. The old volume is left aside: a
// volume that holds a database's data goes only when the database is deleted.
func (m *Manager) loadRedis(ctx context.Context, r store.Restore, db store.Database, dump io.Reader) error {
	old := db.Volume
	db.Volume = newVolume(db.ID)
	spec, err := containerSpec(db, "", "")
	if err != nil {
		return errUnchanged{err}
	}
	spec.Name, spec.Alias, spec.Env, spec.StopGrace, spec.NewVolume = loaderContainer(db.ID), "", nil, 0, true
	spec.Entrypoint = []string{"sleep", "86400"}
	wctx, moved, stop := m.watch(ctx, dumpTimeout)
	defer stop()
	if err = m.Runner.Stop(ctx, spec.Name); err == nil { // of a restore a crash cut off
		err = m.Runner.StartDatabase(wctx, spec)
	}
	if err == nil {
		err = m.exec(wctx, spec.Name, runtime.ExecSpec{Cmd: []string{"sh", "-c", redisLoad}, Stdin: movingReader{dump, moved}})
		if x := (*EngineError)(nil); errors.As(err, &x) && x.Exit == 4 {
			err = errors.New("Redis refused the backup file") //nolint:staticcheck // ST1005: a name
		}
	}
	err = cause(wctx, err)
	bg := context.WithoutCancel(ctx)
	if serr := m.Runner.Stop(bg, spec.Name); err == nil {
		err = serr // it still has the volume
	}
	if err == nil {
		err = m.Store.SwitchRestore(r, db.Volume)
	}
	if err != nil {
		// Made here a moment ago, never used by the database.
		return errUnchanged{errors.Join(err, m.Runner.RemoveVolume(bg, db.Volume))}
	}
	if err := m.start(ctx, db); err != nil {
		if ctx.Err() != nil {
			return err // the row names the loaded volume; resume takes it from there
		}
		db.Volume = old
		if berr := errors.Join(m.Store.SetDatabaseVolume(db.ID, old), m.start(ctx, db)); berr != nil {
			return errors.Join(err, fmt.Errorf("go back to the old data: %w", berr))
		}
		return errUnchanged{err}
	}
	return nil
}
