# Security Rules (non-negotiable)

This is a PaaS. It runs with elevated access on user servers and stores
user secrets. Treat every change as security-sensitive.

## Execution & Isolation
- Containers run rootless (rootless Podman or Docker rootless mode). Never require root for user workloads.
- The host agent runs with the minimum privileges it needs. Document every privilege it requires and why.
- NEVER build shell commands from strings. Use exec.Command with separate args, or better, call the Docker/containerd API directly.
- Never pass user input (app names, env vars, git URLs, branch names, build args) to a shell. Validate against strict allowlists/regex.
- User containers get resource limits (CPU, memory, PIDs) by default.
- User containers are never privileged, never mount the Docker socket, never use host networking unless the user explicitly opts in with a scary warning.
- Drop all Linux capabilities by default; add back only what's needed. Use no-new-privileges and default seccomp profiles.

## Secrets
- Encrypt all secrets at rest (AES-256-GCM or age/NaCl). Master key is never in the database or the repo.
- Never log secrets. Redact env vars, tokens, passwords, and connection strings in all logs and error messages.
- Secrets are never sent to the frontend after creation. Show them masked; allow "reveal" only with re-auth.
- Never commit secrets, keys, or .env files. Add gitleaks to CI.
- Build logs must not leak build-time secrets.

## Authentication & Authorization
- Use well-tested auth libraries. Never write custom crypto or password hashing.
- Passwords hashed with argon2id.
- Support passkeys (WebAuthn) and TOTP 2FA.
- Sessions: HttpOnly, Secure, SameSite=Strict cookies. Rotate session ID on login. Expire idle sessions.
- Rate limit login, password reset, and all auth endpoints.
- Every API endpoint checks authorization (not just authentication). Users must never access another team's resources. Write tests proving this for every resource type.
- API tokens are scoped (per-app, per-action) and expire. Store only hashes of tokens.

## Control Plane <-> Agent Communication
- mTLS between control plane and every agent. Each agent has its own certificate.
- Agents only accept connections from the control plane; never expose agent APIs publicly.
- Support revoking a single agent's credentials without affecting others.
- Commands sent to agents are typed messages, never raw shell strings.

## Web & API
- Verify webhook signatures (GitHub/GitLab HMAC) using constant-time comparison. Reject unsigned webhooks.
- CSRF protection on all state-changing requests.
- Strict Content-Security-Policy, HSTS, X-Frame-Options, X-Content-Type-Options headers.
- Validate and size-limit all request bodies.
- Protect against SSRF: any feature that fetches user-supplied URLs must block internal/private IP ranges and cloud metadata endpoints (169.254.169.254).
- Parameterized SQL queries only. Never string-concatenate SQL.

## Audit & Logging
- Append-only audit log for all sensitive actions: logins, deploys, secret access, permission changes, server add/remove.
- Audit entries include who, what, when, from which IP. Users cannot edit or delete them.

## Supply Chain
- Pin dependency versions. Run govulncheck and npm audit in CI.
- Sign releases and container images with cosign. Publish checksums and SBOMs.
- Install script verifies signatures/checksums before running anything.
- Minimal base images (distroless or alpine) for our own components.

## Updates
- Self-update must verify signatures before applying.
- Updates must be rollback-safe: if a new version fails health checks, revert automatically.

## CI Requirements (must pass before merge)
- go vet, golangci-lint, gosec, govulncheck, gitleaks
- Tests for authz boundaries on every new endpoint

## When in Doubt
- Default deny. Fail closed, not open.
- If a feature requires weakening any rule above, STOP and ask the human first. Explain the risk.