package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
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
// one shot listener.
// ponytail: loopback only. If GitHub refuses http://127.0.0.1 (Task 17),
// try http://localhost (Probot's precedent) before anything public.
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
	if !loopbackRedirect(redirect) {
		writeErr(w, http.StatusBadRequest, "redirect: must be http://127.0.0.1:<port>/callback")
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
		"public":          false,
		"default_permissions": map[string]string{
			"metadata": "read", "contents": "read", "pull_requests": "write", "checks": "write",
		},
		"default_events":           []string{"push", "pull_request"},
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
	if s.GitHub == nil {
		writeErr(w, http.StatusServiceUnavailable, "GitHub is not configured on this server")
		return
	}
	app, _, _, err := s.st.GitHubApp(s.d.Key)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusConflict, "no GitHub App yet; the box owner runs hanrel github setup first")
		return
	}
	if err != nil {
		internal(w, "github app", err)
		return
	}
	// ponytail: a fresh client per link (one JWT, no token cache); linking is rare.
	gh := &github.Client{BaseURL: s.GitHub.BaseURL, HTTP: s.GitHub.HTTP, App: app}
	repo, err := gh.RepoInstallation(r.Context(), m[1], m[2])
	if err != nil {
		slog.Warn("api", "op", "repo installation", "repo", in.Repo, "err", err)
		writeErr(w, http.StatusBadRequest, "repo: the hanrel GitHub App is not installed on "+in.Repo+" (or GitHub failed); install it, then link again")
		return
	}
	if err := s.audit(r, tok, "projects:github", fmt.Sprintf("%s repo=%s/%s id=%d installation=%d", p.Name, repo.Owner, repo.Name, repo.ID, repo.Installation)); err != nil {
		internal(w, "audit", err)
		return
	}
	p, err = s.st.LinkRepo(tok.TeamID, p.ID, repo)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "project or installation not found")
	case err != nil && strings.Contains(err.Error(), "UNIQUE"):
		writeErr(w, http.StatusConflict, "repo: already linked to another project")
	case err != nil:
		internal(w, "link repo", err)
	default:
		writeJSON(w, http.StatusOK, p)
	}
}
