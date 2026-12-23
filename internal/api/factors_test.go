package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/descope/virtualwebauthn"
	"github.com/pquerna/otp/totp"
	"golang.org/x/oauth2"

	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
)

func code(t *testing.T, secret string, at time.Time) string {
	t.Helper()
	c, err := totp.GenerateCode(secret, at)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// enableTOTP turns TOTP on for b and returns the secret. The confirming code
// is the previous step's, so the current one is still unused.
func enableTOTP(t *testing.T, b *browser) string {
	t.Helper()
	b.reauth(t)
	w := b.want(t, 200, "POST", "/api/me/totp", "")
	if !strings.HasPrefix(field(t, w, "qr"), "data:image/png;base64,") {
		t.Fatalf("qr: %s", w.Body)
	}
	secret := field(t, w, "secret")
	b.want(t, 400, "POST", "/api/me/totp/confirm", `{"code":"000"}`)
	b.want(t, 204, "POST", "/api/me/totp/confirm", body("code", code(t, secret, time.Now().Add(-30*time.Second))))
	return secret
}

func TestTOTPLogin(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	secret := enableTOTP(t, own)
	raw, _ := os.ReadFile(filepath.Join(f.d.DataDir, "hanrel.db"))
	wal, _ := os.ReadFile(filepath.Join(f.d.DataDir, "hanrel.db-wal"))
	if strings.Contains(string(raw)+string(wal), secret) {
		t.Fatal("plaintext TOTP secret in the database")
	}

	b := f.browser()
	if w := b.want(t, 200, "POST", "/api/auth/login", loginBody(ownerEmail, goodPass)); !strings.Contains(w.Body.String(), `"totp":true`) || strings.Contains(w.Body.String(), "email") {
		t.Fatal(w.Body)
	}
	if b.cookie != "" {
		t.Fatal("the password alone started a session")
	}
	b.want(t, 401, "GET", "/api/me", "")
	f.browser().want(t, 400, "POST", "/api/auth/login/totp", body("code", code(t, secret, time.Now()))) // another browser
	b.want(t, 401, "POST", "/api/auth/login/totp", `{"code":"000000"}`)
	good := body("code", code(t, secret, time.Now()))
	b.want(t, 200, "POST", "/api/auth/login/totp", good)
	b.want(t, 200, "GET", "/api/me", "")

	// A code works once.
	b2 := f.browser()
	b2.want(t, 200, "POST", "/api/auth/login", loginBody(ownerEmail, goodPass))
	b2.want(t, 401, "POST", "/api/auth/login/totp", good)

	// Re-auth needs both too.
	if w := b.want(t, 401, "POST", "/api/auth/reauth", `{"password":"`+goodPass+`"}`); !strings.Contains(w.Body.String(), `"code":"totp"`) {
		t.Fatal(w.Body)
	}
	b.want(t, 204, "POST", "/api/auth/reauth", body("password", goodPass, "code", code(t, secret, time.Now().Add(30*time.Second))))
	b.want(t, 409, "POST", "/api/me/totp", "")
	b.want(t, 204, "DELETE", "/api/me/totp", "")
	f.browser().want(t, 200, "POST", "/api/auth/login", loginBody(ownerEmail, goodPass))
}

func TestTOTPGuessesLimited(t *testing.T) {
	f := setup(t)
	enableTOTP(t, f.setupOwner(t))
	guesses, ip := 0, 0
	for range 6 {
		b := f.browser()
		b.ip = "198.51.100." + string(rune('1'+ip%9)) + ":1"
		ip++
		if b.do(t, "POST", "/api/auth/login", loginBody(ownerEmail, goodPass)).Code != 200 {
			break
		}
		for range 7 {
			switch c := b.do(t, "POST", "/api/auth/login/totp", `{"code":"000000"}`).Code; c {
			case 401:
				guesses++
			case 400: // five wrong codes end the flow
			case 429:
				if guesses > 11 {
					t.Fatalf("%d guesses", guesses)
				}
				return
			default:
				t.Fatal(c)
			}
		}
	}
	t.Fatalf("%d guesses, never limited", guesses)
}

type key struct {
	auth virtualwebauthn.Authenticator
	cred virtualwebauthn.Credential
	rp   virtualwebauthn.RelyingParty
}

func addPasskey(t *testing.T, b *browser) *key {
	t.Helper()
	b.reauth(t)
	k := &key{
		auth: virtualwebauthn.NewAuthenticator(), cred: virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2),
		rp: virtualwebauthn.RelyingParty{Name: "hanrel", ID: "api.example.test", Origin: apiOrigin},
	}
	opts, err := virtualwebauthn.ParseAttestationOptions(b.want(t, 200, "POST", "/api/me/passkeys/begin", "").Body.String())
	if err != nil {
		t.Fatal(err)
	}
	k.auth.Options.UserHandle = []byte(opts.UserID)
	resp := virtualwebauthn.CreateAttestationResponse(k.rp, k.auth, k.cred, *opts)
	b.want(t, 204, "POST", "/api/me/passkeys", `{"name":"Laptop","credential":`+resp+`}`)
	b.want(t, 400, "POST", "/api/me/passkeys", `{"name":"Again","credential":`+resp+`}`) // the challenge is spent
	return k
}

func (k *key) assert(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	opts, err := virtualwebauthn.ParseAssertionOptions(w.Body.String())
	if err != nil {
		t.Fatal(err)
	}
	return virtualwebauthn.CreateAssertionResponse(k.rp, k.auth, k.cred, *opts)
}

func TestPasskeyLogin(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	k := addPasskey(t, own)
	enableTOTP(t, own) // a verified passkey does not ask for a code
	begin := func(b *browser) string { return k.assert(t, b.want(t, 200, "POST", "/api/auth/passkey/begin", "")) }

	b := f.browser()
	k.cred.Counter = 5
	resp := begin(b)
	f.browser().want(t, 400, "POST", "/api/auth/passkey", resp) // not the browser that started it
	b.want(t, 200, "POST", "/api/auth/passkey", resp)
	b.want(t, 200, "GET", "/api/me", "")
	b.want(t, 400, "POST", "/api/auth/passkey", resp) // replay

	fails := func(name string, change func(*key)) {
		x := *k
		change(&x)
		b := f.browser()
		b.want(t, 401, "POST", "/api/auth/passkey", x.assert(t, b.want(t, 200, "POST", "/api/auth/passkey/begin", "")))
		if b.cookie != "" {
			t.Errorf("%s: signed in", name)
		}
	}
	fails("no user verification", func(k *key) { k.cred.Counter, k.auth.Options.UserNotVerified = 6, true })
	fails("other origin", func(k *key) { k.cred.Counter, k.rp.Origin = 7, "https://alpha.example.test" })
	fails("other rp", func(k *key) { k.cred.Counter, k.rp.ID = 8, "alpha.example.test" })
	fails("cloned", func(k *key) { k.cred.Counter = 3 })
	fails("unknown key", func(k *key) { k.cred = virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2) })
	fails("unknown user", func(k *key) { k.auth.Options.UserHandle = []byte("u_nobody") })

	// Listed, and removable, by its owner only.
	w := b.want(t, 200, "GET", "/api/me/passkeys", "")
	var ps []store.Passkey
	if err := json.Unmarshal(w.Body.Bytes(), &ps); err != nil || len(ps) != 1 || ps[0].Name != "Laptop" || ps[0].UsedAt == nil || strings.Contains(w.Body.String(), "publicKey") {
		t.Fatalf("%s %v", w.Body, err)
	}
	m := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	m.reauth(t)
	m.want(t, 404, "DELETE", "/api/me/passkeys/"+ps[0].ID, "")
	k.cred.Counter = 20
	b.want(t, 204, "POST", "/api/auth/reauth/passkey", k.assert(t, b.want(t, 200, "POST", "/api/auth/reauth/passkey/begin", "")))
	b.want(t, 204, "DELETE", "/api/me/passkeys/"+ps[0].ID, "")
	k.cred.Counter = 30
	x := f.browser()
	x.want(t, 401, "POST", "/api/auth/passkey", begin(x))
}

// Someone else's passkey is no re-auth, even with the victim's session.
func TestPasskeyReauthIsPerUser(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	addPasskey(t, own)
	m := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	m.want(t, 409, "POST", "/api/auth/reauth/passkey/begin", "")
	mk := addPasskey(t, m)
	mk.cred.Counter = 9
	own.want(t, 401, "POST", "/api/auth/reauth/passkey", mk.assert(t, own.want(t, 200, "POST", "/api/auth/reauth/passkey/begin", "")))
}

func TestPasskeyNeedsHostName(t *testing.T) {
	f := setup(t)
	b := f.browser()
	b.host, b.origin = "127.0.0.1:7070", "http://127.0.0.1:7070"
	if w := b.want(t, 400, "POST", "/api/auth/passkey/begin", ""); !strings.Contains(w.Body.String(), "http://localhost:7070") {
		t.Fatal(w.Body)
	}
	b.host, b.origin = "localhost:7070", "http://localhost:7070"
	b.want(t, 200, "POST", "/api/auth/passkey/begin", "")
}

func TestFactorRoutesNeedReauth(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	for _, rt := range []route{
		{"POST", "/api/me/totp", ""}, {"POST", "/api/me/totp/confirm", `{"code":"1"}`}, {"DELETE", "/api/me/totp", ""},
		{"POST", "/api/me/passkeys/begin", ""}, {"POST", "/api/me/passkeys", `{}`}, {"DELETE", "/api/me/passkeys/x", ""},
		{"POST", "/api/me/github/begin", ""}, {"DELETE", "/api/me/github", ""},
	} {
		if w := own.want(t, 403, rt.method, rt.path, rt.body); !strings.Contains(w.Body.String(), `"code":"reauth"`) {
			t.Errorf("%s %s: %s", rt.method, rt.path, w.Body)
		}
		if w := f.req(t, rt.method, rt.path, f.tokA, rt.body); w.Code != 403 {
			t.Errorf("%s %s with a token: %d", rt.method, rt.path, w.Code)
		}
	}
}

func oauthChallenge(verifier string) string { return oauth2.S256ChallengeFromVerifier(verifier) }

// oauthGitHub is GitHub's authorize and token endpoints for one user. It
// checks the client secret and the PKCE verifier against the challenge.
type oauthGitHub struct {
	id        int64
	challenge string
	codes     map[string]bool
}

func (g *oauthGitHub) serve(t *testing.T, f fixture) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("client_secret") != "oauth-secret" || oauthChallenge(r.Form.Get("code_verifier")) != g.challenge || !g.codes[r.Form.Get("code")] || r.Form.Get("redirect_uri") != apiOrigin+"/auth/github" {
			_, _ = w.Write([]byte(`{"error":"bad_verification_code","error_description":"leaky detail"}`))
			return
		}
		delete(g.codes, r.Form.Get("code"))
		_, _ = w.Write([]byte(`{"access_token":"ghu_x","token_type":"bearer"}`))
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ghu_x" {
			w.WriteHeader(401)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": g.id, "login": "octo", "email": ownerEmail})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.s.GitHub, f.s.GitHubWeb = &github.Client{BaseURL: srv.URL}, srv.URL
	if err := f.st.SaveGitHubApp(f.d.Key, github.Conversion{ID: 1, Slug: "s", ClientID: "cid", ClientSecret: "oauth-secret", WebhookSecret: "w", PEM: "p"}); err != nil {
		t.Fatal(err)
	}
}

// authorize plays the user approving at GitHub.
func (g *oauthGitHub) authorize(t *testing.T, w *httptest.ResponseRecorder) (code, state string) {
	t.Helper()
	u, err := url.Parse(field(t, w, "url"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("client_id") != "cid" || q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != apiOrigin+"/auth/github" || len(q.Get("state")) != 64 {
		t.Fatalf("authorize url %s", u)
	}
	g.challenge, g.codes = q.Get("code_challenge"), map[string]bool{"c0de": true}
	return "c0de", q.Get("state")
}

func TestGitHubLogin(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	own.want(t, 503, "POST", "/api/auth/github/begin", "")
	g := &oauthGitHub{id: 42}
	g.serve(t, f)
	if w := own.want(t, 200, "GET", "/api/auth/state", ""); !strings.Contains(w.Body.String(), `"github":true`) {
		t.Fatal(w.Body)
	}
	finish := func(b *browser, want int) {
		t.Helper()
		c, st := g.authorize(t, b.want(t, 200, "POST", "/api/auth/github/begin", ""))
		b.want(t, want, "POST", "/api/auth/github", body("code", c, "state", st))
	}
	// Not linked: the matching email changes nothing, and no user appears.
	x := f.browser()
	finish(x, 401)

	own.reauth(t)
	c, st := g.authorize(t, own.want(t, 200, "POST", "/api/me/github/begin", ""))
	x.flow = own.flow // a stolen or planted flow cookie is no use to another user
	m := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	mFlow := *m
	c2, st2 := g.authorize(t, own.want(t, 200, "POST", "/api/me/github/begin", ""))
	mFlow.flow = own.flow
	mFlow.want(t, 400, "POST", "/api/me/github", body("code", c2, "state", st2))
	own.want(t, 400, "POST", "/api/me/github", body("code", c, "state", st)) // replaced by the second begin
	c, st = g.authorize(t, own.want(t, 200, "POST", "/api/me/github/begin", ""))
	own.want(t, 204, "POST", "/api/me/github", body("code", c, "state", st))

	b := f.browser()
	finish(b, 200)
	if w := b.want(t, 200, "GET", "/api/me", ""); !strings.Contains(w.Body.String(), `"githubLogin":"octo"`) {
		t.Fatal(w.Body)
	}
	// Forged state, and a code GitHub refuses.
	b = f.browser()
	c, _ = g.authorize(t, b.want(t, 200, "POST", "/api/auth/github/begin", ""))
	b.want(t, 400, "POST", "/api/auth/github", body("code", c, "state", strings.Repeat("0", 64)))
	_, st = g.authorize(t, b.want(t, 200, "POST", "/api/auth/github/begin", ""))
	if w := b.want(t, 502, "POST", "/api/auth/github", body("code", "other", "state", st)); strings.Contains(w.Body.String(), "leaky") {
		t.Fatal(w.Body)
	}
	// Another GitHub account is another person.
	g.id = 43
	finish(f.browser(), 401)
	g.id = 42
	// With TOTP on, GitHub is only the first factor.
	enableTOTP(t, own)
	b = f.browser()
	finish(b, 200)
	b.want(t, 401, "GET", "/api/me", "")
	if b.cookie != "" {
		t.Fatal("GitHub skipped TOTP")
	}
}

// A login waiting for its code is void once the password changed.
func TestTOTPLoginRacesPasswordChange(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	secret := enableTOTP(t, own)
	b := f.browser()
	b.want(t, 200, "POST", "/api/auth/login", loginBody(ownerEmail, goodPass))
	own.want(t, 204, "PUT", "/api/me/password", `{"password":"another good password"}`)
	b.want(t, 401, "POST", "/api/auth/login/totp", body("code", code(t, secret, time.Now())))
	if b.cookie != "" {
		t.Fatal("the old password still got a session")
	}
}
