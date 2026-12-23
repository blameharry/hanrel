package data

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// The Postgres a project's previews share, once it runs: its disk and its sleep.

const (
	// DefaultPreviewDisk is how much disk a preview server may use.
	DefaultPreviewDisk = 10 << 30

	diskEvery        = 10 * time.Second
	diskTimeout      = 5 * time.Second  // of one try, on a server that may be busy
	serverPauseAfter = 5 * time.Minute  // like a preview's containers
	serverHaltAfter  = 30 * time.Minute // since then no preview was awake
	serverGrace      = 10 * time.Second // to write a checkpoint
	reviveAfter      = 5 * time.Minute  // a server stopped for the disk stays down at least this long,
	reviveMost       = 4 * time.Hour    // and twice as long after each comeback that failed, up to this
)

// diskScript prints what a directory uses, in KiB. Files may vanish while it
// looks, which is no error.
const diskScript = `du -sk "$1" 2>/dev/null || true`

// PreviewServer is what the API shows of a preview server.
type PreviewServer struct {
	Version    string `json:"version"`
	SizeBytes  *int64 `json:"sizeBytes"` // as last measured; nil since hanrel started
	LimitBytes int64  `json:"limitBytes"`
	Error      string `json:"error"` // why hanrel stopped it
}

// PreviewServers lists a project's.
func (m *Manager) PreviewServers(projectID string) ([]PreviewServer, error) {
	all, err := m.Store.PreviewServers()
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []PreviewServer{}
	for _, ps := range all {
		if ps.ProjectID != projectID {
			continue
		}
		x := PreviewServer{Version: ps.Version, LimitBytes: m.previewDisk(), Error: ps.Error}
		if n, ok := m.sizes[ps.ID]; ok {
			x.SizeBytes = &n
		}
		out = append(out, x)
	}
	return out, nil
}

func (m *Manager) previewDisk() int64 {
	if m.PreviewDisk == 0 {
		return DefaultPreviewDisk
	}
	return m.PreviewDisk
}

// checkDisk stops a running preview server if the box is low on disk, if it uses
// more than it may, or if that cannot be told: a full disk would stop
// production. The reason goes on record and is returned. Its databases stay, and
// every later start is checked again. The caller holds the server's lock.
func (m *Manager) checkDisk(ctx context.Context, id string) error {
	ps, err := m.Store.GetPreviewServer(id)
	if err != nil {
		return err
	}
	if why := m.lowDisk(false); why != "" {
		return m.stopServer(ctx, ps, why)
	}
	// It runs in the server's container, where a preview can be in its way.
	used, err := m.measure(ctx, ps)
	if err != nil && ctx.Err() == nil {
		used, err = m.measure(ctx, ps)
	}
	switch limit := m.previewDisk(); {
	case ctx.Err() != nil:
		return ctx.Err() // whoever asked gave up, which says nothing of the server
	case err != nil:
		slog.Warn("measure a preview server", "server", id, "err", err)
		return m.stopServer(ctx, ps, fmt.Sprintf("the Postgres this project's previews share is stopped: how much disk it uses could not be measured, so it cannot be held to %.1f GiB. A preview with very many tables, or one that keeps the server busy, can be the cause", gib(limit)))
	case used > limit:
		m.setSize(id, used)
		return m.stopServer(ctx, ps, fmt.Sprintf("the Postgres this project's previews share is stopped: it uses %.1f GiB of the %.1f GiB it may. Close previews that hold much data, or raise hanrel serve --preview-postgres-gb", gib(used), gib(limit)))
	}
	m.setSize(id, used)
	m.passed(id)
	if ps.Error != "" {
		return m.Store.SetPreviewServerError(id, "")
	}
	return nil
}

// FreeDisk is what is free where Docker keeps volumes and where hanrel keeps its
// own data: the lesser of each.
func (m *Manager) FreeDisk() (deploy.DiskSpace, error) {
	var least deploy.DiskSpace
	for i, path := range []string{cmp.Or(m.VolumesDir, m.DataDir), m.DataDir} {
		left, err := m.space(path)
		// A rootful Docker's directory is closed to others, and Docker Desktop's is
		// on another machine: what holds it is the best there is.
		for (errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist)) && path != filepath.Dir(path) {
			path = filepath.Dir(path)
			left, err = m.space(path)
		}
		if err != nil {
			return deploy.DiskSpace{}, err
		}
		if i == 0 {
			least = left
			continue
		}
		least.Free = min(least.Free, left.Free)
		if left.InodesTotal > 0 && (least.InodesTotal == 0 || left.Inodes*(least.InodesTotal/100) < least.Inodes*(left.InodesTotal/100)) {
			least.Inodes, least.InodesTotal = left.Inodes, left.InodesTotal
		}
	}
	return least, nil
}

func (m *Manager) space(path string) (deploy.DiskSpace, error) {
	if m.Free != nil {
		n, err := m.Free(path)
		return deploy.DiskSpace{Free: n}, err
	}
	return freeSpace(path)
}

// lowDisk says why no preview server may run now, "" if there is enough disk
// left. It asks the file system and no container, so no preview can delay it.
// One that runs stops under the floor. Whether one may start is what decides for
// previews themselves (DiskLow), so that the two never disagree.
func (m *Manager) lowDisk(start bool) string {
	left, err := m.FreeDisk()
	switch {
	case err != nil:
		return "the Postgres this project's previews share is stopped: how much disk the box has left could not be read: " + err.Error()
	case left.Low(deploy.DiskFloor, false):
		return fmt.Sprintf("the Postgres this project's previews share is stopped: the box has %s left, and previews leave %.0f GiB and a tenth of its inodes for production", left, gib(deploy.DiskFloor))
	case start && m.DiskLow != nil && m.DiskLow(), start && m.DiskLow == nil && left.Low(deploy.DiskFloor, true):
		return fmt.Sprintf("the Postgres this project's previews share is stopped: the box was low on disk, and previews wait until %.0f GiB are free", gib(deploy.DiskEnough))
	}
	return ""
}

// stopServer stops a server for the reason why, which it records and returns.
func (m *Manager) stopServer(ctx context.Context, ps store.PreviewServer, why string) error {
	slog.Error("preview server stopped", "server", ps.ID, "project", ps.ProjectID, "why", why)
	m.holdBack(ps.ID)
	return errors.Join(errors.New(why), m.Store.SetPreviewServerError(ps.ID, why), m.haltServer(ctx, ps.ID, serverGrace))
}

// comeback is when a server that was stopped, or did not start, may be started
// again without anyone asking for it.
type comeback struct {
	next time.Time
	wait time.Duration
	good time.Time // the first check it passed since; zero before that
}

func (m *Manager) now() time.Time {
	if m.clock != nil {
		return m.clock()
	}
	return time.Now()
}

// holdBack notes that a server was stopped or did not start.
func (m *Manager) holdBack(id string) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.backs == nil {
		m.backs = map[string]comeback{}
	}
	wait := min(max(reviveAfter, 2*m.backs[id].wait), reviveMost)
	m.backs[id] = comeback{next: now.Add(wait), wait: wait}
}

// passed notes that a server passed its check. Only one that still does some
// minutes later, with its previews at work, starts over with a short wait.
func (m *Manager) passed(id string) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.backs[id]
	switch {
	case !ok:
	case b.good.IsZero():
		b.good = now
		m.backs[id] = b
	case now.Sub(b.good) >= reviveAfter:
		delete(m.backs, id)
	}
}

func (m *Manager) setSize(id string, used int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sizes == nil {
		m.sizes = map[string]int64{}
	}
	m.sizes[id] = used
}

func gib(n int64) float64 { return float64(n) / (1 << 30) }

func (m *Manager) measure(ctx context.Context, ps store.PreviewServer) (used int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, diskTimeout)
	defer cancel()
	var out bytes.Buffer
	if err := m.exec(ctx, Container(ps.ID), runtime.ExecSpec{Cmd: []string{"sh", "-c", diskScript, "sh", images[store.Postgres][ps.Version].volume}, Stdout: &out}); err != nil {
		return 0, err
	}
	kib, _, _ := strings.Cut(out.String(), "\t")
	used, err = strconv.ParseInt(kib, 10, 53)
	return used << 10, err
}

// runServers looks after the preview servers until Shutdown. Nothing it starts
// holds up the next check.
func (m *Manager) runServers(ctx context.Context) {
	t := time.NewTicker(diskEvery)
	defer t.Stop()
	for i := 1; ; i++ {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			m.CheckServers()
			if i%6 == 0 {
				m.once("reconcile", func(ctx context.Context) { m.Reconcile(ctx, now) })
				m.once("sleep preview servers", func(ctx context.Context) { m.SleepServers(ctx, now) })
				m.ReviveServers()
			}
			if i%60 == 0 { // what a teardown could not remove
				m.once("sweep previews", func(ctx context.Context) {
					if err := m.sweepPreviews(ctx); err != nil && ctx.Err() == nil {
						slog.Error("drop the databases of closed previews", "err", err)
					}
				})
			}
		}
	}
}

// CheckServers checks the disk of every preview server that runs, side by side
// in the background: one that is slow to answer delays no other.
func (m *Manager) CheckServers() {
	servers, err := m.Store.PreviewServers()
	if err != nil {
		slog.Error("preview servers", "err", err)
		return
	}
	for _, ps := range servers {
		m.once("disk of "+ps.ID, func(ctx context.Context) {
			if err := m.checkServer(ctx, ps); err != nil && ctx.Err() == nil {
				slog.Warn("preview server", "server", ps.ID, "err", err)
			}
		})
	}
}

func (m *Manager) checkServer(ctx context.Context, ps store.PreviewServer) error {
	_, running, err := m.Runner.Inspect(ctx, Container(ps.ID))
	if err != nil || !running || !ps.Ready {
		return err
	}
	if why := m.lowDisk(false); why != "" {
		return m.stopServer(ctx, ps, why) // whatever is at work on it: production comes first
	}
	unlock, ok := m.tryLock(ps.ID)
	if !ok {
		return nil // being started or changed: the next time
	}
	defer unlock()
	return m.checkDisk(ctx, ps.ID)
}

// ReviveServers starts, in the background, a server that was stopped for the
// disk and that an awake preview needs, once there is room: it gets no other
// wake. It is checked again as it starts, and stopped if nothing got better.
// One at most each time: a low disk stops the servers of all projects at once,
// and only after a while does the box show what each takes when it is back.
func (m *Manager) ReviveServers() {
	m.once("revive preview servers", func(ctx context.Context) {
		servers, err := m.Store.PreviewServers()
		if err != nil {
			slog.Error("preview servers", "err", err)
			return
		}
		for _, ps := range servers {
			if ps.Error == "" {
				continue
			}
			tried, err := m.reviveServer(ctx, ps)
			if err != nil && ctx.Err() == nil {
				slog.Warn("start a preview server again", "server", ps.ID, "err", err)
			}
			if tried {
				return
			}
		}
	})
}

// reviveServer reports whether it tried to start ps.
func (m *Manager) reviveServer(ctx context.Context, ps store.PreviewServer) (tried bool, err error) {
	m.mu.Lock()
	next, size := m.backs[ps.ID].next, m.sizes[ps.ID] // zero since hanrel started: worth a try
	m.mu.Unlock()
	if m.now().Before(next) || size > m.previewDisk() || m.lowDisk(true) != "" || (m.MemoryFree != nil && !m.MemoryFree()) {
		return false, nil
	}
	if needed, err := m.needed(ps); err != nil || !needed {
		return false, err // a wake or a push starts it
	}
	unlock, ok := m.tryLock(ps.ID)
	if !ok {
		return false, nil // somebody is starting it
	}
	defer unlock()
	if err := m.startServer(ctx, ps.ID); err != nil {
		if ctx.Err() == nil {
			m.holdBack(ps.ID)
		}
		return true, err
	}
	if err := m.checkDisk(ctx, ps.ID); err != nil {
		return true, err // stopServer held it back
	}
	m.touchServer(ps.ID)
	return true, m.connectServer(ctx, ps.ID, "")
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

func (m *Manager) setIdle(id string, idle bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.idle == nil {
		m.idle = map[string]bool{}
	}
	m.idle[id] = idle
}

// haltServer stops a server and keeps it. The caller holds its lock.
func (m *Manager) haltServer(ctx context.Context, id string, grace time.Duration) error {
	err := m.Runner.Halt(ctx, Container(id), grace)
	if err == nil {
		m.setIdle(id, true)
	}
	return err
}

// needed reports whether an awake preview has a database on a server.
func (m *Manager) needed(ps store.PreviewServer) (bool, error) {
	on, err := m.Store.ServerDatabases(ps.ID)
	if err != nil {
		return true, err
	}
	for _, p := range on {
		if m.Awake == nil || m.Awake(ps.ProjectID, p.PreviewID) {
			return true, nil
		}
	}
	return false, nil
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
	unlock, ok := m.tryLock(ps.ID)
	if !ok {
		return nil // in use right now
	}
	defer unlock()
	if needed, err := m.needed(ps); err != nil || needed {
		m.touchServer(ps.ID)
		return err
	}
	m.mu.Lock()
	last, seen := m.used[ps.ID]
	m.mu.Unlock()
	switch idle := now.Sub(last); {
	case !seen: // since hanrel started
		m.touchServer(ps.ID)
		return nil
	case idle >= serverHaltAfter:
		return m.haltServer(ctx, ps.ID, serverGrace)
	case idle >= serverPauseAfter:
		return m.Runner.Pause(ctx, Container(ps.ID))
	}
	return nil
}

// StopIdleServers stops every preview server that no awake preview uses, paused
// or not, and reports whether there was one (deploy.Deployer.StopIdle): memory
// is short. It waits for no lock.
func (m *Manager) StopIdleServers(ctx context.Context) bool {
	servers, err := m.Store.PreviewServers()
	if err != nil {
		slog.Error("preview servers", "err", err)
		return false
	}
	var stopped atomic.Bool
	var wg sync.WaitGroup
	for _, ps := range servers {
		m.mu.Lock()
		idle := m.idle[ps.ID]
		m.mu.Unlock()
		if idle {
			continue
		}
		wg.Go(func() { // side by side: a visitor of production is waiting
			unlock, ok := m.tryLock(ps.ID)
			if !ok {
				return
			}
			defer unlock()
			if needed, err := m.needed(ps); err != nil || needed {
				return
			}
			if err := m.haltServer(ctx, ps.ID, time.Second); err != nil {
				slog.Warn("stop an idle preview server", "server", ps.ID, "err", err)
				return
			}
			stopped.Store(true)
		})
	}
	wg.Wait()
	return stopped.Load()
}
