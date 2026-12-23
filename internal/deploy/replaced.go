package deploy

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

// The per-push URL of a preview deploy that a newer push replaced goes on
// serving that deploy, from its image, for as long as the image is kept
// (keepPreviewImages). It sleeps like a group of its own, and starts out
// stopped. Its container has no name on the preview's network, where the name
// is its successor's, and calls the preview's current private services.

const (
	maxReplaced    = 4                // containers of replaced deploys on the box, paused ones included
	replacedStay   = 10 * time.Second // idle time before one makes way for another
	replacedFinish = 5 * time.Second  // for its last open requests, once its URL is gone or asleep
)

func replacedKey(s slot, dep store.Deploy) groupKey {
	return groupKey{projectID: s.p.ID, previewID: s.pv.ID, deployID: dep.ID}
}

// keepable reports whether dep can be served after it was replaced: not with
// a disk, which two containers must never write.
func keepable(s slot, dep store.Deploy) bool {
	return s.pv.ID != "" && store.Public(s.svc.Type) && dep.Image != "" && dep.Config.DiskPath == ""
}

// keepURL sets the per-push host of dep, just replaced. asleep means no
// container of it serves now; otherwise its route stays as it is.
func (d *Deployer) keepURL(s slot, dep store.Deploy, asleep bool) {
	hosts := d.hosts(s, dep)
	switch {
	case s.pv.ID == "" || len(hosts) < 2:
	case !keepable(s, dep):
		d.Router.SetRetired(hosts[1])
	case asleep:
		d.Router.SetAsleep(hosts[1:], d.waker(replacedKey(s, dep)))
	}
}

// stopReplaced stops the container of prev, which was replaced and has
// drained. Its per-push host sleeps from here on, if it has one to keep.
func (d *Deployer) stopReplaced(ctx context.Context, s slot, prev store.Deploy) error {
	k := replacedKey(s, prev)
	g := d.group(k)
	g.mu.Lock()
	defer g.mu.Unlock()
	now, err := d.Store.GetDeploy(prev.ID) // its container may have changed before the lock
	if err != nil {
		return err
	}
	if ms, err := d.members(k); err == nil && len(ms) == 1 { // else torn down or pruned meanwhile
		d.keepURL(s, now, true)
		d.finishRequests(ctx, now.Addr) // its URL took new ones during the drain
	}
	g.asleep, g.halted = true, true
	if now.ContainerID == "" {
		return nil
	}
	// A preview that is being stopped has its hosts until that gets to them.
	d.Router.Vacate(now.Addr)
	if err := d.Runner.Stop(ctx, now.ContainerID); err != nil {
		return err
	}
	if s.pv.ID == "" {
		return nil
	}
	return d.Store.SetContainer(now.ID, "", "")
}

// finishRequests waits a moment for the requests that were sent to addr before
// its last route went.
func (d *Deployer) finishRequests(ctx context.Context, addr string) {
	if addr == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, replacedFinish)
	defer cancel()
	_ = d.Router.WaitIdle(ctx, addr) // what is still open then is cut
}

// replacedMember is the member of a replaced deploy's group: none once its
// image, URL, service or preview is gone.
func (d *Deployer) replacedMember(k groupKey) ([]member, error) {
	x, err := d.Store.GetDeploy(k.deployID)
	if err != nil {
		return nil, err
	}
	s, err := d.slotOf(x)
	if err != nil || s.pv.State != "active" || x.Status != "superseded" || !keepable(s, x) {
		return nil, err
	}
	m := member{s: s, dep: x, replaced: true}
	if hosts := d.hosts(s, x); len(hosts) != 2 || !d.Router.Routed(hosts[1]) {
		return nil, nil
	}
	return []member{m}, nil
}

// replacedGroups returns the groups of replaced deploys seen so far.
func (d *Deployer) replacedGroups() map[groupKey]*group {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[groupKey]*group{}
	for k, g := range d.groups {
		if k.deployID != "" {
			out[k] = g
		}
	}
	return out
}

// replacedAwake reports whether a replaced deploy of preview k is awake.
func (d *Deployer) replacedAwake(k groupKey) bool {
	for rk, g := range d.replacedGroups() {
		if rk.projectID != k.projectID || rk.previewID != k.previewID {
			continue
		}
		if !g.mu.TryLock() {
			return true // changing right now
		}
		asleep := g.asleep
		g.mu.Unlock()
		if !asleep {
			return true
		}
	}
	return false
}

// wakeReplaced wakes the replaced deploy k, after what it may call in its
// preview.
func (d *Deployer) wakeReplaced(ctx context.Context, k groupKey) {
	g := d.group(k)
	g.mu.Lock() // before the preview falls asleep again, replacedAwake sees k
	defer g.mu.Unlock()
	d.wakeBackends(ctx, groupKey{projectID: k.projectID, previewID: k.previewID})
	if g.halted && !d.makeWay(ctx, k) {
		slog.Warn("wake: too many replaced deploys are awake", "deploy", k.deployID)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	d.wake(ctx, k, g)
}

// wakeBackends wakes the preview k if it sleeps and has a private service or
// a companion.
func (d *Deployer) wakeBackends(ctx context.Context, k groupKey) {
	bg := d.group(k)
	bg.mu.Lock()
	defer bg.mu.Unlock()
	if !bg.asleep {
		return
	}
	ms, err := d.members(k)
	cs, cerr := d.companions(ctx, k)
	if err := errors.Join(err, cerr); err != nil {
		slog.Error("wake", "preview", k.previewID, "err", err)
		return
	}
	if len(cs) > 0 || slices.ContainsFunc(ms, func(m member) bool { return m.s.svc.Type == store.TypePrivate }) {
		ctx, cancel := context.WithTimeout(ctx, wakeTimeout)
		defer cancel()
		d.wake(ctx, k, bg)
	}
}

// makeWay leaves room for k's container among the maxReplaced: it stops idle
// others, the longest idle first, and reports false if too many are in use.
// The caller holds k's lock.
func (d *Deployer) makeWay(ctx context.Context, k groupKey) bool {
	d.replacing.Lock()
	defer d.replacing.Unlock()
	type other struct {
		k    groupKey
		g    *group
		used time.Time
	}
	n := 0
	var others []other
	for rk, g := range d.replacedGroups() {
		if rk == k {
			continue
		}
		if !g.mu.TryLock() { // waking or stopping right now
			n++
			continue
		}
		if !g.halted {
			n++
			if ms, err := d.members(rk); err == nil {
				others = append(others, other{rk, g, d.Router.LastUsed(d.publicHosts(ms))})
			}
		}
		g.mu.Unlock()
	}
	slices.SortFunc(others, func(a, b other) int { return a.used.Compare(b.used) })
	for _, o := range others {
		if n < maxReplaced {
			break
		}
		if o.g.mu.TryLock() {
			if d.evict(ctx, o.k, o.g) {
				n--
			}
			o.g.mu.Unlock()
		}
	}
	if n >= maxReplaced {
		return false
	}
	d.group(k).halted = false // counts from here on
	return true
}

// evict stops the replaced deploy k unless it was in use a moment ago. g.mu
// must be held.
func (d *Deployer) evict(ctx context.Context, k groupKey, g *group) bool {
	ms, err := d.members(k)
	if err != nil {
		return false
	}
	if !g.asleep && !d.Router.Sleep(d.publicHosts(ms), time.Now().Add(-replacedStay), d.waker(k)) {
		return false
	}
	g.asleep = true
	ms, ids, err := d.sleeping(ctx, k)
	if err == nil {
		err = d.halt(ctx, g, ms, ids, haltGrace)
	}
	if err != nil {
		slog.Warn("stop a replaced deploy", "deploy", k.deployID, "err", err)
		return false
	}
	return true
}

// dropReplaced ends the per-push URL of x, a deploy of a preview that is not
// live, with end (Router.SetRetired or Delete), stops the container serving
// it, and returns x without it.
func (d *Deployer) dropReplaced(ctx context.Context, s slot, x store.Deploy, end func(string)) store.Deploy {
	hosts := d.hosts(s, x)
	if len(hosts) != 2 {
		return x
	}
	k := replacedKey(s, x)
	g := d.group(k)
	g.mu.Lock() // a wake that began before is over; a later one finds no route
	defer g.mu.Unlock()
	if d.Router.Routed(hosts[1]) {
		end(hosts[1])
	}
	now, err := d.Store.GetDeploy(x.ID)
	if err != nil {
		return x
	}
	x.ContainerID, x.Addr = now.ContainerID, now.Addr
	g.asleep, g.halted = true, true
	if x.ContainerID != "" {
		d.finishRequests(ctx, x.Addr)
		if err := d.Runner.Stop(ctx, x.ContainerID); err != nil {
			slog.Warn("stop replaced deploy", "deploy", x.ID, "err", err)
			return x
		}
		x.ContainerID, x.Addr = "", ""
		if err := d.Store.SetContainer(x.ID, "", ""); err != nil {
			slog.Warn("record stopped container", "deploy", x.ID, "err", err)
		}
	}
	d.mu.Lock()
	delete(d.groups, k)
	d.mu.Unlock()
	return x
}
