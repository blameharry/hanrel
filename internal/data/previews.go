package data

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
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
	previewConns       = 20               // per preview database
	serverConns        = 210              // ten previews, and hanrel
	serverPauseAfter   = 5 * time.Minute  // like a preview's containers
	serverHaltAfter    = 30 * time.Minute // since then no preview was awake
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
	if db.Config.PreviewCopy && !pv.Fork && db.Engine == store.Postgres { // never for a fork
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
	defer m.lock(id)()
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
		if err = m.Egress(ctx); err != nil {
			err = fmt.Errorf("egress: %w", err)
		}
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
// of pv, and puts it on pv's network.
func (m *Manager) readyPostgres(ctx context.Context, serverID string, pv store.Preview) error {
	defer m.lock(serverID)()
	if err := m.startServer(ctx, serverID); err != nil {
		return err
	}
	m.touchServer(serverID)
	all, err := m.current(pv.ID)
	if err != nil {
		return err
	}
	for _, p := range all {
		if p.ServerID == serverID && !p.Ready {
			if err := m.makePreview(ctx, p); err != nil {
				return err
			}
		}
	}
	return m.connectServer(ctx, serverID, pv.ID)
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
	spec.StopGrace = 10 * time.Second
	// The limits a preview's role cannot lift: connections, and temporary files,
	// which could otherwise fill the box's disk.
	spec.Cmd = append(spec.Cmd, "-c", "max_connections="+strconv.Itoa(serverConns), "-c", "temp_file_limit=2GB")
	if ps.Ready {
		err := m.startPreview(ctx, db, spec, password)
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
	return m.Store.SetPreviewServerReady(ps.ID, true)
}

func (m *Manager) wipeServer(ctx context.Context, id string) error {
	if err := m.Runner.Stop(ctx, Container(id)); err != nil {
		return err
	}
	return m.Runner.RemoveVolume(ctx, Container(id))
}

// makePreview makes a preview's database and role. It starts from nothing each
// time, so one cut off halfway through a copy is never taken for whole. Nobody
// can connect to the database before it is closed to the other roles.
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
	server, id := Container(p.ServerID), p.ID
	if err := m.exec(ctx, server, psql(`DROP DATABASE IF EXISTS `+id+` WITH (FORCE);
DROP ROLE IF EXISTS `+id+`;
CREATE ROLE `+id+` LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT `+strconv.Itoa(previewConns)+` PASSWORD `+pw+`;
CREATE DATABASE `+id+` OWNER `+id+` ALLOW_CONNECTIONS false;
REVOKE ALL ON DATABASE `+id+` FROM PUBLIC;
ALTER DATABASE `+id+` WITH ALLOW_CONNECTIONS true;
`)); err != nil {
		return fmt.Errorf("create it: %w", err)
	}
	if p.CopyFrom != "" {
		if err := m.copyBackup(ctx, p); err != nil {
			return fmt.Errorf("copy production's data: %w", err)
		}
	}
	return m.Store.SetPreviewDatabaseReady(p, true)
}

// copyBackup fills a preview's database from the newest nightly or manual
// backup of production's. Production itself is not read, so a preview puts no
// load and no lock on it.
func (m *Manager) copyBackup(ctx context.Context, p store.PreviewDatabase) error {
	pv, err := m.Store.PreviewByID(p.PreviewID)
	if err != nil {
		return err
	}
	if pv.Fork {
		return errors.New("a fork's preview never gets it")
	}
	all, err := m.Store.ListBackups(pv.ProjectID, p.CopyFrom)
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
	if p.Engine == store.Redis {
		defer m.lock(p.ID)()
		return m.Runner.Stop(ctx, Container(p.ID))
	}
	defer m.lock(p.ServerID)()
	return m.Runner.DisconnectNetwork(ctx, Container(p.ServerID), p.Network)
}

// DropPreview removes everything a preview has, and the project's preview
// server with the last one on it. What fails stays on record for the next
// call, or the next start of hanrel.
func (m *Manager) DropPreview(ctx context.Context, previewID string) error {
	all, err := m.Store.PreviewDatabases(previewID)
	errs := []error{err}
	for _, p := range all {
		if err := m.dropPreview(ctx, p); err != nil {
			errs = append(errs, fmt.Errorf("remove the preview's database %s: %w", p.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) dropPreview(ctx context.Context, p store.PreviewDatabase) error {
	if p.Engine == store.Redis {
		defer m.lock(p.ID)()
		if err := m.Runner.Stop(ctx, Container(p.ID)); err != nil {
			return err
		}
		return m.Store.DeletePreviewDatabase(p.ID)
	}
	defer m.lock(p.ServerID)()
	on, err := m.Store.ServerDatabases(p.ServerID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(on, func(x store.PreviewDatabase) bool { return x.ID == p.ID }) {
		return nil // dropped meanwhile
	}
	if len(on) == 1 { // the last: the whole server goes, asleep or not
		if err := m.Store.DeletePreviewDatabase(p.ID); err != nil {
			return err
		}
		return m.removeServer(ctx, p.ServerID)
	}
	if err := m.startServer(ctx, p.ServerID); err != nil {
		return err
	}
	if err := m.connectServer(ctx, p.ServerID, ""); err != nil {
		return err
	}
	m.touchServer(p.ServerID)
	if !previewDatabaseRe.MatchString(p.ID) {
		return errors.New("not a preview database's ID")
	}
	if err := m.exec(ctx, Container(p.ServerID), psql("DROP DATABASE IF EXISTS "+p.ID+" WITH (FORCE);\nDROP ROLE IF EXISTS "+p.ID+";\n")); err != nil {
		return err
	}
	if !slices.ContainsFunc(on, func(x store.PreviewDatabase) bool { return x.ID != p.ID && x.PreviewID == p.PreviewID }) {
		if err := m.Runner.DisconnectNetwork(ctx, Container(p.ServerID), p.Network); err != nil {
			return err
		}
	}
	return m.Store.DeletePreviewDatabase(p.ID)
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

// sweepPreviews removes what a teardown that failed or was cut off left.
func (m *Manager) sweepPreviews(ctx context.Context) error {
	all, err := m.Store.PreviewDatabases("")
	errs := []error{err}
	for _, p := range all {
		pv, err := m.Store.PreviewByID(p.PreviewID)
		if err == nil && (pv.State == "closed" || p.Replaced) {
			err = m.dropPreview(ctx, p)
		}
		errs = append(errs, err)
	}
	servers, err := m.Store.PreviewServers()
	errs = append(errs, err)
	for _, ps := range servers {
		unlock := m.lock(ps.ID)
		on, err := m.Store.ServerDatabases(ps.ID)
		if err == nil && len(on) == 0 {
			err = m.removeServer(ctx, ps.ID)
		}
		unlock()
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// touchServer notes that a preview needs a server now.
func (m *Manager) touchServer(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.used == nil {
		m.used = map[string]time.Time{}
	}
	m.used[id] = time.Now()
}

// SleepServers pauses the preview servers that no awake preview has used for a
// while, and stops them later. Companions wakes them.
func (m *Manager) SleepServers(ctx context.Context, now time.Time) {
	servers, err := m.Store.PreviewServers()
	if err != nil {
		slog.Error("preview servers", "err", err)
		return
	}
	for _, ps := range servers {
		if err := m.sleepServer(ctx, ps, now); err != nil && ctx.Err() == nil {
			slog.Error("preview server", "server", ps.ID, "err", err)
		}
	}
}

func (m *Manager) sleepServer(ctx context.Context, ps store.PreviewServer, now time.Time) error {
	defer m.lock(ps.ID)()
	on, err := m.Store.ServerDatabases(ps.ID)
	if err != nil {
		return err
	}
	for _, p := range on {
		if m.Awake == nil || m.Awake(ps.ProjectID, p.PreviewID) {
			m.touchServer(ps.ID)
			return nil
		}
	}
	m.mu.Lock()
	last, seen := m.used[ps.ID]
	m.mu.Unlock()
	switch idle := now.Sub(last); {
	case !seen: // since hanrel started
		m.touchServer(ps.ID)
		return nil
	case idle >= serverHaltAfter:
		return m.Runner.Halt(ctx, Container(ps.ID))
	case idle >= serverPauseAfter:
		return m.Runner.Pause(ctx, Container(ps.ID))
	}
	return nil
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
				return m.readyPostgres(ctx, p.ServerID, pv)
			}})
		}
	}
	return out, nil
}
