package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A custom domain's requests keep a replaced container up like its target's
// do, and it answers 503 while the target restarts.
func TestAliasDrainAndDown(t *testing.T) {
	in, out := make(chan struct{}), make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(in)
		<-out
	}))
	defer slow.Close()
	r := NewRouter()
	r.Set("web.ex.com", addr(slow))
	r.SetAlias("www.shop.org", "web.ex.com")
	done := make(chan struct{})
	go func() {
		defer close(done)
		do(t, r, "www.shop.org", nil)
	}()
	<-in
	r.SetDown("web.ex.com")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := r.WaitIdle(ctx, addr(slow)); err == nil {
		t.Error("idle while a request over the custom domain is open")
	}
	if w := do(t, r, "www.shop.org", nil); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Errorf("target is down: %d", w.Code)
	}
	close(out)
	<-done
	if err := r.WaitIdle(context.Background(), addr(slow)); err != nil {
		t.Error(err)
	}
	r.SetRetired("web.ex.com")
	if w := do(t, r, "www.shop.org", nil); w.Code != http.StatusGone {
		t.Errorf("target is retired: %d", w.Code)
	}
}
