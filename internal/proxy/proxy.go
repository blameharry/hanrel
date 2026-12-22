// Package proxy routes incoming HTTP(S) requests to deployments by Host header
// and, when TLS is on, obtains certificates on demand for known hosts only.
package proxy

import (
	"context"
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
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/certmagic"
)

const hsts = "max-age=31536000"

// clientIPHeaders are stripped from every request (canonical header keys).
var clientIPHeaders = map[string]bool{"Forwarded": true, "X-Real-Ip": true, "True-Client-Ip": true, "Cf-Connecting-Ip": true}

// RetiredBody is what a retired host answers, with 410 Gone.
const RetiredBody = "This deploy was replaced. The branch URL serves the latest one."

// Router maps normalized hosts to upstream addresses ("127.0.0.1:<port>"),
// or marks them retired.
type Router struct {
	mu      sync.RWMutex
	routes  map[string]string
	retired map[string]bool
	rp      *httputil.ReverseProxy
}

func NewRouter() *Router {
	r := &Router{routes: map[string]string{}, retired: map[string]bool{}}
	r.rp = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			// Never trust client supplied forwarding or client IP headers.
			for k := range pr.Out.Header {
				if strings.HasPrefix(k, "X-Forwarded-") || clientIPHeaders[k] {
					pr.Out.Header.Del(k)
				}
			}
			r.mu.RLock()
			up := r.routes[normalize(pr.In.Host)]
			r.mu.RUnlock()
			// If the host was deleted since ServeHTTP checked, up is empty and
			// the transport fails, which yields a 502.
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

// normalize lowercases host and strips any port.
func normalize(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(host)
}

func (r *Router) Set(host, upstreamAddr string) {
	r.mu.Lock()
	r.routes[normalize(host)] = upstreamAddr
	delete(r.retired, normalize(host))
	r.mu.Unlock()
}

// SetRetired makes host answer 410 with RetiredBody and no upstream.
// ponytail: per-push URLs of replaced deploys are retired, not served; Phase 6
// wakes them from their kept image.
func (r *Router) SetRetired(host string) {
	r.mu.Lock()
	delete(r.routes, normalize(host))
	r.retired[normalize(host)] = true
	r.mu.Unlock()
}

func (r *Router) Delete(host string) {
	r.mu.Lock()
	delete(r.routes, normalize(host))
	delete(r.retired, normalize(host))
	r.mu.Unlock()
}

// Has reports whether host is routed or retired: both are answered, so both
// get a certificate.
func (r *Router) Has(host string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.routes[normalize(host)]
	return ok || r.retired[normalize(host)]
}

func (r *Router) isRetired(host string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.retired[normalize(host)]
}

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r.isRetired(req.Host) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusGone)
		_, _ = io.WriteString(w, RetiredBody) // client went away; nothing to do
		return
	}
	if !r.Has(req.Host) {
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
	r.rp.ServeHTTP(w, req)
}

// Config configures Serve. A non nil listener is used instead of its address.
type Config struct {
	HTTPAddr, HTTPSAddr         string
	HTTPListener, HTTPSListener net.Listener
	TLS                         bool
	Email, DataDir              string
}

func newServer(addr string, h http.Handler) *http.Server {
	// No WriteTimeout: it would cut off streaming responses.
	return &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
}

// Serve runs the proxy until ctx is cancelled. With TLS off it serves plain
// HTTP on HTTPAddr. With TLS on, HTTPAddr answers ACME challenges and
// redirects to HTTPS, and HTTPSAddr serves with on-demand certificates.
func Serve(ctx context.Context, r *Router, c Config) error {
	if !c.TLS {
		return run(ctx, []*http.Server{newServer(c.HTTPAddr, r)}, []net.Listener{c.HTTPListener}, false)
	}

	certDir := filepath.Join(c.DataDir, "certs")
	if err := os.MkdirAll(certDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(certDir, 0o700); err != nil { //nolint:gosec // a directory needs the x bit; 0700 is owner only
		return err
	}
	var cfg *certmagic.Config
	cache := certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return cfg, nil },
	})
	defer cache.Stop()
	cfg = certmagic.New(cache, certmagic.Config{
		Storage: &certmagic.FileStorage{Path: certDir},
		OnDemand: &certmagic.OnDemandConfig{
			// Default deny: only hosts with a live deployment get a certificate.
			DecisionFunc: func(_ context.Context, name string) error {
				if r.Has(name) {
					return nil
				}
				return errors.New("no deployment for host")
			},
		},
	})
	issuer := certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{
		CA:     certmagic.LetsEncryptProductionCA,
		Email:  c.Email,
		Agreed: true,
	})
	cfg.Issuers = []certmagic.Issuer{issuer}

	httpSrv := newServer(c.HTTPAddr, issuer.HTTPChallengeHandler(r.httpsRedirect()))
	httpsSrv := newServer(c.HTTPSAddr, r)
	httpsSrv.TLSConfig = cfg.TLSConfig()
	httpsSrv.TLSConfig.NextProtos = append([]string{"h2", "http/1.1"}, httpsSrv.TLSConfig.NextProtos...)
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
