package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Internal mode never issues on demand, not even for hosts it serves.
func TestInternalModeNeverIssuesOnDemand(t *testing.T) {
	r := NewRouter()
	r.Set("web.ex.com", "127.0.0.1:1")
	r.SetAlias("www.shop.org", "web.ex.com")
	dec := decision(r, Config{Internal: true, APIHost: "api.ex.com"})
	for _, h := range []string{"web.ex.com", "www.shop.org", "api.ex.com"} {
		if dec(context.Background(), h) == nil {
			t.Errorf("%s allowed", h)
		}
	}
}

// A handler host is answered in process: over HTTPS only, since port 80
// redirects it before the handler sees anything.
func TestHandlerHost(t *testing.T) {
	r := NewRouter()
	r.SetHandler("api.ex.com", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "api") }))
	if rec := do(t, r, "API.ex.com:443", nil); rec.Body.String() != "api" || !r.Has("api.ex.com") {
		t.Fatalf("got %d %q", rec.Code, rec.Body)
	}
	if rec := do(t, r, "web.ex.com", nil); rec.Code != 404 {
		t.Fatalf("other host: %d", rec.Code)
	}
	rec := httptest.NewRecorder()
	r.httpsRedirect().ServeHTTP(rec, httptest.NewRequest("GET", "http://api.ex.com/x", nil))
	if rec.Code != http.StatusPermanentRedirect || rec.Header().Get("Location") != "https://api.ex.com/x" {
		t.Fatalf("over http: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}
