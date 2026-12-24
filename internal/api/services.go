package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/blameharry/hanrel/internal/blueprint"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

func (s *Server) serviceRoutes() {
	s.route("POST /api/projects/{name}/releases", "deploys:create", s.createRelease)
	s.route("GET /api/projects/{name}/blueprint", "projects:read", s.exportBlueprint)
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
	s.route("GET "+base+"/{service}/service-links", "env:read", s.listServiceLinks)
	s.route("PUT "+base+"/{service}/service-links/{key}", "env:write", s.setServiceLink)
	s.route("DELETE "+base+"/{service}/service-links/{key}", "env:write", s.deleteServiceLink)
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

// serviceAnywhere reports whether ref names a service of p, or one that only
// previews of p have. It writes a 404 (or 500) and returns false otherwise.
func (s *Server) serviceAnywhere(w http.ResponseWriter, p store.Project, ref string) bool {
	ok, err := s.st.ServiceAnywhere(p.ID, ref)
	if err != nil {
		internal(w, "get service", err)
	} else if !ok {
		writeErr(w, http.StatusNotFound, "service not found")
	}
	return ok && err == nil
}

// editable refuses a change to a service the production branch's hanrel.yaml
// declares.
func editable(w http.ResponseWriter, svc store.Service) bool {
	if svc.ManagedBy != "" {
		writeErr(w, http.StatusConflict, "this service is declared in hanrel.yaml; change it there")
		return false
	}
	return true
}

// createRelease applies hanrel.yaml at a ref and deploys every service of the
// project from it. Applying the file changes services, so it needs
// projects:update as well.
func (s *Server) createRelease(w http.ResponseWriter, r *http.Request, tok store.Token) {
	if lacks(w, tok, "projects:update") {
		return
	}
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	var in struct {
		Ref string `json:"ref"`
	}
	if !decode(w, r, &in, true) {
		return
	}
	if in.Ref == "" {
		in.Ref = p.Branch
	}
	if err := validate.Ref(in.Ref); err != nil {
		writeErr(w, http.StatusBadRequest, "ref: "+err.Error())
		return
	}
	deps, left, ok := s.release(w, r, tok, p, in.Ref)
	if !ok {
		return
	}
	// left: the file stopped declaring these; they run on and are editable now.
	writeJSON(w, http.StatusAccepted, map[string]any{"deploys": deps, "left": left})
}

// release applies hanrel.yaml of ref, if it has one, to p and starts the
// production deploys. It writes the error response and returns ok false on
// failure. Neither list is nil.
func (s *Server) release(w http.ResponseWriter, r *http.Request, tok store.Token, p store.Project, ref string) (deps []store.Deploy, left []string, ok bool) {
	if err := s.audit(r, tok, "releases:create", p.Name+" ref="+ref); err != nil {
		internal(w, "audit", err)
		return nil, nil, false
	}
	rel, err := s.d.PrepareRelease(deploy.WithBy(r.Context(), deploy.By{Actor: tok.ID, IP: remoteIP(r)}), p.ID, ref, "", nil)
	deps, left = rel.Deploys, rel.Left
	if err != nil {
		slog.Error("api", "op", "prepare release", "project", p.Name, "err", err)
	}
	for i := range deps { // whatever was prepared runs, even if a later one could not be
		if deps[i].Status != "failed" && !s.background(deps[i]) {
			deps[i].Status, deps[i].Error = "failed", "server shutting down"
			if err := s.st.UpdateDeploy(deps[i]); err != nil {
				slog.Warn("record deploy refused at shutdown", "deploy", deps[i].ID, "err", err)
			}
		}
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal error")
		return nil, nil, false
	}
	if deps == nil {
		deps = []store.Deploy{}
	}
	if left == nil {
		left = []string{}
	}
	return deps, left, true
}

// exportBlueprint answers the project's services as a hanrel.yaml, with env
// keys but never a value.
func (s *Server) exportBlueprint(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	svcs, err := s.st.ListServices(p.ID)
	if err != nil {
		internal(w, "list services", err)
		return
	}
	links, addresses, named := map[string][]store.Link{}, map[string][]store.ServiceLink{}, map[string]bool{}
	for _, svc := range svcs {
		var err1, err2 error
		links[svc.ID], err1 = s.st.ServiceLinks(svc.ID)
		addresses[svc.ID], err2 = s.st.ServiceAddresses(svc.ID)
		if err := errors.Join(err1, err2); err != nil {
			internal(w, "list links", err)
			return
		}
		for _, l := range addresses[svc.ID] {
			named[l.Service.ID] = true
		}
	}
	// The placeholder every project starts with is not part of what it runs,
	// unless there is nothing else to export, or a service takes its address.
	if len(svcs) > 1 && !named[svcs[0].ID] {
		if used, err := s.st.EverDeployed(svcs[0].ID); err != nil { // the primary comes first
			internal(w, "export blueprint", err)
			return
		} else if !used {
			svcs = svcs[1:]
		}
	}
	keys, err := s.st.EnvKeys(p.ID)
	if err != nil {
		internal(w, "env keys", err)
		return
	}
	dbs, err := s.st.ListDatabases(p.ID)
	if err != nil {
		internal(w, "list databases", err)
		return
	}
	dbs = slices.DeleteFunc(dbs, func(db store.Database) bool { return db.Status == store.DBDeleting })
	out, err := blueprint.Export(svcs, keys, dbs, links, addresses)
	if err != nil {
		internal(w, "export blueprint", err)
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(out) // client went away; nothing to do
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
	var patch json.RawMessage
	if !decode(w, r, &patch, false) {
		return
	}
	// Into the config it has when it is written: absent fields stay.
	change := func(c *store.ServiceConfig) error { return unmarshal(patch, c) }
	if err := change(&svc.Config); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := svc.Config.Validate(svc.Type); err != nil {
		writeErr(w, http.StatusBadRequest, "config: "+err.Error())
		return
	}
	if err := s.audit(r, tok, "services:update", auditName(p, svc)+changes(patch)); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.ChangeServiceConfig(actor(r, tok, store.RoleMember), svc, change); err != nil {
		writeFailed(w, "update service", err)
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
	if errors.Is(err, store.ErrReferenced) {
		writeErr(w, http.StatusConflict, err.Error())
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
