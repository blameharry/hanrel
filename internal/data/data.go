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
	"slices"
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
	VolumeNames(ctx context.Context) ([]string, error)
	InspectVolume(ctx context.Context, name string) (runtime.VolumeState, error)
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
// and starts it in the background.
func (m *Manager) Create(by store.Token, db store.Database, services []string) (store.Database, error) {
	v, err := Version(db.Engine, db.Version)
	if err != nil {
		return store.Database{}, err
	}
	db.Version = v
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
// marked: from then on no deploy is given its credentials.
func (m *Manager) Delete(by store.Token, db store.Database) error {
	if err := m.Store.BeginDeleteDatabase(by, db); err != nil {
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
	notice := ""
	if err == nil {
		db, notice, err = m.settleVolume(ctx, db)
	}
	if err == nil {
		err = m.start(ctx, db)
	}
	if ctx.Err() != nil {
		return // shutting down; Restore starts over
	}
	status, text := store.DBAvailable, notice
	if still := (*runtime.ErrStillRunning)(nil); errors.As(err, &still) && db.Initialized {
		text = "not changed, still running as before: " + err.Error()
		slog.Error("change database", "database", id, "err", err)
	} else if err != nil {
		status, text = store.DBFailed, err.Error()
		if notice != "" {
			text += "; " + notice
		}
		slog.Error("start database", "database", id, "err", err)
	}
	if err := m.Store.SetDatabaseStatus(id, status, text); err != nil && !errors.Is(err, store.ErrDeleting) {
		slog.Error("record database status", "database", id, "err", err)
	}
}

// maxAside is how many volumes a database may have set aside.
const maxAside = 3

// settleVolume finds the volume db's data is in, for this PR and every later
// one by the same rule: the volume that carries the mark is the database. The
// row can be older than its volumes, since a reverted update or a restored
// hanrel.db goes back in time, so it decides only where no mark does.
//
// A database that was never initialized and finds a volume without the mark,
// which a first start that was cut off leaves and Postgres can refuse to start
// on, moves to a new one. The old one is set aside: never emptied, removed only
// with the database, named in notice, and at most maxAside of them.
func (m *Manager) settleVolume(ctx context.Context, db store.Database) (_ store.Database, notice string, err error) {
	names, err := m.volumes(ctx, db.ID)
	if err != nil {
		return db, "", err
	}
	here := slices.Contains(names, db.Volume)
	if len(names) == 0 || (len(names) == 1 && here && db.Initialized) {
		return db, "", nil // nothing to choose from; a missing one is start's to report
	}
	var marked []string
	for _, name := range names {
		state, err := m.Runner.InspectVolume(ctx, name)
		if err != nil {
			return db, "", err
		}
		if state == runtime.VolumeInitialized {
			marked = append(marked, name)
		}
	}
	switch {
	case db.Initialized && (slices.Contains(marked, db.Volume) || (len(marked) == 0 && here)):
		return db, "", nil
	case len(marked) == 1:
		db.Volume, db.Initialized = marked[0], true
		return db, "", errors.Join(m.Store.SetDatabaseVolume(db.ID, db.Volume), m.Store.SetDatabaseInitialized(db.ID))
	case len(marked) > 1:
		return db, "", fmt.Errorf("volumes %s all hold data of this database, and nothing says which is current; hanrel leaves that choice to you", strings.Join(marked, ", "))
	case db.Initialized:
		return db, "", fmt.Errorf("%w: %s; these are there, but none is known to hold it: %s", runtime.ErrVolumeMissing, db.Volume, strings.Join(names, ", "))
	case len(names) >= maxAside:
		return db, "", fmt.Errorf("its first start failed %d times; it does not try again while the volumes that left are there: %s. Look at them, or delete the database", len(names), strings.Join(names, ", "))
	}
	b := make([]byte, 4)
	rand.Read(b)
	db.Volume = Container(db.ID) + "-" + hex.EncodeToString(b)
	if err := m.Store.SetDatabaseVolume(db.ID, db.Volume); err != nil {
		return db, "", err
	}
	return db, "its first start did not finish, so it began again in a new volume; left as they are, until this database is deleted: " + strings.Join(names, ", "), nil
}

// volumes returns the names of every volume of a database.
func (m *Manager) volumes(ctx context.Context, id string) ([]string, error) {
	all, err := m.Runner.VolumeNames(ctx)
	return slices.DeleteFunc(slices.Clone(all), func(name string) bool {
		return name != Container(id) && !strings.HasPrefix(name, Container(id)+"-")
	}), err
}

// start makes db's container run with its current config and waits until it
// answers. Its errors carry no secret.
func (m *Manager) start(ctx context.Context, db store.Database) error {
	raw, err := secrets.Open(m.Key, db.Password)
	if err != nil {
		return fmt.Errorf("password: %w", err)
	}
	password := string(raw)
	return redacted(m.startWith(ctx, db, password), password)
}

// redacted is err with password out of its text, still an ErrStillRunning if
// it was one.
func redacted(err error, password string) error {
	if err == nil {
		return nil
	}
	clean := errors.New(redact(err.Error(), password))
	if still := (*runtime.ErrStillRunning)(nil); errors.As(err, &still) {
		return &runtime.ErrStillRunning{Err: clean}
	}
	return clean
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
	spec.NewVolume = !db.Initialized
	if err := m.Runner.StartDatabase(ctx, spec); err != nil {
		if errors.Is(err, runtime.ErrVolumeMissing) {
			return fmt.Errorf("%w. hanrel does not start an empty database in its place: bring the volume back, or delete this database and create it again", err)
		}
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
	// The proof goes into the volume before the row says so, and again at every
	// start, so the two can only disagree in the safe direction.
	if err := m.Runner.Exec(ctx, spec.Name, runtime.ExecSpec{Cmd: []string{"touch", spec.Volume.Path + "/" + runtime.InitializedMark}}); err != nil {
		return fmt.Errorf("mark the volume: %w", err)
	}
	if !db.Initialized {
		return m.Store.SetDatabaseInitialized(db.ID)
	}
	return nil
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
	_, err := m.Store.GetDatabase(projectID, id)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	if err == nil {
		err = m.Runner.Stop(ctx, Container(id))
	}
	if err == nil {
		err = m.removeVolumes(ctx, id)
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

// removeVolumes removes every volume of a database that is being deleted, the
// ones set aside included. Nothing else removes a database's volume.
func (m *Manager) removeVolumes(ctx context.Context, id string) error {
	names, err := m.volumes(ctx, id)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		errs = append(errs, m.Runner.RemoveVolume(ctx, name))
	}
	return errors.Join(errs...)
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
