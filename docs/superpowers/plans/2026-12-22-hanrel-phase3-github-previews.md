# hanrel Phase 3: GitHub and Previews Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A project linked to a GitHub repo deploys `main` to production on push and gives every other branch a preview (immutable per-push URL plus stable branch URL) with a check run and a PR comment, fork PRs build only after approval, previews are torn down on branch delete and PR close, and every build runs in a per-team (or per-project preview, or throwaway fork) rootless BuildKit container so no cache crosses a trust boundary. Preview hosts are covered by one DNS-01 wildcard certificate.

**Architecture:**
- Builders: `internal/runtime` creates hardened `moby/buildkit:<ver>-rootless` containers through the Docker API (exact flags from the spec); `internal/build/builders.go` registers each with `docker buildx create --driver remote docker-container://<name>`, starts it lazily, stops it after 15 min idle, and hands `Build` a builder name per scope: team (production), project preview (same-repo branches), or a throwaway per fork build.
- GitHub: `internal/github` is a small stdlib client (RS256 JWT from `crypto/rsa`, scoped installation tokens, about 15 REST calls, webhook HMAC and parsing) with a fake server in `internal/github/githubtest`. `internal/ghsync` turns webhook deliveries and the ETag poller into one `Event` stream and drives the deployer: production deploys, previews, check runs, PR comments, the fork gate, teardown and limits.
- Previews: `store` gains previews, routes (UNIQUE host), env per environment and GitHub tables; `deploy` gains preview-aware release/restore/prune keyed by `(project, preview)`; `proxy` serves `*.<base>` and `*.<preview-base>` from one DNS-01 wildcard certificate (certmagic plus `libdns/cloudflare`).

**Tech Stack:** Go 1.27 stdlib (`crypto/rsa`, `crypto/x509`, `crypto/hmac`, `encoding/base64`, `net/http`, `net/http/cgi` in tests, `encoding/json`), the existing moby client and certmagic v0.25.6, BuildKit rootless image (pinned by digest), buildx remote driver, git 2.43 (`GIT_CONFIG_*` env). New Go dependency: `github.com/libdns/cloudflare` only.

**Spec:** `docs/superpowers/specs/2026-12-21-hanrel-design.md` (the "Phase 3 decisions (2026-12-22)" section is binding; it overrides the research where they differ). Roadmap item 3: `docs/superpowers/plans/2026-12-21-hanrel-roadmap.md`. Research with endpoints, flags and the URL scheme: `.superpowers/phase3-github.md`, `.superpowers/phase3-buildkit.md` (local only; executors read them). Local test setup: `docs/rootless-local.md`. **Security:** `SECURITY-RULES.md` applies to every task and overrides this plan. If a step would weaken a rule beyond the one exception the spec approves (builder container seccomp, systempaths, no-new-privileges), stop and ask Harshit.

## Global Constraints

- Builder container, verbatim from the spec: `moby/buildkit:<ver>-rootless` pinned by digest, created by hanrel through the Docker API, on `docker0` only (network `bridge`, never a custom bridge), user 1000, `CapDrop ALL`, `CapAdd SETUID SETGID`, read-only rootfs plus tmpfs, memory, CPU and PID limits, one state volume per builder, read-only bind of subuid/subgid files sized to hanrel's own subuid range, `buildkitd.toml` with no insecure entitlements, GC at 5 GB, frontend allowlist `docker/dockerfile` and the pinned Railpack frontend. Approved exception, builder container only: no Docker default seccomp, `systempaths=unconfined`, no `no-new-privileges`. Never `Privileged`.
- `daemon.json` gains `"icc": false`. Builders start lazily and stop after 15 min idle. The Railpack planner image stays on the `default` builder; every user build uses a scoped builder.
- Cache scopes: production builds use the team builder; same-repo branch previews use a per-project preview builder that production never reads; fork PR builds use a throwaway builder removed after the build. No scope ever reads another's state volume.
- `--provenance=false`, `--load` and `--builder <scoped name>` on every user `docker buildx build`. Never `--allow` or `--network`.
- Installation tokens reach git only as `GIT_CONFIG_COUNT/KEY_0/VALUE_0` env (`http.<scheme>://<host>/.extraHeader`, `Authorization: Basic base64("x-access-token:"+token)`), never in URLs, argv, `.git`, build secrets, the planner, or images; token and its base64 form are redacted. Builds fetch by commit SHA; the fetched HEAD must equal the expected SHA.
- Webhooks: `X-Hub-Signature-256` checked with `hmac.Equal` before any parsing, unsigned or SHA-1 only rejected with 401, `X-GitHub-Delivery` dedupe, 5 MiB cap (413), reconcile every 10 min and at startup. Polling: branches and open pulls with ETags, 30 s default, `X-Poll-Interval` honoured.
- Checks API (not commit statuses), one check run `hanrel / <project>` per head SHA. Fork PRs: no build before a write or admin collaborator (button) or a `previews:approve` token holder (CLI) approves that exact head SHA; no env unless the project opts in.
- Preview limits: 2 concurrent preview builds box wide, a newer push cancels that preview's queued build, 10 live previews per project (oldest by last push stopped first), 7 day idle stop. Closing a PR tears down its preview; the next push rebuilds.
- Hosts: branch `<project>-git-<label>`, fork PR `<project>-git-pr-<n>`, per push `<project>-dpl-<10 base32>`, all under the preview domain (defaults to the base domain). Project names may not contain `-git-` or `-dpl-` or start with `xn--`.
- New Go dependencies: `github.com/libdns/cloudflare` pinned to one tagged version that requires `libdns v1` (exact version in `go.mod`, `govulncheck` clean). No go-github, no ghinstallation, no JWT library, no oauth2. Anything else needs a written justification in the task and Harshit's OK.
- Subprocesses: `exec.CommandContext(name, args...)` only, `WaitDelay` set, env from `childEnv`. No `sh -c` in Go.
- Every new API route checks authorization; add each to the cross-team and cross-project authz tables in `internal/api/api_test.go`. `settings:admin` routes accept only tokens of `store.DefaultTeam` (others get 404). Every state change is audited.
- Build tags: `integration` (Docker Desktop, rootful), `rootless` (the rootless box via `scripts/rootless-local.sh`, and CI). Local commands always set `DOCKER_HOST=unix:///var/run/docker.sock` for `integration`.
- CI: exactly two runs this phase. The Task 1 spike, and one run at phase end (Task 16). Every other check is local. Read a run once with `GH_TOKEN=$(gh auth token -u blameharry) gh run list -R blameharry/hanrel -L 1`; never poll.
- Outward-facing actions on GitHub or Cloudflare (creating an App, a repo, a DNS record, a real certificate) happen only in Task 17, and only after the controller asks Harshit and gets a yes.
- No em dashes or en dashes anywhere. No AI attribution in commits. Ponytail: no interface with one implementation, no speculative config, `ponytail:` comments on every deliberate ceiling.

## Review Focus

1. An installation token never shows up in the build log, a git error message, `.git`, the image, argv or a failed deploy's `error`, including when the fetch fails. Test: Task 7 `TestCloneTokenNotLeaked`, `TestCloneTokenNotLeakedOnFailure`.
2. A push to a fork PR after approval never builds the new, unapproved head, including the race where the push lands between approval and fetch. Test: Task 11 `TestForkApprovalResetOnSynchronize`, `TestForkFetchMismatchFails`.
3. A branch name can never take over another branch's, another project's, or the API's host (`Feat/A` vs `feat-a`, project `foo` branch `bar` vs a project named `foo-git-bar`, a branch that slugs to empty). Test: Task 2 `TestPreviewLabelDistinct`; Task 9 `TestRouteHostUnique`.
4. A preview never receives production env or production build output: same repo Dockerfile with a `RUN --mount=type=secret` step on main and a branch produces different layers, and the preview container has only preview env. Test: Task 4 `TestPreviewBuilderNoProductionLayer`; Task 9 `TestPreviewGetsPreviewEnv`.
5. Closing a PR or deleting a branch while its build runs leaves no container, route or image behind once the build ends. Test: Task 12 `TestTeardownDuringBuild`.

---

## File Structure

```
internal/build/pins.go                    + buildkitImage, dockerfileFrontend allowlist   (Task 1)
internal/build/builder_gate_test.go       rootless BuildKit feasibility gate (rootless)     (Task 1)
install/egress/daemon.json                + "icc": false, default-address-pools             (Tasks 1, 9)
internal/validate/validate.go             reserved infixes in ProjectName                   (Task 2)
internal/deploy/hosts.go                  PreviewLabel, PRLabel, DeployLabel, PreviewHost   (Task 2)
internal/runtime/builder.go               BuilderSpec, StartBuilder, StopBuilder, ...       (Task 3)
internal/build/builders.go                Builders: scopes, lazy start, idle stop, cleanup  (Tasks 3, 4)
internal/build/buildkitd.toml             embedded buildkitd config                         (Task 3)
internal/build/build.go                   Request.Scope, GitToken, WantCommit, FetchRef     (Tasks 3, 7)
internal/github/{jwt,client,webhook}.go   stdlib App JWT, tokens, REST, HMAC, events        (Tasks 5, 8)
internal/github/githubtest/server.go      fake GitHub (REST + git http-backend)             (Tasks 5, 7)
internal/store/schema.sql, store.go       github_*, previews, routes, env.environment       (Tasks 6, 9)
internal/store/github.go, previews.go     store methods for the new tables                  (Tasks 6, 9)
internal/deploy/deploy.go, preview.go     preview deploys, routes, restore, prune, teardown (Tasks 9, 12)
internal/ghsync/{controller,checks,fork,teardown,poll}.go  events to deploys               (Tasks 10 to 13)
internal/api/github.go                    app setup, link, webhook, previews, settings      (Tasks 6, 8, 10, 11, 14)
internal/proxy/proxy.go                   wildcard DNS-01, decision rules, retired page     (Tasks 9, 14)
internal/serve/serve.go                   wiring, flags, startup cleanup                    (Tasks 3, 6, 10, 13, 14)
cmd/hanrel/main.go, github.go             github setup/link, previews, dns, env --preview   (Tasks 6, 9, 11, 14)
test/e2e/previews_test.go                 end to end with fake GitHub (rootless)            (Tasks 10 to 13)
test/e2e/bench_test.go                    + warm preview on per-team builders               (Task 15)
docs/privileges.md, README.md             updated by the task that changes the behavior
```

---

### Task 1: Feasibility gate for the rootless per-team BuildKit container

Nothing else in this phase starts until this gate passes in both places. It runs locally in the rootless box and in **one CI spike on ubuntu-24.04**, because only the GitHub runner has AppArmor's `kernel.apparmor_restrict_unprivileged_userns=1` (the local LinuxKit kernel has no AppArmor, `docs/rootless-local.md`). **This spike is the only mid-phase CI run allowed.** If any gate assertion fails in either place, stop and report to Harshit with the failing output and the flag set tried; do not start Task 3. The known alternative is option C from `.superpowers/phase3-buildkit.md` (one `rootlesskit buildkitd` systemd user unit per team, no container flag exceptions, isolation equal to today); it needs Harshit's go-ahead and a replan of Tasks 3 and 4.

**Files:**
- Create: `internal/build/builder_gate_test.go` (`//go:build rootless`), `internal/build/testdata/gate/bk-secret/Dockerfile`, `internal/build/testdata/gate/bk-probe/Dockerfile`
- Modify: `internal/build/pins.go`, `internal/build/pins_test.go`, `install/egress/daemon.json` (`"icc": false`), `.github/workflows/ci.yml` (rootless job: also run `-test.run 'TestRailpackGate|TestBuilderGate'`). Outcomes go in `.superpowers/phase3-ledger.md` (local, not committed)

**Interfaces:**
- Produces (`pins.go`):
  ```go
  const BuildKitVersion = "v0.<x>.<y>"
  const buildkitImage = "moby/buildkit:" + BuildKitVersion + "-rootless@sha256:<64 hex>" // index digest
  // frontendAllow is buildkitd.toml's gateway allowlist: exactly these two repositories.
  var frontendAllow = []string{"docker.io/docker/dockerfile", "ghcr.io/railwayapp/railpack-frontend"}
  ```
- Produces (recorded in the ledger, consumed by Task 3): the exact working `HostConfig` (caps, `SecurityOpt`, tmpfs paths and sizes), the subuid line formula, the buildkitd `--addr`, whether `DAC_OVERRIDE` was needed, measured `--load` overhead, builder cold start time.

- [ ] **Step 1: Write `TestPinsAreDigests` additions (unit):** `buildkitImage` matches `-rootless@sha256:[0-9a-f]{64}$`; `frontendAllow` has exactly the two entries above.
- [ ] **Step 2: Run `go test ./internal/build/ -run TestPinsAreDigests`. Expected: FAIL (no `buildkitImage`).**
- [ ] **Step 3: Pin the image.** `docker buildx imagetools inspect moby/buildkit:<ver>-rootless` for the latest release at execution time; record the index digest.
- [ ] **Step 4: Write `TestBuilderGate` (tag `rootless`, runs as `hanrel`)** with a test-local helper that creates the container through the moby client (no `docker run` string building) using exactly: image `buildkitImage`, name `hanrel-bk-gate`, network `bridge`, `User "1000:1000"`, `CapDrop ["ALL"]`, `CapAdd ["SETUID","SETGID"]`, `SecurityOpt ["seccomp=unconfined","apparmor=unconfined","systempaths=unconfined"]`, no `no-new-privileges`, `ReadonlyRootfs true`, tmpfs `/run/user/1000` and `/home/user/.local/tmp` (size 64m, mode 0700, uid 1000), memory 2 GiB, 2 CPUs, `PidsLimit 4096`, volume `hanrel-bk-gate-state:/home/user/.local/share/buildkit`, ro binds of a temp `buildkitd.toml` (`insecure-entitlements = []`, `[worker.oci] gc = true, maxUsedSpace = "5GB"`, `[frontend."gateway.v0"] allowedRepositories = frontendAllow`) and of temp `subuid`/`subgid` files `user:1001:<n>` where `n` is hanrel's subuid count from `/etc/subuid` minus 1000, label `hanrel=1`, restart `no`, `Cmd ["--addr","unix:///run/user/1000/buildkit/buildkitd.sock","--config","/home/user/.config/buildkit/buildkitd.toml"]`. Subtests, each must pass:
  - `starts`: `docker buildx create --name hanrel-bk-gate --driver remote docker-container://hanrel-bk-gate` then `docker buildx inspect --bootstrap hanrel-bk-gate` succeeds within 30 s; log the cold start time. If newuidmap fails, retry once with `CapAdd` plus `DAC_OVERRIDE` and record which set worked.
  - `cached-build`: build `testdata/gate/next` (from Phase 2) twice with `--builder hanrel-bk-gate --load --provenance=false`, editing one source file in between; second log shows `CACHED` on the install step; the loaded image runs and answers.
  - `load-cost`: log `load=<d>` as the difference between the warm build with `--load` and the same warm build with `--output type=cacheonly`.
  - `seccomp-in-steps`: a `RUN grep Seccomp: /proc/self/status` step prints `Seccomp:\t2` (BuildKit's own profile applies to steps).
  - `no-insecure`: a `RUN --security=insecure true` build and a `RUN --network=host true` build both fail; the log names the entitlement.
  - `frontend-allowlist`: a Dockerfile with `# syntax=docker.io/tonistiigi/dockerfile:labs` (any repo outside `frontendAllow`) fails; the Railpack frontend by digest (`BUILDKIT_SYNTAX`) still builds the Phase 2 node plan.
  - `egress-run`: `testdata/gate/bk-probe/Dockerfile` probes `169.254.169.254:80`, `$EGRESS_PRIVATE_IP:18080`, `10.0.2.2:18081` (BLOCKED, each within 2 s) and `https://github.com/` (OPEN), reusing the Phase 2 probe format.
  - `egress-fetch`: buildkitd's own fetches are blocked too: `ADD http://169.254.169.254/ /x` and `ADD http://$EGRESS_PRIVATE_IP:18080/ /x` fail; `FROM $EGRESS_PRIVATE_IP:18080/x` fails to resolve the image.
  - `icc-off`: a second builder `hanrel-bk-gate2` runs `nc -l -p 9999` via a long `RUN`; a step in `hanrel-bk-gate` cannot connect to `hanrel-bk-gate2`'s docker0 IP on 9999; with the same listener in a plain container on a project bridge the step is also BLOCKED (private range).
  - `uid-mapped`: seen from the box, every process of the builder container (`ps -o uid= --ppid <container init pid>` recursively) runs as a hanrel subuid, never hanrel's own uid; a step's `cat /proc/self/uid_map` shows a nested map inside the container's range.
  - Cleanup removes both containers, their volumes and buildx entries on every path.
- [ ] **Step 5: Add `"icc": false` to `install/egress/daemon.json`. Run locally:** `scripts/rootless-local.sh down` (the box must pick up the new daemon.json), then `GOOS=linux GOARCH=arm64 go test -c -tags rootless -o /tmp/build.test ./internal/build/ && scripts/rootless-local.sh run internal/build /tmp/build.test -test.v -test.run TestBuilderGate`. Expected: PASS on every subtest except that AppArmor is not exercised locally. Also rerun `TestRailpackGate` and the e2e egress suite (`go test -c -tags rootless,integration -o /tmp/e2e.test ./test/e2e && scripts/rootless-local.sh run test/e2e /tmp/e2e.test -test.v -test.run 'TestEgress|TestEndToEnd'`) to prove `icc: false` breaks nothing. Expected: PASS.
- [ ] **Step 6: Commit `Gate the rootless per-team BuildKit container` and push the branch once (the CI spike).** Read the one run (no polling). Expected: `TestBuilderGate` PASS in the `rootless` job on ubuntu-24.04. On failure: stop, report to Harshit with the output, name option C as the alternative, and wait.
- [ ] **Step 7: Record in the ledger:** final HostConfig, subuid formula, cap set, cold start, `load=` on the runner and locally.

---

### Task 2: Reserved project names and preview host labels

**Files:**
- Create: `internal/deploy/hosts.go`, `internal/deploy/hosts_test.go`
- Modify: `internal/validate/validate.go`, `internal/validate/validate_test.go`, `internal/serve/serve.go` (warn at startup for existing projects whose names are now reserved), `README.md`

**Interfaces:**
- Produces (`validate`): `ProjectName` also rejects names containing `-git-` or `-dpl-` and names whose characters 3 and 4 are `--` (covers `xn--`; Let's Encrypt refuses other reserved LDH labels too), each with a message naming the rule.
- Produces (`deploy/hosts.go`):
  ```go
  // PreviewLabel is the branch label: <project>-git-<slug> when branch is already a
  // clean lowercase label that fits, else <project>-git-<slug-truncated>-<h6>,
  // h6 = first 6 hex of sha256(branch). ErrInvalid if even the hashed form cannot fit 63.
  func PreviewLabel(project, branch string) (string, error)
  func PRLabel(project string, pr int) (string, error)          // <project>-git-pr-<n>
  func DeployLabel(project, deployID string) (string, error)    // <project>-dpl-<10 lowercase base32 of sha256(deployID)>
  func PreviewHost(label, previewDomain string) string          // label + "." + previewDomain
  ```
  Slug: lowercase, every run outside `[a-z0-9]` becomes one `-`, trim `-`. An empty slug, and a slug matching `^pr-[0-9]+$` (so it can never equal a `PRLabel`), always take the hashed form.

- [ ] **Step 1: Write the failing tests**
  - `TestProjectNameReserved` (validate): `foo-git-bar`, `a-dpl-b`, `xn--abc`, `ab--c` rejected; `git`, `dpl`, `foo-gitx`, `a-b-c` accepted.
  - `TestPreviewLabel` table: (`web`, `feature`) is `web-git-feature`; (`web`, `feat/a`), (`web`, `Feat-A`), (`web`, `feat-a`) give three distinct labels and only `feat-a` has no hash; (`web`, `___`) is `web-git-<h6>`; a 200 char branch gives a 63 char label ending `-<h6>` with no `--` before the hash; every output matches `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`.
  - `TestPreviewLabelDistinct`: for project `foo` no branch label equals a valid project name (`validate.ProjectName` rejects every output, because each contains `-git-`); `PRLabel("foo", 7) == "foo-git-pr-7"` and `PreviewLabel("foo","pr-7")` differs from it (hashed: `pr-7` is a clean label, so the rule adds the hash when the slug starts with `pr-` followed by digits).
  - `TestDeployLabel`: 10 chars of `[a-z2-7]`, stable for one ID, distinct for two IDs; a 49 char project name returns `ErrInvalid` with a message saying preview URLs need names of at most 48 characters.
- [ ] **Step 2: Run `go test ./internal/validate/ ./internal/deploy/ -run 'Reserved|Label'`. Expected: FAIL.**
- [ ] **Step 3: Implement. README: a short "Preview URLs" section with the three host forms and the reserved name rules.**
- [ ] **Step 4: Run `go test -race ./...`. Expected: PASS.**
- [ ] **Step 5: Commit `Reserve preview infixes in project names and derive preview host labels`.**

---

### Task 3: Per-team builders for production builds

**Files:**
- Create: `internal/runtime/builder.go`, `internal/runtime/builder_test.go` (integration), `internal/build/builders.go`, `internal/build/builders_test.go`, `internal/build/buildkitd.toml.tmpl`
- Modify: `internal/build/build.go`, `internal/build/build_test.go`, `internal/deploy/deploy.go`, `internal/deploy/deploy_test.go`, `internal/serve/serve.go`, `docs/privileges.md`, `README.md`

**Interfaces:**
- Consumes: `buildkitImage`, `frontendAllow` (Task 1); the HostConfig, subuid formula and cap set recorded by Task 1.
- Produces (`runtime`):
  ```go
  type BuilderSpec struct {
      Name       string // ^hanrel-bk[pf]?-[a-z0-9_]{1,40}$
      Image      string
      ConfigFile string // absolute host path, bound ro at /home/user/.config/buildkit/buildkitd.toml
      SubIDFile  string // absolute host path, bound ro at /etc/subuid and /etc/subgid
      Labels     map[string]string // hanrel=1 and hanrel.builder=<kind> always added
  }
  var BuilderLimits = Limits{NanoCPUs: 2e9, MemoryBytes: 2 << 30, PIDs: 4096}
  func (r *Runtime) StartBuilder(ctx context.Context, s BuilderSpec) error  // create if missing with the Task 1 HostConfig, start if stopped; idempotent
  func (r *Runtime) StopBuilder(ctx context.Context, name string) error     // label checked like Stop
  func (r *Runtime) RemoveBuilder(ctx context.Context, name string) error   // container and <name>-state volume
  func (r *Runtime) Builders(ctx context.Context, kind string) ([]string, error) // names by label
  ```
- Produces (`build/builders.go`):
  ```go
  type ScopeKind string
  const (ScopeTeam ScopeKind = "team"; ScopePreview ScopeKind = "preview"; ScopeFork ScopeKind = "fork")
  type Scope struct { Kind ScopeKind; ID string } // ID: team ID, project ID, or deploy ID; ^[a-z0-9_]{1,40}$
  func (s Scope) Name() string // hanrel-bk-<id>, hanrel-bkp-<id>, hanrel-bkf-<id>
  type Builders struct {
      Runtime  *runtime.Runtime
      ConfDir  string        // <data dir>/buildkit, 0700; holds buildkitd.toml and subid
      IdleStop time.Duration // 15 * time.Minute in serve
  }
  // Acquire starts (or reuses) s's builder, registers it with buildx once, waits for
  // `docker buildx inspect --bootstrap`, and returns the buildx name plus release.
  func (b *Builders) Acquire(ctx context.Context, s Scope, log io.Writer) (name string, release func(), err error)
  func (b *Builders) Run(ctx context.Context) // every minute: stop builders idle longer than IdleStop with no holder
  ```
- `build.Request` gains `Scope Scope`; `Builder` gains `Builders *Builders` (nil: `--builder default`, tests and dev only). `buildxArgs(builder, tag, dockerfile, ctxDir, secretFiles, extra...)` takes the builder name first.
- `deploy.build` passes `Scope{ScopeTeam, p.TeamID}` for production deploys.
- `serve` sets `Builders` always, writes `buildkitd.toml` (rendered from the template, GC `5GB`, allowlist from `frontendAllow`, `[history] maxAge = 86400, maxEntries = 50`, `max-parallelism = 2`) and the subid file (`user:1001:<n>` per Task 1) into `ConfDir` at startup, and runs `Builders.Run`.

- [ ] **Step 1: Write the failing tests**
  - `TestScopeName` (unit): `{team, tm_ab12}` is `hanrel-bk-tm_ab12`; `{preview, p_x}` is `hanrel-bkp-p_x`; `{fork, d_y}` is `hanrel-bkf-d_y`; IDs with `-`, `/`, uppercase or 41 chars error.
  - `TestBuildxArgsBuilder` (unit): argv starts `buildx build --builder hanrel-bk-tm_a --provenance=false --load`; never `--allow` or `--network`.
  - `TestBuildkitdToml` (unit): rendered file has `insecure-entitlements = []`, `maxUsedSpace = "5GB"`, `allowedRepositories` equal to `frontendAllow`, and no `security.insecure` or `network.host` anywhere.
  - `TestDeployUsesTeamScope` (deploy unit): a deploy's fake builder request has `Scope == {team, p.TeamID}`.
  - `TestStartBuilderHardening` (runtime, integration on Docker Desktop): inspect shows network `bridge`, user `1000:1000`, `CapDrop [ALL]`, `CapAdd` exactly the Task 1 set, `Privileged false`, `ReadonlyRootfs true`, `SecurityOpt` exactly the approved three, the limits of `BuilderLimits`, both ro binds, the state volume, labels `hanrel=1` and `hanrel.builder=team`; a second `StartBuilder` is a no-op; a name `hanrel-bk-../x` errors before any API call.
  - `TestBuildersIdleStop` (integration): `IdleStop` 2 s; after `Acquire` plus `release`, the container is stopped within 70 s; while a holder has not released, it is not stopped.
  - `TestTeamBuildersDoNotShareCacheMounts` (rootless): team A builds a repo Dockerfile with `RUN --mount=type=cache,id=shared,target=/c sh -c 'echo A > /c/f'`; team B builds `RUN --mount=type=cache,id=shared,target=/c cat /c/f || echo empty` and sees `empty`.
  - `TestTeamBuildersDoNotShareSecretLayers` (rootless): same public Dockerfile and context, `RUN --mount=type=secret,id=K,env=K sh -c 'echo $K > /k'`; team A with `K=a`, team B with `K=b`; B's image `/k` is `b` (no cross-team layer hit).
- [ ] **Step 2: Run `go test ./internal/build/ ./internal/deploy/`. Expected: compile failure.**
- [ ] **Step 3: Implement. `docs/privileges.md`: new "Build containers (per-team BuildKit)" section with every flag, the approved exception (no Docker default seccomp, `systempaths=unconfined`, no `no-new-privileges`, why each is needed: nested userns, per-step `/proc`, setuid `newuidmap`), what still applies (BuildKit's own seccomp and process sandbox per step, uid 1000 mapped to a hanrel subuid, docker0 behind the egress table, `icc: false`), and the residual risk. Rewrite "Build cache isolation": cross-team leaks (cache mounts, secret-mount layers, local image store) are closed; projects in one team still share their team's builder. README: builders, idle stop, the `--load` cost.**
- [ ] **Step 4: Run:**
  - `go test -race ./...`
  - `DOCKER_HOST=unix:///var/run/docker.sock go test -tags integration ./internal/runtime/ ./internal/build/ -run 'Builder|Builders'`
  - `GOOS=linux GOARCH=arm64 go test -c -tags rootless -o /tmp/build.test ./internal/build/ && scripts/rootless-local.sh run internal/build /tmp/build.test -test.v -test.run 'TestTeamBuilders|TestRailpackGate'`
  - Expected: PASS. Existing integration tests that build stay on `default` (nil `Builders`).
- [ ] **Step 5: Commit `Build every production deploy in its team's rootless BuildKit container`.**

---

### Task 4: Preview and fork builder scopes

**Files:**
- Modify: `internal/build/builders.go`, `internal/build/builders_test.go`, `internal/serve/serve.go`, `docs/privileges.md`

**Interfaces:**
- Consumes: `Builders`, `Scope`, `StartBuilder`, `RemoveBuilder`, `Builders(ctx, kind)` (Task 3).
- Produces: `Acquire` for `ScopePreview` uses its own builder and state volume per project (same flags and config); for `ScopeFork` creates a fresh builder whose `release` stops it and calls `RemoveBuilder` and `docker buildx rm` on a fresh context, always. `func (b *Builders) Cleanup(ctx context.Context) error` removes every `hanrel.builder=fork` container and volume (crash leftovers); serve calls it at startup before the API listens.
- `ponytail:` at the preview scope: one preview builder per project means a project's first preview build is cold and previews never read production cache (spec: production never reads preview cache; reading the other way would leak production secret-mount layers into previews).

- [ ] **Step 1: Write the failing tests**
  - `TestForkBuilderRemoved` (integration): after `Acquire({fork, d_1})` and `release`, no container named `hanrel-bkf-d_1`, no volume `hanrel-bkf-d_1-state`, and `docker buildx ls` has no such builder; same when the ctx was cancelled mid build.
  - `TestCleanupRemovesForkLeftovers` (integration): a fork builder created and not released is removed by `Cleanup`; team and preview builders are untouched.
  - `TestPreviewBuilderNoProductionLayer` (rootless): repo Dockerfile with `RUN --mount=type=secret,id=K,env=K sh -c 'echo $K > /k'`; build in `{team, t}` with `K=prod`, then the same commit in `{preview, p}` with `K=preview`; the preview image's `/k` is `preview`; then a cache mount written by the preview build (`id=x`) is not visible to the next team build.
  - `TestForkBuilderCold` (rootless): two fork builds of the same repo share nothing: the second log has no `CACHED` step.
- [ ] **Step 2: Run them. Expected: FAIL.**
- [ ] **Step 3: Implement. `docs/privileges.md`: the three scopes, what each can read, fork builders removed after every build and at startup.**
- [ ] **Step 4: Run `go test -race ./...`, `DOCKER_HOST=unix:///var/run/docker.sock go test -tags integration ./internal/build/ -run 'Fork|Cleanup'`, and the rootless binary with `-test.run 'TestPreviewBuilder|TestForkBuilder'` through `scripts/rootless-local.sh`. Expected: PASS.**
- [ ] **Step 5: Commit `Give previews a per-project builder and forks a throwaway one`.**

---

### Task 5: Stdlib GitHub client, App JWT, installation tokens, fake GitHub

**Files:**
- Create: `internal/github/jwt.go`, `internal/github/jwt_test.go`, `internal/github/client.go`, `internal/github/client_test.go`, `internal/github/githubtest/server.go`

**Interfaces:**
- Produces (`github`):
  ```go
  type App struct { ID int64; ClientID string; Key *rsa.PrivateKey }
  func ParseKey(pemBytes []byte) (*rsa.PrivateKey, error) // PKCS#1, PKCS#8 fallback, RSA >= 2048 only
  func (a App) JWT(now time.Time) (string, error)          // RS256; iat now-60s, exp now+9m, iss ClientID (AppID string if empty)
  type Client struct {
      BaseURL string       // https://api.github.com
      HTTP    *http.Client // 30 s timeout
      App     App
  }
  type Token struct { Value string; Expires time.Time }
  // InstallationToken returns a token narrowed to one repo and perms, cached in memory per
  // (installation, repo, perms) and refreshed when under 5 minutes remain. Never persisted.
  func (c *Client) InstallationToken(ctx context.Context, inst, repoID int64, perms map[string]string) (Token, error)
  type Conversion struct { ID int64; Slug, ClientID, ClientSecret, WebhookSecret, PEM, HTMLURL string }
  func (c *Client) ConvertManifest(ctx context.Context, code string) (Conversion, error)
  type Repo struct { ID int64; Owner, Name, DefaultBranch string; Installation int64 }
  func (c *Client) RepoInstallation(ctx context.Context, owner, name string) (Repo, error)
  func (c *Client) Installations(ctx context.Context) ([]Installation, error) // Installation{ID int64; Account string; Suspended bool}
  type CheckRun struct { ID int64; Name, HeadSHA, Status, Conclusion, Title, Summary, DetailsURL string; Actions []CheckAction }
  type CheckAction struct { Label, Description, Identifier string }
  func (c *Client) CreateCheckRun(ctx context.Context, r Repo, cr CheckRun) (int64, error)
  func (c *Client) UpdateCheckRun(ctx context.Context, r Repo, cr CheckRun) error
  func (c *Client) CreateComment(ctx context.Context, r Repo, pr int, body string) (int64, error)
  func (c *Client) UpdateComment(ctx context.Context, r Repo, id int64, body string) error
  func (c *Client) Permission(ctx context.Context, r Repo, user string) (string, error) // admin|maintain|write|triage|read|none
  type Branch struct { Name, SHA string }
  type Pull struct { Number int; HeadSHA, HeadRef string; HeadRepoID, BaseRepoID int64; Fork bool; User string }
  // Branches and OpenPulls follow Link pagination, send If-None-Match, and return
  // notModified on 304 plus the X-Poll-Interval value (0 if absent).
  func (c *Client) Branches(ctx context.Context, r Repo, etag string) (bs []Branch, newETag string, notModified bool, poll time.Duration, err error)
  func (c *Client) OpenPulls(ctx context.Context, r Repo, etag string) (ps []Pull, newETag string, notModified bool, poll time.Duration, err error)
  func (c *Client) Pull(ctx context.Context, r Repo, n int) (Pull, error)
  ```
  Repo-scoped calls use an installation token with the narrowest perms: clone `{contents: read}`, checks `{checks: write}`, comments `{pull_requests: write}`, reads `{metadata: read}` or the matching read. Responses are size-capped (`io.LimitReader`, 10 MiB) and every error message omits tokens. One mutex per installation serializes calls; writes are spaced 1 s (`ponytail:` naive spacing for GitHub's secondary limits; a token bucket if real traffic hits them).
- Produces (`githubtest`):
  ```go
  type Server struct { *httptest.Server; Key *rsa.PrivateKey; AppID int64; WebhookSecret string }
  func New(t *testing.T) *Server // TLS; verifies every JWT with Key's public key (alg, iat, exp, iss) and every installation token it minted
  func (s *Server) Client() *github.Client
  func (s *Server) AddRepo(owner, name string, id, inst int64) github.Repo
  func (s *Server) SetBranch(r github.Repo, name, sha string)
  func (s *Server) DeleteBranch(r github.Repo, name string)
  func (s *Server) OpenPR(r github.Repo, p github.Pull)
  func (s *Server) ClosePR(r github.Repo, n int)
  func (s *Server) SetPermission(r github.Repo, user, perm string)
  func (s *Server) ServeGit(r github.Repo, dir string) // git http-backend via net/http/cgi at /<owner>/<name>.git, requires Basic x-access-token:<a token it minted for r with contents:read>
  func (s *Server) Calls(method, pathPrefix string) []Call // Call{Method, Path string; Body []byte; Token string}
  func (s *Server) CheckRuns(r github.Repo) []github.CheckRun
  func (s *Server) Comments(r github.Repo, pr int) []string
  func (s *Server) Sign(body []byte) string // "sha256=" + hex HMAC with WebhookSecret
  func (s *Server) FailNext(method, pathPrefix string, status int) // canned 403 secondary limit etc.
  ```

- [ ] **Step 1: Write the failing tests**
  - `TestJWT` (unit): split into three base64url parts; header exactly `{"alg":"RS256","typ":"JWT"}`; claims `iat == now-60`, `exp == now+540`, `iss == ClientID`; `rsa.VerifyPKCS1v15` with the public key passes; one flipped byte fails.
  - `TestParseKey`: PKCS#1 and PKCS#8 test keys parse; a 1024 bit key, an EC key, and garbage error.
  - `TestInstallationTokenScopedAndCached` (fake): request body is `{"repository_ids":[42],"permissions":{"contents":"read"}}`; a second call within the window makes no request; a token expiring in 4 minutes is refreshed.
  - `TestBranchesETag` (fake): first call returns branches and an ETag; second with that ETag returns `notModified` and the fake's `X-Poll-Interval: 60` as `60s`; pagination over two pages returns 150 branches.
  - `TestClientErrorsOmitToken` (fake): a 500 on a repo call returns an error that contains neither the token nor `Authorization`.
  - `TestCreateCheckRunActions` (fake): body has `actions[0].identifier == "approve"`, label at most 20 chars, description at most 40.
- [ ] **Step 2: Run `go test ./internal/github/...`. Expected: compile failure.**
- [ ] **Step 3: Implement with `net/http`, `encoding/json` and small typed structs.**
- [ ] **Step 4: Run `go test -race ./internal/github/...`. Expected: PASS.**
- [ ] **Step 5: Commit `Add a stdlib GitHub App client and a fake GitHub for tests`.**

---

### Task 6: GitHub App setup from the CLI and repo linking

**Files:**
- Create: `internal/store/github.go`, `internal/store/github_test.go`, `internal/api/github.go`, `internal/api/github_test.go`, `cmd/hanrel/github.go`, `cmd/hanrel/github_test.go`
- Modify: `internal/store/schema.sql`, `internal/store/store.go` (migrations), `internal/api/api.go` (actions, routes), `internal/api/api_test.go`, `internal/serve/serve.go` (`Options.GitHubAPI` test seam, `--github-poll` flag plumbed), `cmd/hanrel/main.go`, `README.md`

**Interfaces:**
- Consumes: `github.Client`, `ConvertManifest`, `RepoInstallation`, `Installations`, `ParseKey` (Task 5); `secrets.Seal/Open`.
- Produces (schema, migrations in `Open` like `private_egress`):
  ```sql
  CREATE TABLE IF NOT EXISTS github_app (id INTEGER PRIMARY KEY CHECK (id = 1), app_id INTEGER NOT NULL, slug TEXT NOT NULL,
    client_id TEXT NOT NULL, pem BLOB NOT NULL, webhook_secret BLOB NOT NULL, client_secret BLOB NOT NULL, created_at INTEGER NOT NULL); -- BLOBs sealed
  CREATE TABLE IF NOT EXISTS github_installations (id INTEGER PRIMARY KEY, team_id TEXT NOT NULL REFERENCES teams(id),
    account TEXT NOT NULL, suspended INTEGER NOT NULL DEFAULT 0);
  -- projects gain: github_repo_id INTEGER NOT NULL DEFAULT 0, github_repo TEXT NOT NULL DEFAULT '' (owner/name, refreshed from events),
  --                installation_id INTEGER NOT NULL DEFAULT 0, fork_preview_env INTEGER NOT NULL DEFAULT 0
  CREATE UNIQUE INDEX IF NOT EXISTS projects_github_repo ON projects(github_repo_id) WHERE github_repo_id != 0;
  ```
- Produces (`store`): `SaveGitHubApp(key []byte, c github.Conversion) error` (one row; seals pem, webhook and client secrets), `GitHubApp(key []byte) (app github.App, webhookSecret []byte, slug string, err error)`, `LinkRepo(teamID, project string, r github.Repo) (Project, error)` (binds the installation to `teamID` on first use; `ErrNotFound` if it is bound to another team or the project is another team's), `ProjectByRepo(repoID int64) (Project, error)`, `SetInstallationSuspended(id int64, on bool) error`.
- Produces (`api`): actions `settings:admin`, `previews:read`, `previews:approve` added to `allActions`. Routes:
  - `GET /api/github/manifest?redirect=<url>` (`settings:admin`, default team only): returns the manifest JSON: `name` `hanrel-<base domain>` (truncated to 34), `url` `https://api.<base>`, `hook_attributes {url: https://api.<base>/api/github/webhook, active: !poll}`, `redirect_url` (must be `http://127.0.0.1:<port>/callback`, else 400), `public false`, `default_permissions {metadata: read, contents: read, pull_requests: write, checks: write}`, `default_events [push, pull_request]`, `request_oauth_on_install false`.
  - `POST /api/github/app` body `{"code": "..."}` (`settings:admin`, default team only): converts, stores sealed, audits `github:app` with target `<slug> app_id=<id>`, returns `{appId, slug, installUrl}` (`https://github.com/apps/<slug>/installations/new`); never the PEM or secrets. A second call when an App exists is 409.
  - `PUT /api/projects/{name}/github` body `{"repo": "owner/name"}` (`projects:update`): `owner/name` must match `^[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$`; calls `RepoInstallation`; the project's `repoUrl` must equal `https://github.com/<owner>/<name>` or that plus `.git` (400 otherwise); audits `projects:github`.
- Produces (CLI): `hanrel github setup [--org ORG]` listens on `127.0.0.1:0`, generates a 32 byte `state`, opens (prints) `http://127.0.0.1:<port>/` which serves a self-submitting form posting `manifest` to `https://github.com/settings/apps/new?state=<state>` (or `/organizations/<ORG>/settings/apps/new`), receives `/callback?code&state`, compares `state` with `subtle.ConstantTimeCompare`, posts the code to `/api/github/app`, prints the install URL, exits; 10 minute timeout; `ORG` matches the owner regex. `hanrel github link PROJECT OWNER/REPO`.
- `ponytail:` at the manifest redirect: loopback only; if Task 17 shows GitHub refuses `http://127.0.0.1`, try `http://localhost` (Probot's precedent) before anything public.

- [ ] **Step 1: Write the failing tests**
  - `TestGitHubAppSealed` (store): after `SaveGitHubApp`, the raw row's `pem`, `webhook_secret`, `client_secret` columns do not contain the plaintext; `GitHubApp` round trips; a wrong key fails.
  - `TestLinkRepoTeamBinding` (store): team A links repo 42 via installation 7; team B linking any repo of installation 7 gets `ErrNotFound`; linking repo 42 to a second project gets an error (unique index).
  - `TestGitHubAppRoutesOwnerOnly` (api): a team B token with `settings:admin` gets 404 on both setup routes; a default team token without it gets 403; add both routes and `PUT /api/projects/{name}/github` to the authz tables.
  - `TestManifestJSON` (api): exact permissions and events above; `active` false when serve runs with polling; `redirect=https://evil/` is 400.
  - `TestCreateAppNoSecretsReturned` (api, fake): response has no `pem`, `secret` or `BEGIN`; audit entry exists; second call 409.
  - `TestLinkRepoURLMismatch` (api, fake): project repo `https://github.com/a/b`, link `a/c` is 400; `a/b` is 200 and stores repo id and installation.
  - `TestGitHubSetupState` (cmd): a callback with a wrong `state` is refused and nothing is posted; the right state posts the code once.
- [ ] **Step 2: Run `go test ./internal/store/ ./internal/api/ ./cmd/hanrel/`. Expected: FAIL.**
- [ ] **Step 3: Implement. README "Connect GitHub": `hanrel github setup`, install the App, `hanrel github link`, webhook versus polling mode.**
- [ ] **Step 4: Run `go test -race ./...`. Expected: PASS.**
- [ ] **Step 5: Commit `Create the GitHub App from a manifest via the CLI and link repos to projects`.**

---

### Task 7: Token-safe clone by commit

**Files:**
- Modify: `internal/build/build.go`, `internal/build/build_test.go`, `internal/deploy/deploy.go`, `internal/deploy/deploy_test.go`, `docs/privileges.md`

**Interfaces:**
- Consumes: `githubtest.ServeGit` (Task 5).
- Produces (`build.Request` gains):
  ```go
  GitToken   string // installation token; only ever in the git child's env; "" for public repos
  FetchRef   string // what to fetch; "" means Ref. For fork PRs: refs/pull/<n>/head
  WantCommit string // 40 hex; when set, rev-parse HEAD must equal it or Build fails before any buildx call
  ```
  `func gitAuthEnv(repoURL, token string) []string` returns `GIT_CONFIG_COUNT=1`, `GIT_CONFIG_KEY_0=http.<scheme>://<host>/.extraHeader`, `GIT_CONFIG_VALUE_0=Authorization: Basic <base64("x-access-token:"+token)>` (host from the validated URL, so the header only goes to that host; redirects stay off and the IP pin stays).
- Produces (`deploy`): `Deployer.Tokens func(ctx context.Context, p store.Project) (string, error)` (nil or a project with `github_repo_id == 0`: no token). The token and its base64 form are appended to the redaction values for the build log and for `fail`. Deploys from GitHub pass the SHA as `Ref` and `WantCommit`.

- [ ] **Step 1: Write the failing tests**
  - `TestGitAuthEnv` (unit): exact three strings for `https://github.com/a/b` and token `ghs_x`; key is `http.https://github.com/.extraHeader`.
  - `TestCloneTokenNotLeaked` (integration, `AllowLocal` seam reused for the fake's 127.0.0.1): build a private repo served by `ServeGit` with a minted token; build succeeds; grep for the token and its base64 form across the whole temp dir before removal (hook via a test-only `keepTmp` callback), the build log, `docker history --no-trunc`, and `docker image save` output: zero hits; `.git/config` has no `extraHeader` and no URL with userinfo.
  - `TestCloneTokenNotLeakedOnFailure` (integration): wrong token, then a revoked repo: deploy fails, the deploy's `error` and log contain neither token form.
  - `TestCloneNoTokenFails` (integration): no `GitToken` against `ServeGit` fails (proves auth is required, so the success above proves the header path).
  - `TestWantCommitMismatch` (integration): `WantCommit` of another SHA fails with `fetched commit <x> is not the expected <y>` and buildx never runs (fake builder count 0 at deploy level).
  - `TestFetchPullRef` (integration): `FetchRef: refs/pull/3/head` fetches the PR head the fake serves.
  - `TestDeployRedactsToken` (deploy unit): fake builder writes the token into the log and returns an error containing it; the stored log and `dep.Error` show `[redacted]`.
- [ ] **Step 2: Run `go test ./internal/build/ ./internal/deploy/`. Expected: FAIL.**
- [ ] **Step 3: Implement. Rewrite the Phase 1 ssh `ponytail:` comment in `build.go` and the API's `repoUrl` message: ssh stays refused (no phase number); private GitHub repos are reached by linking the repo (installation tokens over https); update the `phase 3` assertion in `internal/api/api_test.go` to the new message. `docs/privileges.md` "Build checkouts": how private repos are fetched, where the token lives, its 1 hour life and repo plus `contents: read` scope.**
- [ ] **Step 4: Run `go test -race ./...` and `DOCKER_HOST=unix:///var/run/docker.sock go test -tags integration ./internal/build/ -run 'Clone|WantCommit|FetchPull'`. Expected: PASS.**
- [ ] **Step 5: Commit `Clone private repos with installation tokens kept out of argv, URLs and .git`.**

---

### Task 8: Webhook receiver

**Files:**
- Create: `internal/github/webhook.go`, `internal/github/webhook_test.go`, `internal/github/testdata/*.json` (push, push deleted, pull_request opened/synchronize/closed same repo and fork, check_run requested_action and rerequested, installation deleted/suspend, installation_repositories removed; shapes from GitHub's docs)
- Modify: `internal/api/api.go` (webhook path before bearer auth and before the 1 MiB cap), `internal/api/github.go`, `internal/api/github_test.go`, `internal/store/github.go`, `internal/store/schema.sql`

**Interfaces:**
- Produces (`github`):
  ```go
  const MaxWebhookBody = 5 << 20
  var ErrSignature = errors.New("webhook signature missing or invalid")
  func VerifySignature(secret, body []byte, header string) error // "sha256=" + hex; hmac.Equal; SHA-1 only or missing is ErrSignature
  type EventKind string // push, branch_deleted, pr_open, pr_closed, approve, rerun, install_gone, install_suspended, install_unsuspended, repos_removed
  type Event struct {
      Kind           EventKind
      Delivery       string
      InstallationID int64
      RepoID         int64
      Repo           string // owner/name
      Branch, SHA    string
      PR             int
      Fork           bool   // head repo id != base repo id, or head repo null (treated as closed)
      HeadRef        string
      Sender         string
      CheckRunID     int64
      RepoIDs        []int64 // repos_removed
  }
  // ParseEvent maps (X-GitHub-Event, action) to Events; unknown events or actions return ok=false.
  func ParseEvent(event string, body []byte) (ev Event, ok bool, err error)
  ```
  `push` with `deleted: true` is `branch_deleted`; tags (`refs/tags/`) are ignored; `pull_request` `opened|reopened|synchronize` is `pr_open`, `closed` is `pr_closed`; `check_run` `requested_action` with `identifier == "approve"` is `approve`, `rerequested` is `rerun`.
- Produces (`store`): `github_deliveries(id TEXT PRIMARY KEY, received_at INTEGER NOT NULL)`, `RecordDelivery(id string) (fresh bool, err error)` (insert or ignore), `PruneDeliveries(before time.Time) error` (30 days).
- Produces (`api`): `Server.Enqueue func(github.Event) bool` (nil: webhooks answer 503). `POST /api/github/webhook`: 413 if `Content-Length` or the read body exceeds `MaxWebhookBody`; 503 if no App; verify signature (401, counted in the per-IP limiter); require `X-GitHub-Hook-Installation-Target-Type: integration` and `X-GitHub-Hook-Installation-Target-ID` equal to the App ID (401); require a delivery id matching `^[0-9a-f-]{36}$` (400); duplicate delivery 200 without enqueueing; unknown event 202; `Enqueue` false (queue full) 503. Only then 202. The route is not in the token action table and gets the same security headers.

- [ ] **Step 1: Write the failing tests**
  - `TestVerifySignatureDocVector`: secret `It's a Secret to Everybody`, body `Hello, World!`, header `sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17` passes.
  - `TestVerifySignatureRejects` table: missing header, `sha1=` only, wrong secret, body changed by one byte after signing, uppercase hex of the right digest, empty secret: all `ErrSignature`.
  - `TestParseEvent` table over every testdata file: exact `Event` values; a tag push and an `edited` PR action give `ok == false`; a PR whose `head.repo` is null parses as `pr_closed`.
  - `TestWebhookRoute` (api) table: valid signed push is 202 and enqueued once; same delivery again 200 and not enqueued; unsigned 401; wrong target ID 401; 6 MiB body 413 without reading it all (use a reader that fails after 5 MiB plus 1); unknown event 202 not enqueued; no App 503; 11 bad signatures from one IP then a valid one is 429.
  - `TestWebhookBeforeAuth` (api): the route works with no `Authorization` header, and a bearer token on it grants nothing extra.
- [ ] **Step 2: Run `go test ./internal/github/ ./internal/api/`. Expected: FAIL.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run `go test -race ./...`. Expected: PASS.**
- [ ] **Step 5: Commit `Verify, dedupe and parse GitHub webhooks`.**

---

### Task 9: Preview data model, routes and preview deploys

**Files:**
- Create: `internal/store/previews.go`, `internal/store/previews_test.go`, `internal/deploy/preview.go`, `internal/deploy/preview_test.go`
- Modify: `internal/store/schema.sql`, `internal/store/store.go`, `internal/deploy/deploy.go` (release, restore, prune keyed by preview), `internal/proxy/proxy.go` (retired page), `internal/proxy/proxy_test.go`, `internal/api/handlers.go` (env `?environment=`), `internal/api/api_test.go`, `cmd/hanrel/main.go` (`env set --preview`), `install/egress/daemon.json` (`default-address-pools`), `docs/privileges.md`, `README.md`

**Interfaces:**
- Consumes: `PreviewLabel`, `PRLabel`, `DeployLabel`, `PreviewHost` (Task 2); `ScopePreview`, `ScopeFork` (Task 4); `Request.GitToken/FetchRef/WantCommit`, `Deployer.Tokens` (Task 7).
- Produces (schema):
  ```sql
  CREATE TABLE IF NOT EXISTS previews (id TEXT PRIMARY KEY, project_id TEXT NOT NULL REFERENCES projects(id),
    branch TEXT NOT NULL, pr INTEGER NOT NULL DEFAULT 0, fork INTEGER NOT NULL DEFAULT 0, label TEXT NOT NULL,
    head_sha TEXT NOT NULL DEFAULT '', approved_sha TEXT NOT NULL DEFAULT '', approved_by TEXT NOT NULL DEFAULT '',
    check_run_id INTEGER NOT NULL DEFAULT 0, comment_id INTEGER NOT NULL DEFAULT 0,
    state TEXT NOT NULL CHECK (state IN ('active', 'stopped', 'closed')), last_push_at INTEGER NOT NULL, created_at INTEGER NOT NULL,
    UNIQUE (project_id, branch, pr, fork));
  CREATE TABLE IF NOT EXISTS routes (host TEXT PRIMARY KEY, project_id TEXT NOT NULL, preview_id TEXT NOT NULL DEFAULT '', deploy_id TEXT NOT NULL DEFAULT '');
  -- deploys gain preview_id TEXT NOT NULL DEFAULT '' ('' = production)
  -- env gains environment TEXT NOT NULL DEFAULT 'production' CHECK (environment IN ('production','preview')); primary key (project_id, environment, key), migrated by table rebuild
  ```
- Produces (`store`): `type Preview struct{ ID, ProjectID, Branch, Label, HeadSHA, ApprovedSHA, ApprovedBy, State string; PR int; Fork bool; CheckRunID, CommentID int64; LastPushAt, CreatedAt time.Time }`; `EnsurePreview(p Preview) (Preview, error)` (claims every host it needs in `routes` in the same transaction; a host held by another project or preview fails with `ErrHostTaken`); `GetPreview(teamID, project, id string) (Preview, error)`, `PreviewByBranch(projectID, branch string)`, `PreviewByPR(projectID string, pr int, fork bool)`, `ListPreviews(projectID string)`, `UpdatePreview(p Preview) error`, `LivePreviewDeploy(previewID string) (Deploy, error)`; `LiveDeploy` now filters `preview_id = ''`; `Env(projectID)` becomes `Env(projectID, environment string)`; `SetEnv` takes the environment.
- Produces (`deploy`):
  ```go
  func PreviewNetwork(p store.Project) string // "hanrel-" + p.Name + "-pv"
  type PreviewDeploy struct { Preview store.Preview; SHA, FetchRef string; NoEnv bool }
  // PreparePreview records a building deploy for pd (env snapshot from the preview
  // environment, or none when NoEnv), routing nothing yet.
  func (d *Deployer) PreparePreview(projectID string, pd PreviewDeploy) (store.Deploy, error)
  ```
  `Execute` handles preview deploys: scope `{preview, p.ID}` or `{fork, dep.ID}` for forks, `WantCommit` = SHA, network `PreviewNetwork(p)`, never private egress. On health it routes the branch (or PR) host and the per-push host `DeployLabel(p.Name, dep.ID)` to the new container, promotes it within its preview, and stops the preview's previous container (its per-push host then answers the retired page). Lock key is `projectID + "/" + previewID`, so production and previews of one project build in parallel. `prune` keeps 3 images per preview. `Restore` re-routes every live preview deploy.
- Produces (`proxy`): `Router.SetRetired(host string)`: answers 410 with a fixed text body `This deploy was replaced. The branch URL serves the latest one.` and no upstream. `ponytail:` per-push URLs of replaced deploys are retired, not served; Phase 6 wakes them from their kept image.
- `daemon.json` gains `"default-address-pools": [{"base": "172.18.0.0/15", "size": 24}]` (one bridge per project plus one preview bridge per project would exhaust Docker's default pools at about 30 networks; 512 /24s inside 172.16.0.0/12, which `private4` already covers).
- Previews get env from the `preview` environment only, never `production`; fork deploys get none unless `fork_preview_env` is on (set via `PATCH /api/projects/{name}` `{"forkPreviewEnv": bool}`, audited, CLI `hanrel project set NAME --fork-preview-env=true|false` with a stderr warning that fork code will see preview env vars).

- [ ] **Step 1: Write the failing tests**
  - `TestEnvMigrationKeepsProduction` (store): a database with the Phase 2 env table opens, existing keys are in `production`, `preview` is empty.
  - `TestRouteHostUnique` (store): two previews whose labels collide (forced by a test hook) give `ErrHostTaken` for the second and leave the first's routes intact; a preview host equal to another project's production host is impossible by construction and asserted.
  - `TestPreviewGetsPreviewEnv` (deploy unit): production env `K=prod`, preview env `K=pv`; a preview deploy's fake build request and run spec have `K=pv` and no production key; a fork preview has no env; with `forkPreviewEnv` it has `K=pv`.
  - `TestPreviewDeployRoutes` (deploy unit): two pushes to branch `feat`; branch host routes to the second container; the first push's per-push host is retired (410); production host untouched; `Scope` is `{preview, p.ID}` and `WantCommit` the SHA.
  - `TestPreviewAndProductionParallel` (deploy unit): a slow production build does not block a preview deploy of the same project.
  - `TestRestorePreviews` (deploy unit): after a restart, branch and per-push hosts route again.
  - `TestRetiredPage` (proxy): 410 with the exact body, no upstream call.
  - `TestEnvEnvironmentAPI` (api): `PUT /api/projects/x/env/K?environment=preview` sets only preview; `environment=staging` is 400; authz tables include it.
  - `TestPreviewEndToEnd` (rootless e2e, local repo via `AllowLocal`, no GitHub yet): call `PreparePreview` plus `Execute` through an in-process serve; `GET` the branch host through the proxy returns the branch content while the production host returns main's.
- [ ] **Step 2: Run the unit tests. Expected: FAIL.**
- [ ] **Step 3: Implement. README: preview env (`hanrel env set --preview K=V`), URL forms, retired per-push URLs. `docs/privileges.md`: preview network, no private egress for previews, address pools.**
- [ ] **Step 4: Run `go test -race ./...`, `DOCKER_HOST=unix:///var/run/docker.sock go test -tags integration ./internal/...`, and the rootless e2e binary with `-test.run 'TestPreviewEndToEnd|TestEndToEnd|TestEgress'` (after `scripts/rootless-local.sh down` for the new daemon.json). Expected: PASS.**
- [ ] **Step 5: Commit `Add preview deploys with branch and per-push URLs and preview env`.**

---

### Task 10: Event controller: pushes, previews, check runs and PR comments

**Files:**
- Create: `internal/ghsync/controller.go`, `internal/ghsync/checks.go`, `internal/ghsync/controller_test.go`, `test/e2e/previews_test.go` (`//go:build rootless && integration`)
- Modify: `internal/serve/serve.go` (`Options.PreviewDomain`, `--preview-domain`, construct and run the controller, `api.Server.Enqueue`), `internal/api/github.go` (`GET /api/projects/{name}/previews`, `previews:read`), `internal/api/api_test.go`, `cmd/hanrel/github.go` (`hanrel previews list PROJECT`), `README.md`

**Interfaces:**
- Consumes: `github.Client` (Task 5), `Event` (Task 8), `PreparePreview`, `PreviewDeploy`, store preview methods (Task 9), `Deployer.Prepare`, `Execute`, `Tokens` (Task 7).
- Produces (`ghsync`):
  ```go
  type Controller struct {
      Store         *store.Store
      Deployer      *deploy.Deployer
      GitHub        *github.Client
      PreviewDomain string
      MaxBuilds     int           // 2
      MaxLive       int           // 10 (Task 12)
      IdleStop      time.Duration // 7 * 24h (Task 12)
  }
  func (c *Controller) Enqueue(ev github.Event) bool // bounded channel (256); false when full
  func (c *Controller) Handle(ctx context.Context, ev github.Event) error
  func (c *Controller) Run(ctx context.Context)     // one worker per event; build slots; tickers added by Tasks 12 and 13
  ```
- Behavior: `push` on the project's branch: production `Deploy` of the SHA (production does not take a preview slot). `push` on another branch: `EnsurePreview` (branch label), skip if `head_sha` already equals the SHA (idempotent), then a preview deploy in a build slot. `pr_open` same repo: record the PR number on the branch preview, ensure the check run and comment for its head SHA (the build itself comes from the push). Every preview build: check run `hanrel / <project>` created `in_progress` at queue time, completed `success` (details URL = branch URL) or `failure` (summary: last 50 redacted log lines in a fenced block). One PR comment per (PR, project), created once then edited, listing branch URL, per-push URL, commit, status.
- Sanitization: `func mdEscape(s string) string` escapes `\` `` ` `` `*` `_` `[` `]` `<` `>` `(` `)` `#` `|` `!` and `@` (no mentions) and strips control characters; branch names, PR titles and fork owners only ever reach Markdown through it; hosts only through the Task 2 label functions.
- Slots: a box-wide semaphore of `MaxBuilds` for preview builds; while a preview's build waits for a slot, a newer push to that preview cancels it (the deploy is marked `failed` with `superseded by <sha>`, its check run `cancelled`). A running build is not cancelled.

- [ ] **Step 1: Write the failing tests** (unit, fake GitHub, fake builder and runner from `deploytest`)
  - `TestPushMainDeploysProduction`: push to `main` with SHA s: one production deploy with `Ref == s`, `WantCommit == s`, `GitToken` from the fake, no preview row.
  - `TestPushBranchCreatesPreview`: push `feat`: preview row, check run `in_progress` then `success` with `details_url` `https://web-git-feat.<preview domain>`, the same push again creates no second deploy.
  - `TestPROpenCommentOnce`: `pr_open` then two pushes: exactly one `CreateComment` and two `UpdateComment`s; the body contains both URLs.
  - `TestCommentEscapesBranch`: branch `x](https://evil)` and a PR by `@everyone`: the comment contains no unescaped `](` and no bare `@everyone`.
  - `TestBuildSlotsAndCoalescing`: `MaxBuilds` 2; three branches push with builds held open; the third waits; a second push to the third branch while it waits cancels the first queued deploy (status `failed`, error contains `superseded`, its check run `cancelled`) and builds only the newer SHA.
  - `TestFailureCheckRedacted`: a failing build whose log contains an env value: the check run summary has `[redacted]`, not the value.
  - `TestPreviewsListAuthz` (api): `GET /api/projects/{name}/previews` in the authz tables; returns label, host, state, PR, head SHA; no env.
  - `TestGitHubPreviewFlow` (rootless e2e): serve in process with `Options.GitHubAPI` pointing at the fake and the fake's git server through the `AllowLocal` seam; link a repo; a signed push webhook for `feat` makes the branch host serve the branch content through the proxy and the fake records a `success` check run.
- [ ] **Step 2: Run `go test ./internal/ghsync/`. Expected: compile failure.**
- [ ] **Step 3: Implement. README "Previews": how pushes map to production and previews, check runs, comments, `--preview-domain`.**
- [ ] **Step 4: Run `go test -race ./...`, then `go test -c -tags rootless,integration -o /tmp/e2e.test ./test/e2e && scripts/rootless-local.sh run test/e2e /tmp/e2e.test -test.v -test.run TestGitHubPreviewFlow`. Expected: PASS.**
- [ ] **Step 5: Commit `Deploy pushes to production and previews with check runs and PR comments`.**

---

### Task 11: Fork approval gate

**Files:**
- Create: `internal/ghsync/fork.go`, `internal/ghsync/fork_test.go`
- Modify: `internal/ghsync/controller.go`, `internal/api/github.go` (`POST /api/projects/{name}/previews/{pr}/approve`), `internal/api/api_test.go`, `cmd/hanrel/github.go` (`hanrel previews approve PROJECT PR [--sha SHA]`), `test/e2e/previews_test.go`, `README.md`

**Interfaces:**
- Consumes: `Permission`, `CreateCheckRun`, `UpdateCheckRun`, `Pull` (Task 5); `PRLabel`, preview rows with `approved_sha` (Task 9); `FetchRef`, `WantCommit` (Task 7); `ScopeFork` (Task 4).
- Produces:
  ```go
  // Approve records approval of exactly sha for the fork PR and queues its build.
  // by is "github:<login>" (button) or "token:<token id>" (CLI). Fails if sha is not the PR's current head.
  func (c *Controller) Approve(ctx context.Context, p store.Project, pr int, sha, by string) error
  ```
- Behavior: `pr_open` from a fork (or `rerun` on a fork SHA without approval): fork preview row (`PRLabel`), check run created completed `action_required` with title `Approval needed`, summary `Fork PR from <mdEscape(user)>. A maintainer must approve before hanrel builds it. Click "Approve and build" or run: hanrel previews approve <project> <pr>`, action `{Label: "Approve and build", Description: "Build this commit as a preview", Identifier: "approve"}`. `approve` event: `Permission(sender)` must be `admin`, `maintain` or `write` (else the check run summary records the refusal and nothing builds; `author_association` and `sender` alone are never trusted); the event's check run must belong to the PR's current head SHA. `synchronize` on a fork resets `approved_sha` and creates a fresh `action_required` run. Fork builds use `FetchRef refs/pull/<n>/head`, `WantCommit` = approved SHA, scope `{fork, dep.ID}`, no env unless `forkPreviewEnv`. Every approval and refusal is audited (`previews:approve`, target `<project> pr=<n> sha=<sha> by=<by>`).
- API: `POST /api/projects/{name}/previews/{pr}/approve` body `{"sha": "<40 hex>"}` optional; `pr` must be a positive integer; if `sha` is empty the controller fetches the current head via `Pull` and approves that; the response names the approved SHA.

- [ ] **Step 1: Write the failing tests**
  - `TestForkPRNeedsApproval`: fork `pr_open`: zero builds; one check run `completed/action_required` with the `approve` action and the CLI hint.
  - `TestForkApproveReadUserDenied`: `approve` from a user with `read`: no build, audit entry of the refusal; from `triage`: same; from `write`: one build with `FetchRef refs/pull/<n>/head`, `WantCommit` the SHA, `Scope.Kind == fork`, empty env.
  - `TestForkApprovalResetOnSynchronize`: approve SHA a while the build slot is held, then `synchronize` to b before the build starts: the queued build of a is cancelled (`approved_sha` cleared), b gets a new `action_required` run, and no build of either runs until b is approved.
  - `TestForkFetchMismatchFails`: approve a while the fake's `refs/pull/<n>/head` already points at b: the deploy fails with the mismatch error and nothing is routed.
  - `TestForkApproveStaleCheckRun`: an `approve` event for a check run on an older SHA is refused.
  - `TestForkNeverClaimsBranchHost`: a fork PR from branch `main` gets `web-git-pr-<n>`, never `web-git-main`.
  - `TestApproveAPI` (api): authz tables include the route; a token without `previews:approve` is 403; `pr=0` and `pr=abc` are 400; a wrong `sha` is 409; success audits with `token:<id>`.
  - `TestForkPreviewFlow` (rootless e2e): fork PR webhook, no build; `hanrel previews approve` through the API; the PR host serves the fork content; no env var from the project's preview env is visible in the container.
- [ ] **Step 2: Run `go test ./internal/ghsync/ ./internal/api/`. Expected: FAIL.**
- [ ] **Step 3: Implement. README: the fork gate, who can approve, per-SHA approval, no env by default and the opt-in warning.**
- [ ] **Step 4: Run `go test -race ./...` and the rootless e2e binary with `-test.run TestForkPreviewFlow`. Expected: PASS.**
- [ ] **Step 5: Commit `Gate fork PR previews on per-commit maintainer approval`.**

---

### Task 12: Teardown and preview limits

**Files:**
- Create: `internal/ghsync/teardown.go`, `internal/ghsync/teardown_test.go`
- Modify: `internal/deploy/preview.go` (`TeardownPreview`, `StopPreview`), `internal/deploy/preview_test.go`, `internal/ghsync/controller.go`, `test/e2e/previews_test.go`, `README.md`

**Interfaces:**
- Produces (`deploy`):
  ```go
  // StopPreview stops the preview's containers and drops its routes; images and the row stay (state "stopped").
  func (d *Deployer) StopPreview(ctx context.Context, previewID string) error
  // TeardownPreview also removes its images and marks it "closed". A build in flight for it is
  // cancelled, and when it finishes its result is discarded (no route, container stopped, image removed).
  func (d *Deployer) TeardownPreview(ctx context.Context, previewID string) error
  ```
- Behavior (`ghsync`): `branch_deleted` tears down the branch preview; `pr_closed` tears down the PR's preview (same repo: the branch preview; the next push to the branch rebuilds it as a new active preview) and edits the comment to `Preview removed (PR closed).`; `install_gone` and `repos_removed` tear down every preview of the affected projects and unlink them; `install_suspended` blocks builds for its projects until `install_unsuspended`. Limits: before a preview goes live, if the project already has `MaxLive` active previews, `StopPreview` the one with the oldest `last_push_at`; a ticker (hourly) stops previews with no push for `IdleStop`. A push to a stopped preview rebuilds it.

- [ ] **Step 1: Write the failing tests**
  - `TestBranchDeleteTeardown`: after `branch_deleted`, no routes for the branch or per-push hosts, the runner has no container for it, `RemovedImages` has its images, state `closed`.
  - `TestPRCloseTeardownThenRebuild`: `pr_closed` on a same-repo PR tears the branch preview down and edits the comment; a later push to the branch creates an active preview again.
  - `TestTeardownDuringBuild`: close the PR while the fake builder holds the build; after release, no container runs, no route exists, the image is removed, the deploy is `failed` with `preview closed`.
  - `TestMaxLivePreviews`: `MaxLive` 2; three branches go live; the first one (oldest push) is `stopped` with no container and no route; its row remains.
  - `TestIdleStop`: a preview with `last_push_at` 8 days ago is stopped by one ticker pass; one pushed yesterday is untouched.
  - `TestInstallationRemoved`: `repos_removed` for the linked repo tears down its previews and unlinks the project (`github_repo_id == 0`).
  - `TestTeardownFlow` (rootless e2e): branch preview live, signed `push` with `deleted: true`; the branch host returns 404 from the proxy and no container labeled with that deploy exists.
- [ ] **Step 2: Run `go test ./internal/ghsync/ ./internal/deploy/`. Expected: FAIL.**
- [ ] **Step 3: Implement. README: teardown triggers and the limits.**
- [ ] **Step 4: Run `go test -race ./...` and the rootless e2e binary with `-test.run TestTeardownFlow`. Expected: PASS.**
- [ ] **Step 5: Commit `Tear down previews on branch delete and PR close and enforce preview limits`.**

---

### Task 13: Polling fallback and reconcile

**Files:**
- Create: `internal/ghsync/poll.go`, `internal/ghsync/poll_test.go`, `internal/store/github.go` additions
- Modify: `internal/store/schema.sql`, `internal/ghsync/controller.go`, `internal/serve/serve.go` (`--github-poll`, `--github-poll-interval`, default 30 s, minimum 10 s), `cmd/hanrel/main.go`, `test/e2e/previews_test.go`, `README.md`

**Interfaces:**
- Produces (schema): `github_poll(repo_id INTEGER PRIMARY KEY, branches_etag TEXT NOT NULL DEFAULT '', pulls_etag TEXT NOT NULL DEFAULT '', branches TEXT NOT NULL DEFAULT '{}', pulls TEXT NOT NULL DEFAULT '{}')` (JSON of name to SHA and number to head SHA plus fork flag).
- Produces (`ghsync`):
  ```go
  // Reconcile lists a linked repo's branches and open pulls (with stored ETags), diffs them
  // against the stored snapshot, and returns the same Events the webhook path produces.
  func (c *Controller) Reconcile(ctx context.Context, p store.Project) ([]github.Event, error)
  func diff(oldB, newB map[string]string, oldP, newP map[int]pullState) []github.Event // pure
  ```
  Each event goes through `Handle` (idempotent on SHA). A branch missing from the list is `branch_deleted`; a PR missing from the open list is `pr_closed`; a changed head is `pr_open`. Installations come from `Installations` each cycle (gone or suspended become events). Poll mode: every interval, or `X-Poll-Interval` if larger. Webhook mode: every 10 minutes and once at startup. `PruneDeliveries` runs once a day.

- [ ] **Step 1: Write the failing tests**
  - `TestDiff` table: new branch, moved branch, deleted branch, new same-repo PR, new fork PR, fork head change, closed PR: exact events.
  - `TestReconcileETag` (fake): second cycle with no changes sends `If-None-Match` and produces no events and no deploys.
  - `TestReconcileMatchesWebhook` (golden): the same scenario driven by webhooks and by polling ends with the same previews, routes, check runs and comments.
  - `TestPollIntervalHonoursHeader`: `X-Poll-Interval: 90` makes the next cycle wait 90 s (fake clock via an injected `time.After`).
  - `TestPollFlagMinimum` (serve): `--github-poll-interval 1s` is rejected.
  - `TestPollingFlow` (rootless e2e): poll mode, interval 10 s; move a branch in the fake; within 25 s the branch host serves the new content.
- [ ] **Step 2: Run `go test ./internal/ghsync/`. Expected: FAIL.**
- [ ] **Step 3: Implement. README: polling mode, its latency, approval through the CLI only.**
- [ ] **Step 4: Run `go test -race ./...` and the rootless e2e binary with `-test.run TestPollingFlow`. Expected: PASS.**
- [ ] **Step 5: Commit `Poll GitHub with ETags when webhooks cannot reach the box, and reconcile in webhook mode`.**

---

### Task 14: DNS-01 wildcard certificates and the preview domain

**Files:**
- Modify: `go.mod`, `go.sum` (`github.com/libdns/cloudflare`), `internal/proxy/proxy.go`, `internal/proxy/proxy_test.go`, `internal/serve/serve.go` (serveAPI shares the wildcard config), `internal/serve/serve_test.go`, `internal/store/store.go`, `internal/store/schema.sql` (`settings(key TEXT PRIMARY KEY, sealed BLOB NOT NULL)`), `internal/api/github.go` (settings route), `internal/api/api_test.go`, `cmd/hanrel/main.go` (`hanrel dns set cloudflare`, token read from stdin), `docs/privileges.md`, `README.md`

**Interfaces:**
- Produces (`proxy.Config` gains):
  ```go
  Wildcards []string                // "*.<base>" and, if different, "*.<preview domain>"
  DNS       certmagic.DNSProvider   // nil: no wildcard, previews refused a certificate
  ```
  With `DNS` set: `cfg.Issuers` use an `ACMEIssuer` with `DNS01Solver: &certmagic.DNS01Solver{DNSManager: certmagic.DNSManager{DNSProvider: c.DNS}}` and HTTP and TLS-ALPN challenges disabled for it; serve calls `ManageAsync(ctx, Wildcards)`; the on-demand `DecisionFunc` refuses any name covered by a wildcard (the wildcard serves it) and still allows routed names outside them (future custom domains, HTTP-01). Without `DNS`: unchanged, except names containing `-git-` or `-dpl-` are refused on demand (a log line says previews need a DNS provider), so previews never burn Let's Encrypt's per-domain budget. `Options.CA` (test only) overrides the ACME directory.
- Produces (`store`): `SetSetting(key []byte, name string, value []byte) error` (sealed), `Setting(key []byte, name string) ([]byte, error)`.
- Produces (`api`): `PUT /api/settings/dns` body `{"provider": "cloudflare", "token": "..."}` (`settings:admin`, default team only; provider allowlist `cloudflare`; token 1 to 256 printable ASCII); stores sealed, audits `settings:dns` without the token, returns 202 with `restart hanrel serve to apply`. The token is never returned and is added to the log redactor at serve start. `ponytail:` applies on restart; hot reload of the certmagic config if operators need it.
- `ponytail:` at the provider switch: Cloudflare only; other providers are one `libdns/<name>` import each.
- `--preview-domain` must be a valid domain, not equal to `api.<base>`, and may equal the base domain (default).

- [ ] **Step 1: Write the failing tests**
  - `TestDecisionWithWildcard` (proxy): with `Wildcards ["*.ex.com"]` and `DNS` set, on-demand refuses `web-git-x.ex.com` and `web.ex.com` (wildcard covers them) and allows routed `shop.custom.org`; without `DNS`, refuses routed `web-git-x.ex.com` and allows routed `web.ex.com`.
  - `TestIssuerDNSOnly` (proxy): the ACME issuer built for wildcards has `DNS01Solver` set and `DisableHTTPChallenge` and `DisableTLSALPNChallenge` true.
  - No local ACME server: Pebble would be a new dependency for one test. Real issuance is proven once in Task 17 against Let's Encrypt staging.
  - `TestDNSSettingAPI` (api): team B 404; bad provider 400; token never in the response, the audit target or the log; authz tables include the route.
  - `TestPreviewDomainFlag` (serve): `--preview-domain api.ex.com` with base `ex.com` is rejected; empty defaults to the base.
- [ ] **Step 2: Run `go test ./internal/proxy/ ./internal/api/ ./internal/serve/`. Expected: FAIL.**
- [ ] **Step 3: `go get github.com/libdns/cloudflare@<latest tag requiring libdns v1>`; check `go mod graph` adds nothing beyond it and `libdns`; run `go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...`. Implement. `docs/privileges.md`: the Cloudflare token (scope: Zone DNS Edit on the one zone), sealed at rest, redacted, used only for `_acme-challenge` TXT records. README: DNS setup, the separate preview domain and why (preview code cannot set cookies production receives).**
- [ ] **Step 4: Run `go test -race ./...`. Expected: PASS.**
- [ ] **Step 5: Commit `Serve previews from a DNS-01 wildcard certificate with an optional preview domain`.**

---

### Task 15: Warm deploy benchmark on per-team builders

The spec target (warm push to live preview URL, unchanged dependencies, under 20 s including `next build`, first build excluded) now runs through scoped builders and `--load`.

**Files:**
- Modify: `test/e2e/bench_test.go`, `README.md` ("Speed")

**Interfaces:**
- Consumes: `startServe`, `timedDeploy` (Phase 2), the fake GitHub flow from Task 10.
- `TestWarmNextDeploy` keeps its production measurement, now on the team builder, and logs the `--load` phase separately (from the build log's `exporting to docker image format` / `importing to docker` lines).
- New `TestWarmPreviewDeploy`: link the bench fixture through the fake GitHub; push branch `bench` (cold, logged); commit a one-line change to `app/page.tsx`; start the timer at the signed push webhook; stop it when the branch host returns the new marker; log `cold=<d> warm=<d> load=<d>`; fail over `HANREL_BENCH_BUDGET` (default `20s`).

- [ ] **Step 1: Write `TestWarmPreviewDeploy` and the `load` breakdown.**
- [ ] **Step 2: Run locally in the rootless box: `GOOS=linux GOARCH=arm64 go test -c -tags 'rootless integration bench' -o /tmp/bench.test ./test/e2e && scripts/rootless-local.sh run test/e2e /tmp/bench.test -test.v -test.run 'TestWarmNextDeploy|TestWarmPreviewDeploy'`. Expected: PASS or a budget failure with timings (Docker Desktop numbers are informational). Record `cold`, `warm`, `load` in the ledger and compare with Phase 2's 4.0 to 4.7 s warm production redeploy.**
- [ ] **Step 3: If warm production grew by more than 3 s over Phase 2, report the breakdown to Harshit (the spec's accepted cost is +1 to 3 s; a loopback registry is the named follow up); do not add it in this phase without his go-ahead.**
- [ ] **Step 4: README "Speed": per-team builders, the `--load` cost, how to run both benchmarks.**
- [ ] **Step 5: Commit `Benchmark warm production and preview deploys on per-team builders`.**

---

### Task 16: Phase end CI run and docs sweep

**Files:**
- Modify: `.github/workflows/ci.yml` (rootless job: run `TestBuilderGate`, the new rootless build tests, and the e2e suite including `TestGitHubPreviewFlow`, `TestForkPreviewFlow`, `TestTeardownFlow`, `TestPollingFlow`; bench job runs both benchmarks), `README.md`, `docs/privileges.md`, `.golangci.yml` if a new tag appears

- [ ] **Step 1: Docs sweep.** README "What Phase 1 does" becomes a current feature list; every Phase 3 feature has a section; `docs/privileges.md` covers builders (with the approved exception), tokens, webhook secret, DNS token, preview network. `grep -rn "$(printf '\342\200\223\|\342\200\224')" README.md docs internal cmd test install` (en and em dash bytes) returns nothing.
- [ ] **Step 2: Full local run:** `go vet -tags integration,rootless,bench ./...`, `golangci-lint run`, `go test -race ./...`, `DOCKER_HOST=unix:///var/run/docker.sock go test -tags integration -timeout 30m ./...`, the rootless build and e2e binaries through `scripts/rootless-local.sh`. Expected: all PASS.
- [ ] **Step 3: Commit `Run the Phase 3 suites in CI and update the docs`, push once, read the one run.** Expected: lint, test, integration, rootless PASS; trigger `bench` once with `workflow_dispatch` and read it once. A failure is fixed locally and pushed again (each fix push is part of this phase end run, not a new mid-phase run).

---

### Task 17: Real GitHub App smoke test on the blameharry account

Outward-facing: this creates a GitHub App and a test repo on the blameharry account, needs a public HTTPS endpoint for webhooks (the VM, or a tunnel), and, for the wildcard, a real Cloudflare zone and token. **The controller asks Harshit before creating anything and waits for an explicit yes**, naming each thing it will create (App name, repo name, endpoint, DNS zone) and how it will be removed. GitHub commands use `GH_TOKEN=$(gh auth token -u blameharry) gh ... -R blameharry/<repo>`; never `gh auth switch`; end with `harshitsinghbhandari` active.

**Files:**
- Modify: `README.md` (only corrections the smoke shows), `.superpowers/phase3-ledger.md` (local)

- [ ] **Step 1: Ask Harshit (macOS notification plus chat) with the list above. Stop until he answers.**
- [ ] **Step 2: Run, recording each result in the ledger:** `hanrel github setup` with the loopback redirect (if GitHub rejects `http://127.0.0.1`, retry with `http://localhost`; if that fails too, stop and ask); install on the test repo; `hanrel github link`; push `main` (production), push a branch (preview, check run, comment), open a PR, open a fork PR from a second account Harshit names (gate, button click by a writer, CLI approve), push to the fork after approval (gate resets), close the PR and delete the branch (teardown), switch to `--github-poll` and repeat one push. Verify the unverified research points: loopback `redirect_url`, the `X-GitHub-Hook-Installation-Target-ID` value equals the App ID, who can click the check action, real payload shapes (save one of each, secrets scrubbed, into `internal/github/testdata/real/`). With Harshit's zone: one wildcard issuance against Let's Encrypt staging (`Options.CA`), then production.
- [ ] **Step 3: Fix any mismatch locally with a test that pins it, run the affected suites, commit.**
- [ ] **Step 4: Ask Harshit whether to keep or delete the test App and repo; do only what he says.**
- [ ] **Step 5: Commit `Record the real GitHub smoke test results` (testdata and doc fixes only).**
