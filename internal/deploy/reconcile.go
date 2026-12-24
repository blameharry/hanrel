package deploy

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// The database says what runs. serve compares it with Docker in both
// directions, from one list of containers (runtime.Containers): at startup
// what Docker runs and the database does not know goes (serve's orphans.go),
// and once a minute what the database says is live and Docker does not run is
// started again, or served again if it runs and only its route is missing. Docker itself restarts a container that crashes, so one that
// is missing or has exited was removed or stopped by somebody else.

const (
	ReconcileEvery = time.Minute
	maxRepairWait  = time.Hour
	maxRouteWait   = 2 * time.Minute // asking an app that runs costs next to nothing
)

// repairSlack is how much too early a try may be: a look comes once a minute, and
// one that is due exactly then must not miss it by a moment.
const repairSlack = ReconcileEvery / 4

// Repairs is how long to wait before the next try to start each thing that is
// down: a minute after the first that failed, then twice as long each time, up to
// an hour.
type Repairs struct {
	mu  sync.Mutex
	all map[string]repair
}

type repair struct {
	wait time.Duration
	next time.Time
}

// Due reports whether id, which is down, may be tried at now.
func (r *Repairs) Due(id string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !now.Add(repairSlack).Before(r.all[id].next)
}

// Try counts a try at now that ended in err. One that the box refused, for its
// firewall, memory or disk, is none: nothing was started, and it goes ahead at
// the first look after that is over.
func (r *Repairs) Try(id string, now time.Time, err error) { r.try(id, now, err, maxRepairWait) }

// try is Try with waits of at most most.
func (r *Repairs) try(id string, now time.Time, err error, most time.Duration) {
	if Refused(err) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.all == nil {
		r.all = map[string]repair{}
	}
	x := r.all[id]
	x.wait = min(max(ReconcileEvery, 2*x.wait), most)
	x.next = now.Add(x.wait)
	r.all[id] = x
}

// Refused reports whether err is of a start that the box refused, whatever the
// container.
func Refused(err error) bool {
	return errors.Is(err, ErrRefused) || errors.Is(err, ErrPaused) || errors.Is(err, ErrDiskLow)
}

// Up notes that id runs. Its waits start over once it has outlived the last one
// twice, so that what dies a little later each time is not tried every minute.
func (r *Repairs) Up(id string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if x, ok := r.all[id]; ok && !now.Add(repairSlack).Before(x.next.Add(x.wait)) {
		delete(r.all, id)
	}
}

// forget starts the waits of id over.
func (r *Repairs) forget(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.all, id)
}

// Tried reports whether id was down and is not known to have stayed up since.
func (r *Repairs) Tried(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.all[id]
	return ok
}

// Wait is how long after the last try the next one is.
func (r *Repairs) Wait(id string) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.all[id].wait
}

// RunReconcile reconciles every minute until WaitDrains is called. Call it
// after BeginRestore. What a restore may still have to start is left to it: it
// begins once production is closed, with previews once theirs is too.
func (d *Deployer) RunReconcile(production, previews <-chan struct{}) {
	d.tracked(func(ctx context.Context) {
		var wg sync.WaitGroup
		defer wg.Wait()
		select {
		case <-ctx.Done():
			return
		case <-production:
		}
		t := time.NewTicker(ReconcileEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				too := false
				select {
				case <-previews:
					too = true
				default:
				}
				d.reconcile(ctx, now, too, &wg)
			}
		}
	})
}

// Reconcile is one look, and waits for what it starts.
func (d *Deployer) Reconcile(ctx context.Context, now time.Time) {
	var wg sync.WaitGroup
	d.reconcile(ctx, now, true, &wg)
	wg.Wait()
}

// reconcile starts what is live and down, one service at a time in each
// project, and previews only while no production service is being started. wg
// counts what goes on after it returns.
func (d *Deployer) reconcile(ctx context.Context, now time.Time, previews bool, wg *sync.WaitGroup) {
	live, err := d.Store.ListLiveDeploys()
	var found []runtime.Found
	if err == nil {
		found, err = d.Runner.Containers(ctx)
	}
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("compare the live deploys with Docker", "err", err)
		}
		return
	}
	byID := make(map[string]runtime.Found, len(found))
	up := make(map[string]bool, len(found)) // by name
	for _, c := range found {
		byID[c.ID], up[c.Name] = c, c.Up()
	}
	unrouted := map[groupKey][]string{}                             // up, but without a route
	groups := map[string][]groupKey{}                               // previews, by project
	down := map[bool]map[string][]store.Deploy{false: {}, true: {}} // by preview or not, then by project
	for _, x := range live {
		if k := (groupKey{projectID: x.ProjectID, previewID: x.PreviewID}); k.previewID != "" && !slices.Contains(groups[k.projectID], k) {
			groups[k.projectID] = append(groups[k.projectID], k)
		}
		if c, ok := byID[x.ContainerID]; ok && c.Up() {
			d.repairs.Up(x.ID, now)
			d.stayedUp(x, now)
			if (previews || x.PreviewID == "") && (d.unrouted(x) || d.Unwell(x.ID) != nil) {
				k := groupKey{projectID: x.ProjectID, previewID: x.PreviewID}
				unrouted[k] = append(unrouted[k], x.ID)
				continue
			}
			if HasRuntimeLog(d.DataDir, x.ID) {
				wg.Go(func() { d.dropOldOutput(ctx, x) })
			}
			continue
		}
		preview := x.PreviewID != ""
		down[preview][x.ProjectID] = append(down[preview][x.ProjectID], x)
	}
	for k, ids := range unrouted {
		wg.Go(func() { d.rerouteGroup(ctx, k, ids, now) })
	}
	start := func(byProject map[string][]store.Deploy, groups map[string][]groupKey) {
		for p := range d.projectsOf(byProject, groups) {
			d.mu.Lock()
			busy := d.repairing[p]
			if d.repairing == nil {
				d.repairing = map[string]bool{}
			}
			d.repairing[p] = true
			d.mu.Unlock()
			if busy {
				continue
			}
			wg.Go(func() {
				defer func() {
					d.mu.Lock()
					delete(d.repairing, p)
					d.mu.Unlock()
				}()
				for _, k := range groups[p] {
					d.repairCompanions(ctx, k, up, now)
				}
				for _, x := range byProject[p] {
					if ctx.Err() == nil {
						d.repair(ctx, x.ID, now)
					}
				}
			})
		}
	}
	start(down[false], nil)
	if !previews {
		return
	}
	wg.Go(func() { // beside the ticker, which must not wait
		for ctx.Err() == nil && d.repairingProduction(down[false]) {
			select {
			case <-ctx.Done():
			case <-time.After(20 * time.Millisecond):
			}
		}
		if ctx.Err() == nil {
			start(down[true], groups)
		}
	})
}

func (d *Deployer) projectsOf(byProject map[string][]store.Deploy, groups map[string][]groupKey) map[string]bool {
	out := map[string]bool{}
	for p := range byProject {
		out[p] = true
	}
	if d.Companions != nil {
		for p := range groups {
			out[p] = true
		}
	}
	return out
}

// repairCompanions starts what an awake preview has of its own, its Redis, if
// that is down. What it held is lost, as after every stop.
func (d *Deployer) repairCompanions(ctx context.Context, k groupKey, up map[string]bool, now time.Time) {
	cs, err := d.companions(ctx, k)
	if err != nil {
		return // the preview's next wake says so
	}
	for _, c := range cs {
		if c.Container == "" { // shared: the databases' own reconciler has it
			continue
		}
		if up[c.Container] {
			d.repairs.Up(c.Container, now)
			continue
		}
		g := d.group(k)
		if !g.mu.TryLock() {
			return
		}
		if g.asleep || g.parked.Load() || g.busy > 0 || !d.repairs.Due(c.Container, now) {
			g.mu.Unlock()
			continue
		}
		g.busy++ // it does not fall asleep meanwhile
		g.mu.Unlock()
		err := d.inTurn(ctx, k, c.Up)
		if ctx.Err() == nil {
			d.repairs.Try(c.Container, now, err)
		}
		g.mu.Lock()
		g.busy--
		g.mu.Unlock()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			slog.Error("a preview's database was down, and starting it again did not work", "project", k.projectID, "preview", k.previewID, "container", c.Container, "err", err, "next_try_in", d.repairs.Wait(c.Container).String())
		default:
			slog.Warn("a preview's database was down (its container was stopped or removed outside hanrel); it runs again, empty", "project", k.projectID, "preview", k.previewID, "container", c.Container)
		}
	}
}

// upNow is how long a look waits for the health of an app that runs. A worker
// needs workerUp of it.
const upNow = 2 * workerUp

// askNow is how long an app that runs, but is not served, has for a healthy
// answer. It is not starting, and its deploys and the rest of its group wait.
const askNow = 2 * time.Second

// lockSoon is how long a look waits for a group's lock: longer than another look
// at the same group has it, to ask Docker for its containers, and shorter than a
// wake.
const lockSoon = time.Second

// dropOldOutput removes what was kept of a failed start of live deploy x once x
// is up after all: it was only slow. Otherwise hanrel logs would show that
// failure as the reason the next time x is down.
func (d *Deployer) dropOldOutput(ctx context.Context, x store.Deploy) {
	unlock, ok := d.tryLock(runKey(x.ServiceID, x.PreviewID))
	if !ok {
		return // the next look
	}
	defer unlock()
	now, err := d.Store.GetDeploy(x.ID)
	if err != nil || now.Status != "live" || now.ContainerID != x.ContainerID {
		return
	}
	s, err := d.slotOf(now)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, upNow)
	defer cancel()
	if d.waitHealthy(ctx, s, now, runtime.Container{ID: now.ContainerID, Addr: now.Addr}) == nil {
		d.dropOutput(x.ID)
		d.notDown(x.ID)
	}
}

// unrouted reports whether a host of live deploy x is down or unknown. One that
// sleeps is neither.
func (d *Deployer) unrouted(x store.Deploy) bool {
	s, err := d.slotOf(x)
	return err == nil && slices.ContainsFunc(d.hosts(s, x), func(h string) bool { return !d.Router.Routed(h) })
}

// routeKey is what d.repairs knows the route of a deploy by.
func routeKey(deployID string) string { return deployID + " route" }

// rerouteGroup gives the live deploys ids of group k their hosts back, one after
// another since each needs the group's lock, the ones that failed before last.
func (d *Deployer) rerouteGroup(ctx context.Context, k groupKey, ids []string, now time.Time) {
	key := "route " + k.projectID + " " + k.previewID
	d.mu.Lock()
	busy := d.repairing[key]
	if d.repairing == nil {
		d.repairing = map[string]bool{}
	}
	d.repairing[key] = true
	d.mu.Unlock()
	if busy {
		return
	}
	defer func() {
		d.mu.Lock()
		delete(d.repairing, key)
		d.mu.Unlock()
	}()
	var failed []string
	for _, id := range ids {
		if d.repairs.Tried(routeKey(id)) {
			failed = append(failed, id)
			continue
		}
		d.reroute(ctx, id, now)
	}
	for _, id := range failed {
		if d.repairs.Due(routeKey(id), now) {
			d.reroute(ctx, id, now)
		}
	}
}

// reroute asks live deploy id, whose container is up, for its health: one that
// has none of its hosts gets them back once it is healthy, and what was known
// against one that is served (see Unwell) is forgotten. A restore that failed halfway, for one error of Docker's, leaves it
// like that. Like repair it holds the locks of whoever would take a route away,
// and passes over what is busy.
func (d *Deployer) reroute(ctx context.Context, id string, now time.Time) {
	x, err := d.Store.GetDeploy(id)
	if err != nil {
		return
	}
	unlock, ok := d.tryLock(runKey(x.ServiceID, x.PreviewID))
	if !ok {
		return // being deployed, restored or deleted
	}
	defer unlock()
	if x, err = d.Store.GetDeploy(id); err != nil || x.Status != "live" {
		return
	}
	s, err := d.slotOf(x)
	if err != nil || (s.pv.ID != "" && s.pv.State != "active") || d.diskFor(s.pv.ID) != nil {
		return
	}
	release, ok := d.hold(ctx, d.group(s.group()), member{s: s, dep: x}, true)
	if !ok {
		return
	}
	defer release()
	served := !d.unrouted(x)
	if served && d.Unwell(x.ID) == nil {
		return
	}
	log := slog.With("project", s.p.Name, "service", s.svc.Name, "preview", s.pv.ID, "deploy", x.ID)
	addr, err := d.answering(ctx, s, x)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		d.repairs.try(routeKey(x.ID), now, err, maxRouteWait)
		vals, verr := d.SecretValues(x)
		if verr != nil {
			err = errors.New("the error cannot be redacted")
		} else {
			d.notWell(ctx, s, x, runtime.Container{ID: x.ContainerID}, askNow, vals, err)
		}
		if served {
			log.Info("a live service still does not pass its health check", "err", redact(err.Error(), vals), "next_try_in", d.repairs.Wait(routeKey(x.ID)).String())
			return
		}
		log.Warn("a live service runs but is not served yet", "err", redact(err.Error(), vals), "next_try_in", d.repairs.Wait(routeKey(x.ID)).String())
		return
	}
	for _, h := range d.hosts(s, x) {
		d.Router.Set(h, addr)
	}
	d.repairs.forget(routeKey(x.ID))
	d.well(x.ID)
	if served {
		log.Info("a live service passes its health check again")
		return
	}
	log.Warn("a live service ran without being served; it is served again")
}

// answering returns the address of x's container, which is up, once it is
// healthy. Nothing in its group sleeps, so one that is paused was left so.
func (d *Deployer) answering(ctx context.Context, s slot, x store.Deploy) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, upNow)
	defer cancel()
	if _, err := d.Runner.Unpause(ctx, x.ContainerID); err != nil {
		return "", err
	}
	c, running, err := d.Runner.Inspect(ctx, x.ContainerID)
	if err != nil {
		return "", err
	}
	if !running || c.Addr == "" {
		return "", errors.New("its container does not run")
	}
	hctx, stop := context.WithTimeout(ctx, askNow)
	defer stop()
	if err := d.waitHealthy(hctx, s, x, c); err != nil {
		return "", err
	}
	if c.Addr != x.Addr {
		return c.Addr, d.Store.SetContainer(x.ID, c.ID, c.Addr)
	}
	return c.Addr, nil
}

// repairingProduction reports whether any of the projects is at work.
func (d *Deployer) repairingProduction(projects map[string][]store.Deploy) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for p := range projects {
		if d.repairing[p] {
			return true
		}
	}
	return false
}

// repair starts live deploy id again if it is still down and hanrel did not
// stop it: it holds the locks of whoever would, and passes over what is busy.
func (d *Deployer) repair(ctx context.Context, id string, now time.Time) {
	x, err := d.Store.GetDeploy(id)
	if err != nil {
		return
	}
	unlock, ok := d.tryLock(runKey(x.ServiceID, x.PreviewID))
	if !ok {
		return // being deployed, restored or deleted
	}
	defer unlock()
	if x, err = d.Store.GetDeploy(id); err != nil || x.Status != "live" {
		return
	}
	s, err := d.slotOf(x)
	if err != nil || s.svc.Type == store.TypeCron || (s.pv.ID != "" && s.pv.State != "active") {
		return
	}
	m := member{s: s, dep: x}
	g := d.group(s.group())
	release, ok := d.hold(ctx, g, m, false)
	if !ok {
		return
	}
	defer release()
	// First of all, before any reason to leave it for later: its address is free,
	// and may be the container of somebody else by the next request.
	for _, h := range d.hosts(s, x) {
		d.Router.SetDown(h)
	}
	if !d.repairs.Due(x.ID, now) {
		return
	}
	log := slog.With("project", s.p.Name, "service", s.svc.Name, "preview", s.pv.ID, "deploy", x.ID)
	if ok, err := d.Runner.ImageExists(ctx, x.Image); err != nil {
		log.Warn("a live service is down; its image could not be looked up", "err", err)
		return
	} else if !ok {
		if x.ContainerID != "" {
			err = d.Runner.Stop(ctx, x.ContainerID)
		}
		log.Error("a live service is down and cannot be started again: "+ImageMissing, "err", errors.Join(err, d.loseImage(x)))
		return
	}
	d.wakeCompanions(ctx, s.group())
	addr := ""
	err = d.inTurn(ctx, s.group(), func(ctx context.Context) (err error) { addr, err = d.replace(ctx, m); return err })
	if ctx.Err() != nil {
		return // shutting down or deleted
	}
	d.repairs.Try(x.ID, now, err)
	if err == nil {
		d.dropOutput(x.ID) // the container has its own again
		d.well(x.ID)
	}
	if addr != "" { // healthy or not, as after a restart: it may be slow to warm
		for _, h := range d.hosts(s, x) {
			d.Router.Set(h, addr)
		}
	}
	if err != nil {
		if Refused(err) {
			d.setDown(x.ID, "it is down, and this server does not let it start now, for its memory, its disk space or a failed firewall check")
			log.Error("a live service is down, and this server does not let it start now", "err", err, "next_try_in", ReconcileEvery.String())
			return
		}
		vals, verr := d.SecretValues(x)
		if verr != nil {
			log.Error("a live service is down, and starting it again did not work", "err", "the error cannot be redacted: "+verr.Error())
			return
		}
		// As for a deploy that fails: why, in plain words, and what the app
		// printed, which goes with its container at the next try.
		var c runtime.Container
		if now, gerr := d.Store.GetDeploy(x.ID); gerr == nil {
			if c, _, gerr = d.Runner.Inspect(ctx, now.ContainerID); gerr == nil && c.ID == "" {
				gerr = d.Store.SetContainer(x.ID, "", "") // so that its logs are what is kept here
			}
			if gerr != nil {
				log.Warn("look at a service that did not come up", "err", gerr)
			}
		}
		err = errors.New(redact(d.startFailure(ctx, s, x, c, vals, err).Error(), vals))
		d.setDown(x.ID, err.Error())
		log.Error("a live service is down, and starting it again did not work", "err", err, "next_try_in", d.repairs.Wait(x.ID).String(), "output", "hanrel logs "+x.ID)
		return
	}
	log.Warn("a live service was down (its container was stopped or removed outside hanrel); it runs again")
}

// hold reports whether m, whose slot's lock the caller holds, should run, not
// being asleep, and Docker has its container up or, for up false, not. Then
// nothing in its group falls asleep, and no wake touches m, until release.
func (d *Deployer) hold(ctx context.Context, g *group, m member, up bool) (release func(), ok bool) {
	for end := time.Now().Add(lockSoon); !g.mu.TryLock(); time.Sleep(5 * time.Millisecond) {
		if ctx.Err() != nil || time.Now().After(end) {
			return nil, false // waking, falling asleep or being switched
		}
	}
	defer g.mu.Unlock()
	if g.parked.Load() || (m.public() && slices.ContainsFunc(d.hosts(m.s, m.dep), d.Router.Asleep)) {
		return nil, false
	}
	if g.asleep {
		ms, err := d.members(m.s.group())
		if err != nil || slices.ContainsFunc(sleepers(ms), func(x member) bool { return x.dep.ID == m.dep.ID }) {
			return nil, false
		}
	}
	found, err := d.Runner.Containers(ctx) // as it is now
	if err != nil || up != slices.ContainsFunc(found, func(c runtime.Found) bool { return c.ID == m.dep.ContainerID && c.Up() }) {
		return nil, false
	}
	g.busy++
	g.swaps[m.s.svc.ID] = true
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.busy--
		delete(g.swaps, m.s.svc.ID)
	}, true
}

// InTurn is inTurn for a container of a project, or of one of its previews,
// that is not a service: a database.
func (d *Deployer) InTurn(ctx context.Context, projectID, previewID string, start func(context.Context) error) error {
	return d.inTurn(ctx, groupKey{projectID: projectID, previewID: previewID}, start)
}
