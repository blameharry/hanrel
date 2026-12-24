package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// A start of hanrel reads and marks every host first (BeginRestore). From then on
// the API can take requests, and deploys, deletes and wakes may come: what is
// live comes back beside them, each app for itself. One that does not answer
// delays nobody else, whatever it is asked for.

// startHold is how long a restored app that hanrel had to start keeps its place
// among the restoreParallel that start at a time, unless it is healthy before:
// starting is what takes memory and CPU, not answering.
var startHold = 10 * time.Second // shorter in tests

// Restoration brings back what was live when hanrel stopped.
type Restoration struct {
	d       *Deployer
	live    []store.Deploy // without what sleeps
	retired []store.Deploy
	stuck   []store.Deploy
	runs    []store.Run
	// held are the slot locks of live production, by deploy: taken before
	// anything can arrive, so that no restore waits for a build. Whoever wants
	// one hurries the restore (see hurried).
	held map[string]func()

	runsStopped chan struct{}
}

// Restore is a whole restore, one part after the other.
func (d *Deployer) Restore(ctx context.Context) error {
	r, err := d.BeginRestore(ctx)
	if r == nil {
		return err
	}
	return errors.Join(err, r.Production(ctx, nil), r.Previews(ctx), r.CleanUp(ctx))
}

// BeginRestore records everything a restart interrupted as failed, and gives
// every host its route: services that sleep are asleep again (sleep.go), and what
// is to be restored answers 503 until it is back. Call it once at startup, before
// any deploy. It waits for no app. With ErrHostsUnread there is no Restoration;
// any other error is of something it did without.
func (d *Deployer) BeginRestore(ctx context.Context) (*Restoration, error) {
	r := &Restoration{d: d, held: map[string]func(){}, runsStopped: make(chan struct{})}
	var errs []error
	var err error
	r.stuck, err = d.Store.InterruptedDeploys()
	errs = append(errs, err)
	for _, x := range r.stuck {
		// A crash between Run and recording the ID leaves ContainerID empty,
		// but the container carries the deploy's name, and Stop takes either.
		if p, err := d.Store.ProjectByID(x.ProjectID); err == nil && x.ContainerID == "" {
			x.ContainerID = containerFor(p, x)
		}
		x.Status, x.Error = "failed", store.Interrupted
		errs = append(errs, d.Store.UpdateDeploy(x))
	}
	r.runs, err = d.failInterruptedRuns()
	errs = append(errs, err)
	errs = append(errs, d.dropMissingImages(ctx))
	// Superseded and failed deploys whose stop never ran: the ones above, a
	// crash during the drain, a failed stop.
	r.retired, err = d.Store.RetiredWithContainer()
	errs = append(errs, err)
	live, err := d.Store.ListLiveDeploys()
	if err != nil {
		return nil, errors.Join(append(errs, ErrHostsUnread, err)...)
	}
	// Per-push hosts of replaced preview deploys sleep, or answer the retired
	// page, again.
	routes, err := d.Store.DeployRoutes()
	errs = append(errs, err)
	for _, rt := range routes {
		if x, err := d.Store.GetDeploy(rt.DeployID); err == nil && x.Status == "superseded" {
			if s, err := d.slotOf(x); err == nil {
				d.keepURL(s, x, true)
			} else {
				d.Router.SetRetired(d.previewHost(rt.Host))
			}
		}
	}
	// What sleeps is found first and for previews too: a request wakes it from
	// here on. Everything that is to be restored is down until it is up, and what
	// has no route after that is unknown.
	asleep, err := d.restoreAsleep(ctx, live)
	errs = append(errs, err) // what it could not check is restored instead
	r.live = slices.DeleteFunc(live, func(x store.Deploy) bool { return asleep[x.ID] })
	for _, x := range r.live {
		if x.PreviewID == "" {
			if unlock, ok := d.tryLock(runKey(x.ServiceID, "")); ok {
				r.held[x.ID] = unlock
			}
		}
		if s, err := d.slotOf(x); err == nil && (s.pv.ID == "" || s.pv.State == "active") {
			for _, h := range d.hosts(s, x) {
				d.Router.SetDown(h)
			}
		}
	}
	d.Router.Started() // not after ErrHostsUnread: then nobody knows the hosts
	return r, errors.Join(errs...)
}

// Production brings every live production deploy back: its container is rerun if
// it does not run, then routed once healthy, or once the health check gives up.
// It stops the containers of retired and interrupted production deploys and cron
// runs too. started, if not nil, is called once each app runs or has had its time
// to start, answering or not.
func (r *Restoration) Production(ctx context.Context, started func()) error {
	var wg sync.WaitGroup
	var err error
	wg.Go(func() {
		defer close(r.runsStopped)
		err = r.stopRuns(ctx, false)
	})
	rest := r.part(ctx, false, started)
	wg.Wait()
	return errors.Join(err, rest)
}

// RunsStopped is closed once no container of a production cron run from before
// the restart is left. A run of the same service would share its disk.
func (r *Restoration) RunsStopped() <-chan struct{} { return r.runsStopped }

// Previews does for previews what Production does. A request wakes one that
// sleeps at any time.
func (r *Restoration) Previews(ctx context.Context) error {
	return errors.Join(r.part(ctx, true, nil), r.stopRuns(ctx, true), r.d.stopSeeds(ctx, r.stuck))
}

// CleanUp finishes deletions of services that were cut off, and removes what
// belongs to containers that are gone.
func (r *Restoration) CleanUp(ctx context.Context) error {
	return errors.Join(r.d.resumeDeletes(ctx), r.d.sweepVolumes(ctx))
}

func (r *Restoration) stopRuns(ctx context.Context, preview bool) error {
	var errs []error
	for _, x := range r.runs {
		if (x.PreviewID != "") == preview {
			errs = append(errs, r.d.stopInterruptedRun(ctx, x))
		}
	}
	return errors.Join(errs...)
}

// part restores production or the previews, every app at once: only those that
// have to be started wait for each other (see place).
func (r *Restoration) part(ctx context.Context, preview bool, started func()) error {
	var mu sync.Mutex
	var errs []error
	fail := func(err error) {
		if err != nil {
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
		}
	}
	places := make(chan struct{}, restoreParallel)
	var all, starting sync.WaitGroup
	for _, x := range r.live {
		if (x.PreviewID != "") != preview {
			continue
		}
		starting.Add(1)
		all.Go(func() {
			p := &place{places: places, started: sync.OnceFunc(starting.Done)}
			defer p.started()
			unlock := r.held[x.ID]
			if unlock == nil {
				unlock = r.d.lock(runKey(x.ServiceID, x.PreviewID))
			}
			defer unlock()
			if err := r.d.restore(ctx, x.ID, p); err != nil {
				fail(fmt.Errorf("restore deploy %s: %w", x.ID, err))
			}
		})
	}
	all.Go(func() {
		starting.Wait()
		if started != nil {
			started()
		}
		for _, x := range r.retired {
			if (x.PreviewID != "") == preview {
				fail(r.d.stopRetired(ctx, x))
			}
		}
	})
	all.Wait()
	return errors.Join(errs...)
}

// place is one of those among which a restored app starts. A nil one is always
// free.
type place struct {
	places  chan struct{}
	started func()
}

// take waits for a place, but not once hurry ends: somebody waits for this very
// app. The app has it until release, or for startHold, longer while the box is
// short of memory.
func (p *place) take(d *Deployer, hurry context.Context) (release func()) {
	if p == nil {
		return func() {}
	}
	free := p.started
	select {
	case p.places <- struct{}{}:
		free = func() { <-p.places; p.started() }
	case <-hurry.Done():
	}
	free = sync.OnceFunc(free)
	t := time.AfterFunc(startHold, func() {
		if d.free(10) {
			free()
		}
	})
	return func() { t.Stop(); free() }
}

// running says that the app needs no start.
func (p *place) running() {
	if p != nil {
		p.started()
	}
}

// stopRetired stops the container a retired deploy left, and records it. Stop
// tolerates one already gone.
func (d *Deployer) stopRetired(ctx context.Context, x store.Deploy) error {
	if x.PreviewID != "" && x.Status == "superseded" {
		if s, err := d.slotOf(x); err == nil { // a request may be waking it for its per-push URL
			return d.stopReplaced(ctx, s, x)
		}
	}
	if err := d.Runner.Stop(ctx, x.ContainerID); err != nil {
		return fmt.Errorf("stop retired deploy %s: %w", x.ID, err)
	}
	x, err := d.Store.GetDeploy(x.ID) // as it is now: a new deploy's prune may have written it
	if err != nil {
		return err
	}
	x.ContainerID, x.Addr = "", ""
	return d.Store.UpdateDeploy(x)
}

// restore brings deploy id back if it is still live: new deploys, stops and
// deletions may have come first. The caller holds the slot lock.
func (d *Deployer) restore(ctx context.Context, id string, p *place) error {
	x, err := d.Store.GetDeploy(id)
	if err != nil || x.Status != "live" {
		return err
	}
	s, err := d.slotOf(x)
	if err != nil {
		return err
	}
	if s.pv.ID != "" && s.pv.State != "active" {
		// A crash between a stop or teardown and its cleanup: finish it,
		// never route the preview again.
		return d.shutdown(ctx, s, false)
	}
	if s.svc.Type == store.TypeCron {
		return nil // the scheduler starts its runs
	}
	if s.svc.Type == store.TypePrivate {
		// A request may be waking the services around it, and it with them.
		// From here on a wake leaves it alone, and does not wait for it.
		g := d.group(s.group())
		g.mu.Lock()
		g.busy++
		g.swaps[s.svc.ID] = true
		g.mu.Unlock()
		defer func() {
			g.mu.Lock()
			g.busy--
			delete(g.swaps, s.svc.ID)
			g.mu.Unlock()
		}()
		if x, err = d.Store.GetDeploy(id); err != nil {
			return err
		}
	}
	return d.bringUp(ctx, s, x, p)
}

// bringUp makes the live deploy x serve again: its container is rerun if it
// is not running, then routed. The caller holds the slot lock. Whoever else asks
// for that ends the wait for x's health.
func (d *Deployer) bringUp(ctx context.Context, s slot, x store.Deploy, p *place) error {
	vals, err := d.SecretValues(x)
	if err != nil {
		return err
	}
	hctx, done := d.hurried(ctx, s.lockKey())
	defer done()
	var c runtime.Container
	running := false
	if x.ContainerID != "" {
		if c, running, err = d.Runner.Inspect(ctx, x.ContainerID); err != nil {
			return err
		}
	}
	switch {
	case !running || (c.Addr == "" && store.Public(s.svc.Type)):
		if x.ContainerID != "" {
			if err := d.Runner.Stop(ctx, x.ContainerID); err != nil { // frees the container name
				return err
			}
		}
		if x.Config.DiskPath != "" {
			if err := d.freeDisk(ctx, s, x.ID); err != nil {
				return err
			}
		}
		defer p.take(d, hctx)()
		d.wakeCompanions(ctx, s.group())
		if c, err = d.run(ctx, s, x); err != nil {
			return errors.New(redact(err.Error(), vals))
		}
	case s.svc.Type == store.TypePrivate: // its check runs a container of its own
		defer p.take(d, hctx)()
	default:
		p.running()
	}
	// The live version is routed even if not healthy yet: it may be slow to
	// warm, and a running live container must never be left unrouted.
	sick := d.waitHealthy(hctx, s, x, c)
	if err := sick; err != nil {
		if hctx.Err() != nil && ctx.Err() == nil {
			slog.Info("restored deploy routed before it was healthy: a change of it does not wait for that", "deploy", x.ID)
		} else {
			slog.Warn("restored deploy not healthy, routing anyway", "deploy", x.ID, "err", redact(err.Error(), vals))
		}
	}
	for _, h := range d.hosts(s, x) {
		d.Router.Set(h, c.Addr)
	}
	if c.ID != x.ContainerID || c.Addr != x.Addr {
		x.ContainerID, x.Addr = c.ID, c.Addr
		err = d.Store.UpdateDeploy(x)
	}
	// Only of services with a host: the checks of the others fail for good once
	// their container was ever restarted, healthy or not.
	switch {
	case sick == nil:
		d.well(x.ID)
	case store.Public(s.svc.Type):
		d.notWell(hctx, s, x, c, healthTimeout, vals, sick)
	}
	return err
}
