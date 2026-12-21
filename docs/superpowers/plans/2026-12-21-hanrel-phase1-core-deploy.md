# hanrel Phase 1: Core Deploy Loop Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** One binary that takes a git repo with a Dockerfile, builds it, runs it as a hardened rootless container on crun, and serves it at `<project>.<base-domain>` over TLS. It supports zero-downtime redeploys, rollback, and restore after a restart. It's driven by a scoped-token HTTP API and a CLI, and it writes an append-only audit log.

**Architecture:** A single Go binary `hanrel`. Its `serve` subcommand is the daemon (the spec calls it `hanreld`), and the client commands live in the same binary.
- State lives in SQLite.
- Builds run `git` and `docker buildx build` through `exec.Command` with separate args, after input validation.
- The runtime talks to the rootless Docker Engine API.
- A built-in reverse proxy routes by host using a route table that can be swapped atomically. certmagic handles TLS.

**Tech Stack:** Go 1.27, `modernc.org/sqlite` (pure Go, no cgo), `github.com/docker/docker/client`, `github.com/caddyserver/certmagic`, the stdlib `net/http`, `net/http/httputil`, `crypto/aes`, `crypto/cipher` and `crypto/sha256`.

**Spec:** `docs/superpowers/specs/2026-12-21-hanrel-design.md` (roadmap: `docs/superpowers/plans/2026-12-21-hanrel-roadmap.md`). **Security:** `SECURITY-RULES.md` applies to every task and overrides this plan. If a step would weaken a rule, stop and ask.

## Global Constraints

- The module path is `github.com/blameharry/hanrel`, and the repo root is `~/Downloads/blameharry/hanrel`.
- One binary: `hanrel serve` is the daemon, and the client commands live in the same binary. (This is my call. The spec's name `hanreld` maps to `hanrel serve`.)
- State is SQLite with the pure Go driver, so `CGO_ENABLED=0` cross builds work for linux/amd64 and linux/arm64. Use parameterized SQL only.
- Docker runs **rootless**. The client honors `DOCKER_HOST`, for example `unix://$XDG_RUNTIME_DIR/docker.sock`. Use `crun` when the daemon has it registered, and the daemon default otherwise (dev Macs). All Docker calls live in `internal/runtime`.
- Subprocesses use `exec.Command(name, args...)` only. Never `sh -c`, never a command built from a string. Every external input passes through `internal/validate` before use.
- Every user container gets `CapDrop: ["ALL"]`, `SecurityOpt: ["no-new-privileges:true"]`, the default seccomp profile, and limits of 1 CPU, 1 GiB memory and 512 PIDs. Never privileged, never host network, never the Docker socket mounted.
- Env values are sealed with AES-256-GCM under a 32-byte key file (mode 0600). They're never logged and never returned by the API. Log streams pass through a redactor.
- API tokens are 32 random bytes shown once. Only SHA-256 hashes are stored. Each token is scoped to a team, optionally to one project, and to a list of actions, and it expires (default 90 days).
- Keep the last 10 images per project for rollback.
- No em dashes or en dashes in code, comments, copy, or commits. No AI attribution trailers in commits.
- Unit tests: `go test -race ./...`. Docker tests sit behind the `integration` build tag: `go test -tags integration ./...`.

## Review Focus

1. A failed deploy (build error, container exits, health check timeout) leaves the previous deploy live and routed. The new deploy is marked `failed` and its build log is kept. Test: Task 5 `TestDeployFailureKeepsOldLive`.
2. A token scoped to project A, or to team A, can't read or change project B or team B through any endpoint. Test: Task 6 `TestAuthzCrossProject`, `TestAuthzCrossTeam`.
3. Hostile git input (`ext::` URLs, a `--upload-pack=` ref, a URL that resolves to `169.254.169.254` or `10.x`) is rejected before git runs. Test: Task 1 `TestValidateGitURL`, `TestValidateRef`; Task 3 `TestBuildRejectsHostileInput`.
4. A secret value echoed by the app never shows up in a streamed log. Test: Task 1 `TestRedactor`; Task 6 `TestLogsRedacted`.
5. Two deploys for the same project at once run one after the other. The last one to finish is live, and no orphan containers are left. Test: Task 5 `TestConcurrentDeploysSerialize`.

---

## File Structure

```
hanrel/
  go.mod
  .github/workflows/ci.yml       vet, golangci-lint, gosec, govulncheck, gitleaks, tests (Task 7)
  docs/privileges.md             every privilege hanrel needs and why (Task 7)
  cmd/hanrel/main.go             serve + client subcommands
  internal/validate/validate.go  allowlists for names, git URLs, refs, env keys
  internal/store/store.go        SQLite open, migrations, CRUD, tokens, audit
  internal/store/schema.sql      embedded schema
  internal/secrets/secrets.go    key file, Seal, Open, Redactor
  internal/build/build.go        validated git fetch + docker buildx build
  internal/runtime/runtime.go    rootless Docker wrapper (crun aware, hardened)
  internal/proxy/proxy.go        host router + TLS serving
  internal/deploy/deploy.go      deploy, rollback, restore
  internal/deploy/deploytest/    fakes shared by deploy and api tests
  internal/api/api.go            JSON HTTP API, authz, audit, SSE logs
  test/e2e/e2e_test.go           full loop against real Docker (integration tag)
  test/e2e/testdata/app/         Dockerfile + server.js that prints $VERSION
```

---

### Task 1: Module, validation, store, secrets

**Files:**
- Create: `go.mod`, `.gitignore` (`/hanrel`, `/dist`, `*.db`, `.env*`), `internal/validate/validate.go`, `internal/store/store.go`, `internal/store/schema.sql`, `internal/secrets/secrets.go`
- Test: `internal/validate/validate_test.go`, `internal/store/store_test.go`, `internal/secrets/secrets_test.go`

**Interfaces:**
- Produces:
  ```go
  package validate
  func ProjectName(s string) error  // ^[a-z0-9][a-z0-9-]{0,62}$
  func EnvKey(s string) error       // ^[A-Za-z_][A-Za-z0-9_]{0,255}$
  func Ref(s string) error          // 1..255 chars, [A-Za-z0-9._/-], no leading '-', no "..", no "@{", not ending in ".lock" or "/"
  type Resolver func(ctx context.Context, host string) ([]netip.Addr, error) // net.DefaultResolver.LookupNetIP in prod
  func GitURL(ctx context.Context, raw string, resolve Resolver) error
  // allows https://host/path and ssh://git@host/path or git@host:path; rejects every other scheme (file, ext, http, git),
  // userinfo with a password, and any host resolving to loopback, private, link-local, CGNAT (100.64/10),
  // unspecified, multicast, or metadata 169.254.169.254 / fd00:ec2::254 addresses
  var ErrInvalid = errors.New("invalid input") // all errors wrap it; message names the field, never echoes secrets

  package store
  type Project struct { ID, TeamID, Name, RepoURL, Branch string; Port int; CreatedAt time.Time }
  type Deploy struct { ID, ProjectID, Ref, Commit, Image, ContainerID, Addr, Status, Error string; CreatedAt time.Time }
  // Status: "building", "starting", "live", "failed", "superseded"
  type Token struct { ID, TeamID, ProjectID string; Actions []string; ExpiresAt time.Time } // ProjectID "" = whole team
  type AuditEntry struct { ID int64; TeamID, Actor, Action, Target, IP string; At time.Time }
  var ErrNotFound = errors.New("not found")
  const DefaultTeam = "default"
  func Open(path string) (*Store, error)  // runs schema, WAL, busy_timeout 5000, foreign_keys on; inserts team "default"
  func (s *Store) Close() error
  func (s *Store) CreateTeam(name string) (string, error)
  func (s *Store) CreateProject(p Project) (Project, error)          // validates name; globally unique (it is the subdomain)
  func (s *Store) GetProject(teamID, idOrName string) (Project, error) // team-scoped; other team's project is ErrNotFound
  func (s *Store) ListProjects(teamID string) ([]Project, error)
  func (s *Store) CreateDeploy(d Deploy) (Deploy, error)
  func (s *Store) UpdateDeploy(d Deploy) error
  func (s *Store) GetDeploy(id string) (Deploy, error)
  func (s *Store) ListDeploys(projectID string, limit int) ([]Deploy, error) // newest first
  func (s *Store) LiveDeploy(projectID string) (Deploy, error)
  func (s *Store) ListLiveDeploys() ([]Deploy, error)                        // all teams, for Restore
  func (s *Store) SetEnv(projectID, key string, sealed []byte) error        // validates key
  func (s *Store) Env(projectID string) (map[string][]byte, error)
  func (s *Store) CreateToken(t Token) (plaintext string, saved Token, err error) // stores hex(sha256(plaintext)) only
  func (s *Store) AuthToken(plaintext string) (Token, error)  // ErrNotFound if unknown, revoked or expired
  func (s *Store) RevokeToken(id string) error
  func (s *Store) Audit(e AuditEntry) error
  func (s *Store) ListAudit(teamID string, limit int) ([]AuditEntry, error)

  package secrets
  func LoadOrCreateKey(path string) ([]byte, error) // 32 random bytes, 0600; error if existing file isn't 32 bytes or is group/world readable
  func Seal(key, plaintext []byte) ([]byte, error)  // AES-256-GCM, 12-byte random nonce prefixed
  func Open(key, sealed []byte) ([]byte, error)
  func Redactor(w io.Writer, values [][]byte) io.WriteCloser // line buffered; replaces each value (len >= 4) with "[redacted]"; Close flushes
  ```
- Schema: `teams`, `projects (team_id FK)`, `deploys`, `env`, `tokens (id, team_id, project_id, actions TEXT, hash UNIQUE, expires_at, revoked_at)`, `audit`. The audit table has `BEFORE UPDATE` and `BEFORE DELETE` triggers that `RAISE(ABORT, 'audit log is append-only')`.

- [ ] **Step 1: Write the failing tests** (`require` is a 3-line local helper; no assert library):
  - `TestValidateGitURL`: these pass: `https://github.com/a/b.git`, `git@github.com:a/b.git`, `ssh://git@github.com/a/b`, using a fake resolver that returns `140.82.112.3`. These fail with `ErrInvalid`: `ext::sh -c id`, `file:///etc`, `http://github.com/a/b`, `https://user:pw@github.com/a/b`, `--upload-pack=x`, plus `https://evil.test/x` when the fake resolver returns each of `127.0.0.1`, `10.0.0.5`, `192.168.1.1`, `169.254.169.254`, `100.64.0.1`, `::1`, `fd00:ec2::254`.
  - `TestValidateRef`: `main`, `feature/x`, `v1.2.3`, and a 40-hex SHA pass. `-x`, `--upload-pack=y`, `a..b`, `a@{1}`, `x.lock`, `a/`, and `""` fail.
  - `TestValidateNamesAndKeys`: `web` and `a-1` are valid names; `Web`, `-a` and `a_b` aren't. `DATABASE_URL` is a valid key; `1X` and `A-B` aren't.
  - `TestProjectTeamScoped`: a project created in team A comes back as `ErrNotFound` from `GetProject(teamB, name)`. Creating the same name in team B fails (names are subdomains, so they're global).
  - `TestLiveDeploy`: d1 is live and d2 failed, so `LiveDeploy` returns d1 and `ListDeploys` returns `[d2, d1]`.
  - `TestTokenHashedAndExpires`: the plaintext token doesn't appear anywhere in the raw db file bytes. `AuthToken(plaintext)` succeeds, then returns `ErrNotFound` after `RevokeToken`. A token with `ExpiresAt` in the past also returns `ErrNotFound`.
  - `TestAuditAppendOnly`: after `Audit(...)`, a raw `UPDATE audit ...` and a raw `DELETE FROM audit` both error, and `ListAudit` still returns the entry.
  - `TestSealOpen`: the sealed bytes don't contain the plaintext, a round trip works, and a flipped last byte gives an error.
  - `TestKeyFilePrivate`: a second load returns the same bytes, the file mode is 0600, and after `chmod 0644`, `LoadOrCreateKey` errors.
  - `TestRedactor`: writing `"pw=hunter2\n"` in two chunks (`"pw=hun"`, `"ter2\n"`) outputs `"pw=[redacted]\n"`.
- [ ] **Step 2: Run `go test ./internal/...`. Expected: compile failure.**
- [ ] **Step 3: Implement validate, store, and secrets.**
- [ ] **Step 4: Run `go test -race ./internal/...`. Expected: PASS.**
- [ ] **Step 5: Run `git init`, then commit `Add validation, store, and secrets`.**

---

### Task 2: Hardened rootless Docker runtime

**Files:**
- Create: `internal/runtime/runtime.go`
- Test: `internal/runtime/runtime_test.go` (`//go:build integration`)

**Interfaces:**
- Produces:
  ```go
  package runtime
  type Limits struct { NanoCPUs, MemoryBytes, PIDs int64 }
  var DefaultLimits = Limits{NanoCPUs: 1e9, MemoryBytes: 1 << 30, PIDs: 512}
  type RunSpec struct { Name, Image, Network string; Cmd []string; Env map[string]string; Port int; Labels map[string]string; Limits *Limits; CapAdd []string }
  type Container struct { ID, Addr string } // Addr is "127.0.0.1:<host port>"
  func New(ctx context.Context) (*Runtime, error)
  func (r *Runtime) OCIRuntime() string     // "crun" or ""
  func (r *Runtime) Rootless() bool         // from Info().SecurityOptions containing "name=rootless"
  func (r *Runtime) EnsureNetwork(ctx context.Context, name string) error
  func (r *Runtime) Run(ctx context.Context, s RunSpec) (Container, error)
  func (r *Runtime) Inspect(ctx context.Context, id string) (Container, bool, error)
  func (r *Runtime) WaitHealthy(ctx context.Context, addr string, timeout time.Duration) error
  func (r *Runtime) Stop(ctx context.Context, id string) error  // 10s grace then remove; nil if gone
  func (r *Runtime) Logs(ctx context.Context, id string, follow bool, w io.Writer) error
  func (r *Runtime) RemoveImage(ctx context.Context, ref string) error
  ```
- `Run` always sets `CapDrop ["ALL"]`, `SecurityOpt ["no-new-privileges:true"]`, `Privileged false`, a bridge network (never `host`), no bind mounts, `ReadonlyRootfs false`, and restart policy `unless-stopped`. It uses `DefaultLimits` when `Limits` is nil, and the label `hanrel=1` plus `Labels`. The port is published to `127.0.0.1` with host port 0 and read back through inspect. (`ponytail:` loopback publish works rootless and on Docker Desktop; on Linux, bridge IPs would save the NAT hop if the proxy benchmarks say it matters.)
- `CapAdd` must be a subset of `{CHOWN, SETUID, SETGID, FOWNER, DAC_OVERRIDE}`. Any other value returns an error. (Phase 5 databases need these. `NET_ADMIN`, `SYS_ADMIN` and similar are refused.)
- `WaitHealthy` polls `GET http://addr/` every 100 ms. Any response under 500 counts as healthy. It fails if the timeout passes or the container has exited.
- `serve` logs a startup warning if `Rootless()` is false. On Linux in production it refuses to start unless `--allow-rootful` is passed. (`--allow-rootful` exists for CI runners only, and `docs/privileges.md` says so.)

- [ ] **Step 1: Write the failing integration tests** (they use `nginxinc/nginx-unprivileged:alpine` on port 8080, which runs non-root with no capabilities):
  - `TestRunHealthyStop`: healthy within 10s; `Stop`; `Inspect` reports not running.
  - `TestHardening`: inspect the raw container and check `HostConfig.CapDrop == ["ALL"]`, that `SecurityOpt` contains `no-new-privileges:true`, `PidsLimit == 512`, `Memory == 1<<30`, `NanoCPUs == 1e9`, `Privileged == false`, and `NetworkMode != "host"`.
  - `TestCapAddAllowlist`: `CapAdd: ["SYS_ADMIN"]` errors and no container is created.
  - `TestStopMissingIsNil`.
  - `TestWaitHealthyFailsOnExit`: alpine with `Cmd: ["false"]` fails in under 3s.
- [ ] **Step 2: Run `go test -tags integration ./internal/runtime/`. Expected: compile failure.**
- [ ] **Step 3: Implement it with `client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())`.**
- [ ] **Step 4: Run the tests. Expected: PASS. On a Linux host with rootless Docker and crun, also check that `Rootless()` is true and `OCIRuntime()` is `"crun"`.**
- [ ] **Step 5: Commit `Add hardened rootless Docker runtime`.**

---

### Task 3: Build

**Files:**
- Create: `internal/build/build.go`, `test/e2e/testdata/app/{server.js,Dockerfile}`
- Test: `internal/build/build_test.go` (`//go:build integration`)

**Interfaces:**
- Consumes: `validate.GitURL`, `validate.Ref`, `validate.Resolver` (Task 1).
- Produces:
  ```go
  package build
  type Request struct { RepoURL, Ref, ImageTag string; Log io.Writer }
  type Result struct { Image, Commit string }
  type Builder struct { Resolve validate.Resolver; AllowLocal bool } // AllowLocal only set by tests; no CLI flag
  var ErrNoDockerfile = errors.New("no Dockerfile at repo root (framework detection arrives in phase 2)")
  func (b *Builder) Build(ctx context.Context, r Request) (Result, error)
  ```
- Validate first: `validate.Ref(r.Ref)`, and `validate.GitURL` unless `AllowLocal` is set and the URL is an absolute local path. Then, in a fresh temp dir:
  1. `git init -q`
  2. `git -c protocol.ext.allow=never -c protocol.file.allow=<always if AllowLocal else never> fetch --depth 1 --no-tags <url> <ref>`
  3. `git checkout -q FETCH_HEAD`
  4. `git rev-parse HEAD`
- Every git command gets `GIT_TERMINAL_PROMPT=0`, `GIT_CONFIG_NOSYSTEM=1` and `HOME=<tempdir>`, so git never reads the hanrel user's gitconfig.
- Check that a `Dockerfile` exists, then run `docker buildx build --load -t <ImageTag> .` with the output going to `r.Log`. Never pass build args or secrets in Phase 1. Always remove the temp dir.
- The image tag (set by the caller) is `hanrel/<project>:<deployID>`.
- `testdata/app`: `server.js` is a Node `http` server on `process.env.PORT || 3000` that responds `version=${process.env.VERSION}`. If `process.env.ECHO_SECRET` is set, it also writes `secret=${process.env.ECHO_SECRET}` to stdout on boot. The Dockerfile is `FROM node:24-alpine`, `USER node`, `COPY server.js .`, `CMD ["node","server.js"]`.

- [ ] **Step 1: Write the failing tests:**
  - `TestBuildLocalRepo`: a temp git repo with `testdata/app` committed, built with `AllowLocal: true` and `Ref: "main"`. The image exists, `Commit` equals HEAD, and the log is not empty.
  - `TestBuildNoDockerfile`: `errors.Is(err, build.ErrNoDockerfile)`.
  - `TestBuildRejectsHostileInput`: with `AllowLocal: false` and a resolver that returns `10.0.0.1`, the URLs `ext::sh -c touch /tmp/pwn`, `file:///tmp/x`, `https://internal.test/x`, and the ref `--upload-pack=touch /tmp/pwn` all fail with `validate.ErrInvalid`, and `/tmp/pwn` doesn't exist afterwards.
- [ ] **Step 2: Run the tests. Expected: FAIL.**
- [ ] **Step 3: Implement it.**
- [ ] **Step 4: Run the tests. Expected: PASS.**
- [ ] **Step 5: Commit `Add validated git fetch and buildx build`.**

---

### Task 4: Proxy

**Files:**
- Create: `internal/proxy/proxy.go`
- Test: `internal/proxy/proxy_test.go`

**Interfaces:**
- Produces:
  ```go
  package proxy
  func NewRouter() *Router
  func (r *Router) Set(host, upstreamAddr string) // host normalized: lowercase, port stripped
  func (r *Router) Delete(host string)
  func (r *Router) Has(host string) bool
  func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) // unknown host: 404 "no deployment for <host>\n"; upstream down: 502
  type Config struct { HTTPAddr, HTTPSAddr string; TLS bool; Email, DataDir string }
  func Serve(ctx context.Context, r *Router, c Config) error
  ```
- Use one shared `httputil.ReverseProxy`. Its `Rewrite` looks up the upstream under an RWMutex. It sets `X-Forwarded-Proto`, `X-Forwarded-For` and `X-Forwarded-Host`, and strips any incoming `X-Forwarded-*` headers first, so the client can't spoof them.
- In the 404 body, the host is escaped and capped at 253 chars.
- Server timeouts: `ReadHeaderTimeout` 10s and `IdleTimeout` 120s. Leave `WriteTimeout` unset so streaming works.
- With TLS on: certmagic storage lives in `<DataDir>/certs` (0700). On-demand TLS decides with `r.Has(name)`, which is default deny. HTTP redirects to HTTPS except for ACME challenges. HSTS (`max-age=31536000`) is set on HTTPS responses only when the upstream didn't set its own.

- [ ] **Step 1: Write the failing tests:**
  - `TestRouterRoutes`
  - `TestRouterSwap`
  - `TestRouterNormalizesHost`: `A.Test:443` routes to `a.test`.
  - `TestUnknownHost404`
  - `TestUpstreamDown502`
  - `TestForwardedHeadersNotSpoofable`: the client sends `X-Forwarded-For: 1.2.3.4` and the upstream sees only the real client IP.
- [ ] **Step 2: Run `go test ./internal/proxy/`. Expected: FAIL.**
- [ ] **Step 3: Implement it.**
- [ ] **Step 4: Run `go test -race ./internal/proxy/`. Expected: PASS.**
- [ ] **Step 5: Commit `Add host routing proxy with on-demand TLS`.**

---

### Task 5: Deploy orchestration

**Files:**
- Create: `internal/deploy/deploy.go`, `internal/deploy/deploytest/fakes.go`
- Test: `internal/deploy/deploy_test.go`

**Interfaces:**
- Consumes: `store`, `secrets` (Task 1); `build.Request/Result` (Task 3); `runtime.RunSpec/Container` (Task 2); `proxy.Router` (Task 4).
- Produces:
  ```go
  package deploy
  type Builder interface { Build(ctx context.Context, r build.Request) (build.Result, error) }
  type Runner interface {
  	EnsureNetwork(ctx context.Context, name string) error
  	Run(ctx context.Context, s runtime.RunSpec) (runtime.Container, error)
  	Inspect(ctx context.Context, id string) (runtime.Container, bool, error)
  	WaitHealthy(ctx context.Context, addr string, timeout time.Duration) error
  	Stop(ctx context.Context, id string) error
  	RemoveImage(ctx context.Context, ref string) error
  }
  type Deployer struct {
  	Store *store.Store; Builder Builder; Runner Runner; Router *proxy.Router; Key []byte
  	BaseDomain, DataDir string
  	DrainDelay time.Duration // 2s in serve; 0 in unit tests (old container stopped synchronously)
  }
  func Host(p store.Project, baseDomain string) string // p.Name + "." + baseDomain
  func BuildLogPath(dataDir, deployID string) string   // <dataDir>/logs/<deployID>.build.log, dir 0700, file 0600
  func (d *Deployer) Deploy(ctx context.Context, projectID, ref string) (store.Deploy, error)
  func (d *Deployer) Rollback(ctx context.Context, deployID string) (store.Deploy, error)
  func (d *Deployer) Restore(ctx context.Context) error
  func (d *Deployer) SecretValues(projectID string) ([][]byte, error) // decrypted env values, for log redaction
  ```
- `*build.Builder` satisfies `Builder` and `*runtime.Runtime` satisfies `Runner`. The fakes in `deploytest` satisfy both and record calls.
- **Deploy** holds a per-project mutex:
  1. Create the deploy row with status `building`.
  2. Build to `hanrel/<name>:<deployID>`, logging to `BuildLogPath`.
  3. Set status `starting`.
  4. Decrypt the env and add `PORT=<project.Port>`.
  5. `EnsureNetwork("hanrel-<name>")`.
  6. Run `hanrel-<name>-<deployID>` with the label `hanrel.deploy=<id>` and `DefaultLimits`.
  7. `WaitHealthy` with a 60s timeout.
  8. `Router.Set(Host, addr)`.
  9. Mark the previous live deploy `superseded`, wait `DrainDelay`, then stop its container. The wait runs in a goroutine when the delay is above 0. (`ponytail:` fixed drain; track open connections per upstream if long requests matter.)
  10. Mark this deploy `live`.
  11. Prune images beyond the newest 10 deploys, never the live one.
  
  On failure: stop the new container, mark the deploy `failed` with an `Error` that never contains env values, and leave the route alone.
- **Rollback** creates a new deploy row that copies `Image`, `Commit` and `Ref` from the target, then runs steps 3 to 10. If the image is gone, it returns `image pruned`.
- **Restore:** for each `ListLiveDeploys` entry, rerun the container if it isn't running, wait for health, then `Router.Set`. Deploys left in `building` or `starting` become `failed` with the error `interrupted by restart`.

- [ ] **Step 1: Write the failing tests:**
  - `TestDeploySetsRouteAndLive`
  - `TestRedeploySupersedes`: exactly one container running, and the route points at the new addr.
  - `TestDeployFailureKeepsOldLive`: deploy 1 is still live, the route is unchanged, deploy 2 is failed, its container is stopped, and its build log exists with mode 0600.
  - `TestConcurrentDeploysSerialize`: 5 goroutines give exactly one live deploy, one running container, and four superseded.
  - `TestRollback`: the new live deploy has v1's image, and the build counter didn't change.
  - `TestRestore`
  - `TestEnvInjectedNotLeaked`: env `VERSION=2` and `TOKEN=s3cret` appear in the recorded `RunSpec.Env`, along with `PORT=3000`. A forced health failure gives a deploy `Error` that doesn't contain `s3cret`.
  - `TestRunSpecHardened`: the recorded spec has `Limits == nil` (so the runtime applies its defaults) and an empty `CapAdd`.
- [ ] **Step 2: Run `go test ./internal/deploy/`. Expected: FAIL.**
- [ ] **Step 3: Implement it.**
- [ ] **Step 4: Run `go test -race ./internal/deploy/`. Expected: PASS.**
- [ ] **Step 5: Commit `Add deploy, rollback, and restore`.**

---

### Task 6: API, CLI, end-to-end

**Files:**
- Create: `internal/api/api.go`, `cmd/hanrel/main.go`, `test/e2e/e2e_test.go` (`//go:build integration`), `README.md`
- Test: `internal/api/api_test.go`

**Interfaces:**
- Consumes: `store` (tokens, audit), `deploy.Deployer`, `secrets.Redactor`, `runtime.Runtime.Logs`.
- Produces: `func New(d *deploy.Deployer, logs LogSource) http.Handler`, where `type LogSource interface{ Logs(ctx context.Context, id string, follow bool, w io.Writer) error }`.
- **Auth:** `Authorization: Bearer <token>` is checked with `store.AuthToken`. A missing, unknown or expired token gets 401. Every handler resolves the resource inside the token's team:
  - A resource in another team returns 404.
  - A project outside the token's `ProjectID` returns 404.
  - An action missing from `Actions` returns 403.
- **Rate limit:** each remote IP gets at most 10 failed auths per minute, after which it receives 429 until the window passes. Implement with `golang.org/x/time/rate`, one limiter per IP, idle entries evicted after 10 minutes. Test: `TestFailedAuthRateLimited` (the 11th bad token in a minute gets 429, and a good token from another IP still works).
- **Actions:** `projects:create`, `projects:read`, `deploys:create`, `deploys:read`, `deploys:rollback`, `env:write`, `logs:read`, `tokens:create`, `audit:read`. Default deny: a route with no action mapping returns 403.
- **Routes:**
  | Method and path | Action | Result |
  |---|---|---|
  | `POST /api/projects` `{name, repoUrl, branch, port}` | projects:create | 201 Project; 400 on validation failure (message names the field) |
  | `GET /api/projects` | projects:read | list for the team (filtered to ProjectID if scoped) |
  | `POST /api/projects/{name}/deploys` `{ref?}` | deploys:create | 202 Deploy; ref validated |
  | `GET /api/projects/{name}/deploys` | deploys:read | newest 50 |
  | `GET /api/deploys/{id}` | deploys:read | Deploy (team check through its project) |
  | `POST /api/deploys/{id}/rollback` | deploys:rollback | 202 Deploy |
  | `PUT /api/projects/{name}/env/{key}` `{value}` | env:write | 204; value never returned anywhere |
  | `GET /api/deploys/{id}/logs?type=build\|runtime&follow=1` | logs:read | SSE; lines pass through `secrets.Redactor` with the project's `SecretValues` |
  | `POST /api/tokens` `{projectId?, actions[], ttlDays?}` | tokens:create | 201 `{token, id, expiresAt}`; actions must be a subset of the caller's; ttl at most 365 days |
  | `DELETE /api/tokens/{id}` | tokens:create | 204 |
  | `GET /api/audit` | audit:read | newest 100 for the team |
- **Middleware on every response:**
  - `http.MaxBytesReader` at 1 MiB. Bodies over that get 413.
  - JSON is decoded with `DisallowUnknownFields`.
  - Headers: `Content-Security-Policy: default-src 'none'; frame-ancestors 'none'`, `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, and `Strict-Transport-Security` when the request came in over TLS.
  - Error bodies are `{"error": "..."}` and never include env values or tokens.
- **Audit:** an entry (team, actor = token ID, action, target, remote IP) is written for project create, deploy, rollback, env write (the key only, never the value), and token create and revoke. A failed audit write fails the request (fail closed).
- **CLI:** `hanrel serve --data DIR --base-domain D --http :80 --https :443 --api 127.0.0.1:7070 [--tls --email E] [--allow-rootful]`.
  - The API binds loopback by default. Binding to a non-loopback address requires `--tls`.
  - On the first start with no tokens, it creates a default-team token with every action and a 90-day expiry, prints it once to stdout, and never writes it to disk.
  - The data dir is created 0700.
  - Client commands read `HANREL_URL` (default `http://127.0.0.1:7070`) and `HANREL_TOKEN` (required; exit 2 with a hint if missing): `project create NAME --repo URL [--branch main] [--port 3000]`, `project list`, `deploy NAME [--ref R] [--wait]`, `deploys NAME`, `rollback DEPLOY_ID`, `logs DEPLOY_ID [--build] [-f]`, `env set NAME KEY=VALUE`, `token create [--project NAME] --actions a,b [--ttl-days N]`, `token revoke ID`, `audit`.
  - `--wait` polls every 500 ms until the deploy is `live` or `failed` and exits 1 on `failed`. Use stdlib `flag` only.

- [ ] **Step 1: Write the failing API tests** with `deploytest` fakes and a real store:
  - `TestNoTokenIs401`, `TestExpiredTokenIs401`, `TestFailedAuthRateLimited`
  - `TestAuthzCrossTeam`: a team B token gets 404 on every project and deploy route for a team A project, and `GET /api/projects` doesn't list it. Table-driven over every route.
  - `TestAuthzCrossProject`: a token scoped to project A gets 404 on every project B route. Table-driven.
  - `TestMissingActionIs403`: a `deploys:read` token gets 403 on `POST .../deploys`.
  - `TestTokenCannotEscalate`: creating a token with an action the caller lacks returns 403.
  - `TestEnvNeverReturned`: after setting `TOKEN=s3cret`, no GET body contains `s3cret`.
  - `TestLogsRedacted`: the fake log source emits `secret=s3cret`, and the SSE body contains `secret=[redacted]`.
  - `TestBodyTooLarge413`, `TestUnknownFields400`, `TestSecurityHeaders`
  - `TestAuditWritten`: deploy, env set and token create each add an entry, and the env entry contains the key but not the value.
- [ ] **Step 2: Write the e2e test.**
  - Start `serve` in-process on random ports with TLS off, `--allow-rootful` when the CI daemon is rootful, and `AllowLocal` builds.
  - Create a project from a local git repo of `testdata/app`, set `VERSION=1` and `ECHO_SECRET=topsecretvalue`, deploy, and check that Host `app.localtest` returns `version=1`.
  - Check that the runtime log stream contains `secret=[redacted]` and never contains `topsecretvalue`.
  - Redeploy with `VERSION=2` while a goroutine keeps requesting. Every response must be 200, and the final one must be `version=2`.
  - Roll back and check for `version=1`.
  - Clean up the `hanrel=1` containers.
- [ ] **Step 3: Run `go test ./internal/api/` and `go test -tags integration ./test/e2e/`. Expected: FAIL.**
- [ ] **Step 4: Implement the API and CLI.** `serve` opens the store, loads the key, creates the runtime (enforcing the rootless rule), bootstraps the token, runs `Restore`, then starts the proxy and the API.
- [ ] **Step 5: Run `go test -race ./...` and `go test -tags integration ./...`. Expected: PASS.**
- [ ] **Step 6: Run `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/hanrel` and the same with `arm64`. Expected: both succeed.**
- [ ] **Step 7: Write the `README.md`:** what Phase 1 does, running `serve` locally, the CLI, tokens and scopes, and a link to `SECURITY-RULES.md`.
- [ ] **Step 8: Commit `Add API, CLI, and end-to-end test`.**

---

### Task 7: CI gates and privileges doc

**Files:**
- Create: `.github/workflows/ci.yml`, `.golangci.yml`, `docs/privileges.md`

**Interfaces:**
- Consumes: the whole module.
- CI runs on every push and PR. Pin every action by full commit SHA, with the version in a comment, and set `permissions: contents: read`.
  - Job `lint`: `go vet ./...`, golangci-lint (pinned version; enable `gosec`, `errcheck`, `staticcheck`, `bodyclose`, `sqlclosecheck`), `govulncheck ./...`, and gitleaks over the full history.
  - Job `test`: `go test -race ./...`.
  - Job `integration` on `ubuntu-24.04`: install `crun`, register it with Docker, then run `go test -tags integration ./...`. (The runner's Docker is rootful, so the e2e passes `--allow-rootful`. That's the only place it's used, and `docs/privileges.md` says so.)
- `docs/privileges.md` lists:
  - the `hanrel` user (no root)
  - `CAP_NET_BIND_SERVICE` through systemd `AmbientCapabilities`, for ports 80 and 443
  - access to the rootless Docker socket of the `hanrel` user, and why
  - the data dir (0700): SQLite, key file 0600, certs, logs
  - outbound network: git hosts, the ACME CA, container registries
  - what hanrel never does: no sudo, no host-network containers, no Docker socket inside containers

- [ ] **Step 1: Run every CI command locally** (`go vet`, `golangci-lint run`, `govulncheck`, `gitleaks detect`). Fix every finding. Never silence one without a `//nolint:<linter> // reason` that names why it's safe.
- [ ] **Step 2: Write `ci.yml` and `.golangci.yml`, and run `actionlint` on the workflow.** Expected: clean.
- [ ] **Step 3: Write `docs/privileges.md`.**
- [ ] **Step 4: Commit `Add CI security gates and privileges doc`.**
