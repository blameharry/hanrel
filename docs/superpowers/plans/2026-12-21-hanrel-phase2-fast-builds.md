# hanrel Phase 2: Fast Builds Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A repo with no Dockerfile deploys with zero config: Next.js and static/SPA through hand-written cached templates, everything else through pinned Railpack planned in a network-isolated container. Every build step and runtime container sits behind an egress policy that blocks cloud metadata, the host and private ranges, and a warm Next.js redeploy is measured against the 20 s target.

**Architecture:**
- `internal/build` checks out the repo as today, then `Detect` picks one path: repo Dockerfile, Next template, static template, or Railpack. Every path ends in the same `docker buildx build --builder default` call, with env passed as BuildKit secrets from 0600 files and a per-project cache key.
- Railpack's `prepare` runs through a new `runtime.RunOnce` (network none, read-only, caps dropped) in a hanrel-built planner image with checksum-verified railpack and mise. hanrel post-processes the plan JSON, then builds it with the railpack frontend pinned by digest via `BUILDKIT_SYNTAX`.
- Egress: root-owned files under `install/egress/` (nft ruleset, `DOCKERD=` wrapper, user drop-in, `daemon.json`, host floor). A new `internal/egress` package checks the table and syncs the per-project opt-in set via `nsenter` + `nft` as the hanrel uid, called by the deployer before every build and every container start.

**Tech Stack:** Go 1.27 stdlib (`embed`, `text/template`, `encoding/json`, `crypto/hmac`, `os/exec`), the existing moby client, BuildKit (embedded in rootless dockerd), Railpack v0.46.1 (CLI in a container plus frontend image, no Go import), nftables 1.0.9, util-linux `nsenter`, Node 24 for the templates' own script tests. No new Go dependency.

**Spec:** `docs/superpowers/specs/2026-12-21-hanrel-design.md` (the "Phase 2 decisions" section is binding). Roadmap item 2: `docs/superpowers/plans/2026-12-21-hanrel-roadmap.md`. Research with mechanisms and VERIFY points: `.superpowers/phase2-railpack.md`, `.superpowers/phase2-egress.md` (local only; executors read them). **Security:** `SECURITY-RULES.md` applies to every task and overrides this plan. If a step would weaken a rule, stop and ask Harshit.

## Global Constraints

- Detection order, verbatim from the spec: repo Dockerfile > hanrel Next template > hanrel static template > Railpack > fail with a clear message.
- `railpack prepare` never runs on the host. It runs in a hardened container (ruled at Task 1: on the default bridge behind the egress table, not network isolated) from a hanrel-owned image with a checksum-verified, pinned `mise`; repo mounted read only; timeout; no secrets; no GitHub token.
- Railpack pinned to one version, `v0.46.1`; frontend `ghcr.io/railwayapp/railpack-frontend:v0.46.1@sha256:b496b103f716c43992c61bb525411f505942136811c336b30329421a038a59ef`. Planner and frontend versions move together.
- Every image hanrel names (templates, planner, railpack builder and runtime, test probes) is pinned by multi-arch index digest. Every downloaded binary is checked against a sha256 recorded in the repo (bun included: the templates fetch its GitHub release zip per arch, checked against `bunSHA256` in pins.go). Exception, ruled at phase end: pnpm and yarn come through the node image's corepack, which verifies the npm registry signatures of what it downloads itself; no sha256 is recorded for them. GitHub Actions pinned by commit SHA.
- User env reaches builds only as BuildKit secrets (`--secret id=K,src=<0600 file>`), never as build args, plan `variables`, or child process env. Railpack builds get no user env at all (owner ruling at phase end). The layer invalidation value is `HMAC-SHA256(master key, ...)`, never a plain hash.
- Every build passes a per-project cache key (`Request.CacheKey`, the project ID). No cache mount id without it.
- `--provenance=false` and `--builder default` on every `docker buildx build`. Never pass `--allow` or `--network`.
- Egress table: `table inet hanrel_egress`, comment `hanrel-egress v1`. Blocks 169.254.0.0/16, 168.63.129.16, fd00:ec2::254 (via the IPv6 global unicast allowlist), host loopback, 10.0.2.0/24 except 10.0.2.3:53, private and reserved ranges; allows the public internet. Opt-in is per bridge, runtime only; builds are always denied.
- `daemon.json`: `"dns": ["10.0.2.3"]`, `"builder": {"entitlements": {"network-host": false, "security-insecure": false}}`.
- hanrel serve gets no new capability. It runs `nsenter` and `nft` as its own uid in its own namespaces only.
- Railpack-built images run as root inside the container (railpack#286), accepted in the spec; mark the spot with a `ponytail:` comment naming the upgrade path (hand-written template per language).
- Subprocesses: `exec.CommandContext(name, args...)` only, `WaitDelay` set, env from `childEnv`. No `sh -c` in Go. Shell inside a Dockerfile `RUN` or in CI YAML is fine when it interpolates no user input.
- Files that need root on the box live in `install/` and are documented in `docs/privileges.md`; the Phase 8 installer ships them. Nothing in Go writes them.
- Build tags: `integration` (rootful Docker, existing job), `rootless` (rootless Docker as user `hanrel`, new job), `bench` (with `integration`). Add new tags to `.golangci.yml` `run.build-tags` and the CI `go vet -tags` line.
- No em dashes or en dashes anywhere. No AI attribution in commits. Ponytail: no interface with one implementation, no speculative config.

## Review Focus

1. A secret env value never lands in an image layer, image history, or the build log, including when the user's build script echoes it. Test: Task 2 `TestBuildSecretNotInImage`; Task 5 `TestStaticBuildSecret`.
2. A plain static repo never serves `.git/` or dotfiles (`.env`). Test: Task 5 `TestDetectBuildPlainStatic`.
3. A deploy or build while the egress table is missing (docker restarted outside the wrapper, table flushed) starts nothing and fails with a clear error; the previous deploy stays live. Test: Task 9 `TestEgressRefusesBuildAndRun`, `TestEgressFailClosed`.
4. Two projects never share a cache mount (no cross-tenant npm store or `.next/cache` poisoning), and a Railpack plan whose builder or runtime image has no recorded digest is refused, not built by tag. Test: Task 4 `TestNextTemplateRender`; Task 7 `TestPostProcessUnknownRailpackTag`, `TestRailpackCacheKeyPassed`.
5. Cancelling a deploy (timeout, shutdown) stops the BuildKit job, not just the buildx client. Test: Task 2 `TestBuildCancelStopsBuildKit`.

---

## File Structure

```
install/egress/egress.nft                  Layer 1 ruleset (root:root 0644 on the box)      (Task 8)
install/egress/dockerd-egress              DOCKERD= wrapper, loads egress.nft, fails closed (Task 8)
install/egress/hanrel-egress.conf          systemd user drop-in for docker.service           (Task 8)
install/egress/daemon.json                 rootless daemon keys (dns, entitlements, gc)      (Task 8)
install/egress/host-egress.nft             Layer 2 host floor, meta skuid "hanrel"           (Task 8)
install/rootless/apparmor-rootlesskit      AppArmor profile Ubuntu 24.04 needs for rootless  (Task 1)
.github/scripts/rootless-setup.sh          CI: user hanrel + rootless docker (+ egress)      (Task 1, 8)
.github/workflows/ci.yml                   + rootless job, + bench job, + node tests         (Tasks 1, 4, 8, 12)
internal/build/pins.go                     every pinned image ref and version                (Task 1)
internal/build/planner/Dockerfile          hanrel-owned railpack planner image               (Task 1)
internal/build/gate_test.go                rootless Railpack gate (tag rootless)             (Task 1)
internal/build/build.go                    Request fields, buildx args, secrets, cancel      (Task 2)
internal/build/detect.go                   Detect, package manager                           (Task 3)
internal/build/templates/                  next/static Dockerfile templates, wrap-next.mjs   (Tasks 4, 5)
internal/build/railpack.go                 planner image, prepare, plan post-processing      (Task 7)
internal/build/testdata/fixtures/          one small app per detection path                  (Tasks 4, 5, 7)
internal/runtime/runtime.go                RunOnce, ImageExists, BridgeName, Stop label      (Tasks 6, 10, 11)
internal/egress/egress.go                  Check, SyncOptIn via nsenter + nft                (Tasks 9, 10)
internal/deploy/deploy.go                  build env/cache key/hash, Egress hook, prune fix  (Tasks 2, 9, 11)
internal/serve/serve.go                    egress mode + preflight closure                   (Tasks 9, 10)
internal/store/store.go                    private_egress column + migration                 (Task 10)
internal/api/handlers.go, cmd/hanrel       PATCH project, projects:update, CLI               (Task 10)
test/e2e/egress_test.go                    egress proof (tag rootless)                       (Tasks 8, 9, 10)
test/e2e/bench_test.go                     warm Next.js deploy timing (tags integration,bench)(Task 12)
docs/privileges.md, README.md              updated by the task that changes the behavior
```

---

### Task 1: Rootless CI job and the Railpack gate

The gate from the research: rerun the spike on rootless Ubuntu 24.04 before anything depends on it. If any gate assertion fails, stop and report to Harshit with the failing output; do not start Task 7.

**Files:**
- Create: `internal/build/pins.go`, `internal/build/pins_test.go`, `internal/build/planner/Dockerfile`, `internal/build/gate_test.go` (`//go:build rootless`), `internal/build/testdata/gate/next/` (minimal Next 16 app with `package-lock.json`), `internal/build/testdata/gate/python/main.py`, `internal/build/testdata/gate/go/{go.mod,main.go}`, `internal/build/testdata/railpack-plan-node.json` (captured), `install/rootless/apparmor-rootlesskit`, `.github/scripts/rootless-setup.sh`
- Modify: `.github/workflows/ci.yml`, `.golangci.yml`

**Interfaces:**
- Produces (`internal/build/pins.go`):
  ```go
  const RailpackVersion = "v0.46.1"
  const railpackFrontend = "ghcr.io/railwayapp/railpack-frontend:v0.46.1@sha256:b496b103f716c43992c61bb525411f505942136811c336b30329421a038a59ef"
  // railpackImages maps every builder/runtime ref the v0.46.1 planner emits (by tag) to the same ref pinned by index digest.
  var railpackImages = map[string]string{ /* "ghcr.io/railwayapp/railpack-builder:mise-<ver>": "...@sha256:<64 hex>", runtime likewise */ }
  const nodeImage  = "node:24.<x>.<y>-bookworm-slim@sha256:<64 hex>"
  const nginxImage = "nginxinc/nginx-unprivileged:<1.x.y>-alpine@sha256:<64 hex>"
  const bunVersion = "<1.x.y>"
  ```
  Digests come from `docker buildx imagetools inspect <ref>` (the index digest, so amd64 and arm64 both work). The builder/runtime tags come from the plan the v0.46.1 planner actually emits (read them from the captured plan).
- Produces (`internal/build/planner/Dockerfile`): stage `fetch` from `alpine:<3.x>@sha256:...` downloads the railpack `v0.46.1` linux release binary and the `mise` release binary at the exact version railpack v0.46.1 pins (`core/mise` in its source), for `TARGETARCH` amd64 and arm64, and checks each with `sha256sum -c` against `ARG` values hardcoded in the Dockerfile (from railpack's `checksums.txt` and mise's release `SHASUMS256.txt`, recorded once). Final stage `gcr.io/distroless/static-debian12@sha256:...` (switch to `debian:bookworm-slim@sha256:...` only if the gate shows mise needs a shell; record why). railpack at `/usr/local/bin/railpack`, mise at `/tmp/railpack/mise` (the constant install path railpack checks, issue #867). `ENTRYPOINT ["/usr/local/bin/railpack"]`.
- Produces (`.github/scripts/rootless-setup.sh`, run with `sudo`): installs `uidmap slirp4netns nftables` and the `docker-ce-rootless-extras` version matching the runner's `docker-ce`; disables rootful `docker.service docker.socket`; loads `install/rootless/apparmor-rootlesskit`; creates system user `hanrel` with subuid/subgid ranges and `loginctl enable-linger hanrel`; runs `dockerd-rootless-setuptool.sh install` as `hanrel` with `XDG_RUNTIME_DIR=/run/user/<uid>`; installs `crun` and registers it in hanrel's `~/.config/docker/daemon.json`; asserts `docker info` as hanrel shows `name=rootless`. Tests run as `hanrel` (not the runner uid) so later host rules on uid `hanrel` cannot break the runner agent.

- [ ] **Step 1: Write the failing tests**
  - `TestPinsAreDigests` (unit, `pins_test.go`): `railpackFrontend`, `nodeImage`, `nginxImage` and every value of `railpackImages` match `@sha256:[0-9a-f]{64}$`; every key of `railpackImages` starts with `ghcr.io/railwayapp/railpack-`; every `FROM` line in the embedded `planner/Dockerfile` contains `@sha256:`; every `ARG *_SHA256=` value in it is 64 hex; `bunVersion` matches `^\d+\.\d+\.\d+$`.
  - `TestRailpackGate` (`gate_test.go`, tag `rootless`, runs as `hanrel` against rootless Docker), subtests:
    - `planner-offline`: build the planner image with `docker buildx build --builder default --load`; for each of `testdata/gate/{next,python,go}` run `docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges:true -v <fixture>:/src:ro -v <tmp>:/out <planner> prepare /src --plan-out /out/plan.json --info-out /out/info.json` within 120 s; exit 0 and `plan.json` parses. If it fails on version resolution, try `MISE_OFFLINE=1` plus a mise cache warmed at image build; if that also fails, STOP (open question for Harshit: allow the planner public egress through the egress table instead of `--network none`). Record which tmpfs paths railpack and mise need under `--read-only` (expected HOME only; if `/tmp/railpack` must be writable, drop `--read-only` for the planner and say so in the ledger).
    - `frontend-by-digest`: post-process the node plan by hand (images replaced from `railpackImages`) and build it with `--build-arg BUILDKIT_SYNTAX=<railpackFrontend> --build-arg cache-key=gate -f plan.json`; the image runs and answers on its port.
    - `cache-warm`: change one source file in the Next fixture, rebuild; the build log shows `CACHED` for the install step and the second build takes less than half the first.
  - Save the node `plan.json` as `internal/build/testdata/railpack-plan-node.json` (Task 7's unit tests use it): capture it by running the same planner image locally, or upload it as a CI artifact from `planner-offline`.
- [ ] **Step 2: Run `go test ./internal/build/ -run TestPinsAreDigests`. Expected: FAIL (no pins).**
- [ ] **Step 3: Write `pins.go`, the planner Dockerfile (embedded with `//go:embed planner/Dockerfile` as `plannerDockerfile []byte`), the AppArmor profile (`"/usr/bin/rootlesskit" flags=(unconfined) { userns, }` per Docker's rootless docs), the setup script, and the CI job:**
  - `rootless` job on `ubuntu-24.04`: checkout, setup-go, `sudo .github/scripts/rootless-setup.sh`, `go test -c -tags rootless -o /tmp/build.test ./internal/build/`, then `sudo -u hanrel env XDG_RUNTIME_DIR=/run/user/$(id -u hanrel) DOCKER_HOST=unix:///run/user/$(id -u hanrel)/docker.sock PATH=$PATH /tmp/build.test -test.v -test.run TestRailpackGate`. Test binaries run from a directory `hanrel` can read (copy `testdata` alongside or `cd` into a world-readable checkout copy).
  - Add `rootless` and `bench` to `.golangci.yml` `run.build-tags` and to the lint job's `go vet -tags integration,rootless,bench ./...`.
- [ ] **Step 4: Push the branch and read the one `rootless` run (`GH_TOKEN=$(gh auth token -u blameharry) gh run list -R blameharry/hanrel -L 1`, no polling loop). Expected: `TestRailpackGate` PASS with all three subtests, `TestPinsAreDigests` PASS in `test`.**
- [ ] **Step 5: Commit `Add rootless CI job and Railpack gate on rootless Ubuntu 24.04`.**

---

### Task 2: Build request carries env as secrets, cache key, and stops BuildKit on cancel

**Files:**
- Modify: `internal/build/build.go`, `internal/build/pin_test.go`, `internal/build/build_test.go`, `internal/deploy/deploy.go`, `internal/deploy/deploy_test.go`

**Interfaces:**
- Produces:
  ```go
  type Request struct {
      RepoURL, Ref, ImageTag string
      Env         map[string]string // decrypted; keys pass validate.EnvKey; only ever written to 0600 secret files
      CacheKey    string            // ^[a-z0-9_-]{1,64}$, the project ID
      SecretsHash string            // hex HMAC from deploy, changes when any env value changes
      Log         io.Writer
  }
  // buildxArgs is the one docker argv every path uses.
  func buildxArgs(tag, dockerfile, ctxDir string, secretFiles map[string]string, extra ...string) []string
  // writeSecrets writes each value to dir/<KEY> (0600) and returns KEY -> path. dir must not contain ',' or '"'.
  func writeSecrets(dir string, env map[string]string) (map[string]string, error)
  ```
  `buildxArgs` returns `buildx build --builder default --provenance=false --load -t <tag> -f <dockerfile>` then `--secret id=K,src=<path>` per key in sorted order, then `extra`, then `ctxDir`.
- Produces (`internal/deploy`): `func secretsHash(key []byte, projectID string, env map[string]string) string`: hex HMAC-SHA256 under `key` over `"hanrel-secrets-hash\x00" + projectID` plus each sorted `K\x00V\x00`. `Deployer.build` sets `Env` (decrypted from `dep.Env`), `CacheKey: p.ID`, `SecretsHash`.
- Dockerfile path for repo Dockerfiles is `src/Dockerfile` (same behavior as Phase 1, now with secrets available to `RUN --mount=type=secret`).

- [ ] **Step 1: Write the failing tests**
  - `TestBuildxArgs` (unit): with secrets `{B:/w/B, A:/w/A}` the argv equals exactly `[buildx build --builder default --provenance=false --load -t hanrel/app:d1 -f /w/Dockerfile --secret id=A,src=/w/A --secret id=B,src=/w/B /src]`; no element contains a secret value; no `--allow`, `--network`, `--build-arg` for env.
  - `TestWriteSecrets` (unit): files are mode 0600 with exact values; a dir containing `,` errors; key `1BAD` errors with `validate.ErrInvalid`.
  - `TestBuildRejectsBadCacheKey` (unit): `CacheKey` `""`, `"../x"`, `"A"` fail with `ErrInvalid` before git runs.
  - `TestImageTagNoTrailingHyphen` (unit, ledger minor): `hanrel/app-:x` is rejected (tie `imageTagRe` to `validate.ProjectName`).
  - `TestSecretsHash` (deploy unit): stable across map order; changes when one value changes; differs for two project IDs; not equal to plain `sha256` of the same input.
  - `TestDeployPassesBuildEnv` (deploy unit): after `SetEnv(K=v)` and a deploy, the fake builder's last request has `Env == {K: v}`, `CacheKey == p.ID`, and a 64 hex `SecretsHash`.
  - `TestBuildSecretNotInImage` (integration): repo Dockerfile `RUN --mount=type=secret,id=TOKEN,env=TOKEN test "$TOKEN" = s3cr3tvalue && echo ok > /ok`; build with `Env{TOKEN: s3cr3tvalue}` succeeds; `docker image save` output and `docker history --no-trunc` do not contain `s3cr3tvalue`; the build temp dir is gone (`emptyTmp`).
  - `TestBuildCancelStopsBuildKit` (integration, ledger parked item): Dockerfile with a cache mount `id=cancel-<rand>` and `RUN --mount=type=cache,id=...,target=/c sleep 8 && touch /c/done`; cancel ctx after 2 s; `Build` returns within 10 s; wait 10 s more; a second build reading the same mount shows `/c/done` absent.
- [ ] **Step 2: Run `go test ./internal/build/ ./internal/deploy/`. Expected: compile failure.**
- [ ] **Step 3: Implement.** Secret files go in a `secrets/` dir (0700) inside the build temp dir, removed with it. On ctx cancel the buildx process gets `SIGINT` (`cmd.Cancel`), which makes buildx cancel the solve; `WaitDelay` still bounds the wait.
- [ ] **Step 4: Run `go test -race ./...` and `go test -tags integration ./internal/build/`. Expected: PASS.**
- [ ] **Step 5: Commit `Pass env to builds as BuildKit secrets with a per-project cache key, and cancel BuildKit with the build`.**

---

### Task 3: Detection

**Files:**
- Create: `internal/build/detect.go`, `internal/build/detect_test.go`
- Modify: `internal/build/build.go` (call `Detect` after checkout; `ErrNoDockerfile` is removed and replaced)

**Interfaces:**
- Produces:
  ```go
  type Kind string
  const (KindDockerfile Kind = "dockerfile"; KindNext Kind = "next"; KindStatic Kind = "static"; KindRailpack Kind = "railpack")
  type PM string
  const (PMNpm PM = "npm"; PMPnpm PM = "pnpm"; PMYarn PM = "yarn"; PMYarnBerry PM = "yarn-berry"; PMBun PM = "bun")
  type Detected struct {
      Kind     Kind
      PM       PM   // node kinds only
      Lockfile bool // false: npm install instead of npm ci
      Build    bool // static only: package.json has scripts.build
      HasBuildScript bool // next: scripts.build exists
  }
  func Detect(dir string) (Detected, error)
  var ErrNoBuildPlan = errors.New("could not detect how to build this repo: add a Dockerfile, or see the supported frameworks in the README")
  ```
- Rules, in order (all files via `os.Lstat`; symlinks and non-regular files are treated as absent, except a symlinked `Dockerfile` or `.dockerignore`, which is an error, closing the Phase 1 ledger minor):
  1. `Dockerfile` regular file: `KindDockerfile`.
  2. `package.json` (regular, at most 1 MiB, valid JSON). Let deps = `dependencies` and `devDependencies` keys.
     - `next` in deps: `KindStatic` with `Build: true` if any `next.config.{js,mjs,cjs,ts,mts}` (at most 256 KiB) matches ``output\s*:\s*["'`]export["'`]``, else `KindNext`. (`ponytail:` regex on config text; the wrapper in Task 4 also refuses `output: "export"` at build time, so a miss fails loudly.)
     - any of `astro`, `@remix-run/dev`, `@react-router/dev`, `@sveltejs/kit`, `nuxt`, `@tanstack/react-start`, `@angular/ssr`, `@solidjs/start`, `@builder.io/qwik-city`: `KindRailpack`.
     - (`vite` or `react-scripts`) and `scripts.build`: `KindStatic`, `Build: true`.
     - otherwise `KindRailpack`.
  3. No `package.json`, `index.html` present, and none of `go.mod requirements.txt pyproject.toml Pipfile Gemfile composer.json Cargo.toml pom.xml build.gradle build.gradle.kts mix.exs deno.json`: `KindStatic`, `Build: false`.
  4. Otherwise `KindRailpack` (Railpack's exit 1 becomes `ErrNoBuildPlan` in Task 7).
- PM: `packageManager` field `name@x.y.z[+hash]` wins (`yarn` with major >= 2 is `yarn-berry`; any other name or a malformed value is an `ErrInvalid` naming the field). Else lockfiles: `pnpm-lock.yaml` pnpm; `yarn.lock` yarn (berry if `.yarnrc.yml` exists); `bun.lock` or `bun.lockb` bun; `package-lock.json` or `npm-shrinkwrap.json` npm. None: npm with `Lockfile: false`.

- [ ] **Step 1: Write the failing table test `TestDetect`** (each case writes files into `t.TempDir()`): Dockerfile plus package.json with next is `dockerfile`; next with `package-lock.json` is `{next, npm, Lockfile}`; next with `pnpm-lock.yaml` is pnpm; next with `next.config.mjs` holding `output: 'export'` is `{static, Build}`; vite with `scripts.build` and `yarn.lock` plus `.yarnrc.yml` is `{static, yarn-berry}`; `@sveltejs/kit` is `railpack`; `express` only is `railpack`; `index.html` only is `{static, Build:false}`; `index.html` plus `go.mod` is `railpack`; `packageManager: "pnpm@9.15.0"` with a `package-lock.json` is pnpm; `packageManager: "evil; rm"` is `ErrInvalid`; `packageManager: "yarn@4.5.0"` is yarn-berry; no lockfile is `{npm, Lockfile:false}`; empty dir is `railpack`.
  - `TestDetectSymlinks`: `Dockerfile -> /etc/passwd` errors; `.dockerignore` symlink errors; `package.json` symlink is treated as absent; a 2 MiB `package.json` errors.
- [ ] **Step 2: Run `go test ./internal/build/ -run TestDetect`. Expected: compile failure.**
- [ ] **Step 3: Implement `Detect`. In `Build`, log `hanrel: detected <kind> (<pm>)` to `r.Log`; until Tasks 4, 5 and 7 land, non-Dockerfile kinds return `ErrNoBuildPlan`.**
- [ ] **Step 4: Run `go test -race ./internal/build/` and `go test -tags integration ./internal/build/` (update `TestBuildNoDockerfile` to expect `ErrNoBuildPlan`). Expected: PASS.**
- [ ] **Step 5: Commit `Detect framework and package manager`.**

---

### Task 4: Next.js template

**Files:**
- Create: `internal/build/templates/next.Dockerfile.tmpl`, `internal/build/templates/wrap-next.mjs`, `internal/build/templates/wrap-next.test.mjs`, `internal/build/templates.go`, `internal/build/templates_test.go`, `internal/build/testdata/fixtures/next-npm/` (Next 16, app router, `next.config.mjs` with `poweredByHeader: false`, `package-lock.json`), `internal/build/testdata/fixtures/next-pnpm-ts/` (Next 16, `next.config.ts` with `poweredByHeader: false`, `pnpm-lock.yaml`, `packageManager` pinned)
- Modify: `internal/build/build.go`, `internal/build/build_test.go`, `.github/workflows/ci.yml` (`test` job: `actions/setup-node` pinned by SHA with `node-version: 24`, then `node --test internal/build/templates/`), `README.md`

**Interfaces:**
- Consumes: `Detected`, `PM` (Task 3); `buildxArgs`, `writeSecrets` (Task 2); `nodeImage`, `bunVersion` (Task 1).
- Produces:
  ```go
  // renderDockerfile renders the template for d. secretKeys are sorted env keys (validated).
  func renderDockerfile(d Detected, cacheKey string, secretKeys []string) ([]byte, error)
  // writeGenerated writes Dockerfile, Dockerfile.dockerignore and the "hanrel" named context dir into work; returns the Dockerfile path and the extra buildx args (--build-context hanrel=<dir>, --build-arg HANREL_SECRETS_HASH=<hash>).
  func writeGenerated(work, src string, d Detected, r Request) (dockerfile string, extra []string, err error)
  ```
- Template shape (exact values; the implementer writes the file):
  - Stages `deps`, `build` from `nodeImage`; `run` from `nodeImage`.
  - Install per PM, cache mount ids `<cacheKey>-<pm>` and `<cacheKey>-corepack` (target `/root/.cache/node/corepack`), `sharing=shared`: npm `npm ci` (or `npm install` without a lockfile), target `/root/.npm`; pnpm `corepack enable && pnpm install --frozen-lockfile` with `npm_config_store_dir=/pnpm-store`, target `/pnpm-store`; yarn `corepack enable && yarn install --frozen-lockfile`, target `/usr/local/share/.cache/yarn`; yarn-berry `corepack enable && yarn install --immutable`, target `/root/.yarn/berry/cache`; bun `bun install --frozen-lockfile` with bun copied from a stage that fetches the release zip and checks it against `bunSHA256` (amended at phase end; originally `npm install -g bun@<bunVersion>`), target `/root/.bun/install/cache`. `COREPACK_ENABLE_DOWNLOAD_PROMPT=0`. Install gets no secrets (dependency postinstall scripts never see env).
  - Build: `COPY --from=hanrel wrap-next.mjs /hanrel/`, `RUN node /hanrel/wrap-next.mjs`, `RUN mkdir -p public`, `ARG HANREL_SECRETS_HASH`, then one `RUN` with `--mount=type=secret,id=K,env=K` per key and `--mount=type=cache,id=<cacheKey>-next,target=/app/.next/cache,sharing=locked` running `<pm> run build` (or `node node_modules/next/dist/bin/next build` when `HasBuildScript` is false). `NEXT_TELEMETRY_DISABLED=1`.
  - Run: `WORKDIR /app`, `ENV NODE_ENV=production HOSTNAME=0.0.0.0 NEXT_TELEMETRY_DISABLED=1`, copy `.next/standalone`, `.next/static`, `public` with `--chown=node:node`, `USER node`, `CMD ["node","server.js"]`. No `ARG` and no secret in this stage.
  - `ponytail:` comment: repo root apps only; monorepo standalone layouts come later.
- `wrap-next.mjs` (runs in `/app`): if no `next.config.{js,mjs,cjs,ts,mts}`, write `next.config.mjs` exporting `{ output: "standalone" }`. Else rename the user file to `next.config.hanrel-user.<ext>` and write a wrapper (`next.config.ts` for ts/mts users, `next.config.mjs` otherwise) that imports it, accepts an object, a promise, or a `(phase, ctx)` function, takes `mod.default ?? mod` for CJS, and returns `{ ...cfg, output: "standalone" }`. If the user config resolves to `output: "export"`, the wrapper throws `hanrel: output "export" is a static export; remove it or add a Dockerfile`.
- `Dockerfile.dockerignore` (hanrel writes it next to the Dockerfile, so buildx uses it): `.git`, `node_modules`, `.next`, then the repo's own `.dockerignore` lines if it is a regular file of at most 64 KiB.

- [ ] **Step 1: Write the failing tests**
  - `TestNextTemplateRender` (unit): for each PM, output contains every `FROM` as `nodeImage` exactly; cache ids are all prefixed `<cacheKey>-` (none without it); `.next/cache` mount has `sharing=locked`; with keys `[A B]` exactly two `--mount=type=secret` and both only on the build `RUN`; the install `RUN` has no secret mount; the last stage has `USER node` and no `ARG`; the npm lockless render contains `npm install` and not `npm ci`.
  - `TestRenderRejectsBadInput` (unit): a key `A-B` or cache key `x y` errors.
  - `wrap-next.test.mjs` (`node --test`): no config gives `output: "standalone"`; an object `.mjs`, a CJS `.js` (`module.exports = {...}`), a function config, an async function config and a `.ts` config (Node 24 strips types) each keep their own keys (`poweredByHeader: false`) and gain `output: "standalone"`; `output: "export"` throws the exact message above.
  - `TestDetectBuildNext` (integration): build `next-npm` through `Builder.Build` with `Env{GREETING: "hi"}` and `CacheKey: "t-<rand>"`; image `Config.User == "node"`, `Cmd == ["node","server.js"]`; run it with `runtime.Run` (port 3000), `WaitHealthy`, `GET /` returns 200 with `hello next` and no `X-Powered-By` header.
  - `TestDetectBuildNextTS` (integration): same for `next-pnpm-ts`.
  - `TestWarmRebuildUsesCache` (integration): build `next-npm`, edit `app/page.tsx`, build again with the same cache key; second log has `CACHED` on the install step and the second build is faster than the first.
- [ ] **Step 2: Run `go test ./internal/build/` and `node --test internal/build/templates/`. Expected: FAIL.**
- [ ] **Step 3: Implement the template, wrapper, `renderDockerfile`, `writeGenerated`, and the `KindNext` branch in `Build`. README: "Zero config builds" section with the detection order and Next.js notes (standalone, non-root, env available at build as secrets; `NEXT_PUBLIC_*` values end up in the client bundle by design).**
- [ ] **Step 4: Run `go test -race ./...`, `node --test internal/build/templates/`, `go test -tags integration ./internal/build/`. Expected: PASS.**
- [ ] **Step 5: Commit `Build Next.js repos from a cached standalone template`.**

---

### Task 5: Static and SPA template

**Files:**
- Create: `internal/build/templates/static.Dockerfile.tmpl`, `internal/build/templates/nginx.conf.template`, `internal/build/testdata/fixtures/vite-spa/` (Vite, `yarn.lock`, `packageManager: "yarn@1.22.22"`, a build script that also writes `secret-ok.txt` only if `process.env.BUILD_SECRET === "buildsecretvalue"` and exits 1 otherwise), `internal/build/testdata/fixtures/plain-static/` (`index.html`, `.env` with `X=1`, `.hidden`)
- Modify: `internal/build/templates.go`, `internal/build/templates_test.go`, `internal/build/build.go`, `internal/build/build_test.go`, `README.md`

**Interfaces:**
- Consumes: `renderDockerfile`, `writeGenerated` (Task 4), `nginxImage` (Task 1).
- Template shape: with `Build`, a `build` stage identical in install and secret handling to Task 4's (same cache ids, `ARG HANREL_SECRETS_HASH`, secrets on the build `RUN` only), then `RUN` copying the first existing of `out`, `dist`, `build` to `/hanrel-out` or failing with `hanrel: no out, dist or build directory after the build`. Without `Build`, `COPY . /hanrel-out`. Final stage `nginxImage`, `COPY --from=hanrel nginx.conf.template /etc/nginx/templates/default.conf.template`, `COPY --from=... /hanrel-out /usr/share/nginx/html`. The image's entrypoint renders `${PORT}`.
- `nginx.conf.template`: `listen ${PORT};`, `root /usr/share/nginx/html;`, `location ~ /\. { return 404; }` before `location / { try_files $uri $uri/ /index.html; }`, `server_tokens off;`.

- [ ] **Step 1: Write the failing tests**
  - `TestStaticTemplateRender` (unit): with `Build` false there is no node stage and no secret mount; with `Build` true the same cache id prefix rules as Task 4 hold; the final `FROM` is exactly `nginxImage`.
  - `TestDetectBuildViteSPA` (integration): build with `Env{BUILD_SECRET: "buildsecretvalue"}`; run with `PORT=3000`; `GET /` 200, `GET /some/deep/route` returns the `index.html` body, `GET /secret-ok.txt` 200.
  - `TestStaticBuildSecret` (integration): same build; `docker image save` output does not contain `buildsecretvalue`; building without the env fails (proves the secret reached the build script).
  - `TestDetectBuildPlainStatic` (integration): commit the fixture with git; `GET /` 200; `GET /.git/HEAD`, `GET /.env`, `GET /.hidden` are 404; `docker run --rm --entrypoint ls <img> -a /usr/share/nginx/html` lists no `.git`.
- [ ] **Step 2: Run the unit tests. Expected: FAIL.**
- [ ] **Step 3: Implement; README lists static/SPA rules (Vite or CRA with a build script, plain `index.html`, Next `output: "export"`) and that dotfiles are never served.**
- [ ] **Step 4: Run `go test -race ./...` and `go test -tags integration ./internal/build/`. Expected: PASS.**
- [ ] **Step 5: Commit `Build static sites and SPAs from a cached template served by unprivileged nginx`.**

---

### Task 6: One-shot hardened container in the runtime

**Files:**
- Modify: `internal/runtime/runtime.go`, `internal/runtime/runtime_test.go`

**Interfaces:**
- Produces:
  ```go
  type OnceSpec struct {
      Image string
      Cmd   []string
      Binds []string          // "hostAbs:containerAbs:ro" or ":rw"; host path absolute and Clean, no ',' 
      Tmpfs map[string]string // container path to options, e.g. "/root": "size=64m,mode=0700"
      Env   []string          // fixed K=V pairs from hanrel code, never user env
  }
  // RunOnce runs s to completion with network "none", CapDrop ALL, no-new-privileges,
  // ReadonlyRootfs, DefaultLimits, labels hanrel=1 and hanrel.role=once, copies its
  // output to log, removes it on every path, and returns the exit code. ctx end kills it.
  func (r *Runtime) RunOnce(ctx context.Context, s OnceSpec, log io.Writer) (exit int, err error)
  func (r *Runtime) ImageExists(ctx context.Context, ref string) (bool, error)
  ```

- [ ] **Step 1: Write the failing integration tests** (alpine pinned by digest):
  - `TestRunOnceHardening`: `Cmd ["sh","-c","cat /proc/self/status; ip route || true; touch /x"]` (test literal); exit code non-zero (read-only rootfs); log shows `CapEff:\t0000000000000000` and `NoNewPrivs:\t1`; no default route; inspect during run (use a `sleep 2` variant) shows `NetworkMode == "none"`, `ReadonlyRootfs`, `PidsLimit == 512`.
  - `TestRunOnceBinds`: a host dir bound `:ro` is readable and `touch` in it fails; a `:rw` bind is writable; a relative host path or one with `,` errors before any container is created.
  - `TestRunOnceCancelRemoves`: `sleep 60`, cancel after 1 s; returns within 15 s; no container with label `hanrel.role=once` remains.
  - `TestImageExists`: true for the pulled alpine, false for `hanrel-internal/nope:x`.
- [ ] **Step 2: Run `go test -tags integration ./internal/runtime/ -run 'RunOnce|ImageExists'`. Expected: compile failure.**
- [ ] **Step 3: Implement with `ContainerCreate`, `ContainerStart`, `ContainerWait`, `ContainerLogs` (`stdcopy`), and a deferred forced remove on a fresh context.**
- [ ] **Step 4: Run the tests. Expected: PASS.**
- [ ] **Step 5: Commit `Add a hardened one-shot container to the runtime`.**

---

### Task 7: Railpack path

**Files:**
- Create: `internal/build/railpack.go`, `internal/build/railpack_test.go`, `internal/build/testdata/fixtures/{python-http,go-http,node-http}/` (stdlib servers answering `hello <name>` on `$PORT`; node one has a `start` script), `internal/build/testdata/fixtures/unplannable/README.md`
- Modify: `internal/build/build.go`, `internal/build/build_test.go`, `internal/serve/serve.go` (`Builder.Runtime: rt`), `docs/privileges.md`, `README.md`

**Interfaces:**
- Consumes: `RunOnce`, `ImageExists`, `OnceSpec` (Task 6); `railpackFrontend`, `railpackImages`, `RailpackVersion`, `plannerDockerfile` (Task 1); `buildxArgs`, `writeSecrets` (Task 2); `ErrNoBuildPlan` (Task 3); fixture plan `testdata/railpack-plan-node.json` (Task 1).
- Produces:
  ```go
  // Builder gains: Runtime *runtime.Runtime // nil: Railpack repos fail with ErrNoBuildPlan
  func plannerTag() string // "hanrel-internal/railpack-planner:" + RailpackVersion + "-" + hex(sha256(plannerDockerfile))[:12]
  func (b *Builder) ensurePlanner(ctx context.Context, log io.Writer) error // build once if !ImageExists; mutex guarded
  func (b *Builder) prepare(ctx context.Context, src, out string, log io.Writer) ([]byte, error)
  func plannerSpec(src, out string) runtime.OnceSpec // the exact OnceSpec prepare runs
  func postProcess(plan []byte, secretKeys []string) ([]byte, error)
  ```
- `prepare`: `RunOnce` with image `plannerTag()`, `Cmd ["prepare","/src","--plan-out","/out/plan.json","--info-out","/out/info.json"]`, binds `src:/src:ro` and `out:/out:rw` (a fresh 0700 dir), tmpfs and read-only settings exactly as recorded by the Task 1 gate, `Env` `HOME=/root` only (no `GITHUB_TOKEN`, nothing from hanrel's env), 2 minute timeout. Exit 0: return `plan.json`. Exit 1: `ErrNoBuildPlan` joined with the `errors` from `info.json` (logged, redacted by the deploy log writer). Exit 75: `railpack prepare: transient failure, retry the deploy`.
- `postProcess` (decode into `map[string]any`, keep every unknown field): every `image` value anywhere in `steps[].inputs[]` and `deploy.base` that starts with `ghcr.io/railwayapp/railpack-` is replaced by `railpackImages[ref]`, or the call fails with `railpack image <ref> has no recorded digest (pins.go)`; other images pass through (same power as a repo Dockerfile). Top level `secrets` becomes the sorted keys. Every step whose `name` starts with `install` gets `secrets: []`. No user key is added to any `variables`.
- Build args for this path: `extra` = `--build-arg BUILDKIT_SYNTAX=<railpackFrontend> --build-arg cache-key=<CacheKey> --build-arg secrets-hash=<SecretsHash>`, dockerfile = `out/plan.json` after post-processing, context = `src`.
- `ponytail:` comment at the Railpack branch: images run as root in the container (railpack#286), mapped to an unprivileged host uid with all caps dropped; upgrade path is a hand-written template for a language when it matters.

- [ ] **Step 1: Write the failing tests**
  - `TestPostProcessPinsRailpackImages` (unit, on the captured fixture): every railpack image in the output has `@sha256:` and equals the `railpackImages` value; the output still parses and keeps every top level key of the input.
  - `TestPostProcessUnknownRailpackTag`: a plan naming `ghcr.io/railwayapp/railpack-builder:mise-0.0.0` fails with the message above.
  - `TestPostProcessThirdPartyImagePassThrough`: `debian:12` stays as is.
  - `TestPostProcessSecrets`: keys `[B A]` give top level `secrets == ["A","B"]`; every `install*` step has `secrets == []`; no `variables` map contains `A` or `B`.
  - `TestRailpackCacheKeyPassed` (unit on the argv helper): args contain `cache-key=<CacheKey>` and `BUILDKIT_SYNTAX=` + `railpackFrontend`, and never `github-token`.
  - `TestRailpackPython`, `TestRailpackGo`, `TestRailpackNode` (integration): build the fixture, run it with `runtime.Run`, `GET /` contains `hello <name>`.
  - `TestRailpackUnplannable` (integration): `errors.Is(err, ErrNoBuildPlan)`.
  - `TestPlannerSpec` (unit): with `GITHUB_TOKEN=leak` set via `t.Setenv`, `plannerSpec("/s", "/o")` has `Env == ["HOME=/root"]`, `Binds == ["/s:/src:ro", "/o:/out:rw"]`, `Cmd` exactly as above, `Image == plannerTag()`.
- [ ] **Step 2: Run `go test ./internal/build/ -run PostProcess`. Expected: FAIL.**
- [ ] **Step 3: Implement and wire into `Build` and serve. `docs/privileges.md` gains "Railpack planner": hanrel-built image, pinned checksums, network none, read-only, caps dropped, repo read only, 2 minute limit, no env from hanrel; and the accepted root-in-userns note. README lists the Railpack-covered stacks and the root note.**
- [ ] **Step 4: Run `go test -race ./...` and `go test -tags integration ./...`. Expected: PASS.**
- [ ] **Step 5: Commit `Build the long tail with pinned Railpack planned in a network-isolated container`.**

---

### Task 8: Egress policy files and the CI proof for containers and build steps

**Files:**
- Create: `install/egress/egress.nft`, `install/egress/dockerd-egress`, `install/egress/hanrel-egress.conf`, `install/egress/daemon.json`, `install/egress/host-egress.nft`, `test/e2e/egress_test.go` (`//go:build rootless`)
- Modify: `.github/scripts/rootless-setup.sh` (install the egress files exactly as the installer will, then load the host table), `.github/workflows/ci.yml` (`rootless` job also compiles and runs `./test/e2e` with tags `rootless` and `integration` as `hanrel`), `docs/privileges.md`

**Interfaces:**
- Produces: the ruleset from `.superpowers/phase2-egress.md` section 4 (Layer 1), adjusted against nft 1.0.9 in CI: table `inet hanrel_egress` with comment `hanrel-egress v1`, set `optin { type ifname; }`, sets `never4` and `private4` with the exact ranges listed there, chain `fwd` (hook forward priority -10 policy accept) and chain `in` (hook input priority -10). `reject with icmpx admin-prohibited`, never `drop`. The file starts with `table inet hanrel_egress` / `delete table inet hanrel_egress` so reloading is idempotent.
- `dockerd-egress`: `#!/bin/sh`, `set -eu`, netns from `$ROOTLESSKIT_STATE_DIR/netns` else `/proc/self/ns/net`, `nsenter -n"$ns" nft -f /etc/hanrel/egress.nft`, `exec dockerd "$@"`. Root owned 0755 at `/usr/local/libexec/hanrel/dockerd-egress`; ruleset root owned 0644 at `/etc/hanrel/egress.nft`.
- `hanrel-egress.conf` (`~hanrel/.config/systemd/user/docker.service.d/`): `Environment=DOCKERD=/usr/local/libexec/hanrel/dockerd-egress`, `Environment=DOCKERD_ROOTLESS_ROOTLESSKIT_NET=slirp4netns`, `Environment=DOCKERD_ROOTLESS_ROOTLESSKIT_DISABLE_HOST_LOOPBACK=true`.
- `daemon.json`: `dns: ["10.0.2.3"]`, `builder.entitlements` `network-host: false`, `security-insecure: false`, `builder.gc` `{"enabled": true, "defaultKeepStorage": "20GB"}`, and the crun runtime entry.
- `host-egress.nft`: `table inet hanrel_host_egress`, chain `out` hook output priority -10, rules on `meta skuid "hanrel"` rejecting 169.254.0.0/16, 168.63.129.16, fd00:ec2::254, fe80::/10, and `fib daddr type local` except 127.0.0.0/8.
- CI fixtures (set by the setup script, exported to the test as env): `EGRESS_PRIVATE_IP` (eth0 address) with `python3 -m http.server --bind <ip> 18080` and `--bind 127.0.0.1 18081` running as the runner. Positive controls before the test, run as root (the host floor applies only to uid hanrel): `curl -sf -H Metadata:true 'http://169.254.169.254/metadata/instance?api-version=2021-02-01'` and `curl -sf http://$EGRESS_PRIVATE_IP:18080/` succeed.

- [ ] **Step 1: Write the failing tests** (probe image alpine pinned by digest; the probe prints `OPEN <target>` or `BLOCKED <target>` using `nc -z -w 3` for TCP and `wget -q -T 3 -O /dev/null` for https; each BLOCKED must return within 2 s, proving reject):
  - `TestEgressRuntime`: `runtime.Run` on network `hanrel-egresstest`; BLOCKED for `169.254.169.254:80`, `168.63.129.16:80`, `$EGRESS_PRIVATE_IP:18080`, `10.0.2.2:18081`, `10.0.2.3:80`; OPEN for `https://github.com/`; `nslookup github.com` succeeds.
  - `TestEgressBuild`: `build.Builder` with `AllowLocal` on a temp repo whose Dockerfile runs the same probe into `/egress.txt` (targets in a context file); same expectations read back with `docker run --rm <img> cat /egress.txt`.
  - `TestEgressBuildNetworkHostRefused`: a Dockerfile with `RUN --network=host true` fails to build, and the build log mentions the `network.host` entitlement.
  - `TestEgressCountersMove`: `nsenter --user=/proc/<child_pid>/ns/user --net=<state>/netns --preserve-credentials nft -j list table inet hanrel_egress` before and after `TestEgressRuntime`'s probes; the counters on the `never4` and `private4` reject rules increased.
  - `TestEgressHostFloor`: delete the Layer 1 table, run one probe container; `169.254.169.254:80` and `$EGRESS_PRIVATE_IP:18080` still BLOCKED (host floor); then `systemctl --user restart docker` and assert the table is back with its comment (wrapper path).
  - `TestEgressIPv6RulesPresent`: the listing contains the `ip6 daddr != 2000::/3` reject rule.
  - Also run the existing `TestEndToEnd` in this job: the policy must not break a normal deploy, the proxy, or DNS.
- [ ] **Step 2: Push and read one `rootless` run. Expected: FAIL (files not installed).**
- [ ] **Step 3: Write the files and the setup script changes. `docs/privileges.md`: new "Egress policy" section (both layers, the files and their owners and modes, what the installer does as root once, the `network-host: false` entitlement, why `dns: 10.0.2.3`, the explicit limit that Layer 1 is enforced by the uid it constrains and Layer 2 is the floor); rewrite "Outbound network" to say builds and containers reach only the public internet.**
- [ ] **Step 4: Push and read one `rootless` run. Expected: every egress test and `TestEndToEnd` PASS. Resolve the research VERIFY points (AppArmor and setns, the `in` chain versus published ports, BuildKit RUN DNS) from this run and note each outcome in the ledger.**
- [ ] **Step 5: Commit `Add the egress policy and prove it in a rootless CI job`.**

---

### Task 9: Serve refuses builds and deploys when the egress table is missing

**Files:**
- Create: `internal/egress/egress.go`, `internal/egress/egress_test.go`, `internal/egress/testdata/list-ok.json`, `internal/egress/testdata/list-nocomment.json`
- Modify: `internal/deploy/deploy.go`, `internal/deploy/deploy_test.go`, `internal/serve/serve.go`, `internal/serve/serve_test.go`, `test/e2e/egress_test.go`, `docs/privileges.md`

**Interfaces:**
- Produces:
  ```go
  package egress
  const Version = "hanrel-egress v1"
  var ErrMissing = errors.New("egress policy is not loaded: user containers and builds could reach cloud metadata and private networks")
  type NS struct{ StateDir string } // $XDG_RUNTIME_DIR/dockerd-rootless, else /run/user/<uid>/dockerd-rootless
  func Default() NS
  func (n NS) Check(ctx context.Context) error           // ErrMissing wrapped with the reason
  func (n NS) list(ctx context.Context) ([]byte, error)   // nft -j list table inet hanrel_egress
  func nftArgs(stateDir, childPID string, nft ...string) []string // nsenter argv
  func parse(j []byte) (optin []string, err error)        // requires table comment Version, chains fwd and in, set optin
  ```
  `nftArgs` returns `--user=/proc/<pid>/ns/user --net=<stateDir>/netns --preserve-credentials -- /usr/sbin/nft <nft...>` for `exec.CommandContext("nsenter", ...)`; `childPID` read from `<stateDir>/child_pid` must be all digits.
- Produces (`internal/deploy`): `Deployer.Egress func(ctx context.Context) error` (nil skips: dev Macs and `--allow-rootful` CI). Called in `Execute` before `build` (failure: `fail(dep, "egress", ...)`, builder never called) and in `run` after `EnsureNetwork`, before `Runner.Run` (covers deploys, rollbacks and Restore).
- Produces (`internal/serve`): `func egressMode(goos string, rootless, allowRootful bool) (required bool, warning string)`: required only on linux with a rootless daemon; otherwise a warning that the egress policy is not enforced. When required, serve runs the check once at startup and refuses to start on error, then sets `Deployer.Egress`.

- [ ] **Step 1: Write the failing tests**
  - `TestParse` (unit): `list-ok.json` (shape of real `nft -j` output, copied from the Task 8 CI run) parses with `optin == []`; `list-nocomment.json` and `{"nftables":[]}` return `ErrMissing`.
  - `TestNftArgs` (unit): exact argv for state `/run/user/1001/dockerd-rootless`, pid `4242`; pid `42; x` errors.
  - `TestEgressModes` (serve unit): linux+rootless required; linux+rootful+allowRootful not required with a warning; darwin not required with a warning.
  - `TestEgressRefusesBuildAndRun` (deploy unit): with a live d1, set `Egress` to return `ErrMissing`; a new deploy fails with an error containing `egress`, the fake builder saw 0 requests, the runner started nothing, d1 is still live and routed; a rollback fails the same way with no new container.
  - `TestEgressCalledAfterNetwork` (deploy unit): the fake records call order; `EnsureNetwork` comes before the second `Egress` call, which comes before `Run`.
  - `TestEgressFailClosed` (rootless e2e): start serve, deploy once, delete the table with `nft delete table inet hanrel_egress` via `nftArgs`; the next deploy over the API ends `failed` with an egress error and no new container exists; restart docker through systemd; the next deploy succeeds.
- [ ] **Step 2: Run `go test ./internal/egress/ ./internal/deploy/ ./internal/serve/`. Expected: compile failure.**
- [ ] **Step 3: Implement. `docs/privileges.md`: hanrel serve execs `nsenter` and `nft` as uid hanrel in its own namespaces (CAP_NET_ADMIN there only), reads `child_pid` and `netns` from the rootlesskit state dir, and refuses to start, build or deploy without the table.**
- [ ] **Step 4: Run `go test -race ./...`, then push and read one `rootless` run. Expected: PASS.**
- [ ] **Step 5: Commit `Refuse builds and deploys when the egress policy is missing`.**

---

### Task 10: Per-project private egress opt-in (runtime only)

**Files:**
- Modify: `internal/store/store.go`, `internal/store/store_test.go`, `internal/runtime/runtime.go`, `internal/runtime/runtime_test.go`, `internal/egress/egress.go`, `internal/egress/egress_test.go`, `internal/deploy/deploy.go` (export `Network`), `internal/serve/serve.go`, `internal/api/api.go`, `internal/api/handlers.go`, `internal/api/api_test.go`, `cmd/hanrel/main.go`, `cmd/hanrel/main_test.go`, `test/e2e/egress_test.go`, `README.md`, `docs/privileges.md`

**Interfaces:**
- Produces (`store`): `Project.PrivateEgress bool` (`json:"privateEgress"`); migration in `Open`: add `private_egress INTEGER NOT NULL DEFAULT 0` to `projects` when `pragma_table_info('projects')` lacks it; `func (s *Store) SetPrivateEgress(teamID, idOrName string, on bool) (Project, error)` (team scoped, `ErrNotFound` across teams); `func (s *Store) PrivateEgressProjects() ([]Project, error)` (all teams).
- Produces (`runtime`): `func (r *Runtime) BridgeName(ctx context.Context, network string) (string, error)`: `"br-" + id[:12]`, `cerrdefs` not found passed through.
- Produces (`egress`): `func (n NS) SyncOptIn(ctx context.Context, bridges []string) error`: every name must match `^br-[0-9a-f]{12}$` (so `docker0`, the build bridge, can never be added); reads current elements via `list`, then `nft add element inet hanrel_egress optin { <name> }` / `delete element` per difference, each a separate-args exec.
- Produces (`deploy`): `func Network(p store.Project) string` (was `network`).
- Produces (`serve`): the `Deployer.Egress` closure becomes: `Check`, then bridges of `PrivateEgressProjects()` (skip not found networks), then `SyncOptIn`. Also run once at startup.
- Produces (`api`): action `projects:update`; `PATCH /api/projects/{project}` body `{"privateEgress": bool}` (field required, unknown fields 400), audited as `projects:update` with target `<name> privateEgress=<bool>`, returns the project. Takes effect for running containers at the next sync (next deploy, rollback, or restart).
- Produces (CLI): `hanrel project set NAME --private-egress=true|false`. On `true` it prints to stderr: `warning: NAME's containers can now reach private network ranges (your VPC and other hosts). Cloud metadata and this host stay blocked, and builds stay blocked.`

- [ ] **Step 1: Write the failing tests**
  - `TestPrivateEgressMigration` (store): a database created with the Phase 1 schema (raw SQL without the column) opens, gets the column with 0, and `SetPrivateEgress` works; team B gets `ErrNotFound` for team A's project.
  - `TestSyncOptInRejectsNames` (egress unit): `docker0`, `br-xyz`, `br-0123456789abc` (13) error before any exec.
  - `TestBridgeName` (runtime integration): for a fresh network it equals `br-` + the first 12 characters of the network ID; a missing network returns a not found error.
  - API: add `{"PATCH", "/api/projects/" + p.Name, `{"privateEgress":true}`}` to `projectRoutes` (so `TestAuthzCrossTeam` and `TestAuthzCrossProject` cover it); `TestPrivateEgressToggle`: 200, list shows `privateEgress: true`, an audit entry `projects:update` exists; a token without `projects:update` gets 403; `{}` gets 400.
  - CLI: `TestProjectSetPrivateEgressWarns`: stderr contains the warning for `true` and not for `false`.
  - `TestEgressOptIn` (rootless e2e): mark the test project private, deploy; a probe on its network sees `$EGRESS_PRIVATE_IP:18080` OPEN while `169.254.169.254:80` stays BLOCKED; a probe on another project's network and a build step still see the private IP BLOCKED; set it back to false, deploy again, private IP BLOCKED.
- [ ] **Step 2: Run the unit tests. Expected: FAIL.**
- [ ] **Step 3: Implement. README: the opt-in, what stays blocked, and the warning. `docs/privileges.md`: hanrel adds and removes only `br-<id12>` names in `@optin`.**
- [ ] **Step 4: Run `go test -race ./...`, then push and read one `rootless` run. Expected: PASS.**
- [ ] **Step 5: Commit `Let a project opt in to private network egress at runtime`.**

---

### Task 11: Phase 1 parked fixes in deploy and runtime

From the Phase 1 ledger: prune does not protect images of queued rollbacks; `WaitDrains` can race `drains.Go` after a shutdown timeout; stop by name does not check the `hanrel=1` label; no test that the proxy starts before Restore.

**Files:**
- Modify: `internal/deploy/deploy.go`, `internal/deploy/deploy_test.go`, `internal/deploy/deploytest/fakes.go`, `internal/runtime/runtime.go`, `internal/runtime/runtime_test.go`, `internal/serve/serve.go`, `internal/serve/serve_test.go`

**Interfaces:**
- `prune` also keeps the image of every deploy in status `building` or `starting` (rollback rows carry their image from `PrepareRollback`).
- `Deployer` gains a `closed bool` under `mu`; `WaitDrains` sets it; a drain scheduled after that stops the old container synchronously instead of calling `drains.Go`.
- `Runtime.Stop(ctx, idOrName)` inspects first and refuses (returns an error, removes nothing) a container without label `hanrel=1`; a missing container stays nil.

- [ ] **Step 1: Write the failing tests**
  - `TestPruneKeepsQueuedRollbackImage` (deploy unit): 11 superseded images; `PrepareRollback` of the oldest; then a normal deploy finishes and prunes; the queued rollback's image is not in `RemovedImages()`, and executing the rollback succeeds.
  - `TestDrainAfterWaitDrains` (deploy unit, `-race`): call `WaitDrains`, then finish a deploy with `DrainDelay` 50 ms; no panic, old container stopped before `Execute` returns.
  - `TestStopRefusesForeignContainer` (runtime integration): a container created directly without the label is not removed by `Stop(name)`, and the error names the missing label.
  - `TestProxyServesDuringRestore` (serve integration, rootful): with one live deploy in the store whose health check is slow (a fixture app that sleeps 3 s before listening), the proxy listener answers (502 or 200, not connection refused) before `Restore` returns.
- [ ] **Step 2: Run them. Expected: FAIL.**
- [ ] **Step 3: Implement the three changes.**
- [ ] **Step 4: Run `go test -race ./...` and `go test -tags integration ./internal/...`. Expected: PASS.**
- [ ] **Step 5: Commit `Protect queued rollback images, guard late drains, and refuse to stop foreign containers`.**

---

### Task 12: Warm Next.js deploy benchmark

The spec target: warm push to live URL for a typical Next.js app with unchanged dependencies under 20 s, including `next build`, first build excluded. Phase 2 measures the production URL; previews arrive in Phase 3 and reuse the same cache key.

**Files:**
- Create: `test/e2e/bench_test.go` (`//go:build integration && bench`), `test/e2e/testdata/next-bench/` (Next 16 app router, 12 pages, one shared layout, a client component, `next/font` local, about 15 dependencies typical of a small product site, `package-lock.json`, no Dockerfile)
- Modify: `.github/workflows/ci.yml` (`bench` job: same rootless setup as `rootless`, on `workflow_dispatch` and on push to `main`, runs the compiled bench binary as `hanrel` with `HANREL_BENCH_BUDGET=20s`), `README.md`

**Interfaces:**
- Consumes: `startServe`, `repo`-style helpers in `test/e2e` (extend `repo` to take a testdata dir name); the Next template (Task 4).
- `TestWarmNextDeploy`: start serve; create the project from the local fixture repo; deploy 1 (cold) and log its duration; set `NEXT_PUBLIC_MARKER=1`; commit a one-line change to `app/page.tsx` (new marker text); start a timer at the deploy POST; stop it when `GET /` through the proxy returns the new marker; log `cold=<d> warm=<d>`; fail if warm exceeds `HANREL_BENCH_BUDGET` (default `20s`).

- [ ] **Step 1: Write `TestWarmNextDeploy` and the fixture.**
- [ ] **Step 2: Run locally `go test -tags 'integration bench' ./test/e2e/ -run TestWarmNextDeploy -v` (Docker Desktop: numbers are informational). Expected: PASS or a budget failure with timings printed.**
- [ ] **Step 3: Add the `bench` job; README "Speed" section: how to run the benchmark on the reference box (8 vCPU, 32 GB, NVMe) and that CI runners are slower than the reference box.**
- [ ] **Step 4: Trigger one `bench` run with `workflow_dispatch` and read it once. Expected: timings printed; if warm exceeds 20 s on the runner, record the breakdown in the ledger and report it (a budget miss on runner hardware is a finding, not a reason to raise the budget).**
- [ ] **Step 5: Commit `Add a warm Next.js deploy benchmark against the 20 second target`.**
