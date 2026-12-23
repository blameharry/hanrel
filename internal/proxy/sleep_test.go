package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func future() time.Time { return time.Now().Add(time.Hour) }

func noWake(t *testing.T) func(context.Context) {
	return func(context.Context) { t.Error("woken") }
}

// eventually waits for something another goroutine is about to do.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never happened: " + what)
		}
	}
}

func (r *Router) waiting() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held[0] + r.held[1]
}

func TestSleepOnlyWhenIdle(t *testing.T) {
	up := upstream(t, "up", nil)
	r := NewRouter()
	hosts := []string{"a.test", "b.test"}
	if r.Sleep(hosts, future(), noWake(t)) {
		t.Fatal("hosts without a route slept")
	}
	r.Set("a.test", addr(up))
	r.SetDown("b.test")
	if r.Sleep(hosts, future(), noWake(t)) {
		t.Fatal("a host that is down slept")
	}
	r.Set("b.test", addr(up))
	before := time.Now()
	if do(t, r, "b.test", nil); r.LastUsed(hosts).Before(before) {
		t.Fatal("a request is not a use")
	}
	if r.Sleep(hosts, before, noWake(t)) {
		t.Fatal("slept although one host was just used")
	}
	if !r.Sleep(hosts, future(), noWake(t)) {
		t.Fatal("idle hosts did not sleep")
	}
	if r.Sleep(hosts, future(), noWake(t)) {
		t.Fatal("hosts already asleep slept again")
	}
	if !r.Has("a.test") {
		t.Fatal("a sleeping host is not known: it would lose its certificate")
	}
}

// An open stream or WebSocket is not idle, however long nothing moves on it.
func TestOpenConnectionsKeepAwake(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if !upgrade {
				_ = http.NewResponseController(w).Flush()
				<-release
				return
			}
			c, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = c.Close() }()
			_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			_, _ = io.Copy(io.Discard, c)
		}))
		t.Cleanup(srv.Close)
		r := NewRouter()
		r.Set("ws.test", addr(srv))
		front := httptest.NewServer(r)
		t.Cleanup(front.Close)
		c, err := net.Dial("tcp", addr(front))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: ws.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		if _, err := c.Read(make([]byte, 1)); err != nil { // the response has begun
			t.Fatal(err)
		}
		if r.Sleep([]string{"ws.test"}, future(), noWake(t)) {
			t.Fatalf("slept under an open connection (upgrade %v)", upgrade)
		}
		close(release)
		_ = c.Close()
		eventually(t, "sleep once the connection closed", func() bool {
			return r.Sleep([]string{"ws.test"}, future(), noWake(t))
		})
	}
}

func TestOneWakeForManyRequests(t *testing.T) {
	up := upstream(t, "up", nil)
	r := NewRouter()
	r.Set("a.test", addr(up))
	r.Set("b.test", addr(up))
	var wakes atomic.Int32
	release := make(chan struct{})
	r.Sleep([]string{"a.test", "b.test"}, future(), func(context.Context) {
		wakes.Add(1)
		<-release
		r.Set("a.test", addr(up))
		r.Set("b.test", addr(up))
	})
	// The client that started the wake leaves; the wake goes on.
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan struct{})
	go func() {
		defer close(first)
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://a.test/", nil).WithContext(ctx))
	}()
	eventually(t, "the first request held", func() bool { return r.waiting() == 1 })
	cancel()
	<-first
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "http://"+[]string{"a.test", "b.test"}[i%2]+"/", strings.NewReader("body")))
			if w.Code != http.StatusOK || w.Body.String() != "up" {
				t.Errorf("held request: %d %q", w.Code, w.Body)
			}
		})
	}
	eventually(t, "all requests held", func() bool { return r.waiting() == 40 })
	close(release)
	wg.Wait()
	if n := wakes.Load(); n != 1 || r.waiting() != 0 {
		t.Fatalf("%d wakes, %d still counted as waiting", n, r.waiting())
	}
}

func TestHoldBounds(t *testing.T) {
	r := NewRouter()
	release := make(chan struct{})
	r.SetAsleep([]string{"a.test"}, func(context.Context) { <-release })
	var wg sync.WaitGroup
	for range maxHeld {
		wg.Go(func() { do(t, r, "a.test", nil) })
	}
	eventually(t, "a full queue", func() bool { return r.waiting() == maxHeld })
	if w := do(t, r, "a.test", nil); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("past the queue: %d", w.Code)
	}
	close(release)
	wg.Wait()

	r.SetAsleep([]string{"b.test"}, func(context.Context) {})
	r.held[0] = maxHeldTotal
	if w := do(t, r, "b.test", nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("past the box's queue: %d", w.Code)
	}
	r.held[0] = 0

	r.holdTimeout = time.Millisecond
	forever := make(chan struct{})
	defer close(forever)
	r.SetAsleep([]string{"c.test"}, func(context.Context) { <-forever })
	if w := do(t, r, "c.test", nil); w.Code != http.StatusGatewayTimeout {
		t.Fatalf("a wake that never ends: %d", w.Code)
	}
}

// A failed wake is a clear error, and is not tried again for every request.
func TestFailedWake(t *testing.T) {
	up := upstream(t, "up", nil)
	r := NewRouter()
	var wakes atomic.Int32
	r.SetAsleep([]string{"good.test", "bad.test"}, func(context.Context) {
		wakes.Add(1)
		r.Set("good.test", addr(up)) // one of two came up
	})
	for range 3 {
		if w := do(t, r, "bad.test", nil); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "could not be started") {
			t.Fatalf("failed wake: %d %q", w.Code, w.Body)
		}
	}
	if w := do(t, r, "good.test", nil); w.Code != http.StatusOK {
		t.Fatalf("the host that woke: %d", w.Code)
	}
	if n := wakes.Load(); n != 1 {
		t.Fatalf("%d wakes", n)
	}
	r.naps["bad.test"].failed = time.Now().Add(-wakeRetry)
	do(t, r, "bad.test", nil)
	if n := wakes.Load(); n != 2 {
		t.Fatalf("%d wakes after the pause between tries", n)
	}
}

// A host removed, retired or routed elsewhere while asleep forgets its nap.
func TestAsleepHostChanges(t *testing.T) {
	up := upstream(t, "new", nil)
	r := NewRouter()
	hosts := []string{"gone.test", "old.test", "moved.test"}
	r.SetAsleep(hosts, noWake(t))
	r.Delete("gone.test")
	r.SetRetired("old.test")
	r.Set("moved.test", addr(up))
	for i, want := range []int{http.StatusNotFound, http.StatusGone, http.StatusOK} {
		if w := do(t, r, hosts[i], nil); w.Code != want {
			t.Errorf("%s: %d, want %d", hosts[i], w.Code, want)
		}
	}
	if len(r.naps) != 0 || len(r.used) != 1 {
		t.Fatalf("left behind: %d naps, %d uses", len(r.naps), len(r.used))
	}
}

// Requests race the sleeper: each one is served, and none reaches an upstream
// that is asleep.
func TestRequestsRaceSleep(t *testing.T) {
	var asleep atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		if asleep.Load() {
			t.Error("a request reached a sleeping upstream")
		}
	}))
	t.Cleanup(srv.Close)
	r := NewRouter()
	r.Set("a.test", addr(srv))
	var mu sync.Mutex // the deployer's group lock
	stop := make(chan struct{})
	sleeper := make(chan struct{})
	go func() {
		defer close(sleeper)
		for {
			select {
			case <-stop:
				return
			default:
			}
			mu.Lock()
			if r.Sleep([]string{"a.test"}, future(), func(context.Context) {
				mu.Lock()
				defer mu.Unlock()
				asleep.Store(false)
				r.Set("a.test", addr(srv))
			}) {
				asleep.Store(true)
			}
			mu.Unlock()
		}
	}()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				if w := do(t, r, "a.test", nil); w.Code != http.StatusOK && !strings.Contains(w.Body.String(), "could not be started") {
					t.Errorf("status %d %q", w.Code, w.Body)
				}
			}
		})
	}
	wg.Wait()
	close(stop)
	<-sleeper
}

// A custom domain is its service's host in everything sleep does: a request
// to it wakes the service, counts as a use, and keeps it awake while open.
func TestCustomDomainSleep(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/slow" {
			close(entered)
			<-release
		}
		_, _ = io.WriteString(w, "shop")
	}))
	t.Cleanup(srv.Close)
	r := NewRouter()
	hosts := []string{"shop.base.test"}
	r.Set("shop.base.test", addr(srv))
	r.SetAlias("www.shop.test", "shop.base.test")
	var wakes atomic.Int32
	sleep := func(before time.Time) bool {
		return r.Sleep(hosts, before, func(context.Context) {
			wakes.Add(1)
			r.Set("shop.base.test", addr(srv))
		})
	}
	if !sleep(future()) || !r.Has("www.shop.test") {
		t.Fatal("did not sleep, or the custom domain is unknown while asleep")
	}
	if w := do(t, r, "WWW.shop.test:443", nil); w.Code != http.StatusOK || w.Body.String() != "shop" || wakes.Load() != 1 {
		t.Fatalf("custom domain: %d %q, %d wakes", w.Code, w.Body, wakes.Load())
	}
	time.Sleep(time.Millisecond)
	before := time.Now()
	do(t, r, "www.shop.test", nil)
	if sleep(before) || r.LastUsed(hosts).Before(before) {
		t.Fatal("a request to the custom domain is not a use of the service")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://www.shop.test/slow", nil))
	}()
	<-entered
	if sleep(future()) {
		t.Fatal("slept under a request open on the custom domain")
	}
	close(release)
	<-done
	if !sleep(future()) {
		t.Fatal("did not sleep after it")
	}
	// A service that cannot wake says so there too, and a removed domain is unknown.
	r.SetAsleep(hosts, func(context.Context) {})
	if w := do(t, r, "www.shop.test", nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed wake: %d", w.Code)
	}
	r.DeleteAlias("www.shop.test")
	if w := do(t, r, "www.shop.test", nil); w.Code != http.StatusNotFound {
		t.Fatalf("removed domain: %d", w.Code)
	}
}

// When everybody who waited has left, the wake is told so after a moment, and
// that is no failure. While somebody waits, or was told it goes on, it is not.
func TestAbandonedWake(t *testing.T) {
	r := NewRouter()
	r.leaveGrace = 10 * time.Millisecond
	started, ended := make(chan struct{}, 9), make(chan bool, 9)
	sleep := func(host string, enough <-chan struct{}) {
		r.SetAsleep([]string{host}, func(gone context.Context) {
			started <- struct{}{}
			select {
			case <-gone.Done():
				ended <- true
			case <-enough:
				ended <- false
			}
		})
	}
	visit := func(host string) (leave func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		n := r.waiting()
		go func() {
			defer close(done)
			r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil).WithContext(ctx))
		}()
		eventually(t, "held", func() bool { return r.waiting() == n+1 })
		return func() { cancel(); <-done }
	}
	sleep("a.test", nil)
	leaveA, leaveB := visit("a.test"), visit("a.test")
	<-started
	leaveA()
	select {
	case <-ended:
		t.Fatal("ended while a client waits")
	case <-time.After(50 * time.Millisecond):
	}
	leaveB()
	if !<-ended {
		t.Fatal("went on")
	}
	eventually(t, "the wake to end", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.naps["a.test"].waking == nil
	})
	leave := visit("a.test") // tries at once: nothing failed
	<-started
	leave()
	<-ended

	// A client that got a 504 was told the wake goes on.
	enough := make(chan struct{})
	sleep("b.test", enough)
	r.holdTimeout = 30 * time.Millisecond
	leave = visit("b.test")
	<-started
	if w := do(t, r, "b.test", nil); w.Code != http.StatusGatewayTimeout {
		t.Fatalf("%d", w.Code)
	}
	leave()
	select {
	case <-ended:
		t.Fatal("ended after a promise")
	case <-time.After(50 * time.Millisecond):
	}
	close(enough)
	<-ended
}

// Requests to sleeping previews never use up production's places in the queue.
func TestHeldPreviewsLeaveRoomForProduction(t *testing.T) {
	up := upstream(t, "up", nil)
	r := NewRouter()
	r.held[1] = maxHeldTotal
	r.SetAsleep([]string{"app-git-x.test"}, noWake(t))
	if w := do(t, r, "app-git-x.test", nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("preview past the bound: %d", w.Code)
	}
	r.SetAsleep([]string{"app.test"}, func(context.Context) { r.Set("app.test", addr(up)) })
	if w := do(t, r, "app.test", nil); w.Code != http.StatusOK {
		t.Fatalf("production: %d", w.Code)
	}
}

func TestNap(t *testing.T) {
	up := upstream(t, "up", nil)
	r := NewRouter()
	r.Set("a.test", addr(up))
	release := make(chan bool)
	r.SetAsleep([]string{"b.test"}, func(context.Context) {
		if <-release {
			r.Set("b.test", addr(up))
		}
	})
	if a, b, c := r.Nap("a.test"), r.Nap("B.test:443"), r.Nap("c.test"); a != "" || b != NapAsleep || c != "" {
		t.Fatalf("%q %q %q", a, b, c)
	}
	for _, step := range []struct {
		works bool
		after string
	}{{false, NapFailed}, {true, ""}} {
		done := make(chan struct{})
		go func() { do(t, r, "b.test", nil); close(done) }()
		eventually(t, "waking", func() bool { return r.Nap("b.test") == NapWaking })
		release <- step.works
		<-done
		eventually(t, "ended as "+step.after, func() bool { return r.Nap("b.test") == step.after })
		r.mu.Lock() // the next wake need not wait 10 s
		if n := r.naps["b.test"]; n != nil {
			n.failed = n.failed.Add(-wakeRetry)
		}
		r.mu.Unlock()
	}
}

// Whatever had an address before a container starts there leads nowhere.
func TestVacate(t *testing.T) {
	r := NewRouter()
	r.Set("a.test", "127.0.0.1:1")
	r.Set("b.test", "127.0.0.1:2")
	r.SetDown("c.test")
	if !r.Routes("127.0.0.1:1") || r.Routes("127.0.0.1:3") || r.Routes("") {
		t.Fatal("Routes")
	}
	r.Vacate("127.0.0.1:1")
	r.Vacate("")
	if r.Routes("127.0.0.1:1") || !r.Routes("127.0.0.1:2") {
		t.Fatal("Vacate")
	}
	if w := do(t, r, "a.test", nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("answers %d", w.Code)
	}
}
