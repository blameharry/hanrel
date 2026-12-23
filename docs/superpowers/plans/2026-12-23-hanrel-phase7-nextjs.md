# Phase 7: Next.js fidelity

Spec: `docs/superpowers/specs/2026-12-21-hanrel-design.md` ("Next.js fidelity on one box"). `SECURITY-RULES.md` overrides this plan. Next.js facts below were read in the 14.2.35, 15.5.31 and 16.5.3 packages and the docs 16.5.3 ships in `next/dist/docs`, not taken from memory.

**Goal:** a Next.js 15 or 16 app (14 best effort) behaves on one box as its docs say, across redeploys and while two containers overlap, with no change to the repo.

## Pull requests

1. **Cache, action key, skew** (branch `next-cache`): the filesystem cache handler, a cache volume per service, a stable server action key, old static files kept for old clients.
2. **Images, monorepos, test matrix** (`next-matrix`): sharp that always loads, workspace layouts, fixture apps for 14, 15 and 16 and their CI job.
3. **Redis** (`next-redis`), only once managed Redis (#22) is in main: the same handler with the project's Redis as its store.

## How it works

`wrap-next.mjs` already wraps the app's `next.config` in the image. It now also writes `.hanrel/` beside it (the handlers and a random build id) and points `cacheHandler` (14, 15, 16) and `cacheHandlers` (`default` and `remote`; under `experimental` in 15) at them, unless the app sets its own. During `next build`, and at run time without a usable cache directory, the handlers are Next's own.

**What a redeploy keeps**

| Entry | Kept? | Why |
|---|---|---|
| `fetch` and `unstable_cache` data | yes | keyed by request or function, not by build, as on Vercel |
| tag and path invalidations | yes, shared | a `revalidateTag` that lands on the old container must reach the new one |
| rendered pages and route handlers | only for the same build | their HTML names that build's chunks; a rollback finds its own again |
| `use cache` entries | only for the same build | as Next does itself; its key names the build unless the app fixes the build id |
| optimized images | no | cheap to redo; a public file can change under the same URL |
| `/_next/static` of earlier builds | the last 5, at most 128 MB | an open tab still loads its chunks |

A page missing from the store falls back to the one prerendered in the image, unless one of its tags was invalidated after it was built.

**Store:** one volume per service and per preview, mounted at `/hanrel-cache`, shared only by the containers of that slot. An entry is one file, written aside and renamed. Invalidations are appended to numbered log files, so two containers never rewrite each other's; a new file starts with everything still known, so nothing is forgotten unless more than 1 MB of different tags is live. Entries are bounded at 512 MB. Every error is a miss, never a failed request.

**Everything on disk is bounded, per service:** entries 512 MB, invalidations 6 MB, browser files of earlier builds 128 MB, all in the volume; pictures 256 MB in the container, by `images.maximumDiskCacheSize` where the installed Next has it (it would take half of the free disk) and by `next-start.cjs` where not. Without a usable volume Next caches in memory only (50 MB), since its own files are never deleted.

**Hostile visitors** (added after the first review). A visitor chooses paths, queries, headers and cookies. So: a request is `res.revalidate()` only with the build's own `previewModeId`, compared in constant time; tags hanrel makes from a path are hashed; a new entry is on probation in a quarter of the room and is kept only once it is asked for again a minute after it was made; pictures have a cap of their own, which Next 14 lacks. What is left: a flood that asks for every made up path twice, a minute apart, costs the app a render and two requests for each 4 KB it displaces, and displaces what nobody asked for in that time.

## Decisions and their cost if wrong

1. **Extend Next's handler rather than replace it.** Build output is read by Next's own code. Cost: it requires two internal modules of `next`; if a release moves them the handler falls back and the matrix fails.
2. **Builds do not reuse fetch results of earlier builds** (`.next/cache/fetch-cache` is deleted before `next build`). That cache never hears `revalidateTag`, so a redeploy could bring back content that was already invalidated. Cost: a build repeats its fetches.
3. **No `deploymentId`.** Next already detects skew by its build id, random per build. Setting one puts it into every bundle and could cost warm build time. Cost: Next's `?dpl=` marker is missing, which nothing here routes on.
4. **The server action key is an HMAC of the master key** per service, and per preview, unless the app sets `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY`. Action ids are salted with it, so it keeps ids stable as well. It ends up in the image, as Next's own does. Cost: two previews of one commit no longer share the `next build` layer.
5. **The volume is a new kind of mount.** The design asks for a filesystem cache that outlives a deploy, so it needs no new privilege, only an entry in `docs/privileges.md`. An image asks for it with a label; a user's Dockerfile that sets the label gets a cache volume of its own service, nothing else.
6. **No memory layer in front of the files.** The kernel caches them. Cost: some microseconds per hit; add one if a benchmark asks for it.
7. **`distDir` and `outputFileTracingRoot` are set by hanrel**, because the image layout depends on them. Cost: an app that reads its own `distDir` at run time sees `.next`.

8. **A Next.js app in a workspace is built from the workspace's directory**, not only from its `rootDir`. An app with its own lockfile keeps building alone. Cost: an edit in another package of the workspace reaches the build context, so it can cost a rebuild.
9. **hanrel adds a pinned sharp only when the app has none that loads**, checked in the final image. Cost: about 0.3 s per build, and a download for such an app.

10. **Redis holds entries, never invalidations, and only entries that passed probation.** So it is always optional: anything wrong with it is a miss, and a flood of made up paths never reaches the app's Redis. The client is about 100 lines on `node:net`, since the image must not depend on what the app installed. It keeps to a quarter of `maxmemory` with an index and a script inside Redis, because production Redis evicts keys with a TTL and would otherwise trade the app's sessions for pages. Cost: a second place for entries that the shared volume already handles on one box; measured on a laptop, a read takes 0.16 ms from the volume and 3 ms from Redis in Docker. It earns its place once a service runs on more than one machine.

## Tests

- `node --test` for the handlers and the wrapper: store, bounds, two processes sharing a directory, corrupt files, unwritable directory.
- Go unit tests: the key per slot, the volume's life (created, shared in an overlap, removed with its preview or service), template rendering.
- The matrix, against a running deploy: ISR, data cache, `revalidatePath`, `revalidateTag`, `use cache`, Pages Router revalidation, middleware or proxy, server actions across a deploy, streaming through the proxy, draft mode, old chunks after a deploy, images on both architectures with `remotePatterns`, a workspace app, isolation between production and previews.
- The warm deploy budget (20 s) with the existing bench.

## Not in this phase

- Workspace packages that need their own build step before the app (say so in the README; the app's `build` script can run it).
- Sharing optimized images between deploys.
