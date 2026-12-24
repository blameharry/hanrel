// Package api is hanrel's HTTP API. Every request is authenticated with a
// bearer token or a browser session, rate limited on failed auth per remote
// IP, authorized by action, and resolved inside the caller's team (and
// project, if scoped).
// Anything else in another team or project is reported as not found.
package api

import (
	"bytes"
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
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/blameharry/hanrel/internal/alerts"
	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/data"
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
	"projects:create", "projects:read", "projects:update", "projects:delete", "projects:branch",
	"deploys:create", "deploys:upload", "deploys:read", "deploys:rollback",
	"env:read", "env:write", "logs:read", "tokens:create", "audit:read",
	"settings:admin", "previews:read", "previews:approve",
	"databases:read", "databases:write", "databases:delete", "backups:target",
	"alerts:read", "alerts:write",
}

// AllActions returns the actions of an admin token: every action, including
// those later releases add. The API never grants it (see createToken).
func AllActions() []string { return []string{store.AdminAction} }

// Server is the API handler. Deploys and rollbacks it starts run in the
// background under a server lifetime context, not the request's; Shutdown
// cancels them and waits for them to finish.
type Server struct {
	// GitHub is the base client for GitHub calls (BaseURL and HTTP); nil
	// answers 503 on the GitHub routes. GitHubPoll means the box polls
	// instead of receiving webhooks. Set both before serving.
	GitHub     *github.Client
	GitHubPoll bool
	// GitHubWeb is where users authorize, https://github.com; tests replace it.
	GitHubWeb string
	// AppURL is where an app host is reached; nil means https://host. Web
	// serves the dashboard on every path outside /api/; nil serves none.
	AppURL func(host string) string
	Web    http.Handler
	// Enqueue hands a verified webhook event to the event controller; false
	// means its queue is full. nil answers 503 on the webhook route.
	Enqueue func(github.Event) bool
	// Approve approves a fork PR's commit (ghsync.Controller.Approve); nil
	// answers 503 on the approve route.
	Approve func(ctx context.Context, p store.Project, pr int, sha, by string) (string, error)
	// ForkPull reads a fork PR from GitHub (ghsync.Controller.ForkPull); nil
	// answers 503 on the fork PR route.
	ForkPull func(ctx context.Context, p store.Project, pr int) (github.Pull, error)
	// Settle ends a push to a preview (ghsync.Controller.Settle); nil only stops
	// the services the preview no longer has.
	Settle func(ctx context.Context, p store.Project, deps []store.Deploy)
	// Data runs the managed databases; nil answers 503 on routes that change one.
	Data *data.Manager

	// Assign binds an installation to a team and tears down the previews of
	// the projects that unlinks (ghsync.Controller.Reassign); nil answers 503
	// on the assign route.
	Assign func(ctx context.Context, id int64, team, account string) (prevTeam string, unlinked int64, err error)
	// Network answers GET /api/network.
	Network Network
	// Egress is the last egress check's result for GET /api/network; nil is
	// "off".
	Egress func() (status, detail string)
	// Disk is the free disk space for GET /api/network; nil or not ok leaves it
	// out.
	Disk func() (s deploy.DiskStatus, ok bool)
	// Leftovers lists the volumes no row has, for GET /api/leftovers; nil is none.
	Leftovers func(context.Context) ([]Leftover, error)
	// ProjectGone tells GitHub that a project's previews are gone
	// (ghsync.Controller.ProjectGone), as far as it can; nil tells nobody.
	ProjectGone func(ctx context.Context, p store.Project)
	// PreviewClosed tells GitHub that one preview was closed by hand
	// (ghsync.Controller.PreviewClosed), as far as it can; nil tells nobody.
	PreviewClosed func(ctx context.Context, p store.Project, pv store.Preview)
	// DropBuilder removes a build container with its cache
	// (build.Builders.Remove), EraseCert a host's certificate from the disk
	// (proxy.Certs.Erase); nil: there are none.
	DropBuilder func(ctx context.Context, s build.Scope) error
	EraseCert   func(host string) error
	// Alerts sends alerts to the teams' webhooks; nil answers 503 on the routes
	// that need it.
	Alerts *alerts.Manager
	// Domains manages custom domains; nil answers 503 on their routes.
	Domains *domains.Manager

	updating atomic.Bool // see SetUpdating

	ctx     context.Context
	cancel  context.CancelFunc
	uploads map[string]int // uploads on the box by team, under mu
	// sending cancels the uploads to a preview (previewKey) that are not deploys
	// yet, under mu. One becomes deploys under closing's read lock, and a preview
	// is closed under its write lock: so the upload is in, or it is cancelled.
	sending    map[string]map[*context.CancelCauseFunc]bool
	closing    sync.RWMutex
	d          *deploy.Deployer
	st         *store.Store
	logs       LogSource
	resolve    validate.Resolver
	allowLocal bool
	mux        routes
	authMux    routes // sign in and account routes; each checks its own caller
	limits     ipLimiter
	// authRecheck is how often a long lived response checks its caller again.
	// Tests lower it before the first request.
	authRecheck time.Duration
	// Login attempts per client and per account.
	loginIPs, loginAccounts ipLimiter
	totpTries               ipLimiter // per user, 10 in 15 minutes
	flows                   flows
	alertTests              ipLimiter // per team: each makes the server call an address somebody typed
	reauths                 ipLimiter // per user; apart from login, which anyone can use up
	wg                      sync.WaitGroup
	mu                      sync.Mutex // guards closed and every wg.Add, so none races wg.Wait
	closed                  bool
	delMu                   sync.Mutex
	deletes                 map[string]bool // running deletions by project ID, see startDelete
}

// New returns the API. The git URL resolver, and whether absolute local repo
// paths are accepted, come from d.Builder when it is a *build.Builder (the
// production one never allows local paths; only the e2e test does).
func New(d *deploy.Deployer, logs LogSource) *Server {
	s := &Server{GitHubWeb: "https://github.com", d: d, st: d.Store, logs: logs, resolve: validate.SystemResolver, authRecheck: 30 * time.Second}
	s.loginIPs.burst, s.loginAccounts.burst = loginIPBurst, loginAccountBurst
	s.totpTries.per = 15 * time.Minute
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
	s.route("DELETE /api/projects/{name}", "projects:delete", fresh(s.deleteProject))
	s.route("POST /api/projects/{name}/deploys", "deploys:create", s.createDeploy)
	s.route("GET /api/projects/{name}/deploys", "deploys:read", s.listDeploys)
	s.route(uploadRoute, uploadAction, s.createUpload)
	s.route("GET /api/deploys/{id}", "deploys:read", s.getDeploy)
	s.route("GET /api/deploys/{id}/functions", "deploys:read", s.listFunctions)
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
	s.route("DELETE /api/projects/{name}/previews/{preview}", uploadAction, s.closePreview)
	s.route("DELETE /api/box/previews/{preview}", "settings:admin", owner(fresh(s.closeBoxPreview)))
	s.route("POST /api/projects/{name}/domains", "projects:update", s.addDomain)
	s.route("GET /api/projects/{name}/domains", "projects:read", s.listDomains)
	s.route("POST /api/projects/{name}/domains/{host}/verify", "projects:update", s.verifyDomain)
	s.route("GET /api/projects/{name}/domains/{host}/status", "projects:read", s.domainStatus)
	s.route("DELETE /api/domains/{host}", "settings:admin", owner(s.releaseDomain))
	s.route("DELETE /api/projects/{name}/domains/{host}", "projects:update", s.removeDomain)
	s.route("GET /api/leftovers", "settings:admin", owner(s.leftovers))
	s.route("GET /api/network", "projects:read", s.network)
	s.authRoutes()
	s.teamRoutes()
	s.dashboardRoutes()
	s.serviceRoutes()
	s.databaseRoutes()
	s.alertRoutes()
	// Default deny: anything without an action mapping, including a known
	// path with the wrong method, is forbidden.
	s.mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { writeErr(w, http.StatusForbidden, "forbidden") })
	return s
}

// Wait blocks until every background deploy and rollback has finished.
func (s *Server) Wait() { s.wg.Wait() }

// SetUpdating refuses everything that changes something, signing in and webhooks
// included, for as long as an update may still put the old version and its
// database back.
func (s *Server) SetUpdating(on bool) { s.updating.Store(on) }

// finishing is what is said meanwhile. The dashboard goes by the code.
func finishing(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "an update of hanrel is finishing, which takes up to a minute or two; try again in a moment", "code": "updating"})
}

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

// routes is a mux that remembers its patterns, so a test can walk every
// registered route. http.ServeMux has no way to list them.
type routes struct {
	mux      http.ServeMux
	patterns []string
}

func (m *routes) HandleFunc(pattern string, h http.HandlerFunc) {
	m.patterns = append(m.patterns, pattern)
	m.mux.HandleFunc(pattern, h)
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
	if r.TLS != nil {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
	if s.Web != nil && !strings.HasPrefix(r.URL.Path, "/api/") {
		s.Web.ServeHTTP(w, r)
		return
	}
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	// Before anything else, so that no route can miss it: a safe method changes
	// nothing.
	if s.updating.Load() && !safeMethod(r.Method) {
		finishing(w)
		return
	}
	// GitHub authenticates webhooks by signature, not bearer token, and its
	// payloads can exceed the 1 MiB API cap.
	if r.Method == http.MethodPost && r.URL.Path == webhookPath {
		s.webhook(w, r)
		return
	}
	// Here, before either mux, so no route can miss it.
	if r.Header.Get("Authorization") == "" && foreignPage(r) {
		writeErr(w, http.StatusForbidden, crossOrigin)
		return
	}
	if isUpload(r) { // far over maxBody, and read only once it is authorized
		s.upload(w, r)
		return
	}
	if r.ContentLength > maxBody {
		writeErr(w, http.StatusRequestEntityTooLarge, "request body over 1 MiB")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)

	if _, pattern := s.authMux.mux.Handler(r); pattern != "" {
		s.authMux.mux.ServeHTTP(w, r)
		return
	}
	authed, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	// Authorize again once the body is in: a request opened early and
	// finished late gets the rights its caller has then, not had before.
	had, ok := readBody(w, r)
	if !ok {
		return
	}
	if had {
		if authed, ok = s.authenticate(w, r); !ok {
			return
		}
	}
	s.mux.mux.ServeHTTP(w, authed)
}

// bodyTimeout is how long a client may take to send a request body.
var bodyTimeout = 30 * time.Second

// readBody reads the whole body (ServeHTTP capped it) into memory, so no
// handler ever waits for the client. It reports whether there was one, and
// writes the error response and returns ok false on failure.
func readBody(w http.ResponseWriter, r *http.Request) (had, ok bool) {
	// httptest's recorder cannot set deadlines; a real connection can. The
	// deadline is lifted again: it would cut off a log stream's connection.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(bodyTimeout))
	b, err := io.ReadAll(r.Body)
	_ = rc.SetReadDeadline(time.Time{})
	if _, big := errors.AsType[*http.MaxBytesError](err); big {
		writeErr(w, http.StatusRequestEntityTooLarge, "request body over 1 MiB")
		return false, false
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "could not read the request body")
		return false, false
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	return len(b) > 0, true
}

// remoteIP is the TCP peer address. Forwarding headers are never trusted.
func remoteIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// ipLimiter allows each client burst attempts (10 failed auths if 0) every
// per (a minute if 0), refilled evenly.
// Clients are keyed by IPv4 address or IPv6 /64, since one host usually
// holds a whole /64. At most maxLimiters entries are kept: idle ones are
// swept, and when full the least recently seen entry is evicted.
// ponytail: token bucket approximates "10 per minute window"; eviction is an
// O(n) scan only when the map is full. Use an LRU list if that gets hot.
type ipLimiter struct {
	burst int
	per   time.Duration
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
	limiterIdle     = 20 * time.Minute // longer than any limiter takes to refill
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

func (l *ipLimiter) fail(ip string) { l.take(ip) }

// take counts one attempt and reports whether it was within the limit.
func (l *ipLimiter) take(ip string) bool {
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
		burst := l.burst
		if burst == 0 {
			burst = failedAuthBurst
		}
		per := l.per
		if per == 0 {
			per = time.Minute
		}
		e = &ipEntry{lim: rate.NewLimiter(rate.Every(per/time.Duration(burst)), burst)}
		l.m[key] = e
	}
	e.seen = now
	return e.lim.Allow()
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

// unmarshal reads a patch into v, which keeps the fields it does not name.
func unmarshal(patch json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(patch))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: bad JSON body: %w", validate.ErrInvalid, err)
	}
	return nil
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
