package api

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alexedwards/argon2id"

	"github.com/blameharry/hanrel/internal/store"
)

const (
	// sessionCookie has the __Host- prefix: the browser accepts it only with
	// Secure, Path=/ and no Domain, so an app on a sibling subdomain can
	// neither set nor shadow it.
	sessionCookie = "__Host-hanrel_session"
	// reauthWindow is how long an explicit re-auth lasts. A login is not one.
	reauthWindow = 5 * time.Minute
	minPassword  = 12
	maxPassword  = 1024
	// loginIPBurst and loginAccountBurst are the login and re-auth attempts
	// allowed per minute from one client and against one account. Successes
	// count too, so parallel guesses cannot slip past a check made earlier.
	loginIPBurst      = 30
	loginAccountBurst = 10
)

// memberActions is what a member can do in a team. An owner can do
// everything. Members and invites, secret reveal and account settings are
// not actions: they need a signed in user, so no token can ever hold them.
var memberActions = []string{
	"projects:create", "projects:read", "projects:update",
	"deploys:create", "deploys:upload", "deploys:read", "deploys:rollback",
	"env:read", "env:write", "logs:read", "tokens:create",
	"previews:read", "previews:approve",
	"databases:read", "databases:write", "alerts:read",
	// never projects:delete, projects:branch, databases:delete, backups:target or alerts:write
}

// effectiveActions is what t can do now: an admin token's "*" is every
// action of this release, and a token made by a user never exceeds that
// user's current role.
func effectiveActions(t store.Token) []string {
	acts := t.Actions
	if slices.Contains(acts, store.AdminAction) {
		acts = allActions
	}
	switch {
	case t.UserID == "" || t.Role == store.RoleOwner:
		return slices.Clone(acts)
	case t.Role == store.RoleMember:
		return slices.DeleteFunc(slices.Clone(acts), func(a string) bool { return !slices.Contains(memberActions, a) })
	}
	return nil
}

// origin is the origin the dashboard has on the host r names, or "" for a
// host that is not ours: https at the API host, or loopback (no TLS, for
// development or an SSH tunnel).
func (s *Server) origin(r *http.Request) string {
	host := strings.ToLower(r.Host)
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	if name == "api."+strings.ToLower(s.d.BaseDomain) {
		return "https://" + host // also when a local proxy ended the TLS
	}
	ip, err := netip.ParseAddr(strings.Trim(name, "[]"))
	if name != "localhost" && (err != nil || !ip.IsLoopback()) {
		return ""
	}
	if r.TLS != nil {
		return "https://" + host
	}
	return "http://" + host
}

// sameOrigin is the CSRF check for requests a browser authenticates by
// cookie. SameSite=Strict is not enough: apps at <project>.<base> are the
// same site as api.<base>. Browsers send Origin with every unsafe method, so
// a missing one is refused.
func (s *Server) sameOrigin(r *http.Request) bool {
	if f := r.Header.Get("Sec-Fetch-Site"); f != "" && f != "same-origin" {
		return false
	}
	want := s.origin(r)
	return want != "" && r.Header.Get("Origin") == want
}

const crossOrigin = "cross-origin request refused"

// foreignPage reports whether a browser says that a page of another origin,
// a sibling app included, made this request. Reads need this too: a page
// cannot see the answer, but can tell 200 from 404 and so learn which names
// exist. Older browsers send no Sec-Fetch-Site and are let through to csrf.
func foreignPage(r *http.Request) bool {
	f := r.Header.Get("Sec-Fetch-Site")
	return f != "" && f != "same-origin" && f != "none"
}

func safeMethod(m string) bool { return m == http.MethodGet || m == http.MethodHead }

// csrf refuses an unsafe request that did not come from our own pages.
func (s *Server) csrf(w http.ResponseWriter, r *http.Request) bool {
	if safeMethod(r.Method) || s.sameOrigin(r) {
		return true
	}
	writeErr(w, http.StatusForbidden, crossOrigin)
	return false
}

func (s *Server) authRoutes() {
	s.public("GET /api/auth/state", s.authState)
	s.public("POST /api/auth/login", s.login)
	// Signing out is never refused for too many attempts.
	s.authMux.HandleFunc("POST /api/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		if s.csrf(w, r) {
			s.logout(w, r)
		}
	})
	s.account("GET /api/me", s.me)
	s.account("POST /api/auth/reauth", s.reauth)
	s.account("PUT /api/me/password", s.changePassword)
	s.account("DELETE /api/me/sessions", s.endOtherSessions)
	s.factorRoutes()
	s.route("POST /api/setup", "settings:admin", owner(s.setupOwner))
}

// public registers a route on the auth mux that needs no credentials. Every
// unsafe one is same origin only (so nobody can be logged in to someone
// else's account) and counts against the per client login limit.
func (s *Server) public(pattern string, h http.HandlerFunc) {
	s.authMux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if !s.csrf(w, r) || (!safeMethod(r.Method) && !s.takeLogin(w, remoteIP(r))) {
			return
		}
		if _, ok := readBody(w, r); ok {
			h(w, r)
		}
	})
}

// takeLogin counts one attempt by a client and answers 429 past the limit.
func (s *Server) takeLogin(w http.ResponseWriter, ip string) bool {
	if s.loginIPs.take(ip) {
		return true
	}
	tooMany(w)
	return false
}

func tooMany(w http.ResponseWriter) {
	writeErr(w, http.StatusTooManyRequests, "too many attempts; wait a minute and try again")
}

// takeReauth is takeLogin for a signed in user's re-auth. It has its own
// budget: whoever knows an address can use up the login one.
func (s *Server) takeReauth(w http.ResponseWriter, x session) bool {
	if s.reauths.take("user " + x.UserID) {
		return true
	}
	tooMany(w)
	return false
}

// account registers a route on the auth mux for the signed in user's own
// account. It is not tied to a team, and a token cannot use it.
func (s *Server) account(pattern string, h func(http.ResponseWriter, *http.Request, session)) {
	s.authMux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			writeErr(w, http.StatusForbidden, "needs a signed in user, not a token")
			return
		}
		if !s.csrf(w, r) {
			return
		}
		x, err := s.readSession(r, true)
		if err == nil {
			had, ok := readBody(w, r)
			if !ok {
				return
			}
			if had { // see ServeHTTP: the session must outlast the body
				x, err = s.readSession(r, false)
			}
		}
		if err != nil {
			s.noSession(w, err)
			return
		}
		h(w, r, x)
	})
}

// session is a browser session and the cookie value it came with.
type session struct {
	store.Session
	plain string
}

func (x session) fresh() bool {
	return !x.ReauthAt.IsZero() && time.Since(x.ReauthAt) < reauthWindow
}

func (s *Server) readSession(r *http.Request, touch bool) (session, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return session{}, store.ErrNotFound
	}
	x, err := s.st.AuthSession(c.Value, touch)
	return session{Session: x, plain: c.Value}, err
}

func (s *Server) noSession(w http.ResponseWriter, err error) {
	if !errors.Is(err, store.ErrNotFound) {
		internal(w, "auth", err)
		return
	}
	// The code tells the dashboard this apart from a wrong password.
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not signed in", "code": "session"})
}

var (
	errNoTeam     = errors.New("team not found")
	errTeamNeeded = errors.New("X-Hanrel-Team: required, you are in more than one team")
)

// sessionToken turns a session into the principal the team routes take: the
// team named by X-Hanrel-Team (or the user's only one), and everything the
// user's role there allows.
func (s *Server) sessionToken(r *http.Request, x session) (store.Token, error) {
	ms, err := s.st.Memberships(x.UserID)
	if err != nil {
		return store.Token{}, err
	}
	want := r.Header.Get("X-Hanrel-Team")
	if want == "" && len(ms) > 1 {
		return store.Token{}, errTeamNeeded
	}
	for _, m := range ms {
		if want == "" || m.TeamID == want {
			t := store.Token{
				ID: x.UserID, UserID: x.UserID, TeamID: m.TeamID, Role: m.Role, Actions: []string{store.AdminAction},
				// A token outlives the session that made it: it is bounded by
				// its own ttl and by the user's membership.
				ExpiresAt: time.Now().Add((maxTTLDays + 1) * 24 * time.Hour),
			}
			t.Actions = effectiveActions(t)
			return t, nil
		}
	}
	return store.Token{}, errNoTeam
}

type sessionKey struct{}

// sessionOf returns the browser session of a request, if it has one.
func sessionOf(r *http.Request) (session, bool) {
	x, ok := r.Context().Value(sessionKey{}).(session)
	return x, ok
}

// actor is who made the request, for writes that check it again in their
// transaction. role is the one the write needs in tok's team.
func actor(r *http.Request, tok store.Token, role string) store.Actor {
	a := store.Actor{UserID: tok.UserID, TeamID: tok.TeamID, Role: role}
	if x, ok := sessionOf(r); ok {
		a.Session = x.plain
	} else {
		a.TokenID = tok.ID
	}
	return a
}

// self is the signed in user acting on their own account.
func (x session) self() store.Actor { return store.Actor{Session: x.plain, UserID: x.UserID} }

// accessChanged answers store.ErrActor.
func accessChanged(w http.ResponseWriter) {
	writeErr(w, http.StatusForbidden, "your access changed while this was running; reload and try again")
}

// stillAllowed checks the caller again after a slow call. role is as in actor.
func (s *Server) stillAllowed(w http.ResponseWriter, r *http.Request, tok store.Token, role string) bool {
	err := s.st.Allowed(actor(r, tok, role))
	if errors.Is(err, store.ErrActor) {
		accessChanged(w)
		return false
	}
	if err != nil {
		internal(w, "auth", err)
		return false
	}
	return true
}

// freshSession lets a session through only within reauthWindow of a re-auth,
// so a stolen session cannot make itself permanent. The dashboard asks for
// the password on code "reauth" and retries.
func freshSession(w http.ResponseWriter, x session) bool {
	if x.fresh() {
		return true
	}
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "confirm it is you first", "code": "reauth"})
	return false
}

// authenticate resolves the caller of a team route from its bearer token or,
// without one, its session cookie. It writes the error response and returns
// false otherwise.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	ctx := r.Context()
	if r.Header.Get("Authorization") == "" {
		// No credentials at all is a plain 401: nothing to forge.
		if _, err := r.Cookie(sessionCookie); err != nil {
			s.noSession(w, store.ErrNotFound)
			return nil, false
		}
		if !s.csrf(w, r) {
			return nil, false
		}
		x, err := s.readSession(r, true)
		if err != nil {
			s.noSession(w, err)
			return nil, false
		}
		tok, err := s.sessionToken(r, x)
		switch {
		case errors.Is(err, errNoTeam):
			writeErr(w, http.StatusNotFound, err.Error())
			return nil, false
		case errors.Is(err, errTeamNeeded):
			writeErr(w, http.StatusBadRequest, err.Error())
			return nil, false
		case err != nil:
			internal(w, "auth", err)
			return nil, false
		}
		return r.WithContext(context.WithValue(context.WithValue(ctx, tokenKey{}, tok), sessionKey{}, x)), true
	}

	ip := remoteIP(r)
	if s.limits.blocked(ip) {
		writeErr(w, http.StatusTooManyRequests, "too many failed auth attempts; retry later")
		return nil, false
	}
	tok, err := s.bearer(r)
	if errors.Is(err, store.ErrNotFound) {
		s.limits.fail(ip)
		writeErr(w, http.StatusUnauthorized, "missing, unknown or expired token")
		return nil, false
	}
	if err != nil {
		internal(w, "auth", err)
		return nil, false
	}
	return r.WithContext(context.WithValue(ctx, tokenKey{}, tok)), true
}

func (s *Server) bearer(r *http.Request) (store.Token, error) {
	plain, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || plain == "" {
		return store.Token{}, store.ErrNotFound
	}
	tok, err := s.st.AuthToken(plain)
	tok.Admin = tok.UserID == "" && slices.Contains(tok.Actions, store.AdminAction)
	tok.Actions = effectiveActions(tok)
	return tok, err
}

// whileAuthorized returns r's context, cancelled once its caller may no
// longer use action in the same team: a followed log stream ends when the
// token is revoked, or the user signs out or leaves the team.
func (s *Server) whileAuthorized(r *http.Request, tok store.Token, action string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(r.Context())
	t := time.NewTicker(s.authRecheck)
	go func() {
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			var now store.Token
			var err error
			if _, ok := sessionOf(r); ok {
				var x session
				if x, err = s.readSession(r, false); err == nil {
					now, err = s.sessionToken(r, x)
				}
			} else {
				now, err = s.bearer(r)
			}
			if err != nil || now.TeamID != tok.TeamID || !slices.Contains(now.Actions, action) {
				cancel()
				return
			}
		}
	}()
	return ctx, cancel
}

// ---- passwords ----

// hashParams is argon2id with 64 MiB, 3 passes and 4 lanes, RFC 9106's
// second recommended option. Tests lower it.
var hashParams = &argon2id.Params{Memory: 64 << 10, Iterations: 3, Parallelism: 4, SaltLength: 16, KeyLength: 32}

// hashing bounds concurrent hashes, so a login flood cannot take the box's
// memory (4 x 64 MiB).
// ponytail: one queue for everyone; a flood from many addresses slows real
// logins. A per client queue if that ever happens.
var hashing = make(chan struct{}, 4)

func withHashSlot[T any](ctx context.Context, f func() (T, error)) (T, error) {
	select {
	case hashing <- struct{}{}:
		defer func() { <-hashing }()
		return f()
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func hashPassword(ctx context.Context, pw string) (string, error) {
	return withHashSlot(ctx, func() (string, error) { return argon2id.CreateHash(pw, hashParams) })
}

// decoyHash is compared when an account does not exist, so the answer takes
// as long as for one that does.
var decoyHash = sync.OnceValues(func() (string, error) { return argon2id.CreateHash("no such account", hashParams) })

func wrongPassword(w http.ResponseWriter) {
	writeErr(w, http.StatusUnauthorized, "wrong email or password")
}

// checkPassword verifies an account's password after the caller counted the
// attempt. An unknown account and a wrong password get the same answer after
// the same work, audit entry included. The user comes back with the hash that
// was verified. It writes the error response and returns false otherwise.
func (s *Server) checkPassword(w http.ResponseWriter, r *http.Request, email, pw string) (store.User, bool) {
	if len(pw) > maxPassword { // before the account is looked up: it says nothing about it
		wrongPassword(w)
		return store.User{}, false
	}
	u, err := s.st.UserByEmail(email)
	known := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		internal(w, "login", err)
		return store.User{}, false
	}
	hash := u.PasswordHash
	if !known {
		if hash, err = decoyHash(); err != nil {
			internal(w, "login", err)
			return store.User{}, false
		}
	}
	match, err := withHashSlot(r.Context(), func() (bool, error) { return argon2id.ComparePasswordAndHash(pw, hash) })
	if err != nil {
		internal(w, "login", err)
		return store.User{}, false
	}
	if known && match {
		return u, true
	}
	// For an unknown account u.ID is "": the entry says so, never the address.
	if err := s.auditUser(r, u.ID, "auth:failed", "password"); err != nil {
		internal(w, "audit", err)
		return store.User{}, false
	}
	slog.Warn("failed login", "ip", remoteIP(r))
	wrongPassword(w)
	return store.User{}, false
}

func validPassword(w http.ResponseWriter, pw string) bool {
	if n := utf8.RuneCountInString(pw); n >= minPassword && len(pw) <= maxPassword && utf8.ValidString(pw) {
		return true
	}
	writeErr(w, http.StatusBadRequest, "password: at least 12 characters")
	return false
}

// normalEmail returns a lower case bare address, or "".
func normalEmail(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || len(s) > 254 || strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return ""
	}
	return s
}

func validName(s string) bool {
	return s != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= 100 && !strings.ContainsFunc(s, unicode.IsControl)
}

// ---- handlers ----

// auditUser records something about a user's account in every team the user
// is in, so each team's owners see it, or in the default team for a user in
// none. userID "" is a login to an account that does not exist.
func (s *Server) auditUser(r *http.Request, userID, action, target string) error {
	return s.auditAccount(r, userID, userID, action, target)
}

// auditAccount is auditUser for something actor did to the account.
func (s *Server) auditAccount(r *http.Request, actor, userID, action, target string) error {
	ms, err := s.st.Memberships(userID)
	if err != nil {
		return err
	}
	if len(ms) == 0 {
		ms = []store.Membership{{TeamID: store.DefaultTeam}}
	}
	var es []store.AuditEntry
	for _, m := range ms {
		es = append(es, store.AuditEntry{TeamID: m.TeamID, Actor: actor, Action: action, Target: target, IP: remoteIP(r)})
	}
	return s.st.AuditAll(es)
}

func setSessionCookie(w http.ResponseWriter, plain string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: plain, Path: "/", MaxAge: maxAge, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
}

// startSession signs u in under a new session id, ending the one the browser
// presented, and answers with the account. how names the login method in the
// audit log, which is written first: no unaudited login. u carries the
// password hash the login was verified with; if it changed since, the login
// fails like a wrong password.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u store.User, how string) {
	if err := s.auditUser(r, u.ID, "auth:login", how); err != nil {
		internal(w, "audit", err)
		return
	}
	old := ""
	if c, err := r.Cookie(sessionCookie); err == nil {
		old = c.Value
	}
	plain, err := s.st.CreateSession(u.ID, u.PasswordHash, old)
	if errors.Is(err, store.ErrNotFound) {
		if err := s.auditUser(r, u.ID, "auth:failed", how+": the password changed meanwhile"); err != nil {
			internal(w, "audit", err)
			return
		}
		wrongPassword(w)
		return
	}
	if err != nil {
		internal(w, "create session", err)
		return
	}
	setSessionCookie(w, plain, int(store.SessionMax.Seconds()))
	s.writeMe(w, u.ID)
}

// authState tells the sign in page what to show. It is public.
func (s *Server) authState(w http.ResponseWriter, _ *http.Request) {
	has, err := s.st.HasUsers()
	if err != nil {
		internal(w, "auth state", err)
		return
	}
	_, _, err = s.st.GitHubOAuth(s.d.Key)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		internal(w, "auth state", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"setup": !has, "github": err == nil && s.GitHub != nil})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	email := normalEmail(in.Email)
	if email == "" {
		writeErr(w, http.StatusUnauthorized, "wrong email or password")
		return
	}
	if !s.loginAccounts.take("account " + email) {
		tooMany(w)
		return
	}
	if u, ok := s.checkPassword(w, r, email, in.Password); ok {
		s.firstFactorDone(w, r, u, "password")
	}
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	x, err := s.readSession(r, false)
	if err == nil {
		err = errors.Join(s.st.EndSession(x.plain), s.auditUser(r, x.UserID, "auth:logout", ""))
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		internal(w, "logout", err)
		return
	}
	setSessionCookie(w, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) me(w http.ResponseWriter, _ *http.Request, x session) { s.writeMe(w, x.UserID) }

func (s *Server) writeMe(w http.ResponseWriter, userID string) {
	u, err := s.st.UserByID(userID)
	if err != nil {
		internal(w, "me", err)
		return
	}
	ms, err := s.st.Memberships(userID)
	if err != nil {
		internal(w, "me", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": u, "teams": ms})
}

// reauth confirms the signed in user's password, and a TOTP code when that
// is on. The session gets a new id,
// so a stolen copy of the old one is signed out rather than elevated.
func (s *Server) reauth(w http.ResponseWriter, r *http.Request, x session) {
	if !s.takeReauth(w, x) {
		return
	}
	var in struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	u, err := s.st.UserByID(x.UserID)
	if err != nil {
		internal(w, "reauth", err)
		return
	}
	if _, ok := s.checkPassword(w, r, u.Email, in.Password); !ok {
		return
	}
	how := "password"
	if u.TOTP {
		if !s.checkTOTP(w, r, u, in.Code) {
			return
		}
		how += "+totp"
	}
	s.finishReauth(w, r, x, how)
}

func (s *Server) finishReauth(w http.ResponseWriter, r *http.Request, x session, how string) {
	if err := s.auditUser(r, x.UserID, "auth:reauth", how); err != nil {
		internal(w, "audit", err)
		return
	}
	plain, err := s.st.ReauthSession(x.plain)
	if errors.Is(err, store.ErrNotFound) { // ended meanwhile
		s.noSession(w, err)
		return
	}
	if err != nil {
		internal(w, "reauth", err)
		return
	}
	setSessionCookie(w, plain, int(time.Until(x.CreatedAt.Add(store.SessionMax)).Seconds()))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request, x session) {
	var in struct {
		Password string `json:"password"`
	}
	if !freshSession(w, x) || !decode(w, r, &in, false) || !validPassword(w, in.Password) {
		return
	}
	hash, err := hashPassword(r.Context(), in.Password)
	if err != nil {
		internal(w, "hash", err)
		return
	}
	if err := s.auditUser(r, x.UserID, "auth:password", ""); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.SetPassword(x.self(), hash); errors.Is(err, store.ErrActor) {
		accessChanged(w)
		return
	} else if err != nil {
		internal(w, "set password", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) endOtherSessions(w http.ResponseWriter, r *http.Request, x session) {
	if err := s.auditUser(r, x.UserID, "auth:logout_others", ""); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.EndOtherSessions(x.UserID, x.plain); err != nil {
		internal(w, "end sessions", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// setupOwner creates the box's first user, owner of the default team, and
// signs it in. It works once, and only with an admin token: an owner can do
// everything, so a token with a list of actions would grant itself more.
func (s *Server) setupOwner(w http.ResponseWriter, r *http.Request, tok store.Token) {
	if _, signedIn := sessionOf(r); !tok.Admin && !signedIn { // a signed in owner gets the 409 below
		writeErr(w, http.StatusForbidden, "needs an admin token (the one hanrel serve hands over)")
		return
	}
	var in struct {
		Email    string `json:"email"`
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	taken := func() { writeErr(w, http.StatusConflict, "this box already has an owner; sign in instead") }
	if has, err := s.st.HasUsers(); err != nil {
		internal(w, "setup", err)
		return
	} else if has {
		taken()
		return
	}
	email := normalEmail(in.Email)
	if email == "" {
		writeErr(w, http.StatusBadRequest, "email: not a valid address")
		return
	}
	if in.Name = strings.TrimSpace(in.Name); !validName(in.Name) {
		writeErr(w, http.StatusBadRequest, "name: 1 to 100 characters")
		return
	}
	if !validPassword(w, in.Password) {
		return
	}
	hash, err := hashPassword(r.Context(), in.Password)
	if err != nil {
		internal(w, "hash", err)
		return
	}
	if err := s.audit(r, tok, "auth:setup", email); err != nil {
		internal(w, "audit", err)
		return
	}
	u, err := s.st.CreateOwner(email, in.Name, hash)
	if errors.Is(err, store.ErrExists) {
		taken()
		return
	}
	if err != nil {
		internal(w, "create owner", err)
		return
	}
	s.startSession(w, r, u, "setup")
}
