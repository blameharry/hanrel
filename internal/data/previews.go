package data

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// Previews never touch a server of production's. The previews of a project
// share one small Postgres, with a database and role for each; every preview has
// a Redis of its own. Both start on first need, sleep while nobody uses them and
// go with the last preview that has something on them.

// Limits, whatever production's databases have.
var (
	previewRedisLimits  = runtime.Limits{NanoCPUs: 5e8, MemoryBytes: 128 << 20, PIDs: 64}
	previewServerConfig = store.DatabaseConfig{CPUMillis: 1000, MemoryMB: 768, PIDs: 512}
)

const (
	previewConns       = 20  // per preview database
	serverConns        = 210 // ten previews, and hanrel
	previewCopyTimeout = time.Hour
)

// previewIDRe and previewDatabaseRe are IDs as the store makes them. The second
// names a role and a database in SQL, so anything else is refused, not quoted.
var (
	previewIDRe       = regexp.MustCompile(`^pv_[0-9a-f]{24}$`)
	previewDatabaseRe = regexp.MustCompile(`^pd_[0-9a-f]{24}$`)
)

// previewRedisScript is redisScript without anything on disk, and with every
// key up for eviction: a preview's Redis is a cache that can go at any time.
const previewRedisScript = `umask 077
printf 'requirepass %s\nmaxmemory %s\nmaxmemory-policy allkeys-lru\nappendonly no\nsave ""\ndir /tmp\n' "$REDIS_PASSWORD" "$REDIS_MAXMEMORY" > /tmp/redis.conf
exec redis-server /tmp/redis.conf`

// PreviewConn is the address of what a preview has for db, on its network,
// recording it if it is new; ReadyPreview makes it. db is production's, or has
// no ID if only the preview's branch declares it. Nothing is started, so a
// deploy can be prepared while a server is busy.
func (m *Manager) PreviewConn(db store.Database, pv store.Preview, network string) (deploy.Conn, error) {
	if !previewIDRe.MatchString(pv.ID) || pv.ProjectID != db.ProjectID {
		return deploy.Conn{}, errors.New("not a preview of the database's project")
	}
	version, err := store.DatabaseVersion(db.Engine, db.Version)
	if err != nil {
		return deploy.Conn{}, err
	}
	p := store.PreviewDatabase{PreviewID: pv.ID, Name: db.Name, Engine: db.Engine, Version: version, Network: network}
	if !pv.Fork && db.Engine == store.Postgres { // never for a fork; see copySource
		p.CopyFrom = db.ID
	}
	server, err := deploy.NewPassword(m.Key)
	if err == nil {
		p.Password, err = deploy.NewPassword(m.Key)
	}
	if err != nil {
		return deploy.Conn{}, err
	}
	p, old, err := m.Store.AddPreviewDatabase(pv.ProjectID, p, server)
	if err != nil {
		return deploy.Conn{}, err
	}
	if old != nil {
		m.background(func(ctx context.Context) {
			if err := m.dropPreview(ctx, *old); err != nil && ctx.Err() == nil {
				slog.Warn("remove a database a preview replaced; the next start of hanrel tries again", "preview", pv.ID, "err", err)
			}
		})
	}
	plain, err := secrets.Open(m.Key, p.Password)
	if err != nil {
		return deploy.Conn{}, fmt.Errorf("password: %w", err)
	}
	c := deploy.Conn{Engine: p.Engine, Host: p.Name, Port: 5432, User: p.ID, Password: string(plain), Database: p.ID}
	if p.Engine == store.Redis {
		c.Port, c.User, c.Database = 6379, "default", "0"
	}
	return c, nil
}

// ReadyPreview makes everything PreviewConn recorded for a preview run and
// answer on its network, whatever state it is in. has is whether there is
// anything. A database that is there keeps its data.
func (m *Manager) ReadyPreview(ctx context.Context, pv store.Preview) (has bool, err error) {
	all, err := m.current(pv.ID)
	if err != nil {
		return false, err
	}
	var servers []string
	for _, p := range all {
		if p.Engine == store.Redis {
			err = m.readyRedis(ctx, p.ID)
		} else if !slices.Contains(servers, p.ServerID) {
			servers = append(servers, p.ServerID)
			err = m.readyPostgres(ctx, p.ServerID, pv)
		}
		if err != nil {
			return true, fmt.Errorf("the preview's database %s: %w", p.Name, err)
		}
	}
	return len(all) > 0, nil
}

// current is what a preview has, without what a later push replaced.
func (m *Manager) current(previewID string) ([]store.PreviewDatabase, error) {
	all, err := m.Store.PreviewDatabases(previewID)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(p store.PreviewDatabase) bool { return p.Replaced }), nil
}

// readyRedis makes a preview's own Redis run and answer. It has no volume and
// is hardened like every database.
func (m *Manager) readyRedis(ctx context.Context, id string) error {
	unlock, err := m.lockCtx(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	p, err := m.Store.GetPreviewDatabase(id)
	if err != nil {
		return err
	}
	raw, err := secrets.Open(m.Key, p.Password)
	if err != nil {
		return fmt.Errorf("password: %w", err)
	}
	password := string(raw)
	db := store.Database{ID: p.ID, Name: p.Name, Engine: p.Engine, Version: p.Version}
	spec, err := containerSpec(db, p.Network, password)
	if err != nil {
		return err
	}
	spec.Limits, spec.Scratch, spec.Volume, spec.StopGrace = previewRedisLimits, spec.Volume.Path, runtime.Volume{}, 0
	spec.Entrypoint = []string{"sh", "-c", previewRedisScript}
	spec.Env = []string{"REDIS_PASSWORD=" + password, "REDIS_MAXMEMORY=" + strconv.FormatInt(previewRedisLimits.MemoryBytes*3/4, 10)}
	if !p.Ready { // to be made again: an empty one
		if err := m.Runner.Stop(ctx, spec.Name); err != nil {
			return err
		}
	}
	err = m.startPreview(ctx, db, spec, password)
	if err == nil && !p.Ready {
		err = m.Store.SetPreviewDatabaseReady(p, true)
	}
	return err
}

// startPreview starts a container for previews and waits until it answers.
func (m *Manager) startPreview(ctx context.Context, db store.Database, spec runtime.DatabaseSpec, password string) error {
	err := m.Runner.EnsureNetwork(ctx, spec.Network)
	if err == nil && m.Egress != nil {
		err = m.Egress(ctx)
	}
	if err == nil {
		err = m.Runner.StartDatabase(ctx, spec)
	}
	if err == nil {
		err = m.waitReady(ctx, db, password)
	}
	return redacted(err, password)
}

// serverNetwork is a network of the preview server's own: it is on the network
// of each awake preview besides, and on none of production's.
func serverNetwork(serverID string) string { return "hanrel-" + serverID }

// readyPostgres makes a project's preview server run, and on it every database
// of pv, and puts it on pv's network. A copy of production's data can take an
// hour, so it runs without the server's lock: the other previews go on waking
// and closing. The preview's own lock keeps a second deploy of it waiting.
func (m *Manager) readyPostgres(ctx context.Context, serverID string, pv store.Preview) error {
	unlock, err := m.lockCtx(ctx, pv.ID)
	if err != nil {
		return err
	}
	defer unlock()
	empty, err := m.makePreviews(ctx, serverID, pv, true)
	if err != nil || len(empty) == 0 {
		return err
	}
	for _, p := range empty {
		if err := m.copyBackup(ctx, pv, p); err != nil {
			if ps, serr := m.Store.GetPreviewServer(serverID); serr == nil && ps.Error != "" {
				err = errors.New(ps.Error) // it was stopped under the copy
			}
			return fmt.Errorf("copy production's data: %w", err)
		}
	}
	server, err := m.lockCtx(ctx, serverID)
	if err != nil {
		return err
	}
	defer server()
	for _, p := range empty {
		// An owner may have turned the copy off while it ran.
		if _, on, err := m.copySource(pv, p); err != nil {
			return err
		} else if !on {
			if err := m.makePreview(ctx, p); err != nil {
				return err
			}
		}
		if err := m.Store.SetPreviewDatabaseReady(p, true); err != nil {
			return err
		}
	}
	return m.connectServer(ctx, serverID, pv.ID)
}

// wakePostgres is readyPostgres for a preview that wakes: it never copies, since
// a visitor is waiting. A database that has to be filled first waits for the
// next push.
func (m *Manager) wakePostgres(ctx context.Context, serverID string, pv store.Preview) error {
	_, err := m.makePreviews(ctx, serverID, pv, false)
	return err
}

// makePreviews makes a project's preview server run, and the databases of pv
// that are not there yet. With fill, those that production's data goes into are
// returned, empty and not ready; without, they are left alone and an error. If
// there are none, the server is on pv's network after it.
func (m *Manager) makePreviews(ctx context.Context, serverID string, pv store.Preview, fill bool) (empty []store.PreviewDatabase, err error) {
	unlock, err := m.lockCtx(ctx, serverID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// Only here, not in startServer: closing a preview starts the server too, and
	// that is what frees the space.
	if why := m.lowDisk(true); why != "" {
		if _, running, err := m.Runner.Inspect(ctx, Container(serverID)); err != nil || !running {
			return nil, errors.Join(errors.New(why), err)
		}
	}
	if err := m.startServer(ctx, serverID); err != nil {
		return nil, err
	}
	if err := m.checkDisk(ctx, serverID); err != nil {
		return nil, err
	}
	m.touchServer(serverID)
	all, err := m.current(pv.ID)
	if err != nil {
		return nil, err
	}
	var unfilled error
	for _, p := range all {
		if p.ServerID != serverID || p.Ready {
			continue
		}
		_, copies, err := m.copySource(pv, p)
		if err != nil {
			return nil, err
		}
		if copies && !fill {
			unfilled = fmt.Errorf("database %s is not filled yet; push again to do that", p.Name)
			continue
		}
		if err := m.makePreview(ctx, p); err != nil {
			return nil, err
		}
		if copies {
			empty = append(empty, p)
		} else if err := m.Store.SetPreviewDatabaseReady(p, true); err != nil {
			return nil, err
		}
	}
	if len(empty) > 0 {
		return empty, nil
	}
	return nil, errors.Join(unfilled, m.connectServer(ctx, serverID, pv.ID))
}

// copySource is the production database whose data p is to start with. on is
// false if there is none, or its owner has not turned previewCopy on: that is
// read each time, so turning it off holds for a preview that starts over too.
func (m *Manager) copySource(pv store.Preview, p store.PreviewDatabase) (db store.Database, on bool, err error) {
	if pv.Fork || p.CopyFrom == "" {
		return db, false, nil
	}
	db, err = m.Store.GetDatabase(pv.ProjectID, p.CopyFrom)
	if errors.Is(err, store.ErrNotFound) {
		return db, false, nil
	}
	return db, err == nil && db.Config.PreviewCopy, err
}

// connectServer puts a running preview server on the network of every active
// preview that has a database on it: starting it can mean a new container,
// which is on none, while others are awake. Only previewID's has to work. The
// caller holds the server's lock.
func (m *Manager) connectServer(ctx context.Context, serverID, previewID string) error {
	on, err := m.Store.ServerDatabases(serverID)
	if err != nil {
		return err
	}
	names, networks := map[string][]string{}, map[string]string{}
	for _, p := range on {
		if !p.Replaced {
			names[p.PreviewID], networks[p.PreviewID] = append(names[p.PreviewID], p.Name), p.Network
		}
	}
	for id, network := range networks {
		pv, err := m.Store.PreviewByID(id)
		if err == nil && pv.State == "active" {
			if err = m.Runner.EnsureNetwork(ctx, network); err == nil {
				err = m.Runner.ConnectNetwork(ctx, Container(serverID), network, names[id]...)
			}
		}
		if err != nil && id == previewID {
			return err
		}
		if err != nil {
			slog.Warn("connect the preview server", "preview", id, "err", err)
		}
	}
	return nil
}

// startServer starts a preview server if it is not running. One that never came
// up, or whose volume is gone, starts from nothing, and so do the databases on
// it: they hold only what previews put there. The caller holds its lock.
func (m *Manager) startServer(ctx context.Context, id string) error {
	ps, err := m.Store.GetPreviewServer(id)
	if err != nil {
		return err
	}
	raw, err := secrets.Open(m.Key, ps.Password)
	if err != nil {
		return fmt.Errorf("password: %w", err)
	}
	password := string(raw)
	db := store.Database{ID: ps.ID, Name: "postgres", Engine: store.Postgres, Version: ps.Version, Config: previewServerConfig, Volume: Container(ps.ID)}
	spec, err := containerSpec(db, serverNetwork(ps.ID), password)
	if err != nil {
		return err
	}
	spec.StopGrace, spec.Project = 10*time.Second, m.projectName(ps.ProjectID)
	// The limits a preview's role cannot lift: connections, and temporary files,
	// which could otherwise fill the box's disk.
	spec.Cmd = append(spec.Cmd, "-c", "max_connections="+strconv.Itoa(serverConns), "-c", "temp_file_limit=2GB",
		// A connection has its slot before it says who it is.
		"-c", "authentication_timeout=10s",
		// A preview chooses what its errors say.
		"-c", "log_min_messages=fatal")
	spec.Sysctls = map[string]string{"net.ipv4.ip_forward": "0"} // it is on several previews' networks
	m.setIdle(ps.ID, false)
	mark := runtime.ExecSpec{Cmd: []string{"touch", spec.Volume.Path + "/" + runtime.InitializedMark}}
	if !ps.Ready {
		// The volume knows better than the row, which can be older than it.
		state, err := m.Runner.InspectVolume(ctx, spec.Volume.Name)
		if err != nil {
			return err
		}
		if state == runtime.VolumeInitialized {
			if err := m.Store.SetPreviewServerReady(ps.ID, true); err != nil {
				return err
			}
			ps.Ready = true
		}
	}
	if ps.Ready {
		err := m.startPreview(ctx, db, spec, password)
		if err == nil {
			err = m.exec(ctx, spec.Name, mark)
		}
		if !errors.Is(err, runtime.ErrVolumeMissing) {
			return err
		}
	}
	if err := m.Store.SetPreviewServerReady(ps.ID, false); err != nil {
		return err
	}
	if err := m.wipeServer(ctx, ps.ID); err != nil {
		return err
	}
	spec.NewVolume = true
	if err := m.startPreview(ctx, db, spec, password); err != nil {
		return err
	}
	// Nobody may use the databases that come with the server, and its superuser
	// has no password: it logs in from inside the container only.
	if err := m.exec(ctx, spec.Name, psql("REVOKE ALL ON DATABASE postgres, template1 FROM PUBLIC;\nALTER ROLE postgres PASSWORD NULL;\n")); err != nil {
		return fmt.Errorf("set up: %w", err)
	}
	if err := m.exec(ctx, spec.Name, mark); err != nil {
		return fmt.Errorf("mark the volume: %w", err)
	}
	return m.Store.SetPreviewServerReady(ps.ID, true)
}

func (m *Manager) wipeServer(ctx context.Context, id string) error {
	if err := m.Runner.Stop(ctx, Container(id)); err != nil {
		return err
	}
	return m.Runner.RemoveVolume(ctx, Container(id))
}

// shutOut ends everything the role and the database id could still do, and
// drops the database. The owner of a database can mark it as a template, which
// no DROP removes, so the role loses its login and sessions first.
func shutOut(id string) string {
	return `DO $$ BEGIN
  IF EXISTS (SELECT FROM pg_roles WHERE rolname = '` + id + `') THEN ALTER ROLE ` + id + ` NOLOGIN; END IF;
END $$;
SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE usename = '` + id + `' OR datname = '` + id + `';
DO $$ BEGIN
  IF EXISTS (SELECT FROM pg_database WHERE datname = '` + id + `') THEN ALTER DATABASE ` + id + ` WITH ALLOW_CONNECTIONS false IS_TEMPLATE false; END IF;
END $$;
DROP DATABASE IF EXISTS ` + id + ` WITH (FORCE);
`
}

// dropRoles drops the roles of databases that are gone, with what was granted
// to them on others. A grant or an object inside another preview's database
// holds one back: hanrel does not go in there as the superuser, where that
// preview's settings would apply. Without a login the role is harmless, and
// goes when that database has gone.
const dropRoles = `DO $$ DECLARE r name; BEGIN
  FOR r IN SELECT rolname FROM pg_roles WHERE rolname LIKE 'pd\_%' AND NOT rolcanlogin LOOP
    BEGIN
      EXECUTE format('DROP OWNED BY %I', r);
      EXECUTE format('DROP ROLE %I', r);
    EXCEPTION WHEN dependent_objects_still_exist THEN NULL;
    END;
  END LOOP;
END $$;
`

// admin runs a script on a preview server as its superuser. A preview can use
// up all connections for a while, so one that is not let in tries again. The
// script must be safe to repeat.
func (m *Manager) admin(ctx context.Context, serverID, script string) error {
	for try := 0; ; try++ {
		err := m.exec(ctx, Container(serverID), psql(script))
		x := (*EngineError)(nil)
		if !errors.As(err, &x) || x.Exit != 2 || try == 10 { // 2: no connection
			return err
		}
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return err
		}
	}
}

// makePreview makes a preview's database and role, empty. It starts from nothing
// each time, so one cut off halfway through a copy is never taken for whole.
// Nobody can connect to the database before it is closed to the other roles.
func (m *Manager) makePreview(ctx context.Context, p store.PreviewDatabase) error {
	if !previewDatabaseRe.MatchString(p.ID) {
		return errors.New("not a preview database's ID")
	}
	raw, err := secrets.Open(m.Key, p.Password)
	if err != nil {
		return fmt.Errorf("password: %w", err)
	}
	pw, err := sqlSecret(string(raw))
	if err != nil {
		return err
	}
	id := p.ID
	if err := m.admin(ctx, p.ServerID, shutOut(id)+dropRoles+`DO $$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '`+id+`') THEN CREATE ROLE `+id+`; END IF;
END $$;
ALTER ROLE `+id+` RESET ALL;
ALTER ROLE `+id+` LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT `+strconv.Itoa(previewConns)+` PASSWORD `+pw+`;
CREATE DATABASE `+id+` OWNER `+id+` ALLOW_CONNECTIONS false;
REVOKE ALL ON DATABASE `+id+` FROM PUBLIC;
ALTER DATABASE `+id+` WITH ALLOW_CONNECTIONS true;
`); err != nil {
		return fmt.Errorf("create it: %w", err)
	}
	return nil
}

// copyBackup fills a preview's database from the newest nightly or manual
// backup of production's. Production itself is not read, so a preview puts no
// load and no lock on it.
func (m *Manager) copyBackup(ctx context.Context, pv store.Preview, p store.PreviewDatabase) error {
	src, on, err := m.copySource(pv, p)
	if err != nil || !on {
		return err // turned off a moment ago: it stays empty
	}
	all, err := m.Store.ListBackups(pv.ProjectID, src.ID)
	if err != nil {
		return err
	}
	// Not one a restore took of the data it replaced.
	i := slices.IndexFunc(all, func(b store.Backup) bool { return b.Status == store.BackupDone && b.Kind != store.BackupRestore })
	if i < 0 {
		return errors.New("the database has no backup yet; take one with hanrel db backup")
	}
	b := all[i]
	f, done, err := m.open(ctx, b)
	if err != nil {
		return err
	}
	defer done()
	if err := m.room(4 * b.Size); err != nil {
		return err
	}
	ctx, progress, stop := m.watch(ctx, previewCopyTimeout)
	defer stop()
	return cause(ctx, m.loadDump(ctx, Container(p.ServerID), p.ID, p.ID, b, restoreInput{f, progress}))
}

// ResetPreview has everything of a preview made again by the next ReadyPreview:
// a seed command failed halfway through it.
func (m *Manager) ResetPreview(previewID string) error {
	all, err := m.current(previewID)
	errs := []error{err}
	for _, p := range all {
		errs = append(errs, m.Store.SetPreviewDatabaseReady(p, false))
	}
	return errors.Join(errs...)
}

// DetachPreview frees a stopped preview's network: its Redis goes, with what it
// held, and the project's preview server leaves the network and keeps its data.
func (m *Manager) DetachPreview(ctx context.Context, previewID string) error {
	all, err := m.Store.PreviewDatabases(previewID)
	errs := []error{err}
	for _, p := range all {
		errs = append(errs, m.detach(ctx, p))
	}
	return errors.Join(errs...)
}

func (m *Manager) detach(ctx context.Context, p store.PreviewDatabase) error {
	id := p.ID
	if p.Engine == store.Postgres {
		id = p.ServerID
	}
	unlock, err := m.lockCtx(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	if p.Engine == store.Redis {
		return m.Runner.Stop(ctx, Container(p.ID))
	}
	return m.Runner.DisconnectNetwork(ctx, Container(p.ServerID), p.Network)
}

// DropPreview removes everything a preview has, and the project's preview
// server with the last one on it. What fails stays on record for the next
// call, or the next start of hanrel.
func (m *Manager) DropPreview(ctx context.Context, previewID string) error {
	m.setDropping(previewID, true)
	all, err := m.Store.PreviewDatabases(previewID)
	errs := []error{err}
	for _, p := range all {
		if err := m.dropPreview(ctx, p); err != nil {
			errs = append(errs, fmt.Errorf("remove the preview's database %s: %w", p.Name, err))
		}
	}
	err = errors.Join(errs...)
	if err == nil {
		m.setDropping(previewID, false)
	}
	return err
}

func (m *Manager) setDropping(id string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.drops == nil {
		m.drops = map[string]bool{}
	}
	if on {
		m.drops[id] = true
	} else {
		delete(m.drops, id)
	}
}

// holdsOthers asks a preview server itself whether it has a database that no
// row in on is for: one made after the hanrel.db in use was copied. Then its
// volume is not for hanrel to remove.
func (m *Manager) holdsOthers(ctx context.Context, serverID string, on []store.PreviewDatabase) (bool, error) {
	if err := m.startServer(ctx, serverID); err != nil {
		return false, fmt.Errorf("look what is on the preview server: %w", err)
	}
	var out strings.Builder
	q := psql(`SELECT datname FROM pg_database WHERE datname LIKE 'pd\_%';`)
	q.Stdout = &out
	if err := m.exec(ctx, Container(serverID), q); err != nil {
		return false, fmt.Errorf("look what is on the preview server: %w", err)
	}
	for _, name := range strings.Fields(out.String()) {
		if previewDatabaseRe.MatchString(name) && !slices.ContainsFunc(on, func(x store.PreviewDatabase) bool { return x.ID == name }) { // the rest is psql's table
			slog.Warn("a preview server has a database hanrel.db does not know, so it is kept", "server", serverID, "database", name)
			return true, nil
		}
	}
	return false, nil
}

// dropping reports whether pv is closed and this process was asked to drop its
// databases. That a row says closed is not enough to remove what other previews
// use too: in a hanrel.db that was put back, it can be open again since.
func (m *Manager) dropping(pv store.Preview) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return pv.State == "closed" && m.drops[pv.ID]
}

func (m *Manager) dropPreview(ctx context.Context, p store.PreviewDatabase) error {
	if p.Engine == store.Redis {
		unlock, err := m.lockCtx(ctx, p.ID)
		if err != nil {
			return err
		}
		defer unlock()
		if err := m.Runner.Stop(ctx, Container(p.ID)); err != nil {
			return err
		}
		return m.Store.DeletePreviewDatabase(p.ID)
	}
	unlock, err := m.lockCtx(ctx, p.ServerID)
	if err != nil {
		return err
	}
	defer unlock()
	on, err := m.Store.ServerDatabases(p.ServerID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(on, func(x store.PreviewDatabase) bool { return x.ID == p.ID }) {
		return nil // dropped meanwhile
	}
	mine, err := m.Store.PreviewByID(p.PreviewID)
	if err != nil {
		return err
	}
	project, err := m.Store.ProjectByID(mine.ProjectID)
	if err != nil {
		return err
	}
	// Nothing takes that back, so nothing on the server is needed, and nobody has
	// to ask it.
	removing := project.DeleteStage == store.DeleteRemoving
	needed, attached := false, false // by another preview; this one's network, by another database
	for _, x := range on {
		if x.ID == p.ID || x.Replaced || removing {
			continue
		}
		pv, err := m.Store.PreviewByID(x.PreviewID)
		if err != nil {
			return err
		}
		if pv.State != "closed" || (x.PreviewID != p.PreviewID && !m.dropping(pv)) {
			needed = true
			attached = attached || x.PreviewID == p.PreviewID
		}
	}
	if !needed && !removing {
		if needed, err = m.holdsOthers(ctx, p.ServerID, on); err != nil {
			if ctx.Err() != nil {
				return err // shutting down
			}
			// It cannot say, and may never: all of it goes but the volume, which
			// hanrel leftovers lists from then on.
			slog.Warn("a preview server does not start, so its volume is kept", "server", p.ServerID, "volume", Container(p.ServerID), "err", err)
			return m.forgetServer(ctx, p.ServerID, on)
		}
	}
	if !needed {
		// The whole server goes with its volume, and with it any database a drop
		// failed on before.
		m.setDropping(p.ServerID, true) // should it fail with no row left to say so
		if err := m.deletePreviewDatabases(on); err != nil {
			return err
		}
		if err := m.removeServer(ctx, p.ServerID); err != nil {
			return err
		}
		m.setDropping(p.ServerID, false)
		return nil
	}
	if !previewDatabaseRe.MatchString(p.ID) {
		return errors.New("not a preview database's ID")
	}
	if err := m.startServer(ctx, p.ServerID); err != nil {
		return err
	}
	if err := m.connectServer(ctx, p.ServerID, ""); err != nil {
		return err
	}
	m.touchServer(p.ServerID)
	if !attached { // first, so its code cannot open connections any more
		if err := m.Runner.DisconnectNetwork(ctx, Container(p.ServerID), p.Network); err != nil {
			return err
		}
	}
	if err := m.admin(ctx, p.ServerID, shutOut(p.ID)+dropRoles); err != nil {
		return err
	}
	return m.Store.DeletePreviewDatabase(p.ID)
}

func (m *Manager) deletePreviewDatabases(all []store.PreviewDatabase) error {
	for _, x := range all {
		if err := m.Store.DeletePreviewDatabase(x.ID); err != nil {
			return err
		}
	}
	return nil
}

// forgetServer removes a preview server and what is on record of it, but not its
// volume. The caller holds its lock.
func (m *Manager) forgetServer(ctx context.Context, id string, on []store.PreviewDatabase) error {
	if err := m.Runner.Stop(ctx, Container(id)); err != nil {
		return err
	}
	if err := m.Runner.RemoveNetwork(ctx, serverNetwork(id)); err != nil {
		return err
	}
	if err := m.deletePreviewDatabases(on); err != nil {
		return err
	}
	return m.Store.DeletePreviewServer(id)
}

// restUnused removes, at a start, the containers of preview servers whose
// previews are all closed, as after a teardown that was cut off. The volumes stay
// and are in hanrel leftovers; a preview that is opened again starts the server.
func (m *Manager) restUnused(ctx context.Context) error {
	servers, err := m.Store.PreviewServers()
	errs := []error{err}
	for _, ps := range servers {
		if unused, err := m.Store.Closed(Container(ps.ID)); err != nil || !unused {
			errs = append(errs, err)
			continue
		}
		unlock := m.lock(ps.ID)
		errs = append(errs, m.Runner.Stop(ctx, Container(ps.ID)))
		unlock()
	}
	return errors.Join(errs...)
}

// removeServer removes a preview server nothing is on. One that gets a database
// again while this runs starts from nothing. The caller holds its lock.
func (m *Manager) removeServer(ctx context.Context, id string) error {
	if err := m.Store.SetPreviewServerReady(id, false); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err := m.wipeServer(ctx, id); err != nil {
		return err
	}
	if err := m.Runner.RemoveNetwork(ctx, serverNetwork(id)); err != nil {
		return err
	}
	return m.Store.DeletePreviewServer(id)
}

// sweepPreviews tries again what a teardown of this process could not remove, and
// drops what a later push replaced, which nothing takes back. What an earlier
// process left stays: only its row would say that it may go.
func (m *Manager) sweepPreviews(ctx context.Context) error {
	all, err := m.Store.PreviewDatabases("")
	errs := []error{err}
	for _, p := range all {
		pv, err := m.Store.PreviewByID(p.PreviewID)
		if err == nil && (m.dropping(pv) || p.Replaced) {
			err = m.dropPreview(ctx, p)
		}
		errs = append(errs, err)
	}
	servers, err := m.Store.PreviewServers()
	errs = append(errs, err)
	for _, ps := range servers {
		unlock := m.lock(ps.ID)
		on, err := m.Store.ServerDatabases(ps.ID)
		m.mu.Lock()
		drop := m.drops[ps.ID]
		m.mu.Unlock()
		if err == nil && len(on) == 0 && drop {
			err = m.removeServer(ctx, ps.ID)
		}
		unlock()
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Companions are what sleeps and wakes with a preview
// (deploy.Deployer.Companions): its own Redis, and the project's preview
// server, which is only woken with it, since others may use it.
func (m *Manager) Companions(_ context.Context, _, previewID string) ([]deploy.Companion, error) {
	if previewID == "" {
		return nil, nil // production's databases never sleep
	}
	all, err := m.current(previewID)
	if err != nil {
		return nil, err
	}
	var out []deploy.Companion
	var servers []string
	for _, p := range all {
		switch {
		case p.Engine == store.Redis:
			out = append(out, deploy.Companion{Container: Container(p.ID), Up: func(ctx context.Context) error { return m.readyRedis(ctx, p.ID) }})
		case !slices.Contains(servers, p.ServerID):
			servers = append(servers, p.ServerID)
			out = append(out, deploy.Companion{Up: func(ctx context.Context) error {
				pv, err := m.Store.PreviewByID(previewID)
				if err != nil {
					return err
				}
				return m.wakePostgres(ctx, p.ServerID, pv)
			}})
		}
	}
	return out, nil
}
