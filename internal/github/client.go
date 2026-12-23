package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxBody       = 10 << 20         // response cap
	maxPages      = 100              // 10,000 items per list
	refreshBefore = 5 * time.Minute  // installation token refresh margin
	writeGap      = time.Second      // default spacing of writes per installation
	httpTimeout   = 30 * time.Second // used when Client.HTTP is nil
	perPage       = 100
)

var defaultHTTP = &http.Client{Timeout: httpTimeout}

// Client calls the GitHub REST API as an App. The zero value plus BaseURL and
// App is ready to use; a nil HTTP gets a 30 s timeout client. Do not copy.
type Client struct {
	BaseURL string       // https://api.github.com
	HTTP    *http.Client // 30 s timeout
	App     App
	// WriteGap spaces writes per installation; 0 means 1 s. Tests shorten it.
	WriteGap time.Duration

	mu     sync.Mutex
	tokens map[tokenKey]Token
	locks  map[int64]*instLock
}

// Token is an installation access token. Never persist or log Value.
type Token struct {
	Value   string
	Expires time.Time
}

type tokenKey struct {
	inst, repo int64
	perms      string
}

// instLock serializes every call made with one installation's tokens.
type instLock struct {
	sync.Mutex
	lastWrite time.Time
}

// Conversion is what GitHub returns when an App manifest is converted.
// ClientSecret, WebhookSecret and PEM are secrets: seal them, never log them.
type Conversion struct {
	ID                                                        int64
	Slug, ClientID, ClientSecret, WebhookSecret, PEM, HTMLURL string
}

// Repo is a repository keyed by its immutable id, plus the installation that
// grants access to it.
type Repo struct {
	ID                         int64
	Owner, Name, DefaultBranch string
	Installation               int64
}

// Installation is one installation of the App.
type Installation struct {
	ID        int64
	Account   string
	Suspended bool
}

// CheckRun is a check run. Conclusion is sent only with Status "completed".
type CheckRun struct {
	ID                                                            int64
	Name, HeadSHA, Status, Conclusion, Title, Summary, DetailsURL string
	Actions                                                       []CheckAction
}

// CheckAction is a check run button. GitHub limits: label 20 chars,
// description 40, identifier 20, at most 3 per run.
type CheckAction struct {
	Label       string `json:"label"`
	Description string `json:"description"`
	Identifier  string `json:"identifier"`
}

// Branch is a branch head.
type Branch struct{ Name, SHA string }

// Pull is a pull request. Fork is true when the head lives in another repo
// (or the head repo was deleted, HeadRepoID 0). HeadRepo is the head repo's
// owner/name; State is "open" or "closed". Title, HeadRef, HeadRepo and
// User are attacker controlled text.
type Pull struct {
	Number                 int
	HeadSHA, HeadRef       string
	HeadRepoID, BaseRepoID int64
	HeadRepo               string
	Fork                   bool
	User, Title, State     string
}

// Narrowest permissions per kind of call.
var (
	permContents = map[string]string{"contents": "read"}
	permMeta     = map[string]string{"metadata": "read"}
	permPullRead = map[string]string{"pull_requests": "read"}
	permComments = map[string]string{"pull_requests": "write"}
	permChecks   = map[string]string{"checks": "write"}
)

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTP
}

func (c *Client) instLock(inst int64) *instLock {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.locks == nil {
		c.locks = map[int64]*instLock{}
	}
	l := c.locks[inst]
	if l == nil {
		l = &instLock{}
		c.locks[inst] = l
	}
	return l
}

// InstallationToken returns a token narrowed to one repo and perms, cached in memory per
// (installation, repo, perms) and refreshed when under 5 minutes remain. Never persisted.
func (c *Client) InstallationToken(ctx context.Context, inst, repoID int64, perms map[string]string) (Token, error) {
	l := c.instLock(inst)
	l.Lock()
	defer l.Unlock()
	return c.token(ctx, inst, repoID, perms)
}

// token is InstallationToken for a caller already holding inst's lock.
func (c *Client) token(ctx context.Context, inst, repoID int64, perms map[string]string) (Token, error) {
	if inst <= 0 || repoID <= 0 || len(perms) == 0 {
		return Token{}, errors.New("github: an installation token needs an installation, one repo and explicit permissions")
	}
	var ps []string
	for _, k := range slices.Sorted(maps.Keys(perms)) {
		ps = append(ps, k+"="+perms[k])
	}
	key := tokenKey{inst, repoID, strings.Join(ps, ",")}
	c.mu.Lock()
	t, ok := c.tokens[key]
	c.mu.Unlock()
	if ok && time.Until(t.Expires) >= refreshBefore {
		return t, nil
	}
	t, err := c.mint(ctx, inst, scope{RepositoryIDs: []int64{repoID}, Permissions: perms})
	if err != nil {
		return Token{}, err
	}
	c.mu.Lock()
	if c.tokens == nil {
		c.tokens = map[tokenKey]Token{}
	}
	c.tokens[key] = t
	c.mu.Unlock()
	return t, nil
}

// scope narrows an installation token. Field order is the wire order.
type scope struct {
	RepositoryIDs []int64           `json:"repository_ids,omitempty"`
	Repositories  []string          `json:"repositories,omitempty"`
	Permissions   map[string]string `json:"permissions"`
}

// mint asks GitHub for an installation token narrowed by sc.
func (c *Client) mint(ctx context.Context, inst int64, sc scope) (Token, error) {
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := c.appCall(ctx, http.MethodPost, "/app/installations/"+strconv.FormatInt(inst, 10)+"/access_tokens", sc, &out); err != nil {
		return Token{}, err
	}
	if out.Token == "" || out.ExpiresAt.IsZero() {
		return Token{}, errors.New("github: installation token response without token or expiry")
	}
	return Token{Value: out.Token, Expires: out.ExpiresAt}, nil
}

// ConvertManifest exchanges a manifest code for the new App's credentials.
// The code is the credential; no auth header is sent.
func (c *Client) ConvertManifest(ctx context.Context, code string) (Conversion, error) {
	if code == "" {
		return Conversion{}, errors.New("github: empty manifest code")
	}
	var out struct {
		ID            int64  `json:"id"`
		Slug          string `json:"slug"`
		ClientID      string `json:"client_id"`
		ClientSecret  string `json:"client_secret"`
		WebhookSecret string `json:"webhook_secret"`
		PEM           string `json:"pem"`
		HTMLURL       string `json:"html_url"`
	}
	rep, err := c.sendAs(ctx, http.MethodPost, c.BaseURL+"/app-manifests/"+url.PathEscape(code)+"/conversions", "/app-manifests/[redacted]/conversions", "", nil, "", code, url.PathEscape(code))
	if err != nil {
		return Conversion{}, err
	}
	if err := decode(rep, &out); err != nil {
		return Conversion{}, err
	}
	return Conversion(out), nil
}

// RepoInstallation looks up the App's installation on owner/name and the
// repo's immutable id and default branch.
func (c *Client) RepoInstallation(ctx context.Context, owner, name string) (Repo, error) {
	base, err := repoPath(owner, name)
	if err != nil {
		return Repo{}, err
	}
	var inst struct {
		ID int64 `json:"id"`
	}
	if err := c.appCall(ctx, http.MethodGet, base+"/installation", nil, &inst); err != nil {
		return Repo{}, err
	}
	// The repo id is not known yet, so this one token is narrowed by name.
	l := c.instLock(inst.ID)
	l.Lock()
	defer l.Unlock()
	tok, err := c.mint(ctx, inst.ID, scope{Repositories: []string{name}, Permissions: permMeta})
	if err != nil {
		return Repo{}, err
	}
	var out struct {
		ID            int64  `json:"id"`
		Name          string `json:"name"`
		DefaultBranch string `json:"default_branch"`
		Owner         struct {
			Login string `json:"login"`
		} `json:"owner"`
	}
	rep, err := c.send(ctx, http.MethodGet, c.BaseURL+base, tok.Value, nil, "")
	if err != nil {
		return Repo{}, err
	}
	if err := decode(rep, &out); err != nil {
		return Repo{}, err
	}
	return Repo{ID: out.ID, Owner: out.Owner.Login, Name: out.Name, DefaultBranch: out.DefaultBranch, Installation: inst.ID}, nil
}

// RepoFullName returns the current owner/name of the repo with id r.ID, which
// a rename or transfer changes. It asks by id, through a token narrowed to
// that one repo, never by the stored name: someone may have taken that since.
func (c *Client) RepoFullName(ctx context.Context, r Repo) (string, error) {
	tok, err := c.InstallationToken(ctx, r.Installation, r.ID, permMeta)
	if err != nil {
		return "", err
	}
	rep, err := c.send(ctx, http.MethodGet, c.BaseURL+"/installation/repositories", tok.Value, nil, "")
	if err != nil {
		return "", err
	}
	var out struct {
		Repositories []struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repositories"`
	}
	if err := decode(rep, &out); err != nil {
		return "", err
	}
	for _, x := range out.Repositories {
		if x.ID != r.ID {
			continue
		}
		owner, name, _ := strings.Cut(x.FullName, "/")
		if _, err := repoPath(owner, name); err != nil {
			return "", err
		}
		return x.FullName, nil
	}
	return "", fmt.Errorf("github: repo %d is not in its installation", r.ID)
}

// Installations lists the App's installations.
func (c *Client) Installations(ctx context.Context) ([]Installation, error) {
	fetch := func(u, _ string) (reply, error) {
		jwt, err := c.App.JWT(time.Now())
		if err != nil {
			return reply{}, err
		}
		return c.send(ctx, http.MethodGet, u, jwt, nil, "")
	}
	pages, _, _, _, err := c.walk(fetch, "/app/installations?per_page=100", "")
	if err != nil {
		return nil, err
	}
	var out []Installation
	for _, p := range pages {
		var raw []struct {
			ID      int64 `json:"id"`
			Account struct {
				Login string `json:"login"`
			} `json:"account"`
			SuspendedAt *time.Time `json:"suspended_at"`
		}
		if err := json.Unmarshal(p, &raw); err != nil {
			return nil, errors.New("github: bad installations response")
		}
		for _, i := range raw {
			out = append(out, Installation{ID: i.ID, Account: i.Account.Login, Suspended: i.SuspendedAt != nil})
		}
	}
	return out, nil
}

type checkRunBody struct {
	Name       string        `json:"name,omitempty"`
	HeadSHA    string        `json:"head_sha,omitempty"`
	Status     string        `json:"status,omitempty"`
	Conclusion string        `json:"conclusion,omitempty"`
	DetailsURL string        `json:"details_url,omitempty"`
	Output     *checkOutput  `json:"output,omitempty"`
	Actions    []CheckAction `json:"actions,omitempty"`
}

type checkOutput struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
}

func checkBody(cr CheckRun) (checkRunBody, error) {
	if len(cr.Actions) > 3 {
		return checkRunBody{}, errors.New("github: at most 3 check run actions")
	}
	for _, a := range cr.Actions {
		if a.Label == "" || len(a.Label) > 20 || len(a.Description) > 40 || a.Identifier == "" || len(a.Identifier) > 20 {
			return checkRunBody{}, errors.New("github: check action label must be 1 to 20 chars, description at most 40, identifier 1 to 20")
		}
	}
	b := checkRunBody{Name: cr.Name, HeadSHA: cr.HeadSHA, Status: cr.Status, DetailsURL: cr.DetailsURL, Actions: cr.Actions}
	if cr.Status == "completed" {
		b.Conclusion = cr.Conclusion
	}
	if cr.Title != "" || cr.Summary != "" {
		b.Output = &checkOutput{cr.Title, cr.Summary}
	}
	return b, nil
}

// CreateCheckRun creates a check run on cr.HeadSHA and returns its id.
func (c *Client) CreateCheckRun(ctx context.Context, r Repo, cr CheckRun) (int64, error) {
	body, err := checkBody(cr)
	if err != nil {
		return 0, err
	}
	var out struct {
		ID int64 `json:"id"`
	}
	err = c.repoCall(ctx, r, permChecks, http.MethodPost, "/check-runs", body, &out)
	return out.ID, err
}

// UpdateCheckRun updates check run cr.ID. HeadSHA is ignored.
func (c *Client) UpdateCheckRun(ctx context.Context, r Repo, cr CheckRun) error {
	body, err := checkBody(cr)
	if err != nil {
		return err
	}
	body.HeadSHA = ""
	return c.repoCall(ctx, r, permChecks, http.MethodPatch, "/check-runs/"+strconv.FormatInt(cr.ID, 10), body, nil)
}

// CreateComment comments on PR pr and returns the comment id.
func (c *Client) CreateComment(ctx context.Context, r Repo, pr int, body string) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.repoCall(ctx, r, permComments, http.MethodPost, "/issues/"+strconv.Itoa(pr)+"/comments", map[string]string{"body": body}, &out)
	return out.ID, err
}

// UpdateComment replaces the body of comment id.
func (c *Client) UpdateComment(ctx context.Context, r Repo, id int64, body string) error {
	return c.repoCall(ctx, r, permComments, http.MethodPatch, "/issues/comments/"+strconv.FormatInt(id, 10), map[string]string{"body": body}, nil)
}

// Permission returns user's permission on r: admin, write, read or none
// (GitHub's coarse field: maintain reports as write, triage as read). An
// unknown user is "none".
func (c *Client) Permission(ctx context.Context, r Repo, user string) (string, error) {
	if err := segment(user); err != nil {
		return "", err
	}
	var out struct {
		Permission string `json:"permission"`
	}
	err := c.repoCall(ctx, r, permMeta, http.MethodGet, "/collaborators/"+url.PathEscape(user)+"/permission", nil, &out)
	var se *statusError
	if errors.As(err, &se) && se.status == http.StatusNotFound {
		return "none", nil
	}
	if err != nil {
		return "", err
	}
	if out.Permission == "" {
		return "none", nil
	}
	return out.Permission, nil
}

type pullJSON struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	User   struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		SHA  string `json:"sha"`
		Ref  string `json:"ref"`
		Repo *struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Repo struct {
			ID int64 `json:"id"`
		} `json:"repo"`
	} `json:"base"`
}

func (p pullJSON) pull() Pull {
	out := Pull{Number: p.Number, HeadSHA: p.Head.SHA, HeadRef: p.Head.Ref, BaseRepoID: p.Base.Repo.ID, User: p.User.Login, Title: p.Title, State: p.State}
	if p.Head.Repo != nil {
		out.HeadRepoID, out.HeadRepo = p.Head.Repo.ID, p.Head.Repo.FullName
	}
	out.Fork = out.HeadRepoID == 0 || out.HeadRepoID != out.BaseRepoID
	return out
}

// Pull fetches PR n.
func (c *Client) Pull(ctx context.Context, r Repo, n int) (Pull, error) {
	var out pullJSON
	if err := c.repoCall(ctx, r, permPullRead, http.MethodGet, "/pulls/"+strconv.Itoa(n), nil, &out); err != nil {
		return Pull{}, err
	}
	return out.pull(), nil
}

// Head is the commit a branch points at.
type Head struct {
	SHA string
	// Author is the name the commit gives itself: a claim, and any text.
	Author string
}

// BranchHead returns the commit branch name points at, with no SHA when the
// branch does not exist.
func (c *Client) BranchHead(ctx context.Context, r Repo, name string) (Head, error) {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		if err := segment(s); err != nil {
			return Head{}, err
		}
		segs[i] = url.PathEscape(s)
	}
	var out struct {
		Commit struct {
			SHA    string `json:"sha"`
			Commit struct {
				Author struct {
					Name string `json:"name"`
				} `json:"author"`
			} `json:"commit"`
		} `json:"commit"`
	}
	err := c.repoCall(ctx, r, permContents, http.MethodGet, "/branches/"+strings.Join(segs, "/"), nil, &out)
	var se *statusError
	if errors.As(err, &se) && se.status == http.StatusNotFound {
		return Head{}, nil
	}
	return Head{out.Commit.SHA, out.Commit.Commit.Author.Name}, err
}

// Branches lists every branch. With etag from a previous call it returns
// notModified when nothing changed. poll is X-Poll-Interval (0 if absent).
func (c *Client) Branches(ctx context.Context, r Repo, etag string) (bs []Branch, newETag string, notModified bool, poll time.Duration, err error) {
	pages, newETag, notModified, poll, err := c.repoList(ctx, r, permContents, "/branches?per_page=100", etag)
	if err != nil || notModified {
		return nil, newETag, notModified, poll, err
	}
	for _, p := range pages {
		var raw []struct {
			Name   string `json:"name"`
			Commit struct {
				SHA string `json:"sha"`
			} `json:"commit"`
		}
		if err := json.Unmarshal(p, &raw); err != nil {
			return nil, "", false, 0, errors.New("github: bad branches response")
		}
		for _, b := range raw {
			bs = append(bs, Branch{b.Name, b.Commit.SHA})
		}
	}
	return bs, newETag, false, poll, nil
}

// OpenPulls lists every open PR, with the same ETag contract as Branches.
func (c *Client) OpenPulls(ctx context.Context, r Repo, etag string) (ps []Pull, newETag string, notModified bool, poll time.Duration, err error) {
	pages, newETag, notModified, poll, err := c.repoList(ctx, r, permPullRead, "/pulls?state=open&per_page=100", etag)
	if err != nil || notModified {
		return nil, newETag, notModified, poll, err
	}
	for _, p := range pages {
		var raw []pullJSON
		if err := json.Unmarshal(p, &raw); err != nil {
			return nil, "", false, 0, errors.New("github: bad pulls response")
		}
		for _, pr := range raw {
			ps = append(ps, pr.pull())
		}
	}
	return ps, newETag, false, poll, nil
}

func (c *Client) repoList(ctx context.Context, r Repo, perms map[string]string, path, etag string) ([][]byte, string, bool, time.Duration, error) {
	base, err := repoPath(r.Owner, r.Name)
	if err != nil {
		return nil, "", false, 0, err
	}
	fetch := func(u, tag string) (reply, error) {
		l := c.instLock(r.Installation)
		l.Lock()
		defer l.Unlock()
		tok, err := c.token(ctx, r.Installation, r.ID, perms)
		if err != nil {
			return reply{}, err
		}
		return c.send(ctx, http.MethodGet, u, tok.Value, nil, tag)
	}
	return c.walk(fetch, base+path, etag)
}

// walk GETs a paginated list. etag is the space separated ETags of every page
// of the previous walk: each page is revalidated with its own ETag, so a change
// on any page is seen, and notModified means every page returned 304.
// ponytail: an item appended past a last page that was exactly full is missed
// until another page changes; probe page n+1 if that ever matters.
func (c *Client) walk(fetch func(u, etag string) (reply, error), path, etag string) (pages [][]byte, newETag string, notModified bool, poll time.Duration, err error) {
	first := c.BaseURL + path
	if old := strings.Fields(etag); len(old) > 0 && len(old) <= maxPages {
		all := true
		for i, tag := range old {
			rep, err := fetch(first+"&page="+strconv.Itoa(i+1), tag)
			if err != nil {
				return nil, "", false, 0, err
			}
			if i == 0 {
				poll = pollInterval(rep.header)
			}
			if rep.status != http.StatusNotModified {
				all = false
				break
			}
		}
		if all {
			return nil, etag, true, poll, nil
		}
	}
	var tags []string
	for u, n := first, 0; u != ""; n++ {
		if n == maxPages {
			return nil, "", false, 0, fmt.Errorf("github: %s: more than %d pages", path, maxPages)
		}
		rep, err := fetch(u, "")
		if err != nil {
			return nil, "", false, 0, err
		}
		if n == 0 {
			poll = pollInterval(rep.header)
		}
		pages = append(pages, rep.body)
		tags = append(tags, rep.header.Get("ETag"))
		if u, err = c.nextPage(rep.header); err != nil {
			return nil, "", false, 0, err
		}
	}
	if !slices.Contains(tags, "") && !slices.ContainsFunc(tags, func(s string) bool { return strings.ContainsAny(s, " \t\r\n") }) {
		newETag = strings.Join(tags, " ")
	}
	return pages, newETag, false, poll, nil
}

// nextPage returns the rel="next" URL from a Link header, refusing any URL
// outside BaseURL so a token is never sent elsewhere.
func (c *Client) nextPage(h http.Header) (string, error) {
	for _, part := range strings.Split(h.Get("Link"), ",") {
		u, rel, ok := strings.Cut(part, ";")
		if !ok || !strings.Contains(rel, `rel="next"`) {
			continue
		}
		u = strings.Trim(strings.TrimSpace(u), "<>")
		if !strings.HasPrefix(u, c.BaseURL+"/") {
			return "", errors.New("github: pagination link leaves the API base URL")
		}
		return u, nil
	}
	return "", nil
}

func pollInterval(h http.Header) time.Duration {
	n, err := strconv.Atoi(h.Get("X-Poll-Interval"))
	if err != nil || n < 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// repoCall makes one call on r with a token narrowed to r and perms, under r's
// installation lock. Writes are spaced writeGap apart per installation.
// ponytail: naive spacing for GitHub's secondary limits; a token bucket if real traffic hits them.
func (c *Client) repoCall(ctx context.Context, r Repo, perms map[string]string, method, path string, in, out any) error {
	base, err := repoPath(r.Owner, r.Name)
	if err != nil {
		return err
	}
	l := c.instLock(r.Installation)
	l.Lock()
	defer l.Unlock()
	tok, err := c.token(ctx, r.Installation, r.ID, perms)
	if err != nil {
		return err
	}
	if method != http.MethodGet {
		gap := c.WriteGap
		if gap <= 0 {
			gap = writeGap
		}
		if d := time.Until(l.lastWrite.Add(gap)); d > 0 {
			t := time.NewTimer(d)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			}
		}
		defer func() { l.lastWrite = time.Now() }()
	}
	rep, err := c.send(ctx, method, c.BaseURL+base+path, tok.Value, in, "")
	if err != nil {
		return err
	}
	return decode(rep, out)
}

// appCall makes one call authenticated with a fresh App JWT.
func (c *Client) appCall(ctx context.Context, method, path string, in, out any) error {
	jwt, err := c.App.JWT(time.Now())
	if err != nil {
		return err
	}
	rep, err := c.send(ctx, method, c.BaseURL+path, jwt, in, "")
	if err != nil {
		return err
	}
	return decode(rep, out)
}

type reply struct {
	status int
	header http.Header
	body   []byte
}

// statusError is a non 2xx answer. Its text never includes request headers.
type statusError struct {
	method, path string
	status       int
	msg          string
	limited      bool          // a 429, or a 403 carrying rate limit headers
	retry        time.Duration // Retry-After, or until X-RateLimit-Reset
}

func (e *statusError) Error() string {
	return fmt.Sprintf("github: %s %s: %d %s", e.method, e.path, e.status, e.msg)
}

// ErrNotFound matches (errors.Is) any 404 answer.
var ErrNotFound = errors.New("github: not found")

// ErrRateLimited matches (errors.Is) a rate limit answer: a 429, or a 403
// with Retry-After or X-RateLimit-Remaining: 0. A 403 without them (a
// missing permission) does not match.
var ErrRateLimited = errors.New("github: rate limited")

// ErrTemporary matches (errors.Is) a failure that may pass: no answer, or a
// 408 or 5xx one. A rate limit is ErrRateLimited instead.
var ErrTemporary = errors.New("temporary failure")

func (e *statusError) Is(target error) bool {
	switch target {
	case ErrTemporary:
		return e.status >= 500 || e.status == http.StatusRequestTimeout
	case ErrNotFound:
		return e.status == http.StatusNotFound
	case ErrRateLimited:
		return e.limited
	}
	return false
}

// RetryAfter is how long a rate limited err asks to wait (Retry-After, or
// until X-RateLimit-Reset); 0 when it does not say or err is no rate limit.
func RetryAfter(err error) time.Duration {
	var se *statusError
	if errors.As(err, &se) && se.limited {
		return se.retry
	}
	return 0
}

// rateLimit reads a non 2xx answer's rate limit headers.
func rateLimit(status int, h http.Header, now time.Time) (limited bool, retry time.Duration) {
	ra, raErr := strconv.Atoi(h.Get("Retry-After"))
	limited = status == http.StatusTooManyRequests ||
		(status == http.StatusForbidden && (h.Get("Retry-After") != "" || h.Get("X-RateLimit-Remaining") == "0"))
	if !limited {
		return false, 0
	}
	if raErr == nil && ra > 0 {
		return true, time.Duration(ra) * time.Second
	}
	if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && h.Get("X-RateLimit-Remaining") == "0" {
		return true, max(time.Unix(reset, 0).Sub(now), 0)
	}
	return true, 0
}

// send makes one request. auth (JWT or token) goes only in the Authorization
// header and is scrubbed from anything echoed back in an error. A 304 is a
// success only when etag was sent.
func (c *Client) send(ctx context.Context, method, u, auth string, in any, etag string) (reply, error) {
	path := strings.TrimPrefix(u, c.BaseURL)
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	return c.sendAs(ctx, method, u, path, auth, in, etag)
}

// sendAs is send with path as the only label for u in errors, for URLs that
// carry a credential (the manifest code). Each of scrub is also redacted
// from an echoed error message.
func (c *Client) sendAs(ctx context.Context, method, u, path, auth string, in any, etag string, scrub ...string) (reply, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return reply{}, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return reply{}, fmt.Errorf("github: %s %s: bad request", method, path)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "hanrel")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return reply{}, fmt.Errorf("github: %s %s: %w", method, path, ctx.Err())
		}
		return reply{}, fmt.Errorf("github: %s %s: request failed: %w", method, path, ErrTemporary)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return reply{}, fmt.Errorf("github: %s %s: reading response failed: %w", method, path, ErrTemporary)
	}
	if len(b) > maxBody {
		return reply{}, fmt.Errorf("github: %s %s: response over %d bytes", method, path, maxBody)
	}
	rep := reply{resp.StatusCode, resp.Header, b}
	if resp.StatusCode/100 == 2 || (etag != "" && resp.StatusCode == http.StatusNotModified) {
		return rep, nil
	}
	var e struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(b, &e)
	msg := e.Message
	for _, v := range append(scrub, auth) { // scrub before truncating, or a token crossing the cut leaves a fragment
		if v != "" {
			msg = strings.ReplaceAll(msg, v, "[redacted]")
		}
	}
	if len(msg) > 200 {
		msg = msg[:200]
	}
	limited, retry := rateLimit(resp.StatusCode, resp.Header, time.Now())
	return reply{}, &statusError{method, path, resp.StatusCode, msg, limited, retry}
}

func decode(rep reply, out any) error {
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(rep.body, out); err != nil {
		return errors.New("github: bad JSON response")
	}
	return nil
}

func repoPath(owner, name string) (string, error) {
	if err := segment(owner); err != nil {
		return "", err
	}
	if err := segment(name); err != nil {
		return "", err
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

// segment refuses values that would change the meaning of a URL path.
func segment(s string) error {
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\?#%") || len(s) > 100 {
		return fmt.Errorf("github: invalid name %q", s)
	}
	return nil
}
