# hanrel Phase 1 build ledger: rulings, parked findings, deferred minors

Spec: docs/superpowers/specs/2026-12-21-hanrel-design.md. Security: SECURITY-RULES.md. Branch: phase1-core-deploy (base 513475b on main). Hub agent ID 023.

## Rulings (setup)
- Ruling: branch in place, no worktree. Fresh repo, sole user. Cost if wrong: none.
- Ruling: no explicit model on dispatches. Harshit's CLAUDE.md says use project defaults unless he asks; it overrides the skill. Cost if wrong: higher token spend.
- Ruling: integration tests run against Docker Desktop on this Mac (rootful, not Linux), so the rootless refusal path is only exercised in CI or on Linux. Cost if wrong: the rootless check is untested locally.
- Ruling: --allow-rootful approved by Harshit, for CI only.

## Pre-flight scan
| Pair / task | Produces vs consumes | Finding |
|---|---|---|
| T1 -> T3 | validate.GitURL/Ref/Resolver/ErrInvalid | consistent |
| T1 -> T5 | store CRUD, ListLiveDeploys, Env, secrets.Open | consistent; names globally unique so Host() is collision free |
| T1 -> T6 | tokens, audit, Redactor | consistent |
| T2 -> T5 | Runner methods == Runtime methods | consistent; Limits nil means runtime defaults (T5 test agrees) |
| T3 -> T5 | build.Builder.Build satisfies deploy.Builder | consistent |
| T3 -> T6 | testdata/app created in T3, used by e2e | consistent |
| T4 -> T5 | Router.Set/Has | consistent |
| T5 -> T6 | Deployer, deploytest fakes | consistent (fakes live in deploytest from T5) |
| T2 <-> T6 | --allow-rootful flag defined in serve (T6), rule in T2 | consistent |
| T7 | whole module | needs golangci-lint, gitleaks, actionlint locally; implementer installs pinned versions |
| T1..T7 self | tests vs code | each consistent |
Scan clean.

## Progress
- Task 1: dispatched (base 513475b), implementer agent a5a58cf4c16342a0a
- Task 1: implementer DONE_WITH_CONCERNS, commit 9c80506. Concerns are observations for later tasks; proceeding to review.
- Ruling (carry to Task 3): DNS rebinding between GitURL check and git fetch. For https, Build pins the validated IP with `git -c http.curloptResolve=<host>:443:<ip>`; for ssh, accept residual window (port 22 only, host key checks), documented in a ponytail comment. Cost if wrong: ssh fetch SSRF window to port 22.
- Ruling (carry to Task 6): store.CreateProject does not validate RepoURL; API create handler must call validate.GitURL. Cost if wrong: SSRF at deploy time (still caught by Build's check).
- Task 1: review 1: spec ✅, quality Needs fixes (I1 multi-line secret leak in redactor).
- Ruling: findings that breach SECURITY-RULES (secret leak, SSRF gap) are Important regardless of reviewer grade; SECURITY-RULES is non-negotiable per spec. So Minor 1 (overlap leak), Minor 2 (IP ranges), Minor 3 (numeric hosts) enter the loop. Cost if wrong: one extra small fix round.
- Task 1: minor (deferred): Redactor Write appends to buf before returning error (retry duplicates).
- Task 1: minor (deferred): ListDeploys/ListAudit negative limit means unlimited.
- Task 1: minor (deferred): TestRedactor cases 2/3 ignore Write/Close errors.
- Task 1: fix round 1/5 (4 addressed, 0 open; commits 9c80506..08fb8c6)
- Task 1: minor (deferred): multi-line secret parts shorter than 4 bytes not redacted (same policy as whole values).
- Task 1: complete (commits 513475b..08fb8c6, review clean)
- Ruling: run Task 4 (proxy, pure Go) before Tasks 2/3 because Docker Desktop is down; T4 has no dependency on T2/T3. Cost if wrong: none.
- Task 4: dispatched (base 08fb8c6), implementer a604c90a8312b0c86
- Task 4: implementer DONE, commit 923f4a8; review dispatched (a23ed1f14334ab857).
- Task 4: minor (deferred): HTTP->HTTPS redirect assumes HTTPS on 443.
- Ruling: certmagic `Agreed: true` (Let's Encrypt subscriber terms) is acceptable; Phase 8 installer must show the terms at install. Cost if wrong: legal nicety, no security impact.
- Blocker: Docker Desktop down (needs Harshit). T2, T3, T5 (compiles against T2/T3 types), T6 wait on it.
- Task 4: review: spec ✅, quality Approved.
- Task 4: minor (deferred): Shutdown error ignored; call Close after deadline so streams don't outlive Serve.
- Task 4: minor (deferred): strip X-Real-IP / True-Client-IP too (spoofable to upstream apps).
- Task 4: minor (deferred): proxy-generated 404/502 on HTTPS lack HSTS.
- Task 4: minor (deferred): normalize misses trailing dot and bracketed IPv6.
- Task 4: minor (deferred): run(tlsLast) positional signature fragile.
- Task 4: minor (deferred): empty DataDir gives relative certs path (validate in serve, Task 6).
- Task 4: minor (deferred): TestRouterSwap not concurrent; TestServeWithoutTLS port TOCTOU.
- Task 4: minor (deferred): ErrorHandler drops upstream error, no log.
- Task 4: complete (commits 08fb8c6..923f4a8, review clean)
- Ruling: run Task 7 (CI gates, privileges doc) now while Docker is down; it lints the module as it stands. The final review re-runs all lint gates over the full branch. Cost if wrong: lint fixes for T2/3/5/6 land in the final wave.
- Task 7: dispatched (base 923f4a8), implementer aa85d3b6481776541
- Task 7: implementer DONE_WITH_CONCERNS, commit e86fa3b (toolchain go1.27.5 for stdlib vulns; redirect 404s unknown hosts; integration job unrun). Observations; proceeding to review.
- Task 7: review 1: spec ✅ (privileges.md accuracy gap), quality Needs fixes (I1 rootless host prereqs missing, I2 temp dir writes).
- Ruling: Minor 1 (integration-tagged files never vetted/linted) enters the loop as Important: SECURITY-RULES CI gates must cover all code. Cost if wrong: one line of config.
- Task 7: minor (deferred): push+pull_request both unfiltered runs PR branches twice.
- Task 7: minor (deferred, carry to Task 6): proxy run can return DeadlineExceeded on SIGTERM when streams outlive drain; serve decides exit code.
- Task 7: fix round 1/5 (3 addressed, 0 open; commits e86fa3b..711d466)
- Task 7: minor (deferred): privileges.md "invisible to other host processes" should say unprivileged.
- Task 7: minor (deferred, carry to Task 3): build checkout must be removed after each build (defer RemoveAll) to honor privileges.md.
- Task 7: minor (deferred, Phase 8): real systemd unit needs PrivateTmp=true and Environment=DOCKER_HOST=unix:///run/user/<uid>/docker.sock (no PAM session, XDG_RUNTIME_DIR unset).
- Task 7: complete (commits 923f4a8..711d466, review clean)
- Docker Desktop up (28.1.1, runc only, daemon seccomp profile=unconfined).
- Ruling: Runtime exposes `SeccompProfile() string` (from Info().SecurityOptions, "builtin"/"default"/"unconfined"/custom); on Linux, serve refuses to start when it is "unconfined" unless --allow-rootful (CI) is set; on non-Linux (dev Macs) it logs a warning. SECURITY-RULES requires default seccomp. Cost if wrong: one extra startup check.
- Task 2: dispatched (base 711d466), implementer a7e91896391e5787b
- Task 2: implementer DONE_WITH_CONCERNS, commit af72ebd (moby/moby/client v0.6.4, otel bumped for GO-2026-6974). Observations; proceeding to review.
- Ruling (carry to Task 6): serve treats SeccompProfile "" and "unconfined" as failure on Linux (refuse unless --allow-rootful), warning elsewhere.
- Ruling (carry to Task 5): Run may return (Container{ID}, err) when the container dies before port publish; Deploy must Stop any non-empty ID on error.
- Task 2: review 1: spec ✅, quality Needs fixes (I1 Run leaks container on post-start failure, I2 anonymous volumes leak on Stop; I3 seccomp carried to Task 6 already).
- Ruling: Minor 1 (MemorySwap unset makes 1 GiB limit effectively 2 GiB) enters loop as Important: SECURITY-RULES resource limits. Cost if wrong: one field.
- Ruling: supersedes earlier Task 5 carry: Run will clean up its own container on failure, so Task 5 need not Stop on Run error (still harmless to do).
- Task 2: minor (deferred): Stop("") wipes addr map; Stop by name never clears entry.
- Task 2: minor (deferred): WaitHealthy exit detection only for same-instance addrs; add ponytail comment.
- Task 2: minor (deferred): TestHardening port check vacuous if no bindings.
- Task 2: minor (deferred): env keys unchecked in runtime (validated upstream).
- Task 2: minor (deferred): DefaultLimits exported mutable var.
- Task 2: minor (deferred): go.sum stale otel/sdk hashes; go mod tidy.
- Task 2: fix round 1/5 (3 addressed, 0 open; commits af72ebd..c2007f3)
- Task 2: minor (deferred): TestStopRemovesVolumes cleanup order leaks image/volume on failure paths; setup cleanup lacks RemoveVolumes.
- Task 2: minor (deferred, Task 5/later): crash before port publish gives no diagnostics (log tail omitted since unredacted); consider redacted tail capture.
- Task 2: complete (commits 711d466..c2007f3, review clean)
- Task 3: dispatched (base c2007f3), implementer a8ec010b7795a3eb4
- Ruling (Task 3 DNS pin): add exported `validate.PublicAddr(a netip.Addr) error` (reuse the existing classification) so Build can resolve the host after GitURL passes, check every address, and pin the first public one with `git -c http.curloptResolve=<host>:<port>:<ip>` for https. Cost if wrong: small validate API addition.
- Ruling (Task 3 ssh): Phase 1 has no deploy keys; set GIT_SSH_COMMAND="ssh -o BatchMode=yes" so ssh never prompts; ssh auth, known_hosts, and rebinding pinning for ssh come in Phase 3. Cost if wrong: ssh URLs fail in Phase 1 (expected).
- Task 3: implementer DONE_WITH_CONCERNS, commit 454b94c. Security deviations accepted: HOME=<tmp>/home (repo .gitconfig can't become global), http.followRedirects=false (renamed repos fail closed), `--` before URL, ImageTag validated as hanrel/<project>:<tag>. Carry to Task 5: tags must be exactly that shape.
- Task 3: review 1: spec ✅ (deviations sound), quality Needs fixes (I1 ssh uses host user's keys/config: cross-tenant private repo access).
- Ruling: Build rejects ssh/scp URLs in Phase 1 (default deny) with a clear error; deploy keys arrive Phase 3. Carry to Task 6: API project create also rejects ssh URLs in Phase 1. Cost if wrong: ssh repos unusable until Phase 3.
- Ruling: Minor 1 (no XDG_RUNTIME_DIR in docker child env, rootless may hit rootful socket) enters loop as Important (rootless is a security rule). Cost if wrong: one env var.
- Task 3: minor (deferred): imageTagRe allows trailing hyphen; tie to validate.ProjectName.
- Task 3: minor (deferred): followRedirects=false fails renamed repos; surface clear error later.
- Task 3: minor (deferred): ctx cancel kills parent only; set cmd.WaitDelay / process group.
- Task 3: minor (deferred): non-Dockerfile symlinks (.dockerignore) still followed by docker client.
- Ruling (roadmap): build RUN steps and runtime containers can reach 169.254.169.254 and private ranges (egress SSRF). Not Phase 1 scope; added to roadmap Phase 2 as an egress policy item. Flag to Harshit. Cost if wrong: metadata exposure on cloud VMs until then.
- Task 3: fix round 1/5 (2 addressed, 0 open; commits 454b94c..ddb1624)
- Task 3: minor (deferred): http:// URL gets the ssh-specific error message.
- Ruling (carry to Task 6): validate.GitURL still accepts ssh; API project create must apply https-only in Phase 1 so users get the error at create time.
- Task 3: complete (commits c2007f3..ddb1624, review clean)
- Roadmap commit 6215a72 (egress policy added to Phase 2).
- Task 5: dispatched (base 6215a72), implementer a051858a00e24187e
- Task 5: implementer DONE_WITH_CONCERNS, commit d3ffa30. Concerns 2 and 6 are correctness; addressing before review.
- Ruling: stop-old-after-live order accepted (safer rollback of route on store failure).
- Ruling: crash between superseded and live must not leave no live deploy: add a store method that marks new live and old superseded in one transaction. Cost if wrong: small store addition.
- Ruling: Restore health failure: still set the route to the live deploy's container (it is the user's chosen live version and may be slow to warm), record a warning; never leave an unrouted running container. Cost if wrong: 502s instead of 404s for a broken app.
- Ruling (carry to Task 6): store.ProjectByID is not team scoped; API must resolve project within the token's team before Deploy/Rollback (and for Rollback, check the deploy's project team).
- Ruling: errors.Is lost on redacted errors accepted; API maps by message where needed.
- Task 5: pre-review fixes done, commit 3042722 (PromoteDeploy transaction; Restore routes unhealthy live). Review dispatched over 6215a72..3042722.
- Task 5: review: spec ✅, quality Approved.
- Task 5: minor (deferred): drain goroutine untracked; crash/exit within DrainDelay orphans superseded container (Restore should stop running superseded/failed containers).
- Task 5: minor (deferred): Restore health checks serial, N x 60s startup delay.
- Task 5: minor (deferred): slog warnings of Stop errors not redacted.
- Task 5: minor (carry to Task 6): API must call Deploy/Rollback with a detached context (context.WithoutCancel), not the request ctx.
- Task 5: minor (deferred): failed deploys count toward newest-10 prune window.
- Task 5: complete (commits 6215a72..3042722, review clean)
- Task 6: dispatched (base 3042722), implementer af1804630d6039264
- Task 6: implementer DONE_WITH_CONCERNS, commits b819b3e, c597c95. e2e passes (about 300 requests during redeploy, all 200).
- Ruling: deploys are immutable per spec, so a deploy snapshots its sealed env at deploy time; Rollback and Restore use the target deploy's snapshot (rollback restores the old env too). e2e must not reset VERSION before rollback. Cost if wrong: env changes made after a deploy do not apply to rollbacks of it (matches Vercel).
- Ruling: token recovery: serve bootstraps and prints a new all-actions token when no valid (unexpired, unrevoked) token exists, not only when none ever existed. Cost if wrong: anyone who can read serve's stdout/journal on an expired install gets a token (they already have host access).
- Ruling: API JSON uses camelCase field names (json tags) as the stable contract for the dashboard. Cost if wrong: none.
- Accepted: deploy Prepare/PrepareRollback/Execute split; store.RevokeToken team scoped (fixes cross-team hole) and HasTokens; validate.SystemResolver; api.New returns *Server with Wait.
- Task 6: pre-review fixes done, commit f2a26c9. Review dispatched over 3042722..f2a26c9.
- Task 6: review 1: spec ✅, quality Needs fixes (I1 serve doesn't Wait for in-flight deploys, I2 limiter map unbounded, I3 child token lifetime uncapped [plan-mandated], I4 env set secret in argv [plan-mandated]).
- Ruling: I3 and I4 are plan-mandated but breach SECURITY-RULES intent (token expiry, never leak secrets); spec authority wins, fix both. Child token ExpiresAt = min(now+ttl, parent.ExpiresAt); env set reads value from stdin when given KEY alone or KEY=-. Cost if wrong: CLI usage change.
- Task 6: minor (deferred): e2e never runs serve/runtimeCheck allow-rootful branch.
- Task 6: minor (deferred): e2e cleanup order (srv.Wait before docker cleanup) can leak on failure path.
- Task 6: minor (deferred): build log follow right after 202 can 404 before file exists.
- Task 6: minor (deferred): project create audit written before insert; UNIQUE detected by string match.
- Task 6: minor (deferred): scoped tokens:create token can revoke stronger sibling tokens (DoS, not escalation).
- Task 6: minor (deferred): client.wait has no overall timeout.
- Task 6: minor (deferred): rollback/DELETE ignore junk bodies.
- Task 6: fix round 1/5 (4 addressed, 0 open; commits f2a26c9..c514f14)
- Task 6: minor (deferred): env set empty stdin silently sets "", >1 MiB silently truncated.
- Task 6: minor (deferred): wg.Go vs wg.Wait race if handler outlives 10s HTTP shutdown.
- Task 6: minor (deferred): limiter eviction O(n) when full; /48 holder can rotate /64s to self-evict.
- Task 6: minor (deferred): logs -f stream not tied to server ctx, can outlive store close.
- Task 6: minor (deferred): ContainerCreate cancelled mid-request may orphan a daemon-created container.
- Task 6: complete (commits 3042722..c514f14, review clean)
- Final whole-branch review dispatched (513475b..c514f14), reviewer a200138f089f240f0
- Final review: Ready with fixes. 0 Critical, 8 Important (key regen, auto-restart port drift, outage during Restore, orphan containers, unbounded build, e2e never runs serve, prune window, bootstrap token in journald).
- Ruling: I2 fix = hanrel picks a free host port at Run and publishes it explicitly so Docker restarts keep it (confirm drift first with a docker restart integration test); ErrorHandler logs upstream errors. Cost if wrong: rare port TOCTOU at Run (Run already fails cleanly).
- Ruling: I8 (bootstrap token reaches journald) deferred to Phase 8 installer; recorded in roadmap. Cost if wrong: dev-only Phase 1 installs print the token to whatever captures stdout.
- Ruling: ProjectName tightened to a DNS label (no trailing hyphen) and "api" reserved; spec regex updated. Cost if wrong: one more rejected name.
- Ruling: spec wording "Docker only through its API" amended to allow `docker buildx` via exec.Command with separate args (SECURITY-RULES permits it). Cost if wrong: doc drift.
- Ruling: audit-before-write for env set and project create stays (audit records attempts; fail closed). Cost if wrong: an audit entry for a failed write.
- Final fix wave dispatched (base c514f14), one fixer.
- Final fix wave: DONE_WITH_CONCERNS, commits c514f14..7f87c7d (8 commits). Restart leg found and fixed drain/Restore race (WaitDrains). Scoped re-review dispatched.
- Final fix wave re-review: all 16 addressed, no Critical/Important breakage.
- Parked: prune does not protect images of queued (building/starting) rollbacks. Ruling: real but rare (needs a concurrent deploy to push the image out); fails cleanly; fix in Phase 2. Cost if wrong: an accepted rollback can fail with image missing.
- Parked: WaitDrains can race drains.Go if API Shutdown times out. Ruling: only after a 30s shutdown timeout; fix in Phase 2 with a closed guard. Cost if wrong: possible panic on a slow shutdown.
- Parked: stop-by-name does not check the hanrel=1 label. Ruling: names embed random deploy IDs on hanrel's own rootless daemon; add label check in Phase 2. Cost if wrong: theoretical removal of a same-named foreign container.
- Parked: fixed host port can be taken while a container awaits restart. Ruling: inherent to the fixed-port ruling; Phase 6 sleep work revisits addressing. Cost if wrong: that app stays down until hanrel restarts.
- Parked: no test that proxy starts before Restore; port-clash retry untested. Ruling: verified by reading; add tests in Phase 2.
- Parked: spec input-validation line still says "https or ssh"; API already rejects ssh at create. Ruling: doc-only, fix alongside Phase 3 ssh work.
- Parked: BuildKit job may outlive a killed buildx client. Ruling: Phase 2 builds work.
