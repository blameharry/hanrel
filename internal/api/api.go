// Package api is hanrel's HTTP API. Every request is authenticated with a
// bearer token, rate limited on failed auth per remote IP, authorized by
// action, and resolved inside the token's team (and project, if scoped).
// Anything else in another team or project is reported as not found.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/domains"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// LogSource streams a container's output. *runtime.Runtime satisfies it.
type LogSource interface {
	Logs(ctx context.Context, id string, follow bool, w io.Writer) error
}

const maxBody = 1 << 20

var allActions = []string{
	"projects:create", "projects:read", "projects:update",
	"deploys:create", "deploys:read", "deploys:rollback",
	"env:write", "logs:read", "tokens:create", "audit:read",
	"settings:admin", "previews:read", "previews:approve",
}

// AllActions returns every action a token can hold.
func AllActions() []string { return slices.Clone(allActions) }

// Server is the API handler. Deploys and rollbacks it starts run in the
// background under a server lifetime context, not the request's; Shutdown
// cancels them and waits for them to finish.
type Server struct {
	// GitHub is the base client for GitHub calls (BaseURL and HTTP); nil
	// answers 503 on the GitHub routes. GitHubPoll means the box polls
	// instead of receiving webhooks. Set both before serving.
	GitHub     *github.Client
	GitHubPoll bool
	// Enqueue hands a verified webhook event to the event controller; false
	// means its queue is full. nil answers 503 on the webhook route.
	Enqueue func(github.Event) bool
	// Approve approves a fork PR's commit (ghsync.Controller.Approve); nil
	// answers 503 on the approve route.
	Approve func(ctx context.Context, p store.Project, pr int, sha, by string) (string, error)
	// ForkPull reads a fork PR from GitHub (ghsync.Controller.ForkPull); nil
	// answers 503 on the fork PR route.
	ForkPull func(ctx context.Context, p store.Project, pr int) (github.Pull, error)

	// Assign binds an installation to a team and tears down the previews of
	// the projects that unlinks (ghsync.Controller.Reassign); nil answers 503
	// on the assign route.
	Assign func(ctx context.Context, id int64, team, account string) (prevTeam string, unlinked int64, err error)
	// Network answers GET /api/network.
	Network Network
	// Domains manages custom domains; nil answers 503 on their routes.
	Domains *domains.Manager

	ctx        context.Context
	cancel     context.CancelFunc
	d          *deploy.Deployer
	st         *store.Store
	logs       LogSource
	resolve    validate.Resolver
	allowLocal bool
	mux        *http.ServeMux
	limits     ipLimiter
	wg         sync.WaitGroup
	mu         sync.Mutex // guards closed and every wg.Add, so none races wg.Wait
	closed     bool
}

// New returns the API. The git URL resolver, and whether absolute local repo
// paths are accepted, come from d.Builder when it is a *build.Builder (the
// production one never allows local paths; only the e2e test does).
func New(d *deploy.Deployer, logs LogSource) *Server {
	s := &Server{d: d, st: d.Store, logs: logs, mux: http.NewServeMux(), resolve: validate.SystemResolver}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if b, ok := d.Builder.(*build.Builder); ok {
		s.allowLocal = b.AllowLocal
		if b.Resolve != nil {
			s.resolve = b.Resolve
		}
	}
	s.route("POST /api/projects", "projects:create", s.createProject)
	s.route("GET /api/projects", "projects:read", s.listProjects)
	s.route("PATCH /api/projects/{name}", "projects:update", s.updateProject)
	s.route("POST /api/projects/{name}/deploys", "deploys:create", s.createDeploy)
	s.route("GET /api/projects/{name}/deploys", "deploys:read", s.listDeploys)
	s.route("GET /api/deploys/{id}", "deploys:read", s.getDeploy)
	s.route("POST /api/deploys/{id}/rollback", "deploys:rollback", s.rollback)
	s.route("PUT /api/projects/{name}/env/{key}", "env:write", s.setEnv)
	s.route("GET /api/deploys/{id}/logs", "logs:read", s.streamLogs)
	s.route("POST /api/tokens", "tokens:create", s.createToken)
	s.route("DELETE /api/tokens/{id}", "tokens:create", s.revokeToken)
	s.route("GET /api/audit", "audit:read", s.listAudit)
	s.route("GET /api/github/manifest", "settings:admin", owner(s.githubManifest))
	s.route("POST /api/github/app", "settings:admin", owner(s.createGitHubApp))
	s.route("PUT /api/github/installations/{id}/team", "settings:admin", owner(s.assignInstallation))
	s.route("PUT /api/settings/dns", "settings:admin", owner(s.setDNS))
	s.route("PUT /api/projects/{name}/github", "projects:update", s.linkGitHub)
	s.route("GET /api/projects/{name}/previews", "previews:read", s.listPreviews)
	s.route("GET /api/projects/{name}/previews/{pr}", "previews:read", s.forkPull)
	s.route("POST /api/projects/{name}/previews/{pr}/approve", "previews:approve", s.approvePreview)
	s.route("POST /api/projects/{name}/domains", "projects:update", s.addDomain)
	s.route("GET /api/projects/{name}/domains", "projects:read", s.listDomains)
	s.route("POST /api/projects/{name}/domains/{host}/verify", "projects:update", s.verifyDomain)
	s.route("DELETE /api/domains/{host}", "settings:admin", owner(s.releaseDomain))
	s.route("DELETE /api/projects/{name}/domains/{host}", "projects:update", s.removeDomain)
	s.route("GET /api/network", "projects:read", s.network)
	s.serviceRoutes()
	// Default deny: anything without an action mapping, including a known
	// path with the wrong method, is forbidden.
	s.mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { writeErr(w, http.StatusForbidden, "forbidden") })
	return s
}

// Wait blocks until every background deploy and rollback has finished.
func (s *Server) Wait() { s.wg.Wait() }

// Shutdown cancels background deploys and rollbacks (each records itself
// failed) and waits for them until ctx ends. Call it after the HTTP server has
// stopped and before the store closes.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("background deploys still running: %w", ctx.Err())
	}
}

type tokenKey struct{}

type handler func(w http.ResponseWriter, r *http.Request, tok store.Token)

func (s *Server) route(pattern, action string, h handler) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		tok, _ := r.Context().Value(tokenKey{}).(store.Token)
		if !slices.Contains(tok.Actions, action) {
			writeErr(w, http.StatusForbidden, "token lacks "+action)
			return
		}
		h(w, r, tok)
	})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	if r.TLS != nil {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
	// GitHub authenticates webhooks by signature, not bearer token, and its
	// payloads can exceed the 1 MiB API cap.
	if r.Method == http.MethodPost && r.URL.Path == webhookPath {
		s.webhook(w, r)
		return
	}
	if r.ContentLength > maxBody {
		writeErr(w, http.StatusRequestEntityTooLarge, "request body over 1 MiB")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)

	ip := remoteIP(r)
	if s.limits.blocked(ip) {
		writeErr(w, http.StatusTooManyRequests, "too many failed auth attempts; retry later")
		return
	}
	plain, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var tok store.Token
	var err error
	if !ok || plain == "" {
		err = store.ErrNotFound
	} else {
		tok, err = s.st.AuthToken(plain)
	}
	if errors.Is(err, store.ErrNotFound) {
		s.limits.fail(ip)
		writeErr(w, http.StatusUnauthorized, "missing, unknown or expired token")
		return
	}
	if err != nil {
		internal(w, "auth", err)
		return
	}
	s.mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tokenKey{}, tok)))
}

// remoteIP is the TCP peer address. Forwarding headers are never trusted.
func remoteIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// ipLimiter allows each client 10 failed auths per minute, refilled evenly.
// Clients are keyed by IPv4 address or IPv6 /64, since one host usually
// holds a whole /64. At most maxLimiters entries are kept: idle ones are
// swept, and when full the least recently seen entry is evicted.
// ponytail: token bucket approximates "10 per minute window"; eviction is an
// O(n) scan only when the map is full. Use an LRU list if that gets hot.
type ipLimiter struct {
	mu    sync.Mutex
	m     map[string]*ipEntry
	swept time.Time
}

type ipEntry struct {
	lim  *rate.Limiter
	seen time.Time
}

const (
	failedAuthBurst = 10
	limiterIdle     = 10 * time.Minute
	maxLimiters     = 10000
)

// limitKey is the IPv4 address, or the /64 of an IPv6 address.
func limitKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	p, _ := a.Prefix(64) // cannot fail for a valid IPv6 address
	return p.String()
}

func (l *ipLimiter) blocked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.m[limitKey(ip)]
	return ok && e.lim.Tokens() < 1
}

func (l *ipLimiter) fail(ip string) {
	key := limitKey(ip)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Sub(l.swept) > time.Minute {
		l.sweep(now)
	}
	if l.m == nil {
		l.m = map[string]*ipEntry{}
	}
	e, ok := l.m[key]
	if !ok {
		if len(l.m) >= maxLimiters {
			l.sweep(now)
		}
		if len(l.m) >= maxLimiters {
			oldest := ""
			for k, x := range l.m {
				if oldest == "" || x.seen.Before(l.m[oldest].seen) {
					oldest = k
				}
			}
			delete(l.m, oldest)
		}
		e = &ipEntry{lim: rate.NewLimiter(rate.Every(time.Minute/failedAuthBurst), failedAuthBurst)}
		l.m[key] = e
	}
	e.seen = now
	e.lim.Allow()
}

func (l *ipLimiter) sweep(now time.Time) {
	for k, e := range l.m {
		if now.Sub(e.seen) > limiterIdle {
			delete(l.m, k)
		}
	}
	l.swept = now
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v) // client went away; nothing to do
}

// writeErr writes {"error": msg}. Callers never put env values or tokens in msg.
func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// internal logs err (store and crypto errors carry no secret values) and
// answers with a generic 500.
func internal(w http.ResponseWriter, what string, err error) {
	slog.Error("api", "op", what, "err", err)
	writeErr(w, http.StatusInternalServerError, "internal error")
}

// decode reads one JSON object with unknown fields rejected. An empty body
// decodes as {} when emptyOK. It writes the error response and returns false
// on failure.
func decode(w http.ResponseWriter, r *http.Request, v any, emptyOK bool) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if errors.Is(err, io.EOF) && emptyOK {
		return true
	}
	if err == nil && dec.More() {
		err = errors.New("trailing data")
	}
	if err == nil {
		return true
	}
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		writeErr(w, http.StatusRequestEntityTooLarge, "request body over 1 MiB")
		return false
	}
	writeErr(w, http.StatusBadRequest, "bad JSON body: "+err.Error())
	return false
}
