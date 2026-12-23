# Phase 7: Next.js fidelity

Spec: `docs/superpowers/specs/2026-12-21-hanrel-design.md` ("Next.js fidelity on one box"). `SECURITY-RULES.md` overrides this plan. Next.js facts below were read in the 14.2.35, 15.5.31 and 16.5.3 packages and the docs 16.5.3 ships in `next/dist/docs`, not taken from memory.

**Goal:** a Next.js 15 or 16 app (14 best effort) behaves on one box as its docs say, across redeploys and while two containers overlap, with no change to the repo.

## Pull requests

1. **Cache, action key, skew** (branch `next-cache`): the filesystem cache handler, a cache volume per service, a stable server action key, old static files kept for old clients.
2. **Images, monorepos, test matrix** (`next-matrix`): sharp that always loads, workspace layouts, fixture apps for 14, 15 and 16 and their CI job.
3. **Redis** (`next-redis`), only once managed Redis (#22) is in main: the same handler with a Redis as its store, for a service that asks for it.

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

10. **Redis is opt in** (`nextCacheRedis`, decided after the review of its PR). When on, it holds entries, never invalidations, and only entries that passed probation, so anything wrong with it is a miss. The bound is the handler's own count, a quarter of `maxmemory` read again every 5 minutes, never eviction, which would take the app's keys as well. Even so a full Redis loses keys of the app to that quarter, so the setting and the README recommend one of its own. The client is about 100 lines on `node:net`, since the image must not depend on what the app installed. Cost: a second place for entries, of little use on one box.

## Tests

- `node --test` for the handlers and the wrapper: store, bounds, two processes sharing a directory, corrupt files, unwritable directory.
- Go unit tests: the key per slot, the volume's life (created, shared in an overlap, removed with its preview or service), template rendering.
- The matrix, against a running deploy: ISR, data cache, `revalidatePath`, `revalidateTag`, `use cache`, Pages Router revalidation, middleware or proxy, server actions across a deploy, streaming through the proxy, draft mode, old chunks after a deploy, images on both architectures with `remotePatterns`, a workspace app, isolation between production and previews.
- The warm deploy budget (20 s) with the existing bench.

## Not in this phase

- Workspace packages that need their own build step before the app (say so in the README; the app's `build` script can run it).
- Sharing optimized images between deploys.

# Addendum: `hanrel deploy --dir`

The design's "deploy a local directory". `hanrel deploy myapp --dir .` uploads the directory and deploys it as a preview, with `--prod` to production. Nothing goes through git.

**CLI.** `git ls-files` (tracked and untracked, `--exclude-standard`) names the files, so `.gitignore` means exactly what it means to git, in a directory that is no repo too. The root's `.dockerignore` is applied on top, except to Dockerfiles, `.dockerignore` files and `hanrel.yaml`, which the build itself needs. `.git`, `node_modules`, `.env`, `.env.*` and `.envrc` never go, even when tracked, and the command says so. The files are streamed as tar and gzip, never held in memory or on disk.

**API.** `POST /api/projects/{name}/uploads[?environment=production][&service=S]`, answered with the deploys it made. It is authorized before the body is read, and again after it, like every request.

**Unpacking** the untrusted archive, streamed into a fresh 0700 directory under `<data dir>/builds`:
- 200 MB compressed, 1 GB unpacked, 50,000 entries, 15 minutes for sending and unpacking together, a minimum speed, and 4 uploads on the box at a time, 2 for one team, building ones included. The size is counted by what is written, since a sparse file is a few bytes that unpack to any size.
- Regular files, directories and symlinks only. No hard links, devices or anything else; no absolute path, `..`, repeated name, `.git`, `node_modules` or `.env`. A symlink must be relative, with `..` only at its start, and stay in the tree; nothing is written through one. Anything else refuses the whole upload.
- Removed when the last of its builds ends, on every error, and at the next start after a crash. That sweep covers the leftovers of git builds too, which nothing removed until now.

**Building.** `build.Request` gets a directory in place of a git ref; everything after the fetch is the same code: `hanrel.yaml`, `rootDir`, detection, builders, env, health check. A preview deploys every service of the directory, like a pushed branch; production deploys one service, like `hanrel deploy`.

**Record.** The deploy has no commit, and its ref reads `from a local directory by <who>`, so every list shows it as it is. Rollback reuses the image, as for any deploy. Each person has one such preview per project, on a branch name git cannot have (`.local/...`), so no push can take it over.

| Decision | Cost if wrong |
|---|---|
| **A new action, `deploys:upload`,** and not `deploys:create`. Today a token that can only deploy cannot read secrets, because it runs only what is in the repo. An upload runs any code with the service's env. Members and admin tokens have the action; tokens made before do not gain it. | One more action to give a CI token |
| Refuse a bad archive instead of skipping the bad entry | A tar made by hand needs more care |
| `.env` files never go, although a git deploy has the tracked ones | An app that needs a tracked `.env.production` must set those values in hanrel |

**Tests:** hostile archives one by one, the limits, cleanup after an error, a refusal and a crash, rights (action, project, team, revoked while uploading), the CLI's choice of files, and one deploy of a directory end to end with a rollback.
