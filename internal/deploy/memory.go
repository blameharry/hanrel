package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// What a wake may take of the box. Production and previews never compete: a
// preview (a fork's included) cannot hold a turn production waits for, and its
// memory is production's when that runs short.

const (
	wakeStarts         = 8               // stopped containers starting at once: production's, and as many of previews
	projectTurns       = 4               // of those, one project's at most
	reclaimBatch       = 4               // previews stopped at once when production needs memory
	reclaimGrace       = time.Second     // for them after SIGTERM: a visitor is waiting
	defaultReclaimWait = 3 * time.Second // see Deployer.ReclaimWait
)

// inTurn runs start, which starts a container of k, once k has a turn, the
// egress policy is in place and there is enough free memory. The turn lasts
// until start returns, health check included, or ctx ends.
func (d *Deployer) inTurn(ctx context.Context, k groupKey, start func(context.Context) error) error {
	kind := "production"
	if k.previewID != "" {
		kind = "preview"
	}
	// The project's own first: one that has used up its share waits here,
	// without a place of the box's.
	for _, t := range []struct {
		key string
		n   int
	}{{kind + "/" + k.projectID, projectTurns}, {kind, wakeStarts}} {
		c := d.turn(t.key, t.n)
		select {
		case c <- struct{}{}:
			defer func() { <-c }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := d.CheckEgress(ctx); err != nil {
		return fmt.Errorf("%w: egress: %w", errRefused, err)
	}
	if err := d.diskFor(k.previewID); err != nil {
		return fmt.Errorf("%w: %w", errRefused, err)
	}
	if err := d.room(ctx, k); err != nil {
		return err
	}
	return start(ctx)
}

// ponytail: two small channels per project that ever woke, never freed.
func (d *Deployer) turn(key string, n int) chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.turns == nil {
		d.turns = map[string]chan struct{}{}
	}
	c := d.turns[key]
	if c == nil {
		c = make(chan struct{}, n)
		d.turns[key] = c
	}
	return c
}

// free reports whether one nth of the box's memory is available.
func (d *Deployer) free(nth uint64) bool {
	if d.Memory == nil {
		return true
	}
	avail, total := d.Memory()
	return avail >= total/nth
}

// MemoryFree reports whether a preview may start something without making room
// first.
func (d *Deployer) MemoryFree() bool { return d.free(10) }

// room makes sure a tenth of the box's memory is free before a container of k
// starts, so that waking services cannot push the ones that never sleep out of
// memory. A preview may stop paused previews for that, the longest idle first.
// Production stops any preview, awake or not (reclaim), and then other
// production services that are paused.
func (d *Deployer) room(ctx context.Context, k groupKey) error {
	production := k.previewID == ""
	if production {
		if d.free(10) {
			return nil
		}
		one := d.turn("reclaim", 1) // two at once would stop twice as much as needed
		select {
		case one <- struct{}{}:
			defer func() { <-one }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	until := time.Now().Add(cmp.Or(d.ReclaimWait, defaultReclaimWait))
	for !d.free(10) {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Costs nobody anything: also what the previews below leave idle.
		if d.StopIdle != nil {
			start := time.Now()
			stopped := d.StopIdle(ctx)
			until = until.Add(time.Since(start)) // not the wait it is meant for
			if stopped {
				continue
			}
		}
		if production && d.reclaim(ctx, until) {
			continue
		}
		if !d.haltOldest(ctx, production) && !d.free(10) { // what a failed stop did stop may be enough
			return fmt.Errorf("%w: under a tenth of the box's memory is free", errRefused)
		}
	}
	return nil
}

// haltOldest stops the paused group idle the longest, of previews or of
// production, and reports whether there was one. It never waits for a group's
// lock: the caller holds one.
func (d *Deployer) haltOldest(ctx context.Context, production bool) bool {
	d.mu.Lock()
	groups := make(map[groupKey]*group, len(d.groups))
	for k, g := range d.groups {
		if (k.previewID == "") == production {
			groups[k] = g
		}
	}
	d.mu.Unlock()
	var key groupKey
	var oldest *group
	for k, g := range groups {
		if !g.mu.TryLock() {
			continue
		}
		if !g.asleep || g.halted || g.busy > 0 || (oldest != nil && !g.since.Before(oldest.since)) {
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
	ms, ids, err := d.sleeping(ctx, key)
	if err == nil {
		err = d.halt(ctx, oldest, ms, ids, haltGrace)
	}
	if err != nil {
		slog.Warn("stop a paused service for memory", "project", key.projectID, "preview", key.previewID, "err", err)
	}
	return err == nil
}

// victim is a preview, or a replaced deploy of one, with something running.
type victim struct {
	k    groupKey
	g    *group
	rank int // 0 is paused, 1 awake, 2 awake with a request open
	used time.Time
}

// reclaim stops previews to free memory for production: paused ones first,
// then awake ones, the least recently used first and those with an open
// request last. A preview that is waking up is told to give up. It reports
// false when no preview is left to stop.
//
// A preview's lock can be held for minutes (a replaced container that takes
// its drainSeconds, a private service being restored), so it is waited for
// only until the time given, and then passed over.
func (d *Deployer) reclaim(ctx context.Context, until time.Time) bool {
	keys, err := d.previewGroups()
	if err != nil {
		slog.Error("make room for production", "err", err)
		return false
	}
	var victims, waking []victim
	for _, k := range keys {
		g := d.group(k)
		if !g.mu.TryLock() {
			waking = append(waking, victim{k: k, g: g})
			continue
		}
		if v, ok := d.victim(k, g, false); ok {
			victims = append(victims, v)
		}
		g.mu.Unlock()
	}
	slices.SortFunc(victims, func(a, b victim) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), a.used.Compare(b.used))
	})
	// A batch is of one rank. If none of it can be stopped, the next one is
	// tried: a preview that never stops must not shield the others.
	for len(victims) > 0 && ctx.Err() == nil {
		n := 1
		for n < min(len(victims), reclaimBatch) && victims[n].rank == victims[0].rank {
			n++
		}
		var stopped atomic.Bool
		var wg sync.WaitGroup
		for _, v := range victims[:n] {
			wg.Go(func() {
				if d.park(ctx, v.k, v.g, false) {
					stopped.Store(true)
				}
			})
		}
		wg.Wait()
		if stopped.Load() || d.free(10) { // park is false for one failed stop, though the others may do
			return true
		}
		victims = victims[n:]
	}
	d.mu.Lock()
	for _, v := range waking {
		if cancel := d.wakes[v.k]; cancel != nil {
			cancel()
		}
	}
	d.mu.Unlock()
	for len(waking) > 0 && ctx.Err() == nil && time.Now().Before(until) {
		for _, v := range waking {
			if v.g.mu.TryLock() { // it has stopped what it started; look again
				v.g.mu.Unlock()
				return true
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// previewGroups are the groups of every preview with a live deploy and of the
// replaced deploys seen so far.
func (d *Deployer) previewGroups() ([]groupKey, error) {
	live, err := d.Store.ListLiveDeploys()
	if err != nil {
		return nil, err
	}
	seen := map[groupKey]bool{}
	for _, x := range live {
		if x.PreviewID != "" {
			seen[groupKey{projectID: x.ProjectID, previewID: x.PreviewID}] = true
		}
	}
	for k := range d.replacedGroups() {
		seen[k] = true
	}
	keys := make([]groupKey, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	return keys, nil
}

// victim describes k if there is something in it to stop. One that a deploy is
// being released into, or that waits to be restored, is left alone. With
// stopped, one whose containers are all stopped but still there counts too.
// g.mu must be held.
func (d *Deployer) victim(k groupKey, g *group, stopped bool) (victim, bool) {
	ms, err := d.members(k)
	if err != nil || g.busy > 0 {
		return victim{}, false
	}
	if !stopped && g.halted && (g.parked.Load() || len(sleepers(ms)) == len(ms)) {
		return victim{}, false // all of it is stopped
	}
	hosts := d.publicHosts(ms)
	if !slices.ContainsFunc(ms, func(m member) bool { return m.dep.ContainerID != "" }) ||
		slices.ContainsFunc(hosts, func(h string) bool { return !d.Router.Routed(h) }) {
		return victim{}, false
	}
	v := victim{k: k, g: g, rank: 1, used: d.Router.LastUsed(hosts)}
	switch {
	case g.asleep && (stopped || !g.halted):
		v.rank, v.used = 0, g.since
	case d.Router.InUse(hosts):
		v.rank = 2
	}
	return v, true
}

// park stops all of preview k, what never sleeps included. The next request
// wakes it, and what never sleeps comes back by itself once a fifth of the
// memory is free (sleepGroup). With remove its containers go, not only stop:
// that is what frees the disk they wrote to.
func (d *Deployer) park(ctx context.Context, k groupKey, g *group, remove bool) bool {
	if !g.mu.TryLock() {
		return false
	}
	defer g.mu.Unlock()
	v, ok := d.victim(k, g, remove)
	if !ok {
		return false
	}
	ms, err := d.members(k)
	cs, cerr := d.companions(ctx, k)
	if err := errors.Join(err, cerr); err != nil {
		slog.Warn("stop a preview to make room", "project", k.projectID, "preview", k.previewID, "err", err)
		return false
	}
	var ids []string
	for _, m := range ms {
		if m.dep.ContainerID != "" {
			ids = append(ids, m.dep.ContainerID)
		}
	}
	ids = append(ids, own(cs)...)
	// Held before anything stops, whatever is open on it: a route must not
	// outlive its container.
	hosts := d.publicHosts(ms)
	if slices.ContainsFunc(hosts, func(h string) bool { return !d.Router.Asleep(h) }) {
		d.Router.SetAsleep(hosts, d.waker(k))
	}
	g.asleep, g.since = true, v.used
	// Before the stops: if one fails, those that worked come back all the same.
	g.parked.Store(len(sleepers(ms)) != len(ms))
	if err := d.halt(ctx, g, ms, ids, reclaimGrace); err != nil {
		slog.Warn("stop a preview to make room", "project", k.projectID, "preview", k.previewID, "err", err)
		return false
	}
	if remove {
		if !g.asleep { // halt found one routed after all
			return false
		}
		g.holdBack(time.Now())
		if err := d.removeContainers(ctx, ms); err != nil {
			slog.Warn("remove the containers of a preview for disk space", "project", k.projectID, "preview", k.previewID, "err", err)
			return false
		}
	}
	slog.Info("stopped a preview to make room for production", "project", k.projectID, "preview", k.previewID, "deploy", k.deployID)
	return true
}

// wakeOf returns the context of a wake of preview k, which reclaim can end,
// and its release.
func (d *Deployer) wakeOf(ctx context.Context, k groupKey) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.wakes == nil {
		d.wakes = map[groupKey]context.CancelFunc{}
	}
	d.wakes[k] = cancel
	return ctx, func() {
		d.mu.Lock()
		delete(d.wakes, k)
		d.mu.Unlock()
		cancel()
	}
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
