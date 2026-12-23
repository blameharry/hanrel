package api

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

func (s *Server) teamRoutes() {
	s.route("GET /api/tokens", "tokens:create", s.listTokens)
	s.route("GET /api/projects/{name}/env", "env:read", s.listEnv)
	s.route("DELETE /api/projects/{name}/env/{key}", "env:write", s.deleteEnv)
	s.route("GET /api/projects/{name}/services/{service}/env", "env:read", s.listEnv)
	s.route("DELETE /api/projects/{name}/services/{service}/env/{key}", "env:write", s.deleteEnv)
	s.route("POST /api/resets", "settings:admin", owner(s.createReset))

	s.userRoute("POST /api/projects/{name}/env/{key}/reveal", store.RoleMember, s.revealEnv)
	s.userRoute("POST /api/projects/{name}/services/{service}/env/{key}/reveal", store.RoleMember, s.revealEnv)
	s.userRoute("GET /api/members", store.RoleMember, s.listMembers)
	s.userRoute("PATCH /api/members/{user}", store.RoleOwner, s.setRole)
	s.userRoute("DELETE /api/members/{user}", store.RoleMember, s.removeMember) // a member: only themselves
	s.userRoute("GET /api/invites", store.RoleOwner, s.listInvites)
	s.userRoute("POST /api/invites", store.RoleOwner, s.createInvite)
	s.userRoute("DELETE /api/invites/{id}", store.RoleOwner, s.revokeInvite)
	s.userRoute("PATCH /api/team", store.RoleOwner, s.renameTeam)
	s.userRoute("POST /api/teams", store.RoleOwner, owner(s.createTeam))
	s.userRoute("DELETE /api/teams/{id}", store.RoleOwner, s.deleteTeam)

	s.public("POST /api/auth/invite", s.showInvite)
	s.public("POST /api/auth/invite/accept", s.acceptInvite)
	s.public("POST /api/auth/reset", s.showReset)
	s.public("POST /api/auth/reset/accept", s.acceptReset)
}

// userRoute registers a team route only a signed in user of at least role
// may use, never a token: these change who can do what, or show a secret, so
// a token that could reach them could grant itself more. Everything but
// reads also needs a recent re-auth.
func (s *Server) userRoute(pattern, role string, h handler) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		x, ok := sessionOf(r)
		if !ok {
			writeErr(w, http.StatusForbidden, "needs a signed in user, not a token")
			return
		}
		tok, _ := r.Context().Value(tokenKey{}).(store.Token)
		if tok.Role != store.RoleOwner && (role != store.RoleMember || tok.Role != store.RoleMember) {
			writeErr(w, http.StatusForbidden, "needs an owner of this team")
			return
		}
		if !safeMethod(r.Method) && !freshSession(w, x) {
			return
		}
		h(w, r, tok)
	})
}

// link is a dashboard URL carrying a one-time token in the fragment, which
// browsers never send to a server or in a Referer.
func (s *Server) link(r *http.Request, page, token string) string {
	base := s.origin(r)
	if base == "" {
		base = "https://api." + s.d.BaseDomain
	}
	return base + "/" + page + "#" + token
}

// ---- env ----

// listEnv lists the keys of both environments of a service (the primary one
// on the project's own route), and which of them hanrel.yaml sets: those are
// read only here. Values are never included.
func (s *Server) listEnv(w http.ResponseWriter, r *http.Request, tok store.Token) {
	_, svc, ok := s.service(w, r, tok)
	if !ok {
		return
	}
	type entry struct {
		Key         string `json:"key"`
		Environment string `json:"environment"`
		ManagedBy   string `json:"managedBy,omitempty"`
	}
	out := []entry{}
	for _, e := range []string{store.EnvProduction, store.EnvPreview} {
		own, err := s.st.OwnEnv(svc.ID, e)
		if err != nil {
			internal(w, "list env", err)
			return
		}
		file, err := s.st.BlueprintEnv(svc.ID, e)
		if err != nil {
			internal(w, "list env", err)
			return
		}
		for k := range file {
			delete(own, k) // a generated value the file covers
			out = append(out, entry{k, e, store.ManagedBlueprint})
		}
		for k := range own {
			out = append(out, entry{k, e, ""})
		}
	}
	slices.SortFunc(out, func(a, b entry) int {
		return strings.Compare(a.Key+"\x00"+a.Environment, b.Key+"\x00"+b.Environment)
	})
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) deleteEnv(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, svc, key, environment, ok := s.envKey(w, r, tok)
	if !ok {
		return
	}
	file, err := s.st.BlueprintEnv(svc.ID, environment)
	if err != nil {
		internal(w, "env", err)
		return
	}
	if _, set := file[key]; set { // it would stay in effect, whatever is deleted here
		managedEnv(w)
		return
	}
	if err := s.audit(r, tok, "env:delete", auditName(p, svc)+"/"+key+" environment="+environment); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.DeleteEnv(svc.ID, environment, key); err != nil {
		internal(w, "delete env", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// revealEnv shows one value, to a signed in user who just re-authenticated.
// The audit entry is written before the value is opened.
func (s *Server) revealEnv(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, svc, key, environment, ok := s.envKey(w, r, tok)
	if !ok {
		return
	}
	env, err := s.st.Env(svc.ID, environment)
	if err != nil {
		internal(w, "reveal env", err)
		return
	}
	if err := s.audit(r, tok, "env:reveal", auditName(p, svc)+"/"+key+" environment="+environment); err != nil {
		internal(w, "audit", err)
		return
	}
	v, err := secrets.Open(s.d.Key, env[key])
	if err != nil {
		internal(w, "reveal env", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"value": string(v)})
}

// envKey resolves a set env key of a service in tok's scope.
func (s *Server) envKey(w http.ResponseWriter, r *http.Request, tok store.Token) (p store.Project, svc store.Service, key, environment string, ok bool) {
	p, svc, ok = s.service(w, r, tok)
	if !ok {
		return p, svc, "", "", false
	}
	environment, ok = environmentOf(w, r)
	if !ok {
		return p, svc, "", "", false
	}
	key = r.PathValue("key")
	if err := validate.EnvKey(key); err != nil {
		writeErr(w, http.StatusBadRequest, "key: "+err.Error())
		return p, svc, "", "", false
	}
	env, err := s.st.Env(svc.ID, environment)
	if err != nil {
		internal(w, "env", err)
		return p, svc, "", "", false
	}
	if _, set := env[key]; !set {
		writeErr(w, http.StatusNotFound, "env key not found")
		return p, svc, "", "", false
	}
	return p, svc, key, environment, true
}

// ---- tokens ----

// listTokens lists usable tokens, never their value. A project scoped token
// sees its project's, a member the ones they made.
func (s *Server) listTokens(w http.ResponseWriter, _ *http.Request, tok store.Token) {
	user := ""
	if tok.Role == store.RoleMember {
		user = tok.UserID
	}
	ts, err := s.st.ListTokens(tok.TeamID, tok.ProjectID, user)
	if err != nil {
		internal(w, "list tokens", err)
		return
	}
	writeJSON(w, http.StatusOK, ts)
}

// ---- teams and members ----

func (s *Server) createTeam(w http.ResponseWriter, r *http.Request, tok store.Token) {
	name, ok := teamName(w, r)
	if !ok {
		return
	}
	if err := s.audit(r, tok, "teams:create", name); err != nil {
		internal(w, "audit", err)
		return
	}
	m, err := s.st.CreateTeamWithOwner(actor(r, tok, store.RoleOwner), name)
	if errors.Is(err, store.ErrActor) {
		accessChanged(w)
		return
	}
	if err != nil {
		internal(w, "create team", err)
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

func (s *Server) renameTeam(w http.ResponseWriter, r *http.Request, tok store.Token) {
	name, ok := teamName(w, r)
	if !ok {
		return
	}
	if err := s.audit(r, tok, "teams:rename", name); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.RenameTeam(actor(r, tok, store.RoleOwner), name); errors.Is(err, store.ErrActor) {
		accessChanged(w)
		return
	} else if err != nil {
		internal(w, "rename team", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func teamName(w http.ResponseWriter, r *http.Request) (string, bool) {
	var in struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &in, false) {
		return "", false
	}
	if in.Name = strings.TrimSpace(in.Name); !validName(in.Name) {
		writeErr(w, http.StatusBadRequest, "name: 1 to 100 characters")
		return "", false
	}
	return in.Name, true
}

func (s *Server) listMembers(w http.ResponseWriter, _ *http.Request, tok store.Token) {
	ms, err := s.st.Members(tok.TeamID)
	if err != nil {
		internal(w, "list members", err)
		return
	}
	writeJSON(w, http.StatusOK, ms)
}

func validRole(w http.ResponseWriter, role string) bool {
	if role == store.RoleOwner || role == store.RoleMember {
		return true
	}
	writeErr(w, http.StatusBadRequest, "role: must be owner or member")
	return false
}

func (s *Server) setRole(w http.ResponseWriter, r *http.Request, tok store.Token) {
	var in struct {
		Role string `json:"role"`
	}
	if !decode(w, r, &in, false) || !validRole(w, in.Role) {
		return
	}
	id := r.PathValue("user")
	s.changeMember(w, r, tok, "members:role", id, " role="+in.Role, func() error { return s.st.SetRole(actor(r, tok, store.RoleOwner), id, in.Role) })
}

func (s *Server) removeMember(w http.ResponseWriter, r *http.Request, tok store.Token) {
	id := r.PathValue("user")
	need := store.RoleOwner
	if id == tok.UserID { // anyone may leave
		need = store.RoleMember
	} else if tok.Role != store.RoleOwner {
		writeErr(w, http.StatusForbidden, "needs an owner of this team")
		return
	}
	s.changeMember(w, r, tok, "members:remove", id, "", func() error { return s.st.RemoveMember(actor(r, tok, need), id) })
}

func (s *Server) changeMember(w http.ResponseWriter, r *http.Request, tok store.Token, action, id, detail string, change func() error) {
	ms, err := s.st.Members(tok.TeamID)
	if err != nil {
		internal(w, "members", err)
		return
	}
	i := slices.IndexFunc(ms, func(m store.Member) bool { return m.ID == id })
	if i < 0 {
		writeErr(w, http.StatusNotFound, "member not found")
		return
	}
	if err := s.audit(r, tok, action, ms[i].Email+detail); err != nil {
		internal(w, "audit", err)
		return
	}
	switch err := change(); {
	case errors.Is(err, store.ErrActor):
		accessChanged(w)
	case errors.Is(err, store.ErrLastOwner):
		writeErr(w, http.StatusConflict, "a team needs at least one owner")
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "member not found")
	case err != nil:
		internal(w, action, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// ---- invites ----

func (s *Server) listInvites(w http.ResponseWriter, _ *http.Request, tok store.Token) {
	is, err := s.st.Invites(tok.TeamID)
	if err != nil {
		internal(w, "list invites", err)
		return
	}
	writeJSON(w, http.StatusOK, is)
}

// createInvite answers with a one-time link for the owner to hand over: the
// box sends no email. The link is shown once.
func (s *Server) createInvite(w http.ResponseWriter, r *http.Request, tok store.Token) {
	var in struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if !decode(w, r, &in, false) || !validRole(w, in.Role) {
		return
	}
	email := normalEmail(in.Email)
	if email == "" {
		writeErr(w, http.StatusBadRequest, "email: not a valid address")
		return
	}
	if err := s.audit(r, tok, "invites:create", email+" role="+in.Role); err != nil {
		internal(w, "audit", err)
		return
	}
	plain, i, err := s.st.CreateInvite(actor(r, tok, store.RoleOwner), email, in.Role)
	if errors.Is(err, store.ErrActor) {
		accessChanged(w)
		return
	}
	if errors.Is(err, store.ErrExists) {
		writeErr(w, http.StatusConflict, "email: already in this team")
		return
	}
	if err != nil {
		internal(w, "create invite", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": i.ID, "url": s.link(r, "invite", plain), "expiresAt": i.ExpiresAt})
}

func (s *Server) revokeInvite(w http.ResponseWriter, r *http.Request, tok store.Token) {
	id := r.PathValue("id")
	err := s.st.DeleteInvite(actor(r, tok, store.RoleOwner), id)
	if errors.Is(err, store.ErrActor) {
		accessChanged(w)
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "invite not found")
		return
	}
	if err != nil {
		internal(w, "revoke invite", err)
		return
	}
	if err := s.audit(r, tok, "invites:revoke", id); err != nil {
		internal(w, "audit", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func badLink(w http.ResponseWriter) {
	writeErr(w, http.StatusNotFound, "this link has expired or was already used; ask for a new one")
}

// showInvite tells whoever holds an invite link what it is for. It does not
// say whether the address has an account: the inviter could open the link too.
func (s *Server) showInvite(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	if i, ok := s.invite(w, in.Token); ok {
		writeJSON(w, http.StatusOK, map[string]string{"team": i.TeamName, "email": i.Email, "role": i.Role})
	}
}

func (s *Server) invite(w http.ResponseWriter, token string) (store.Invite, bool) {
	i, err := s.st.InviteByToken(token)
	if errors.Is(err, store.ErrNotFound) {
		badLink(w)
		return i, false
	}
	if err != nil {
		internal(w, "invite", err)
		return i, false
	}
	return i, true
}

// acceptInvite joins the team: as the signed in user the invite is for, or
// else as a new user with a name and password. An address that has an account
// is only found out by the attempt to create it, after every other check, and
// the account itself is never touched.
func (s *Server) acceptInvite(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token    string `json:"token"`
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	i, ok := s.invite(w, in.Token)
	if !ok {
		return
	}
	userID, hash := "", ""
	x, err := s.readSession(r, true)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		internal(w, "auth", err)
		return
	}
	if err == nil {
		u, err := s.st.UserByID(x.UserID)
		if err != nil {
			internal(w, "auth", err)
			return
		}
		if u.Email == i.Email {
			userID = u.ID
		}
	}
	if userID == "" {
		if in.Name = strings.TrimSpace(in.Name); !validName(in.Name) {
			writeErr(w, http.StatusBadRequest, "name: 1 to 100 characters")
			return
		}
		if !validPassword(w, in.Password) {
			return
		}
		if hash, err = hashPassword(r.Context(), in.Password); err != nil {
			internal(w, "hash", err)
			return
		}
	}
	u, _, err := s.st.AcceptInvite(in.Token, userID, in.Name, hash, remoteIP(r))
	switch {
	case errors.Is(err, store.ErrNotFound):
		badLink(w)
	case errors.Is(err, store.ErrExists):
		writeErr(w, http.StatusConflict, "this address already has an account or is in the team; sign in with it, then open the link again")
	case err != nil:
		internal(w, "accept invite", err)
	case userID != "":
		s.writeMe(w, u.ID)
	default:
		s.startSession(w, r, u, "invite")
	}
}

// ---- resets ----

// createReset makes a one-time link that lets a user who is locked out set a
// new password. It reaches every team the user is in, so only the box owner
// can: signed in and re-authenticated, or with an admin token, which is also
// the owner's own way back in.
func (s *Server) createReset(w http.ResponseWriter, r *http.Request, tok store.Token) {
	x, signedIn := sessionOf(r)
	if !signedIn && !tok.Admin {
		writeErr(w, http.StatusForbidden, "needs an admin token or a signed in box owner")
		return
	}
	if signedIn && !freshSession(w, x) {
		return
	}
	var in struct {
		Email string `json:"email"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	u, err := s.st.UserByEmail(normalEmail(in.Email))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "no user with that email")
		return
	}
	if err != nil {
		internal(w, "reset", err)
		return
	}
	if err := errors.Join(s.audit(r, tok, "resets:create", u.Email), s.auditAccount(r, tok.ID, u.ID, "auth:reset_link", u.Email)); err != nil {
		internal(w, "audit", err)
		return
	}
	plain, exp, err := s.st.CreateReset(actor(r, tok, store.RoleOwner), u.ID)
	if errors.Is(err, store.ErrActor) {
		accessChanged(w)
		return
	}
	if err != nil {
		internal(w, "reset", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"url": s.link(r, "reset", plain), "expiresAt": exp.Truncate(time.Second)})
}

func (s *Server) showReset(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	if u, ok := s.resetUser(w, in.Token); ok {
		writeJSON(w, http.StatusOK, map[string]string{"email": u.Email})
	}
}

func (s *Server) resetUser(w http.ResponseWriter, token string) (store.User, bool) {
	u, err := s.st.ResetByToken(token)
	if errors.Is(err, store.ErrNotFound) {
		badLink(w)
		return u, false
	}
	if err != nil {
		internal(w, "reset", err)
		return u, false
	}
	return u, true
}

// acceptReset sets the new password and ends every session. It does not sign
// in: the next login goes through the usual checks and limits.
func (s *Server) acceptReset(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	u, ok := s.resetUser(w, in.Token)
	if !ok || !validPassword(w, in.Password) {
		return
	}
	hash, err := hashPassword(r.Context(), in.Password)
	if err != nil {
		internal(w, "hash", err)
		return
	}
	if err := s.auditUser(r, u.ID, "auth:reset", ""); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.UseReset(in.Token, hash); errors.Is(err, store.ErrNotFound) {
		badLink(w)
		return
	} else if err != nil {
		internal(w, "reset", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
