package proxy

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/libdns/libdns"
)

// upstream returns a test server that replies with body and records the
// X-Forwarded-For header it received.
func upstream(t *testing.T, body string, xff *string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if xff != nil {
			*xff = req.Header.Get("X-Forwarded-For")
		}
		_, _ = io.WriteString(w, body) // test upstream; the client side asserts the body
	}))
	t.Cleanup(s.Close)
	return s
}

func addr(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }

func do(t *testing.T, r *Router, host string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "http://"+host+"/", nil)
	req.Host = host
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestRouterRoutes(t *testing.T) {
	r := NewRouter()
	r.Set("a.test", addr(upstream(t, "A", nil)))
	r.Set("b.test", addr(upstream(t, "B", nil)))
	for host, want := range map[string]string{"a.test": "A", "b.test": "B"} {
		rec := do(t, r, host, nil)
		if rec.Code != 200 || rec.Body.String() != want {
			t.Fatalf("%s: got %d %q, want 200 %q", host, rec.Code, rec.Body.String(), want)
		}
	}
	if !r.Has("a.test") || r.Has("c.test") {
		t.Fatal("Has reports wrong membership")
	}
}

func TestRouterSwap(t *testing.T) {
	r := NewRouter()
	r.Set("a.test", addr(upstream(t, "old", nil)))
	r.Set("a.test", addr(upstream(t, "new", nil)))
	if got := do(t, r, "a.test", nil).Body.String(); got != "new" {
		t.Fatalf("after swap got %q, want new", got)
	}
	r.Delete("A.TEST")
	if r.Has("a.test") || do(t, r, "a.test", nil).Code != 404 {
		t.Fatal("deleted host still routes")
	}
}

func TestRouterNormalizesHost(t *testing.T) {
	r := NewRouter()
	r.Set("a.test", addr(upstream(t, "A", nil)))
	if !r.Has("A.Test:443") {
		t.Fatal("Has did not normalize")
	}
	if rec := do(t, r, "A.Test:443", nil); rec.Code != 200 || rec.Body.String() != "A" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
}

func TestUnknownHost404(t *testing.T) {
	r := NewRouter()
	rec := do(t, r, "nope.test", nil)
	if rec.Code != 404 || rec.Body.String() != "no deployment for nope.test\n" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	// Hostile host: escaped and capped at 253 chars.
	rec = do(t, r, "x", func(req *http.Request) { req.Host = "<b>" + strings.Repeat("y", 400) })
	want := "no deployment for &lt;b&gt;" + strings.Repeat("y", 250) + "\n"
	if got := rec.Body.String(); got != want {
		t.Fatalf("host not escaped and capped at 253 chars: %q", got)
	}
}

func TestUpstreamDown502(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	r := NewRouter()
	r.Set("a.test", dead)
	if rec := do(t, r, "a.test", nil); rec.Code != http.StatusBadGateway {
		t.Fatalf("got %d, want 502", rec.Code)
	}
}

func TestForwardedHeadersNotSpoofable(t *testing.T) {
	var xff string
	r := NewRouter()
	r.Set("a.test", addr(upstream(t, "A", &xff)))
	do(t, r, "a.test", func(req *http.Request) {
		req.RemoteAddr = "203.0.113.7:5555"
		req.Header.Set("X-Forwarded-For", "1.2.3.4")
	})
	if xff != "203.0.113.7" {
		t.Fatalf("upstream saw X-Forwarded-For %q, want only the real client IP", xff)
	}
}

func TestHSTSOnlyOverTLS(t *testing.T) {
	r := NewRouter()
	r.Set("a.test", addr(upstream(t, "A", nil)))
	if h := do(t, r, "a.test", nil).Header().Get("Strict-Transport-Security"); h != "" {
		t.Fatalf("HSTS set on plain HTTP: %q", h)
	}
	rec := do(t, r, "a.test", func(req *http.Request) { req.TLS = &tls.ConnectionState{} })
	if h := rec.Header().Get("Strict-Transport-Security"); h != "max-age=31536000" {
		t.Fatalf("HSTS over TLS = %q", h)
	}
}

func TestServeWithoutTLS(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	r := NewRouter()
	r.Set("a.test", addr(upstream(t, "A", nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, r, Config{HTTPAddr: listen}, nil) }()

	req, _ := http.NewRequest("GET", "http://"+listen+"/", nil)
	req.Host = "a.test"
	var resp *http.Response
	for i := 0; i < 100; i++ {
		if resp, err = http.DefaultClient.Do(req); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if string(b) != "A" {
		t.Fatalf("got %q", b)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v after cancel", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not stop after cancel")
	}
}

func TestHTTPSRedirectOnlyRoutedHosts(t *testing.T) {
	r := NewRouter()
	r.Set("a.test", "127.0.0.1:1")
	h := r.httpsRedirect()

	req := httptest.NewRequest("GET", "http://A.test:80/x?y=1", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPermanentRedirect || rec.Header().Get("Location") != "https://a.test/x?y=1" {
		t.Fatalf("routed: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	req = httptest.NewRequest("GET", "http://evil.test/x", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || rec.Header().Get("Location") != "" {
		t.Fatalf("unrouted: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestClientIPHeadersStripped(t *testing.T) {
	got := make(chan http.Header, 1)
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) { got <- req.Header.Clone() }))
	t.Cleanup(up.Close)
	r := NewRouter()
	r.Set("a.test", addr(up))
	spoofed := []string{"X-Real-IP", "True-Client-IP", "CF-Connecting-IP", "Forwarded", "X-Forwarded-Host"}
	do(t, r, "a.test", func(req *http.Request) {
		for _, k := range spoofed {
			req.Header.Set(k, "1.2.3.4")
		}
	})
	h := <-got
	for _, k := range spoofed {
		if v := h.Get(k); v == "1.2.3.4" {
			t.Errorf("upstream saw %s %q", k, v)
		}
	}
}

func TestUpstreamErrorLogged(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	_ = l.Close()
	r := NewRouter()
	r.Set("a.test", dead)
	do(t, r, "a.test", nil)
	if s := buf.String(); !strings.Contains(s, "host=a.test") || !strings.Contains(s, "refused") {
		t.Fatalf("log = %q, want the host and the upstream error", s)
	}
}

// A replaced deploy's per-push host answers 410 with a fixed body and never
// reaches an upstream; Set on the host serves it again, Delete forgets it.
func TestRetiredPage(t *testing.T) {
	r := NewRouter()
	called := false
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	t.Cleanup(up.Close)
	r.Set("old.test", addr(up))
	r.SetRetired("old.test")
	rec := do(t, r, "OLD.test:80", nil)
	if rec.Code != http.StatusGone || rec.Body.String() != RetiredBody || called {
		t.Fatalf("retired: %d %q, upstream called %v", rec.Code, rec.Body.String(), called)
	}
	if RetiredBody != "This deploy was replaced. The branch URL serves the latest one." {
		t.Fatalf("body = %q", RetiredBody)
	}
	if !r.Has("old.test") {
		t.Fatal("a retired host keeps its certificate decision")
	}
	r.Set("old.test", addr(upstream(t, "back", nil)))
	if rec := do(t, r, "old.test", nil); rec.Code != 200 || rec.Body.String() != "back" {
		t.Fatalf("set after retire: %d %q", rec.Code, rec.Body.String())
	}
	r.SetRetired("old.test")
	r.Delete("old.test")
	if rec := do(t, r, "old.test", nil); rec.Code != 404 || r.Has("old.test") {
		t.Fatalf("deleted: %d", rec.Code)
	}
}

// fakeDNS is a DNS provider that must never be called in these tests.
type fakeDNS struct{ t *testing.T }

func (f fakeDNS) AppendRecords(context.Context, string, []libdns.Record) ([]libdns.Record, error) {
	f.t.Error("DNS provider called")
	return nil, errors.New("fake")
}

func (f fakeDNS) DeleteRecords(context.Context, string, []libdns.Record) ([]libdns.Record, error) {
	f.t.Error("DNS provider called")
	return nil, errors.New("fake")
}

// Preview hosts are never issued on demand (Let's Encrypt's per domain
// budget), with or without a DNS provider. Routed hosts and the API host
// are, so production keeps HTTPS while no wildcard is available.
func TestDecisionWithWildcard(t *testing.T) {
	r := NewRouter()
	for _, h := range []string{"web-git-x.ex.com", "web.ex.com", "shop.custom.org", "web-dpl-abc.prev.net"} {
		r.Set(h, "127.0.0.1:1")
	}
	ctx := context.Background()
	dec := decision(r, Config{Wildcards: []string{"*.ex.com", "*.prev.net"}, DNS: fakeDNS{t}, APIHost: "api.ex.com"})
	for _, refused := range []string{"web-git-x.ex.com", "WEB-git-x.ex.com", "web-dpl-abc.prev.net", "unrouted.org", "api.other.org"} {
		if dec(ctx, refused) == nil {
			t.Errorf("with DNS: %s allowed on demand", refused)
		}
	}
	for _, allowed := range []string{"shop.custom.org", "web.ex.com", "WEB.ex.com", "api.ex.com"} {
		if err := dec(ctx, allowed); err != nil {
			t.Errorf("with DNS: %s refused: %v", allowed, err)
		}
	}

	dec = decision(r, Config{})
	for _, refused := range []string{"web-git-x.ex.com", "web-dpl-abc.prev.net", "unrouted.org"} {
		if dec(ctx, refused) == nil {
			t.Errorf("without DNS: %s allowed on demand", refused)
		}
	}
	for _, allowed := range []string{"web.ex.com", "shop.custom.org"} {
		if err := dec(ctx, allowed); err != nil {
			t.Errorf("without DNS: routed %s refused: %v", allowed, err)
		}
	}
}

func TestWildcardFor(t *testing.T) {
	w := []string{"*.ex.com"}
	for name, want := range map[string]bool{
		"web.ex.com": true, "WEB.ex.com.": true, "a.b.ex.com": false, "ex.com": false, ".ex.com": false, "web.ex.com.evil": false, "webex.com": false,
	} {
		if got := wildcardFor(name, w); (got == "*.ex.com") != want || (!want && got != "") {
			t.Errorf("wildcardFor(%q) = %q", name, got)
		}
	}
}

// The wildcard issuer solves only DNS-01: an HTTP-01 or TLS-ALPN-01
// challenge for a wildcard cannot succeed and only burns failed validations.
func TestIssuerDNSOnly(t *testing.T) {
	certs, err := NewCerts(NewRouter(), Config{DataDir: t.TempDir(), Email: "a@ex.com", CA: "https://127.0.0.1:1/dir", Wildcards: []string{"*.ex.com"}, DNS: fakeDNS{t}})
	if err != nil {
		t.Fatal(err)
	}
	defer certs.Stop()
	if len(certs.wild.Issuers) != 1 {
		t.Fatalf("wildcard issuers = %d", len(certs.wild.Issuers))
	}
	iss, ok := certs.wild.Issuers[0].(*certmagic.ACMEIssuer)
	if !ok || iss.DNS01Solver == nil || !iss.DisableHTTPChallenge || !iss.DisableTLSALPNChallenge || iss.CA != "https://127.0.0.1:1/dir" {
		t.Fatalf("wildcard issuer = %+v", iss)
	}
	if certs.wild.OnDemand != nil {
		t.Fatal("the wildcard config issues on demand")
	}
	plain, err := NewCerts(NewRouter(), Config{DataDir: t.TempDir(), Email: "a@ex.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Stop()
	if plain.wild != nil {
		t.Fatal("wildcard config without a DNS provider")
	}
}

// A handshake for a preview host never reaches the CA: with a DNS provider
// only the wildcard (not obtained here) may serve it, and without one
// preview hosts are refused on demand.
func TestPreviewHandshakeNeverIssues(t *testing.T) {
	var hits atomic.Int32
	ca := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ca.Close()
	r := NewRouter()
	r.Set("web-git-x.ex.com", "127.0.0.1:1")
	r.Set("web.ex.com", "127.0.0.1:1")
	for _, c := range []struct {
		cfg   Config
		hosts []string
	}{
		{Config{Wildcards: []string{"*.ex.com"}, DNS: fakeDNS{t}}, []string{"web-git-x.ex.com", "other-git-y.ex.com", "web-dpl-abcdefghij.ex.com"}},
		{Config{}, []string{"web-git-x.ex.com", "other-git-y.ex.com"}},
	} {
		c.cfg.DataDir, c.cfg.Email, c.cfg.CA = t.TempDir(), "a@ex.com", ca.URL
		certs, err := NewCerts(r, c.cfg)
		if err != nil {
			t.Fatal(err)
		}
		tc := certs.TLSConfig()
		conn, peer := net.Pipe() // certmagic logs the remote address
		for _, h := range c.hosts {
			if _, err := tc.GetCertificate(&tls.ClientHelloInfo{ServerName: h, Conn: conn}); err == nil {
				t.Errorf("%s: got a certificate", h)
			}
		}
		certs.Stop()
		_, _ = conn.Close(), peer.Close()
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the CA was contacted %d times", n)
	}
}

// selfSigned returns a PEM certificate and key for names, valid for 60 days.
func selfSigned(t *testing.T, names ...string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(60 * 24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
}

// failingDNS is a DNS provider whose every call fails, like a bad token.
type failingDNS struct{}

func (failingDNS) AppendRecords(context.Context, string, []libdns.Record) ([]libdns.Record, error) {
	return nil, errors.New("401 invalid token")
}

func (failingDNS) DeleteRecords(context.Context, string, []libdns.Record) ([]libdns.Record, error) {
	return nil, errors.New("401 invalid token")
}

// With a DNS provider but no wildcard certificate (first issuance, a bad
// token, a DNS outage), production and API hosts still get their per-host
// HTTP-01 certificate through the on demand path, while a preview host gets
// nothing and the CA sees no request for it. Once the wildcard is cached it
// wins over the per-host certificate.
func TestProductionFallsBackWithoutWildcard(t *testing.T) {
	var hits atomic.Int32
	ca := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ca.Close()
	r := NewRouter()
	r.Set("web.ex.com", "127.0.0.1:1")
	r.Set("web-git-x.ex.com", "127.0.0.1:1")
	certs, err := NewCerts(r, Config{DataDir: t.TempDir(), Email: "a@ex.com", CA: ca.URL, Wildcards: []string{"*.ex.com"}, DNS: failingDNS{}, APIHost: "api.ex.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer certs.Stop()
	tc := certs.TLSConfig()
	conn, peer := net.Pipe()
	defer func() { _, _ = conn.Close(), peer.Close() }()
	hello := func(name string) (*tls.Certificate, error) {
		return tc.GetCertificate(&tls.ClientHelloInfo{ServerName: name, Conn: conn})
	}

	for _, h := range []string{"web-git-x.ex.com", "web-dpl-abcdefghij.ex.com"} {
		if _, err := hello(h); err == nil {
			t.Errorf("preview %s got a certificate", h)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("a preview handshake reached the CA %d times", n)
	}

	// Per-host certificates as HTTP-01 left them in storage: the on demand
	// path loads them (the decision allows these names).
	ctx := context.Background()
	ik := certs.http.IssuerKey()
	for _, h := range []string{"web.ex.com", "api.ex.com"} {
		c, k := selfSigned(t, h)
		meta, _ := json.Marshal(map[string]any{"sans": []string{h}})
		for key, v := range map[string][]byte{certmagic.StorageKeys.SiteCert(ik, h): c, certmagic.StorageKeys.SitePrivateKey(ik, h): k, certmagic.StorageKeys.SiteMeta(ik, h): meta} {
			if err := certs.demand.Storage.Store(ctx, key, v); err != nil {
				t.Fatal(err)
			}
		}
		got, err := hello(h)
		if err != nil || got.Leaf == nil || !slices.Equal(got.Leaf.DNSNames, []string{h}) {
			t.Fatalf("%s: per-host fallback failed: %v", h, err)
		}
	}

	c, k := selfSigned(t, "*.ex.com")
	if _, err := certs.wild.CacheUnmanagedCertificatePEMBytes(ctx, c, k, nil); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"web.ex.com", "api.ex.com", "web-git-x.ex.com"} {
		got, err := hello(h)
		if err != nil || got.Leaf == nil || !slices.Equal(got.Leaf.DNSNames, []string{"*.ex.com"}) {
			t.Fatalf("%s with the wildcard cached: %v", h, err)
		}
	}
}

// Until the routes are known, no host can be told that it does not exist.
func TestStarting(t *testing.T) {
	r := NewRouter()
	r.Starting()
	r.SetDown("known.test")
	r.SetAlias("custom.test", "app.test")
	for host, body := range map[string]string{"app.test": "This server is starting.", "custom.test": "This server is starting.", "known.test": "This service is restarting."} {
		rec := do(t, r, host, nil)
		if h := rec.Header(); rec.Code != 503 || rec.Body.String() != body || h.Get("Retry-After") != "5" || h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s while starting: %d %q %v", host, rec.Code, rec.Body, h)
		}
	}
	// Port 80 with TLS on: the same, not a redirect.
	rec := httptest.NewRecorder()
	r.httpsRedirect().ServeHTTP(rec, httptest.NewRequest("GET", "http://app.test/", nil))
	if rec.Code != 503 {
		t.Errorf("port 80 while starting: %d", rec.Code)
	}
	r.Started()
	for host, code := range map[string]int{"app.test": 404, "custom.test": 404, "known.test": 503} {
		if rec := do(t, r, host, nil); rec.Code != code {
			t.Errorf("%s once started: %d, want %d", host, rec.Code, code)
		}
	}
}
