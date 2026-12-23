package data

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// The Postgres a project's previews share, once it runs: its disk and its sleep.

const (
	// DefaultPreviewDisk is how much disk a preview server may use.
	DefaultPreviewDisk = 10 << 30
	// previewDiskFloor is what preview servers leave free on the box: filling it
	// would stop production. It is more than one can write between two checks.
	previewDiskFloor = 5 << 30

	diskEvery        = 10 * time.Second
	diskTimeout      = 30 * time.Second
	serverPauseAfter = 5 * time.Minute  // like a preview's containers
	serverHaltAfter  = 30 * time.Minute // since then no preview was awake
	serverGrace      = 10 * time.Second // to write a checkpoint
)

// diskScript prints what a directory uses and what is free on its disk, in KiB.
// Files may vanish while du looks, which is no error.
const diskScript = `du -sk "$1" 2>/dev/null; df -Pk "$1"`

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

// checkDisk measures a running preview server, and stops it if it uses more
// than it may or the box is low on disk: a full disk would stop production. The
// reason goes on record and is returned. Its databases stay, and every later
// start is measured again. The caller holds the server's lock.
func (m *Manager) checkDisk(ctx context.Context, id string) error {
	ps, err := m.Store.GetPreviewServer(id)
	if err != nil {
		return err
	}
	used, free, err := m.measure(ctx, ps)
	if err != nil {
		return fmt.Errorf("measure the preview database server: %w", err)
	}
	m.mu.Lock()
	if m.sizes == nil {
		m.sizes = map[string]int64{}
	}
	m.sizes[id] = used
	m.mu.Unlock()
	why := ""
	switch limit := m.previewDisk(); {
	case used > limit:
		why = fmt.Sprintf("the Postgres this project's previews share is stopped: it uses %.1f GiB of the %.1f GiB it may. Close previews that hold much data, or raise hanrel serve --preview-postgres-gb", gib(used), gib(limit))
	case free < previewDiskFloor:
		why = fmt.Sprintf("the Postgres this project's previews share is stopped: the box has %.1f GiB of disk left, and previews leave %.0f GiB for production", gib(free), gib(previewDiskFloor))
	}
	if why != ps.Error {
		if err := m.Store.SetPreviewServerError(id, why); err != nil {
			return err
		}
	}
	if why == "" {
		return nil
	}
	slog.Error("preview server stopped", "server", id, "project", ps.ProjectID, "why", why)
	return errors.Join(errors.New(why), m.haltServer(ctx, id, serverGrace))
}

func gib(n int64) float64 { return float64(n) / (1 << 30) }

func (m *Manager) measure(ctx context.Context, ps store.PreviewServer) (used, free int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, diskTimeout)
	defer cancel()
	var out bytes.Buffer
	if err := m.exec(ctx, Container(ps.ID), runtime.ExecSpec{Cmd: []string{"sh", "-c", diskScript, "sh", images[store.Postgres][ps.Version].volume}, Stdout: &out}); err != nil {
		return 0, 0, err
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	du, df := strings.Fields(lines[0]), strings.Fields(lines[len(lines)-1])
	if len(lines) < 3 || len(du) < 1 || len(df) < 4 {
		return 0, 0, errors.New("du and df gave an unexpected answer")
	}
	used, err = strconv.ParseInt(du[0], 10, 53)
	free, ferr := strconv.ParseInt(df[3], 10, 53)
	return used << 10, free << 10, errors.Join(err, ferr)
}

// runServers looks after the preview servers until Shutdown.
func (m *Manager) runServers(ctx context.Context) {
	t := time.NewTicker(diskEvery)
	defer t.Stop()
	for i := 1; ; i++ {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			m.CheckServers(ctx)
			if i%6 == 0 {
				m.SleepServers(ctx, now)
			}
			if i%60 == 0 { // what a teardown could not remove
				if err := m.sweepPreviews(ctx); err != nil && ctx.Err() == nil {
					slog.Error("drop the databases of closed previews", "err", err)
				}
			}
		}
	}
}

// CheckServers measures every preview server that runs. One that is being
// started or changed right now is measured by that, or the next time.
func (m *Manager) CheckServers(ctx context.Context) {
	servers, err := m.Store.PreviewServers()
	if err != nil {
		slog.Error("preview servers", "err", err)
		return
	}
	for _, ps := range servers {
		unlock, ok := m.tryLock(ps.ID)
		if !ok {
			continue
		}
		_, running, err := m.Runner.Inspect(ctx, Container(ps.ID))
		if err == nil && running && ps.Ready {
			err = m.checkDisk(ctx, ps.ID) // logs what it stops
		}
		unlock()
		if err != nil && ctx.Err() == nil {
			slog.Warn("preview server", "server", ps.ID, "err", err)
		}
	}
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
