//go:build integration

package serve

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"
)

// Run serves the API on api.<base> through the proxy with TLS only: over
// HTTPS it asks for a token, over HTTP it redirects, and without TLS the
// proxy does not know the host. An unknown host never gets the API.
func TestAPIHostWiring(t *testing.T) {
	const ca = "https://127.0.0.1:1/dir" // never answers: the certificate is already stored
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "*.ex.test"}, DNSNames: []string{"*.ex.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(60 * 24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certPEM)

	for _, useTLS := range []bool{true, false} {
		dir := t.TempDir()
		// How an internal box gets its provider: before the first start.
		if err := SetDNS(dir, "cloudflare", "cf-token-1234567890abcdef"); err != nil {
			t.Fatal(err)
		}
		storage := &certmagic.FileStorage{Path: filepath.Join(dir, "certs")}
		ik := (&certmagic.ACMEIssuer{CA: ca}).IssuerKey()
		meta, _ := json.Marshal(map[string]any{"sans": []string{"*.ex.test"}})
		for k, v := range map[string][]byte{certmagic.StorageKeys.SiteCert(ik, "*.ex.test"): certPEM, certmagic.StorageKeys.SitePrivateKey(ik, "*.ex.test"): keyPEM, certmagic.StorageKeys.SiteMeta(ik, "*.ex.test"): meta} {
			if err := storage.Store(context.Background(), k, v); err != nil {
				t.Fatal(err)
			}
		}
		listen := func() net.Listener {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			return ln
		}
		httpLn, apiLn, free := listen(), listen(), listen()
		httpsAddr := free.Addr().String()
		_ = free.Close()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Options{DataDir: dir, BaseDomain: "ex.test", AllowRootful: true, HTTPListener: httpLn, APIListener: apiLn, HTTPSAddr: httpsAddr, TLS: useTLS, Internal: useTLS, Email: "a@ex.test", CA: ca})
		}()
		client := &http.Client{Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
				DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
					to := httpLn.Addr().String()
					if _, port, _ := net.SplitHostPort(a); port == "443" {
						to = httpsAddr
					}
					return (&net.Dialer{}).DialContext(ctx, network, to)
				}}}
		get := func(url string) int {
			resp, err := client.Get(url)
			if err != nil {
				return 0
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}
		want := map[string]int{"http://api.ex.test/api/projects": 404, "http://other.ex.test/api/projects": 404}
		if useTLS {
			want = map[string]int{"https://api.ex.test/api/projects": 401, "https://other.ex.test/api/projects": 404, "http://api.ex.test/api/projects": 308, "http://other.ex.test/api/projects": 404}
		}
		for url, code := range want {
			got := 0
			for range 100 { // the API joins once Restore is done
				if got = get(url); got == code {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if got != code {
				t.Errorf("tls=%v: %s answered %d, want %d", useTLS, url, got, code)
			}
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	}
}
