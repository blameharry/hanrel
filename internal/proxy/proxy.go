// Package proxy routes incoming HTTP(S) requests to deployments by Host header
// and, when TLS is on, serves DNS-01 wildcard certificates and obtains others
// on demand for known hosts only.
package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/mholt/acmez/v3/acme"
)

const hsts = "max-age=31536000"

// clientIPHeaders are stripped from every request (canonical header keys).
var clientIPHeaders = map[string]bool{"Forwarded": true, "X-Real-Ip": true, "True-Client-Ip": true, "Cf-Connecting-Ip": true}

// RetiredBody is what a retired host answers, with 410 Gone.
const RetiredBody = "This deploy was replaced. The branch URL serves the latest one."

// Router maps normalized hosts to upstream addresses ("127.0.0.1:<port>"),
// or marks them retired. A route to "" is down: its service is restarting.
// A sleeping host's requests are held until it is awake (sleep.go).
type Router struct {
	mu       sync.RWMutex
	routes   map[string]string
	active   map[string]int // requests in flight by upstream address
	retired  map[string]bool
	used     map[string]time.Time    // by host: its last request, or Set
	naps     map[string]*nap         // hosts whose route is asleepRoute
	held     [2]int                  // requests waiting for a wake: production, previews
	handlers map[string]http.Handler // hosts hanrel answers itself (the API and the dashboard)
	aliases  map[string]string       // custom domain to the host whose route it serves
	rp       *httputil.ReverseProxy
	starting atomic.Bool // see Starting

	holdTimeout, leaveGrace time.Duration
}

func NewRouter() *Router {
	r := &Router{routes: map[string]string{}, active: map[string]int{}, retired: map[string]bool{}, used: map[string]time.Time{}, naps: map[string]*nap{}, aliases: map[string]string{}, handlers: map[string]http.Handler{}, holdTimeout: holdTimeout, leaveGrace: leaveGrace}
	r.rp = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			// Never trust client supplied forwarding or client IP headers.
			for k := range pr.Out.Header {
				if strings.HasPrefix(k, "X-Forwarded-") || clientIPHeaders[k] {
					pr.Out.Header.Del(k)
				}
			}
			up, _ := pr.In.Context().Value(upstreamKey{}).(string)
			pr.SetURL(&url.URL{Scheme: "http", Host: up})
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
		},
		ModifyResponse: func(resp *http.Response) error {
			// X-Forwarded-Proto was set by Rewrite above, so it is trusted here.
			if resp.Request.Header.Get("X-Forwarded-Proto") == "https" && resp.Header.Get("Strict-Transport-Security") == "" {
				resp.Header.Set("Strict-Transport-Security", hsts)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			// Host and error only: never the request body or headers.
			slog.Warn("proxy upstream", "host", normalize(req.Host), "err", err)
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return r
}

type upstreamKey struct{}

// begin picks host's upstream and counts the request on it until end is
// called, both under one lock, so WaitIdle never misses a request that was
// sent to an address just before its route changed.
func (r *Router) begin(host string) (up string, end func(), ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	host = r.target(host)
	up, ok = r.routes[host]
	if !ok || up == "" || up == asleepRoute {
		return up, func() {}, ok
	}
	r.active[up]++
	r.used[host] = time.Now()
	return up, func() {
		r.mu.Lock()
		if _, ok := r.routes[host]; ok {
			r.used[host] = time.Now()
		}
		if r.active[up]--; r.active[up] <= 0 {
			delete(r.active, up)
		}
		r.mu.Unlock()
	}, true
}

// WaitIdle waits until no request is in flight to upstreamAddr, or ctx ends.
// Upgraded connections (WebSockets) count until they close.
func (r *Router) WaitIdle(ctx context.Context, upstreamAddr string) error {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		r.mu.RLock()
		n := r.active[upstreamAddr]
		r.mu.RUnlock()
		if n == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Starting makes hosts the router does not know answer 503 instead of 404, until
// Started: hanrel has not read yet which there are, and a 404 can be cached or
// drop a live site from a search index.
func (r *Router) Starting() { r.starting.Store(true) }

// Started says that every host there is has its route, if only a down one.
func (r *Router) Started() { r.starting.Store(false) }

// SetDown makes host answer 503 until the next Set: its container is stopped
// and the address may already belong to another one.
func (r *Router) SetDown(host string) { r.Set(host, "") }

// Routes reports whether any host is routed to addr.
func (r *Router) Routes(addr string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, a := range r.routes {
		if a == addr && addr != "" {
			return true
		}
	}
	return false
}

// Vacate makes every host that is routed to addr answer 503 until the next Set.
// Call it before a container starts there: what had the address is gone.
func (r *Router) Vacate(addr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for h, a := range r.routes {
		if a == addr && addr != "" {
			r.routes[h] = ""
		}
	}
}

// normalize lowercases host and strips any port.
func normalize(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(host)
}

func (r *Router) Set(host, upstreamAddr string) {
	r.mu.Lock()
	host = normalize(host)
	r.routes[host] = upstreamAddr
	r.used[host] = time.Now()
	r.endNap(host)
	delete(r.retired, host)
	r.mu.Unlock()
}

// SetHandler answers host with h in this process instead of an upstream.
func (r *Router) SetHandler(host string, h http.Handler) {
	r.mu.Lock()
	r.handlers[normalize(host)] = h
	r.mu.Unlock()
}

func (r *Router) handler(host string) http.Handler {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.handlers[normalize(host)]
}

// SetAlias serves host from whatever target serves, now and after every later
// Set of target. A host with a route of its own keeps it.
func (r *Router) SetAlias(host, target string) {
	r.mu.Lock()
	r.aliases[normalize(host)] = normalize(target)
	r.mu.Unlock()
}

func (r *Router) DeleteAlias(host string) {
	r.mu.Lock()
	delete(r.aliases, normalize(host))
	r.mu.Unlock()
}

// target is the host whose route serves host. Everything about a request
// (route, nap, use, open connections) goes by it. The caller holds mu.
func (r *Router) target(host string) string {
	host = normalize(host)
	if _, ok := r.routes[host]; !ok {
		if t, ok := r.aliases[host]; ok {
			return t
		}
	}
	return host
}

func (r *Router) isAlias(host string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.aliases[normalize(host)]
	return ok
}

// SetRetired makes host answer 410 with RetiredBody and no upstream.
// It is the end of a per-push URL whose image is gone, or that has a disk.
func (r *Router) SetRetired(host string) {
	r.mu.Lock()
	r.unroute(host)
	r.retired[normalize(host)] = true
	r.mu.Unlock()
}

func (r *Router) Delete(host string) {
	r.mu.Lock()
	r.unroute(host)
	delete(r.retired, normalize(host))
	r.mu.Unlock()
}

func (r *Router) unroute(host string) {
	host = normalize(host)
	delete(r.routes, host)
	delete(r.used, host)
	r.endNap(host)
}

// Has reports whether host is routed, retired or answered by a handler: all
// are answered, so all get a certificate.
func (r *Router) Has(host string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	h := r.target(host)
	_, ok := r.routes[h]
	return ok || r.handlers[normalize(host)] != nil || r.retired[h]
}

func (r *Router) isRetired(host string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.retired[r.target(host)]
}

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if h := r.handler(req.Host); h != nil {
		h.ServeHTTP(w, req)
		return
	}
	if r.isRetired(req.Host) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusGone)
		_, _ = io.WriteString(w, RetiredBody) // client went away; nothing to do
		return
	}
	starting := r.starting.Load() // before the look: what is unknown after Started is unknown for good
	up, end, ok := r.begin(req.Host)
	if up == asleepRoute {
		if !r.hold(w, req) {
			return
		}
		if up, end, ok = r.begin(req.Host); up == asleepRoute {
			wakeFailed(w, r.why(req.Host))
			return
		}
	}
	defer end()
	if ok && up == "" {
		unavailable(w, http.StatusServiceUnavailable, 5*time.Second, "This service is restarting.")
		return
	}
	if !ok && starting {
		unavailable(w, http.StatusServiceUnavailable, 5*time.Second, "This server is starting.")
		return
	}
	if !ok {
		host := normalize(req.Host)
		if len(host) > 253 {
			host = host[:253]
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, "no deployment for %s\n", html.EscapeString(host)) // client went away; nothing to do
		return
	}
	r.rp.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), upstreamKey{}, up)))
}

// Config configures Serve and NewCerts. A non nil listener is used instead
// of its address.
type Config struct {
	HTTPAddr, HTTPSAddr         string
	HTTPListener, HTTPSListener net.Listener
	Email, DataDir              string
	// Wildcards are "*.<base>" and, if different, "*.<preview domain>",
	// obtained by DNS-01 through DNS. A nil DNS means no wildcard, and
	// preview hosts are refused a certificate.
	Wildcards []string
	DNS       certmagic.DNSProvider
	// APIHost (api.<base>) may get a certificate on demand, like a routed
	// host, when no wildcard serves it.
	APIHost string
	// Internal means no CA can connect to this box: certificates come from
	// DNS-01 only and nothing is issued on demand.
	Internal bool
	// CA is the ACME directory; "" is Let's Encrypt production. Set by tests
	// and for a staging run only.
	CA string
}

// Certs holds the box's certificates. With a DNS provider the wildcards are
// obtained by DNS-01 and serve every name they cover. Every other allowed
// host (routed, or the API host) gets one on demand by HTTP-01: hosts
// outside the wildcards, and production and API hosts under one while no
// wildcard certificate is available (first issuance, a bad token, a DNS
// outage). Preview hosts are served only by a wildcard.
type Certs struct {
	dir       string // where certificates are stored
	cache     *certmagic.Cache
	wild      *certmagic.Config // nil without DNS
	demand    *certmagic.Config
	http      *certmagic.ACMEIssuer
	wildcards []string

	mu     sync.Mutex
	custom map[string]context.CancelFunc // custom domains on DNS-01, by host; cancel stops issuance
	failed map[string]string             // why the newest attempt for a host failed, see failure
}

// NewCerts sets up certificate storage under c.DataDir and the certmagic
// configs. Manage starts obtaining the wildcards; Stop ends maintenance.
func NewCerts(r *Router, c Config) (*Certs, error) {
	certDir := filepath.Join(c.DataDir, "certs")
	if err := os.MkdirAll(certDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(certDir, 0o700); err != nil { //nolint:gosec // a directory needs the x bit; 0700 is owner only
		return nil, err
	}
	ca := c.CA
	if ca == "" {
		ca = certmagic.LetsEncryptProductionCA
	}
	m := &Certs{dir: certDir, wildcards: c.Wildcards, custom: map[string]context.CancelFunc{}, failed: map[string]string{}}
	m.cache = certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(cert certmagic.Certificate) (*certmagic.Config, error) {
			if m.wild != nil && slices.ContainsFunc(cert.Names, func(n string) bool { return slices.Contains(m.wildcards, n) || m.isCustom(n) }) {
				return m.wild, nil
			}
			return m.demand, nil
		},
	})
	decide := decision(r, c)
	storage := &certmagic.FileStorage{Path: certDir}
	m.demand = certmagic.New(m.cache, certmagic.Config{
		Storage: storage,
		OnEvent: m.event,
		OnDemand: &certmagic.OnDemandConfig{DecisionFunc: func(ctx context.Context, name string) error {
			if m.isCustom(name) {
				return errors.New("this custom domain uses DNS-01 only")
			}
			return decide(ctx, name)
		}},
	})
	m.http = certmagic.NewACMEIssuer(m.demand, certmagic.ACMEIssuer{CA: ca, Email: c.Email, Agreed: true})
	m.demand.Issuers = []certmagic.Issuer{m.http}
	if c.DNS != nil {
		// No OnDemand: the wildcard config never issues during a handshake.
		m.wild = certmagic.New(m.cache, certmagic.Config{Storage: storage, OnEvent: m.event})
		m.wild.Issuers = []certmagic.Issuer{certmagic.NewACMEIssuer(m.wild, certmagic.ACMEIssuer{
			CA: ca, Email: c.Email, Agreed: true,
			DNS01Solver:             &certmagic.DNS01Solver{DNSManager: certmagic.DNSManager{DNSProvider: c.DNS}},
			DisableHTTPChallenge:    true,
			DisableTLSALPNChallenge: true,
		})}
	}
	return m, nil
}

// Manage obtains (in the background) and maintains the wildcards. Without
// a DNS provider there are none.
func (m *Certs) Manage(ctx context.Context) error {
	if m.wild == nil {
		return nil
	}
	return m.wild.ManageAsync(ctx, m.wildcards)
}

// ManageDNS obtains (in the background) and maintains a certificate for
// host by DNS-01, and keeps it off the on demand path. Without a DNS provider
// it fails, and the host then gets no certificate at all.
func (m *Certs) ManageDNS(ctx context.Context, host string) error {
	m.Forget(host)
	ctx, cancel := context.WithCancel(ctx)
	m.mu.Lock()
	m.custom[normalize(host)] = cancel
	m.mu.Unlock()
	if m.wild == nil {
		return errors.New("no DNS provider")
	}
	return m.wild.ManageAsync(ctx, []string{normalize(host)})
}

// Forget stops obtaining, renewing and serving host's certificate, whichever
// challenge it came from. An on demand host gets one again only if the
// decision still allows it.
func (m *Certs) Forget(host string) {
	host = normalize(host)
	m.mu.Lock()
	cancel, ok := m.custom[host]
	delete(m.custom, host)
	delete(m.failed, host)
	m.mu.Unlock()
	if ok {
		cancel()
	}
	m.cache.RemoveManaged([]certmagic.SubjectIssuer{{Subject: host}})
}

// Erase is Forget, and deletes host's certificate and key from the disk.
func (m *Certs) Erase(host string) error {
	m.Forget(host)
	name := certmagic.StorageKeys.Safe(normalize(host))
	if name == "" || strings.ContainsAny(name, `/\*?[`) || name == "." || name == ".." {
		return fmt.Errorf("not a certificate's host: %q", host)
	}
	dirs, err := filepath.Glob(filepath.Join(m.dir, "certificates", "*", name))
	errs := []error{err}
	for _, d := range dirs {
		errs = append(errs, os.RemoveAll(d))
	}
	return errors.Join(errs...)
}

// event keeps why a certificate could not be obtained, until one is.
func (m *Certs) event(_ context.Context, name string, data map[string]any) error {
	host, _ := data["identifier"].(string)
	err, _ := data["error"].(error)
	m.mu.Lock()
	defer m.mu.Unlock()
	switch name {
	case "cert_failed":
		m.failed[normalize(host)] = failure(err)
	case "cert_obtained":
		delete(m.failed, normalize(host))
	}
	return nil
}

// failure sorts err into the reasons a domain's owner can act on. The error
// itself stays in the log: it can name the box's DNS provider and its zones.
func failure(err error) string {
	p, ok := errors.AsType[acme.Problem](err)
	if !ok {
		return "other"
	}
	switch p.Type {
	case acme.ProblemTypeDNS:
		return "dns"
	case acme.ProblemTypeConnection, acme.ProblemTypeTLS:
		return "connection"
	case acme.ProblemTypeUnauthorized, acme.ProblemTypeIncorrectResponse:
		return "unauthorized"
	case acme.ProblemTypeCAA:
		return "caa"
	case acme.ProblemTypeRateLimited:
		return "rateLimited"
	}
	return "other"
}

// Certificate reports until when host's own certificate is valid (the zero
// time without one) and why the newest attempt to get or renew it failed (""
// if it did not): dns, connection, unauthorized, caa, rateLimited or other.
func (m *Certs) Certificate(ctx context.Context, host string) (expires time.Time, failed string) {
	host = normalize(host)
	m.mu.Lock()
	failed = m.failed[host]
	m.mu.Unlock()
	// From storage: an on demand certificate is only in memory once used.
	for _, iss := range m.demand.Issuers { // the wildcard config has the same CA and storage
		raw, err := m.demand.Storage.Load(ctx, certmagic.StorageKeys.SiteCert(iss.IssuerKey(), host))
		if err != nil {
			continue
		}
		if b, _ := pem.Decode(raw); b != nil {
			if c, err := x509.ParseCertificate(b.Bytes); err == nil && time.Now().Before(c.NotAfter) {
				return c.NotAfter, failed
			}
		}
	}
	return time.Time{}, failed
}

func (m *Certs) isCustom(host string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.custom[normalize(host)]
	return ok
}

// Stop ends certificate maintenance.
func (m *Certs) Stop() { m.cache.Stop() }

// TLSConfig serves the proxy and the API. A name a wildcard covers gets the
// wildcard certificate when there is one; otherwise a preview host gets
// nothing and any other name goes through on demand issuance (and its
// decision).
// ponytail: a production host that fell back keeps its per-host
// certificate renewed after the wildcard arrives (one HTTP-01 order per
// host per renewal, as before this task).
func (m *Certs) TLSConfig() *tls.Config {
	tc := m.demand.TLSConfig()
	tc.NextProtos = append([]string{"h2", "http/1.1"}, tc.NextProtos...)
	if m.wild == nil {
		return tc
	}
	wild, demand := m.wild.TLSConfig(), tc.GetCertificate
	tc.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if m.isCustom(hello.ServerName) {
			return wild.GetCertificate(hello) // DNS-01 only: never on demand
		}
		w := wildcardFor(hello.ServerName, m.wildcards)
		if w == "" {
			return demand(hello)
		}
		// Ask for the wildcard by its own name, so it wins over a per-host
		// certificate left from a fallback.
		wh := *hello
		wh.ServerName = w
		cert, err := wild.GetCertificate(&wh)
		if err == nil || isPreviewHost(hello.ServerName) {
			return cert, err
		}
		return demand(hello)
	}
	return tc
}

// wildcardFor returns the one of wildcards ("*.<domain>") that matches
// name, exactly one non empty label in front of the domain, or "".
func wildcardFor(name string, wildcards []string) string {
	label, rest, ok := strings.Cut(strings.TrimSuffix(normalize(name), "."), ".")
	if !ok || label == "" || !slices.Contains(wildcards, "*."+rest) {
		return ""
	}
	return "*." + rest
}

// isPreviewHost reports whether host's first label has a preview form
// (project names may not contain -git- or -dpl-).
func isPreviewHost(host string) bool {
	label, _, _ := strings.Cut(normalize(host), ".")
	return strings.Contains(label, "-git-") || strings.Contains(label, "-dpl-")
}

// decision is the on demand rule. Default deny: only routed hosts and the
// API host, and never a preview host, so previews cannot spend Let's
// Encrypt's per domain budget one host at a time.
func decision(r *Router, c Config) func(context.Context, string) error {
	return func(_ context.Context, name string) error {
		switch {
		case c.Internal:
			return errors.New("internal mode: certificates come from DNS-01 only")
		case isPreviewHost(name) && !r.isAlias(name): // a custom domain may look like one; serve warns at startup when there is no DNS provider
			return errors.New("preview hosts are served only by the wildcard certificate")
		case c.APIHost != "" && normalize(name) == c.APIHost:
		case !r.Has(name):
			return errors.New("no deployment for host")
		}
		return nil
	}
}

func newServer(addr string, h http.Handler) *http.Server {
	// No WriteTimeout: it would cut off streaming responses.
	return &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
}

// Serve runs the proxy until ctx is cancelled. Without certs it serves plain
// HTTP on HTTPAddr. With certs, HTTPAddr answers HTTP-01 challenges and
// redirects to HTTPS, and HTTPSAddr serves with certs' certificates.
func Serve(ctx context.Context, r *Router, c Config, certs *Certs) error {
	if certs == nil {
		return run(ctx, []*http.Server{newServer(c.HTTPAddr, r)}, []net.Listener{c.HTTPListener}, false)
	}
	httpSrv := newServer(c.HTTPAddr, certs.http.HTTPChallengeHandler(r.httpsRedirect()))
	httpsSrv := newServer(c.HTTPSAddr, r)
	httpsSrv.TLSConfig = certs.TLSConfig()
	return run(ctx, []*http.Server{httpSrv, httpsSrv}, []net.Listener{c.HTTPListener, c.HTTPSListener}, true)
}

// run starts srvs (the last one with TLS if tlsLast), each on its listener
// in lns or, when that is nil, on its Addr, and shuts all of them down when
// ctx ends or any of them fails.
func run(ctx context.Context, srvs []*http.Server, lns []net.Listener, tlsLast bool) error {
	errc := make(chan error, len(srvs))
	for i, s := range srvs {
		go func() {
			ln := lns[i]
			if ln == nil {
				var err error
				if ln, err = net.Listen("tcp", s.Addr); err != nil {
					errc <- err
					return
				}
			}
			if tlsLast && i == len(srvs)-1 {
				errc <- s.ServeTLS(ln, "", "")
			} else {
				errc <- s.Serve(ln)
			}
		}()
	}
	var err error
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range srvs {
		if serr := s.Shutdown(sctx); serr != nil && err == nil {
			err = serr
		}
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// httpsRedirect sends routed hosts to HTTPS. Default deny: unrouted hosts get
// the router 404 instead of a redirect.
func (r *Router) httpsRedirect() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !r.Has(req.Host) {
			r.ServeHTTP(w, req)
			return
		}
		target := "https://" + normalize(req.Host) + req.URL.RequestURI()
		http.Redirect(w, req, target, http.StatusPermanentRedirect) //nolint:gosec // same host the client asked for, and only hosts we route
	})
}
