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
// Start's queue, the webhook path, so Start must have been called. A rate limited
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
// unsuspended installation, queueing the events. hint is the largest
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
	if err := c.enqueueAll(ctx, evs); err != nil {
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
		evs, h, err := c.reconcile(ctx, gh, p, full)
		hint = max(hint, h)
		if errors.Is(err, github.ErrRateLimited) {
			return hint, fmt.Errorf("%s: %w", p.Name, err)
		}
		if err != nil {
			slog.Warn("github poll", "project", p.Name, "err", err)
			continue
		}
		if err := c.enqueueAll(ctx, evs); err != nil {
			return hint, err
		}
	}
	return hint, nil
}

// mayPoll reports whether p's stored installation is bound to p's team and
// not suspended: no token is minted for any other.
func (c *Controller) mayPoll(p store.Project) (bool, error) {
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

// enqueueAll queues evs for Start's loop in order, waiting for room.
// ponytail: while it holds the queue full (hundreds of events at once), the
// webhook receiver's non blocking Enqueue answers 503 and GitHub does not
// redeliver on its own; the next reconcile catches the change. A separate
// queue for polled events if that ever happens in practice.
func (c *Controller) enqueueAll(ctx context.Context, evs []github.Event) error {
	for _, ev := range evs {
		select {
		case c.queue <- ev:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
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
// Events the webhook path produces. The first listing of a repo only
// records the snapshot: branches and PRs that predate it build nothing,
// as with webhooks, which see only what happens after the link.
func (c *Controller) Reconcile(ctx context.Context, p store.Project) ([]github.Event, error) {
	gh, err := c.client()
	if err != nil {
		return nil, err
	}
	evs, _, err := c.reconcile(ctx, gh, p, false)
	return evs, err
}

// reconcile is Reconcile; full lists without ETags. The snapshot is saved
// before the events are handled.
// ponytail: an event queued but not yet handled when hanrel stops is lost
// (the snapshot already has it), like a webhook whose handling failed; the
// next push to that branch or PR catches up.
func (c *Controller) reconcile(ctx context.Context, gh *github.Client, p store.Project, full bool) ([]github.Event, time.Duration, error) {
	snap, err := c.Store.GitHubPoll(p.GitHubRepoID)
	seed := errors.Is(err, store.ErrNotFound)
	if err != nil && !seed {
		return nil, 0, err
	}
	oldB, oldP := map[string]string{}, map[int]pullState{}
	if !seed {
		if err := errors.Join(json.Unmarshal([]byte(snap.Branches), &oldB), json.Unmarshal([]byte(snap.Pulls), &oldP)); err != nil {
			return nil, 0, fmt.Errorf("github poll snapshot: %w", err)
		}
	}
	if full || seed {
		snap.BranchesETag, snap.PullsETag = "", ""
	}
	r := repoOf(p)
	bs, bTag, bSame, bPoll, err := gh.Branches(ctx, r, snap.BranchesETag)
	if err != nil {
		return nil, bPoll, err
	}
	pulls, pTag, pSame, pPoll, err := gh.OpenPulls(ctx, r, snap.PullsETag)
	hint := max(bPoll, pPoll)
	if err != nil {
		return nil, hint, err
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
	bj, err := json.Marshal(newB)
	if err != nil {
		return nil, hint, err
	}
	pj, err := json.Marshal(newP)
	if err != nil {
		return nil, hint, err
	}
	snap = store.GitHubPoll{RepoID: p.GitHubRepoID, BranchesETag: bTag, PullsETag: pTag, Branches: string(bj), Pulls: string(pj)}
	if err := c.Store.SaveGitHubPoll(snap); err != nil {
		return nil, hint, err
	}
	if seed {
		return nil, hint, nil
	}
	evs := diff(oldB, newB, oldP, newP)
	for i := range evs {
		evs[i].Delivery, evs[i].Polled = pollDelivery, true
		evs[i].InstallationID, evs[i].RepoID, evs[i].Repo = p.InstallationID, p.GitHubRepoID, p.GitHubRepo
	}
	return evs, hint, nil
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
