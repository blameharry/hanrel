package data

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/blameharry/hanrel/internal/s3"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

const (
	backupHour     = 3 // UTC
	dumpTimeout    = 3 * time.Hour
	copyTimeout    = 2 * time.Hour
	restoreTimeout = 12 * time.Hour // the index builds of a large database
	retryScheduled = time.Hour
	keepFailedFor  = 7 * 24 * time.Hour
)

// ErrVersion refuses to restore a backup into an engine or an older major
// version that cannot read it.
var ErrVersion = errors.New("the backup is of another engine or of a newer major version than the database")

// errUnchanged marks a failed restore that left the database as it was.
type errUnchanged struct{ error }

func (m *Manager) backupDir() string            { return filepath.Join(m.DataDir, "backups") }
func (m *Manager) backupPath(id string) string  { return filepath.Join(m.backupDir(), id) }
func (m *Manager) partialPath(id string) string { return m.backupPath(id) + ".partial" }

// Backup records a manual backup and takes it in the background.
func (m *Manager) Backup(by store.Actor, db store.Database) (store.Backup, error) {
	b, err := m.Store.RequestBackup(by, db)
	if err != nil {
		return store.Backup{}, err
	}
	m.background(func(ctx context.Context) {
		unlock := m.lock(db.ID)
		b, err := m.dump(ctx, b)
		unlock()
		if err == nil {
			m.copyOut(ctx, b)
		}
	})
	return b, nil
}

// dump takes the backup b records and records how it ended. The caller holds
// the database's lock, so the container is neither replaced nor restored into
// meanwhile. The row is read under it: the database may have been deleted.
func (m *Manager) dump(ctx context.Context, b store.Backup) (store.Backup, error) {
	err := func() error {
		db, err := m.Store.GetDatabase(b.ProjectID, b.DatabaseID)
		if err != nil {
			return err
		}
		raw, err := secrets.Open(m.Key, db.Password)
		if err != nil {
			return fmt.Errorf("password: %w", err)
		}
		if err := m.room(2 * m.lastSize(db)); err != nil {
			return err
		}
		wctx, p, stop := m.watch(ctx, dumpTimeout)
		defer stop()
		if b.Settings, err = m.settings(ctx, db); err != nil {
			return fmt.Errorf("read the database's settings: %w", err)
		}
		b.Size, b.SHA256, err = m.writeBackup(b.ID, func(w io.Writer) error {
			spec := dumpCommand(db, string(raw))
			spec.Stdout = movingWriter{w, p}
			return cause(wctx, m.exec(wctx, Container(db.ID), spec))
		})
		if err != nil {
			return errors.New(redact(err.Error(), string(raw)))
		}
		return nil
	}()
	b.Status, b.Local = store.BackupDone, err == nil
	if err != nil {
		b.Status, b.Error = store.BackupFailed, err.Error()
		slog.Error("back up database", "database", b.DatabaseID, "backup", b.ID, "err", err)
	}
	if ferr := m.Store.FinishBackup(b); ferr != nil {
		return b, errors.Join(err, ferr)
	}
	return b, err
}

// lastSize is the size of db's newest good backup, what the next is likely to
// need.
func (m *Manager) lastSize(db store.Database) int64 {
	all, err := m.Store.ListBackups(db.ProjectID, db.ID)
	if err != nil {
		return 0
	}
	for _, b := range all {
		if b.Status == store.BackupDone {
			return b.Size
		}
	}
	return 0
}

// writeBackup makes the file of backup id from what fill writes. The file gets
// its name only once it is complete and on disk.
func (m *Manager) writeBackup(id string, fill func(io.Writer) error) (size int64, sum string, err error) {
	if err := os.MkdirAll(m.backupDir(), 0o700); err != nil {
		return 0, "", err
	}
	partial := m.partialPath(id)
	f, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // path is DataDir plus a store generated ID
	if err != nil {
		return 0, "", err
	}
	w := &hashing{w: f, h: sha256.New()}
	err = fill(w)
	if err == nil && w.n == 0 {
		err = errors.New("the dump is empty")
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(partial, m.backupPath(id))
	}
	if err != nil {
		_ = os.Remove(partial) // best effort; Restore clears leftovers too
		return 0, "", err
	}
	if d, err := os.Open(m.backupDir()); err == nil { // the rename itself, on disk
		_ = d.Sync()
		_ = d.Close()
	}
	return w.n, hex.EncodeToString(w.h.Sum(nil)), nil
}

// hashing counts and hashes what passes through it.
type hashing struct {
	w io.Writer
	h hash.Hash
	n int64
}

func (h *hashing) Write(p []byte) (int, error) {
	n, err := h.w.Write(p)
	_, _ = h.h.Write(p[:n]) // never fails
	h.n += int64(n)
	return n, err
}

// bucket is the client of a project's backup target, or ErrNotFound.
func (m *Manager) bucket(projectID string) (s3.Client, error) {
	t, err := m.Store.GetBackupTarget(projectID)
	if err != nil {
		return s3.Client{}, err
	}
	secret, err := secrets.Open(m.Key, t.Secret)
	if err != nil {
		return s3.Client{}, fmt.Errorf("bucket secret: %w", err)
	}
	return m.client(s3.Target{Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket, Prefix: t.Prefix, AccessKey: t.AccessKey, SecretKey: string(secret)}), nil
}

func (m *Manager) client(t s3.Target) s3.Client {
	c := s3.Client{Target: t, HTTP: m.HTTP}
	if c.HTTP == nil {
		c.HTTP = s3.HTTPClient()
	}
	return c
}

// copyOut copies a finished backup to the project's bucket, if it has one. A
// copy that fails leaves the local backup good, with the reason on record.
func (m *Manager) copyOut(ctx context.Context, b store.Backup) {
	c, err := m.bucket(b.ProjectID)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	url := ""
	if err == nil {
		url = c.Target.URL(b.DatabaseName + "-" + b.DatabaseID + "/" + b.StartedAt.UTC().Format("20060102T150405Z") + "-" + b.ID)
		err = m.upload(ctx, c, url, b)
	}
	text := ""
	if err != nil {
		url, text = "", "the copy to the bucket failed: "+err.Error()
		slog.Error("copy backup", "backup", b.ID, "err", err)
	}
	if err := m.Store.RecordCopy(b.ID, url, text); err != nil {
		slog.Error("record backup copy", "backup", b.ID, "err", err)
		if errors.Is(err, store.ErrNotFound) && url != "" { // deleted meanwhile
			if err := c.Delete(ctx, url); err != nil {
				slog.Error("remove the copy of a deleted backup", "url", url, "err", err)
			}
		}
	}
}

func (m *Manager) upload(ctx context.Context, c s3.Client, url string, b store.Backup) error {
	ctx, p, stop := m.watch(ctx, copyTimeout)
	defer stop()
	f, err := os.Open(m.backupPath(b.ID)) //nolint:gosec // path is DataDir plus a store generated ID
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // read only
	return cause(ctx, c.Put(ctx, url, movingReader{f, p}, b.Size, b.SHA256))
}

// SetTarget checks that the bucket takes and gives up an object, then stores
// it as the project's backup target.
func (m *Manager) SetTarget(ctx context.Context, by store.Actor, projectID string, t s3.Target) error {
	if err := t.Validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c, body := m.client(t), []byte("hanrel checks that it can write backups here\n")
	sum := sha256.Sum256(body)
	url := t.URL("hanrel-check")
	err := c.Put(ctx, url, bytes.NewReader(body), int64(len(body)), hex.EncodeToString(sum[:]))
	if err == nil {
		err = c.Delete(ctx, url)
	}
	if err != nil {
		return &TargetError{err}
	}
	return m.Store.SetBackupTarget(by, m.Key, store.BackupTarget{ProjectID: projectID, Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket, Prefix: t.Prefix, AccessKey: t.AccessKey}, t.SecretKey)
}

// TargetError is a bucket that could not be written to and cleaned up.
type TargetError struct{ error }

// open returns the verified contents of a backup as a file, and a func that
// closes it: from this box or, if the file there is lost or damaged, from its
// copy in the bucket. Nothing is restored from a file whose size or hash is
// not the recorded one.
func (m *Manager) open(ctx context.Context, b store.Backup) (*os.File, func(), error) {
	err := errors.New("the backup has no file")
	if b.Local {
		f, done, lerr := verified(m.backupPath(b.ID), b)
		if lerr == nil {
			return f, done, nil
		}
		err = lerr
		if errors.Is(lerr, os.ErrNotExist) {
			err = errors.New("the backup's file is gone from this box")
		}
	}
	if b.Remote == "" {
		return nil, nil, err
	}
	path, rerr := m.fetch(ctx, b)
	if rerr != nil {
		return nil, nil, fmt.Errorf("%w; its copy in the bucket: %w", err, rerr)
	}
	f, done, rerr := verified(path, b)
	if rerr != nil {
		_ = os.Remove(path)
		return nil, nil, fmt.Errorf("%w; its copy in the bucket: %w", err, rerr)
	}
	return f, func() { done(); _ = os.Remove(path) }, nil
}

// fetch downloads a backup's copy, under a name of its own: the row keeps
// saying where the backup is.
func (m *Manager) fetch(ctx context.Context, b store.Backup) (string, error) {
	c, err := m.bucket(b.ProjectID)
	if errors.Is(err, store.ErrNotFound) {
		return "", errors.New("the project has no bucket configured now")
	}
	if err != nil {
		return "", err
	}
	if err := m.room(b.Size); err != nil {
		return "", err
	}
	ctx, p, stop := m.watch(ctx, copyTimeout)
	defer stop()
	body, err := c.Get(ctx, b.Remote)
	if err != nil {
		return "", cause(ctx, err)
	}
	defer func() { _ = body.Close() }()
	name := b.ID + "-" + newName() + fetchedSuffix // two restores may fetch one backup
	_, _, err = m.writeBackup(name, func(w io.Writer) error {
		_, err := io.Copy(w, io.LimitReader(movingReader{body, p}, b.Size+1))
		return err
	})
	return m.backupPath(name), cause(ctx, err)
}

const fetchedSuffix = "-fetched"

// verified opens path if it holds exactly what b recorded.
func verified(path string, b store.Backup) (*os.File, func(), error) {
	f, err := os.Open(path) //nolint:gosec // path is DataDir plus a store generated ID
	if err != nil {
		return nil, nil, err
	}
	w := &hashing{w: io.Discard, h: sha256.New()}
	_, err = io.Copy(w, f)
	if err == nil && (w.n != b.Size || hex.EncodeToString(w.h.Sum(nil)) != b.SHA256) {
		err = errors.New("the backup file is damaged: its size or SHA-256 is not the recorded one")
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = f.Close() // read only
		return nil, nil, err
	}
	return f, func() { _ = f.Close() }, nil
}

// restorable checks that a database of engine and version can read b.
func restorable(b store.Backup, engine, version string) error {
	from, err1 := strconv.Atoi(b.Version)
	to, err2 := strconv.Atoi(version)
	if b.Engine != engine || err1 != nil || err2 != nil || from > to {
		return ErrVersion
	}
	return nil
}

// DeleteBackup deletes a backup's file, its copy in the bucket and its row.
func (m *Manager) DeleteBackup(ctx context.Context, by store.Actor, b store.Backup) error {
	if err := m.Store.ClaimBackupDeletion(&by, b); err != nil {
		return err
	}
	return m.dropBackup(ctx, b)
}

// ForgetBackup is DeleteBackup, but leaves the copy in the bucket where it is:
// for a bucket that is gone or takes the key no more.
func (m *Manager) ForgetBackup(ctx context.Context, by store.Actor, b store.Backup) error {
	if err := m.Store.ClaimBackupDeletion(&by, b); err != nil {
		return err
	}
	b.Remote = ""
	return m.dropBackup(ctx, b)
}

// dropBackup deletes a backup its caller has claimed. It removes the copy
// first and the row last, so whatever fails is still on record and can be
// tried again.
func (m *Manager) dropBackup(ctx context.Context, b store.Backup) error {
	if b.Remote != "" {
		c, err := m.bucket(b.ProjectID)
		if err == nil {
			err = c.Delete(ctx, b.Remote)
		}
		if err != nil {
			return &TargetError{fmt.Errorf("delete the copy %s: %w", b.Remote, err)}
		}
	}
	if err := os.Remove(m.backupPath(b.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return m.Store.DeleteBackup(b.ID)
}

// cleanBackups fails the backups a restart cut off and removes their files.
// Call it before any backup starts.
func (m *Manager) cleanBackups() error {
	running, err := m.Store.RunningBackups()
	if err != nil {
		return err
	}
	for _, b := range running {
		b.Status, b.Error = store.BackupFailed, "interrupted by restart"
		_ = os.Remove(m.backupPath(b.ID)) // complete, but its hash was never recorded
		if err := m.Store.FinishBackup(b); err != nil {
			return err
		}
	}
	for _, pattern := range []string{"*.partial", "*" + fetchedSuffix} {
		left, err := filepath.Glob(filepath.Join(m.backupDir(), pattern))
		if err != nil {
			return err
		}
		for _, path := range left {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	return nil
}

// StartSchedule takes the nightly backups until Shutdown. A night missed while
// hanrel was down is made up when it is back. Call it after Restore.
func (m *Manager) StartSchedule() { m.background(m.runSchedule) }

// StartServers looks after the preview servers until Shutdown. Call it after
// Restore.
func (m *Manager) StartServers() { m.background(m.runServers) }

func (m *Manager) runSchedule(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		m.scheduled(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// dumpSlots bounds how many scheduled dumps run at once. One that hangs gives
// its slot back after Stall.
const dumpSlots = 4

// scheduled starts the backup of every database that is due, each on its own:
// one that is slow, stuck or broken holds up no other. Copies to a bucket run
// apart from the dumps, one project at a time each.
func (m *Manager) scheduled(at time.Time) {
	dbs, err := m.Store.ListDatabases("")
	if err != nil {
		slog.Error("scheduled backups", "err", err)
		return
	}
	for _, db := range dbs {
		m.once("backup "+db.ID, func(ctx context.Context) { m.scheduledBackup(ctx, db, at) })
	}
	// Those whose copy failed or was cut off in the last day.
	missing, err := m.Store.UncopiedBackups(at.Add(-24 * time.Hour))
	if err != nil {
		slog.Error("copy backups", "err", err)
		return
	}
	byProject := map[string][]store.Backup{}
	for _, b := range missing {
		byProject[b.ProjectID] = append(byProject[b.ProjectID], b)
	}
	for id, bs := range byProject {
		m.once("copies "+id, func(ctx context.Context) {
			for _, b := range bs {
				if ctx.Err() == nil {
					m.copyOut(ctx, b)
				}
			}
		})
	}
}

func (m *Manager) scheduledBackup(ctx context.Context, db store.Database, at time.Time) {
	all, err := m.Store.ListBackups(db.ProjectID, db.ID)
	if err != nil {
		slog.Error("scheduled backups", "database", db.ID, "err", err)
		return
	}
	if !due(db, all, at) {
		return
	}
	defer m.prune(ctx, db, at)
	if db.Status != store.DBAvailable { // on record, so nobody finds out from a missing backup
		b, err := m.Store.CreateBackup(db, store.BackupScheduled)
		if err == nil {
			b.Status, b.Error = store.BackupFailed, "not taken: the database is "+db.Status
			err = m.Store.FinishBackup(b)
		}
		slog.Error("scheduled backup not taken", "database", db.ID, "name", db.Name, "status", db.Status, "err", err)
		return
	}
	select {
	case m.slots() <- struct{}{}:
	case <-ctx.Done():
		return
	}
	unlock := m.lock(db.ID)
	b, err := m.Store.CreateBackup(db, store.BackupScheduled)
	if err == nil {
		b, err = m.dump(ctx, b)
	}
	unlock()
	<-m.slots()
	if err == nil {
		m.once("copy "+b.ID, func(ctx context.Context) { m.copyOut(ctx, b) })
	}
}

func (m *Manager) slots() chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dumps == nil {
		m.dumps = make(chan struct{}, dumpSlots)
	}
	return m.dumps
}

// due reports whether db still needs the scheduled backup of the last
// backupHour before at.
func due(db store.Database, all []store.Backup, at time.Time) bool {
	at = at.UTC()
	night := time.Date(at.Year(), at.Month(), at.Day(), backupHour, 0, 0, 0, time.UTC)
	if at.Before(night) {
		night = night.AddDate(0, 0, -1)
	}
	if db.Status == store.DBDeleting || db.Status == store.DBCreating || db.CreatedAt.After(night) {
		return false
	}
	for _, b := range all {
		if b.Kind != store.BackupScheduled || b.StartedAt.Before(night) {
			continue
		}
		if b.Status != store.BackupFailed || at.Sub(b.StartedAt) < retryScheduled {
			return false
		}
	}
	return true
}

// prune deletes db's oldest scheduled and before a restore backups beyond the
// number to keep of each, and failed ones after a week. Manual and final ones
// stay until someone deletes them.
func (m *Manager) prune(ctx context.Context, db store.Database, at time.Time) {
	all, err := m.Store.ListBackups(db.ProjectID, db.ID)
	if err != nil {
		slog.Error("prune backups", "database", db.ID, "err", err)
		return
	}
	for _, b := range expired(all, db.Config.Backups, at) {
		err := m.Store.ClaimBackupDeletion(nil, b)
		if errors.Is(err, store.ErrBusy) {
			continue // a restore waits for it; the next night comes back to it
		}
		if err == nil {
			err = m.dropBackup(ctx, b)
		}
		if err != nil {
			slog.Warn("prune backup", "backup", b.ID, "err", err)
		}
	}
}

// expired picks from a database's backups, newest first, those prune deletes.
func expired(all []store.Backup, keep int64, at time.Time) []store.Backup {
	if keep == 0 {
		keep = store.DefaultBackups
	}
	var out []store.Backup
	kept := map[string]int64{}
	for _, b := range all {
		switch {
		case b.Status == store.BackupFailed && at.Sub(b.StartedAt) > keepFailedFor:
			out = append(out, b)
		case b.Status != store.BackupDone || (b.Kind != store.BackupScheduled && b.Kind != store.BackupRestore):
		default:
			if kept[b.Kind]++; kept[b.Kind] > keep {
				out = append(out, b)
			}
		}
	}
	return out
}
