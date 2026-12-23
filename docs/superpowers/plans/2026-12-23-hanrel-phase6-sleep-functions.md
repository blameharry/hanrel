# hanrel Phase 6: sleep and functions

Spec: `docs/superpowers/specs/2026-12-21-hanrel-design.md`. `SECURITY-RULES.md` overrides this plan. Built on the service model of Phase 4.

## PRs, in order (each stacked on the one before)

1. **Sleep and wake.** Two tiers, wake on request, bounds.
2. **Per-push URLs.** A replaced preview deploy sleeps instead of answering 410.
3. **Functions.** `api/*` files in non-Next repos.

## 1. Sleep and wake

**Setting.** `sleep` in the service config: `""` (previews sleep, production does not), `"on"` (production too), `"off"` (never). Web, static and private services take it; workers and cron jobs refuse it. Like every setting it is read from the deploy's snapshot, so it applies at the next deploy.

**What sleeps together.** A group: the live deploys of one project in production, or in one preview. Its sleepable public services sleep together and wake together, because they can call each other inside the network where the proxy sees nothing. Private services sleep with them only when *everything* in the group is sleepable. One worker, cron job or `sleep: off` service keeps all of the group's private services awake, since it may call them at any time.

**Companions.** `Deployer.Companions` is the one hook for containers of a preview that are not services (Phase 5: its Redis). They sleep under the rule for private services and are up before any service starts. In the stop tier they are stopped too: a preview Redis has no persistence, so it comes back empty, like the memory of every stopped service. Keeping them paused instead would hold their memory for as long as the preview exists.

**Tiers.** No request open or finished on any host of the group for 5 min: `docker pause`. For 30 min: `docker stop` (container kept, so its log and filesystem survive). An open WebSocket or stream counts as a request until it closes.

**The race with a request.** `Router.Sleep` checks "idle and nothing in flight" and turns the routes into held ones under the lock every request takes, *before* anything is paused. A request is therefore either counted first (no sleep) or held (wakes it). None can reach a paused container.

**Waking.** The first held request starts one wake for the group, not tied to its client; the others wait for the same one. Paused containers are resumed and routed at once. Stopped ones pass the egress check, start, and must be healthy. If the old container cannot start (its host port was taken meanwhile) or dies, it is recreated from the image once.

**Locks.** A build holds its slot's lock for minutes, so sleep and wake use a lock per group instead, held for the transition only. Order: slot, then group. A release marks its group busy (no sleeping), wakes the group's other members, and switches the route under the group lock.

**Restart.** Nothing is stored. At startup a sleepable group whose public container is paused or not running is simply asleep: the next request wakes it. After a reboot sleeping previews cost nothing.

**Bounds** (an attacker can only send requests):

| Bound | Value | Past it |
|---|---|---|
| Held requests per group / on the box | 100 / 1000 for production, 1000 for previews | 503 at once |
| Time a request is held | 30 s | 504; the wake goes on |
| Containers starting at once from stopped | 8 for production, 8 for previews, 4 of either per project | wait, inside the 30 s |
| After a failed wake | 10 s without another try | 503 at once |
| Free memory below 10% of the box | a preview stops paused previews; production stops any preview, then paused production | 503 if still short |

## 2. Per-push URLs

Kept live, for the images a preview keeps anyway (3 per service: the current one and two before it). An asleep deploy costs its image and nothing else: its container is created by the first request, paused at 5 min and *removed* at 30. At most 4 replaced deploys are awake on the box; one more takes the place of the longest idle one, or gets a 503 if all four have open requests.

The replaced container has no name on the preview's network, so branch traffic never reaches it; its own internal calls go to the branch's current private services. A service with a disk keeps answering 410 (two containers must never write one disk), as does a deploy whose image is gone.

## 3. Functions

A web service without a Dockerfile, whose repo has function files under `api/` and is not Next.js, another server framework, or an app with its own `start` script, gets one container that serves the static output and the functions. The runtime is one dependency-free Node file.

- The routes are a table made once by walking `api/` while the image builds (no symlinks, no names starting with `_` or `.`). A request path is only ever looked up in that table, never joined to a file path, so nothing outside `api/` can run.
- `[param]` and `[...rest]` segments; a literal segment wins over a parameter.
- Forms: `export function GET(request)` and the other methods, `export default { fetch }`, and `export default (req, res)` with Vercel's helpers (`req.query`, `req.cookies`, `req.body`, `res.status`, `res.json`, `res.send`, `res.redirect`).
- esbuild bundles each function while the image builds, as an ES module or CommonJS by the same rule as Vercel.

## Decisions

| Decision | Why | Cost if wrong |
|---|---|---|
| Sleep state is not stored | Docker already knows it; no migration, nothing to disagree with | The idle clock starts over when hanrel restarts |
| A sleepable web service called by name from a worker is not woken | The proxy never sees that call. Keeping the web service awake for any worker would mean no preview with a worker ever sleeps | That call fails while it sleeps; `sleep: off` fixes it, and the README says so |
| Private services wait for their health probe on a wake from stopped | The web service must not get a refused connection | About half a second more for a full-stack wake |
| Stopping for sleep gives 5 s after SIGTERM, not `drainSeconds` | Nothing is in flight, and a request arriving meanwhile has to wait it out | Work an app does after its last response is cut, which pausing did 25 min earlier |
| Memory guard by free memory, not by adding up limits | Limits are overcommitted on purpose: 20 full-stack previews would never fit a sum | A burst can pass the check before its memory shows; the 10% margin and 8 starts absorb it |
| Timings are constants | Nobody has asked for others | One config field each |
| Per-push URLs live for 3 deploys, not forever | Every further one is an image on disk per push | Older links answer 410; raise `keepPreviewImages` |
| esbuild 0.28.2, a checked binary in the build stage only | Node's own type stripping was the first plan. It keeps `import { VercelRequest } from "@vercel/node"` as a real import and fails, and needs file extensions on imports: most existing functions would break | One pin to bump; it never reaches the running image |
| Functions run in one process | One container per deploy is what makes them cheap | A function that blocks or crashes the process affects its neighbours |

## Tests

Idle, race, single wake, bounds and restart on the in-memory fakes with the time passed in. Pause, stop, resume and name resolution once against real Docker, which also prints the wake times. Routing and handler forms with `node --test`. Authz tables gain nothing: there is no new endpoint, `sleep` goes through the existing `PATCH`.
