package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

const (
	pauseAfter  = 5 * time.Minute  // idle time until a group is paused
	haltAfter   = 30 * time.Minute // idle time until it is stopped
	sleepEvery  = 10 * time.Second // how often idle groups are looked for
	wakeTimeout = healthTimeout    // one wake, health checks included
	wakeStarts  = 8                // stopped containers starting at once on the box
)

// errRefused marks a start that the box refuses, whatever the container: no
// egress policy, or not enough free memory.
var errRefused = errors.New("not starting a sleeping service")

// groupKey names what sleeps and wakes together: a project's live deploys in
// production (previewID "") or in one preview. They call each other inside
// their network, where the proxy sees nothing. With a deployID it is one
// replaced deploy of that preview, alone (replaced.go).
type groupKey struct{ projectID, previewID, deployID string }

func (s slot) group() groupKey { return groupKey{projectID: s.p.ID, previewID: s.pv.ID} }

// group is the sleep state of one groupKey. mu is held for every sleep, wake
// and route switch in it. It is taken after a slot's lock, never before, and
// never while a build or a new deploy's health check runs.
type group struct {
	mu     sync.Mutex
	busy   int             // deploys being released into it: it does not fall asleep
	swaps  map[string]bool // services whose disk is moving to a new container: a wake leaves them alone
	asleep bool
	halted bool      // its containers are stopped, not only paused
	since  time.Time // its last use before it fell asleep
}

// member is one live deploy of a group, or the replaced deploy that is one.
type member struct {
	s        slot
	dep      store.Deploy
	replaced bool
}

// ponytail: one small struct per preview ever deployed, never freed, like locks.
func (d *Deployer) group(k groupKey) *group {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.groups == nil {
		d.groups = map[groupKey]*group{}
	}
	g := d.groups[k]
	if g == nil {
		stopped := k.deployID != "" // a replaced deploy starts out without a container
		g = &group{swaps: map[string]bool{}, asleep: stopped, halted: stopped}
		d.groups[k] = g
	}
	return g
}

func (d *Deployer) members(k groupKey) ([]member, error) {
	if k.deployID != "" {
		return d.replacedMember(k)
	}
	deps, err := d.Store.LiveGroup(k.projectID, k.previewID)
	if err != nil {
		return nil, err
	}
	var ms []member
	for _, x := range deps {
		s, err := d.slotOf(x)
		if errors.Is(err, ErrServiceDeleted) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if s.pv.ID != "" && s.pv.State != "active" {
			return nil, nil // being stopped or torn down
		}
		ms = append(ms, member{s: s, dep: x})
	}
	return ms, nil
}

// sleepable reports whether m may sleep by its type and its deploy's config.
func (m member) sleepable() bool {
	if m.replaced {
		return true
	}
	if typ := m.s.svc.Type; !store.Public(typ) && typ != store.TypePrivate {
		return false // workers and cron jobs
	}
	switch m.dep.Config.Sleep {
	case store.SleepOn:
		return true
	case store.SleepOff:
		return false
	}
	return m.s.pv.ID != ""
}

func (m member) public() bool { return store.Public(m.s.svc.Type) }

// sleepers returns the members of a group that sleep, public ones first. A
// private service sleeps only if everything else does: nothing sees a call to
// it, so whoever could make one must be asleep too. Without a public service
// nothing sleeps, since nothing could wake it.
func sleepers(ms []member) []member {
	var public, private []member
	all := true
	for _, m := range ms {
		switch {
		case !m.sleepable():
			all = false
		case m.public():
			public = append(public, m)
		default:
			private = append(private, m)
		}
	}
	if len(public) == 0 || !all {
		return public
	}
	return append(public, private...)
}

func (d *Deployer) publicHosts(ms []member) []string {
	var hosts []string
	for _, m := range ms {
		h := d.hosts(m.s, m.dep) // none for a private one
		if m.replaced {
			h = h[1:] // the branch host serves the deploy that replaced it
		}
		hosts = append(hosts, h...)
	}
	return hosts
}

// tracked runs f with a context that ends when WaitDrains is called, and
// WaitDrains waits for f. After it, f does not run.
func (d *Deployer) tracked(f func(context.Context)) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	closing := d.closingLocked()
	d.drains.Add(1)
	d.mu.Unlock()
	defer d.drains.Done()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-closing:
			cancel()
		case <-ctx.Done():
		}
	}()
	f(ctx)
}

// RunSleep puts idle services to sleep until WaitDrains is called. Call it
// after Restore.
func (d *Deployer) RunSleep() {
	d.tracked(func(ctx context.Context) {
		t := time.NewTicker(sleepEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				d.SleepTick(ctx, now)
			}
		}
	})
}

// SleepTick pauses the groups idle for pauseAfter at now, and stops those
// idle for haltAfter.
func (d *Deployer) SleepTick(ctx context.Context, now time.Time) {
	live, err := d.Store.ListLiveDeploys()
	if err != nil {
		slog.Error("sleep", "err", err)
		return
	}
	keys := map[groupKey]bool{}
	for _, x := range live {
		keys[groupKey{projectID: x.ProjectID, previewID: x.PreviewID}] = true
	}
	for k := range d.replacedGroups() {
		keys[k] = true
	}
	for k := range keys {
		if ctx.Err() != nil {
			return
		}
		if err := d.sleepGroup(ctx, k, now); err != nil && ctx.Err() == nil {
			slog.Error("sleep", "project", k.projectID, "preview", k.previewID, "deploy", k.deployID, "err", err)
		}
	}
}

func (d *Deployer) sleepGroup(ctx context.Context, k groupKey, now time.Time) error {
	g := d.group(k)
	if !g.mu.TryLock() {
		return nil // waking up or being switched: not idle
	}
	defer g.mu.Unlock()
	if g.busy > 0 {
		return nil
	}
	if g.asleep && (g.halted || now.Sub(g.since) < haltAfter) {
		return nil
	}
	ms, err := d.members(k)
	if err != nil {
		return err
	}
	ms = sleepers(ms)
	if g.asleep {
		return d.halt(ctx, g, ms)
	}
	if k.deployID == "" && d.replacedAwake(k) {
		return nil // it may call this group's private services
	}
	hosts := d.publicHosts(ms)
	// The routes are held before anything is paused, so no request ever
	// reaches a paused container.
	if len(hosts) == 0 || !d.Router.Sleep(hosts, now.Add(-pauseAfter), d.waker(k)) {
		return nil
	}
	g.asleep, g.halted, g.since = true, false, d.Router.LastUsed(hosts)
	var errs []error
	for _, m := range ms {
		if m.dep.ContainerID != "" {
			errs = append(errs, d.Runner.Pause(ctx, m.dep.ContainerID))
		}
	}
	return errors.Join(errs...) // one that is still running only costs its CPU; a wake takes it as it is
}

// halt stops the containers of the sleeping group g. g.mu must be held.
func (d *Deployer) halt(ctx context.Context, g *group, ms []member) error {
	errs := make([]error, len(ms))
	var wg sync.WaitGroup
	for i, m := range ms {
		if m.dep.ContainerID != "" {
			wg.Go(func() { errs[i] = d.Runner.Halt(ctx, m.dep.ContainerID) })
		}
	}
	wg.Wait()
	err := errors.Join(errs...)
	g.halted = err == nil
	return err
}

// waker is the wake function of k's sleeping hosts.
func (d *Deployer) waker(k groupKey) func() {
	return func() {
		d.tracked(func(ctx context.Context) {
			ctx, cancel := context.WithTimeout(ctx, wakeTimeout)
			defer cancel()
			if k.deployID != "" {
				d.wakeReplaced(ctx, k)
				return
			}
			g := d.group(k)
			g.mu.Lock()
			defer g.mu.Unlock()
			d.wake(ctx, k, g)
		})
	}
}

// wake makes every sleeping member of k run and routes the public ones that
// are healthy. One that is not stays asleep, and stopped, so a broken service
// costs nothing until the next try. g.mu must be held.
func (d *Deployer) wake(ctx context.Context, k groupKey, g *group) {
	start, halted := time.Now(), g.halted
	all, err := d.members(k)
	if err != nil {
		slog.Error("wake", "project", k.projectID, "preview", k.previewID, "err", err)
		return
	}
	g.asleep, g.halted = false, false
	var private, public []member
	for _, m := range all {
		switch {
		case g.swaps[m.s.svc.ID]:
		case m.s.svc.Type == store.TypePrivate:
			private = append(private, m)
		case m.public() && m.sleepable():
			public = append(public, m)
		}
	}
	var wg sync.WaitGroup
	privateUp := make(chan struct{})
	go func() {
		var pg sync.WaitGroup
		for _, m := range private {
			pg.Go(func() {
				if err := d.rise(ctx, m, nil); err != nil {
					slog.Warn("wake: private service", "deploy", m.dep.ID, "err", err)
				}
			})
		}
		pg.Wait()
		close(privateUp)
	}()
	addrs := make([]string, len(public))
	for i, m := range public {
		wg.Go(func() {
			err := d.rise(ctx, m, privateUp)
			if err != nil {
				slog.Warn("wake", "deploy", m.dep.ID, "err", err)
				return
			}
			now, err := d.Store.GetDeploy(m.dep.ID)
			if err == nil {
				addrs[i] = now.Addr
			}
		})
	}
	wg.Wait()
	<-privateUp
	up := false
	for i, m := range public {
		if addrs[i] == "" {
			// ctx may have ended with the health check.
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownDrain)
			if now, err := d.Store.GetDeploy(m.dep.ID); err == nil && now.ContainerID != "" {
				if err := d.Runner.Halt(sctx, now.ContainerID); err != nil {
					slog.Warn("wake: stop a service that did not come up", "deploy", m.dep.ID, "err", err)
				}
			}
			cancel()
			continue
		}
		up = true
		for _, h := range d.publicHosts([]member{m}) {
			d.Router.Set(h, addrs[i])
		}
	}
	if !up {
		g.asleep, g.halted, g.since = true, len(private) == 0, time.Now() // private ones stop later
	}
	slog.Info("wake", "up", up, "project", k.projectID, "preview", k.previewID, "deploy", k.deployID, "from_stopped", halted, "ms", time.Since(start).Milliseconds())
}

// rise makes m's container run and, unless it was only paused, waits until it
// is healthy. A container that does not start or dies (its host port was
// taken, or it needs a private service that was not up yet) is replaced once
// by a new one from the same image, after ready is closed.
func (d *Deployer) rise(ctx context.Context, m member, ready <-chan struct{}) error {
	x := m.dep
	redacted := func(err error) error {
		vals, verr := d.SecretValues(x)
		if verr != nil {
			return errors.New("the error cannot be redacted: " + verr.Error())
		}
		return errors.New(redact(err.Error(), vals))
	}
	if x.ContainerID != "" {
		resumed, err := d.Runner.Unpause(ctx, x.ContainerID)
		if err != nil {
			return redacted(err)
		}
		if resumed {
			return nil
		}
		c, running, err := d.Runner.Inspect(ctx, x.ContainerID)
		if err != nil {
			return redacted(err)
		}
		if running {
			if !m.public() {
				return nil // never slept, or up since an earlier wake
			}
			return d.waitHealthy(ctx, m.s, x, c)
		}
	}
	start := d.replace
	if x.ContainerID != "" {
		start = d.restart
	}
	err := d.inTurn(ctx, m, start)
	if err == nil || ctx.Err() != nil || errors.Is(err, errRefused) {
		return err
	}
	slog.Info("wake: replacing the container", "deploy", x.ID, "why", redacted(err))
	if ready != nil {
		select {
		case <-ready:
		case <-ctx.Done():
		}
	}
	if err := d.inTurn(ctx, m, d.replace); err != nil {
		return redacted(err)
	}
	return nil
}

// inTurn runs start for m in one of the wakeStarts turns, once there is
// enough free memory and the egress policy is in place.
func (d *Deployer) inTurn(ctx context.Context, m member, start func(context.Context, member) error) error {
	d.mu.Lock()
	if d.starts == nil {
		d.starts = make(chan struct{}, wakeStarts)
	}
	starts := d.starts
	d.mu.Unlock()
	select {
	case starts <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-starts }()
	if err := d.room(ctx); err != nil {
		return err
	}
	if err := d.egress(ctx); err != nil {
		return fmt.Errorf("%w: egress: %w", errRefused, err)
	}
	return start(ctx, m)
}

// restart starts m's stopped container and waits until it is healthy.
func (d *Deployer) restart(ctx context.Context, m member) error {
	c, err := d.Runner.Start(ctx, m.dep.ContainerID)
	if err != nil {
		return err
	}
	if c.Addr != m.dep.Addr {
		if err := d.Store.SetContainer(m.dep.ID, c.ID, c.Addr); err != nil {
			return err
		}
	}
	return d.waitHealthy(ctx, m.s, m.dep, c)
}

// replace runs m's image in a new container in place of the old one.
func (d *Deployer) replace(ctx context.Context, m member) error {
	x, err := d.Store.GetDeploy(m.dep.ID) // an earlier try may have changed its container
	if err != nil {
		return err
	}
	if x.ContainerID != "" {
		if err := d.Runner.Stop(ctx, x.ContainerID); err != nil { // frees the container name
			return err
		}
	}
	if x.Config.DiskPath != "" {
		if err := d.freeDisk(ctx, m.s, x.ID); err != nil {
			return err
		}
	}
	c, err := d.run(ctx, m.s, x)
	if err != nil {
		return err
	}
	if err := d.Store.SetContainer(x.ID, c.ID, c.Addr); err != nil {
		return err
	}
	return d.waitHealthy(ctx, m.s, x, c)
}

// room makes sure a tenth of the box's memory is free, so that waking
// services cannot push the ones that never sleep out of memory. It stops
// paused groups, the longest idle first, until there is room.
func (d *Deployer) room(ctx context.Context) error {
	if d.Memory == nil {
		return nil
	}
	for {
		avail, total := d.Memory()
		if avail >= total/10 {
			return nil
		}
		if !d.haltOldest(ctx) {
			return fmt.Errorf("%w: under a tenth of the box's memory is free", errRefused)
		}
	}
}

// haltOldest stops the paused group idle the longest, and reports whether
// there was one. It never waits for a group's lock: the caller holds one.
func (d *Deployer) haltOldest(ctx context.Context) bool {
	d.mu.Lock()
	groups := make(map[groupKey]*group, len(d.groups))
	for k, g := range d.groups {
		groups[k] = g
	}
	d.mu.Unlock()
	var key groupKey
	var oldest *group
	for k, g := range groups {
		if !g.mu.TryLock() {
			continue
		}
		if !g.asleep || g.halted || (oldest != nil && !g.since.Before(oldest.since)) {
			g.mu.Unlock()
			continue
		}
		if oldest != nil {
			oldest.mu.Unlock()
		}
		key, oldest = k, g
	}
	if oldest == nil {
		return false
	}
	defer oldest.mu.Unlock()
	ms, err := d.members(key)
	if err == nil {
		err = d.halt(ctx, oldest, sleepers(ms))
	}
	if err != nil {
		slog.Warn("stop a paused service for memory", "project", key.projectID, "preview", key.previewID, "err", err)
	}
	return err == nil
}

// MemInfo returns the box's available and total memory in bytes, zeros where
// there is no /proc/meminfo (development on a Mac).
func MemInfo() (avail, total uint64) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	return parseMemInfo(string(b))
}

func parseMemInfo(s string) (avail, total uint64) {
	for line := range strings.Lines(s) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		kb, err := strconv.ParseUint(f[1], 10, 54)
		if err != nil {
			continue
		}
		switch f[0] {
		case "MemAvailable:":
			avail = kb << 10
		case "MemTotal:":
			total = kb << 10
		}
	}
	return avail, total
}

// keepAwake stops s's group from falling asleep while a deploy is released
// into s, and wakes it if the new container could need another member. With
// disk, wakes also leave s alone until the returned func is called: its disk
// is between two containers.
func (d *Deployer) keepAwake(ctx context.Context, s slot, disk bool) func() {
	g := d.group(s.group())
	g.mu.Lock()
	defer g.mu.Unlock()
	g.busy++
	if g.asleep {
		ms, err := d.members(s.group())
		others := err != nil || disk
		for _, m := range ms {
			others = others || m.s.svc.ID != s.svc.ID
		}
		// The deploy it replaces is not worth waking alone: the release
		// switches its route, awake or not.
		if others {
			wctx, cancel := context.WithTimeout(ctx, wakeTimeout)
			d.wake(wctx, s.group(), g)
			cancel()
		}
	}
	if disk {
		g.swaps[s.svc.ID] = true
	}
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.busy--
		if disk {
			delete(g.swaps, s.svc.ID)
		}
	}
}

// settle waits for a sleep or wake of s's group that began before the caller
// changed the store. Later ones see the change.
func (d *Deployer) settle(s slot) {
	g := d.group(s.group())
	g.mu.Lock()
	defer g.mu.Unlock()
}

// restoreAsleep finds the groups that sleep at startup: a sleepable public
// service of theirs is paused, stopped or gone. Their hosts are held, and the
// next request wakes them; the IDs of their deploys that need nothing else
// are returned. Whatever is stopped after a reboot comes back this way too,
// so a box full of previews starts none of them.
func (d *Deployer) restoreAsleep(ctx context.Context, live []store.Deploy) (map[string]bool, error) {
	asleep := map[string]bool{}
	seen := map[groupKey]bool{}
	for _, x := range live {
		k := groupKey{projectID: x.ProjectID, previewID: x.PreviewID}
		if seen[k] {
			continue
		}
		seen[k] = true
		ms, err := d.members(k)
		if err != nil {
			return nil, err
		}
		ms = sleepers(ms)
		down := false
		for _, m := range ms {
			if !m.public() || down {
				continue
			}
			running := false
			if m.dep.ContainerID != "" {
				if _, running, err = d.Runner.Inspect(ctx, m.dep.ContainerID); err != nil {
					return nil, err
				}
			}
			down = !running
		}
		if !down {
			continue
		}
		g := d.group(k)
		g.mu.Lock()
		g.asleep, g.since = true, time.Now()
		d.Router.SetAsleep(d.publicHosts(ms), d.waker(k))
		g.mu.Unlock()
		for _, m := range ms {
			asleep[m.dep.ID] = true
		}
	}
	return asleep, nil
}
