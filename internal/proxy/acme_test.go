//go:build acme

package proxy

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"
)

// TestACME runs the real issuance paths against Pebble, Let's Encrypt's test
// CA, which connects back to ports 80 and 443 of this machine: run it as
// root on Linux with pebble in PATH, in a network
// namespace of its own so that nothing else holds those ports (CI job acme).
//
// It checks that Reachable tells a reachable host from a firewalled one, that
// a custom domain gets a certificate and its project's app on the first
// request, while a host nobody verified gets neither, and that DNS-01 alone
// issues the wildcard and a custom domain's certificate.
func TestACME(t *testing.T) {
	dir := t.TempDir()
	c, k := selfSigned(t, "localhost")
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cert, key := write("ca.pem", c), write("ca.key", k)
	t.Setenv("SSL_CERT_FILE", cert) // read once, at the first TLS verification
	conf, _ := json.Marshal(map[string]any{"pebble": map[string]any{
		"listenAddress": "127.0.0.1:14000", "managementListenAddress": "127.0.0.1:15000",
		"certificate": cert, "privateKey": key, "httpPort": 80, "tlsPort": 443,
		"profiles": map[string]any{"default": map[string]any{"description": "test", "validityPeriod": 604800}},
	}})
	start := func(name string, args ...string) {
		cmd := exec.Command(name, args...) //nolint:gosec // G204: fixed test binaries
		cmd.Env = append(os.Environ(), "PEBBLE_VA_NOSLEEP=1", "PEBBLE_WFE_NONCEREJECT=0")
		var log bytes.Buffer
		cmd.Stdout, cmd.Stderr = &log, &log
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			if t.Failed() {
				t.Logf("%s:\n%s", name, log.String())
			}
		})
	}
	records, resolver := startDNS(t)
	start("pebble", "-config", write("pebble.json", conf), "-dnsserver", resolver)
	const ca = "https://localhost:14000/dir"
	roots := x509.NewCertPool()
	waitFor(t, "pebble", func() bool {
		resp, err := http.Get("https://localhost:15000/roots/0")
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return roots.AppendCertsFromPEM(b)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// First, while nothing listens on 80 or 443: no other challenge can work.
	t.Run("dns-01", func(t *testing.T) { testDNS01(ctx, t, records, resolver, ca, roots) })

	if err := Reachable(ctx, "api.ex.test", "a@ex.test", ca); err != nil {
		t.Fatalf("reachable host: %v", err)
	}
	if err := Reachable(ctx, "api.fw.test", "a@ex.test", ca); err == nil || errors.Is(err, ErrPort) {
		t.Fatalf("firewalled host = %v", err)
	}
	other, err := net.Listen("tcp", "127.0.0.1:443")
	if err != nil {
		t.Fatal(err)
	}
	if err := Reachable(ctx, "api.ex.test", "a@ex.test", ca); !errors.Is(err, ErrPort) {
		t.Fatalf("port in use = %v, want ErrPort: it says nothing about the network", err)
	}
	_ = other.Close()

	r := NewRouter()
	r.Set("web.ex.test", addr(upstream(t, "shop app", nil)))
	r.SetAlias("www.shop.test", "web.ex.test")
	pc := Config{HTTPAddr: ":80", HTTPSAddr: ":443", Email: "a@ex.test", DataDir: t.TempDir(), CA: ca}
	certs, err := NewCerts(r, pc)
	if err != nil {
		t.Fatal(err)
	}
	defer certs.Stop()
	sctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Serve(sctx, r, pc, certs) }()
	defer func() {
		stop()
		<-done
	}()
	client := &http.Client{Timeout: time.Minute, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
			_, port, _ := net.SplitHostPort(a)
			return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:"+port)
		},
	}}
	waitFor(t, "proxy", func() bool {
		conn, err := net.Dial("tcp", "127.0.0.1:443")
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
	resp, err := client.Get("https://www.shop.test/")
	if err != nil {
		t.Fatalf("custom domain: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(b) != "shop app" || resp.TLS.PeerCertificates[0].VerifyHostname("www.shop.test") != nil {
		t.Fatalf("custom domain served %q", b)
	}
	if resp, err := client.Get("https://unverified.test/"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("an unverified host got a certificate")
	}
}

// testDNS01 issues what an internal box needs: the wildcard, and a custom
// domain in a zone of its own.
func testDNS01(ctx context.Context, t *testing.T, records *testDNS, resolver, ca string, roots *x509.CertPool) {
	certs, err := NewCerts(NewRouter(), Config{Email: "a@ex.test", DataDir: t.TempDir(), CA: ca, Internal: true, Wildcards: []string{"*.ex.test"}, DNS: records})
	if err != nil {
		t.Fatal(err)
	}
	defer certs.Stop()
	// serve uses the box's resolvers; .test exists only on this one.
	certs.wild.Issuers[0].(*certmagic.ACMEIssuer).DNS01Solver.(*certmagic.DNS01Solver).Resolvers = []string{resolver}
	if err := certs.Manage(ctx); err != nil {
		t.Fatal(err)
	}
	if err := certs.ManageDNS(ctx, "www.shop.test"); err != nil {
		t.Fatal(err)
	}
	tc := certs.TLSConfig()
	conn, peer := net.Pipe() // certmagic logs the remote address
	defer func() { _, _ = conn.Close(), peer.Close() }()
	for host, want := range map[string]string{"web.ex.test": "*.ex.test", "api.ex.test": "*.ex.test", "web-git-x.ex.test": "*.ex.test", "www.shop.test": "www.shop.test"} {
		var cert *tls.Certificate
		for range 300 {
			if cert, err = tc.GetCertificate(&tls.ClientHelloInfo{ServerName: host, Conn: conn}); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("%s: no certificate: %v", host, err)
		}
		mid := x509.NewCertPool()
		for _, der := range cert.Certificate[1:] {
			c, err := x509.ParseCertificate(der)
			if err != nil {
				t.Fatal(err)
			}
			mid.AddCert(c)
		}
		if _, err := cert.Leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: roots, Intermediates: mid}); err != nil || !slices.Equal(cert.Leaf.DNSNames, []string{want}) {
			t.Errorf("%s: served %v: %v", host, cert.Leaf.DNSNames, err)
		}
	}
	for _, host := range []string{"other.shop.test", "shop.test", "unverified.test"} {
		if _, err := tc.GetCertificate(&tls.ClientHelloInfo{ServerName: host, Conn: conn}); err == nil {
			t.Errorf("%s got a certificate", host)
		}
	}
	left, written := records.state()
	if len(left) != 0 || !slices.Equal(written, []string{"_acme-challenge.ex.test.", "_acme-challenge.www.shop.test."}) {
		t.Errorf("TXT records written %v, left behind %v", written, left)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 100 {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s did not start", what)
}
