package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image/png"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"golang.org/x/oauth2"

	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

func (s *Server) factorRoutes() {
	s.public("POST /api/auth/login/totp", s.loginTOTP)
	s.account("POST /api/me/totp", s.beginTOTP)
	s.account("POST /api/me/totp/confirm", s.confirmTOTP)
	s.account("DELETE /api/me/totp", s.disableTOTP)

	s.public("POST /api/auth/passkey/begin", s.beginPasskeyLogin)
	s.public("POST /api/auth/passkey", s.passkeyLogin)
	s.account("POST /api/auth/reauth/passkey/begin", s.beginPasskeyReauth)
	s.account("POST /api/auth/reauth/passkey", s.passkeyReauth)
	s.account("GET /api/me/passkeys", s.listPasskeys)
	s.account("POST /api/me/passkeys/begin", s.beginPasskey)
	s.account("POST /api/me/passkeys", s.addPasskey)
	s.account("DELETE /api/me/passkeys/{id}", s.deletePasskey)

	s.public("POST /api/auth/github/begin", s.beginGitHubLogin)
	s.public("POST /api/auth/github", s.githubLogin)
	s.account("POST /api/me/github/begin", s.beginGitHubLink)
	s.account("POST /api/me/github", s.linkGitHubAccount)
	s.account("DELETE /api/me/github", s.unlinkGitHubAccount)
}

// ---- flows ----

// flow is a sign in or enrolment waiting for its next step. The browser
// holds only its random id, in a cookie as strict as the session's.
type flow struct {
	id     string
	kind   string
	userID string
	how    string // the login method so far
	// password is the hash the first factor was checked against: if it
	// changes before the code arrives, the login is void (CreateSession).
	password string
	tries    int
	expires  time.Time

	secret   string // TOTP enrolment
	webauthn webauthn.SessionData
	state    string // GitHub
	verifier string
	redirect string
}

const (
	flowCookie = "__Host-hanrel_flow"
	flowTTL    = 5 * time.Minute
	maxFlows   = 10000

	flowTOTP       = "totp"
	flowTOTPSetup  = "totp-setup"
	flowPasskey    = "passkey"
	flowPasskeyAdd = "passkey-add"
	flowReauth     = "reauth"
	flowGitHub     = "github"
	flowGitHubLink = "github-link"
)

// flows keeps started flows in memory: they last minutes, and a restart only
// means starting again.
// ponytail: when full, the oldest is found by a scan; an LRU list if hot.
type flows struct {
	mu sync.Mutex
	m  map[string]flow
}

func (f *flows) put(x flow) string {
	raw := make([]byte, 32)
	rand.Read(raw)
	x.id = hex.EncodeToString(raw)
	f.restore(x)
	return x.id
}

// restore puts back a taken flow, with its id and deadline, for a retry.
func (f *flows) restore(x flow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.m == nil {
		f.m = map[string]flow{}
	}
	if len(f.m) >= maxFlows {
		oldest := ""
		for k, v := range f.m {
			if oldest == "" || v.expires.Before(f.m[oldest].expires) {
				oldest = k
			}
		}
		delete(f.m, oldest)
	}
	f.m[x.id] = x
}

// take removes and returns a flow, so each is used once even by racing requests.
func (f *flows) take(id, kind string) (flow, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x, ok := f.m[id]
	if !ok || x.kind != kind {
		return flow{}, false
	}
	delete(f.m, id)
	return x, time.Now().Before(x.expires)
}

func (s *Server) startFlow(w http.ResponseWriter, x flow) {
	x.expires = time.Now().Add(flowTTL)
	http.SetCookie(w, &http.Cookie{Name: flowCookie, Value: s.flows.put(x), Path: "/", MaxAge: int(flowTTL.Seconds()), HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
}

// takeFlow ends the browser's flow of a kind. For a signed in user's flow,
// userID must match the one that started it.
func (s *Server) takeFlow(w http.ResponseWriter, r *http.Request, kind, userID string) (flow, bool) {
	c, err := r.Cookie(flowCookie)
	if err == nil {
		if x, ok := s.flows.take(c.Value, kind); ok && (userID == "" || x.userID == userID) {
			return x, true
		}
	}
	writeErr(w, http.StatusBadRequest, "this took too long or was started in another window; start again")
	return flow{}, false
}

// ---- TOTP ----

// firstFactorDone signs u in, or asks for a TOTP code first when u has TOTP
// on. Passkeys do not come through here: a passkey with user verification is
// two factors already.
func (s *Server) firstFactorDone(w http.ResponseWriter, r *http.Request, u store.User, how string) {
	if !u.TOTP {
		s.startSession(w, r, u, how)
		return
	}
	s.startFlow(w, flow{kind: flowTOTP, userID: u.ID, how: how, password: u.PasswordHash})
	writeJSON(w, http.StatusOK, map[string]bool{"totp": true})
}

const totpPeriod = 30

// matchTOTP returns the time step code belongs to: the current one or a
// neighbour, for clocks that are a little off.
func matchTOTP(secret, code string, now time.Time) (int64, bool) {
	for _, off := range []int64{0, -1, 1} {
		t := now.Add(time.Duration(off*totpPeriod) * time.Second)
		ok, err := totp.ValidateCustom(code, secret, t, totp.ValidateOpts{Period: totpPeriod, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
		if err == nil && ok {
			return t.Unix() / totpPeriod, true
		}
	}
	return 0, false
}

// checkTOTP verifies u's code, once per code, after counting the attempt. It
// writes the error response and returns false otherwise.
func (s *Server) checkTOTP(w http.ResponseWriter, r *http.Request, u store.User, code string) bool {
	if !s.totpTries.take("user " + u.ID) {
		writeErr(w, http.StatusTooManyRequests, "too many codes; try again in a few minutes")
		return false
	}
	secret, err := secrets.Open(s.d.Key, u.TOTPSecret)
	if err != nil {
		internal(w, "totp", err)
		return false
	}
	step, ok := matchTOTP(string(secret), code, time.Now())
	if ok {
		if ok, err = s.st.UseTOTPStep(u.ID, step); err != nil {
			internal(w, "totp", err)
			return false
		}
	}
	if ok {
		return true
	}
	if err := s.auditUser(r, u.ID, "auth:failed", "totp"); err != nil {
		internal(w, "audit", err)
		return false
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "wrong or already used code", "code": "totp"})
	return false
}

func (s *Server) loginTOTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	x, ok := s.takeFlow(w, r, flowTOTP, "")
	if !ok {
		return
	}
	u, err := s.st.UserByID(x.userID)
	if err != nil {
		internal(w, "totp", err)
		return
	}
	if !u.TOTP { // reset or turned off since the password step
		writeErr(w, http.StatusBadRequest, "sign in again")
		return
	}
	if !s.checkTOTP(w, r, u, in.Code) {
		if x.tries++; x.tries < 5 {
			s.flows.restore(x)
		}
		return
	}
	u.PasswordHash = x.password // not the current one
	s.startSession(w, r, u, x.how+"+totp")
}

// beginTOTP makes a secret and shows it once, as text and a QR code. Nothing
// is stored until a code proves the app has it.
func (s *Server) beginTOTP(w http.ResponseWriter, r *http.Request, x session) {
	if !freshSession(w, x) {
		return
	}
	u, err := s.st.UserByID(x.UserID)
	if err != nil {
		internal(w, "totp", err)
		return
	}
	if u.TOTP {
		writeErr(w, http.StatusConflict, "an authenticator app is already set up; remove it first")
		return
	}
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "hanrel " + s.d.BaseDomain, AccountName: u.Email})
	if err != nil {
		internal(w, "totp", err)
		return
	}
	img, err := key.Image(240, 240)
	if err != nil {
		internal(w, "totp", err)
		return
	}
	var qr bytes.Buffer
	if err := png.Encode(&qr, img); err != nil {
		internal(w, "totp", err)
		return
	}
	s.startFlow(w, flow{kind: flowTOTPSetup, userID: u.ID, secret: key.Secret()})
	writeJSON(w, http.StatusOK, map[string]string{"secret": key.Secret(), "qr": "data:image/png;base64," + base64.StdEncoding.EncodeToString(qr.Bytes())})
}

func (s *Server) confirmTOTP(w http.ResponseWriter, r *http.Request, x session) {
	var in struct {
		Code string `json:"code"`
	}
	if !freshSession(w, x) || !decode(w, r, &in, false) {
		return
	}
	f, ok := s.takeFlow(w, r, flowTOTPSetup, x.UserID)
	if !ok {
		return
	}
	step, ok := matchTOTP(f.secret, in.Code, time.Now())
	if !ok {
		s.flows.restore(f) // a typo should not need a new QR code
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "that code does not match; check the app and try the next one", "code": "totp"})
		return
	}
	sealed, err := secrets.Seal(s.d.Key, []byte(f.secret))
	if err != nil {
		internal(w, "seal", err)
		return
	}
	if !s.accountChange(w, r, x, "auth:totp_on", "", func() error { return s.st.SetTOTP(x.self(), sealed, step) }) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) disableTOTP(w http.ResponseWriter, r *http.Request, x session) {
	if freshSession(w, x) && s.accountChange(w, r, x, "auth:totp_off", "", func() error { return s.st.SetTOTP(x.self(), nil, 0) }) {
		w.WriteHeader(http.StatusNoContent)
	}
}

// accountChange audits a change to the user's own account, then makes it.
func (s *Server) accountChange(w http.ResponseWriter, r *http.Request, x session, action, target string, change func() error) bool {
	if err := s.auditUser(r, x.UserID, action, target); err != nil {
		internal(w, "audit", err)
		return false
	}
	switch err := change(); {
	case errors.Is(err, store.ErrActor):
		accessChanged(w)
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrExists):
		writeErr(w, http.StatusConflict, "already in use")
	case err != nil:
		internal(w, action, err)
	default:
		return true
	}
	return false
}

// ---- passkeys ----

// webauthnUser is a user as the WebAuthn library sees one. The user handle
// is our random user id, which says nothing about the person.
type webauthnUser struct {
	store.User
	creds []webauthn.Credential
}

func (u webauthnUser) WebAuthnID() []byte                         { return []byte(u.ID) }
func (u webauthnUser) WebAuthnName() string                       { return u.Email }
func (u webauthnUser) WebAuthnDisplayName() string                { return u.Name }
func (u webauthnUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

func (s *Server) webauthnUser(id string) (webauthnUser, error) {
	u, err := s.st.UserByID(id)
	if err != nil {
		return webauthnUser{}, err
	}
	ps, err := s.st.Passkeys(id)
	if err != nil {
		return webauthnUser{}, err
	}
	out := webauthnUser{User: u}
	for _, p := range ps {
		var c webauthn.Credential
		if err := json.Unmarshal(p.Credential, &c); err != nil {
			return webauthnUser{}, errors.New("stored passkey is not valid JSON")
		}
		out.creds = append(out.creds, c)
	}
	return out, nil
}

// relyingParty is the WebAuthn configuration for the host of r, which
// origin has checked is ours. A passkey is bound to that host.
func (s *Server) relyingParty(w http.ResponseWriter, r *http.Request) (*webauthn.WebAuthn, bool) {
	o := s.origin(r)
	u, err := url.Parse(o)
	if err != nil || o == "" {
		writeErr(w, http.StatusBadRequest, "passkeys do not work on this address")
		return nil, false
	}
	if _, err := netip.ParseAddr(u.Hostname()); err == nil {
		_, port, _ := net.SplitHostPort(u.Host)
		writeErr(w, http.StatusBadRequest, "passkeys need a host name, not an IP address; open http://localhost:"+port)
		return nil, false
	}
	rp, err := webauthn.New(&webauthn.Config{
		RPID: u.Hostname(), RPDisplayName: "hanrel " + s.d.BaseDomain, RPOrigins: []string{o},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey: protocol.ResidentKeyRequirementRequired, RequireResidentKey: protocol.ResidentKeyRequired(), UserVerification: protocol.VerificationRequired,
		},
		AttestationPreference: protocol.PreferNoAttestation,
	})
	if err != nil {
		internal(w, "webauthn", err)
		return nil, false
	}
	return rp, true
}

func (s *Server) listPasskeys(w http.ResponseWriter, _ *http.Request, x session) {
	ps, err := s.st.Passkeys(x.UserID)
	if err != nil {
		internal(w, "passkeys", err)
		return
	}
	writeJSON(w, http.StatusOK, ps)
}

func (s *Server) beginPasskey(w http.ResponseWriter, r *http.Request, x session) {
	if !freshSession(w, x) {
		return
	}
	rp, ok := s.relyingParty(w, r)
	if !ok {
		return
	}
	u, err := s.webauthnUser(x.UserID)
	if err != nil {
		internal(w, "passkeys", err)
		return
	}
	opts, sess, err := rp.BeginRegistration(u, webauthn.WithExclusions(webauthn.Credentials(u.creds).CredentialDescriptors()))
	if err != nil {
		internal(w, "webauthn", err)
		return
	}
	s.startFlow(w, flow{kind: flowPasskeyAdd, userID: x.UserID, webauthn: *sess})
	writeJSON(w, http.StatusOK, opts)
}

func (s *Server) addPasskey(w http.ResponseWriter, r *http.Request, x session) {
	var in struct {
		Name       string          `json:"name"`
		Credential json.RawMessage `json:"credential"`
	}
	if !freshSession(w, x) || !decode(w, r, &in, false) {
		return
	}
	if in.Name = strings.TrimSpace(in.Name); !validName(in.Name) {
		writeErr(w, http.StatusBadRequest, "name: 1 to 100 characters")
		return
	}
	f, ok := s.takeFlow(w, r, flowPasskeyAdd, x.UserID)
	if !ok {
		return
	}
	rp, ok := s.relyingParty(w, r)
	if !ok {
		return
	}
	u, err := s.webauthnUser(x.UserID)
	if err != nil {
		internal(w, "passkeys", err)
		return
	}
	var cred *webauthn.Credential
	parsed, err := protocol.ParseCredentialCreationResponseBytes(in.Credential)
	if err == nil {
		cred, err = rp.CreateCredential(u, f.webauthn, parsed)
	}
	if err != nil {
		slog.Warn("passkey registration refused", "user", u.ID, "err", err)
		writeErr(w, http.StatusBadRequest, "the passkey was not accepted; try again")
		return
	}
	raw, err := json.Marshal(cred)
	if err != nil {
		internal(w, "passkeys", err)
		return
	}
	if s.accountChange(w, r, x, "auth:passkey_add", in.Name, func() error { return s.st.AddPasskey(x.self(), in.Name, cred.ID, raw) }) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) deletePasskey(w http.ResponseWriter, r *http.Request, x session) {
	id := r.PathValue("id")
	if freshSession(w, x) && s.accountChange(w, r, x, "auth:passkey_remove", id, func() error { return s.st.DeletePasskey(x.self(), id) }) {
		w.WriteHeader(http.StatusNoContent)
	}
}

// beginPasskeyLogin starts a login that names no account: the passkey says
// whose it is.
func (s *Server) beginPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.relyingParty(w, r)
	if !ok {
		return
	}
	opts, sess, err := rp.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		internal(w, "webauthn", err)
		return
	}
	s.startFlow(w, flow{kind: flowPasskey, webauthn: *sess})
	writeJSON(w, http.StatusOK, opts)
}

func (s *Server) passkeyLogin(w http.ResponseWriter, r *http.Request) {
	if u, ok := s.checkPasskey(w, r, flowPasskey, ""); ok {
		s.startSession(w, r, u.User, "passkey")
	}
}

func (s *Server) beginPasskeyReauth(w http.ResponseWriter, r *http.Request, x session) {
	rp, ok := s.relyingParty(w, r)
	if !ok {
		return
	}
	u, err := s.webauthnUser(x.UserID)
	if err != nil {
		internal(w, "passkeys", err)
		return
	}
	if len(u.creds) == 0 {
		writeErr(w, http.StatusConflict, "you have no passkey; use your password")
		return
	}
	opts, sess, err := rp.BeginLogin(u, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		internal(w, "webauthn", err)
		return
	}
	s.startFlow(w, flow{kind: flowReauth, userID: x.UserID, webauthn: *sess})
	writeJSON(w, http.StatusOK, opts)
}

func (s *Server) passkeyReauth(w http.ResponseWriter, r *http.Request, x session) {
	if s.takeReauth(w, x) {
		if _, ok := s.checkPasskey(w, r, flowReauth, x.UserID); ok {
			s.finishReauth(w, r, x, "passkey")
		}
	}
}

// checkPasskey verifies the assertion in the body against the browser's flow:
// for userID when given, else for whoever the passkey belongs to.
func (s *Server) checkPasskey(w http.ResponseWriter, r *http.Request, kind, userID string) (webauthnUser, bool) {
	none := webauthnUser{}
	var raw json.RawMessage
	if !decode(w, r, &raw, false) {
		return none, false
	}
	f, ok := s.takeFlow(w, r, kind, userID)
	if !ok {
		return none, false
	}
	rp, ok := s.relyingParty(w, r)
	if !ok {
		return none, false
	}
	var u webauthnUser
	var cred *webauthn.Credential
	parsed, err := protocol.ParseCredentialRequestResponseBytes(raw)
	if err == nil {
		if userID != "" {
			if u, err = s.webauthnUser(userID); err == nil {
				cred, err = rp.ValidateLogin(u, f.webauthn, parsed)
			}
		} else {
			_, cred, err = rp.ValidatePasskeyLogin(func(_, handle []byte) (webauthn.User, error) {
				var err error
				u, err = s.webauthnUser(string(handle))
				return u, err
			}, f.webauthn, parsed)
		}
	}
	if err == nil && cred.Authenticator.CloneWarning {
		err = errors.New("sign counter went backwards: the passkey may be cloned")
	}
	if err != nil {
		slog.Warn("passkey refused", "ip", remoteIP(r), "err", err)
		if u.ID != "" {
			if err := s.auditUser(r, u.ID, "auth:failed", "passkey"); err != nil {
				internal(w, "audit", err)
				return none, false
			}
		}
		writeErr(w, http.StatusUnauthorized, "that passkey was not accepted")
		return none, false
	}
	saved, err := json.Marshal(cred)
	if err == nil {
		err = s.st.UsePasskey(u.ID, cred.ID, saved)
	}
	if err != nil {
		internal(w, "passkeys", err)
		return none, false
	}
	return u, true
}

// ---- GitHub ----

// githubCallback is the dashboard page GitHub sends the browser back to. The
// page posts the code to the API itself, so every cookie can stay
// SameSite=Strict and the exchange is a same origin request.
const githubCallback = "/auth/github"

func (s *Server) oauth(w http.ResponseWriter) (*oauth2.Config, bool) {
	if s.GitHub == nil {
		writeErr(w, http.StatusServiceUnavailable, "GitHub is not configured on this server")
		return nil, false
	}
	id, secret, err := s.st.GitHubOAuth(s.d.Key)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusConflict, "GitHub is not connected to this box yet")
		return nil, false
	}
	if err != nil {
		internal(w, "github app", err)
		return nil, false
	}
	return &oauth2.Config{ClientID: id, ClientSecret: secret, Endpoint: oauth2.Endpoint{
		AuthURL: s.GitHubWeb + "/login/oauth/authorize", TokenURL: s.GitHubWeb + "/login/oauth/access_token", AuthStyle: oauth2.AuthStyleInParams,
	}}, true
}

func (s *Server) beginGitHub(w http.ResponseWriter, r *http.Request, kind, userID string) {
	c, ok := s.oauth(w)
	if !ok {
		return
	}
	raw := make([]byte, 32)
	rand.Read(raw)
	f := flow{kind: kind, userID: userID, state: hex.EncodeToString(raw), verifier: oauth2.GenerateVerifier(), redirect: s.origin(r) + githubCallback}
	c.RedirectURL = f.redirect
	s.startFlow(w, f)
	writeJSON(w, http.StatusOK, map[string]string{"url": c.AuthCodeURL(f.state, oauth2.S256ChallengeOption(f.verifier))})
}

// finishGitHub exchanges the code GitHub handed the browser and returns the
// GitHub account. The user token is used for that one read and dropped.
func (s *Server) finishGitHub(w http.ResponseWriter, r *http.Request, kind, userID string) (id int64, login string, ok bool) {
	var in struct {
		Code  string `json:"code"`
		State string `json:"state"`
	}
	if !decode(w, r, &in, false) {
		return 0, "", false
	}
	f, ok := s.takeFlow(w, r, kind, userID)
	if !ok {
		return 0, "", false
	}
	if in.State != f.state || !printable(in.Code, 256) {
		writeErr(w, http.StatusBadRequest, "GitHub's answer does not belong to this sign in; start again")
		return 0, "", false
	}
	c, ok := s.oauth(w)
	if !ok {
		return 0, "", false
	}
	c.RedirectURL = f.redirect
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if s.GitHub.HTTP != nil {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, s.GitHub.HTTP)
	}
	failed := func(step string, err error) {
		// Never the raw error: the library's can quote GitHub's response body.
		code := "request failed"
		if re, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
			code = re.ErrorCode
		}
		slog.Warn("github sign in", "step", step, "err", code)
		writeErr(w, http.StatusBadGateway, "GitHub did not confirm the sign in; try again")
	}
	tok, err := c.Exchange(ctx, in.Code, oauth2.VerifierOption(f.verifier))
	if err != nil {
		failed("exchange", err)
		return 0, "", false
	}
	gh := &github.Client{BaseURL: s.GitHub.BaseURL, HTTP: s.GitHub.HTTP}
	if id, login, err = gh.User(ctx, tok.AccessToken); err != nil {
		failed("user", err)
		return 0, "", false
	}
	return id, login, true
}

func (s *Server) beginGitHubLogin(w http.ResponseWriter, r *http.Request) {
	s.beginGitHub(w, r, flowGitHub, "")
}

// githubLogin signs in the user who linked this GitHub account. It never
// creates a user and never matches by email or login name.
func (s *Server) githubLogin(w http.ResponseWriter, r *http.Request) {
	id, _, ok := s.finishGitHub(w, r, flowGitHub, "")
	if !ok {
		return
	}
	u, err := s.st.UserByGitHub(id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusUnauthorized, "no account here is linked to that GitHub user; sign in another way and link it in your settings")
		return
	}
	if err != nil {
		internal(w, "github login", err)
		return
	}
	s.firstFactorDone(w, r, u, "github")
}

func (s *Server) beginGitHubLink(w http.ResponseWriter, r *http.Request, x session) {
	if freshSession(w, x) {
		s.beginGitHub(w, r, flowGitHubLink, x.UserID)
	}
}

// linkGitHubAccount finishes a link. The re-auth was checked when it began;
// the flow is bound to this browser and user.
func (s *Server) linkGitHubAccount(w http.ResponseWriter, r *http.Request, x session) {
	id, login, ok := s.finishGitHub(w, r, flowGitHubLink, x.UserID)
	if !ok {
		return
	}
	if s.accountChange(w, r, x, "auth:github_link", login, func() error { return s.st.SetGitHub(x.self(), id, login) }) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) unlinkGitHubAccount(w http.ResponseWriter, r *http.Request, x session) {
	if freshSession(w, x) && s.accountChange(w, r, x, "auth:github_unlink", "", func() error { return s.st.SetGitHub(x.self(), 0, "") }) {
		w.WriteHeader(http.StatusNoContent)
	}
}
