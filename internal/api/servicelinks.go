package api

import (
	"cmp"
	"errors"
	"net/http"

	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// listServiceLinks lists the env vars a service gets from the address of
// another. Env is what they are, so the env actions cover them.
func (s *Server) listServiceLinks(w http.ResponseWriter, r *http.Request, tok store.Token) {
	_, svc, ok := s.service(w, r, tok)
	if !ok {
		return
	}
	links, err := s.st.ServiceAddresses(svc.ID)
	if err != nil {
		internal(w, "list service links", err)
		return
	}
	type view struct {
		Key      string `json:"key"`
		Property string `json:"property"`
		Service  string `json:"service"` // its name
		Managed  bool   `json:"managed"`
	}
	out := []view{}
	for _, l := range links {
		out = append(out, view{l.Key, l.Property, l.Service.Name, l.Managed})
	}
	writeJSON(w, http.StatusOK, out)
}

// setServiceLink applies at the service's next deploy, like an env var.
func (s *Server) setServiceLink(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, svc, ok := s.service(w, r, tok)
	if !ok {
		return
	}
	var in struct {
		Service  string `json:"service"`
		Property string `json:"property"` // "" is url
	}
	if !decode(w, r, &in, false) {
		return
	}
	in.Property = cmp.Or(in.Property, "url")
	key := r.PathValue("key")
	if err := validate.EnvKey(key); err != nil {
		writeErr(w, http.StatusBadRequest, "key: "+err.Error())
		return
	}
	target, err := s.st.GetService(p.ID, in.Service) // of this project only
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "service: the project has no service of that name")
		return
	}
	if err != nil {
		internal(w, "get service", err)
		return
	}
	if err := store.CheckAddress(target.Type, in.Property); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.audit(r, tok, "env:link", auditName(p, svc)+"/"+key+" service="+target.Name); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.SetServiceLink(actor(r, tok, store.RoleMember), svc, target, key, in.Property); err != nil {
		writeFailed(w, "link service", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteServiceLink(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, svc, ok := s.service(w, r, tok)
	if !ok {
		return
	}
	key := r.PathValue("key")
	if err := validate.EnvKey(key); err != nil {
		writeErr(w, http.StatusBadRequest, "key: "+err.Error())
		return
	}
	if err := s.audit(r, tok, "env:unlink", auditName(p, svc)+"/"+key); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.DeleteServiceLink(actor(r, tok, store.RoleMember), svc, key); err != nil {
		writeFailed(w, "unlink service", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
