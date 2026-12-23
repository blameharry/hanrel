package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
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
	// The same in percent of the file system's inodes: without a free one no file
	// can be made, however many bytes are left.
	inodeFloor  = 10
	inodeEnough = 12

	// A preview that comes back by itself (its worker does, without a visitor)
	// after it was stopped for the disk waits this long, and twice as long each
	// time it did not last, like the previews' Postgres (data.reviveAfter).
	diskBack     = 5 * time.Minute
	diskBackMost = 4 * time.Hour

	diskEvery  = time.Second // a look is one statfs
	sizesLimit = 5 * time.Second
	worthwhile = 1 << 20 // a container that wrote less is not removed for space

	hogsEvery = time.Minute     // Docker walks every volume to size them
	hogsLimit = 5 * time.Minute // for one such walk
	hogsNamed = 3

	maxBuildLog   = 10 << 20 // like a cron run's
	keepBuildLogs = 50       // of one service, in production or in one preview
)

// ErrDiskLow is all a team sees of a disk that is nearly full: a whole
// sentence, shown as it is.
var ErrDiskLow = errors.New("Deploys are paused because this server is low on disk space. Ask the server owner to free some.") //nolint:staticcheck // ST1005: not wrapped, shown to users

// stoppedForDisk is what a visitor of a preview reads meanwhile.
const stoppedForDisk = "This preview is stopped because the server is low on disk space. It starts again when somebody visits it once there is space."

// refusedText is what the visitor of a service reads that the box does not let
// start: its own logs say nothing about it.
func refusedText(err error) string {
	switch {
	case errors.Is(err, ErrDiskLow):
		return stoppedForDisk
	case errors.Is(err, ErrPaused):
		return "This service is asleep and cannot be started now, because this server failed a firewall check. Ask the server owner to repair it."
	}
	return "This service is asleep and cannot be started now, because the server is short of memory. Try again in a moment."
}

// DiskSpace is what a file system has left.
type DiskSpace struct {
	Free                uint64 // bytes
	Inodes, InodesTotal uint64 // free, and all; a total of 0 is a file system without a limit
}

// Low reports whether it is under floor bytes, or a tenth of its inodes. With
// wait it asks for a fifth more: enough to go on after it was low.
func (s DiskSpace) Low(floor uint64, wait bool) bool {
	inodes := uint64(inodeFloor)
	if wait {
		floor, inodes = floor+floor/5, inodeEnough
	}
	return s.Free < floor || s.fewInodes(inodes)
}

func (s DiskSpace) fewInodes(percent uint64) bool {
	return s.InodesTotal > 0 && s.Inodes < s.InodesTotal/100*percent
}

func (s DiskSpace) String() string {
	if s.fewInodes(inodeEnough) {
		return fmt.Sprintf("%s of disk space and %d%% of its inodes (each file takes one)", size(s.Free), s.Inodes*100/s.InodesTotal)
	}
	return size(s.Free) + " of disk space"
}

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
	hogs    []DiskPreview // who uses the most, while it stays low
	hogsAt  time.Time
}

// DiskStatus is the box's free disk space. Detail is for the box owner, "" if
// it is not low: it can name projects of any team.
type DiskStatus struct {
	Low         bool
	Unknown     bool // Free could not be read, which counts as low
	Free, Floor uint64
	Detail      string
	// Previews are the ones that use the most, of any team, once they are found.
	// For the box owner only. Detail does not repeat them; the log names them.
	Previews []DiskPreview
}

// DiskPreview is a preview that takes a lot of disk space: all the box owner is
// told of another team's.
type DiskPreview struct {
	Project string `json:"project"`
	Preview string `json:"preview"` // its label, which is unique on the box
	Bytes   int64  `json:"bytes"`
	onDisk  int64  // of Bytes, on disks: only closing it frees those
}

func hogsText(hogs []DiskPreview) string {
	if len(hogs) == 0 {
		return ""
	}
	names := make([]string, len(hogs))
	for i, h := range hogs {
		names[i] = fmt.Sprintf("project %s, preview %s: %s, %s of it on a disk", h.Project, h.Preview, size(uint64(h.Bytes)), size(uint64(h.onDisk))) //nolint:gosec // G115: sums of sizes over 0
	}
	return " The previews that use the most: " + strings.Join(names, "; ") + ". Closing one frees all of it, and deletes its data: hanrel previews close --box PREVIEW."
}

// Disk looks at the free disk space now. Low lasts until a fifth more than the
// floor is free, so that previews do not come and go around it. ok is false
// without a DiskFree.
func (d *Deployer) Disk() (s DiskStatus, ok bool) {
	if d.DiskFree == nil {
		return DiskStatus{}, false
	}
	s.Floor = cmp.Or(d.DiskFloor, DiskFloor)
	left, err := d.DiskFree()
	s.Free, s.Unknown = left.Free, err != nil
	d.disk.mu.Lock()
	was := d.disk.low
	s.Low = err != nil || left.Low(s.Floor, was)
	d.disk.low = s.Low
	if !s.Low {
		d.disk.hogs, d.disk.hogsAt = nil, time.Time{}
	}
	s.Previews = d.disk.hogs // replaced, never changed
	d.disk.mu.Unlock()
	switch {
	case err != nil: // closed: what cannot be read may be full
		s.Detail = "How much disk space this server has left could not be read (" + err.Error() + "), so builds are refused and previews are stopped."
	case s.Low:
		s.Detail = fmt.Sprintf("This server has %s left, and hanrel keeps %s and %d%% of the inodes free for production. Builds are refused and previews are stopped until %s and %d%% are free. Make the disk larger, or remove what you do not need.",
			left, size(s.Floor), inodeFloor, size(s.Floor+s.Floor/5), inodeEnough)
	}
	if s.Low && !was {
		slog.Error("disk space is low: builds are refused and previews are stopped, production goes on", "detail", s.Detail)
	} else if was && !s.Low {
		slog.Info("there is enough disk space again: builds and previews go on", "left", left.String())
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

// Writes returns a context that ends, with the cause ErrDiskLow, if what runs
// under it has to stop for the disk, and its release.
func (d *Deployer) Writes(ctx context.Context, preview bool) (context.Context, func()) {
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

// CutOff reports whether ctx, of Writes, ended for the disk.
func CutOff(ctx context.Context) bool { return errors.Is(context.Cause(ctx), ErrDiskLow) }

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

// CheckDisk is one look. If the disk is low it first ends the writing: it
// cancels what previews build, run and deploy, and below half the floor
// production's builds too, and freezes every preview that is awake, which is
// immediate and loses nothing. Only then does it make space, by removing the
// containers of previews, those that wrote the most first, until there is
// enough. It never touches an app of production.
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
	d.mu.Lock()
	for k, cancel := range d.wakes {
		if k.previewID != "" {
			cancel()
		}
	}
	d.mu.Unlock()
	keys, err := d.previewGroups()
	if err != nil {
		slog.Error("stop previews for disk space", "err", err)
		return
	}
	var wg sync.WaitGroup
	wg.Go(func() { d.killCancelled(ctx) })
	for _, k := range keys {
		wg.Go(func() { d.freeze(ctx, k) })
	}
	wg.Wait()
	d.makeSpace(ctx, keys)
	if d.DiskLow() {
		d.nameHogs()
	}
}

// freeze pauses all of an awake preview, workers included, and holds its
// requests. The next one resumes it as it was once there is space; a worker
// resumes by itself (sleepGroup).
func (d *Deployer) freeze(ctx context.Context, k groupKey) {
	g := d.group(k)
	if !g.mu.TryLock() {
		return // its wake was cancelled just now: the next look, in a second
	}
	defer g.mu.Unlock()
	if g.frozen {
		return
	}
	ms, err := d.members(k)
	cs, cerr := d.companions(ctx, k)
	if err := errors.Join(err, cerr); err != nil {
		slog.Warn("stop a preview for disk space", "project", k.projectID, "preview", k.previewID, "err", err)
		return
	}
	ids := own(cs)
	disk := false
	for _, m := range ms {
		if m.dep.ContainerID != "" {
			ids = append(ids, m.dep.ContainerID)
		}
		disk = disk || m.dep.Config.DiskPath != ""
	}
	hosts := d.publicHosts(ms)
	// One that waits to be restored answers 503 already, and its restore decides.
	waits := slices.ContainsFunc(hosts, func(h string) bool { return !d.Router.Routed(h) })
	if !waits && len(ms) > 0 {
		// Held before anything is paused: no request ever reaches a paused container.
		if slices.ContainsFunc(hosts, func(h string) bool { return !d.Router.Asleep(h) }) {
			d.Router.SetAsleep(hosts, d.waker(k))
		}
		if !g.asleep {
			g.since = d.Router.LastUsed(hosts)
			g.halted = false
		}
		g.asleep = true
		if len(sleepers(ms)) != len(ms) {
			g.parked.Store(true)
			if disk { // what it wrote there stays, so nothing says it was the one
				g.holdBack(time.Now())
			}
		}
	}
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() { errs[i] = d.Runner.Pause(ctx, id) }) // one that is paused or stopped stays so
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		slog.Warn("stop a preview for disk space", "project", k.projectID, "preview", k.previewID, "err", err)
		return
	}
	g.frozen = !waits && len(ms) > 0
}

// killCancelled kills the containers of the previews' deploys, seeds and cron runs
// that were cancelled: they may take their whole stop grace, minutes, and go on
// writing for as long.
func (d *Deployer) killCancelled(ctx context.Context) {
	found, err := d.Runner.Containers(ctx)
	if err != nil {
		slog.Warn("stop previews for disk space", "err", err)
		return
	}
	var wg sync.WaitGroup
	for _, c := range found {
		if c.State != "running" || c.Labels["hanrel.deploy"] == "" {
			continue
		}
		x, err := d.Store.GetDeploy(c.Labels["hanrel.deploy"])
		if err != nil || x.PreviewID == "" {
			continue
		}
		if c.Labels["hanrel.run"] != "" || strings.HasSuffix(c.Name, seedSuffix) || x.Status == "building" || x.Status == "starting" {
			wg.Go(func() {
				if err := d.Runner.Halt(ctx, c.ID, 0); err != nil {
					slog.Warn("stop a preview's container for disk space", "container", c.Name, "err", err)
				}
			})
		}
	}
	wg.Wait()
}

// rest puts s to sleep, whose deploy was cut off for the disk: its live deploy, the
// one before it or, if it had just gone live, itself, may have no running
// container. The next request once there is space starts it, and a worker comes
// back by itself.
func (d *Deployer) rest(s slot) {
	if s.svc.Type == store.TypeCron {
		return
	}
	g := d.group(s.group())
	g.mu.Lock()
	defer g.mu.Unlock()
	ms, err := d.members(s.group())
	if err != nil {
		slog.Error("rest a preview", "project", s.p.ID, "preview", s.pv.ID, "err", err)
		return
	}
	i := slices.IndexFunc(ms, func(m member) bool { return m.s.svc.ID == s.svc.ID })
	if i < 0 {
		return // it never had a live deploy
	}
	hosts := d.publicHosts(ms)
	for _, h := range hosts {
		if !d.Router.Asleep(h) {
			g.since = time.Now()
			d.Router.SetAsleep(hosts, d.waker(s.group()))
			break
		}
	}
	g.asleep, g.frozen = true, false // the next look freezes what still runs
	if len(sleepers(ms)) != len(ms) {
		g.parked.Store(true)
	}
}

// makeSpace removes containers of the frozen and sleeping previews among keys,
// with what they wrote outside a disk, until enough is free: those that wrote
// the most first. One that wrote next to nothing keeps its files.
func (d *Deployer) makeSpace(ctx context.Context, keys []groupKey) {
	type victim struct {
		k     groupKey
		bytes int64
		used  time.Time
	}
	sctx, cancel := context.WithTimeout(ctx, sizesLimit)
	sizes, err := d.Runner.ContainerSizes(sctx)
	cancel()
	if err != nil {
		slog.Warn("size of containers", "err", err)
	}
	left, lerr := d.DiskFree()
	bySize := err == nil && lerr == nil && !left.fewInodes(inodeEnough) // many small files take few bytes
	var victims []victim
	for _, k := range keys {
		g := d.group(k)
		if !g.mu.TryLock() {
			continue
		}
		v := victim{k: k, used: g.since}
		ms, err := d.members(k)
		there := false
		for _, m := range ms {
			there = there || m.dep.ContainerID != ""
			v.bytes += sizes[m.dep.ContainerID]
		}
		if err == nil && g.asleep && there && (!bySize || v.bytes >= worthwhile) {
			victims = append(victims, v)
		}
		g.mu.Unlock()
	}
	slices.SortFunc(victims, func(a, b victim) int {
		if bySize {
			return cmp.Or(cmp.Compare(b.bytes, a.bytes), b.used.Compare(a.used))
		}
		return b.used.Compare(a.used) // the ones in use until a moment ago
	})
	n := 0
	for len(victims) > 0 && ctx.Err() == nil && d.DiskLow() {
		batch := victims[:min(len(victims), reclaimBatch)]
		victims = victims[len(batch):]
		var wg sync.WaitGroup
		for _, v := range batch {
			wg.Go(func() { d.clear(ctx, v.k) })
		}
		wg.Wait()
		n += len(batch)
	}
	if n > 0 {
		slog.Warn("removed the containers of previews because disk space is low", "previews", n)
	}
}

// clear removes the containers of a preview that is asleep. The next wake makes
// new ones.
func (d *Deployer) clear(ctx context.Context, k groupKey) {
	g := d.group(k)
	if !g.mu.TryLock() {
		return
	}
	defer g.mu.Unlock()
	ms, err := d.members(k)
	if err != nil || !g.asleep {
		return
	}
	var ids []string
	for _, m := range ms {
		if m.dep.ContainerID != "" {
			ids = append(ids, m.dep.ContainerID)
		}
	}
	if err = d.halt(ctx, g, ms, ids, 0); err == nil && g.asleep {
		err = d.removeContainers(ctx, ms)
	}
	if err != nil {
		slog.Warn("remove the containers of a preview for disk space", "project", k.projectID, "preview", k.previewID, "err", err)
		return
	}
	g.holdBack(time.Now())
}

// holdBack makes g, stopped for the disk, wait before it comes back by itself:
// if it was the one that filled the disk it would do so again. g.mu must be
// held.
func (g *group) holdBack(now time.Time) {
	if now.Before(g.diskNext) {
		return // it waits already
	}
	wait := diskBack
	if now.Before(g.diskNext.Add(g.diskWait)) { // it did not last as long as it had waited
		wait = min(2*g.diskWait, diskBackMost)
	}
	g.diskWait, g.diskNext = wait, now.Add(wait)
}

// removeContainers removes the stopped containers of ms, and what they wrote
// outside a disk with them.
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

// nameHogs finds out, in the background and at most once a minute, which
// previews use the most, their disks included, for the box owner: what is on a
// disk stays when its preview is stopped, so only a person can decide.
func (d *Deployer) nameHogs() {
	d.disk.mu.Lock()
	defer d.disk.mu.Unlock()
	if time.Since(d.disk.hogsAt) < hogsEvery {
		return
	}
	d.disk.hogsAt = time.Now()
	go d.tracked(func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, hogsLimit)
		defer cancel()
		hogs, err := d.hogs(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("find the previews that use the most disk space", "err", err)
			}
			return
		}
		d.disk.mu.Lock()
		changed := d.disk.low && !slices.Equal(d.disk.hogs, hogs)
		if d.disk.low {
			d.disk.hogs = hogs
		}
		d.disk.hogsAt = time.Now()
		d.disk.mu.Unlock()
		if changed && len(hogs) > 0 {
			slog.Error("disk space stays low." + hogsText(hogs))
		}
	})
}

var (
	previewIDRe = regexp.MustCompile(`pv_[0-9a-f]{24}`)
	deployIDRe  = regexp.MustCompile(`d_[0-9a-f]{24}`)
)

func (d *Deployer) hogs(ctx context.Context) ([]DiskPreview, error) {
	type use struct{ all, disk int64 }
	uses := map[string]use{} // by preview ID
	previewOf := func(name string) string {
		if id := previewIDRe.FindString(name); id != "" {
			return id
		}
		x, err := d.Store.GetDeploy(deployIDRe.FindString(name))
		if err != nil {
			return ""
		}
		return x.PreviewID
	}
	volumes, err := d.Runner.VolumeInfos(ctx)
	if err != nil {
		return nil, err
	}
	for name, v := range volumes {
		if id := previewOf(name); id != "" && v.Size > 0 {
			u := uses[id]
			u.all += v.Size
			if strings.HasPrefix(name, diskPrefix) {
				u.disk += v.Size
			}
			uses[id] = u
		}
	}
	found, err := d.Runner.Containers(ctx)
	if err != nil {
		return nil, err
	}
	sizes, err := d.Runner.ContainerSizes(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range found {
		if id := previewOf(c.Name); id != "" && sizes[c.ID] > 0 {
			u := uses[id]
			u.all += sizes[c.ID]
			uses[id] = u
		}
	}
	ids := make([]string, 0, len(uses))
	for id, u := range uses {
		if u.all >= 100<<20 {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int { return cmp.Or(cmp.Compare(uses[b].all, uses[a].all), cmp.Compare(a, b)) })
	var out []DiskPreview
	for _, id := range ids[:min(len(ids), hogsNamed)] {
		pv, err := d.Store.PreviewByID(id)
		if err != nil {
			continue
		}
		p, err := d.Store.ProjectByID(pv.ProjectID)
		if err != nil {
			continue
		}
		out = append(out, DiskPreview{Project: p.Name, Preview: pv.Label, Bytes: uses[id].all, onDisk: uses[id].disk})
	}
	return out, nil
}

// removeBuildLogs removes the build logs of deps.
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
