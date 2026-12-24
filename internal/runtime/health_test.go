package runtime

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// An app that refuses unknown hosts and forces https, as Django and Rails do,
// is judged as a visitor sees it.
func TestWaitHealthyAsVisitor(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed a redirect") }))
	defer elsewhere.Close()
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Host != "shop.example.test":
			w.WriteHeader(http.StatusBadRequest)
		case r.Header.Get("X-Forwarded-Proto") != "https":
			http.Redirect(w, r, elsewhere.URL, http.StatusMovedPermanently)
		case r.URL.Path == "/broken":
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer app.Close()
	addr := app.Listener.Addr().String()
	r := &Runtime{}
	for name, tc := range map[string]struct {
		as     Visitor
		path   string
		status int // 0 is healthy
	}{
		"its own host":               {Visitor{Host: "shop.example.test", Proto: "https"}, "/healthz", 0},
		"another host":               {Visitor{Host: "other.example.test", Proto: "https"}, "/healthz", 400},
		"no host, so the address":    {Visitor{}, "/healthz", 400},
		"broken behind the redirect": {Visitor{Host: "shop.example.test", Proto: "https"}, "/broken", 503},
		"a redirect is an answer":    {Visitor{Host: "shop.example.test", Proto: "http"}, "/broken", 0},
	} {
		err := r.WaitHealthy(context.Background(), addr, tc.path, tc.as, 200*time.Millisecond)
		status := 0
		if e, ok := errors.AsType[*UnhealthyError](err); ok {
			status = e.Status
			if e.Host != tc.as.Host || !strings.HasSuffix(err.Error(), tc.as.Host) {
				t.Errorf("%s: the error names the host %q", name, e.Host)
			}
		}
		if status != tc.status || (err == nil) != (tc.status == 0) {
			t.Errorf("%s: %v, want status %d", name, err, tc.status)
		}
	}
}

// The error names the time the app had, not the longest it could have had.
func TestWaitHealthySaysHowLong(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing answers
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := (&Runtime{}).WaitHealthy(ctx, addr, "", Visitor{}, time.Minute); err == nil || !strings.HasSuffix(err.Error(), "ms") {
		t.Errorf("%v, want about 200ms", err)
	}
}
