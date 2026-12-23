package ghsync

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
)

const (
	// MinPollInterval is the shortest --github-poll-interval.
	MinPollInterval = 10 * time.Second
	reconcileEvery  = 10 * time.Minute // webhook mode, and a full (no ETag) listing in poll mode
	pruneEvery      = 24 * time.Hour
	deliveriesKept  = 30 * 24 * time.Hour
	maxBackoff      = 15 * time.Minute
	pollDelivery    = "poll" // Event.Delivery of synthesised events, for logs
)

// pullState is what a listing remembers of an open PR.
type pullState struct {
	SHA  string `json:"sha"`
	Ref  string `json:"ref"`
	Fork bool   `json:"fork"`
}

// Poll reconciles every linked repo with GitHub until ctx ends: at
// startup, then every interval, or every X-Poll-Interval when GitHub asks for
// longer. interval 0 is webhook mode: every 10 minutes. Events go through
// Start's loop, the webhook path, so Start must have been called. A rate limited
// cycle backs off: doubling, at least GitHub's Retry-After or rate limit
// reset, at most 15 minutes. Delivery ids older than 30 days are pruned
// once a day.
func (c *Controller) Poll(ctx context.Context, interval time.Duration) {
	c.init()
	after := c.after
	if after == nil {
		after = time.After
	}
	every := cmp.Or(interval, reconcileEvery)
	var lastFull, lastPrune time.Time
	var wait, backoff time.Duration
	for {
		select {
		case <-ctx.Done():
			return
		case <-after(wait):
		}
		now := time.Now()
		if now.Sub(lastPrune) >= pruneEvery {
			if err := c.Store.PruneDeliveries(now.Add(-deliveriesKept)); err != nil {
				slog.Warn("prune webhook deliveries", "err", err)
			}
			lastPrune = now
		}
		// The first cycle, and one every 10 minutes, lists without ETags,
		// so an item the per page ETags cannot see is still found.
		full := now.Sub(lastFull) >= reconcileEvery
		hint, err := c.cycle(ctx, full)
		if err == nil && full { // per repo errors do not count: they are logged in cycle
			lastFull = now
		}
		wait = max(every, hint)
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, github.ErrRateLimited):
			backoff = min(max(2*backoff, every), maxBackoff)
			wait = max(wait, backoff, min(github.RetryAfter(err), maxBackoff))
			slog.Warn("github poll rate limited, backing off", "wait", wait, "err", err)
		case err != nil:
			backoff = 0
			slog.Warn("github poll", "err", err)
		default:
			backoff = 0
		}
	}
}

// cycle reconciles installations, then every linked repo of a bound,
// unsuspended installation, handing the events to Start's loop. hint is the largest
// X-Poll-Interval seen. A rate limit ends the cycle and is returned; any
// other per repo error (a permission 403, a repo gone) is logged and the
// cycle goes on to the next repo, so err is only box wide.
func (c *Controller) cycle(ctx context.Context, full bool) (hint time.Duration, err error) {
	gh, err := c.client()
	if errors.Is(err, store.ErrNotFound) {
		return 0, nil // no GitHub App yet
	}
	if err != nil {
		return 0, err
	}
	evs, err := c.installationEvents(ctx, gh)
	if err != nil {
		return 0, err
	}
	if _, err := c.deliver(ctx, evs); err != nil { // compared with the store, so a failed one comes back next cycle
		return 0, err
	}
	ps, err := c.Store.AllProjects()
	if err != nil {
		return 0, err
	}
	for _, p := range ps {
		if p.GitHubRepoID == 0 {
			continue
		}
		if ok, err := c.mayPoll(p); !ok {
			if err != nil {
				slog.Warn("github poll", "project", p.Name, "err", err)
			}
			continue
		}
		l, h, err := c.reconcile(ctx, gh, p, full)
		hint = max(hint, h)
		if errors.Is(err, github.ErrRateLimited) {
			return hint, fmt.Errorf("%s: %w", p.Name, err)
		}
		if err != nil {
			slog.Warn("github poll", "project", p.Name, "err", err)
			continue
		}
		failed, err := c.deliver(ctx, l.evs)
		if serr := c.save(l, failed); serr != nil {
			slog.Warn("github poll", "project", p.Name, "err", serr)
		}
		if err != nil {
			return hint, fmt.Errorf("%s: %w", p.Name, err)
		}
	}
	return hint, nil
}

// mayPoll reports whether p's stored installation is bound to p's team and
// not suspended: no token is minted for any other.
func (c *Controller) mayPoll(p store.Project) (bool, error) {
	if p.Deleting { // if that ends early, the next listing finds what it missed
		return false, nil
	}
	return c.linked(p)
}

// linked is mayPoll, for a project being deleted too.
func (c *Controller) linked(p store.Project) (bool, error) {
	team, err := c.Store.InstallationTeam(p.InstallationID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil || team != p.TeamID {
		return false, err
	}
	off, err := c.Store.InstallationSuspended(p.InstallationID)
	return err == nil && !off, err
}

// deliver has Start's loop handle evs in order and returns those to try again
// (see passing). A rate limit or ctx ending stops it: that event and the ones
// after it are all to try again, and the error is returned. It waits for each
// event before sending the next, so a long listing holds one place in the
// queue, never the ones webhooks need.
func (c *Controller) deliver(ctx context.Context, evs []github.Event) (failed []github.Event, err error) {
	for i, ev := range evs {
		it := item{ev: ev, done: make(chan error, 1)}
		select {
		case c.queue <- it:
		case <-ctx.Done():
			return append(failed, evs[i:]...), ctx.Err()
		}
		select {
		case err = <-it.done:
		case <-ctx.Done():
			return append(failed, evs[i:]...), ctx.Err()
		}
		if errors.Is(err, github.ErrRateLimited) {
			return append(failed, evs[i:]...), err
		}
		if passing(err) {
			failed = append(failed, ev)
		}
	}
	return failed, nil
}

// installationEvents compares GitHub's installations with the bound ones: a
// bound installation GitHub no longer lists is install_gone, a changed
// suspension install_suspended or install_unsuspended.
func (c *Controller) installationEvents(ctx context.Context, gh *github.Client) ([]github.Event, error) {
	bound, err := c.Store.BoundInstallations()
	if err != nil || len(bound) == 0 {
		return nil, err
	}
	live, err := gh.Installations(ctx)
	if err != nil {
		return nil, err
	}
	var evs []github.Event
	for _, b := range bound {
		i := slices.IndexFunc(live, func(x github.Installation) bool { return x.ID == b.ID })
		ev := github.Event{Delivery: pollDelivery, Polled: true, InstallationID: b.ID}
		switch {
		case i < 0:
			ev.Kind = github.EventInstallGone
		case live[i].Suspended && !b.Suspended:
			ev.Kind = github.EventInstallSuspended
		case !live[i].Suspended && b.Suspended:
			ev.Kind = github.EventInstallUnsuspended
		default:
			continue
		}
		evs = append(evs, ev)
	}
	return evs, nil
}

// Reconcile lists a linked repo's branches and open pulls (with stored
// ETags), diffs them against the stored snapshot, and returns the same
// Events the webhook path produces, recording the new snapshot. The first
// listing of a repo only records it: branches and PRs that predate it build
// nothing, as with webhooks, which see only what happens after the link.
func (c *Controller) Reconcile(ctx context.Context, p store.Project) ([]github.Event, error) {
	gh, err := c.client()
	if err != nil {
		return nil, err
	}
	l, _, err := c.reconcile(ctx, gh, p, false)
	if err != nil {
		return nil, err
	}
	return l.evs, c.save(l, nil)
}

// listing is one repo's new listing, not yet recorded, and its events.
type listing struct {
	snap       store.GitHubPoll // Branches and Pulls unset until save
	oldB, newB map[string]string
	oldP, newP map[int]pullState
	evs        []github.Event
}

// save records l as the repo's snapshot, except what the failed events
// reported: that stays as it was before, and its list is fetched without
// ETags next time, so the next cycle finds the same change again. It runs
// after the events were handled, so a crash repeats events, never loses one.
func (c *Controller) save(l listing, failed []github.Event) error {
	for _, ev := range failed {
		switch ev.Kind {
		case github.EventPush, github.EventBranchDeleted:
			restore(l.newB, l.oldB, ev.Branch)
			l.snap.BranchesETag = ""
		case github.EventPROpen, github.EventPRClosed:
			restore(l.newP, l.oldP, ev.PR)
			l.snap.PullsETag = ""
		}
	}
	bj, err := json.Marshal(l.newB)
	if err != nil {
		return err
	}
	pj, err := json.Marshal(l.newP)
	if err != nil {
		return err
	}
	l.snap.Branches, l.snap.Pulls = string(bj), string(pj)
	return c.Store.SaveGitHubPoll(l.snap)
}

// restore makes m's entry k what it is in old.
func restore[K comparable, V any](m, old map[K]V, k K) {
	if v, ok := old[k]; ok {
		m[k] = v
	} else {
		delete(m, k)
	}
}

// reconcile lists p's repo; the caller handles the events, then calls save.
// full lists without ETags, and first asks GitHub for the repo's current
// name, so a rename no webhook reported does not break clones.
func (c *Controller) reconcile(ctx context.Context, gh *github.Client, p store.Project, full bool) (listing, time.Duration, error) {
	if full {
		name, err := gh.RepoFullName(ctx, repoOf(p))
		if err == nil {
			_, err = c.Store.RefreshRepoInstallation(p.GitHubRepoID, p.InstallationID, name)
		}
		if errors.Is(err, github.ErrRateLimited) {
			return listing{}, 0, err
		}
		if err != nil {
			slog.Warn("github repo name", "project", p.Name, "err", err) // list under the known name
		} else {
			p.GitHubRepo = name
		}
	}
	snap, err := c.Store.GitHubPoll(p.GitHubRepoID)
	seed := errors.Is(err, store.ErrNotFound)
	if err != nil && !seed {
		return listing{}, 0, err
	}
	oldB, oldP := map[string]string{}, map[int]pullState{}
	if !seed {
		if err := errors.Join(json.Unmarshal([]byte(snap.Branches), &oldB), json.Unmarshal([]byte(snap.Pulls), &oldP)); err != nil {
			return listing{}, 0, fmt.Errorf("github poll snapshot: %w", err)
		}
	}
	if full || seed {
		snap.BranchesETag, snap.PullsETag = "", ""
	}
	r := repoOf(p)
	bs, bTag, bSame, bPoll, err := gh.Branches(ctx, r, snap.BranchesETag)
	if err != nil {
		return listing{}, bPoll, err
	}
	pulls, pTag, pSame, pPoll, err := gh.OpenPulls(ctx, r, snap.PullsETag)
	hint := max(bPoll, pPoll)
	if err != nil {
		return listing{}, hint, err
	}
	newB, newP := oldB, oldP
	if !bSame {
		newB = map[string]string{}
		for _, b := range bs {
			newB[b.Name] = b.SHA
		}
	}
	if !pSame {
		newP = map[int]pullState{}
		for _, pr := range pulls {
			if pr.HeadRepoID != 0 { // a deleted head repo is a closed PR, as in ParseEvent
				newP[pr.Number] = pullState{SHA: pr.HeadSHA, Ref: pr.HeadRef, Fork: pr.Fork}
			}
		}
	}
	l := listing{snap: store.GitHubPoll{RepoID: p.GitHubRepoID, BranchesETag: bTag, PullsETag: pTag}, oldB: oldB, newB: newB, oldP: oldP, newP: newP}
	if seed {
		return l, hint, nil
	}
	l.evs = diff(oldB, newB, oldP, newP)
	for i := range l.evs {
		ev := &l.evs[i]
		ev.Delivery, ev.Polled = pollDelivery, true
		ev.InstallationID, ev.RepoID, ev.Repo = p.InstallationID, p.GitHubRepoID, p.GitHubRepo
	}
	return l, hint, nil
}

// diff turns two listings into webhook events, in a fixed order: pushes,
// PR opens (and head changes), PR closes, branch deletes, each sorted. The
// events carry no repo or installation; the caller adds them.
func diff(oldB, newB map[string]string, oldP, newP map[int]pullState) []github.Event {
	var evs []github.Event
	for _, name := range slices.Sorted(maps.Keys(newB)) {
		if sha, ok := oldB[name]; !ok || sha != newB[name] {
			evs = append(evs, github.Event{Kind: github.EventPush, Branch: name, SHA: newB[name]})
		}
	}
	for _, n := range slices.Sorted(maps.Keys(newP)) {
		if old, ok := oldP[n]; !ok || old != newP[n] {
			s := newP[n]
			evs = append(evs, github.Event{Kind: github.EventPROpen, PR: n, HeadRef: s.Ref, SHA: s.SHA, Fork: s.Fork})
		}
	}
	for _, n := range slices.Sorted(maps.Keys(oldP)) {
		if _, ok := newP[n]; !ok {
			s := oldP[n]
			evs = append(evs, github.Event{Kind: github.EventPRClosed, PR: n, HeadRef: s.Ref, SHA: s.SHA, Fork: s.Fork})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(oldB)) {
		if _, ok := newB[name]; !ok {
			evs = append(evs, github.Event{Kind: github.EventBranchDeleted, Branch: name})
		}
	}
	return evs
}
