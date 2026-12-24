package deploy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

const (
	pauseAfter  = 5 * time.Minute  // idle time until a group is paused
	haltAfter   = 30 * time.Minute // idle time until it is stopped
	sleepEvery  = 10 * time.Second // how often idle groups are looked for
	wakeTimeout = healthTimeout    // one wake, health checks included
	haltGrace   = 5 * time.Second  // after SIGTERM: nothing is in flight, and a request may be waiting
)

// ErrRefused marks a start that the box refuses, whatever the container: no
// egress policy, or not enough free memory.
var ErrRefused = errors.New("not started")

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
	// parked: stopped for memory with members that never sleep. They come back
	// by themselves. Written under mu; Nap reads it without.
	parked atomic.Bool
	halted bool      // its containers are stopped, not only paused
	frozen bool      // all of it was paused for the disk, see freeze; until a wake or a new deploy
	since  time.Time // its last use before it fell asleep
	// After a stop for the disk: when it may come back by itself, see holdBack.
	diskNext time.Time
	diskWait time.Duration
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

// Companion is a container that belongs to one preview without being a service,
// such as its Redis. It is paused and stopped with the preview, but only when
// everything in the preview sleeps, like a private service. On a wake it is
// up before any service starts or gets a request.
type Companion struct {
	// Container is its ID or name; "" for one other previews may be using,
	// which is only ever woken here (see Awake).
	Container string
	// Up makes it run, whatever state it is in or if it is gone, and returns
	// once it answers. It is called on a wake unless resuming the paused
	// container was enough, after the memory and egress checks. What the
	// container held in memory when it was stopped is lost.
	Up func(ctx context.Context) error
}

// companions returns the companions of k: none in production and for a
// replaced deploy, which uses its preview's.
func (d *Deployer) companions(ctx context.Context, k groupKey) ([]Companion, error) {
	if d.Companions == nil || k.previewID == "" || k.deployID != "" {
		return nil, nil
	}
	return d.Companions(ctx, k.projectID, k.previewID)
}

// sleeping returns the members of k that sleep and the containers that go
// with them, the public ones first and the companions last.
func (d *Deployer) sleeping(ctx context.Context, k groupKey) ([]member, []string, error) {
	all, err := d.members(k)
	if err != nil {
		return nil, nil, err
	}
	ms := sleepers(all)
	var ids []string
	for _, m := range ms {
		if m.dep.ContainerID != "" {
			ids = append(ids, m.dep.ContainerID)
		}
	}
	if len(ms) == 0 || len(ms) != len(all) {
		return ms, ids, nil // something awake may use the companions
	}
	cs, err := d.companions(ctx, k)
	return ms, append(ids, own(cs)...), err
}

// own are the containers of cs that no other preview uses.
func own(cs []Companion) []string {
	var ids []string
	for _, c := range cs {
		if c.Container != "" {
			ids = append(ids, c.Container)
		}
	}
	return ids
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
				d.sleepTick(ctx, now)
			}
		}
	})
}

// SleepTick is one look for idle groups, as RunSleep makes them, at a time of
// the caller's choosing, for tests. It first lets the wakes in progress end: a
// wake holds its group a moment longer than the request it answers.
func (d *Deployer) SleepTick(ctx context.Context, now time.Time) {
	d.mu.Lock()
	groups := slices.Collect(maps.Values(d.groups))
	d.mu.Unlock()
	for _, g := range groups {
		g.mu.Lock()
		g.mu.Unlock() //nolint:staticcheck // only waiting for whoever held it
	}
	d.sleepTick(ctx, now)
}

// sleepTick pauses the groups idle for pauseAfter at now, and stops those
// idle for haltAfter.
func (d *Deployer) sleepTick(ctx context.Context, now time.Time) {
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
	if g.parked.Load() && d.free(5) && !now.Before(g.diskNext) && !d.DiskLow() {
		go d.waker(k)(context.Background()) //nolint:gosec // G118: it outlives this tick on purpose (WaitDrains ends it); takes g.mu once this returns
		return nil
	}
	if g.asleep && (g.halted || now.Sub(g.since) < haltAfter) {
		return nil
	}
	ms, ids, err := d.sleeping(ctx, k)
	if err != nil {
		return err
	}
	if g.asleep {
		return d.halt(ctx, g, ms, ids, haltGrace)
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
	for _, id := range ids {
		errs = append(errs, d.Runner.Pause(ctx, id))
	}
	return errors.Join(errs...) // one that is still running only costs its CPU; a wake takes it as it is
}

// halt stops the containers ids of the members ms of the sleeping group g, one
// with a disk with at least haltGrace to write what it has. A grace of 0 kills all.
// g.mu must be held. If one of them is routed after all, the group is awake and
// nothing is stopped: a route must not outlive its container.
func (d *Deployer) halt(ctx context.Context, g *group, ms []member, ids []string, grace time.Duration) error {
	if slices.ContainsFunc(d.publicHosts(ms), func(h string) bool { return !d.Router.Asleep(h) }) {
		g.asleep = false
		return nil
	}
	// A preview's containers are killed while the disk is low. SIGTERM would
	// unfreeze them, and one that ignores it writes on for its whole grace.
	kill := grace == 0 || (len(ms) > 0 && d.diskFor(ms[0].s.pv.ID) != nil)
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		grace := grace
		if kill {
			grace = 0
		} else if slices.ContainsFunc(ms, func(m member) bool { return m.dep.ContainerID == id && m.dep.Config.DiskPath != "" }) {
			grace = max(grace, haltGrace)
		}
		wg.Go(func() { errs[i] = d.Runner.Halt(ctx, id, grace) })
	}
	wg.Wait()
	err := errors.Join(errs...)
	g.halted = err == nil
	return err
}

// Awake reports whether anything of a preview may be running, so that what
// previews share must be up for it. When in doubt it is.
func (d *Deployer) Awake(projectID, previewID string) bool {
	k := groupKey{projectID: projectID, previewID: previewID}
	if d.replacedAwake(k) {
		return true
	}
	g := d.group(k)
	if !g.mu.TryLock() {
		return true // falling asleep, waking up or being switched
	}
	defer g.mu.Unlock()
	if g.busy > 0 {
		return true
	}
	all, err := d.members(k)
	if err != nil {
		return true
	}
	// While its public services sleep, a worker or cron job does not, unless
	// all of it was stopped for memory. If one of those stops failed, it may
	// still run.
	asleep := g.asleep && ((g.parked.Load() && g.halted) || len(sleepers(all)) == len(all))
	return len(all) > 0 && !asleep
}

// waker is the wake function of k's sleeping hosts.
func (d *Deployer) waker(k groupKey) func(context.Context) {
	return func(gone context.Context) {
		d.tracked(func(ctx context.Context) {
			if k.previewID != "" {
				// Nobody waits any more: give the turn to somebody else.
				// Production finishes its wakes.
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				defer context.AfterFunc(gone, cancel)()
			}
			if k.deployID != "" {
				d.wakeReplaced(ctx, k)
				return
			}
			g := d.group(k)
			g.mu.Lock()
			defer g.mu.Unlock()
			ctx, cancel := context.WithTimeout(ctx, wakeTimeout) // not counting the wait for the lock
			defer cancel()
			d.wake(ctx, k, g)
		})
	}
}

// wake makes every sleeping member of k run, and routes each public one as
// soon as it is healthy and the private ones are up. One that is not healthy
// stays asleep, and stopped, so a broken service costs nothing until the next
// try. A public member that is routed is never touched, whatever its health:
// its route must not outlive its container. g.mu must be held.
func (d *Deployer) wake(ctx context.Context, k groupKey, g *group) {
	if d.diskFor(k.previewID) != nil { // not even a paused one
		if ms, err := d.members(k); err == nil {
			d.Router.Explain(d.publicHosts(ms), stoppedForDisk)
			for _, m := range ms {
				if m.public() {
					d.setDown(m.dep.ID, stoppedForDisk)
				}
			}
		}
		return
	}
	if k.previewID != "" {
		var end func()
		ctx, end = d.wakeOf(ctx, k)
		defer end()
	}
	start, halted := time.Now(), g.halted
	g.frozen = false
	all, err := d.members(k)
	if err != nil {
		slog.Error("wake", "project", k.projectID, "preview", k.previewID, "err", err)
		return
	}
	var private, public, workers []member
	var up atomic.Bool // some public member is awake
	for _, m := range all {
		switch {
		case g.swaps[m.s.svc.ID]:
			up.Store(true) // its release routes it, whichever container wins
		case m.s.svc.Type == store.TypePrivate:
			private = append(private, m)
		case m.s.svc.Type == store.TypeWorker && g.parked.Load():
			workers = append(workers, m)
		case !m.public():
		case slices.ContainsFunc(d.publicHosts([]member{m}), d.Router.Asleep):
			public = append(public, m)
		default:
			up.Store(true)
		}
	}
	d.wakeCompanions(ctx, k)
	var pg, wg sync.WaitGroup
	for _, m := range private {
		pg.Go(func() {
			if _, err := d.rise(ctx, m, nil); err != nil {
				slog.Warn("wake: private service", "deploy", m.dep.ID, "err", err)
				d.notAwake(ctx, m, start, err)
			} else {
				d.well(m.dep.ID)
			}
		})
	}
	privateUp := make(chan struct{})
	go func() {
		pg.Wait()
		close(privateUp)
	}()
	for _, m := range public {
		wg.Go(func() {
			addr, err := d.rise(ctx, m, privateUp)
			<-privateUp // bounded by ctx, like every rise
			if err != nil {
				slog.Warn("wake", "deploy", m.dep.ID, "err", err)
				if Refused(err) {
					d.Router.Explain(d.publicHosts([]member{m}), refusedText(err))
				}
				d.notAwake(ctx, m, start, err)
				d.haltFailed(ctx, m)
				return
			}
			up.Store(true)
			d.well(m.dep.ID)
			for _, h := range d.publicHosts([]member{m}) {
				d.Router.Set(h, addr)
			}
		})
	}
	var refused atomic.Bool
	for _, m := range workers {
		wg.Go(func() {
			if _, err := d.rise(ctx, m, privateUp); err != nil {
				refused.Store(refused.Load() || errors.Is(err, ErrRefused) || ctx.Err() != nil)
				slog.Warn("wake: worker", "deploy", m.dep.ID, "err", err)
				d.notAwake(ctx, m, start, err)
			} else {
				d.well(m.dep.ID)
			}
		})
	}
	wg.Wait()
	<-privateUp
	g.parked.Store(g.parked.Load() && refused.Load())
	g.asleep = !up.Load()
	g.halted = g.asleep && k.deployID != "" // in a preview, private services may run
	if g.asleep {
		g.since = time.Now() // the private ones stop later
	}
	slog.Info("wake", "up", up.Load(), "project", k.projectID, "preview", k.previewID, "deploy", k.deployID, "from_stopped", halted, "ms", time.Since(start).Milliseconds())
}

// haltFailed stops the container of m, which did not wake and is not routed.
func (d *Deployer) haltFailed(ctx context.Context, m member) {
	// ctx may have ended with the health check.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownDrain)
	defer cancel()
	now, err := d.Store.GetDeploy(m.dep.ID)
	if err == nil && now.ContainerID != "" {
		err = d.Runner.Halt(ctx, now.ContainerID, haltGrace)
	}
	if err != nil {
		slog.Warn("wake: stop a service that did not come up", "deploy", m.dep.ID, "err", err)
	}
}

// wakeCompanions brings k's companions up. A service may need one to start, so
// they come first; one that fails is the services' error to report.
func (d *Deployer) wakeCompanions(ctx context.Context, k groupKey) {
	cs, err := d.companions(ctx, k)
	if err != nil {
		slog.Error("wake: companions", "preview", k.previewID, "err", err)
	}
	var wg sync.WaitGroup
	for _, c := range cs {
		wg.Go(func() {
			resumed, err := false, error(nil)
			if c.Container != "" {
				resumed, err = d.Runner.Unpause(ctx, c.Container)
			}
			if err == nil && !resumed {
				err = d.inTurn(ctx, k, c.Up)
			}
			if err != nil {
				slog.Warn("wake: companion", "preview", k.previewID, "container", c.Container, "err", err)
			}
		})
	}
	wg.Wait()
}

// riseError is redacted, and still knows how the app answered, if it did.
type riseError struct {
	text   string
	answer *runtime.UnhealthyError
}

func (e *riseError) Error() string { return e.text }

func (e *riseError) Unwrap() error {
	if e.answer == nil {
		return nil
	}
	return e.answer
}

// notAwake records why m, which was asleep, did not come up in the wake that
// began at start (see Trouble). Call it before its container is stopped. A wake
// that was given up, for nobody waited or hanrel ends, says nothing of m.
func (d *Deployer) notAwake(ctx context.Context, m member, start time.Time, cause error) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	if Refused(cause) {
		d.setDown(m.dep.ID, refusedText(cause))
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), askNow)
	defer cancel()
	vals, err := d.SecretValues(m.dep)
	if err != nil {
		d.setDown(m.dep.ID, "it was asleep and did not start; why cannot be redacted")
		return
	}
	why := notStarted(cause)
	if now, err := d.Store.GetDeploy(m.dep.ID); err == nil && now.ContainerID != "" {
		if c, _, err := d.Runner.Inspect(ctx, now.ContainerID); err == nil && c.ID != "" {
			p, _ := d.Runner.Postmortem(ctx, c.ID, 0, io.Discard) // what it could not find out it says in p
			why = explainFor(m.s.svc.Type, now.Config, p, cause, time.Since(start))
		}
	}
	d.setDown(m.dep.ID, redact(loopbackRe.ReplaceAllString(why, "the container"), vals))
}

// rise makes m's container run and, unless it was only paused, waits until it
// is healthy. A container that does not start or dies (its host port was
// taken, or it needs a private service that was not up yet) is replaced once
// by a new one from the same image, after ready is closed. It returns the
// address it serves on, "" for a private one.
func (d *Deployer) rise(ctx context.Context, m member, ready <-chan struct{}) (string, error) {
	x := m.dep
	redacted := func(err error) error {
		vals, verr := d.SecretValues(x)
		if verr != nil {
			return errors.New("the error cannot be redacted: " + verr.Error())
		}
		out := &riseError{text: redact(err.Error(), vals)}
		out.answer, _ = errors.AsType[*runtime.UnhealthyError](err)
		return out
	}
	if x.ContainerID != "" {
		resumed, err := d.Runner.Unpause(ctx, x.ContainerID)
		if err != nil {
			return "", redacted(err)
		}
		if resumed {
			return x.Addr, nil
		}
		c, running, err := d.Runner.Inspect(ctx, x.ContainerID)
		if err != nil {
			return "", redacted(err)
		}
		if running {
			if !m.public() {
				return "", nil // never slept, or up since an earlier wake
			}
			return c.Addr, d.waitHealthy(ctx, m.s, x, c)
		}
	}
	addr := ""
	start := d.replace
	if x.ContainerID != "" {
		start = d.restart
	}
	err := d.inTurn(ctx, m.s.group(), func(ctx context.Context) (err error) { addr, err = start(ctx, m); return err })
	if err == nil || ctx.Err() != nil || errors.Is(err, ErrRefused) {
		return addr, err
	}
	slog.Info("wake: replacing the container", "deploy", x.ID, "why", redacted(err))
	if ready != nil {
		select {
		case <-ready:
		case <-ctx.Done():
		}
	}
	if err := d.inTurn(ctx, m.s.group(), func(ctx context.Context) (err error) { addr, err = d.replace(ctx, m); return err }); err != nil {
		return "", redacted(err)
	}
	return addr, nil
}

// restart starts m's stopped container and waits until it is healthy. It
// returns its address, as does replace.
func (d *Deployer) restart(ctx context.Context, m member) (string, error) {
	// It comes back on the port it had, which was free while it was stopped: a
	// route of a container that had it since, and is gone, must not lead here.
	d.Router.Vacate(m.dep.Addr)
	c, err := d.Runner.Start(ctx, m.dep.ContainerID)
	if err != nil {
		return "", err
	}
	if c.Addr != m.dep.Addr {
		if err := d.Store.SetContainer(m.dep.ID, c.ID, c.Addr); err != nil {
			return "", err
		}
	}
	return c.Addr, d.waitHealthy(ctx, m.s, m.dep, c)
}

// replace runs m's image in a new container in place of the old one.
func (d *Deployer) replace(ctx context.Context, m member) (string, error) {
	x, err := d.Store.GetDeploy(m.dep.ID) // an earlier try may have changed its container
	if err != nil {
		return "", err
	}
	if x.ContainerID != "" {
		if err := d.Runner.Stop(ctx, x.ContainerID); err != nil { // frees the container name
			return "", err
		}
	}
	if x.Config.DiskPath != "" {
		if err := d.freeDisk(ctx, m.s, x.ID); err != nil {
			return "", err
		}
	}
	c, err := d.run(ctx, m.s, x)
	if err != nil {
		return "", err
	}
	if err := d.Store.SetContainer(x.ID, c.ID, c.Addr); err != nil {
		return "", err
	}
	return c.Addr, d.waitHealthy(ctx, m.s, x, c)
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
		cs, cerr := d.companions(ctx, s.group())
		others := err != nil || cerr != nil || disk || len(cs) > 0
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

// restoreAsleep finds the groups of live that sleep at startup: a sleepable
// public service of theirs is paused, stopped or gone. Their hosts are held,
// and the next request wakes them; the IDs of their deploys that need nothing
// else are returned. Whatever is stopped after a reboot comes back this way
// too, so a box full of previews starts none of them. A group a new deploy is
// being released into is left alone: it is up already, or about to be.
func (d *Deployer) restoreAsleep(ctx context.Context, live []store.Deploy) (map[string]bool, error) {
	asleep := map[string]bool{}
	seen := map[groupKey]bool{}
	var errs []error
	for _, x := range live {
		k := groupKey{projectID: x.ProjectID, previewID: x.PreviewID}
		if seen[k] {
			continue
		}
		seen[k] = true
		errs = append(errs, d.restoreGroupAsleep(ctx, k, asleep))
	}
	return asleep, errors.Join(errs...)
}

func (d *Deployer) restoreGroupAsleep(ctx context.Context, k groupKey, asleep map[string]bool) error {
	g := d.group(k)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy > 0 {
		return nil
	}
	ms, err := d.members(k)
	if err != nil {
		return err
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
				return err
			}
		}
		down = !running
	}
	if !down {
		return nil
	}
	g.asleep, g.since = true, time.Now()
	d.Router.SetAsleep(d.publicHosts(ms), d.waker(k))
	for _, m := range ms {
		asleep[m.dep.ID] = true
	}
	return nil
}
