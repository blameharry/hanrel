# hanrel phase 9, first half: auth and the dashboard

Spec: `docs/superpowers/specs/2026-12-21-hanrel-design.md`. Rules: `SECURITY-RULES.md`.
UI for databases, sleep and the new service types comes after those phases land.

## Pull requests (stacked)

1. **Auth core.** Users, team roles, argon2id passwords, cookie sessions, origin based CSRF protection, auth rate limits, owner creation at first run, re-auth, and the admin token fix.
2. **Teams.** Teams, members, invites, account resets, tokens tied to their creator, token list, env key list, delete and reveal.
3. **Second factors and other logins.** TOTP, passkeys, GitHub login.
4. **Dashboard.** The API it still lacks (repo picker, deploy timing, preview links), then the React SPA embedded in the binary, with npm audit, build and tests in CI.

Every PR leaves the product working. New code goes in new files; `store.go`, `api.go`, `serve.go`, `schema.sql` and `main.go` get small additive edits.

## How a request is authenticated

- `Authorization: Bearer`: an API token, as today.
- `__Host-hanrel_session` cookie: a browser session. The server turns it into the same principal a token gives (team, actions, expiry), with the user's id as the audit actor, so every existing handler and its team checks apply unchanged.
- Only the routes in the public mux (login, invite and reset acceptance, the state probe) need neither.

## Decisions, and the cost if wrong

| Decision | Why | Cost if wrong |
|---|---|---|
| The dashboard and API share one origin, `api.<base-domain>` (or loopback without TLS) | `__Host-` cookies, no CORS, the name is already reserved | A nicer dashboard host later needs a redirect and new passkeys (a passkey is bound to its host) |
| CSRF: an unsafe request by cookie, and every unsafe public auth request, must carry an `Origin` equal to our own; `Sec-Fetch-Site` other than `same-origin` is refused; missing `Origin` is refused | Apps at `<project>.<base-domain>` are same site, so `SameSite=Strict` alone does not stop them | None known: every current browser sends `Origin` on these methods |
| Sessions: 32 random bytes, only the hash stored, 24 h idle, 14 days in total, new id on login and on re-auth | Rules, and a stolen cookie must not gain a later re-auth | People log in again after a day away |
| Re-auth lasts 5 minutes and a login does not count as one | Rule: reveal needs re-auth | One extra prompt right after login |
| Re-auth is required for: secret reveal, credential changes, invites, role changes, resets, token creation | A stolen session cannot make itself permanent | Extra prompts |
| Every account has a password; passkeys, TOTP and GitHub are added to it | No account can lose its last credential; one re-auth path always exists | A passkey-only account is a later change |
| No email is sent: invites and resets are one-time links the owner copies | No SMTP dependency | Owners paste links by hand |
| A reset is box owner only, and clears the password, TOTP, passkeys, GitHub link and sessions | It reaches every team the user is in; no recovery codes to store | A lost TOTP device needs the box owner; the owner's own way back is the admin token |
| GitHub login only signs in an account that linked that GitHub id itself; it never creates accounts and never matches by email | Email matching is an account takeover path | An extra link step |
| GitHub login still asks for TOTP when enabled; a passkey (user verification required) does not | The passkey is already two factors | None |
| Members do everything inside projects (deploys, env, reveal, own tokens). Members, invites, box settings and the audit log are owner only | Anyone who can deploy code can already read its env | A stricter role is an additive change |
| Admin tokens store the action `*`, expanded when used. The API refuses to grant `*`. Bootstrap tokens from older releases are upgraded once, recognised by having no `tokens:create` audit entry and holding every Phase 1 action | New actions reach admin tokens; a token still cannot grant itself anything | A bootstrap token someone kept narrow on purpose cannot exist: bootstrap always minted every action |
| Member management, reveal and account changes need a signed in user; no token can do them, `*` included | A token that can invite an owner can grant itself everything | Scripts cannot manage members |
| Login attempts are limited per IP and per account | Password guessing from many addresses | Someone who knows an email can slow that account's password login; passkeys and GitHub still work |
| A request is authorized again after its body arrived, and privileged writes check their actor in their own transaction | Someone demoted or signed out could otherwise finish a request they had held open | Two session lookups on requests with a body |
| Failed logins to unknown addresses are audited in the default team, without the address | A login must take the same work whether or not the account exists | Guessing grows the append-only log, by at most 30 entries a minute per client |

## New dependencies

- `github.com/alexedwards/argon2id`: password hashing with encoded parameters and constant time comparison, over `x/crypto`. The rules forbid writing our own.
- `github.com/go-webauthn/webauthn`: the maintained Go WebAuthn server library.
- `github.com/pquerna/otp`: TOTP and its QR code.
- `golang.org/x/oauth2`: code exchange with PKCE.
- Frontend: React, Vite, TypeScript, a router and Vitest, pinned exactly in `package-lock.json`.

## Schema

New tables `users`, `memberships`, `sessions`, `invites`, `passkeys`; new columns on `tokens` and `deploys`, added by `migrate` with a test that opens an older database.
