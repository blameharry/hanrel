package data

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// The limits of a preview's own servers, whatever a branch's file asks for.
var (
	previewRedisLimits    = runtime.Limits{NanoCPUs: 5e8, MemoryBytes: 128 << 20, PIDs: 64}
	previewPostgresLimits = store.DatabaseConfig{CPUMillis: 1000, MemoryMB: 512, PIDs: 256}
)

// previewRedisScript is redisScript without anything on disk, and with every
// key up for eviction: a preview's Redis is a cache that can go at any time.
const previewRedisScript = `umask 077
printf 'requirepass %s\nmaxmemory %s\nmaxmemory-policy allkeys-lru\nappendonly no\nsave ""\ndir /tmp\n' "$REDIS_PASSWORD" "$REDIS_MAXMEMORY" > /tmp/redis.conf
exec redis-server /tmp/redis.conf`

// asDatabase is ps as the functions that work on a database take it.
func asDatabase(ps store.PreviewServer) store.Database {
	return store.Database{ID: ps.ID, Name: ps.Name, Engine: ps.Engine, Version: ps.Version, Config: previewPostgresLimits, Volume: Container(ps.ID)}
}

// previewSpec is the container of a preview's own server. It is hardened like
// a database's and is on the preview's network only. Redis has no volume.
func previewSpec(ps store.PreviewServer, password string) (runtime.DatabaseSpec, error) {
	s, err := containerSpec(asDatabase(ps), ps.Network, password)
	if err != nil {
		return s, err
	}
	s.StopGrace, s.NewVolume = 10*time.Second, !ps.Ready
	if ps.Engine == store.Redis {
		s.Limits, s.Scratch, s.Volume = previewRedisLimits, s.Volume.Path, runtime.Volume{}
		s.Entrypoint = []string{"sh", "-c", previewRedisScript}
		s.Env = []string{"REDIS_PASSWORD=" + password, "REDIS_MAXMEMORY=" + strconv.FormatInt(previewRedisLimits.MemoryBytes*3/4, 10)}
	}
	return s, nil
}

// serverConn records a server of pv's own for db, a database production has
// or one only the preview's branch declares, and returns its address.
func (m *Manager) serverConn(db store.Database, pv store.Preview, network string) (deploy.Conn, error) {
	version, err := store.DatabaseVersion(db.Engine, db.Version)
	if err != nil {
		return deploy.Conn{}, err
	}
	pw, err := deploy.NewPassword(m.Key)
	if err != nil {
		return deploy.Conn{}, err
	}
	ps, err := m.Store.AddPreviewServer(store.PreviewServer{PreviewID: pv.ID, Name: db.Name, Engine: db.Engine, Version: version, Password: pw, Network: network})
	if err != nil {
		return deploy.Conn{}, err
	}
	x := asDatabase(ps)
	x.Password = ps.Password
	return deploy.ProductionConn(m.Key, x) // the same user and database names as production's
}

// readyServer makes a preview's own server run and answer, whatever state it
// is in or if it is gone. One that is not ready yet, or whose volume is lost,
// starts from nothing: it holds only what the preview put there.
func (m *Manager) readyServer(ctx context.Context, id string) error {
	defer m.lock(id)()
	ps, err := m.Store.GetPreviewServer(id)
	if err != nil {
		return err
	}
	raw, err := secrets.Open(m.Key, ps.Password)
	if err != nil {
		return fmt.Errorf("password: %w", err)
	}
	password := string(raw)
	if ps.Ready {
		err = m.startServer(ctx, ps, password)
		if !errors.Is(err, runtime.ErrVolumeMissing) {
			return redacted(err, password)
		}
		if err := m.Store.SetPreviewServerReady(ps, false); err != nil {
			return err
		}
		ps.Ready = false
	}
	if err := m.wipeServer(ctx, ps); err != nil {
		return err
	}
	if err := m.startServer(ctx, ps, password); err != nil {
		return redacted(fmt.Errorf("the preview's own %s %s: %w", ps.Engine, ps.Name, err), password)
	}
	return m.Store.SetPreviewServerReady(ps, true)
}

func (m *Manager) startServer(ctx context.Context, ps store.PreviewServer, password string) error {
	spec, err := previewSpec(ps, password)
	if err != nil {
		return err
	}
	if err := m.Runner.EnsureNetwork(ctx, ps.Network); err != nil {
		return err
	}
	if m.Egress != nil {
		if err := m.Egress(ctx); err != nil {
			return fmt.Errorf("egress: %w", err)
		}
	}
	if err := m.Runner.StartDatabase(ctx, spec); err != nil {
		return err
	}
	db := asDatabase(ps)
	if err := m.waitReady(ctx, db, password); err != nil {
		return err
	}
	if ps.Engine == store.Postgres {
		return m.setupPostgres(ctx, db, password)
	}
	return nil
}

// wipeServer removes a preview server's container and data.
func (m *Manager) wipeServer(ctx context.Context, ps store.PreviewServer) error {
	if err := m.Runner.Stop(ctx, Container(ps.ID)); err != nil {
		return err
	}
	return m.Runner.RemoveVolume(ctx, Container(ps.ID))
}

func (m *Manager) dropServer(ctx context.Context, ps store.PreviewServer) error {
	defer m.lock(ps.ID)()
	if err := m.wipeServer(ctx, ps); err != nil {
		return err
	}
	return m.Store.DeletePreviewServer(ps.ID)
}

// Companions are the servers that sleep and wake with a preview
// (deploy.Deployer.Companions).
func (m *Manager) Companions(_ context.Context, _, previewID string) ([]deploy.Companion, error) {
	if previewID == "" {
		return nil, nil // production's databases never sleep
	}
	servers, err := m.Store.PreviewServers(previewID)
	if err != nil {
		return nil, err
	}
	var out []deploy.Companion
	for _, ps := range servers {
		if ps.Ready {
			out = append(out, deploy.Companion{Container: Container(ps.ID), Up: func(ctx context.Context) error { return m.readyServer(ctx, ps.ID) }})
		}
	}
	return out, nil
}
