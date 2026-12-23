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
	ConnectNetwork(ctx context.Context, name, network string, aliases ...string) error
	DisconnectNetwork(ctx context.Context, name, network string) error
	RemoveNetwork(ctx context.Context, name string) error
	Pause(ctx context.Context, id string) error
	Halt(ctx context.Context, id string, grace time.Duration) error
	Inspect(ctx context.Context, id string) (c runtime.Container, running bool, err error) // paused is not running
	VolumeNames(ctx context.Context) ([]string, error)
	InspectVolume(ctx context.Context, name string) (runtime.VolumeState, error)
	InspectVolumes(ctx context.Context, names []string) (map[string]runtime.VolumeState, error)
	RetireVolume(ctx context.Context, name string) error
	VolumeInfos(ctx context.Context) (map[string]runtime.VolumeInfo, error)
	Containers(ctx context.Context) ([]runtime.Found, error)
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
	// Egress is the check every container start passes: the deployer's
	// CheckEgress, whose error is fit for a team to read. A database's stored
	// error shows it.
	Egress       func(context.Context) error
	ReadyTimeout time.Duration // 0 is 3 minutes
	DataDir      string        // backups go to <DataDir>/backups
	HTTP         *http.Client  // reaches buckets; nil is s3.HTTPClient()
	Stall        time.Duration // how long a dump or a copy may make no progress; 0 is 5 minutes
	// Free is how many bytes are free where path is; nil asks the file system.
	Free func(path string) (uint64, error)
	// VolumesDir is where Docker keeps volumes; "" is DataDir.
	VolumesDir string
	// Awake reports whether a preview is awake (deploy.Deployer.Awake); nil is
	// always, so no preview server ever sleeps.
	Awake func(projectID, previewID string) bool
	// Turn runs start, which starts a container of a project (or of its preview
	// previewID), under the box's rules for that (deploy.Deployer.InTurn); nil
	// runs it at once.
	Turn func(ctx context.Context, projectID, previewID string, start func(context.Context) error) error
	// MemoryFree reports whether the box has the memory to start something for
	// previews (deploy.Deployer.MemoryFree); nil is always.
	MemoryFree func() bool
	// DiskLow reports whether the box holds previews back for disk space
	// (deploy.Deployer.DiskLow); nil goes by the free space alone.
	DiskLow func() bool
	// PreviewDisk is how many bytes a preview server may use; 0 is
	// DefaultPreviewDisk.
	PreviewDisk int64

	repairs deploy.Repairs // of databases and preview servers, see reconcile.go

	mu     sync.Mutex
	locks  map[string]chan struct{}
	busy   map[string]bool               // see once
	dumps  chan struct{}                 // see slots
	drops  map[string]bool               // closed previews, and servers, whose drop is not done; see dropping
	used   map[string]time.Time          // see touchServer
	idle   map[string]bool               // preview servers known to be stopped, see StopIdleServers
	sizes  map[string]int64              // of preview servers, as last measured
	infos  map[string]runtime.VolumeInfo // see volumeInfos
	infoAt time.Time
	backs  map[string]comeback // of preview servers that were stopped or did not start
	clock  func() time.Time    // for tests; nil is time.Now
	ctx    context.Context
	cancel context.CancelFunc
	closed bool
	wg     sync.WaitGroup
}

// Container is the name of a database's container.
func Container(databaseID string) string { return "hanrel-" + databaseID }

// lock serializes work on one database, or on what previews share, and returns
// its unlock.
func (m *Manager) lock(id string) func() {
	l := m.lockOf(id)
	l <- struct{}{}
	return func() { <-l }
}

// lockCtx is lock for a caller that may give up waiting.
func (m *Manager) lockCtx(ctx context.Context, id string) (unlock func(), err error) {
	l := m.lockOf(id)
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// tryLock is lock, unless something is at work there.
func (m *Manager) tryLock(id string) (unlock func(), ok bool) {
	l := m.lockOf(id)
	select {
	case l <- struct{}{}:
		return func() { <-l }, true
	default:
		return nil, false
	}
}

// ponytail: one small channel per database ever used, never freed.
func (m *Manager) lockOf(id string) chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locks == nil {
		m.locks = map[string]chan struct{}{}
	}
	l := m.locks[id]
	if l == nil {
		l = make(chan struct{}, 1)
		m.locks[id] = l
	}
	return l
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
func (m *Manager) Create(by store.Actor, db store.Database, services []string) (store.Database, error) {
	v, err := store.DatabaseVersion(db.Engine, db.Version)
	if err != nil {
		return store.Database{}, err
	}
	db.Version = v
	if db.RestoreFrom != "" {
		b, err := m.Store.BackupFor(db.ProjectID, db.RestoreFrom)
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
	m.background(func(ctx context.Context) {
		err := m.bringUp(ctx, db.ID, db.ProjectID)
		if all, lerr := m.Store.ListRestores(db.ID); lerr != nil {
			slog.Error("read restores", "database", db.ID, "err", lerr)
		} else if len(all) > 0 { // the one it was created for
			m.resume(ctx, all[0], db.Volume, err)
		}
	})
	return db, nil
}

// Configure applies change to a database's config, which it returns, and
// restarts the database with it in the background.
func (m *Manager) Configure(by store.Actor, db store.Database, change func(*store.DatabaseConfig) error) (store.DatabaseConfig, error) {
	c, err := m.Store.ChangeDatabaseConfig(by, db, change)
	if err != nil {
		return c, err
	}
	m.background(func(ctx context.Context) { _ = m.bringUp(ctx, db.ID, db.ProjectID) }) // on record
	return c, nil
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
func (m *Manager) Delete(by store.Actor, db store.Database, skipFinal bool) error {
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
	// Read now, before the API can add one: these are what a restart cut off.
	cut := map[string]store.Restore{}
	for _, db := range dbs {
		if all, err := m.Store.ListRestores(db.ID); err != nil {
			return nil, err
		} else if len(all) > 0 && unfinished(all[0]) {
			cut[db.ID] = all[0]
		}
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
					r, was := cut[db.ID]
					err := m.bringUp(ctx, db.ID, db.ProjectID)
					if was && (r.Status != store.RestoreRunning || r.OldVolume == "") { // else bringUp undid it
						m.resume(ctx, r, db.Volume, err)
					}
				}
			})
		}
		wg.Wait()
		if err := errors.Join(m.restUnused(ctx), m.sweepPreviews(ctx)); err != nil && ctx.Err() == nil {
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
		db, err = m.undoCutOff(ctx, db)
	}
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
	if still := (*runtime.ErrStillRunning)(nil); errors.As(err, &still) && !db.Initialized {
		err = errors.New(still.Error()) // what runs on never finished its first start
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
		if notice != "" {
			text += "; " + notice
		}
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
	var marked, unknown []string
	err = m.eachVolume(ctx, db.ID, func(name string, state runtime.VolumeState) error {
		switch state {
		case runtime.VolumeInitialized:
			marked = append(marked, name)
		case runtime.VolumeUnmarked:
			unknown = append(unknown, name)
		case runtime.VolumeMissing, runtime.VolumeReplaced:
		}
		return nil
	})
	if err != nil {
		return db, "", err
	}
	switch {
	case db.Initialized && (slices.Contains(marked, db.Volume) || (len(marked) == 0 && slices.Contains(unknown, db.Volume))):
		return db, "", nil
	case len(marked) == 1:
		db.Volume, db.Initialized = marked[0], true
		return db, "", errors.Join(m.Store.SetDatabaseVolume(db.ID, db.Volume), m.Store.SetDatabaseInitialized(db.ID))
	case len(marked) > 1:
		return db, "", fmt.Errorf("volumes %s all hold data of this database, and nothing says which is current; hanrel leaves that choice to you", strings.Join(marked, ", "))
	case db.Initialized:
		return db, "", fmt.Errorf("%w: %s; these are there, but none is known to hold it: %s", runtime.ErrVolumeMissing, db.Volume, strings.Join(names, ", "))
	case len(unknown) >= maxAside:
		return db, "", fmt.Errorf("its first start failed %d times; it does not try again while the volumes that left are there: %s. An owner can delete them (hanrel db delete-volume)", len(unknown), strings.Join(unknown, ", "))
	case !here:
		return db, "", nil
	}
	db.Volume = newVolume(db.ID)
	if err := m.Store.SetDatabaseVolume(db.ID, db.Volume); err != nil {
		return db, "", err
	}
	return db, "its first start did not finish, so it began again in a new volume; left as they are, until this database is deleted: " + strings.Join(unknown, ", "), nil
}

// eachVolume calls f with every volume of a database and its state.
func (m *Manager) eachVolume(ctx context.Context, id string, f func(name string, state runtime.VolumeState) error) error {
	names, err := m.volumes(ctx, id)
	if err != nil {
		return err
	}
	states, err := m.Runner.InspectVolumes(ctx, names)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		errs = append(errs, f(name, states[name]))
	}
	return errors.Join(errs...)
}

// OwnVolume reports whether name is one a volume of db can have.
func OwnVolume(db store.Database, name string) bool {
	return name == Container(db.ID) || strings.HasPrefix(name, Container(db.ID)+"-")
}

// volumes returns the names of every volume of a database.
func (m *Manager) volumes(ctx context.Context, id string) ([]string, error) {
	all, err := m.Runner.VolumeNames(ctx)
	return slices.DeleteFunc(slices.Clone(all), func(name string) bool {
		return !OwnVolume(store.Database{ID: id}, name)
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
			return err
		}
	}
	spec.NewVolume, spec.Project = !db.Initialized, p.Name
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
	return nil
}

// projectName is only a label for people: "" if it cannot be read.
func (m *Manager) projectName(id string) string {
	p, err := m.Store.ProjectByID(id)
	if err != nil {
		return ""
	}
	return p.Name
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
// ones set aside included. The one in use is removed nowhere else.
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
