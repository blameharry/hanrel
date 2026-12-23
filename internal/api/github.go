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
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/ghsync"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// ghRepo is GitHub's owner/name form: owners are 1 to 39 letters, digits
// and hyphens; repo names 1 to 100 letters, digits, '.', '_' and '-'.
var ghRepo = regexp.MustCompile(`^([A-Za-z0-9-]{1,39})/([A-Za-z0-9._-]{1,100})$`)

// owner limits a settings:admin route to the box owner: an unscoped token of
// store.DefaultTeam. Anyone else gets the 404 of a route that is not theirs.
func owner(h handler) handler {
	return func(w http.ResponseWriter, r *http.Request, tok store.Token) {
		if tok.TeamID != store.DefaultTeam || tok.ProjectID != "" {
			writeErr(w, http.StatusNotFound, "not found")
			return
		}
		h(w, r, tok)
	}
}

// loopbackRedirect accepts only http://127.0.0.1:<port>/callback, the CLI's
// one shot listener. Real GitHub accepts it (Task 17 smoke test).
func loopbackRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "/callback" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || host != "127.0.0.1" {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == port
}

// githubManifest returns the App manifest the CLI posts to GitHub.
func (s *Server) githubManifest(w http.ResponseWriter, r *http.Request, _ store.Token) {
	redirect := r.URL.Query().Get("redirect")
	if own := s.origin(r); !loopbackRedirect(redirect) && (own == "" || redirect != own+githubCreated) {
		writeErr(w, http.StatusBadRequest, "redirect: must be http://127.0.0.1:<port>/callback or the dashboard's own page")
		return
	}
	name := "hanrel-" + s.d.BaseDomain
	if len(name) > 34 { // GitHub's App name limit
		name = name[:34]
	}
	api := "https://api." + s.d.BaseDomain
	writeJSON(w, http.StatusOK, map[string]any{
		"name":            name,
		"url":             api,
		"hook_attributes": map[string]any{"url": api + "/api/github/webhook", "active": !s.GitHubPoll},
		"redirect_url":    redirect,
		"setup_url":       api + "/new",                   // back to the repo picker after installing
		"callback_urls":   []string{api + githubCallback}, // users signing in with GitHub
		"public":          false,
		"default_permissions": map[string]string{
			"metadata": "read", "contents": "read", "pull_requests": "write", "checks": "write",
		},
		"default_events":           []string{"push", "pull_request", "check_run"},
		"request_oauth_on_install": false,
	})
}

// createGitHubApp converts a manifest code into the box's App and stores it
// sealed. The code is a credential (it redeems the App's key for about an
// hour): it never appears in a response, the audit log or a log line.
func (s *Server) createGitHubApp(w http.ResponseWriter, r *http.Request, tok store.Token) {
	var in struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	if !printable(in.Code, 256) {
		writeErr(w, http.StatusBadRequest, "code: required, at most 256 printable ASCII characters")
		return
	}
	if s.GitHub == nil {
		writeErr(w, http.StatusServiceUnavailable, "GitHub is not configured on this server")
		return
	}
	// ponytail: check then save is racy: two concurrent setups both redeem
	// a code and the loser's App exists on GitHub unstored (409 here; delete
	// it on GitHub). Owner only and rare; a setup lock if that ever matters.
	_, _, _, err := s.st.GitHubApp(s.d.Key)
	if err == nil {
		writeErr(w, http.StatusConflict, "a GitHub App already exists on this box")
		return
	}
	if !errors.Is(err, store.ErrNotFound) {
		internal(w, "github app", err)
		return
	}
	// The code is single use: a client that goes away must not burn it with
	// the App left unstored. The GitHub client's own timeout bounds this.
	conv, err := s.GitHub.ConvertManifest(context.WithoutCancel(r.Context()), in.Code)
	if err != nil {
		slog.Error("api", "op", "convert manifest", "err", err) // the client redacts the code from its errors
		writeErr(w, http.StatusBadGateway, "GitHub did not convert the manifest code (expired, used, or GitHub failed); run hanrel github setup again")
		return
	}
	if _, err := github.ParseKey([]byte(conv.PEM)); err != nil || conv.ID <= 0 || !ghSlug.MatchString(conv.Slug) {
		slog.Error("api", "op", "convert manifest", "err", "unusable App from GitHub", "keyErr", err)
		writeErr(w, http.StatusBadGateway, "GitHub returned an unusable App")
		return
	}
	if err := s.audit(r, tok, "github:app", fmt.Sprintf("%s app_id=%d", conv.Slug, conv.ID)); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.SaveGitHubApp(s.d.Key, conv); errors.Is(err, store.ErrExists) {
		writeErr(w, http.StatusConflict, "a GitHub App already exists on this box")
		return
	} else if err != nil {
		internal(w, "save github app", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"appId": conv.ID, "slug": conv.Slug, "installUrl": "https://github.com/apps/" + conv.Slug + "/installations/new",
	})
}

var ghSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)

func printable(s string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// DNSSetting checks a DNS provider and its token and returns the value of
// store.SettingDNS. Its errors never hold the token.
func DNSSetting(provider, token string) ([]byte, error) {
	if provider != "cloudflare" {
		return nil, errors.New("provider: must be cloudflare")
	}
	// At least 20: the log redactor skips very short values (Cloudflare
	// tokens are 40).
	if len(token) < 20 || !printable(token, 256) {
		return nil, errors.New("token: 20 to 256 printable ASCII characters")
	}
	return json.Marshal(map[string]string{"provider": provider, "token": token})
}

// setDNS stores the DNS provider token for wildcard certificates, sealed.
// The token never appears in a response, the audit log or a log line.
// ponytail: applies on the next serve start; hot reload of the certmagic
// config if operators need it.
func (s *Server) setDNS(w http.ResponseWriter, r *http.Request, tok store.Token) {
	var in struct {
		Provider string `json:"provider"`
		Token    string `json:"token"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	b, err := DNSSetting(in.Provider, in.Token)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.audit(r, tok, "settings:dns", in.Provider); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.SetSetting(s.d.Key, store.SettingDNS, b); err != nil {
		internal(w, "save dns setting", err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"message": "restart hanrel serve to apply"})
}

// linkGitHub links a project to its GitHub repo by the repo's immutable id.
// The installation is bound to the first team that links one of its repos.
func (s *Server) linkGitHub(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	var in struct {
		Repo string `json:"repo"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	m := ghRepo.FindStringSubmatch(in.Repo)
	if m == nil || m[2] == "." || m[2] == ".." {
		writeErr(w, http.StatusBadRequest, "repo: must be owner/name")
		return
	}
	// GitHub names are case insensitive.
	want := "https://github.com/" + in.Repo
	if !strings.EqualFold(p.RepoURL, want) && !strings.EqualFold(p.RepoURL, want+".git") {
		writeErr(w, http.StatusBadRequest, "repo: the project's repoUrl is "+p.RepoURL+", not "+want)
		return
	}
	repo, isOwner, ok := s.coveredRepo(w, r, tok, in.Repo)
	if !ok {
		return
	}
	if p, ok = s.linkRepo(w, r, tok, p, repo, isOwner); ok {
		writeJSON(w, http.StatusOK, p)
	}
}

// boxOwner reports whether tok may act for the box: an unscoped default team
// caller with settings:admin.
func boxOwner(tok store.Token) bool {
	return tok.TeamID == store.DefaultTeam && tok.ProjectID == "" && slices.Contains(tok.Actions, "settings:admin")
}

func repoNotCovered(w http.ResponseWriter, repo string) {
	writeErr(w, http.StatusNotFound, "repo: the hanrel GitHub App is not installed on "+repo+" for this team; install it, then ask the box owner to run hanrel github assign")
}

// coveredRepo looks up owner/name (a valid ghRepo) on GitHub and checks that
// tok's team may link it.
func (s *Server) coveredRepo(w http.ResponseWriter, r *http.Request, tok store.Token, name string) (repo github.Repo, isOwner, ok bool) {
	m := ghRepo.FindStringSubmatch(name)
	gh, ok := s.appClient(w)
	if !ok {
		return repo, false, false
	}
	// Not installed, installed but unbound (for a non owner), and bound to
	// another team all get this one answer, so no team can probe which
	// repos the App covers.
	repo, err := gh.RepoInstallation(r.Context(), m[1], m[2])
	if errors.Is(err, github.ErrNotFound) {
		repoNotCovered(w, name)
		return repo, false, false
	}
	if err != nil {
		slog.Error("api", "op", "repo installation", "repo", name, "err", err)
		writeErr(w, http.StatusBadGateway, "could not look up the repo's installation on GitHub; try again")
		return repo, false, false
	}
	// Installations are bound to teams by the box owner (assignInstallation).
	// The owner's own link binds an unbound installation to the default team.
	isOwner = boxOwner(tok)
	team, err := s.st.InstallationTeam(repo.Installation)
	switch {
	case errors.Is(err, store.ErrNotFound) && isOwner:
	case errors.Is(err, store.ErrNotFound) || (err == nil && team != tok.TeamID):
		repoNotCovered(w, name)
		return repo, false, false
	case err != nil:
		internal(w, "installation team", err)
		return repo, false, false
	}
	need := store.RoleMember
	if isOwner {
		need = store.RoleOwner
	}
	return repo, isOwner, s.stillAllowed(w, r, tok, need)
}

// linkRepo links p to a repo coveredRepo returned, and audits it.
func (s *Server) linkRepo(w http.ResponseWriter, r *http.Request, tok store.Token, p store.Project, repo github.Repo, isOwner bool) (store.Project, bool) {
	p, err := s.st.LinkRepo(tok.TeamID, p.ID, repo, isOwner)
	switch {
	case errors.Is(err, store.ErrNotFound):
		repoNotCovered(w, repo.Owner+"/"+repo.Name)
		return p, false
	case errors.Is(err, store.ErrExists) || (err != nil && strings.Contains(err.Error(), "UNIQUE")): // UNIQUE: a concurrent link won
		writeErr(w, http.StatusConflict, "repo: already linked to another project")
		return p, false
	case err != nil:
		internal(w, "link repo", err)
		return p, false
	}
	if err := s.audit(r, tok, "projects:github", fmt.Sprintf("%s repo=%s/%s id=%d installation=%d", p.Name, repo.Owner, repo.Name, repo.ID, repo.Installation)); err != nil {
		internal(w, "audit", err)
		return p, false
	}
	return p, true
}

// appClient returns a client for the stored App. It writes 503 (no GitHub
// configured), 409 (no App yet) or 500 and returns false otherwise.
// ponytail: a fresh client per call (one JWT, no token cache); these routes are rare.
func (s *Server) appClient(w http.ResponseWriter) (*github.Client, bool) {
	if s.GitHub == nil {
		writeErr(w, http.StatusServiceUnavailable, "GitHub is not configured on this server")
		return nil, false
	}
	app, _, _, err := s.st.GitHubApp(s.d.Key)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusConflict, "no GitHub App yet; the box owner runs hanrel github setup first")
		return nil, false
	}
	if err != nil {
		internal(w, "github app", err)
		return nil, false
	}
	return &github.Client{BaseURL: s.GitHub.BaseURL, HTTP: s.GitHub.HTTP, App: app}, true
}

// assignInstallation binds an installation of the App to a team (box owner
// only), replacing any earlier binding, unlinking the previous team's projects
// from its repos and tearing down their previews.
func (s *Server) assignInstallation(w http.ResponseWriter, r *http.Request, tok store.Token) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "id: must be a positive installation id")
		return
	}
	var in struct {
		Team string `json:"team"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	if !printable(in.Team, 64) {
		writeErr(w, http.StatusBadRequest, "team: required, a team id")
		return
	}
	if s.Assign == nil {
		writeErr(w, http.StatusServiceUnavailable, "GitHub is not enabled on this server")
		return
	}
	gh, ok := s.appClient(w)
	if !ok {
		return
	}
	insts, err := gh.Installations(r.Context())
	if err != nil {
		slog.Error("api", "op", "list installations", "err", err)
		writeErr(w, http.StatusBadGateway, "could not list the App's installations on GitHub")
		return
	}
	if !s.stillAllowed(w, r, tok, store.RoleOwner) {
		return
	}
	i := slices.IndexFunc(insts, func(x github.Installation) bool { return x.ID == id })
	if i < 0 {
		writeErr(w, http.StatusNotFound, "installation not found: install the App first (see hanrel github setup's install URL)")
		return
	}
	// A client that goes away must not leave the teardown half done.
	prev, unlinked, err := s.Assign(context.WithoutCancel(r.Context()), id, in.Team, insts[i].Account)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusBadRequest, "team: not found")
		return
	}
	if err != nil {
		internal(w, "assign installation", err)
		return
	}
	if err := s.audit(r, tok, "github:assign", fmt.Sprintf("installation=%d account=%s team=%s previous=%s", id, insts[i].Account, in.Team, prev)); err != nil {
		internal(w, "audit", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"installation": id, "account": insts[i].Account, "team": in.Team, "previousTeam": prev, "unlinkedProjects": unlinked,
	})
}

const webhookPath = "/api/github/webhook"

var deliveryID = regexp.MustCompile(`^[0-9a-f-]{36}$`)

// webhookReadTimeout bounds the body read, so slow senders cannot pin 5 MiB
// buffers.
const webhookReadTimeout = 30 * time.Second

// Nobody is authenticated until the whole body is read, so the memory senders
// can pin is bounded: 8 bodies over 64 KiB at once, box wide. Smaller ones
// (almost every real delivery) need no slot, so stalled large ones cannot
// shut them out.
const smallHook = 64 << 10

var (
	hookSlotFor  = 5 * time.Second // wait for a slot; GitHub gives up after 10 s
	largeHooks   = make(chan struct{}, 8)
	errHooksBusy = errors.New("too many large webhook bodies")
)

// readHook reads all of body. The caller calls release, never nil, when done
// with it.
func readHook(ctx context.Context, body io.Reader) (b []byte, release func(), err error) {
	release = func() {}
	b, err = io.ReadAll(io.LimitReader(body, smallHook))
	if err != nil || len(b) < smallHook {
		return b, release, err
	}
	t := time.NewTimer(hookSlotFor)
	defer t.Stop()
	select {
	case largeHooks <- struct{}{}:
		release = func() { <-largeHooks }
	case <-t.C:
		return nil, release, errHooksBusy
	case <-ctx.Done():
		return nil, release, ctx.Err()
	}
	rest, err := io.ReadAll(body)
	return append(b, rest...), release, err
}

// webhook receives GitHub's deliveries. It authenticates by HMAC over the raw
// body before parsing anything, drops duplicate delivery ids, applies
// installation state (suspension, a repo's current installation) and queues
// the event. Bad signatures count against the per-IP auth limiter, which
// only ever refuses further bad signatures: GitHub sends every customer's
// webhooks from a shared IP pool, so a validly signed delivery is never
// limited.
func (s *Server) webhook(w http.ResponseWriter, r *http.Request) {
	ip := remoteIP(r)
	if r.ContentLength > github.MaxWebhookBody {
		writeErr(w, http.StatusRequestEntityTooLarge, "webhook body over 5 MiB")
		return
	}
	if s.Enqueue == nil {
		writeErr(w, http.StatusServiceUnavailable, "webhooks are not enabled on this server")
		return
	}
	appID, secret, err := s.st.GitHubWebhook(s.d.Key)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusServiceUnavailable, "no GitHub App on this server")
		return
	}
	if err != nil {
		internal(w, "github app", err)
		return
	}
	// httptest's recorder cannot set deadlines; a real connection can.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(webhookReadTimeout))
	body, release, err := readHook(r.Context(), http.MaxBytesReader(w, r.Body, github.MaxWebhookBody))
	defer release()
	if errors.Is(err, errHooksBusy) {
		writeErr(w, http.StatusServiceUnavailable, "too many large webhook bodies at once; redeliver later")
		return
	}
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		writeErr(w, http.StatusRequestEntityTooLarge, "webhook body over 5 MiB")
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "could not read the body")
		return
	}
	if github.VerifySignature(secret, body, r.Header.Get("X-Hub-Signature-256")) != nil {
		if s.limits.blocked(ip) {
			writeErr(w, http.StatusTooManyRequests, "too many failed auth attempts; retry later")
			return
		}
		s.limits.fail(ip)
		writeErr(w, http.StatusUnauthorized, "webhook signature missing or invalid")
		return
	}
	// Real GitHub sends Target-Type "integration" and Target-ID the App id
	// (Task 17 smoke test, internal/github/testdata/real/headers_push.json).
	if r.Header.Get("X-GitHub-Hook-Installation-Target-Type") != "integration" ||
		r.Header.Get("X-GitHub-Hook-Installation-Target-ID") != strconv.FormatInt(appID, 10) {
		writeErr(w, http.StatusUnauthorized, "webhook is not for this App")
		return
	}
	delivery := r.Header.Get("X-GitHub-Delivery")
	if !deliveryID.MatchString(delivery) {
		writeErr(w, http.StatusBadRequest, "X-GitHub-Delivery: must be a delivery GUID")
		return
	}
	ev, ok, err := github.ParseEvent(r.Header.Get("X-GitHub-Event"), body)
	if err == nil && ev.RepoScoped() && !ghRepo.MatchString(ev.Repo) {
		err = errors.New("repository full_name is not owner/name")
	}
	if err != nil {
		slog.Warn("api", "op", "webhook", "delivery", delivery, "err", err)
		writeErr(w, http.StatusBadRequest, "malformed event")
		return
	}
	fresh, err := s.st.RecordDelivery(delivery)
	if err != nil {
		internal(w, "record delivery", err)
		return
	}
	// ponytail: two concurrent copies of one delivery race: one answers 200
	// duplicate while the other may fail to enqueue and forget the id, so
	// the event is dropped until reconcile (Task 13) picks the state up.
	if !fresh {
		writeJSON(w, http.StatusOK, map[string]string{"status": "duplicate"})
		return
	}
	if !ok {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "ignored"})
		return
	}
	ev.Delivery = delivery
	queue, err := s.applyInstallation(ev)
	if err != nil {
		_ = s.st.ForgetDelivery(delivery) // let a redelivery retry
		internal(w, "webhook installation", err)
		return
	}
	if !queue {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "not acted on"})
		return
	}
	if !s.Enqueue(ev) {
		if err := s.st.ForgetDelivery(delivery); err != nil {
			slog.Error("api", "op", "forget delivery", "err", err)
		}
		writeErr(w, http.StatusServiceUnavailable, "event queue full; redeliver later")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "queued"})
}

// applyInstallation records an installation's suspension and refreshes the
// linked repo's installation from repo events. It reports false for a repo
// event that must be dropped: the repo is unlinked, or the installation is
// unbound, bound to another team than the linked project's, or suspended. So
// no queued repo event carries a foreign installation id. Both writes are
// idempotent.
func (s *Server) applyInstallation(ev github.Event) (queue bool, err error) {
	switch {
	case ev.Kind == github.EventInstallSuspended || ev.Kind == github.EventInstallUnsuspended:
		err := s.st.SetInstallationSuspended(ev.InstallationID, ev.Kind == github.EventInstallSuspended)
		if errors.Is(err, store.ErrNotFound) { // an installation no team uses yet
			err = nil
		}
		return true, err
	case ev.RepoScoped():
		return s.st.RefreshRepoInstallation(ev.RepoID, ev.InstallationID, ev.Repo)
	}
	return true, nil
}

// previewView is what the API shows of a preview: no env, no approval or
// GitHub bookkeeping.
type previewView struct {
	ID         string    `json:"id"`
	Branch     string    `json:"branch"`
	Label      string    `json:"label"`
	Host       string    `json:"host"`
	URL        string    `json:"url"`
	State      string    `json:"state"`
	PR         int       `json:"pr"`      // a fork preview's PR; 0 for a branch preview
	OpenPRs    []int     `json:"openPrs"` // same repo PRs the branch preview serves
	Fork       bool      `json:"fork"`
	HeadSHA    string    `json:"headSha"`
	Approved   bool      `json:"approved"` // a fork's current head was approved to build
	LastPushAt time.Time `json:"lastPushAt"`
	Sleep      string    `json:"sleep,omitempty"` // as in deployView, of the main service
}

// listPreviews lists a project's previews, newest push first.
func (s *Server) listPreviews(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	pvs, err := s.st.ListPreviews(p.ID)
	if err != nil {
		internal(w, "list previews", err)
		return
	}
	out := []previewView{}
	for _, v := range pvs {
		prs, err := s.st.PreviewPRs(v.ID)
		if err != nil {
			internal(w, "preview prs", err)
			return
		}
		open := []int{}
		for _, x := range prs {
			if x.Open {
				open = append(open, x.PR)
			}
		}
		host := deploy.PreviewHost(v.Label, s.d.PreviewDomainName())
		out = append(out, previewView{v.ID, v.Branch, v.Label, host, s.appURL(host), v.State, v.PR, open, v.Fork, v.HeadSHA, v.HeadSHA != "" && v.ApprovedSHA == v.HeadSHA, v.LastPushAt, s.d.Router.Nap(host)})
	}
	writeJSON(w, http.StatusOK, out)
}

var hexSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// prParam resolves {name} and a canonical positive {pr} of a linked
// project, writing 404, 400 or 409 otherwise.
func (s *Server) prParam(w http.ResponseWriter, r *http.Request, tok store.Token) (store.Project, int, bool) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return p, 0, false
	}
	raw := r.PathValue("pr")
	pr, err := strconv.Atoi(raw)
	if err != nil || pr <= 0 || strconv.Itoa(pr) != raw {
		writeErr(w, http.StatusBadRequest, "pr: must be a positive pull request number")
		return p, 0, false
	}
	if p.GitHubRepoID == 0 {
		writeErr(w, http.StatusConflict, "project is not linked to a GitHub repo")
		return p, 0, false
	}
	return p, pr, true
}

// forkPull shows a fork PR as GitHub reports it now (head commit, head repo
// and branch, author, title, state), so a maintainer can name the exact
// commit they approve.
func (s *Server) forkPull(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, pr, ok := s.prParam(w, r, tok)
	if !ok {
		return
	}
	if s.ForkPull == nil {
		writeErr(w, http.StatusServiceUnavailable, "GitHub previews are not enabled on this server")
		return
	}
	pull, err := s.ForkPull(r.Context(), p, pr)
	if errors.Is(err, ghsync.ErrNotFork) {
		writeErr(w, http.StatusNotFound, "pull request not found or not from a fork")
		return
	}
	if err != nil {
		slog.Error("api", "op", "fork pull", "project", p.Name, "pr", pr, "err", err)
		writeErr(w, http.StatusBadGateway, "could not read the pull request from GitHub")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pr": pr, "sha": pull.HeadSHA, "headRepo": pull.HeadRepo, "branch": pull.HeadRef, "user": pull.User, "title": pull.Title, "state": pull.State,
	})
}

// approvePreview approves exactly the commit sha of a fork PR for a preview
// build. sha is required: approval names the commit a human reviewed, never
// "whatever the head is now". The controller audits the approval or refusal
// as token:<id>, with the caller's IP.
func (s *Server) approvePreview(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, pr, ok := s.prParam(w, r, tok)
	if !ok {
		return
	}
	var in struct {
		SHA string `json:"sha"`
	}
	if !decode(w, r, &in, true) {
		return
	}
	if !hexSHA.MatchString(in.SHA) {
		writeErr(w, http.StatusBadRequest, "sha: required, the full 40 hex commit you reviewed (GET /api/projects/{name}/previews/{pr} shows the current head)")
		return
	}
	if s.Approve == nil {
		writeErr(w, http.StatusServiceUnavailable, "GitHub previews are not enabled on this server")
		return
	}
	by := "token:" + tok.ID
	if _, ok := sessionOf(r); ok {
		by = "user:" + tok.UserID
	}
	sha, err := s.Approve(ghsync.WithIP(r.Context(), remoteIP(r)), p, pr, in.SHA, by)
	switch {
	case errors.Is(err, ghsync.ErrNotHead):
		writeErr(w, http.StatusConflict, "sha: not the pull request's current head commit; a newer push needs its own review and approval")
	case errors.Is(err, ghsync.ErrClosed):
		writeErr(w, http.StatusConflict, "the pull request is closed; closed pull requests are not built")
	case errors.Is(err, ghsync.ErrUnlinked):
		writeErr(w, http.StatusConflict, "project is not linked to a GitHub repo, or its installation is suspended")
	case errors.Is(err, ghsync.ErrNotFork):
		writeErr(w, http.StatusNotFound, "pull request not found or not from a fork (same repo branches build on push)")
	case errors.Is(err, validate.ErrInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	case err != nil:
		slog.Error("api", "op", "approve preview", "project", p.Name, "pr", pr, "err", err)
		writeErr(w, http.StatusBadGateway, "approval failed (GitHub or the store); see the server log")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"pr": pr, "sha": sha, "approvedBy": by})
	}
}
