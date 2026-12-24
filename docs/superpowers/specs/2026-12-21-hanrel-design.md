# hanrel: design

Name: `hanrel`.

## Intent

A self-hosted hosting platform that gives a company Vercel level and Render level capabilities on infrastructure it owns, with no dependence on Vercel or Render. It should feel as smooth as both. Its headline is speed: deploys and previews that are noticeably faster than the hosted platforms.

It is a product, not a service: blameharry publishes it as open source and does not run a hosted instance. There is no launch audience to sequence for; the target is both capability sets, done well.

## Goals

Everything below runs on one Linux VM.

**Vercel parity**
- One-click deploy: connect GitHub in the dashboard (install the GitHub App), pick a repo, and hanrel detects the framework and deploys it with no config.
- Git push deploys. `main` (configurable) goes to production. Every other branch gets its own preview: each push gets an immutable URL, plus a stable branch URL `<project>-git-<branch>.<base-domain>` that always points at the branch's latest deploy. When a branch has an open PR, the PR gets a comment and a status check with the preview link.
- Next.js with full fidelity: App and Pages router, SSR, ISR and on-demand revalidation, middleware, server actions, image optimization, streaming.
- Other frameworks auto-detected (Vite/SPA, Astro, Remix/React Router, SvelteKit, Nuxt, plain static).
- Functions: request-driven services that scale to zero when idle and wake on the first request.
- Instant rollback to any recent deploy; deploys are immutable.
- Env vars per environment (production, preview), custom domains, automatic TLS, live build and runtime logs.

**Render parity**
- Service types: web service, private service (internal network only), background worker, cron job, static site.
- Managed Postgres and Redis with automated backups and restore.
- Persistent disks attached to a service.
- A blueprint file in the repo (`hanrel.yaml`, same role as `render.yaml`) that declares every service, database, env var and cron schedule; dashboard-created services can be exported to it.
- Full-stack previews: a preview branch gets its own copy of every service in the blueprint plus its own database.
- Any language via Dockerfile, plus auto-detected Node, Python, Go, Ruby, PHP, Rust, Java.

**Speed (the headline)**
- Warm push to live preview URL for a typical Next.js app with unchanged dependencies: under 20 seconds.
- Sleeping service or function cold start: under 1 second for a typical Node app.
- Rollback: under 2 seconds (re-point traffic, no rebuild).
- Dashboard pages and log streams feel instant (no spinners on navigation over cached data).

**Smoothness**
- Install: one command on a fresh Ubuntu 24.04 VM, ending with a URL to the dashboard.
- Dashboard polished to Vercel's bar: clear deploy timeline, live logs, one-click rollback, preview links everywhere they're useful.
- A `hanrel` CLI: link a repo, deploy a local directory, tail logs, manage env vars.

## Non-goals (v1)

- More than one machine. No cluster scheduler, no Kubernetes.
- A global edge CDN. A company can put Cloudflare or any CDN in front.
- Hosting it for others, billing, usage metering.
- Hard multi-tenant isolation between hostile tenants (users are one company's engineers).
- microVM or V8 isolate runtimes.

## Anti-goals

- Feeling like a generic Docker control panel (the Coolify/CapRover feel). If it works but feels like that, it failed.
- Builds that ignore cache and take minutes.
- Requiring Kubernetes, an external database, or a cloud account to run.
- Config sprawl: a typical app should deploy with zero config.

## Constraints

- One Linux VM (Ubuntu 24.04 LTS, x86_64 and arm64), Docker in rootless mode, installed by the installer if missing.
- Single Go binary for the control plane; SQLite for state.
- Must keep working if the dashboard is closed; everything the dashboard does is an API call.

## Approaches considered

1. **Containers (chosen).** Docker Engine and BuildKit for builds and runtime; the platform's own proxy for routing, TLS, and wake-on-request; Postgres and Redis as managed containers with volumes. Fastest path to both feature sets with proven parts. Cold starts are container starts (about 300 ms to 1 s).
2. **Firecracker microVMs.** Snapshot and restore gives ~100 ms cold starts and real isolation, but needs KVM and a much larger systems build (image pipeline, networking, storage). Not now; the runtime is isolated in one package so it could be swapped later.
3. **Containers plus V8 isolates (workerd).** Near-zero cold starts for edge code, but a second runtime to maintain and Next.js split across two. Rejected.

Picked: 1. Reason: gets both capability sets smooth soonest; speed comes from build caching, which is runtime-independent.

## Architecture (decided)

**`hanreld`**, one Go binary, owns:
- HTTP API (dashboard, CLI, webhooks all use it).
- Git integration: GitHub App first (webhooks, PR comments with preview URLs, commit status checks). GitLab and generic git later.
- Build queue and builder driver.
- Reconciler: desired state in SQLite, actual state in Docker; loops until they match. Once a minute, what is live and down is started again; containers SQLite does not know are removed at startup only, before anything runs.
- Edge proxy: listens on 80/443, terminates TLS (certmagic; Let's Encrypt; on-demand certs for custom domains, wildcard cert for `*.<base-domain>` previews via DNS-01 when a DNS provider token is given), routes by host to containers, and holds requests while waking a sleeping service. Built into the binary so wake-on-request is native. (Decision: own proxy over Caddy/Traefik, because scale-to-zero needs request holding.)
- Log collection and live streaming (SSE).
- Embedded dashboard (React, Vite, TypeScript SPA compiled into the binary).

**Builds**
- BuildKit with persistent cache mounts for package managers (npm/pnpm/yarn store, pip, go mod, cargo) and layer cache kept on local disk.
- Framework detection generates a Dockerfile; a repo Dockerfile always wins.
- Branch previews build from their project's own preview cache, so a push that doesn't touch dependencies reuses every dependency layer of the branch's earlier previews. They never read production's cache, and production never reads theirs (Phase 3 decisions: preview cache split).
- Builder evaluates Railpack (BuildKit-native detector) before writing detectors by hand.

**Runtime**
- Docker Engine in **rootless mode** with **crun** as the OCI runtime (faster container start and lower memory than runc). All container runtime calls live in one Go package so a later move to driving containerd directly (dropping `dockerd`) stays contained; do it only if measurements show `dockerd` is a bottleneck.
- One Docker network per project; private services and databases reachable only by service name inside it.
- Zero-downtime deploys: start new container, pass health check, switch the route, drain and stop the old one.
- Keep the last N images per service (default 10) for instant rollback.
- Scale-to-zero: any web service or function can be marked sleepable; the proxy stops it after an idle timeout and starts it on the next request. Previews are sleepable by default.
- Cron jobs: run a one-off container from the service image on schedule; history and logs kept.
- Resource limits (CPU, memory) per service via Docker.

**Next.js fidelity on one box**
- Build with `output: "standalone"`; run with Node.
- ISR and the data cache use a custom cache handler backed by a volume of the service, shared by the containers of a deploy, so cache survives redeploys and on-demand revalidation works. A service can ask for a managed Redis instead (`nextCacheRedis`).
  - *Changed on 2026-12-23.* The design had Redis as the default when the project has one. On one box the volume does the same and was measured faster (0.16 ms against 3 ms a read, on a laptop). And hanrel's Redis evicts any key with a TTL when it is full: with a cache in it, visitors could push out the app's own sessions (measured: 3,419 of 25,530 lost in a 64 MB Redis). It earns its place once a service runs on more than one machine.
- Image optimization runs inside Next (sharp installed in the image).
- Middleware runs in Next's own server (single region, so no edge split is needed).

**Data**
- Postgres and Redis run as containers with named volumes; versions selectable.
- Nightly backups to local disk and optionally to any S3-compatible bucket; one-click restore.
- Preview databases: an empty database per preview, migrated and seeded by a `preview.seed` command from the blueprint. Optional, and an owner's decision: copy from a production backup.

**Secrets**: env vars encrypted at rest in SQLite with a key file created at install (see Security).

**Auth**: owner account created at install; teams; invited users; GitHub OAuth login, passkeys, TOTP. Roles: owner, member. API tokens are scoped and expire (see Security).

## Security (decided)

`SECURITY-RULES.md` in the repo root is non-negotiable and overrides anything in this document. If a feature needs to weaken a rule, stop and ask Harshit first. How the rules shape this design:

- **Privileges:** Docker runs rootless. hanrel runs as an unprivileged `hanrel` user. Its only extra privilege is `CAP_NET_BIND_SERVICE` (granted through systemd `AmbientCapabilities`) so it can bind ports 80 and 443. `docs/privileges.md` lists every privilege and the reason for it.
- **User containers:**
  - Hardening: `cap-drop ALL`, `no-new-privileges`, and the default seccomp profile.
  - Default limits: 1 CPU, 1 GiB memory, 512 PIDs. Each service can override them.
  - Never privileged, never host networking, never the Docker socket mounted.
  - Managed Postgres and Redis get no capability back either: hanrel starts them as the unprivileged user their images step down to.
- **Input validation:** every external input is checked against an allowlist.
  - Project names: `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$` (a DNS label), and `api` is reserved.
  - Git URLs: `https://` only, and the host must resolve to public IPs. Private, loopback, link-local, and metadata addresses such as `169.254.169.254` are blocked (SSRF).
  - Refs: git ref rules, with no leading `-`.
  - Env keys: `^[A-Za-z_][A-Za-z0-9_]*$`.
  - Subprocesses use `exec.Command` with separate args only. Docker is driven through its API for runtime control (containers, networks, images, logs); builds run `docker buildx` via `exec.Command` with separate args.
- **Secrets:**
  - The master key file has mode 0600 and is owned by `hanrel`. It never goes in the database or the repo.
  - Known secret values are redacted from build logs, runtime log streams, and error messages.
  - The API never returns a secret value after it's created. "Reveal" needs re-auth (Phase 9).
- **API tokens:**
  - Generated as 32 random bytes. Only SHA-256 hashes are stored.
  - Scoped to a team, optionally to one project, and to a list of actions.
  - Expire after 90 days by default.
  - The bootstrap token is created by `hanrel token bootstrap` (run as the database owner), printed once by that command, and never written to disk or to serve's output.
- **Authorization:** every resource has a `team_id` from day one. Every endpoint checks authorization, not just authentication. Tests prove that cross-team and cross-project access is denied for every resource type. A resource from another team returns 404, so its existence isn't leaked.
- **Audit log:** an append-only table, enforced by SQLite triggers that reject UPDATE and DELETE. Each entry records who, what, when, and from which IP. It covers logins, deploys (those a GitHub push starts included), rollbacks, env changes, token create and revoke, permission changes, and updates and settings of the server.
- **HTTP:**
  - Request bodies are limited (1 MiB on the API).
  - Headers on every response: CSP, HSTS, `X-Frame-Options: DENY`, and `X-Content-Type-Options: nosniff`.
  - Phase 9 (dashboard) adds cookie sessions (`HttpOnly`, `Secure`, `SameSite=Strict`, rotated on login, idle expiry), CSRF protection, argon2id, passkeys, TOTP, and auth rate limits.
  - Phase 3 adds GitHub webhook HMAC checks, with constant-time comparison, and rejects unsigned webhooks.
- **Agents:** a single VM has no agents, so mTLS between the control plane and agents doesn't apply yet. It becomes required when multi-node arrives.
- **Supply chain:**
  - CI runs go vet, golangci-lint, gosec, govulncheck, gitleaks, and `npm audit` once the dashboard exists. Every merge must pass.
  - Dependencies and Actions are pinned. hanrel's own images are distroless or alpine.
  - Releases are signed with cosign, with checksums and SBOMs. The installer verifies before running anything.
  - Self-update verifies signatures and reverts automatically if health checks fail (Phase 8).
- **Default deny:** fail closed everywhere.

## Networking (decided)

Public and internal (firewalled) VMs are both supported with one setup:
- Install requires a domain the company controls and a DNS provider API token. TLS uses DNS-01, including a wildcard cert for `*.<base-domain>` that covers every preview URL. Custom domains on public installs may also use HTTP-01.
- GitHub: webhooks when the VM is reachable from GitHub; otherwise hanrel polls the GitHub API for pushes and PR events. The installer detects which mode applies and the dashboard shows it.

## Calls made after review

- **Reference box:** 8 vCPU, 32 GB RAM, NVMe. Target: 20 concurrent full-stack previews alongside production.
- **Sleep is two tiers:** `docker pause` after 5 min idle (resume is instant, memory kept); `docker stop` after 30 min idle (memory freed). The under 1 s cold start target applies to the paused tier and to small Node services from stopped; a stopped Next.js app may take 1 to 2 s.
- **Speed target scope:** the 20 s preview target includes `next build`, with `.next/cache` and package stores kept in BuildKit cache mounts across builds. First build of a repo is excluded.
- **Functions mean both:** (a) any web service with sleep on, and (b) Vercel style per-file functions (`api/*` in non-Next repos), packaged into one sleepable service per deploy that routes by file path. "Deploys what Vercel deploys" requires (b).
- **Preview contents:** web, private services and workers run; cron jobs do not run in previews unless marked `previews: true`. Fork PRs build only after a maintainer approves in the PR (GitHub check), and never get production secrets; previews get the preview environment's env vars.
- **Preview databases:** previews never use a server that holds production's data. One small Postgres per project for all its previews, with a database, role and password per preview; it starts on first need, sleeps when no preview is awake and goes with the last one. Redis: one small container per preview, without persistence; `REDIS_PREFIX` is set for apps that expect to share one.
  - *Changed on 2026-12-23.* The design had both on production's servers: a database inside the Postgres server, a key prefix and logical DB in Redis. A Redis prefix is a convention, not a boundary, and a preview's code (any branch, or a fork that was let in) could read, lock, slow down or fill production's server, with one Postgres flaw between it and all the data.
  - *Cost:* up to 768 MB for a project's awake previews and 128 MB for each awake preview with a Redis, a few seconds more when a preview wakes from stopped, and one more volume per project.
- **Service addresses** (2026-12-24): a service gets another's address with `fromService`, resolved when a deploy is prepared, and its own as `HANREL_SERVICE_URL`. A preview that lacks the other service is refused rather than given production's address. Fork previews get these too, though they get no other env: they are that preview's own public addresses.
- **Next.js support matrix:** 15 and 16 are required and tested; 14 is best effort. hanrel may inject config at build time (`output: "standalone"`, the cache handler) by wrapping `next.config` without editing the repo.
- **Blueprint wins:** resources declared in `hanrel.yaml` are read-only in the dashboard (Render's model). Dashboard-created resources are editable and can be exported to the file.
- **Functions beside a static page:** a repo with `api/` and an `index.html` at its root does not build until the page and its assets are in `public/`. Vercel serves such a page from the root. hanrel never publishes the repo root, since it holds the functions' source.
- **Updates:** an admin of the box runs `sudo hanrel update`. The dashboard shows the release and has no update button: replacing the binary needs root, which `hanrel serve` does not have and must not get.
- **Git URLs are https only for now.** The code refuses ssh, because it would offer the host's keys to any server a tenant names. Private repos come through the GitHub App.
- **No development environment for variables** in this version (Harshit). hanrel runs nothing in development, so the values would only be there to be downloaded, and that needs secrets to be shown again after they were stored.

## Phase 2 decisions (2026-12-21)

Research: `.superpowers/phase2-railpack.md` and `.superpowers/phase2-egress.md` (local, not committed; key points copied here).

**Detection is hybrid** (Harshit's call, with both fixes below).
- A repo Dockerfile always wins.
- Next.js and static/SPA use hand-written Dockerfile templates: package manager detection (npm, pnpm, yarn, bun), cache mounts for the package store and `.next/cache`, `output: "standalone"` via a wrapped `next.config`, runtime as a non-root user, small image.
- Everything else (Vite SSR frameworks, Astro, Remix/React Router, SvelteKit, Nuxt, Python, Go, Ruby, PHP, Rust, Java) uses Railpack, pinned to one version. hanrel post-processes the plan: builder and runtime image tags rewritten to digests, a per-project `cache-key`, and no user env (owner ruling at phase end: env vars reach the running app, not Railpack builds; the frontend would hand every secret to every step, dependency install included). It is built through the existing `docker buildx build` with the `railpack-frontend` image pinned by digest via `BUILDKIT_SYNTAX`.
- Fix 1: `railpack prepare` never runs on the host. It runs in a hardened container (on the default bridge behind the egress table: mise resolves tool versions online, so it cannot run offline) built from a hanrel-owned image that has a checksum-verified, pinned `mise` baked in. The repo is mounted read only, with a timeout, no secrets and no GitHub token.
- Fix 2 (accepted risk): Railpack-built images run as root inside the container (railpack#286). In rootless Docker that maps to an unprivileged host uid, with all caps dropped. Upgrade path: a hand-written template for a language when it matters.

**Egress policy.**
- An nftables `inet` table inside the rootlesskit network namespace filters traffic leaving `docker0`/`br-*`, so one ruleset covers runtime containers and BuildKit RUN steps. It blocks cloud metadata (169.254.0.0/16, 168.63.129.16, fd00:ec2::254), host loopback and the private and reserved ranges, and allows the public internet. Per-service opt-in for private ranges is per bridge, runtime only; builds are always denied.
- A root-owned `DOCKERD=` wrapper loads the table before dockerd starts; if loading fails, dockerd does not start.
- `daemon.json` sets `dns` to the rootlesskit resolver and the builder entitlement `network-host: false`.
- hanrel serve gets no new capability. It verifies the table (via `nsenter` into its own user namespace) before every build and deploy and refuses if it is missing.
- A static root-owned host nft rule matched on the hanrel uid blocks metadata and the host's own addresses as a second layer.
- Proof is a CI job on a rootless Ubuntu 24.04 runner showing that a container and a build step cannot reach metadata or a private IP but can reach the internet.

## Phase 3 decisions (2026-12-22)

Research: `.superpowers/phase3-github.md`, `.superpowers/phase3-buildkit.md` (local, not committed).

- **Per-team BuildKit (Harshit: option B).** One rootless BuildKit container per team (`moby/buildkit:<ver>-rootless`, pinned by digest), created by hanrel through the Docker API and used with `docker buildx create --driver remote docker-container://hanrel-bk-<team>`. It sits on `docker0` only (never a custom bridge), user 1000, `--cap-drop ALL --cap-add SETUID --cap-add SETGID`, read-only rootfs plus tmpfs, memory, CPU and PID limits, one state volume per team, a read-only bind of subuid/subgid files sized to hanrel's own subuid range, `buildkitd.toml` with no insecure entitlements, per-team GC (5 GB) and a frontend allowlist (`docker/dockerfile` and the pinned Railpack frontend). `"icc": false` in daemon.json so builders cannot reach each other. Approved rule exception, builder container only: no Docker default seccomp, `systempaths=unconfined`, no `no-new-privileges` (setuid `newuidmap`). Build steps keep BuildKit's own seccomp and process sandbox. Builders start lazily and stop after 15 min idle. This also closes the shared layer cache leak for repo Dockerfiles (BuildKit leaves secret contents out of cache keys). The planner image stays on the `default` builder. Accepted cost: `--load` copies a tarball into dockerd (estimated +1 to 3 s warm); a loopback registry comes later if the bench misses the target.
- **Preview cache split (Harshit).** Production builds use the team builder with the production cache namespace; same-repo branch previews use a separate per-project preview cache that production never reads. Fork PRs always build in an isolated throwaway builder with no cache shared with anything.
- **TLS (Harshit).** The DNS-01 wildcard moves from Phase 8 into Phase 3: certmagic plus libdns, Cloudflare first, token sealed like other secrets. Optional separate preview domain (defaults to the base domain) so preview code cannot set cookies production receives. Per-host HTTP-01 stays for custom domains, and as a fallback for production hosts and `api.<base-domain>` while no wildcard certificate is available (first issuance, bad token, Cloudflare outage); preview hosts are wildcard only.
- **GitHub runs (Harshit).** One CI spike early to prove the rootless builder container starts under Ubuntu's AppArmor userns restriction (local box has no AppArmor). One real smoke test at phase end with a test GitHub App and test repo on the blameharry account.
- **Defaults (mine).** Stdlib RS256 JWT and a small stdlib GitHub client (composition of `crypto/rsa`, no custom primitives) instead of go-github plus ghinstallation. Checks API, not commit statuses. Fork PRs build only after a write or admin collaborator approves (check run button in webhook mode, `hanrel previews approve` in both modes), per head SHA, and get no env vars unless the project opts in. Closing a PR tears down its preview; the next push rebuilds. Installation tokens reach git only through `GIT_CONFIG_*` env as an `http.extraHeader`, never in URLs, args or `.git`, and are redacted from logs. Webhooks: `X-Hub-Signature-256` with `hmac.Equal`, unsigned rejected, delivery id dedupe, 5 MiB cap, reconcile every 10 min. Polling: branches and open pulls with ETags, 30 s default. Preview limits: 2 concurrent preview builds, newer push cancels a queued build, 10 live previews per project, 7 day idle stop. Project names may not contain `-git-` or `-dpl-`, end in `-git` or `-dpl`, or have `--` as characters 3 and 4 (`xn--` and the other reserved LDH labels).

## Left to the builder

- SQLite schema, Go package layout, API shape.
- Exact `hanrel.yaml` schema (mirror `render.yaml` concepts).
- Dashboard visual design within the bar above (blameharry palette is available in `../brand`).
- Log retention defaults.
- Order of work, as long as the end state covers every goal.
