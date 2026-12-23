package proxy

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
)

// An alias follows its target through swaps, gives way to a real route, and
// serves nothing while the target serves nothing.
func TestAlias(t *testing.T) {
	r := NewRouter()
	one, two := upstream(t, "one", nil), upstream(t, "two", nil)
	r.SetAlias("WWW.shop.org", "web.ex.com")
	if r.Has("www.shop.org") || do(t, r, "www.shop.org", nil).Code != 404 {
		t.Fatal("alias of an unrouted host is served")
	}
	r.Set("web.ex.com", addr(one))
	if got := do(t, r, "www.shop.org:443", nil).Body.String(); got != "one" {
		t.Fatalf("got %q", got)
	}
	r.Set("web.ex.com", addr(two))
	if got := do(t, r, "www.shop.org", nil).Body.String(); got != "two" {
		t.Fatalf("after a swap: %q", got)
	}
	r.SetAlias("web.ex.com", "other.ex.com")
	if got := do(t, r, "web.ex.com", nil).Body.String(); got != "two" {
		t.Fatalf("an alias took over a routed host: %q", got)
	}
	r.DeleteAlias("www.shop.org")
	if r.Has("www.shop.org") {
		t.Fatal("deleted alias still served")
	}
}

// Verified custom domains may get a certificate on demand, even with a
// label that looks like a preview's; one on DNS-01 never does.
func TestCustomDomainCertificates(t *testing.T) {
	r := NewRouter()
	r.Set("web.ex.com", "127.0.0.1:1")
	r.SetAlias("my-git-server.shop.org", "web.ex.com")
	r.SetAlias("www.shop.org", "web.ex.com")
	r.SetAlias("down.shop.org", "gone.ex.com")
	dec := decision(r, Config{})
	for h, ok := range map[string]bool{"my-git-server.shop.org": true, "www.shop.org": true, "down.shop.org": false, "unverified.org": false} {
		if (dec(context.Background(), h) == nil) != ok {
			t.Errorf("%s: allowed != %v", h, ok)
		}
	}

	var hits atomic.Int32
	ca := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ca.Close()
	certs, err := NewCerts(r, Config{DataDir: t.TempDir(), Email: "a@ex.com", CA: ca.URL, Wildcards: []string{"*.ex.com"}, DNS: failingDNS{}})
	if err != nil {
		t.Fatal(err)
	}
	defer certs.Stop()
	// Marked by hand: ManageDNS would start talking to the CA.
	ctx, cancel := context.WithCancel(context.Background())
	certs.custom["www.shop.org"] = cancel
	conn, peer := net.Pipe()
	defer func() { _, _ = conn.Close(), peer.Close() }()
	hello := &tls.ClientHelloInfo{ServerName: "www.shop.org", Conn: conn}
	tc := certs.TLSConfig()
	if _, err := tc.GetCertificate(hello); err == nil || hits.Load() != 0 {
		t.Fatalf("a dns-01 domain without a certificate: %v, %d CA requests", err, hits.Load())
	}
	c, k := selfSigned(t, "www.shop.org")
	if _, err := certs.wild.CacheUnmanagedCertificatePEMBytes(ctx, c, k, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := tc.GetCertificate(hello); err != nil || !slices.Equal(got.Leaf.DNSNames, []string{"www.shop.org"}) {
		t.Fatalf("dns-01 certificate not served: %v", err)
	}
	certs.Forget("www.shop.org")
	if ctx.Err() == nil || certs.isCustom("www.shop.org") {
		t.Fatal("Forget left issuance running")
	}

	// Without a DNS provider a dns-01 domain gets nothing: never HTTP-01.
	plain, err := NewCerts(r, Config{DataDir: t.TempDir(), Email: "a@ex.com", CA: ca.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Stop()
	if err := plain.ManageDNS(context.Background(), "www.shop.org"); err == nil {
		t.Fatal("ManageDNS without a provider succeeded")
	}
	before := hits.Load()
	if _, err := plain.TLSConfig().GetCertificate(hello); err == nil || hits.Load() != before {
		t.Fatalf("a dns-01 domain fell back to on demand: %v, %d CA requests", err, hits.Load()-before)
	}
}
