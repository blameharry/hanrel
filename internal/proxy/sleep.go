package proxy

import (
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
	maxHeldTotal = 1000             // requests waiting on the box
	holdTimeout  = 30 * time.Second // one request's wait
	wakeRetry    = 10 * time.Second // after a failed wake, before the next try
)

// nap is one group of hosts asleep together. Router.mu guards it.
type nap struct {
	wake   func()
	held   int
	waking chan struct{}            // closed when the running wake ends; nil without one
	failed time.Time                // when the last wake left a host asleep
	left   map[string]chan struct{} // by host: closed when it stops sleeping
}

// target is the host whose route serves host. Everything about a request
// (route, nap, use, open connections) goes by it. The caller holds mu.
func (r *Router) target(host string) string { return normalize(host) }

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
// must Set every host it could wake. Hosts already asleep join the others; if
// all are, or on any refusal, nothing changes and Sleep returns false.
//
// The check and the change are one step under the lock that begin takes, so a
// request is either counted before (and refuses the sleep) or held after.
func (r *Router) Sleep(hosts []string, idleSince time.Time, wake func()) bool {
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
func (r *Router) SetAsleep(hosts []string, wake func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nap(hosts, wake)
}

func (r *Router) nap(hosts []string, wake func()) {
	n := &nap{wake: wake, left: map[string]chan struct{}{}}
	for _, h := range hosts {
		h = normalize(h)
		r.endNap(h)
		n.left[h] = make(chan struct{})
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
// has ended, starting one if none runs. The wake belongs to no request: a client that leaves does
// not stop it. Otherwise hold answers the request and returns false.
func (r *Router) hold(w http.ResponseWriter, req *http.Request) bool {
	r.mu.Lock()
	host := r.target(req.Host)
	n := r.naps[host]
	switch {
	case n == nil: // awake by now
		r.mu.Unlock()
		return true
	case n.waking == nil && time.Since(n.failed) < wakeRetry:
		r.mu.Unlock()
		wakeFailed(w)
		return false
	case n.held >= maxHeld || r.held >= maxHeldTotal:
		r.mu.Unlock()
		unavailable(w, http.StatusServiceUnavailable, time.Second, "This service is waking up and too many requests are waiting for it.")
		return false
	}
	if n.waking == nil {
		n.waking = make(chan struct{})
		go r.wake(n)
	}
	waking, left := n.waking, n.left[host]
	n.held++
	r.held++
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		n.held--
		r.held--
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
		return false // nobody is left to answer
	case <-t.C:
		unavailable(w, http.StatusGatewayTimeout, 5*time.Second, "This service is asleep and is taking too long to wake up.")
		return false
	}
}

func (r *Router) wake(n *nap) {
	n.wake()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, x := range r.naps {
		if x == n {
			n.failed = time.Now()
			break
		}
	}
	close(n.waking)
	n.waking = nil
}

func wakeFailed(w http.ResponseWriter) {
	unavailable(w, http.StatusServiceUnavailable, wakeRetry, "This service was asleep and could not be started. Its logs say why.")
}

func unavailable(w http.ResponseWriter, code int, retry time.Duration, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())))
	w.WriteHeader(code)
	_, _ = io.WriteString(w, msg) // client went away; nothing to do
}
