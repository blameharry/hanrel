package data

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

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
	return runtime.ExecSpec{Cmd: []string{"pg_dump", "-w", "-U", deploy.PostgresAdmin, "-d", deploy.PostgresApp, "-Fc", "--no-owner", "--no-acl", "--lock-wait-timeout=60s"}}
}

// redisDump streams a snapshot. Diskless sync, the default, would end it with
// the replication protocol's 40 byte end marker, which redis-cli leaves on
// stdout and Redis 8 then refuses to load; it would also wait 5 s for more
// replicas. It is constant text.
const redisDump = `redis-cli -e CONFIG SET repl-diskless-sync no >/dev/null && exec redis-cli -e --rdb -`

// setting is one row of pg_db_role_setting for the app's database: what ALTER
// DATABASE app SET (Role "") or ALTER ROLE app IN DATABASE app SET gave it.
type setting struct {
	Role   string   `json:"role"`
	Config []string `json:"config"`
}

// settings reads them from the server's catalog, sealed: a setting can hold an
// app's secret. nil is none. They are not taken from a dump: its text is the
// app's, and never reaches psql, which runs a shell for whoever writes to it.
func (m *Manager) settings(ctx context.Context, db store.Database) ([]byte, error) {
	if db.Engine != store.Postgres {
		return nil, nil
	}
	var out bytes.Buffer
	q := psql(`\pset format unaligned
\pset tuples_only on
SELECT json_agg(json_build_object('role', coalesce(r.rolname, ''), 'config', s.setconfig))
FROM pg_db_role_setting s JOIN pg_database d ON d.oid = s.setdatabase LEFT JOIN pg_roles r ON r.oid = s.setrole
WHERE d.datname = 'app' AND (s.setrole = 0 OR r.rolname = 'app');
`)
	q.Stdout = &out
	if err := m.exec(ctx, Container(db.ID), q); err != nil {
		return nil, err
	}
	raw := bytes.TrimSpace(out.Bytes())
	if len(raw) == 0 {
		return nil, nil
	}
	var check []setting
	if err := json.Unmarshal(raw, &check); err != nil {
		return nil, errors.New("the server's answer is not the settings")
	}
	return secrets.Seal(m.Key, raw)
}

// settingsSQL gives database, one of hanrel's own names, the settings in raw.
// They go in as base64 of JSON, so nothing in them is ever read as SQL or as a
// psql command, and into the catalog as the values they are.
func settingsSQL(database string, raw []byte) string {
	return `INSERT INTO pg_db_role_setting (setdatabase, setrole, setconfig)
SELECT d.oid, CASE x.role WHEN '' THEN 0 ELSE r.oid END, ARRAY(SELECT json_array_elements_text(x.config))
FROM json_to_recordset(convert_from(decode('` + base64.StdEncoding.EncodeToString(raw) + `', 'base64'), 'UTF8')::json) AS x(role text, config json)
JOIN pg_database d ON d.datname = '` + database + `' LEFT JOIN pg_roles r ON r.rolname = x.role
WHERE x.role = '' OR (x.role = 'app' AND r.oid IS NOT NULL);
`
}

// keepSettings gives app_restore the settings app has now instead, if it has
// any.
const keepSettings = `DELETE FROM pg_db_role_setting WHERE setdatabase = (SELECT oid FROM pg_database WHERE datname = 'app_restore')
  AND EXISTS (SELECT FROM pg_db_role_setting WHERE setdatabase = (SELECT oid FROM pg_database WHERE datname = 'app'));
INSERT INTO pg_db_role_setting (setdatabase, setrole, setconfig)
  SELECT (SELECT oid FROM pg_database WHERE datname = 'app_restore'), setrole, setconfig
  FROM pg_db_role_setting WHERE setdatabase = (SELECT oid FROM pg_database WHERE datname = 'app');
`

// loadDump loads a dump into an empty database, all of it or nothing, and then
// the backup's settings. pg_restore sends the dump to the server itself, as
// the database's owner and never the superuser: a dump runs the app's own
// functions while it loads. role and database are hanrel's own names.
func (m *Manager) loadDump(ctx context.Context, container, role, database string, b store.Backup, dump io.Reader) error {
	if err := m.exec(ctx, container, runtime.ExecSpec{
		Cmd:   []string{"pg_restore", "-w", "-U", role, "-d", database, "--no-owner", "--no-acl", "--exit-on-error", "--single-transaction"},
		Stdin: dump,
	}); err != nil {
		return err
	}
	if len(b.Settings) == 0 {
		return nil
	}
	raw, err := secrets.Open(m.Key, b.Settings)
	if err != nil {
		return fmt.Errorf("the backup's settings: %w", err)
	}
	return m.exec(ctx, container, psql(settingsSQL(database, raw)))
}

// loadPostgres restores a dump into a new database beside the current one, and
// only then swaps their names, in one transaction. Until that commits the
// current data is untouched.
func (m *Manager) loadPostgres(ctx context.Context, r store.Restore, db store.Database, b store.Backup, dump io.Reader) error {
	name := Container(db.ID)
	wctx, p, stop := m.watch(ctx, restoreTimeout)
	defer stop()
	err := m.exec(wctx, name, psql(`DROP DATABASE IF EXISTS app_old WITH (FORCE);
DROP DATABASE IF EXISTS app_restore WITH (FORCE);
CREATE DATABASE app_restore OWNER app;
REVOKE ALL ON DATABASE app_restore FROM PUBLIC;
`))
	if err == nil {
		err = m.loadDump(wctx, name, deploy.PostgresApp, "app_restore", b, restoreInput{dump, p})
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
	swapped, serr := m.settleSwap(ctx, r, db)
	switch {
	case serr != nil:
		return errors.Join(err, fmt.Errorf("after the restore: %w", serr))
	case !swapped && err == nil:
		return errUnchanged{errors.New("the restored data did not take the old data's place")}
	case !swapped:
		return errUnchanged{err}
	}
	return nil
}

// settleSwap finds out whether r's swap is in place, records it at once if so,
// and only then drops app_old: that database is the only proof of the swap, and
// dropping a large one takes a while. It lets connections in again either way.
// Redis has no swap; its switch is one with the volume in the row.
func (m *Manager) settleSwap(ctx context.Context, r store.Restore, db store.Database) (swapped bool, err error) {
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
	if swapped = strings.Contains(out.String(), "swapped"); swapped && r.Status != store.RestoreSwitched {
		if err := m.Store.SwitchRestore(r, db.Volume); err != nil {
			return true, err
		}
	}
	err = m.exec(ctx, name, psql(`ALTER DATABASE app WITH ALLOW_CONNECTIONS true;
DROP DATABASE IF EXISTS app_restore WITH (FORCE);
DROP DATABASE IF EXISTS app_old WITH (FORCE);
`))
	if swapped && err != nil && ctx.Err() == nil {
		slog.Warn("drop the data a restore replaced; the next restore tries again", "database", db.ID, "err", err)
		err = nil
	}
	return swapped, err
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
// not come up on it, the database goes back. The volume it leaves is set aside
// and marked as replaced; the one of the restore before is removed then, so one
// full copy of older data stays at most.
func (m *Manager) loadRedis(ctx context.Context, r store.Restore, db store.Database, dump io.Reader) error {
	old := db.Volume
	db.Volume = newVolume(db.ID)
	spec, err := containerSpec(db, "", "")
	if err != nil {
		return errUnchanged{err}
	}
	spec.Name, spec.Alias, spec.Env, spec.StopGrace, spec.NewVolume = loaderContainer(db.ID), "", nil, 0, true
	spec.Entrypoint = []string{"sleep", "86400"}
	spec.Project = m.projectName(db.ProjectID)
	wctx, p, stop := m.watch(ctx, restoreTimeout)
	defer stop()
	if err = m.Runner.Stop(ctx, spec.Name); err == nil { // of a restore a crash cut off
		err = m.Runner.StartDatabase(wctx, spec)
	}
	if err == nil {
		err = m.exec(wctx, spec.Name, runtime.ExecSpec{Cmd: []string{"sh", "-c", redisLoad}, Stdin: restoreInput{dump, p}})
		if x := (*EngineError)(nil); errors.As(err, &x) && x.Exit == 4 {
			err = errors.New("Redis refused the backup file") //nolint:staticcheck // ST1005: a name
		}
	}
	if err == nil {
		// Marked before the row names it: the server that filled it answered, and
		// from the switch on this volume is the database, whatever the row says.
		err = m.exec(wctx, spec.Name, runtime.ExecSpec{Cmd: []string{"touch", spec.Volume.Path + "/" + runtime.InitializedMark}})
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
	r.OldVolume = old
	db.Initialized = true
	if err := m.start(ctx, db); err != nil {
		if ctx.Err() != nil {
			return err // the row names the loaded volume; resume takes it from there
		}
		return m.goBack(ctx, r, db, err)
	}
	m.setAside(ctx, old, db, true)
	return nil
}

// goBack returns a Redis that does not start on its restored data to the volume
// it had. The row and the end of the restore change together, before anything is
// started, so a restart in between finds the two agreeing. The volume it leaves
// is set aside.
func (m *Manager) goBack(ctx context.Context, r store.Restore, db store.Database, why error) error {
	why = fmt.Errorf("the database did not start on the restored data: %w", why)
	if err := m.Store.UndoSwitch(r, why.Error()); err != nil {
		return errors.Join(why, err)
	}
	if err := m.Runner.Stop(ctx, Container(db.ID)); err != nil {
		return errors.Join(why, err)
	}
	unused := db.Volume
	db.Volume = r.OldVolume
	if err := m.start(ctx, db); err != nil {
		return errors.Join(why, fmt.Errorf("go back to the old data: %w", err))
	}
	m.setAside(ctx, unused, db, false)
	return errUnchanged{why}
}

// setAside marks volume, which a restore moved db away from, as replaced. With
// sweep, right after a restore that worked, it removes those that earlier ones
// left; never when a restart settles an old one, whose row may be out of date.
// What fails is only a leftover, which the next restore, or the deletion of the
// database, removes.
func (m *Manager) setAside(ctx context.Context, volume string, db store.Database, sweep bool) {
	if volume == "" || volume == db.Volume {
		return
	}
	err := m.eachVolume(ctx, db.ID, func(name string, state runtime.VolumeState) error {
		switch {
		case name == db.Volume || state == runtime.VolumeMissing:
			return nil
		case name == volume:
			return m.Runner.RetireVolume(ctx, name)
		case sweep && state == runtime.VolumeReplaced:
			return m.Runner.RemoveVolume(ctx, name)
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		slog.Warn("set aside a volume", "database", db.ID, "volume", volume, "err", err)
	}
}
