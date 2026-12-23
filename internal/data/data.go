// Package data runs the managed Postgres and Redis servers of projects: one
// hardened container and one named volume per database.
package data

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// Runner is satisfied by *runtime.Runtime.
type Runner interface {
	EnsureNetwork(ctx context.Context, name string) error
	StartDatabase(ctx context.Context, s runtime.DatabaseSpec) error
	Exec(ctx context.Context, name string, s runtime.ExecSpec) error
	Stop(ctx context.Context, name string) error
	RemoveVolume(ctx context.Context, name string) error
	ConnectNetwork(ctx context.Context, name, network, alias string) error
	DisconnectNetwork(ctx context.Context, name, network string) error
}

const (
	defaultReadyTimeout = 3 * time.Minute // initdb on a slow disk, or WAL replay after a crash
	restoreParallel     = 4
)

// Manager creates, changes and deletes databases. Work on one database is
// serialized. Set the exported fields before use; a Manager must not be copied.
type Manager struct {
	Store  *store.Store
	Runner Runner
	Key    []byte
	// Egress is the check every container start passes (deploy.Deployer.Egress).
	Egress       func(context.Context) error
	ReadyTimeout time.Duration // 0 is 3 minutes
	DataDir      string        // backups go to <DataDir>/backups
	HTTP         *http.Client  // reaches buckets; nil is s3.HTTPClient()

	mu     sync.Mutex
	locks  map[string]*sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	closed bool
	wg     sync.WaitGroup
}

// Container is the name of a database's container.
func Container(databaseID string) string { return "hanrel-" + databaseID }

// lock serializes work on one database and returns its unlock.
// ponytail: one mutex per database ever used, never freed.
func (m *Manager) lock(id string) func() {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = map[string]*sync.Mutex{}
	}
	l := m.locks[id]
	if l == nil {
		l = &sync.Mutex{}
		m.locks[id] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// background runs f until it ends or Shutdown cancels it. After Shutdown it
// does nothing: the statuses in the store make Restore pick the work up.
func (m *Manager) background(f func(context.Context)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	if m.ctx == nil {
		m.ctx, m.cancel = context.WithCancel(context.Background())
	}
	ctx := m.ctx
	m.wg.Go(func() { f(ctx) })
}

// Wait blocks until all background work has ended.
func (m *Manager) Wait() { m.wg.Wait() }

// Shutdown cancels background work and waits for it, until ctx ends. The
// databases keep running.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	if m.cancel != nil {
		m.cancel()
	}
	m.mu.Unlock()
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("database work still running: %w", ctx.Err())
	}
}

// Create records a database with a new random password, linked to services,
// and starts it in the background, with the contents of the backup
// db.RestoreFrom if that is set.
func (m *Manager) Create(by store.Token, db store.Database, services []string) (store.Database, error) {
	v, err := Version(db.Engine, db.Version)
	if err != nil {
		return store.Database{}, err
	}
	db.Version = v
	if db.RestoreFrom != "" {
		b, err := m.Store.GetBackup(db.ProjectID, db.RestoreFrom)
		if err != nil {
			return store.Database{}, err
		}
		if err := restorable(b, db.Engine, db.Version); err != nil {
			return store.Database{}, err
		}
	}
	raw := make([]byte, 24)
	rand.Read(raw)
	if db.Password, err = secrets.Seal(m.Key, []byte(hex.EncodeToString(raw))); err != nil {
		return store.Database{}, err
	}
	if db, err = m.Store.CreateDatabase(by, db, services); err != nil {
		return store.Database{}, err
	}
	m.background(func(ctx context.Context) { m.bringUp(ctx, db.ID, db.ProjectID) })
	return db, nil
}

// Configure changes a database's limits and restarts it with them in the
// background.
func (m *Manager) Configure(by store.Token, db store.Database, c store.DatabaseConfig) error {
	if err := m.Store.SetDatabaseConfig(by, db, c); err != nil {
		return err
	}
	m.background(func(ctx context.Context) { m.bringUp(ctx, db.ID, db.ProjectID) })
	return nil
}

// Delete deletes a database with its data, in the background once it is
// marked: from then on no deploy is given its credentials. A final backup is
// taken first unless skipFinal, and nothing is deleted if that fails: Delete
// can then be called again, with or without skipFinal. Its backups stay.
func (m *Manager) Delete(by store.Token, db store.Database, skipFinal bool) error {
	if err := m.Store.BeginDeleteDatabase(by, db, skipFinal); err != nil {
		return err
	}
	m.background(func(ctx context.Context) { m.remove(ctx, db.ID, db.ProjectID) })
	return nil
}

// Restore brings every database back at startup, in the background, and
// finishes the deletions a restart cut off. A database that fails is recorded
// so and does not stop the others. The returned channel closes when all are
// done.
func (m *Manager) Restore() (<-chan struct{}, error) {
	if err := m.cleanBackups(); err != nil {
		slog.Error("clean up interrupted backups", "err", err)
	}
	dbs, err := m.Store.ListDatabases("")
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	m.background(func(ctx context.Context) {
		defer close(done)
		sem := make(chan struct{}, restoreParallel)
		var wg sync.WaitGroup
		for _, db := range dbs {
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				if db.Status == store.DBDeleting {
					m.remove(ctx, db.ID, db.ProjectID)
				} else {
					m.bringUp(ctx, db.ID, db.ProjectID)
				}
			})
		}
		wg.Wait()
		if err := m.sweepPreviews(ctx); err != nil && ctx.Err() == nil {
			slog.Error("drop the databases of closed previews", "err", err)
		}
	})
	return done, nil
}

// bringUp starts a database and records how that went. It reads the row under
// the lock, so of two changes in a row the later one wins.
func (m *Manager) bringUp(ctx context.Context, id, projectID string) {
	defer m.lock(id)()
	db, err := m.Store.GetDatabase(projectID, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && db.Status == store.DBDeleting) {
		return
	}
	if err == nil {
		err = m.start(ctx, db)
	}
	if err == nil {
		err = m.clearSpare(ctx, db)
	}
	if err == nil && db.RestoreFrom != "" {
		err = m.fill(ctx, db)
	}
	if ctx.Err() != nil {
		return // shutting down; Restore starts over
	}
	status, text := store.DBAvailable, ""
	if err != nil {
		status, text = store.DBFailed, err.Error()
		slog.Error("start database", "database", id, "err", err)
	}
	if err := m.Store.SetDatabaseStatus(id, status, text); err != nil && !errors.Is(err, store.ErrDeleting) {
		slog.Error("record database status", "database", id, "err", err)
	}
}

// fill loads a new database from the backup it was created from.
func (m *Manager) fill(ctx context.Context, db store.Database) error {
	b, err := m.Store.GetBackup(db.ProjectID, db.RestoreFrom)
	if err == nil {
		err = m.load(ctx, db, b)
	}
	if err != nil {
		return fmt.Errorf("load backup %s: %w", db.RestoreFrom, err)
	}
	return m.Store.ClearRestoreFrom(db.ID)
}

// start makes db's container run with its current config and waits until it
// answers. Its errors carry no secret.
func (m *Manager) start(ctx context.Context, db store.Database) error {
	raw, err := secrets.Open(m.Key, db.Password)
	if err != nil {
		return fmt.Errorf("password: %w", err)
	}
	password := string(raw)
	err = m.startWith(ctx, db, password)
	if err != nil {
		return errors.New(redact(err.Error(), password))
	}
	return nil
}

func (m *Manager) startWith(ctx context.Context, db store.Database, password string) error {
	p, err := m.Store.ProjectByID(db.ProjectID)
	if err != nil {
		return err
	}
	spec, err := containerSpec(db, deploy.Network(p), password)
	if err != nil {
		return err
	}
	if err := m.Runner.EnsureNetwork(ctx, spec.Network); err != nil {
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
	if err := m.waitReady(ctx, db, password); err != nil {
		return err
	}
	if db.Engine == store.Postgres {
		if err := m.setupPostgres(ctx, db, password); err != nil {
			return fmt.Errorf("set up: %w", err)
		}
	}
	return m.reconnect(ctx, db)
}

func (m *Manager) waitReady(ctx context.Context, db store.Database, password string) error {
	timeout := m.ReadyTimeout
	if timeout == 0 {
		timeout = defaultReadyTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		err := m.Runner.Exec(ctx, Container(db.ID), ready(db, password))
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("not ready after %v: %w", timeout, err)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// remove deletes the container, the volume and then the row, so a crash or an
// error at any point leaves a row that the next start of hanrel finishes.
func (m *Manager) remove(ctx context.Context, id, projectID string) {
	defer m.lock(id)()
	db, err := m.Store.GetDatabase(projectID, id)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	if err == nil && !db.SkipFinal && db.RestoreFrom == "" { // one still to be filled holds nothing of its own
		err = m.final(ctx, db)
	}
	if err == nil {
		err = m.Runner.Stop(ctx, Container(id))
	}
	if err == nil {
		err = m.clearSpare(ctx, db)
	}
	if err == nil {
		err = m.Runner.RemoveVolume(ctx, db.Volume)
	}
	if err == nil {
		err = m.Store.DeleteDatabase(id)
	}
	if err == nil || ctx.Err() != nil {
		return
	}
	slog.Error("delete database", "database", id, "err", err)
	if err := m.Store.SetDatabaseStatus(id, store.DBDeleting, "deletion stopped, it is tried again when hanrel restarts: "+err.Error()); err != nil {
		slog.Error("record database status", "database", id, "err", err)
	}
}

// final takes the last backup of a database being deleted. A restart between
// it and the deletion takes another: apps still running may have written since.
func (m *Manager) final(ctx context.Context, db store.Database) error {
	err := m.start(ctx, db)
	var b store.Backup
	if err == nil {
		b, err = m.Store.CreateBackup(db, store.BackupFinal)
	}
	if err == nil {
		b, err = m.dump(ctx, b)
	}
	if err != nil {
		return fmt.Errorf("final backup: %w (nothing was deleted; delete again, or without a final backup)", err)
	}
	m.background(func(ctx context.Context) { m.copyOut(ctx, b) })
	return nil
}

func redact(s string, values ...string) string {
	var b strings.Builder
	vals := make([][]byte, len(values))
	for i, v := range values {
		vals[i] = []byte(v)
	}
	w := secrets.Redactor(&b, vals)
	_, _ = io.WriteString(w, s) // writes to a strings.Builder never fail
	_ = w.Close()
	return b.String()
}
