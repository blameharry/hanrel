package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

func (s *Server) serviceRoutes() {
	const base = "/api/projects/{name}/services"
	s.route("GET "+base, "projects:read", s.listServices)
	s.route("POST "+base, "projects:update", s.createService)
	s.route("GET "+base+"/{service}", "projects:read", s.getService)
	s.route("PATCH "+base+"/{service}", "projects:update", s.updateService)
	s.route("DELETE "+base+"/{service}", "projects:update", s.deleteService)
	s.route("POST "+base+"/{service}/deploys", "deploys:create", s.createDeploy)
	s.route("GET "+base+"/{service}/deploys", "deploys:read", s.listDeploys)
	s.route("POST "+base+"/{service}/runs", "deploys:create", s.createRun)
	s.route("GET "+base+"/{service}/runs", "deploys:read", s.listRuns)
	s.route("GET /api/runs/{id}", "deploys:read", s.getRun)
	s.route("GET /api/runs/{id}/logs", "logs:read", s.runLogs)
	s.route("PUT "+base+"/{service}/env/{key}", "env:write", s.setEnv)
}

// service resolves the {service} path value (a name or ID) inside the project
// {name} names, or that project's primary service on a route without
// {service}. It writes a 404 (or 500) and returns false otherwise.
func (s *Server) service(w http.ResponseWriter, r *http.Request, tok store.Token) (store.Project, store.Service, bool) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return store.Project{}, store.Service{}, false
	}
	var svc store.Service
	var err error
	if ref := r.PathValue("service"); ref != "" {
		svc, err = s.st.GetService(p.ID, ref)
	} else {
		svc, err = s.st.PrimaryService(p.ID)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "service not found")
		return store.Project{}, store.Service{}, false
	}
	if err != nil {
		internal(w, "get service", err)
		return store.Project{}, store.Service{}, false
	}
	return p, svc, true
}

// editable refuses a change to a service hanrel.yaml declares.
func editable(w http.ResponseWriter, svc store.Service) bool {
	if svc.ManagedBy != "" {
		writeErr(w, http.StatusConflict, "this service is declared in hanrel.yaml; change it there")
		return false
	}
	return true
}

// auditName names svc in audit targets: the project alone for its primary
// service, as before services existed.
func auditName(p store.Project, svc store.Service) string {
	if svc.Primary {
		return p.Name
	}
	return p.Name + "/" + svc.Name
}

func (s *Server) listServices(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	svcs, err := s.st.ListServices(p.ID)
	if err != nil {
		internal(w, "list services", err)
		return
	}
	writeJSON(w, http.StatusOK, svcs)
}

func (s *Server) getService(w http.ResponseWriter, r *http.Request, tok store.Token) {
	if _, svc, ok := s.service(w, r, tok); ok {
		writeJSON(w, http.StatusOK, svc)
	}
}

func (s *Server) createService(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	var in struct {
		Name   string              `json:"name"`
		Type   string              `json:"type"`
		Config store.ServiceConfig `json:"config"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	if err := validate.ServiceName(in.Name); err != nil {
		writeErr(w, http.StatusBadRequest, "name: "+err.Error())
		return
	}
	switch in.Type {
	case store.TypeWeb, store.TypePrivate, store.TypeWorker, store.TypeCron, store.TypeStatic:
	default:
		writeErr(w, http.StatusBadRequest, "type: must be web, private, worker, cron or static")
		return
	}
	if err := in.Config.Validate(in.Type); err != nil {
		writeErr(w, http.StatusBadRequest, "config: "+err.Error())
		return
	}
	if err := s.audit(r, tok, "services:create", p.Name+"/"+in.Name+" type="+in.Type); err != nil {
		internal(w, "audit", err)
		return
	}
	svc, err := s.st.CreateService(store.Service{ProjectID: p.ID, Name: in.Name, Type: in.Type, Config: in.Config})
	switch {
	case err == nil:
		writeJSON(w, http.StatusCreated, svc)
	case errors.Is(err, validate.ErrInvalid):
		writeErr(w, http.StatusBadRequest, "name: "+err.Error())
	case errors.Is(err, store.ErrExists):
		writeErr(w, http.StatusConflict, "name: the project already has a service with this name")
	case errors.Is(err, store.ErrHostTaken):
		writeErr(w, http.StatusConflict, "name: the host "+p.Name+"-"+in.Name+" is already taken")
	default:
		internal(w, "create service", err)
	}
}

// updateService changes the config fields the body names and keeps the rest.
// It applies at the service's next deploy.
func (s *Server) updateService(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, svc, ok := s.service(w, r, tok)
	if !ok || !editable(w, svc) {
		return
	}
	if !decode(w, r, &svc.Config, false) { // into the current config: absent fields stay
		return
	}
	if err := svc.Config.Validate(svc.Type); err != nil {
		writeErr(w, http.StatusBadRequest, "config: "+err.Error())
		return
	}
	if err := s.audit(r, tok, "services:update", auditName(p, svc)); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.SetServiceConfig(svc, svc.Config); err != nil {
		internal(w, "update service", err)
		return
	}
	got, err := s.st.GetService(p.ID, svc.ID)
	if err != nil {
		internal(w, "get service", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (s *Server) deleteService(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, svc, ok := s.service(w, r, tok)
	if !ok || !editable(w, svc) {
		return
	}
	if svc.Primary {
		writeErr(w, http.StatusConflict, store.ErrPrimary.Error())
		return
	}
	deleteDisk := r.URL.Query().Get("deleteDisk") == "true"
	target := auditName(p, svc)
	if deleteDisk {
		target += " deleteDisk=true"
	}
	if err := s.audit(r, tok, "services:delete", target); err != nil {
		internal(w, "audit", err)
		return
	}
	// A client that goes away must not leave the cleanup half done.
	err := s.d.DeleteService(context.WithoutCancel(r.Context()), svc, deleteDisk)
	if errors.Is(err, deploy.ErrHasDisk) {
		writeErr(w, http.StatusConflict, err.Error()+"; repeat with deleteDisk=true")
		return
	}
	if errors.Is(err, store.ErrNotFound) { // deleted by another request meanwhile
		writeErr(w, http.StatusNotFound, "service not found")
		return
	}
	if err != nil {
		slog.Error("api", "op", "delete service", "service", svc.ID, "err", err)
		writeErr(w, http.StatusInternalServerError, "the service no longer runs, but its deletion did not finish (see the hanrel serve log); its name and host stay taken until serve restarts and finishes it")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
