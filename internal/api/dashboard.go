package api

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/cron"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// githubCreated is the dashboard page GitHub sends the browser back to after
// it created the box's App.
const githubCreated = "/settings/github"

func (s *Server) dashboardRoutes() {
	s.route("GET /api/box", "projects:read", s.box)
	s.route("GET /api/overview", "deploys:read", s.overview)
	s.route("GET /api/github/repos", "projects:create", s.listRepos)
	s.route("POST /api/import", "projects:create", s.importRepo)
}

// box describes the box for the dashboard: its domains and whether GitHub is
// connected. Only the box owner learns whether a DNS token is set.
func (s *Server) box(w http.ResponseWriter, _ *http.Request, tok store.Token) {
	out := map[string]any{
		"baseDomain": s.d.BaseDomain, "previewDomain": s.d.PreviewDomainName(), "boxOwner": boxOwner(tok),
		"githubPoll": s.GitHubPoll, "github": nil,
	}
	slug, err := s.st.GitHubSlug()
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		internal(w, "github app", err)
		return
	}
	if err == nil {
		out["github"] = map[string]string{"slug": slug, "installUrl": "https://github.com/apps/" + slug + "/installations/new"}
	}
	if boxOwner(tok) {
		_, err := s.st.Setting(s.d.Key, store.SettingDNS)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			internal(w, "dns setting", err)
			return
		}
		out["dns"] = err == nil
	}
	writeJSON(w, http.StatusOK, out)
}

// deployView is a deploy with where it is served and whether it can be
// rolled back to.
type deployView struct {
	store.Deploy
	URL         string `json:"url"`
	CanRollback bool   `json:"canRollback"`
	// Sleep is "asleep", "waking", "failed" (asleep, and the last wake did not
	// work) or "parked" (stopped to free memory); "" is awake.
	Sleep string `json:"sleep,omitempty"`
	// Served: a newer push replaced this preview deploy, and its URL still
	// serves it.
	Served bool `json:"served,omitempty"`
	// RuntimeLog: it did not come up, and its last output was kept.
	RuntimeLog bool `json:"runtimeLog,omitempty"`
	// Unhealthy: it is live and served, but did not pass its health check when
	// hanrel last asked, as after a restart.
	Unhealthy *deploy.Unwell `json:"unhealthy,omitempty"`
}

// appURL is where a host is reached: https on the usual port unless serve
// says otherwise.
func (s *Server) appURL(host string) string {
	if s.AppURL != nil {
		return s.AppURL(host)
	}
	return "https://" + host
}

// viewDeploy shows d, a deploy of p. svc is its service, or nil once that is
// deleted: then it has no address and nothing to roll back to. Only web and
// static services have an address.
func (s *Server) viewDeploy(p store.Project, svc *store.Service, d store.Deploy) deployView {
	v := deployView{Deploy: d}
	switch {
	case svc == nil:
	case !store.Public(svc.Type):
	case d.PreviewID != "":
		if l, err := deploy.DeployLabel(deploy.ServiceLabel(p, *svc), d.ID); err == nil {
			v.URL = s.appURL(deploy.PreviewHost(l, s.d.PreviewDomainName()))
		}
	case svc.Host != "":
		v.URL = s.appURL(svc.Host + "." + s.d.BaseDomain)
	}
	if svc != nil {
		v.CanRollback = d.Status == "superseded" && d.Image != ""
		v.RuntimeLog = keepsOutput(d) && deploy.HasRuntimeLog(s.d.DataDir, d.ID)
		if d.Status == "live" {
			v.Unhealthy = s.d.Unwell(d.ID)
		}
		v.Sleep, v.Served = s.d.Nap(p, *svc, d), s.d.Served(p, *svc, d)
	}
	return v
}

// keepsOutput reports whether the output of dep is what hanrel kept of a start
// that failed: it has no container, being failed, or live but down.
func keepsOutput(dep store.Deploy) bool {
	return dep.Status == "failed" || (dep.Status == "live" && dep.ContainerID == "")
}

// lacks answers 403 and returns true if tok lacks one of actions, for routes
// that need more than the one they are registered with.
func lacks(w http.ResponseWriter, tok store.Token, actions ...string) bool {
	for _, a := range actions {
		if !slices.Contains(tok.Actions, a) {
			writeErr(w, http.StatusForbidden, "token lacks "+a)
			return true
		}
	}
	return false
}

// overview lists the projects in tok's scope and their services, each with
// what serves now and its newest production deploy. It shows both, so it needs both actions.
func (s *Server) overview(w http.ResponseWriter, _ *http.Request, tok store.Token) {
	if lacks(w, tok, "projects:read") {
		return
	}
	ps, err := s.st.ListProjects(tok.TeamID)
	if err != nil {
		internal(w, "overview", err)
		return
	}
	type serviceView struct {
		store.Service
		URL    string      `json:"url"` // "" when it has no public host
		Live   *deployView `json:"live"`
		Latest *deployView `json:"latest"`
		// NextRun is when a cron service runs next, by the schedule that is live.
		NextRun *time.Time `json:"nextRun,omitempty"`
	}
	type entry struct {
		store.Project
		// The primary service's.
		URL      string        `json:"url"`
		Live     *deployView   `json:"live"`
		Latest   *deployView   `json:"latest"`
		Services []serviceView `json:"services"`
	}
	out := []entry{}
	for _, p := range ps {
		if tok.ProjectID != "" && p.ID != tok.ProjectID {
			continue
		}
		svcs, err := s.st.ListServices(p.ID)
		if err != nil {
			internal(w, "overview", err)
			return
		}
		e := entry{Project: p, Services: []serviceView{}}
		for _, svc := range svcs {
			v := serviceView{Service: svc}
			if svc.Host != "" {
				v.URL = s.appURL(svc.Host + "." + s.d.BaseDomain)
			}
			for slot, get := range map[**deployView]func(string) (store.Deploy, error){&v.Live: s.st.LiveDeploy, &v.Latest: s.st.LatestDeploy} {
				d, err := get(svc.ID)
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				if err != nil {
					internal(w, "overview", err)
					return
				}
				dv := s.viewDeploy(p, &svc, d)
				*slot = &dv
			}
			if svc.Type == store.TypeCron && v.Live != nil {
				if sched, err := cron.Parse(v.Live.Config.Schedule); err == nil {
					if at := sched.Next(time.Now()); !at.IsZero() {
						v.NextRun = &at
					}
				}
			}
			if svc.Primary {
				e.URL, e.Live, e.Latest = v.URL, v.Live, v.Latest
			}
			e.Services = append(e.Services, v)
		}
		out = append(out, e)
	}
	writeJSON(w, http.StatusOK, out)
}

// listRepos lists the GitHub repos tok's team can import: those of the
// installations bound to it and, for the box owner, of unbound ones.
func (s *Server) listRepos(w http.ResponseWriter, r *http.Request, tok store.Token) {
	if tok.ProjectID != "" {
		writeErr(w, http.StatusForbidden, "a project scoped token cannot create projects")
		return
	}
	gh, ok := s.appClient(w)
	if !ok {
		return
	}
	failed := func(err error) {
		slog.Error("api", "op", "list repos", "err", err)
		writeErr(w, http.StatusBadGateway, "could not list repositories on GitHub; try again")
	}
	insts, err := gh.Installations(r.Context())
	if err != nil {
		failed(err)
		return
	}
	ps, err := s.st.ListProjects(tok.TeamID)
	if err != nil {
		internal(w, "list projects", err)
		return
	}
	linked := map[int64]string{}
	for _, p := range ps {
		if p.GitHubRepoID != 0 {
			linked[p.GitHubRepoID] = p.Name
		}
	}
	type entry struct {
		Repo          string `json:"repo"`
		DefaultBranch string `json:"defaultBranch"`
		Private       bool   `json:"private"`
		Project       string `json:"project"` // the team's project already linked to it
	}
	out := []entry{}
	for _, i := range insts {
		team, err := s.st.InstallationTeam(i.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			internal(w, "installation team", err)
			return
		}
		if i.Suspended || (err == nil && team != tok.TeamID) || (err != nil && !boxOwner(tok)) {
			continue
		}
		repos, err := gh.InstallationRepos(r.Context(), i.ID)
		if err != nil {
			failed(err)
			return
		}
		for _, x := range repos {
			out = append(out, entry{x.Owner + "/" + x.Name, x.DefaultBranch, x.Private, linked[x.ID]})
		}
	}
	slices.SortFunc(out, func(a, b entry) int { return strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)) })
	writeJSON(w, http.StatusOK, out)
}

// importRepo is one click deploy: it creates a project for a GitHub repo,
// links it and starts its first production release, answering with one of its
// deploys. A refused import leaves no project behind.
func (s *Server) importRepo(w http.ResponseWriter, r *http.Request, tok store.Token) {
	if tok.ProjectID != "" {
		writeErr(w, http.StatusForbidden, "a project scoped token cannot create projects")
		return
	}
	if lacks(w, tok, "projects:update", "deploys:create") {
		return
	}
	var in struct {
		Repo   string `json:"repo"`
		Name   string `json:"name"`
		Branch string `json:"branch"`
		Port   int    `json:"port"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	m := ghRepo.FindStringSubmatch(in.Repo)
	if m == nil || m[2] == "." || m[2] == ".." {
		writeErr(w, http.StatusBadRequest, "repo: must be owner/name")
		return
	}
	if err := validate.ProjectName(in.Name); err != nil {
		writeErr(w, http.StatusBadRequest, "name: "+err.Error())
		return
	}
	if in.Port == 0 {
		in.Port = 3000
	}
	if in.Port < 1 || in.Port > 65535 {
		writeErr(w, http.StatusBadRequest, "port: must be 1 to 65535")
		return
	}
	repo, isOwner, ok := s.coveredRepo(w, r, tok, in.Repo)
	if !ok {
		return
	}
	if in.Branch == "" {
		in.Branch = repo.DefaultBranch
	}
	if err := validate.Ref(in.Branch); err != nil {
		writeErr(w, http.StatusBadRequest, "branch: "+err.Error())
		return
	}
	full := repo.Owner + "/" + repo.Name
	need := store.RoleMember
	if isOwner {
		need = store.RoleOwner
	}
	p, err := s.st.ImportProject(actor(r, tok, need), store.Project{Name: in.Name, RepoURL: "https://github.com/" + full, Branch: in.Branch, Port: in.Port}, repo, isOwner, remoteIP(r))
	switch {
	case errors.Is(err, store.ErrActor):
		accessChanged(w)
		return
	case errors.Is(err, store.ErrNotFound):
		repoNotCovered(w, full)
		return
	case errors.Is(err, store.ErrExists):
		writeErr(w, http.StatusConflict, "repo: already linked to another project")
		return
	case errors.Is(err, store.ErrHostTaken) || (err != nil && strings.Contains(err.Error(), "UNIQUE")):
		writeErr(w, http.StatusConflict, "name: already taken")
		return
	case err != nil:
		internal(w, "import project", err)
		return
	}
	// A release, not a deploy of the primary service: that would be the
	// placeholder, and once deployed it is not hanrel.yaml's to replace.
	deps, _, ok := s.release(w, r, tok, p, p.Branch)
	if !ok {
		return
	}
	if len(deps) == 0 {
		internal(w, "import project", errors.New("the release has no deploys"))
		return
	}
	show := 0 // the primary service's, where there is one
	if svc, err := s.st.PrimaryService(p.ID); err == nil {
		show = max(0, slices.IndexFunc(deps, func(d store.Deploy) bool { return d.ServiceID == svc.ID }))
	}
	writeJSON(w, http.StatusAccepted, deps[show])
}
