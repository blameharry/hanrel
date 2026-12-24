package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/blameharry/hanrel/internal/alerts"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// A webhook belongs to a team, not to a project, so a token of one project has
// none: 404, as for whatever is not its own.
func (s *Server) alertRoutes() {
	team := func(h handler) handler {
		return func(w http.ResponseWriter, r *http.Request, tok store.Token) {
			if tok.ProjectID != "" {
				writeErr(w, http.StatusNotFound, "not found")
				return
			}
			h(w, r, tok)
		}
	}
	const base = "/api/alerts/webhooks"
	s.route("GET "+base, "alerts:read", team(s.listWebhooks))
	s.route("POST "+base, "alerts:write", team(fresh(s.saveWebhook)))
	s.route("PATCH "+base+"/{id}", "alerts:write", team(fresh(s.saveWebhook)))
	s.route("DELETE "+base+"/{id}", "alerts:write", team(fresh(s.deleteWebhook)))
	s.route("POST "+base+"/{id}/test", "alerts:write", team(fresh(s.testWebhook)))
}

func (s *Server) listWebhooks(w http.ResponseWriter, _ *http.Request, tok store.Token) {
	all, err := s.st.Webhooks(tok.TeamID)
	if err != nil {
		internal(w, "list webhooks", err)
		return
	}
	writeJSON(w, http.StatusOK, all) // the URL is not part of its JSON
}

// webhookOf finds the webhook {id} names in tok's team.
func (s *Server) webhookOf(w http.ResponseWriter, r *http.Request, tok store.Token) (store.Webhook, bool) {
	x, err := s.st.Webhook(tok.TeamID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "webhook not found")
		return x, false
	}
	if err != nil {
		internal(w, "get webhook", err)
		return x, false
	}
	return x, true
}

// alertsOn answers 503 while the server runs without alerts.
func (s *Server) alertsOn(w http.ResponseWriter) bool {
	if s.Alerts == nil {
		writeErr(w, http.StatusServiceUnavailable, "alerts are not available")
	}
	return s.Alerts != nil
}

// saveWebhook makes a webhook, or changes the fields that are given of {id}.
func (s *Server) saveWebhook(w http.ResponseWriter, r *http.Request, tok store.Token) {
	if !s.alertsOn(w) {
		return
	}
	action, x := "alerts:create", store.Webhook{}
	if r.PathValue("id") != "" {
		var ok bool
		if x, ok = s.webhookOf(w, r, tok); !ok {
			return
		}
		action = "alerts:update"
	} else {
		x.Kinds = slices.DeleteFunc(slices.Clone(alerts.Kinds), func(k string) bool { return k == alerts.KindDisk && tok.TeamID != store.DefaultTeam })
	}
	var in struct {
		Name     *string   `json:"name"`
		URL      string    `json:"url"`
		Format   string    `json:"format"`
		Kinds    *[]string `json:"kinds"`
		Previews *bool     `json:"previews"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	refuse := func(field, why string) {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("%v: %s: %s", validate.ErrInvalid, field, why))
	}
	if in.URL == "" && x.ID == "" {
		refuse("url", "is required")
		return
	}
	if in.URL != "" {
		host, err := alerts.CheckURL(in.URL)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if in.Format == "" && host != x.Host {
			in.Format = alerts.FormatFor(host)
		}
		x.Host = host
	}
	switch in.Format {
	case "":
	case alerts.Discord, alerts.Slack, alerts.JSON:
		x.Format = in.Format
	default:
		refuse("format", "must be discord, slack or json")
		return
	}
	if in.Name != nil {
		x.Name = *in.Name
	}
	if x.Name == "" {
		x.Name = x.Host
	}
	if len(x.Name) > 100 || strings.TrimSpace(x.Name) != x.Name || strings.ContainsFunc(x.Name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		refuse("name", "must be at most 100 characters, without line breaks or spaces around it")
		return
	}
	if in.Kinds != nil {
		x.Kinds = slices.Compact(slices.Sorted(slices.Values(*in.Kinds)))
	}
	for _, k := range x.Kinds {
		if !slices.Contains(alerts.Kinds, k) {
			refuse("kinds", "must be of "+strings.Join(alerts.Kinds, ", "))
			return
		}
		if k == alerts.KindDisk && tok.TeamID != store.DefaultTeam {
			refuse("kinds", "disk is for the team that owns this server")
			return
		}
	}
	if in.Previews != nil {
		x.Previews = *in.Previews
	}
	changed := ""
	if in.URL != "" && x.ID != "" {
		changed = " new url"
	}
	if err := s.audit(r, tok, action, fmt.Sprintf("%s host=%s%s format=%s kinds=%s previews=%t", x.Name, x.Host, changed, x.Format, strings.Join(x.Kinds, ","), x.Previews)); err != nil {
		internal(w, "audit", err)
		return
	}
	saved, open, err := s.st.SaveWebhook(actor(r, tok, store.RoleOwner), s.d.Key, x, in.URL)
	if errors.Is(err, store.ErrTooManyWebhooks) || errors.Is(err, store.ErrSameWebhook) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeFailed(w, "save webhook", err)
		return
	}
	s.Alerts.Reset(saved.ID)
	code := http.StatusOK
	if action == "alerts:create" {
		code = http.StatusCreated
	}
	writeJSON(w, code, struct {
		store.Webhook
		// AlreadyOpen is how many problems it is not told of, since they were there before.
		AlreadyOpen int `json:"alreadyOpen"`
	}{saved, open})
}

func (s *Server) deleteWebhook(w http.ResponseWriter, r *http.Request, tok store.Token) {
	x, ok := s.webhookOf(w, r, tok)
	if !ok {
		return
	}
	if err := s.audit(r, tok, "alerts:delete", x.Name+" host="+x.Host); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.DeleteWebhook(actor(r, tok, store.RoleOwner), x.ID); err != nil {
		writeFailed(w, "delete webhook", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// testWebhook sends a test message, and answers with what the other side said
// if it did not take it.
func (s *Server) testWebhook(w http.ResponseWriter, r *http.Request, tok store.Token) {
	x, ok := s.webhookOf(w, r, tok)
	if !ok || !s.alertsOn(w) {
		return
	}
	if !s.alertTests.take(tok.TeamID) {
		tooMany(w)
		return
	}
	if err := s.audit(r, tok, "alerts:test", x.Name+" host="+x.Host); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.Alerts.Test(r.Context(), x); err != nil {
		writeErr(w, http.StatusBadGateway, "the test did not arrive: "+err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
