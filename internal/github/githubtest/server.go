// Package githubtest is a fake GitHub for tests: the REST calls the github
// client makes, App JWT and installation token checks, and git over
// http-backend for clone tests.
package githubtest

import (
	"bytes"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: httpoxy is fixed since Go 1.6.3; test-only git http-backend
	"net/http/httptest"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/github"
)

const clientID = "Iv23hanreltest"

// One key per test binary: RSA generation is slow and tests do not need
// distinct keys.
var testKey = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

// Call is one request the fake received. Token is the bearer JWT or
// installation token, or the Basic password for git.
type Call struct {
	Method, Path string
	Body         []byte
	Token        string
	IfNoneMatch  string
}

// Server is a fake GitHub. Use New.
type Server struct {
	*httptest.Server
	Key           *rsa.PrivateKey
	AppID         int64
	WebhookSecret string

	t        *testing.T
	home     string
	mu       sync.Mutex
	ttl      time.Duration
	poll     int
	suspend  map[int64]bool
	nextID   int64
	author   string
	repos    map[int64]*repo
	tokens   map[string]grant
	calls    []Call
	failures []failure
}

type repo struct {
	github.Repo
	branches map[string]string
	pulls    map[int]github.Pull
	perms    map[string]string
	runs     []github.CheckRun
	comments []comment
	gitDir   string
}

type comment struct {
	id   int64
	pr   int
	body string
}

type grant struct {
	inst    int64
	repos   []int64
	perms   map[string]string
	expires time.Time
}

type failure struct {
	method, prefix string
	status         int
	header         http.Header // replaces the default headers when non nil
}

// New starts a TLS fake GitHub, closed when the test ends. It verifies every
// App JWT against Key (alg, signature, iat, exp, iss) and every installation
// token it minted (installation, repo, permission, expiry).
func New(t *testing.T) *Server {
	t.Helper()
	secret := make([]byte, 16)
	_, _ = rand.Read(secret)
	s := &Server{
		Key: testKey(), AppID: 1001, WebhookSecret: hex.EncodeToString(secret),
		t: t, home: t.TempDir(), ttl: time.Hour, poll: 60, suspend: map[int64]bool{}, nextID: 5000,
		repos: map[int64]*repo{}, tokens: map[string]grant{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /app-manifests/{code}/conversions", s.conversion)
	mux.HandleFunc("GET /app/installations", s.app(s.installations))
	mux.HandleFunc("POST /app/installations/{id}/access_tokens", s.app(s.accessToken))
	mux.HandleFunc("GET /repos/{owner}/{name}/installation", s.app(s.repoInstallation))
	mux.HandleFunc("GET /installation/repositories", s.tokenRepos)
	mux.HandleFunc("GET /repos/{owner}/{name}", s.repo("metadata", "read", s.getRepo))
	mux.HandleFunc("GET /repos/{owner}/{name}/branches", s.repo("contents", "read", s.listBranches))
	mux.HandleFunc("GET /repos/{owner}/{name}/branches/{branch...}", s.repo("contents", "read", s.getBranch))
	mux.HandleFunc("GET /repos/{owner}/{name}/pulls", s.repo("pull_requests", "read", s.listPulls))
	mux.HandleFunc("GET /repos/{owner}/{name}/pulls/{n}", s.repo("pull_requests", "read", s.getPull))
	mux.HandleFunc("POST /repos/{owner}/{name}/check-runs", s.repo("checks", "write", s.createRun))
	mux.HandleFunc("PATCH /repos/{owner}/{name}/check-runs/{id}", s.repo("checks", "write", s.updateRun))
	mux.HandleFunc("POST /repos/{owner}/{name}/issues/{n}/comments", s.repo("pull_requests", "write", s.createComment))
	mux.HandleFunc("PATCH /repos/{owner}/{name}/issues/comments/{id}", s.repo("pull_requests", "write", s.updateComment))
	mux.HandleFunc("GET /repos/{owner}/{name}/collaborators/{user}/permission", s.repo("metadata", "read", s.permission))
	mux.HandleFunc("/{owner}/{git}/", s.git)
	s.Server = httptest.NewTLSServer(s.record(mux))
	t.Cleanup(s.Close)
	return s
}

// Client returns a github.Client pointed at the fake and trusting its cert.
func (s *Server) Client() *github.Client {
	hc := s.Server.Client()
	hc.Timeout = 30 * time.Second
	return &github.Client{BaseURL: s.URL, HTTP: hc, App: github.App{ID: s.AppID, ClientID: clientID, Key: s.Key}, WriteGap: time.Millisecond}
}

// SetTokenTTL sets the lifetime of installation tokens minted from now on.
func (s *Server) SetTokenTTL(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ttl = d
}

// AddRepo registers owner/name with id, installed on installation inst, with
// default branch main.
func (s *Server) AddRepo(owner, name string, id, inst int64) github.Repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := github.Repo{ID: id, Owner: owner, Name: name, DefaultBranch: "main", Installation: inst}
	s.repos[id] = &repo{Repo: r, branches: map[string]string{}, pulls: map[int]github.Pull{}, perms: map[string]string{}}
	return r
}

// Rename renames r to owner/name; only the new name answers from now on.
func (s *Server) Rename(r github.Repo, owner, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.get(r)
	x.Owner, x.Name = owner, name
}

func (s *Server) get(r github.Repo) *repo {
	x := s.repos[r.ID]
	if x == nil {
		s.t.Fatalf("githubtest: unknown repo %d", r.ID)
	}
	return x
}

// SetBranch points branch name at sha.
func (s *Server) SetBranch(r github.Repo, name, sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.get(r).branches[name] = sha
}

// SetAuthor makes every branch's head name its author so.
func (s *Server) SetAuthor(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.author = name
}

// DeleteBranch removes branch name.
func (s *Server) DeleteBranch(r github.Repo, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.get(r).branches, name)
}

// OpenPR opens (or replaces) PR p.Number. State "closed" keeps it readable
// by number but out of the open list, like a closed PR on GitHub.
func (s *Server) OpenPR(r github.Repo, p github.Pull) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.get(r).pulls[p.Number] = p
}

// ClosePR closes PR n.
func (s *Server) ClosePR(r github.Repo, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.get(r).pulls, n)
}

// SetPollInterval sets the X-Poll-Interval (seconds) of list answers; 60 by default.
func (s *Server) SetPollInterval(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.poll = n
}

// Suspend marks installation inst suspended (or not) in the installations list.
func (s *Server) Suspend(inst int64, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.suspend[inst] = on
}

// SetPermission sets user's role: admin, maintain, write, triage or read.
func (s *Server) SetPermission(r github.Repo, user, perm string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.get(r).perms[user] = perm
}

// ServeGit serves the git repo at dir (bare, or a .git dir) at
// /<owner>/<name>.git through git http-backend. Requests need Basic auth
// x-access-token:<a token minted for r with contents:read>.
func (s *Server) ServeGit(r github.Repo, dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.get(r).gitDir = dir
}

// Calls returns the requests with this method whose path starts with pathPrefix.
func (s *Server) Calls(method, pathPrefix string) []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Call
	for _, c := range s.calls {
		if c.Method == method && strings.HasPrefix(c.Path, pathPrefix) {
			out = append(out, c)
		}
	}
	return out
}

// CheckRuns returns r's check runs in creation order.
func (s *Server) CheckRuns(r github.Repo) []github.CheckRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.get(r).runs)
}

// Comments returns the bodies of PR pr's comments in creation order.
func (s *Server) Comments(r github.Repo, pr int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.get(r).comments {
		if c.pr == pr {
			out = append(out, c.body)
		}
	}
	return out
}

// Sign returns the X-Hub-Signature-256 value for body.
func (s *Server) Sign(body []byte) string {
	m := hmac.New(sha256.New, []byte(s.WebhookSecret))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// FailNext makes the next request matching method and pathPrefix fail with
// status (a 403 carries GitHub's secondary rate limit message).
func (s *Server) FailNext(method, pathPrefix string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = append(s.failures, failure{method, pathPrefix, status, nil})
}

// FailNextHeader is FailNext with exactly these response headers: a 403
// with an empty h is a permission refusal, not a rate limit.
func (s *Server) FailNextHeader(method, pathPrefix string, status int, h http.Header) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = append(s.failures, failure{method, pathPrefix, status, h})
}

// record logs every request and applies FailNext.
func (s *Server) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if _, pw, ok := r.BasicAuth(); ok {
			tok = pw
		}
		s.mu.Lock()
		s.calls = append(s.calls, Call{r.Method, r.URL.Path, body, tok, r.Header.Get("If-None-Match")})
		for i, f := range s.failures {
			if f.method == r.Method && strings.HasPrefix(r.URL.Path, f.prefix) {
				s.failures = slices.Delete(s.failures, i, i+1)
				s.mu.Unlock()
				// A 500 echoes the caller's credential across byte 200 so tests
				// prove the client scrubs it (before truncating) from errors.
				// Without a token it echoes the path, which holds the manifest
				// code.
				msg := "Server Error " + strings.Repeat("x", 180) + " " + tok
				if tok == "" {
					msg = "Server Error at " + r.URL.Path
				}
				switch {
				case f.header != nil:
					for k, v := range f.header {
						w.Header()[k] = v
					}
					if f.status == http.StatusForbidden && len(f.header) == 0 {
						msg = "Resource not accessible by integration"
					}
				case f.status == http.StatusForbidden:
					w.Header().Set("Retry-After", "60")
					msg = "You have exceeded a secondary rate limit. Please wait a few minutes before you try again."
				}
				writeJSON(w, f.status, map[string]string{"message": msg})
				return
			}
		}
		s.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"message": msg})
}

// app wraps a handler that needs a valid App JWT.
func (s *Server) app(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !s.verifyJWT(tok) {
			fail(w, http.StatusUnauthorized, "A JSON web token could not be decoded")
			return
		}
		h(w, r)
	}
}

func (s *Server) verifyJWT(tok string) bool {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return false
	}
	dec := base64.RawURLEncoding.DecodeString
	h, err1 := dec(parts[0])
	c, err2 := dec(parts[1])
	sig, err3 := dec(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	var head struct{ Alg, Typ string }
	var claims struct {
		Iat, Exp int64
		Iss      string
	}
	if json.Unmarshal(h, &head) != nil || head.Alg != "RS256" || json.Unmarshal(c, &claims) != nil {
		return false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&s.Key.PublicKey, crypto.SHA256, sum[:], sig) != nil {
		return false
	}
	now := time.Now().Unix()
	return claims.Iat <= now && claims.Exp > now && claims.Exp-claims.Iat <= 600 && claims.Exp <= now+600 &&
		(claims.Iss == clientID || claims.Iss == strconv.FormatInt(s.AppID, 10))
}

// repo wraps a handler for /repos/{owner}/{name}/... that needs an
// installation token granting perm at level (or write for read) on that repo.
func (s *Server) repo(perm, level string, h func(http.ResponseWriter, *http.Request, *repo)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		s.mu.Lock()
		x := s.byName(r.PathValue("owner"), r.PathValue("name"))
		g, ok := s.tokens[tok]
		s.mu.Unlock()
		if x == nil {
			fail(w, http.StatusNotFound, "Not Found")
			return
		}
		if !ok || time.Now().After(g.expires) {
			fail(w, http.StatusUnauthorized, "Bad credentials")
			return
		}
		if g.inst != x.Installation || !slices.Contains(g.repos, x.ID) || !allows(g.perms, perm, level) {
			fail(w, http.StatusForbidden, "Resource not accessible by integration")
			return
		}
		h(w, r, x)
	}
}

func allows(perms map[string]string, perm, level string) bool {
	have := perms[perm]
	return have == level || (level == "read" && have == "write")
}

// byName finds a repo; s.mu must be held.
func (s *Server) byName(owner, name string) *repo {
	for _, x := range s.repos {
		if x.Owner == owner && x.Name == name {
			return x
		}
	}
	return nil
}

func (s *Server) conversion(w http.ResponseWriter, r *http.Request) {
	key := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(s.Key)})
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": s.AppID, "slug": "hanrel-test", "client_id": clientID, "client_secret": "test-client-secret",
		"webhook_secret": s.WebhookSecret, "pem": string(key), "html_url": "https://github.com/apps/hanrel-test",
	})
}

func (s *Server) installations(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[int64]string{}
	for _, x := range s.repos {
		seen[x.Installation] = x.Owner
	}
	var out []map[string]any
	for _, id := range slices.Sorted(maps.Keys(seen)) {
		var at any
		if s.suspend[id] {
			at = "2026-12-01T00:00:00Z"
		}
		out = append(out, map[string]any{"id": id, "account": map[string]string{"login": seen[id]}, "suspended_at": at})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) accessToken(w http.ResponseWriter, r *http.Request) {
	inst, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	var req struct {
		RepositoryIDs []int64           `json:"repository_ids"`
		Repositories  []string          `json:"repositories"`
		Permissions   map[string]string `json:"permissions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Permissions) == 0 || (len(req.RepositoryIDs)+len(req.Repositories) == 0 && !maps.Equal(req.Permissions, map[string]string{"metadata": "read"})) {
		fail(w, http.StatusUnprocessableEntity, "the fake requires repository and permission scoping")
		return
	}
	whole := len(req.RepositoryIDs)+len(req.Repositories) == 0 // metadata only, checked above
	s.mu.Lock()
	defer s.mu.Unlock()
	g := grant{inst: inst, perms: req.Permissions, expires: time.Now().Add(s.ttl).Truncate(time.Second)}
	for _, x := range s.repos {
		if x.Installation == inst && (whole || slices.Contains(req.RepositoryIDs, x.ID) || slices.Contains(req.Repositories, x.Name)) {
			g.repos = append(g.repos, x.ID)
		}
	}
	if !whole && len(g.repos) != len(req.RepositoryIDs)+len(req.Repositories) {
		fail(w, http.StatusUnprocessableEntity, "There is at least one repository that does not exist or is not accessible to the parent installation.")
		return
	}
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	tok := "ghs_" + hex.EncodeToString(b)
	s.tokens[tok] = g
	writeJSON(w, http.StatusCreated, map[string]any{"token": tok, "expires_at": g.expires.UTC().Format(time.RFC3339)})
}

func (s *Server) repoInstallation(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	x := s.byName(r.PathValue("owner"), r.PathValue("name"))
	s.mu.Unlock()
	if x == nil {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": x.Installation})
}

// tokenRepos lists the repos the caller's installation token covers.
func (s *Server) tokenRepos(w http.ResponseWriter, r *http.Request) {
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.tokens[tok]
	if !ok || time.Now().After(g.expires) {
		fail(w, http.StatusUnauthorized, "Bad credentials")
		return
	}
	var out []map[string]any
	for _, id := range g.repos {
		if x := s.repos[id]; x != nil {
			out = append(out, map[string]any{
				"id": x.ID, "full_name": x.Owner + "/" + x.Name, "name": x.Name, "private": true,
				"default_branch": x.DefaultBranch, "owner": map[string]string{"login": x.Owner},
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"total_count": len(out), "repositories": out})
}

func (s *Server) getRepo(w http.ResponseWriter, r *http.Request, x *repo) {
	writeJSON(w, http.StatusOK, map[string]any{"id": x.ID, "name": x.Name, "default_branch": x.DefaultBranch, "owner": map[string]string{"login": x.Owner}})
}

// page serves one page of a list with Link, ETag (and 304) and X-Poll-Interval.
func (s *Server) page(w http.ResponseWriter, r *http.Request, items []any) {
	per, err := strconv.Atoi(r.URL.Query().Get("per_page"))
	if err != nil || per < 1 || per > 100 {
		per = 30
	}
	n, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || n < 1 {
		n = 1
	}
	lo, hi := min((n-1)*per, len(items)), min(n*per, len(items))
	chunk := items[lo:hi]
	if chunk == nil {
		chunk = []any{}
	}
	body, _ := json.Marshal(chunk)
	sum := sha256.Sum256(body)
	etag := `W/"` + hex.EncodeToString(sum[:]) + `"`
	w.Header().Set("ETag", etag)
	s.mu.Lock()
	w.Header().Set("X-Poll-Interval", strconv.Itoa(s.poll))
	s.mu.Unlock()
	if hi < len(items) {
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(n+1))
		w.Header().Set("Link", fmt.Sprintf(`<%s%s?%s>; rel="next"`, s.URL, r.URL.Path, q.Encode()))
	}
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (s *Server) listBranches(w http.ResponseWriter, r *http.Request, x *repo) {
	s.mu.Lock()
	var items []any
	for _, name := range slices.Sorted(maps.Keys(x.branches)) {
		items = append(items, map[string]any{"name": name, "commit": map[string]string{"sha": x.branches[name]}})
	}
	s.mu.Unlock()
	s.page(w, r, items)
}

func (s *Server) getBranch(w http.ResponseWriter, r *http.Request, x *repo) {
	s.mu.Lock()
	sha, ok := x.branches[r.PathValue("branch")]
	author := s.author
	s.mu.Unlock()
	if !ok {
		fail(w, http.StatusNotFound, "Branch not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": r.PathValue("branch"), "commit": map[string]any{"sha": sha, "commit": map[string]any{"author": map[string]string{"name": author}}}})
}

func (s *Server) listPulls(w http.ResponseWriter, r *http.Request, x *repo) {
	s.mu.Lock()
	var items []any
	nums := slices.Sorted(maps.Keys(x.pulls))
	slices.Reverse(nums) // newest first, like GitHub
	for _, n := range nums {
		if x.pulls[n].State != "closed" {
			items = append(items, pullJSON(x.pulls[n]))
		}
	}
	s.mu.Unlock()
	s.page(w, r, items)
}

func (s *Server) getPull(w http.ResponseWriter, r *http.Request, x *repo) {
	n, _ := strconv.Atoi(r.PathValue("n"))
	s.mu.Lock()
	p, ok := x.pulls[n]
	s.mu.Unlock()
	if !ok {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	writeJSON(w, http.StatusOK, pullJSON(p))
}

func pullJSON(p github.Pull) map[string]any {
	var head any
	if p.HeadRepoID != 0 {
		head = map[string]any{"id": p.HeadRepoID, "full_name": p.HeadRepo, "fork": p.Fork}
	}
	state := p.State
	if state == "" {
		state = "open"
	}
	return map[string]any{
		"number": p.Number, "title": p.Title, "state": state, "user": map[string]string{"login": p.User},
		"head": map[string]any{"sha": p.HeadSHA, "ref": p.HeadRef, "repo": head},
		"base": map[string]any{"repo": map[string]any{"id": p.BaseRepoID}},
	}
}

type runBody struct {
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"details_url"`
	Output     *struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	} `json:"output"`
	Actions []github.CheckAction `json:"actions"`
}

// apply merges the fields present in b into cr, like GitHub's PATCH.
func (b runBody) apply(cr *github.CheckRun) {
	set := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	set(&cr.Name, b.Name)
	set(&cr.HeadSHA, b.HeadSHA)
	set(&cr.Status, b.Status)
	set(&cr.Conclusion, b.Conclusion)
	set(&cr.DetailsURL, b.DetailsURL)
	if b.Output != nil {
		cr.Title, cr.Summary = b.Output.Title, b.Output.Summary
	}
	if b.Actions != nil {
		cr.Actions = b.Actions
	}
}

func (b runBody) valid() bool {
	if len(b.Actions) > 3 {
		return false
	}
	for _, a := range b.Actions {
		if len(a.Label) > 20 || len(a.Description) > 40 || len(a.Identifier) > 20 {
			return false
		}
	}
	return true
}

func (s *Server) createRun(w http.ResponseWriter, r *http.Request, x *repo) {
	var b runBody
	if json.NewDecoder(r.Body).Decode(&b) != nil || b.Name == "" || len(b.HeadSHA) != 40 || !b.valid() {
		fail(w, http.StatusUnprocessableEntity, "Invalid request")
		return
	}
	s.mu.Lock()
	s.nextID++
	cr := github.CheckRun{ID: s.nextID}
	b.apply(&cr)
	x.runs = append(x.runs, cr)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{"id": cr.ID})
}

func (s *Server) updateRun(w http.ResponseWriter, r *http.Request, x *repo) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var b runBody
	if json.NewDecoder(r.Body).Decode(&b) != nil || !b.valid() {
		fail(w, http.StatusUnprocessableEntity, "Invalid request")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range x.runs {
		if x.runs[i].ID == id {
			if b.Status != "" && b.Status != "completed" {
				x.runs[i].Conclusion = ""
			}
			b.apply(&x.runs[i])
			writeJSON(w, http.StatusOK, map[string]any{"id": id})
			return
		}
	}
	fail(w, http.StatusNotFound, "Not Found")
}

func (s *Server) createComment(w http.ResponseWriter, r *http.Request, x *repo) {
	n, _ := strconv.Atoi(r.PathValue("n"))
	var b struct{ Body string }
	if json.NewDecoder(r.Body).Decode(&b) != nil || b.Body == "" {
		fail(w, http.StatusUnprocessableEntity, "Invalid request")
		return
	}
	s.mu.Lock()
	s.nextID++
	c := comment{s.nextID, n, b.Body}
	x.comments = append(x.comments, c)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{"id": c.id})
}

func (s *Server) updateComment(w http.ResponseWriter, r *http.Request, x *repo) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var b struct{ Body string }
	if json.NewDecoder(r.Body).Decode(&b) != nil || b.Body == "" {
		fail(w, http.StatusUnprocessableEntity, "Invalid request")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range x.comments {
		if x.comments[i].id == id {
			x.comments[i].body = b.Body
			writeJSON(w, http.StatusOK, map[string]any{"id": id})
			return
		}
	}
	fail(w, http.StatusNotFound, "Not Found")
}

// permission answers like GitHub: role_name is the fine role, permission the
// coarse one (maintain reads as write, triage as read).
func (s *Server) permission(w http.ResponseWriter, r *http.Request, x *repo) {
	s.mu.Lock()
	role := x.perms[r.PathValue("user")]
	s.mu.Unlock()
	coarse := map[string]string{"admin": "admin", "maintain": "write", "write": "write", "triage": "read", "read": "read", "": "none"}[role]
	if role == "" {
		role = "none"
	}
	writeJSON(w, http.StatusOK, map[string]any{"permission": coarse, "role_name": role})
}

// git serves /<owner>/<name>.git/... through git http-backend.
func (s *Server) git(w http.ResponseWriter, r *http.Request) {
	name, ok := strings.CutSuffix(r.PathValue("git"), ".git")
	user, tok, basic := r.BasicAuth()
	s.mu.Lock()
	var x *repo
	if ok {
		x = s.byName(r.PathValue("owner"), name)
	}
	g, minted := s.tokens[tok]
	s.mu.Unlock()
	if x == nil || x.gitDir == "" {
		http.NotFound(w, r)
		return
	}
	if !basic || user != "x-access-token" || !minted || time.Now().After(g.expires) ||
		g.inst != x.Installation || !slices.Contains(g.repos, x.ID) || !allows(g.perms, "contents", "read") {
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "Invalid username or token.", http.StatusUnauthorized)
		return
	}
	bin, err := exec.LookPath("git")
	if err != nil {
		http.Error(w, "git not installed", http.StatusInternalServerError)
		return
	}
	h := &cgi.Handler{
		Path: bin, Args: []string{"http-backend"},
		Root:       "/" + r.PathValue("owner") + "/" + r.PathValue("git"),
		Env:        []string{"GIT_PROJECT_ROOT=" + x.gitDir, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + s.home},
		InheritEnv: []string{"PATH"},
	}
	h.ServeHTTP(w, r)
}
