package api

import (
	"errors"
	"io"
	"net/http"
	"os"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// run resolves the {id} path value of a cron run, then checks its project is
// in tok's team and scope: store.GetRun is not team scoped.
func (s *Server) run(w http.ResponseWriter, r *http.Request, tok store.Token) (store.Run, bool) {
	run, err := s.st.GetRun(r.PathValue("id"))
	var p store.Project
	if err == nil {
		p, err = s.st.ProjectByID(run.ProjectID)
	}
	if errors.Is(err, store.ErrNotFound) || (err == nil && (p.TeamID != tok.TeamID || (tok.ProjectID != "" && p.ID != tok.ProjectID))) {
		writeErr(w, http.StatusNotFound, "run not found")
		return store.Run{}, false
	}
	if err != nil {
		internal(w, "get run", err)
		return store.Run{}, false
	}
	return run, true
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request, tok store.Token) {
	if run, ok := s.run(w, r, tok); ok {
		writeJSON(w, http.StatusOK, run)
	}
}

// listRuns lists a cron service's newest runs in production, or with
// ?environment=preview in its previews, which may be all that have it.
func (s *Server) listRuns(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	environment, ok := environmentOf(w, r)
	if !ok {
		return
	}
	var runs []store.Run
	var err error
	if environment == store.EnvPreview {
		if !s.serviceAnywhere(w, p, r.PathValue("service")) {
			return
		}
		runs, err = s.st.ListPreviewRuns(p.ID, r.PathValue("service"), 50)
	} else {
		_, svc, ok := s.service(w, r, tok)
		if !ok {
			return
		}
		runs, err = s.st.ListRuns(svc.ID, environment, 50)
	}
	if err != nil {
		internal(w, "list runs", err)
		return
	}
	writeJSON(w, http.StatusOK, runs)
}

// createRun starts a cron service now, outside its schedule.
func (s *Server) createRun(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, svc, ok := s.service(w, r, tok)
	if !ok {
		return
	}
	run, err := s.d.PrepareRun(svc, "manual")
	if errors.Is(err, deploy.ErrNotCron) || errors.Is(err, deploy.ErrNotDeployed) || errors.Is(err, deploy.ErrAlreadyRunning) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		internal(w, "prepare run", err)
		return
	}
	if err := s.audit(r, tok, "runs:create", auditName(p, svc)+"/"+run.ID); err != nil {
		s.d.AbandonRun(run, "audit write failed")
		internal(w, "audit", err)
		return
	}
	if !s.spawn(func() { s.d.ExecuteRun(s.ctx, run) }) {
		s.d.AbandonRun(run, "server shutting down")
		writeErr(w, http.StatusServiceUnavailable, "server shutting down")
		return
	}
	writeJSON(w, http.StatusAccepted, run)
}

func (s *Server) runLogs(w http.ResponseWriter, r *http.Request, tok store.Token) {
	run, ok := s.run(w, r, tok)
	if !ok {
		return
	}
	f, err := os.Open(deploy.RunLogPath(s.d.DataDir, run.ID))
	if errors.Is(err, os.ErrNotExist) {
		writeErr(w, http.StatusNotFound, "no log")
		return
	}
	if err != nil {
		internal(w, "open run log", err)
		return
	}
	defer func() { _ = f.Close() }() // read only
	dep, err := s.st.GetDeploy(run.DeployID)
	if err != nil {
		internal(w, "get deploy", err)
		return
	}
	vals, err := s.d.SecretValues(dep) // redacted when written; again for values that became secret since
	if err != nil {
		internal(w, "secret values", err)
		return
	}
	ctx, stop := s.whileAuthorized(r, tok, "logs:read")
	defer stop()
	stream(ctx, w, func(out io.Writer) error {
		return tail(ctx, f, r.URL.Query().Get("follow") == "1", out, func() (bool, error) {
			x, err := s.st.GetRun(run.ID)
			return x.Status != store.RunRunning, err
		})
	}, vals, run.ID)
}
