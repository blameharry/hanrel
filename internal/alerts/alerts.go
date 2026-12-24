// Package alerts tells a team's webhooks when something of theirs breaks, and
// once it is fine again.
//
// It finds no problem itself: every LookEvery it compares what the rest of
// hanrel has on record with its own table of what is wrong. So nothing waits for
// an alert, and neither a restart nor a webhook that is down loses or repeats
// one. A message that a webhook took right before hanrel was killed can come
// twice: it is recorded after the answer.
package alerts

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// Kinds of alerts.
const (
	KindDeploy   = "deploy"
	KindApp      = "app"
	KindDatabase = "database"
	KindBackup   = "backup"
	KindCron     = "cron"
	KindDisk     = "disk" // of the server, for the team that owns it
)

// Kinds are all of them.
var Kinds = []string{KindDeploy, KindApp, KindDatabase, KindBackup, KindCron, KindDisk}

const (
	// LookEvery is how often the records are compared.
	LookEvery = 15 * time.Second
	// settle is how long after everything was restored an app or a database may
	// take to come back before that is a problem, or a recovery.
	settle = 2 * time.Minute
	// calm is how long after its last crash something is fine again. Docker
	// starts a container again within a minute.
	calm    = 10 * time.Minute
	maxCalm = 6 * time.Hour
	// againAfter is the least time between two messages about one problem that
	// keeps happening, and lastsAfter about one that just goes on.
	againAfter = 6 * time.Hour
	lastsAfter = 24 * time.Hour
	// keepClosed is how long something that is fine again is remembered, to tell
	// one that comes and goes, and to tell a webhook that did not answer.
	keepClosed = 24 * time.Hour
)

// A webhook gets at most this many messages in any hour: half at once, and the
// other half over the hour. What waits goes out with the next one. Each has its
// own, so that one that is down takes nothing from the others.
const perHour = 20

// Records is what the deployer knows and the database does not.
// *deploy.Deployer has it.
type Records interface {
	Trouble(deployID string) *deploy.Unwell
	Resting(deployID string) string
	Disk() (deploy.DiskStatus, bool)
}

// Manager sends alerts. Set the exported fields before use; it must not be
// copied.
type Manager struct {
	Store   *store.Store
	Key     []byte
	Records Records
	// DashboardURL is where the links go, without a slash at its end; "" is no
	// links.
	DashboardURL string
	// Born is when hanrel started. What crashes from then on until everything is
	// back went down with the server, or waited for something that did.
	Born time.Time
	// HTTP reaches the webhooks; nil is Client(). Tests replace it.
	HTTP *http.Client
	// Settle and Calm replace settle and calm in tests, Every LookEvery.
	Settle, Calm, Every time.Duration

	clientOnce sync.Once
	wg         sync.WaitGroup // deliveries

	settled map[bool]time.Time // of previews or not: until then apps and databases may still be coming back; only Run has it

	mu     sync.Mutex
	limits map[string]*rate.Limiter // by webhook
	busy   map[string]bool          // webhooks that are being sent to
	tries  map[string]try
}

type try struct {
	failed int
	next   time.Time
}

// Run looks until ctx ends, and then waits for what is being sent. production
// and previews are closed once those are back after the start.
func (m *Manager) Run(ctx context.Context, production, previews <-chan struct{}) {
	defer m.wg.Wait()
	select {
	case <-production:
	case <-ctx.Done():
		return
	}
	back := time.Now().Add(or(m.Settle, settle))
	m.settled = map[bool]time.Time{false: back, true: back.AddDate(100, 0, 0)} // previews: not yet
	t := time.NewTicker(or(m.Every, LookEvery))
	defer t.Stop()
	for {
		if err := m.look(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Error("alerts", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-previews:
			m.settled[true] = time.Now().Add(or(m.Settle, settle))
			previews = nil
		case <-t.C:
		}
	}
}

func or(d, usual time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return usual
}

// look brings the table up to date, and starts sending what is news. Only Run
// calls it, so no two looks are ever at work.
func (m *Manager) look(ctx context.Context, now time.Time) error {
	old, err := m.Store.Alerts()
	if err != nil {
		return err
	}
	open := map[string]string{}
	for _, a := range old {
		if a.ClosedAt == nil {
			open[a.Key] = a.Title
		}
	}
	seen, err := m.observe(now, open)
	if err != nil {
		return err
	}
	all, put, drop := m.compare(old, seen, now)
	if err := m.Store.ChangeAlerts(put, drop); err != nil {
		return err
	}
	return m.deliver(ctx, all, now)
}

// compare returns what the table is from now on, and what of it to write and to
// delete.
func (m *Manager) compare(old []store.Alert, seen map[string]sight, now time.Time) (all, put []store.Alert, drop []string) {
	starting := func(s sight) bool {
		return comesBack(s.Kind) && (now.Before(m.settled[s.Preview]) || (s.at.After(m.Born) && s.at.Before(m.settled[s.Preview])))
	}
	known := map[string]bool{}
	for _, a := range old {
		known[a.Key] = true
		s, there := seen[a.Key]
		if !there || s.state == off || s.TeamID != a.TeamID || (a.ClosedAt != nil && now.Sub(*a.ClosedAt) > keepClosed) {
			drop = append(drop, a.Key) // gone, or meant to be off: that is no recovery
			continue
		}
		was := a
		switch {
		case s.state == unknown, comesBack(a.Kind) && now.Before(m.settled[a.Preview]), s.state == bad && starting(s):
		case s.state == fine:
			if a.ClosedAt != nil {
				break
			}
			if a.GoneAt == nil {
				a.GoneAt = &now
			}
			if now.Sub(*a.GoneAt) >= m.patience(a) {
				a.ClosedAt = &now
			}
		default:
			again := s.at.After(a.LastAt)
			switch {
			case a.ClosedAt != nil && !s.at.IsZero() && !again:
				// The same one, seen from its record: it was closed for good.
			case a.ClosedAt != nil || (again && a.Kind == KindDeploy): // a new one
				if a.ClosedAt != nil {
					a.Returns++
				}
				a.Since = s.at
				if a.Since.IsZero() {
					a.Since = now
				}
				if !a.Since.After(was.Since) {
					a.Since = was.Since.Add(1)
				}
				a.LastAt, a.Count = a.Since, max(s.count, 1)
			case again:
				a.LastAt = s.at
				if a.Count++; s.count > 0 {
					a.Count = s.count
				}
			}
			if a.ClosedAt == nil || !a.Since.Equal(was.Since) {
				a.GoneAt, a.ClosedAt = nil, nil
				a.Title, a.Subject, a.Reason, a.Path = s.Title, s.Subject, s.Reason, s.Path
			}
		}
		all = append(all, a)
		if changed(was, a) {
			put = append(put, a)
		}
	}
	for key, s := range seen {
		if known[key] || s.state != bad {
			continue
		}
		if starting(s) {
			continue
		}
		a := s.Alert
		a.Key, a.Since, a.Count = key, s.at, max(s.count, 1)
		if a.Since.IsZero() {
			a.Since = now
		}
		a.LastAt = a.Since
		all, put = append(all, a), append(put, a)
	}
	slices.SortFunc(all, func(a, b store.Alert) int { return a.Since.Compare(b.Since) })
	return all, put, drop
}

// comesBack is whether a start of hanrel or of the server takes it down, or
// makes hanrel forget why it was.
func comesBack(kind string) bool { return kind == KindApp || kind == KindDatabase }

// patience is how long a has to be fine before that is said. One that came back
// gets twice as long each time, so that coming and going is one problem. People
// deploy again and again until it works, and want to hear at once that it did.
func (m *Manager) patience(a store.Alert) time.Duration {
	if a.Returns == 0 || a.Kind == KindDeploy {
		return 0
	}
	return min(or(m.Calm, calm)<<min(a.Returns, 10), maxCalm)
}

func changed(a, b store.Alert) bool {
	same := func(x, y *time.Time) bool { return (x == nil) == (y == nil) && (x == nil || x.Equal(*y)) }
	return a.Title != b.Title || a.Subject != b.Subject || a.Reason != b.Reason || a.Path != b.Path || !a.Since.Equal(b.Since) || !a.LastAt.Equal(b.LastAt) || a.Count != b.Count || !same(a.GoneAt, b.GoneAt) || !same(a.ClosedAt, b.ClosedAt)
}

// deliver starts sending every webhook what it is due.
func (m *Manager) deliver(ctx context.Context, all []store.Alert, now time.Time) error {
	hooks, err := m.Store.Webhooks("")
	if err != nil || len(hooks) == 0 {
		return err
	}
	list, err := m.Store.AlertsSent()
	if err != nil {
		return err
	}
	sent := map[[2]string]store.Sent{}
	for _, s := range list {
		sent[[2]string{s.WebhookID, s.Key}] = s
	}
	for _, w := range hooks {
		m.mu.Lock()
		wait := m.busy[w.ID] || now.Before(m.tries[w.ID].next)
		m.mu.Unlock()
		if wait {
			continue
		}
		var items []item
		var quiet []store.Sent
		for _, a := range all {
			s, told := sent[[2]string{w.ID, a.Key}]
			it, skip := due(w, a, s, told, now)
			if skip {
				quiet = append(quiet, store.Sent{Key: a.Key, Since: a.Since, At: now, Old: true})
			} else if it != "" {
				items = append(items, item{Alert: a, state: it})
			}
		}
		if len(quiet) > 0 {
			if err := m.Store.RecordSent(w.ID, quiet, false); err != nil {
				return err
			}
		}
		if len(items) == 0 || !m.allow(w.ID, now) {
			continue
		}
		m.mu.Lock()
		if m.busy == nil {
			m.busy = map[string]bool{}
		}
		m.busy[w.ID] = true
		m.mu.Unlock()
		m.wg.Go(func() {
			defer func() {
				m.mu.Lock()
				delete(m.busy, w.ID)
				m.mu.Unlock()
			}()
			m.send(ctx, w, items, now)
		})
	}
	return nil
}

// due is what w is to be told of a now, "" for nothing, given what it was told
// last. skip is that it is to be told nothing of this time that a is wrong,
// unless it goes on: a was open before w was there.
func due(w store.Webhook, a store.Alert, last store.Sent, told bool, now time.Time) (state string, skip bool) {
	wants, news := w.Wants(a)
	told = told && last.Since.Equal(a.Since)
	switch {
	case !wants:
	case a.ClosedAt != nil:
		switch {
		case told && !last.Old && !last.Closed:
			return stateFine, false
		case !told && news:
			return stateOver, false
		}
	case !told && !news:
		return "", true
	case !told:
		return stateNew, false
	case a.Kind == KindDeploy: // it is over, and the next one is news
	case a.LastAt.After(last.At) && now.Sub(last.At) >= againAfter,
		now.Sub(last.At) >= lastsAfter && a.GoneAt == nil && slices.Contains([]string{KindApp, KindDatabase, KindDisk}, a.Kind):
		return stateStill, false
	}
	return "", false
}

// allow takes one of the messages a webhook may get now.
// ponytail: in memory, so a restart of hanrel starts the hour anew. What was
// sent is on record, so that alone sends nothing.
func (m *Manager) allow(id string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.limits == nil {
		m.limits = map[string]*rate.Limiter{}
	}
	if m.limits[id] == nil {
		m.limits[id] = rate.NewLimiter(rate.Every(time.Hour/(perHour/2)), perHour/2)
	}
	return m.limits[id].AllowN(now, 1)
}

// send sends w as many of items as fit in one message, and records them once w
// took it. The rest go with the next look.
func (m *Manager) send(ctx context.Context, w store.Webhook, items []item, now time.Time) {
	body, n := m.message(w.Format, items)
	err := m.post(ctx, w, body)
	if ctx.Err() != nil && err != nil {
		return // shutting down: the next start sends it
	}
	if err != nil {
		m.mu.Lock()
		if m.tries == nil {
			m.tries = map[string]try{}
		}
		t := m.tries[w.ID]
		t.failed++
		t.next = time.Now().Add(retry(t.failed))
		m.tries[w.ID] = t
		m.mu.Unlock()
		slog.Warn("a webhook did not take an alert", "webhook", w.ID, "host", w.Host, "err", err, "tries", t.failed)
		if err := m.Store.WebhookFailed(w, err.Error()); err != nil {
			slog.Error("alerts", "err", err)
		}
		return
	}
	m.Reset(w.ID)
	told := make([]store.Sent, n)
	for i, it := range items[:n] {
		told[i] = store.Sent{Key: it.Key, Since: it.Since, At: now, Closed: it.ClosedAt != nil}
	}
	if err := m.Store.RecordSent(w.ID, told, true); err != nil {
		slog.Error("alerts: record what was sent; it may be sent again", "webhook", w.ID, "err", err)
	}
}

// retry is how long after so many failures in a row the next try is.
func retry(failed int) time.Duration {
	waits := []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour}
	return waits[min(failed, len(waits))-1]
}

// Reset lets the next message to a webhook go out without waiting for the next
// try, as when its URL was changed.
func (m *Manager) Reset(webhookID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.tries, webhookID)
}

// Test sends w a message that says it is a test, and returns why w did not take
// it, with what the other side said: that is for the owner who asked, and is
// neither stored nor logged.
func (m *Manager) Test(ctx context.Context, w store.Webhook) error {
	body, _ := m.message(w.Format, nil)
	if err := m.post(ctx, w, body); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if serr := m.Store.WebhookFailed(w, err.Error()); serr != nil {
			slog.Error("alerts", "err", serr)
		}
		if e, ok := errors.AsType[*notTaken](err); ok && e.said != "" {
			return errors.New(e.why + ": " + e.said)
		}
		return err
	}
	m.Reset(w.ID)
	if err := m.Store.RecordSent(w.ID, nil, true); err != nil {
		slog.Error("alerts", "err", err) // it did arrive
	}
	return nil
}

// open is w's URL.
func (m *Manager) open(w store.Webhook) (string, error) {
	raw, err := secrets.Open(m.Key, w.URL)
	if err != nil {
		return "", errors.New("its URL cannot be read; set it again")
	}
	return string(raw), nil
}
