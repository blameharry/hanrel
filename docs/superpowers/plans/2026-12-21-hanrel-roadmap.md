# hanrel roadmap

Spec: `docs/superpowers/specs/2026-12-21-hanrel-design.md`. Every phase follows `SECURITY-RULES.md`. The spec spans independent subsystems, so it ships as phases. Each phase gets its own plan when the previous one lands, and each ends with working, testable software.

1. **Core deploy loop** (plan: `2026-12-21-hanrel-phase1-core-deploy.md`). Input validation, store with teams, scoped hashed tokens, append-only audit log, secrets with log redaction, Dockerfile builds, hardened rootless Docker on crun, host routing proxy with TLS, deploy, rollback, restore, API, CLI, CI security gates.
2. **Fast builds.** Framework detection (evaluate Railpack first), BuildKit cache mounts for package stores and `.next/cache`, a benchmark harness that checks the 20 s warm preview target.
3. **GitHub and previews.** GitHub App, webhooks with polling fallback, a preview for every pushed branch (immutable per-push URL plus stable branch URL), PR comments and status checks, fork approval gate, webhook HMAC verification (constant time, unsigned rejected), teardown when the branch is deleted or its PR closes.
4. **Service types and blueprint.** Private services, workers, cron, static sites, disks, resource limits, `hanrel.yaml` (read-only in the dashboard when declared there), graceful drain.
5. **Data.** Managed Postgres and Redis, nightly backups (local and S3), restore, preview databases and Redis prefixes, seed command.
6. **Sleep and functions.** Two-tier sleep (pause at 5 min, stop at 30 min), wake-on-request in the proxy, Vercel style `api/*` functions.
7. **Next.js fidelity.** Standalone and cache handler injection through a wrapped `next.config`, ISR backed by Redis, image optimization, test matrix for Next 15 and 16 (14 best effort).
8. **Networking and install.** DNS-01 wildcard certs through a DNS provider token, custom domains, internal mode, one-command installer for Ubuntu 24.04 that sets up rootless Docker and verifies signatures and checksums before running anything, releases signed with cosign plus SBOMs, signed self-update with automatic revert on failed health checks.
9. **Dashboard and auth.** Embedded React SPA polished to Vercel's bar, users and invites, argon2id passwords, passkeys, TOTP, GitHub OAuth, cookie sessions with CSRF protection, auth rate limits, secret reveal with re-auth, roles, one-click "connect GitHub, pick repo, deploy" flow, live logs, deploy timeline, one-click rollback, CLI polish.
