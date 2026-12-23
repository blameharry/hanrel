package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/domains"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// dnsRecord is a record the domain's owner creates.
type dnsRecord struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

type domainView struct {
	Host       string     `json:"host"`
	Challenge  string     `json:"challenge"`
	Status     string     `json:"status"` // "pending" or "verified"
	Record     dnsRecord  `json:"record"` // proves ownership
	VerifiedAt *time.Time `json:"verifiedAt"`
	CreatedAt  time.Time  `json:"createdAt"`
}

func viewDomain(d store.Domain) domainView {
	name, value := domains.Record(d)
	v := domainView{Host: d.Host, Challenge: d.Challenge, Status: "pending", Record: dnsRecord{"TXT", name, value}, CreatedAt: d.CreatedAt}
	if !d.VerifiedAt.IsZero() {
		v.Status, v.VerifiedAt = "verified", &d.VerifiedAt
	}
	return v
}

// domainHost is a host as people type it: DNS ignores case and a final dot.
func domainHost(s string) string { return strings.TrimSuffix(strings.ToLower(s), ".") }

func (s *Server) domainErr(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, store.ErrActor):
		accessChanged(w)
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "domain not found")
	case errors.Is(err, validate.ErrInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrExists):
		writeErr(w, http.StatusConflict, "this project already has the domain")
	case errors.Is(err, store.ErrTooMany):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrHostTaken):
		// Not whose: the caller may be in another team.
		writeErr(w, http.StatusConflict, "the domain is in use by another project; if that project no longer owns it, the box owner can release it (hanrel domains release)")
	case errors.Is(err, domains.ErrNotProven):
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
	default:
		internal(w, what, err)
	}
}

// domainProject resolves the project, and answers 503 without a Manager.
func (s *Server) domainProject(w http.ResponseWriter, r *http.Request, tok store.Token) (store.Project, bool) {
	p, ok := s.project(w, r, tok)
	if ok && s.Domains == nil {
		writeErr(w, http.StatusServiceUnavailable, "custom domains are not configured on this server")
		return p, false
	}
	return p, ok
}

func (s *Server) addDomain(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.domainProject(w, r, tok)
	if !ok {
		return
	}
	var in struct {
		Host      string `json:"host"`
		Challenge string `json:"challenge"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	d, err := s.Domains.Add(p, domainHost(in.Host), in.Challenge)
	if err != nil {
		s.domainErr(w, "add domain", err)
		return
	}
	if err := s.audit(r, tok, "domains:add", p.Name+" "+d.Host); err != nil {
		// Fail closed: no unaudited claim stays behind.
		internal(w, "audit", errors.Join(err, s.Domains.Remove(p, d.Host)))
		return
	}
	writeJSON(w, http.StatusCreated, viewDomain(d))
}

func (s *Server) listDomains(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	ds, err := s.st.ListDomains(p.ID)
	if err != nil {
		internal(w, "list domains", err)
		return
	}
	out := []domainView{}
	for _, d := range ds {
		out = append(out, viewDomain(d))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) verifyDomain(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.domainProject(w, r, tok)
	if !ok {
		return
	}
	host := domainHost(r.PathValue("host"))
	if _, err := s.st.GetDomain(p.ID, host); err != nil {
		s.domainErr(w, "get domain", err)
		return
	}
	if err := s.audit(r, tok, "domains:verify", p.Name+" "+host); err != nil {
		internal(w, "audit", err)
		return
	}
	d, err := s.Domains.Verify(r.Context(), p, host, func() error { return s.st.Allowed(actor(r, tok, store.RoleMember)) })
	if err != nil {
		s.domainErr(w, "verify domain", err)
		return
	}
	writeJSON(w, http.StatusOK, viewDomain(d))
}

// domainStatus looks at the domain's DNS records and certificate now. It
// changes nothing, so unlike verify it is not audited and can be repeated.
func (s *Server) domainStatus(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.domainProject(w, r, tok)
	if !ok {
		return
	}
	st, err := s.Domains.Check(r.Context(), p, domainHost(r.PathValue("host")))
	if err != nil {
		s.domainErr(w, "domain status", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) removeDomain(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.domainProject(w, r, tok)
	if !ok {
		return
	}
	host := domainHost(r.PathValue("host"))
	if _, err := s.st.GetDomain(p.ID, host); err != nil {
		s.domainErr(w, "get domain", err)
		return
	}
	if err := s.audit(r, tok, "domains:remove", p.Name+" "+host); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.Domains.Remove(p, host); err != nil {
		s.domainErr(w, "remove domain", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// releaseDomain is the box owner's: it takes a verified host from whichever
// project holds it. Both the owner's team and the holder's see it in their
// audit log.
func (s *Server) releaseDomain(w http.ResponseWriter, r *http.Request, tok store.Token) {
	if s.Domains == nil {
		writeErr(w, http.StatusServiceUnavailable, "custom domains are not configured on this server")
		return
	}
	host := domainHost(r.PathValue("host"))
	err := s.Domains.Release(host, func(p store.Project) error {
		target := p.Name + " " + host
		if err := s.audit(r, tok, "domains:release", target); err != nil || p.TeamID == tok.TeamID {
			return err
		}
		return s.st.Audit(store.AuditEntry{TeamID: p.TeamID, Actor: "box owner", Action: "domains:release", Target: target, IP: remoteIP(r)})
	})
	if err != nil {
		s.domainErr(w, "release domain", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
