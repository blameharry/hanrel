package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

// What previews and builds leave free on the box's disk. Docker cannot hold a
// container, a volume or a build to a size here (docs/privileges.md, Disk), and
// a full disk stops production's databases and hanrel's own. So free space is
// watched, and below the floor whatever is not production makes way.

const (
	// DiskFloor is more than one container is likely to write between two looks.
	DiskFloor = 5 << 30
	// DiskEnough is when previews and builds go on: a fifth more, so that nothing
	// stops and starts around the floor.
	DiskEnough = DiskFloor + DiskFloor/5
	// A preview that comes back by itself (its worker does, without a visitor)
	// after it was stopped for the disk waits this long, and twice as long each
	// time it did not last, like the previews' Postgres (data.reviveAfter).
	diskBack     = 5 * time.Minute
	diskBackMost = 4 * time.Hour

	diskEvery  = time.Second // a look is one statfs
	sizesLimit = 5 * time.Second

	maxBuildLog   = 10 << 20 // like a cron run's
	keepBuildLogs = 50       // of one service, in production or in one preview
)

// ErrDiskLow is all a team sees of a disk that is nearly full: a whole
// sentence, shown as it is.
var ErrDiskLow = errors.New("Deploys are paused because this server is low on disk space. Ask the server owner to free some.") //nolint:staticcheck // ST1005: not wrapped, shown to users

// writer is a build, or a preview's deploy or cron run, that is cancelled when
// the disk runs low.
type writer struct {
	preview bool
	cancel  context.CancelCauseFunc
}

type diskState struct {
	mu      sync.Mutex
	low     bool
	writers map[*writer]bool
}

// DiskStatus is the box's free disk space. Detail is for the box owner, "" if
// it is not low.
type DiskStatus struct {
	Low         bool
	Unknown     bool // Free could not be read, which counts as low
	Free, Floor uint64
	Detail      string
}

// Disk looks at the free disk space now. Low lasts until a fifth more than the
// floor is free, so that previews do not come and go around it. ok is false
// without a DiskFree.
func (d *Deployer) Disk() (s DiskStatus, ok bool) {
	if d.DiskFree == nil {
		return DiskStatus{}, false
	}
	s.Floor = cmp.Or(d.DiskFloor, DiskFloor)
	enough := s.Floor + s.Floor/5
	free, err := d.DiskFree()
	s.Free, s.Unknown = free, err != nil
	d.disk.mu.Lock()
	was := d.disk.low
	s.Low = err != nil || free < s.Floor || (was && free < enough)
	d.disk.low = s.Low
	d.disk.mu.Unlock()
	switch {
	case err != nil: // closed: what cannot be read may be full
		s.Detail = "How much disk space this server has left could not be read (" + err.Error() + "), so builds are refused and previews are stopped."
	case s.Low:
		s.Detail = fmt.Sprintf("This server has %s of disk space left, and hanrel keeps %s free for production. Builds are refused and previews are stopped until %s are free. Make the disk larger, or remove what you do not need.", size(free), size(s.Floor), size(enough))
	}
	if s.Low && !was {
		slog.Error("disk space is low: builds are refused and previews are stopped, production goes on", "detail", s.Detail)
	} else if was && !s.Low {
		slog.Info("there is enough disk space again: builds and previews go on", "free", size(free))
	}
	return s, true
}

func size(n uint64) string {
	if n < 1<<30 {
		return fmt.Sprintf("%.0f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
}

// DiskLow reports whether previews and builds have to wait for disk space.
func (d *Deployer) DiskLow() bool {
	s, _ := d.Disk()
	return s.Low
}

// diskFor refuses a start in a preview while the disk is low.
func (d *Deployer) diskFor(previewID string) error {
	if previewID != "" && d.DiskLow() {
		return ErrDiskLow
	}
	return nil
}

// writes returns a context that ends, with the cause ErrDiskLow, if what runs
// under it has to stop for the disk, and its release.
func (d *Deployer) writes(ctx context.Context, preview bool) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	w := &writer{preview: preview, cancel: cancel}
	d.disk.mu.Lock()
	defer d.disk.mu.Unlock()
	if d.disk.writers == nil {
		d.disk.writers = map[*writer]bool{}
	}
	d.disk.writers[w] = true
	return ctx, func() {
		d.disk.mu.Lock()
		delete(d.disk.writers, w)
		d.disk.mu.Unlock()
		cancel(nil)
	}
}

// cutOff reports whether ctx, of writes, ended for the disk.
func cutOff(ctx context.Context) bool { return errors.Is(context.Cause(ctx), ErrDiskLow) }

// RunDisk watches the disk until WaitDrains is called.
func (d *Deployer) RunDisk() {
	if d.DiskFree == nil {
		return
	}
	d.tracked(func(ctx context.Context) {
		t := time.NewTicker(diskEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				d.CheckDisk(ctx)
			}
		}
	})
}

// CheckDisk is one look. If the disk is low it cancels what previews build, run
// and deploy, and below half the floor production's builds too, never an app of
// production. Then it stops previews, and removes their containers with what
// those wrote, until enough is free: first those that sleep, then the ones that
// wrote the most.
func (d *Deployer) CheckDisk(ctx context.Context) {
	s, ok := d.Disk()
	if !ok || !s.Low {
		return
	}
	d.disk.mu.Lock()
	for w := range d.disk.writers {
		if w.preview || s.Free < s.Floor/2 {
			w.cancel(ErrDiskLow)
		}
	}
	d.disk.mu.Unlock()
	keys, err := d.previewGroups()
	if err != nil {
		slog.Error("stop previews for disk space", "err", err)
		return
	}
	d.mu.Lock()
	for k, cancel := range d.wakes {
		if k.previewID != "" {
			cancel()
		}
	}
	d.mu.Unlock()
	type big struct {
		victim
		size int64
	}
	var victims []big
	var sizes map[string]int64
	for _, k := range keys {
		g := d.group(k)
		if !g.mu.TryLock() {
			continue // the next look, a second from now
		}
		v, ok := d.victim(k, g, true)
		ms, err := d.members(k)
		g.mu.Unlock()
		if !ok || err != nil {
			continue
		}
		b := big{victim: v}
		if v.rank > 0 {
			if sizes == nil {
				// ponytail: only the containers' own layers, not disks and image
				// VOLUMEs, which Docker sizes slowly. The order is a preference:
				// every awake preview stops while the disk stays low.
				sctx, cancel := context.WithTimeout(ctx, sizesLimit)
				if sizes, err = d.Runner.ContainerSizes(sctx); err != nil {
					slog.Warn("size of containers", "err", err)
					sizes = map[string]int64{}
				}
				cancel()
			}
			b.rank = 1 // open requests do not count
			for _, m := range ms {
				b.size += sizes[m.dep.ContainerID]
			}
		}
		victims = append(victims, b)
	}
	slices.SortFunc(victims, func(a, b big) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(b.size, a.size), a.used.Compare(b.used))
	})
	var n atomic.Int32
	for len(victims) > 0 && ctx.Err() == nil && d.DiskLow() {
		batch := victims[:min(len(victims), reclaimBatch)]
		victims = victims[len(batch):]
		var wg sync.WaitGroup
		for _, v := range batch {
			wg.Go(func() {
				if d.park(ctx, v.k, v.g, true) {
					n.Add(1)
				}
			})
		}
		wg.Wait()
	}
	if n.Load() > 0 {
		slog.Warn("stopped previews because disk space is low", "previews", n.Load())
	}
}

// holdBack makes g, just stopped for the disk, wait before it comes back by
// itself: removing its container gives the space back at once, and a worker
// that filled it would do so again. g.mu must be held.
func (g *group) holdBack(now time.Time) {
	wait := diskBack
	if now.Before(g.diskNext.Add(g.diskWait)) { // it did not last as long as it had waited
		wait = min(2*g.diskWait, diskBackMost)
	}
	g.diskWait, g.diskNext = wait, now.Add(wait)
}

// removeContainers removes the stopped containers of ms, and what they wrote
// outside a disk with them. The next wake makes new ones.
func (d *Deployer) removeContainers(ctx context.Context, ms []member) error {
	var errs []error
	for _, m := range ms {
		if m.dep.ContainerID == "" {
			continue
		}
		err := d.Runner.Stop(ctx, m.dep.ContainerID)
		if err == nil {
			err = d.Store.SetContainer(m.dep.ID, "", "")
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// removeBuildLog removes the build log of a deploy, if it has one.
func (d *Deployer) removeBuildLog(deployID string) {
	if err := os.Remove(BuildLogPath(d.DataDir, deployID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("remove build log", "deploy", deployID, "err", err)
	}
}

func (d *Deployer) removeBuildLogs(deps []store.Deploy) {
	for _, x := range deps {
		d.removeBuildLog(x.ID)
	}
}

// pruneBuildLogs keeps the logs of the newest keepBuildLogs deploys of s, whose
// lock the caller holds.
func (d *Deployer) pruneBuildLogs(s slot) {
	deps, err := d.Store.ListServiceDeploys(s.svc.ID, s.pv.ID)
	if err != nil {
		slog.Warn("prune build logs", "service", s.svc.ID, "err", err)
		return
	}
	d.removeBuildLogs(deps[min(len(deps), keepBuildLogs):])
}
