package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// deleteProject starts the deletion of a project, or tries one again that
// stopped. It goes on in the background, and once its backups are done also
// after a restart.
func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.projectByRef(w, tok, r.PathValue("name"))
	if !ok {
		return
	}
	if r.URL.Query().Get("confirm") != p.Name {
		writeErr(w, http.StatusBadRequest, "this deletes the project with its services, previews, databases and disks; repeat with confirm="+p.Name)
		return
	}
	if s.Data == nil {
		// Its databases could be neither backed up nor removed.
		writeErr(w, http.StatusServiceUnavailable, "databases are not available on this server, so no project can be deleted")
		return
	}
	skip, target := r.URL.Query().Get("skipFinalBackup") == "true", p.Name
	if skip {
		target += " skipFinalBackup=true"
	}
	if err := s.audit(r, tok, "projects:delete", target); err != nil {
		internal(w, "audit", err)
		return
	}
	s.delMu.Lock()
	err := s.st.BeginDeleteProject(actor(r, tok, store.RoleOwner), p.ID, skip)
	if err == nil {
		s.startDelete(p.ID)
	}
	s.delMu.Unlock()
	if err != nil {
		writeFailed(w, "delete project", err)
		return
	}
	if p, err = s.st.ProjectByID(p.ID); errors.Is(err, store.ErrNotFound) {
		w.WriteHeader(http.StatusAccepted) // that was quick
		return
	} else if err != nil {
		internal(w, "delete project", err)
		return
	}
	writeJSON(w, http.StatusAccepted, p)
}

// ResumeDeletes goes on with the removals a restart cut off. A deletion that
// was still taking its backups ends instead: nothing was deleted yet, and the
// database may be an old copy put back, from before that deletion was called
// off. Past that step none ever is. Call it once, after production was restored.
func (s *Server) ResumeDeletes() error {
	ps, err := s.st.DeletingProjects()
	if err != nil {
		return err
	}
	s.delMu.Lock()
	defer s.delMu.Unlock()
	var errs []error
	for _, p := range ps {
		if p.DeleteStage == store.DeleteRemoving {
			s.startDelete(p.ID)
			continue
		}
		errs = append(errs, s.st.StopDelete(p.ID, "hanrel restarted before anything was deleted; delete the project again"))
	}
	return errors.Join(errs...)
}

// startDelete runs the deletion of a project unless it is running. delMu is
// held, here and where a run ends, so a DELETE that comes as one stops always
// starts the next. Once Shutdown has begun nothing runs: the next start does.
func (s *Server) startDelete(id string) {
	if s.deletes[id] {
		return
	}
	if s.spawn(func() { s.runDelete(id) }) {
		if s.deletes == nil {
			s.deletes = map[string]bool{}
		}
		s.deletes[id] = true
	}
}

func (s *Server) runDelete(id string) {
	what, err := s.removeProject(s.ctx, id)
	s.delMu.Lock()
	defer s.delMu.Unlock()
	delete(s.deletes, id)
	if err == nil || s.ctx.Err() != nil { // shutting down: ResumeDeletes decides
		return
	}
	slog.Error("delete project", "project", id, "step", what, "err", err)
	text := "deletion stopped at " + what + ". Delete the project again to go on, or restart hanrel; the server's log says more"
	if what == "" {
		text = err.Error()
	}
	if err := s.st.StopDelete(id, text); err != nil {
		slog.Error("record why a deletion stopped", "project", id, "err", err)
	}
}

// removeProject does the whole deletion. Every step can be repeated, and the
// project's row goes last, so whatever cuts it off, the next run finishes it.
// what names the step that failed, "" while nothing is deleted yet.
func (s *Server) removeProject(ctx context.Context, id string) (what string, err error) {
	p, err := s.st.ProjectByID(id)
	if err != nil {
		return "", err
	}
	if p.DeleteStage == store.DeleteBackingUp && !p.SkipFinal {
		if err := s.Data.FinalBackups(ctx, id); err != nil {
			// It may have been asked for again meanwhile, without backups.
			if p, rerr := s.st.ProjectByID(id); ctx.Err() != nil || rerr != nil || !p.SkipFinal {
				return "", err
			}
		}
	}
	if err := s.st.StartRemoving(id); err != nil {
		return "", err
	}
	if s.ProjectGone != nil {
		s.ProjectGone(ctx, p) // while its previews are on record
	}
	hosts, err := s.d.Hosts(p) // before the rows that say so are gone
	if err != nil {
		return "reading its hosts", err
	}
	doms, err := s.st.ListDomains(id)
	if err != nil {
		return "reading its domains", err
	}
	for _, step := range []struct {
		what string
		do   func() error
	}{
		{"its services and previews", func() error { return s.d.RemoveApps(ctx, p) }},
		{"its databases", func() error { return s.Data.RemoveAll(ctx, id) }},
		{"its network and logs", func() error { return s.d.RemoveRest(ctx, p) }},
		{"its certificates", func() error { return s.eraseCerts(hosts, doms) }},
		{"its domains", func() error {
			var errs []error
			for _, d := range doms {
				if s.Domains == nil {
					break
				}
				if err := s.Domains.Remove(p, d.Host); !errors.Is(err, store.ErrNotFound) {
					errs = append(errs, err)
				}
			}
			return errors.Join(errs...)
		}},
		{"its build cache", func() error { return s.removeBuilders(ctx, p) }},
		{"its records", func() error { return s.st.DeleteProject(id) }},
	} {
		if err := step.do(); err != nil {
			return step.what, err
		}
	}
	if p.PrivateEgress && s.d.Egress != nil {
		if err := s.d.Egress(ctx); err != nil { // the next sync takes its network out of the policy
			slog.Warn("egress sync after a project was deleted", "project", p.Name, "err", err)
		}
	}
	if err := s.st.Audit(store.AuditEntry{TeamID: p.TeamID, Actor: "hanrel", Action: "projects:deleted", Target: p.Name, IP: "local"}); err != nil {
		slog.Error("audit a deleted project", "project", p.Name, "err", err)
	}
	slog.Info("project deleted", "project", p.Name, "id", p.ID)
	return "", nil
}

// eraseCerts deletes the certificates of a project's own hosts, and of the
// custom domains it verified: another project may hold one it only claimed.
func (s *Server) eraseCerts(hosts []string, doms []store.Domain) error {
	if s.EraseCert == nil {
		return nil
	}
	for _, d := range doms {
		if !d.VerifiedAt.IsZero() {
			hosts = append(hosts, d.Host)
		}
	}
	var errs []error
	for _, h := range hosts {
		errs = append(errs, s.EraseCert(h))
	}
	return errors.Join(errs...)
}

// removeBuilders removes the builder of a project's previews, and its team's
// with the team's last project.
// ponytail: until then layers of a deleted project stay in the team's shared
// build cache, and age out of it. BuildKit cannot prune by project; a builder
// per project would.
func (s *Server) removeBuilders(ctx context.Context, p store.Project) error {
	if s.DropBuilder == nil {
		return nil
	}
	if err := s.DropBuilder(ctx, build.Scope{Kind: build.ScopePreview, ID: p.ID}); err != nil {
		return err
	}
	ps, err := s.st.ListProjects(p.TeamID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(ps, func(x store.Project) bool { return x.ID != p.ID }) {
		return nil
	}
	return s.DropBuilder(ctx, build.Scope{Kind: build.ScopeTeam, ID: p.TeamID})
}

// deleteTeam deletes the caller's team, which must be empty.
func (s *Server) deleteTeam(w http.ResponseWriter, r *http.Request, tok store.Token) {
	if r.PathValue("id") != tok.TeamID {
		writeErr(w, http.StatusNotFound, "team not found")
		return
	}
	name, err := s.st.TeamName(tok.TeamID)
	if err != nil {
		internal(w, "team", err)
		return
	}
	if r.URL.Query().Get("confirm") != name {
		writeErr(w, http.StatusBadRequest, "this deletes the team; repeat with confirm="+name)
		return
	}
	if err := s.audit(r, tok, "teams:delete", name); err != nil {
		internal(w, "audit", err)
		return
	}
	switch err := s.st.DeleteTeam(actor(r, tok, store.RoleOwner)); {
	case errors.Is(err, store.ErrDefaultTeam), errors.Is(err, store.ErrTeamInUse):
		writeErr(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		writeFailed(w, "delete team", err)
		return
	}
	// Nobody can open the team's own log any more; the server's owners can
	// open theirs.
	if err := s.st.Audit(store.AuditEntry{TeamID: store.DefaultTeam, Actor: tok.ID, Action: "teams:deleted", Target: name + " " + tok.TeamID, IP: remoteIP(r)}); err != nil {
		slog.Error("audit a deleted team", "team", tok.TeamID, "err", err)
	}
	w.WriteHeader(http.StatusNoContent)
}

// checkBranch refuses a production branch the caller may not set, or that a
// linked repo does not have.
func (s *Server) checkBranch(w http.ResponseWriter, r *http.Request, tok store.Token, p store.Project, branch string) bool {
	if !slices.Contains(tok.Actions, "projects:branch") {
		writeErr(w, http.StatusForbidden, "branch: only an owner of the team can change the production branch")
		return false
	}
	if x, ok := sessionOf(r); ok && !freshSession(w, x) {
		return false
	}
	if err := validate.Ref(branch); err != nil {
		writeErr(w, http.StatusBadRequest, "branch: "+err.Error())
		return false
	}
	if p.GitHubRepoID == 0 || branch == p.Branch {
		return true // for a repo hanrel only clones, the next deploy tells
	}
	gh, ok := s.appClient(w)
	if !ok {
		return false
	}
	owner, name, _ := strings.Cut(p.GitHubRepo, "/")
	head, err := gh.BranchHead(r.Context(), github.Repo{ID: p.GitHubRepoID, Owner: owner, Name: name, Installation: p.InstallationID}, branch)
	if err != nil {
		slog.Error("api", "op", "branch head", "project", p.Name, "err", err)
		writeErr(w, http.StatusBadGateway, "branch: could not look it up on GitHub; try again")
		return false
	}
	if head.SHA == "" {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("branch: %s has no branch %s", p.GitHubRepo, branch))
		return false
	}
	return true
}

// closeBranchPreview takes down the preview of the branch that is production
// now. Its state is closed already, so nothing revives it, and what this does
// not finish the next start of hanrel does.
func (s *Server) closeBranchPreview(p store.Project) {
	pvs, err := s.st.ListPreviews(p.ID)
	if err != nil {
		slog.Error("close the preview of the production branch", "project", p.Name, "err", err)
		return
	}
	for _, pv := range pvs {
		if pv.Branch == p.Branch && !pv.Fork && pv.State == "closed" {
			s.spawn(func() {
				if err := s.d.TeardownPreview(s.ctx, pv.ID); err != nil {
					slog.Error("close the preview of the production branch", "project", p.Name, "err", err)
				}
			})
		}
	}
}
