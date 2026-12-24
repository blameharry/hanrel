package proxy

import (
	"cmp"
	"context"
	"io"
	"net/http"
	"strconv"
	"time"
)

// asleepRoute is the route of a host whose service sleeps. It is never an
// address: begin does not hand it to the transport.
const asleepRoute = "asleep"

// The bounds on what requests to sleeping hosts can cost.
const (
	maxHeld      = 100              // requests waiting for one wake
	maxHeldTotal = 1000             // requests waiting on the box, for production and for previews each
	holdTimeout  = 30 * time.Second // one request's wait
	wakeRetry    = 10 * time.Second // after a failed wake, before the next try
	leaveGrace   = 5 * time.Second  // a wake nobody waits for any more goes on this long
)

// nap is one group of hosts asleep together. Router.mu guards it.
type nap struct {
	wake   func(gone context.Context)
	held   int
	kind   int                      // index in Router.held: previews and production do not share a bound
	cancel context.CancelFunc       // ends the running wake's gone
	keep   bool                     // a client was told that the running wake goes on
	waking chan struct{}            // closed when the running wake ends; nil without one
	failed time.Time                // when the last wake left a host asleep
	why    string                   // what its visitors read then, see Explain
	left   map[string]chan struct{} // by host: closed when it stops sleeping
}

// endNap forgets that host sleeps and lets its held requests go on, without
// waiting for the other hosts of its nap. The caller holds mu.
func (r *Router) endNap(host string) {
	if n := r.naps[host]; n != nil {
		close(n.left[host])
		delete(n.left, host)
		delete(r.naps, host)
	}
}

// Sleep puts hosts to sleep unless one of them has a request in flight, was
// used after idleSince, or is not served now. From then on no request reaches
// their upstreams: requests are held, and the first one calls wake, which
// must Set every host it could wake. gone ends when every client that waited
// has left; the wake may stop then. Hosts already asleep join the others; if
// all are, or on any refusal, nothing changes and Sleep returns false.
//
// The check and the change are one step under the lock that begin takes, so a
// request is either counted before (and refuses the sleep) or held after.
func (r *Router) Sleep(hosts []string, idleSince time.Time, wake func(gone context.Context)) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	awake := false
	for _, h := range hosts {
		h = normalize(h)
		up, ok := r.routes[h]
		if up == asleepRoute {
			continue
		}
		if !ok || up == "" || r.active[up] > 0 || r.used[h].After(idleSince) {
			return false
		}
		awake = true
	}
	if awake {
		r.nap(hosts, wake)
	}
	return awake
}

// SetAsleep makes hosts sleep whatever they are doing: for services found
// asleep at startup.
func (r *Router) SetAsleep(hosts []string, wake func(gone context.Context)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nap(hosts, wake)
}

func (r *Router) nap(hosts []string, wake func(gone context.Context)) {
	n := &nap{wake: wake, left: map[string]chan struct{}{}}
	for _, h := range hosts {
		h = normalize(h)
		r.endNap(h)
		n.left[h] = make(chan struct{})
		if isPreviewHost(h) {
			n.kind = 1
		}
		r.routes[h] = asleepRoute
		r.naps[h] = n
		delete(r.retired, h)
	}
}

// Asleep reports whether host sleeps.
func (r *Router) Asleep(host string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.naps[normalize(host)] != nil
}

// The states of a host whose service sleeps.
const (
	NapAsleep = "asleep"
	NapWaking = "waking"
	NapFailed = "failed" // asleep, and the last wake did not work
)

// Nap returns the state of a sleeping host, "" for any other.
func (r *Router) Nap(host string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := r.naps[normalize(host)]
	switch {
	case n == nil:
		return ""
	case n.waking != nil:
		return NapWaking
	case !n.failed.IsZero():
		return NapFailed
	}
	return NapAsleep
}

// InUse reports whether a request to any of hosts is in flight.
func (r *Router) InUse(hosts []string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, h := range hosts {
		if r.active[r.routes[normalize(h)]] > 0 {
			return true
		}
	}
	return false
}

// LastUsed is when a request to any of hosts last began or ended, or when one
// of them was last Set.
func (r *Router) LastUsed(hosts []string) time.Time {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var last time.Time
	for _, h := range hosts {
		if t := r.used[normalize(h)]; t.After(last) {
			last = t
		}
	}
	return last
}

// Routed reports whether host is served or asleep: not down, retired or unknown.
func (r *Router) Routed(host string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.routes[normalize(host)] != ""
}

// hold keeps a request to a sleeping host until the host is awake or its wake
// has ended, starting one if none runs. The wake is no single request's: it goes on while
// anyone waits, and a moment longer. Otherwise hold answers the request and returns false.
func (r *Router) hold(w http.ResponseWriter, req *http.Request) bool {
	r.mu.Lock()
	host := r.target(req.Host)
	n := r.naps[host]
	switch {
	case n == nil: // awake by now
		r.mu.Unlock()
		return true
	case n.waking == nil && time.Since(n.failed) < wakeRetry:
		why := n.why
		r.mu.Unlock()
		wakeFailed(w, why)
		return false
	case n.held >= maxHeld || r.held[n.kind] >= maxHeldTotal:
		r.mu.Unlock()
		unavailable(w, http.StatusServiceUnavailable, time.Second, "This service is waking up and too many requests are waiting for it.")
		return false
	}
	if n.waking == nil {
		n.waking, n.keep, n.why = make(chan struct{}), false, ""
		go r.wake(n) //nolint:gosec // G118: the wake is shared, so no request's context may end it (abandon does)
	}
	waking, left := n.waking, n.left[host]
	n.held++
	r.held[n.kind]++
	r.mu.Unlock()
	gone, late := false, false
	defer func() {
		r.mu.Lock()
		n.held--
		r.held[n.kind]--
		n.keep = n.keep || late
		if gone && n.held == 0 && n.waking == waking {
			time.AfterFunc(r.leaveGrace, func() { r.abandon(n, waking) })
		}
		r.mu.Unlock()
	}()
	t := time.NewTimer(r.holdTimeout)
	defer t.Stop()
	select {
	case <-left:
		return true
	case <-waking:
		return true
	case <-req.Context().Done():
		gone = true
		return false // nobody is left to answer
	case <-t.C:
		late = true
		unavailable(w, http.StatusGatewayTimeout, 5*time.Second, "This service is asleep and is taking too long to wake up.")
		return false
	}
}

// abandon tells the wake that closes waking that nobody waits for it, unless
// somebody does again or was promised it goes on.
func (r *Router) abandon(n *nap, waking chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n.waking == waking && n.held == 0 && !n.keep {
		n.cancel()
	}
}

func (r *Router) wake(n *nap) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		gone, cancel := context.WithCancel(context.Background())
		n.cancel = cancel
		r.mu.Unlock()
		n.wake(gone)
		r.mu.Lock()
		abandoned := gone.Err() != nil
		cancel()
		if !abandoned {
			break
		}
		if n.held == 0 || len(n.left) == 0 { // not a failure: the next request tries at once
			close(n.waking)
			n.waking = nil
			return
		}
		// Somebody came while it was ending.
	}
	for _, x := range r.naps {
		if x == n {
			n.failed = time.Now()
			break
		}
	}
	close(n.waking)
	n.waking = nil
}

// Explain sets what the visitors of sleeping hosts read when the wake that is
// going on ends without one, instead of that the logs say why.
func (r *Router) Explain(hosts []string, why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range hosts {
		if n := r.naps[normalize(h)]; n != nil {
			n.why = why
		}
	}
}

func (r *Router) why(host string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if n := r.naps[r.target(host)]; n != nil {
		return n.why
	}
	return ""
}

func wakeFailed(w http.ResponseWriter, why string) {
	unavailable(w, http.StatusServiceUnavailable, wakeRetry, cmp.Or(why, "This service was asleep and could not be started. Its logs say why."))
}

func unavailable(w http.ResponseWriter, code int, retry time.Duration, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())))
	w.WriteHeader(code)
	_, _ = io.WriteString(w, msg) //nolint:gosec // G705: only hanrel's own texts, as text/plain with nosniff. An error is a client that went away
}
