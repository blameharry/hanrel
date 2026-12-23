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
	Volumes(ctx context.Context) ([]string, error)
	InspectVolume(ctx context.Context, name string) (exists, marked bool, err error)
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
	Stall        time.Duration // how long a dump or a copy may make no progress; 0 is 5 minutes
	// Free is how many bytes are free where path is; nil asks the file system.
	Free func(path string) (uint64, error)

	mu     sync.Mutex
	locks  map[string]*sync.Mutex
	busy   map[string]bool // see once
	dumps  chan struct{}   // see slots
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

// once runs f in the background unless the last f of the same key is still
// going.
func (m *Manager) once(key string, f func(context.Context)) {
	m.mu.Lock()
	if m.busy[key] {
		m.mu.Unlock()
		return
	}
	if m.busy == nil {
		m.busy = map[string]bool{}
	}
	m.busy[key] = true
	m.mu.Unlock()
	m.background(func(ctx context.Context) {
		defer func() {
			m.mu.Lock()
			delete(m.busy, key)
			m.mu.Unlock()
		}()
		f(ctx)
	})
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
	v, err := store.DatabaseVersion(db.Engine, db.Version)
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
	if db.Password, err = deploy.NewPassword(m.Key); err != nil {
		return store.Database{}, err
	}
	if db, err = m.Store.CreateDatabase(by, db, services); err != nil {
		return store.Database{}, err
	}
	m.background(func(ctx context.Context) { m.resume(ctx, db, m.bringUp(ctx, db.ID, db.ProjectID)) })
	return db, nil
}

// Configure changes a database's limits and restarts it with them in the
// background.
func (m *Manager) Configure(by store.Token, db store.Database, c store.DatabaseConfig) error {
	if err := m.Store.SetDatabaseConfig(by, db, c); err != nil {
		return err
	}
	m.background(func(ctx context.Context) { _ = m.bringUp(ctx, db.ID, db.ProjectID) }) // on record
	return nil
}

// BringUp starts, in the background, the databases of a project that are in
// status creating: those a hanrel.yaml made or changed.
func (m *Manager) BringUp(projectID string) error {
	dbs, err := m.Store.ListDatabases(projectID)
	if err != nil {
		return err
	}
	for _, db := range dbs {
		if db.Status == store.DBCreating {
			m.background(func(ctx context.Context) { _ = m.bringUp(ctx, db.ID, db.ProjectID) })
		}
	}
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
					m.resume(ctx, db, m.bringUp(ctx, db.ID, db.ProjectID))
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

// bringUp starts a database, records how that went and returns it. It reads
// the row under the lock, so of two changes in a row the later one wins. It
// never loads a backup; while a restore of the database is not finished, that
// decides its status.
func (m *Manager) bringUp(ctx context.Context, id, projectID string) error {
	defer m.lock(id)()
	db, err := m.Store.GetDatabase(projectID, id)
	if errors.Is(err, store.ErrNotFound) {
		return store.ErrDeleting
	}
	if err == nil && db.Status == store.DBDeleting {
		return store.ErrDeleting
	}
	notice := ""
	if err == nil {
		db, notice, err = m.settleVolume(ctx, db)
	}
	if err == nil {
		err = m.start(ctx, db)
	}
	if ctx.Err() != nil {
		return ctx.Err() // shutting down; Restore starts over
	}
	all, lerr := m.Store.ListRestores(id)
	if lerr != nil {
		err = errors.Join(err, lerr)
	}
	if err == nil && len(all) > 0 && unfinished(all[0]) {
		return nil
	}
	if notice == "" {
		notice = unfilled(all)
	}
	m.record(id, notice, err)
	return err
}

// record sets a database's status after work on it: available, with notice as
// its error, or what err makes of it.
func (m *Manager) record(id, notice string, err error) {
	status, text := store.DBAvailable, notice
	if still := (*runtime.ErrStillRunning)(nil); errors.As(err, &still) {
		text = "not changed, still running as before: " + err.Error()
		slog.Error("change database", "database", id, "err", err)
	} else if err != nil {
		status, text = store.DBFailed, err.Error()
		slog.Error("start database", "database", id, "err", err)
	}
	if err := m.Store.SetDatabaseStatus(id, status, text); err != nil && !errors.Is(err, store.ErrDeleting) {
		slog.Error("record database status", "database", id, "err", err)
	}
}

// newVolume is a name for a volume of a database that no other one has had.
func newVolume(databaseID string) string { return Container(databaseID) + "-" + newName() }

func newName() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// settleVolume decides what a database that its row calls uninitialized does
// with a volume that is there already. The row can be older than the volume: a
// reverted update or a restored hanrel.db goes back in time. So the volume has
// the last word: one marked as initialized holds the data and is used. One
// without the mark is what a first start that was cut off left, which Postgres
// can refuse to start on. It is never emptied or removed, only left aside: the
// database moves to a new volume, and notice says so.
func (m *Manager) settleVolume(ctx context.Context, db store.Database) (_ store.Database, notice string, err error) {
	if db.Initialized {
		return db, "", nil
	}
	exists, marked, err := m.Runner.InspectVolume(ctx, db.Volume)
	if err != nil || !exists {
		return db, "", err
	}
	if marked {
		db.Initialized = true
		return db, "", m.Store.SetDatabaseInitialized(db.ID)
	}
	old := db.Volume
	db.Volume = newVolume(db.ID)
	if err := m.Store.SetDatabaseVolume(db.ID, db.Volume); err != nil {
		return db, "", err
	}
	return db, "its first start did not finish, so it began again in a new volume; the old volume " + old + " was left as it is and goes when this database is deleted", nil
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

// cleanError has a text that is safe to show, and still is what it wraps.
type cleanError struct {
	text string
	err  error
}

func (e *cleanError) Error() string { return e.text }
func (e *cleanError) Unwrap() error { return e.err }

// redacted is err with password out of its text, still an ErrStillRunning if
// it was one.
func redacted(err error, password string) error {
	if err == nil {
		return nil
	}
	clean := error(&cleanError{redact(err.Error(), password), err})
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
			return fmt.Errorf("%w. hanrel does not start an empty database in its place: bring the volume back, or restore a backup into the database (hanrel db restore)", err)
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
	if err := m.exec(ctx, spec.Name, runtime.ExecSpec{Cmd: []string{"touch", spec.Volume.Path + "/" + runtime.InitializedMark}}); err != nil {
		return fmt.Errorf("mark the volume: %w", err)
	}
	if !db.Initialized {
		if err := m.Store.SetDatabaseInitialized(db.ID); err != nil {
			return err
		}
	}
	// A preview's network is no reason to call production's database failed.
	if err := m.reconnect(ctx, db); err != nil && ctx.Err() == nil {
		slog.Error("reconnect previews", "database", db.ID, "err", err)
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
		err := m.exec(ctx, Container(db.ID), ready(db, password))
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
	if err == nil && !db.SkipFinal {
		if db, _, err = m.settleVolume(ctx, db); err == nil && db.Initialized { // else it never held anything
			err = m.final(ctx, db)
		}
	}
	if err == nil {
		err = m.Runner.Stop(ctx, loaderContainer(id))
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

// removeVolumes removes every volume of a database that is being deleted, the
// ones set aside included. Nothing else removes a database's volume.
func (m *Manager) removeVolumes(ctx context.Context, id string) error {
	names, err := m.Runner.Volumes(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		if name == Container(id) || strings.HasPrefix(name, Container(id)+"-") {
			errs = append(errs, m.Runner.RemoveVolume(ctx, name))
		}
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
