# hanrel

A self-hosted Vercel plus Render style platform in one Go binary. Point it at a git repo with a Dockerfile, and it builds the image, runs it in a hardened container, and serves it at `<project>.<base-domain>` with on-demand TLS.

Security rules are non-negotiable: read [SECURITY-RULES.md](SECURITY-RULES.md). The privileges the daemon needs are listed in [docs/privileges.md](docs/privileges.md).

## Features

- Projects from **https** git repos (no ssh). A repo with a `Dockerfile` at the root is built as is; Next.js, static sites and anything Railpack can plan build with zero config (see [Zero config builds](#zero-config-builds)). Git URLs are validated and pinned to public addresses.
- Builds run in rootless BuildKit containers scoped per team (production), per project (branch previews) and per fork pull request (throwaway), so builds never share a cache across those lines (see [Build containers](#build-containers)).
- Every app container runs rootless, with all capabilities dropped, `no-new-privileges`, the default seccomp profile, and limits of 1 CPU, 1 GiB memory and 512 PIDs unless its service sets others, published on loopback only.
- Several services per project: web services with their own hosts, private services reachable only by name inside the project, background workers, cron jobs and static sites, each with its own deploys, env, command, limits and optional persistent disk (see [Services](#services)).
- Zero downtime deploys: the new container must pass a health check before traffic moves; the old one finishes its open requests, then gets SIGTERM.
- Rollback to any of the newest 10 images, without rebuilding.
- Scale to zero: previews, and production services that ask for it, are paused after 5 minutes without requests, stopped after 30, and wake on the next request (see [Sleep](#sleep)).
- GitHub App integration: one App per box created from a manifest, repos linked to projects, private repos fetched with short lived installation tokens (see [Connect GitHub](#connect-github)).
- Push to deploy and previews: the production branch deploys on push, every other branch and pull request gets a preview with a branch URL and per push URLs, a check run and a PR comment (see [Previews](#previews)). Fork pull requests build only after a maintainer approves the exact commit.
- Webhooks, or polling for a box GitHub cannot reach, with a reconcile pass that catches up missed deliveries.
- Env values per environment (production and preview), sealed with AES-256-GCM under a 0600 key file, never returned by the API, and redacted from build and runtime logs.
- Scoped, expiring API tokens (only SHA-256 hashes stored) and an append-only audit log.
- A host routing proxy on ports 80 and 443. Production hosts get Let's Encrypt certificates on demand, only for hosts with a live deploy; previews are served from a DNS-01 wildcard certificate (Cloudflare), optionally on a separate preview domain.
- Egress policy: builds and containers reach the public internet only (see [Private network egress](#private-network-egress)).

## Running serve locally

Needs Go, git, and Docker with buildx. On Linux, Docker must run in rootless mode with a seccomp profile; `serve` refuses to start otherwise (`--allow-rootful` exists for CI only). On macOS it warns and continues, for development.

```sh
go build ./cmd/hanrel
./hanrel serve --data "$PWD/data" --base-domain localtest \
  --http 127.0.0.1:8080 --https 127.0.0.1:8443 --api 127.0.0.1:7070
```

- `--data` must be an absolute path. It is created with mode 0700 and holds the SQLite database, the master key, certificates and build logs.
- Back up `master.key` together with `hanrel.db`: the database's env values are sealed under that key and cannot be recovered without it. `serve` creates a key only while the database holds no sealed values; if the key is missing later it refuses to start until you restore it.
- The API binds to loopback by default. A non loopback `--api` address requires `--tls` (the API then serves a certificate for `api.<base-domain>`: the `*.<base-domain>` wildcard when there is one, otherwise its own, obtained on demand). With `--tls` the API speaks only HTTPS, on a loopback address too, so point the CLI at `HANREL_URL=https://api.<base-domain>`; the default `http://127.0.0.1:7070` then fails.
- `--tls --email you@example.com` turns on ACME for the proxy on `--http` and `--https` (default `:80` and `:443`).
- `--preview-domain D` serves previews under another domain; see [Preview certificates and the preview domain](#preview-certificates-and-the-preview-domain).
- `serve` never prints a token (under systemd its output is kept by journald). Create the admin token yourself, once `serve` has started for the first time: `hanrel token bootstrap --data DIR`, run as the user `serve` runs as (`sudo -u hanrel hanrel token bootstrap --data /var/lib/hanrel`). It prints a token for the default team with every action and a 90 day expiry, once, stores only its hash, and is audited as `tokens:bootstrap`. While a valid token exists it refuses; if you lost yours, `--force` creates another. After every token expired or was revoked it works again, without a restart.

Apps are then reachable through the proxy by Host header, for example `curl -H 'Host: myapp.localtest' http://127.0.0.1:8080/`.

## CLI

The client commands live in the same binary. They read `HANREL_URL` (default `http://127.0.0.1:7070`; plain http is only allowed to loopback) and `HANREL_TOKEN` (required).

```sh
export HANREL_TOKEN=<admin token>
hanrel project create myapp --repo https://github.com/you/myapp.git [--branch main] [--port 3000]
hanrel project list
hanrel project set myapp [--private-egress=true|false] [--fork-preview-env=true|false]
printf '%s' "$DATABASE_URL" | hanrel env set myapp DATABASE_URL   # value on stdin, never in argv
printf '%s' "$STAGING_DB_URL" | hanrel env set myapp DATABASE_URL --preview   # the preview environment
hanrel deploy myapp [--ref v1.2.0] [--wait]
hanrel deploys myapp
hanrel service create myapp api --port 4000 -- node api.js   # a second web service, at myapp-api.<base-domain>
hanrel logs DEPLOY_ID [--build] [-f]
hanrel rollback DEPLOY_ID
hanrel token create [--project myapp] --actions deploys:create,deploys:read [--ttl-days 30]
hanrel token revoke TOKEN_ID
hanrel audit
hanrel previews list myapp
hanrel previews approve myapp 42 [--sha COMMIT]   # build exactly that commit of fork PR 42; without --sha it shows the head and asks
printf '%s' "$CF_API_TOKEN" | hanrel dns set cloudflare   # box owner: wildcard certificates; restart serve to apply
```

`env set` reads the value from stdin (one trailing newline is stripped; `KEY=-` means the same). An empty value is refused unless `--allow-empty` is passed, so a closed stdin never silently blanks a secret. `KEY=VALUE` still works but warns, since it exposes the value in the process list and shell history.

`deploy --wait` polls every 500 ms and exits 1 if the deploy fails. The app listens on its service's port, which is also passed in as `PORT`.

Deploys are immutable: each one keeps a sealed snapshot of the env, and the service settings, at deploy time. Env and settings changes apply to the next deploy only, and a rollback restores the old image together with both.

## Services

A project runs one or more services. It is created with one, the **primary** service `web`, served at `<project>.<base-domain>`; `hanrel deploy NAME` and `hanrel env set NAME KEY` without `--service` act on it.

| Type | Public host | Port | Healthy when |
|---|---|---|---|
| `web` | `<project>-<service>.<base-domain>` | yes | `healthPath` answers under 400, or `/` under 500 without one |
| `private` | none | yes, on the project network only | `healthPath` answers with success, or the port accepts a TCP connection without one |
| `worker` | none | none | it has run for 5 seconds without exiting |
| `cron` | none | none | its image is built; nothing runs until the schedule says so |
| `static` | `<project>-<service>.<base-domain>` | nginx, managed by hanrel | like `web` |

Web and private services reach each other at `http://<service>:<port>` on the project's own network. A private service publishes no port on the host. A running container gets its name at its next deploy after the upgrade that added this.

```sh
hanrel service list myapp
hanrel service create myapp api --port 4000 --health-path /healthz -- node api.js
hanrel service create myapp internal --type private --port 4000 --root-dir apps/internal --disk-path /data
hanrel service create myapp jobs --type worker --drain-seconds 120 -- node worker.js
hanrel service create myapp digest --type cron --schedule "0 6 * * *" -- node digest.js
hanrel service create myapp docs --type static --root-dir docs --publish-path dist
hanrel service set myapp api --memory-mb 512 --cpu-millis 500
hanrel deploy myapp --service api
printf '%s' "$KEY" | hanrel env set myapp API_KEY --service api
hanrel service delete myapp api
```

| Setting (flag, JSON) | Meaning | Default |
|---|---|---|
| `--port`, `port` | where the container listens, also passed as `PORT` | 3000 |
| `--health-path`, `healthPath` | must answer under 400 before a deploy goes live | any answer under 500 on `/` |
| `-- CMD ARG...`, `command` | replaces the image's entrypoint and command. A list of arguments, never a shell string | the image's own |
| `--cpu-millis`, `cpuMillis` | CPU limit, 1000 is one CPU (50 to 256000) | 1000 |
| `--memory-mb`, `memoryMB` | memory limit, no extra swap (16 to 1048576) | 1024 |
| `--pids`, `pids` | process limit (8 to 32768) | 512 |
| `--root-dir`, `rootDir` | the directory of the repo to build; nothing outside it is in the build | the repo root |
| `--dockerfile`, `dockerfile` | a Dockerfile, as a path inside `rootDir` | detected |
| `--drain-seconds`, `drainSeconds` | how long a replaced container may finish its open requests (WebSockets included), and then again after SIGTERM (1 to 300) | 30 s, then 10 s |
| `--sleep auto\|on\|off`, `sleep` (`""`, `"on"`, `"off"`) | when a web, static or private service [sleeps](#sleep): in previews only, in production too, or never | previews only |
| `--disk-path`, `diskPath` | mounts the service's persistent disk there | no disk |
| `--schedule`, `schedule` | cron only, required: minute, hour, day of month, month, day of week, in **UTC** | |
| `--timeout-seconds`, `timeoutSeconds` | cron only: ends a run (1 to 86400) | 3600 |
| `--previews`, `previews` | cron only: run it in previews too | false |
| `--publish-path`, `publishPath` | static only: the directory to serve, as a path inside `rootDir` | `out`, `dist` or `build` after a build, else `rootDir` if it is a plain site |

**Cron jobs.** Each run is a fresh container of the live deploy, with its env, settings and disk, on the project network. A schedule field is `*`, `n`, `a-b` or a list of these, each with an optional `/step`; names and `@daily` are not supported. A run still going when the next is due makes hanrel skip that one, and minutes missed while hanrel is down are not made up. At most 5 production runs go at a time on the box, and apart from them 2 of previews; the others wait, listed as running, and their timeout starts when they do. A run is not retried, and restarting hanrel ends it. `hanrel run NAME SERVICE` starts one now, `hanrel runs NAME SERVICE` lists them with exit codes, and `hanrel logs RUN_ID [-f]` shows the output, redacted. The newest 100 runs of a service are kept, with up to 10 MiB of output each. API: `POST` (`deploys:create`) and `GET` (`deploys:read`) `/api/projects/{name}/services/{service}/runs`, `GET /api/runs/{id}` and `GET /api/runs/{id}/logs?follow=1` (`logs:read`).

**Static sites.** hanrel runs the `build` script of `package.json` if there is one, then serves the result as described in [Zero config builds](#zero-config-builds). Without one, set `publishPath`: hanrel serves `rootDir` itself only if it has an `index.html` and no `package.json`, `Dockerfile` or other language's files, and otherwise fails the deploy, so source code is never published by accident. Custom headers and redirects are not supported yet.

### Sleep

A service that sleeps is **paused** once none of its hosts has had a request for 5 minutes: it uses no CPU and keeps its memory. After 30 minutes it is **stopped**, which frees the memory. The next request wakes it and is held until it is up. Previews sleep unless a service says `--sleep off`; production sleeps only with `--sleep on`. Workers and cron jobs never sleep.

- An open request keeps a service awake for as long as it lasts, WebSockets and streams included.
- The services of one preview (or of one project's production) that sleep do so together, and wake together. Private services sleep with them only if *everything* there can sleep: a worker, a cron job or a service with `--sleep off` may call them at any time, so any of those keeps them awake.
- **Only requests through the public host wake a service.** A worker that calls a sleeping web service at `http://web:3000` gets no answer. Set `--sleep off` on that web service, or move what the worker needs to a private one.
- Background work in a web service (timers, queues, in-memory schedules) stops while it is paused. Put it in a worker or a cron job.
- What a paused service holds in memory survives; what a stopped one holds does not. Its log, filesystem and disk do. Stopping sends SIGTERM and waits 5 seconds, whatever `drainSeconds` says.
- A request waits at most 30 seconds (then `504`, while the wake goes on). If the service does not start, requests get `503` and hanrel tries again after 10 seconds. At most 100 requests wait for one wake, and 1000 on the box; more get `503` at once.
- At most 8 stopped containers start at a time, and none while less than a tenth of the box's memory is free: hanrel first stops paused services, the longest idle first, then answers `503`. A flood of requests to sleeping previews cannot push production out of memory.
- A preview's own Redis (when it has one) sleeps with the preview under the same rule as a private service, and is up before any service of the preview is. It is not persistent: paused it keeps its data, stopped after 30 minutes it **starts empty**. Production databases never sleep.
- After hanrel or the box restarts, services that slept, or did not come back by themselves, wait for their next request.

**Deploys that overlap.** The new container starts, becomes healthy and takes over before the old one stops. For a private service both answer to the same name for that moment: a connection to the one that is not listening is refused at once and clients try the next address, but a client that never retries another address can see one failed connection. Two copies of a worker run side by side until the old one exits.

**Disks.** A disk is a Docker volume that belongs to one service and starts empty. Two containers must never write it at once, so a service with a disk is **down for a few seconds on each deploy and rollback**: the old container stops, then the new one starts, and its host answers 503 meanwhile. If the new one does not become healthy, the old one is started again. Rolling back never rolls back the disk. Clearing `diskPath` keeps the data; `service delete` is refused until you pass `--delete-disk` (`?deleteDisk=true`), which deletes it for good. A preview gets its own empty disk, deleted when the preview closes. Disks have no size limit and are not backed up yet.

**`VOLUME` in an image.** Each path an image declares as a `VOLUME` gets an empty volume that any user can write and that is deleted with the container. Files the image has at that path are not copied in. To keep the data, set `diskPath` to exactly that path; a disk path above it is refused.

- Another web service is served at `<project>-<service>.<base-domain>`. Project names and service hosts are one namespace: a host that is already taken is refused with 409. The combined label is at most 48 characters and follows the project name rules.
- Env belongs to one service. A service never sees another's.
- A push to the production branch deploys every service of the project (see [Blueprint](#blueprint)), and a push to any other branch builds a preview of all of them (see [Previews](#previews)).
- `service set` changes only what it names, and applies at the next deploy. `service delete` stops the service and removes its route, env and images; its deploys stay listed. The name and host stay taken until its last deploy has ended. The primary service cannot be deleted.
- API: `GET` and `POST /api/projects/{name}/services`, `GET`, `PATCH` and `DELETE /api/projects/{name}/services/{service}`, and under the latter `deploys` (`GET`, `POST`) and `env/{key}` (`PUT`), with the same actions as the project's own routes. The body of `POST` is `{"name", "type", "config"}`, and of `PATCH` the settings to change. Changes are audited as `services:create`, `services:update` and `services:delete`.
- Upgrading: each existing project becomes one primary service with the same port, host, env and deploys the first time the new version starts. Running containers are not restarted. The database cannot be opened by an older hanrel afterwards, so back it up first.

## Blueprint

A `hanrel.yaml` at the root of the repo declares the project's services. A push to the production branch applies it and deploys everything in it; so does `hanrel deploy NAME --all [--ref R]` (`POST /api/projects/{name}/releases`, needs `deploys:create` and `projects:update`).

```yaml
databases:
  - name: main
    engine: postgres          # or redis
    version: 18               # optional; fixed once the database exists
    memoryMB: 2048
services:
  - name: web
    type: web
    healthPath: /healthz
    env:
      - key: LOG_LEVEL
        value: info            # not a secret: it is in the repo, and shows in logs
        previewValue: debug    # optional, for previews
      - key: STRIPE_KEY
        sync: false            # set with hanrel env set; production refuses to deploy without it
      - key: DEBUG_TOKEN
        sync: false
        previewOnly: true      # production does without it
      - key: DATABASE_URL
        fromDatabase: {name: main}   # property: host, port, user, password or database
      - key: SESSION_SECRET
        generate: true         # 32 random bytes, made once for production and once for previews
  - name: api
    type: private
    port: 4000
    rootDir: apps/api
    diskPath: /data
  - name: digest
    type: cron
    schedule: "0 6 * * *"
    command: [node, digest.js]
    previews: true
```

- `databases:` declares managed databases with `name`, `engine`, `version` and the settings of `hanrel db create`; `fromDatabase` gives a service one property of one of them (`url` if none is named). One push can declare both: the deploy waits for a database that is still starting. In a preview the same line leads to the preview's own database.
- Every setting has the name it has in the JSON column of the table above. Unknown keys, repeated keys and wrong types are errors: check a file with `hanrel blueprint check`, which needs no server.
- `hanrel blueprint export NAME` (`GET /api/projects/{name}/blueprint`, `projects:read`) prints the file for the project as it is. It lists env keys as `sync: false`, never values, and marks the ones only previews have with `previewOnly: true`. Committing it changes nothing about the project.
- **The file wins.** Services and env values it declares are read only through the API (409). A key that already has a value set through the API cannot also get one in the file: the deploy fails and names the key, and the API's value is never touched. Mark the key `sync: false` to use it. Env vars it does not mention, and `sync: false` and generated ones, are still set through the API. Services made through the API stay editable and deploy along with the declared ones.
- **A file manages only what it names.** A service of the same name and type made through the API is adopted: it keeps its host and variables and takes its settings from the file. The same name with another type is refused, and nothing of the file is applied.
- **The project's own host** (`<project>.<base-domain>`) is the primary service's, called `web`, so name your main service `web`. Under another name it gets that host only if the primary was never used (never deployed, no variables or disk set) or is in the file already, and only if it is the file's one new `web` or `static` service. Otherwise it is a service of its own, at `<project>-<service>.<base-domain>`.
- **Removing a service from the file does not touch it.** It is not deployed or deleted by that commit: it runs on as it is, becomes editable, and keeps the file's last values as its own variables. The release lists it under `left`, and the service says which commit dropped it in `leftBlueprint`. Later pushes deploy it like any service made through the API; `hanrel service delete` removes it.
- A file cannot give a service more than the box has room for: every CPU, three quarters of the memory, 8192 processes. A service that already has more, set through the API, keeps it.
- A file that is wrong, or that cannot be read, changes nothing. It shows up as a failed deploy of the primary service, or as a failed check run on a branch.
- **Previews** run the file of their own commit, and a branch's file reaches nothing but that branch's preview. Services it adds or gives another type exist only there and never get in production's way; they start without variables set through the API. Each preview gets its own generated values, the same on every push. CPU, memory, processes and cron timeouts are lowered to what the same service has in production, or to the defaults if it has none, and the build log says so. A preview has at most five services more than the project, or ten. A fork pull request's `hanrel.yaml` is not read: forks run the project's own services and settings.
- Services start side by side, in no set order. Make a service that needs another retry.

## Databases

```sh
hanrel db create myapp main --engine postgres             # or redis; the web service gets DATABASE_URL or REDIS_URL
hanrel deploy myapp                                       # links apply from the next deploy
hanrel db link myapp main DATABASE_URL --service jobs     # give another service the URL too
hanrel db set myapp main --memory-mb 2048                 # restarts the database
hanrel db delete myapp main                               # asks for the name; takes a final backup first
```

- Postgres 16, 17 and 18 (default), Redis 7 and 8 (default), chosen with `--version` and fixed from then on. Images are pinned by digest; a hanrel release that moves a pin restarts the databases of that version once, on the new minor version.
- A database is reachable only by containers on its project's network, under its own name, and publishes no port. Services and databases of a project share one set of names. The connection is plain TCP inside that network.
- A service sees a database only through a link, which sets one env var to its `url` (the default), `host`, `port`, `user`, `password` or `database`. Creating a database links it to the primary service unless `--services` says otherwise. An env value you set by hand under the same key wins, and a key that is linked already stays as it is: the answer lists such services in `notLinked`.
- Passwords are random, sealed like env values, never returned by the API, and redacted from logs. The Postgres role owns its database and is not a superuser; it can install the extensions Postgres marks as trusted (`pg_trgm`, `pgcrypto`, `hstore` and others).
- Redis keeps an append only file. Its data may use half the memory limit; past that it evicts keys that have a TTL, never others.
- Defaults are 1 CPU, 1024 MB and 512 processes (`--cpu-millis`, `--memory-mb`, `--pids`).
- `status` is `creating`, `available`, `restoring`, `failed` (with `error`) or `deleting`. Changing a limit or restarting hanrel tries a failed one again. An `available` one with an `error` could not be changed (its new image could not be pulled, for example) and runs on as before.
- A database whose volume is gone becomes `failed`; restore a backup into it. hanrel never starts an empty one in its place, and never removes a database's volume except when you delete the database. If the very first start was cut off, it begins again in a new volume and `error` names the old one.
- A project has at most 10 databases. When hanrel starts, databases and apps come back side by side, so an app may have to retry its first connection.
- API: `GET` and `POST /api/projects/{name}/databases`, `GET`, `PATCH` and `DELETE /api/projects/{name}/databases/{db}` (`DELETE` needs `?confirm=<name>`), `GET /api/projects/{name}/services/{service}/links`, and `PUT` (`{"database", "property"}`) and `DELETE` on `links/{key}`. Create, change and delete answer 202 and finish in the background. Audited as `databases:create`, `databases:update`, `databases:delete`, `databases:link` and `databases:unlink`.

### In hanrel.yaml

- A database made through the API is taken over by the file that names it, with its data and password. Its engine and version cannot change there.
- Taking a database out of the file **never deletes it**: it keeps running and becomes editable.
- A file cannot take a key from a database if that key already has a production value or another link set through the API: the push is refused and says so.
- A branch that adds a database cannot be previewed until the database runs, since previews use the project's own server: merge that part first, or make the database with `hanrel db create`.

### Previews

- A preview gets **its own Postgres database and role** on the project's server, under the same env vars its services have in production. The role can connect to that database only, not to production's or another preview's. It exists from the preview's first deploy until the preview closes; stopping a preview keeps it.
- It starts empty. `hanrel service set myapp web --preview-seed -- npm run db:seed` (`previewSeed`) runs a command once in each new preview, in the service's image and with its env, before the service first starts: use it for migrations and sample data. Its output is in the build log. If it fails, the deploy fails, and the next push starts over with a new database. Migrations a later push adds are for the app to run when it starts.
- `hanrel db set myapp main --preview-copy=true` fills new previews from the newest backup instead. Preview code then sees **production's data**, so it is off by default.
- Fork pull requests get no database unless the project gives them the preview env (`--fork-preview-env`), and then always an empty one. A fork never gets production's data.
- Previews share the production server's CPU, memory and connections (20 per preview).
- **Redis: previews get none yet**, and no `REDIS_URL` from a link. Set one in the preview env if the app needs it.

### Backups

```sh
hanrel db backup myapp main                               # one now; one a night is automatic
hanrel db backups myapp                                   # all of the project's, deleted databases included
hanrel db restore myapp main bk_...                       # asks for the name
hanrel db create myapp main2 --engine postgres --from-backup bk_...
hanrel db bucket myapp --endpoint https://s3.eu-central-1.amazonaws.com --region eu-central-1 --bucket acme-backups --access-key AKIA... <secret.txt
```

- Every database is backed up once a night after 03:00 UTC, up to four at a time, each on its own: one that is slow or stuck holds up no other. A dump or copy that makes no progress for 5 minutes is stopped. A night missed while hanrel was down is made up, and a failed one is tried again after an hour. A database that is `failed` gets a failed backup on record, so it is not missed in silence. The newest 7 are kept (`--backups N`). Manual and final backups stay until you delete them.
- Backups are files in `<data dir>/backups` (0600): `pg_dump` custom format for Postgres, RDB for Redis. **They are not encrypted**, so they restore with stock tools even when the box and its `master.key` are gone. They are on the same disk as the databases until you set a bucket. hanrel keeps at least 1 GiB free and refuses a backup or restore that is likely to need more.
- With a bucket set, every backup is also copied there. Whoever sets the bucket receives all of the project's data, so that needs an action of its own, `backups:target`, and is audited with the endpoint and bucket. Setting it writes and deletes a small object first. Use a private bucket and a key that can only write, read and delete under that prefix. The endpoint must be https on a public address: private ranges are refused, as for git URLs, so a MinIO inside your network does not work. One copy may hold 5 GiB; a larger backup stays on the box and its `error` says so.
- **Restore** backs up the current contents first (kept like the nightly ones), then loads the backup beside them, and switches only when it has loaded completely. If anything fails before that, the database keeps its data and its `error` says what happened, with the engine's error code and never a row. Open connections are cut at the switch, and writes made while it loads are lost. The settings `ALTER DATABASE` made (timezone, search_path) stay as they are now; a new database gets those of the backup. Settings of the role (`ALTER ROLE app SET`) are not in a backup.
- A restore is a job that runs once (`hanrel db restores myapp main`). If hanrel restarts in the middle, it is finished if the restored data was in place already, and marked failed with the old data in place if not.
- If the file on the box is lost or damaged, the copy in the bucket is used. Size and SHA-256 are checked either way.
- A backup restores into the same engine at the same or a newer major version. That is also how you upgrade: back up, create a database of the new version `--from-backup`, link it, deploy.
- **Delete** takes a final backup first. If that fails nothing is deleted; repeat the delete, with `--skip-final-backup` to go on without one.
- A Redis restore leaves the volume it replaced on the disk, as every volume that held a database's data stays until that database is deleted.

#### Moving to a new box

1. Install hanrel and stop it. Copy `hanrel.db`, `master.key` and `backups/` from the old data directory into the new one, owned by the `hanrel` user, files 0600 and directories 0700. Stop the old hanrel first, so the last writes are in them.
2. Start hanrel. Each database shows as `failed` because its volume is not on this box. None is started empty.
3. `hanrel db backups myapp`, then `hanrel db restore myapp main bk_...` for each. It comes back under the same name and password, so apps need no change. If `backups/` was lost too, the copies in the bucket are used.

Without `hanrel.db`, the files still restore with stock tools: `pg_restore -d ...` for Postgres, or as the `dump.rdb` of a Redis server without an append only file.

- API: `GET` and `POST .../databases/{db}/backups`, `POST .../databases/{db}/restore` (`{"backup", "confirm": "<name>"}`), `GET .../databases/{db}/restores`, `GET /api/projects/{name}/backups`, `DELETE .../backups/{id}`, and `GET`, `PUT`, `DELETE /api/projects/{name}/backup-target`. Audited as `databases:backup`, `databases:restore`, `backups:delete` and `backups:target`.

## Private network egress

By default a project's containers and every build reach the public internet only: private ranges (your VPC, other hosts on your LAN), cloud metadata and the host itself are refused. A project that needs a private database or service can opt in:

```sh
hanrel project set myapp --private-egress=true
# warning: myapp's containers can now reach private network ranges (your VPC and other hosts). Cloud metadata and this host stay blocked, and builds stay blocked.
```

- Only the project's running containers gain private ranges (RFC 1918, CGNAT and the other reserved IPv4 ranges). Cloud metadata (`169.254.0.0/16`, Azure WireServer), the host's own addresses and loopback stay blocked, and so does every build, including this project's: build steps run on `docker0`, which the policy never lets opt in.
- The change applies to the project's running containers before the command returns, both ways. Opting out also cuts connections they opened while opted in (a connection pool to a private database): the next packet a container sends on one is refused. If hanrel cannot apply it (the egress sync fails), the request fails with `privateEgress saved but not yet applied`: the setting is stored and applies at the next successful sync (any deploy, rollback or `hanrel serve` start), and the reason is in the serve log.
- The toggle is `PATCH /api/projects/{name}` with `{"privateEgress": true}`, needs `projects:update`, and is audited as `projects:update` with the target `<name> privateEgress=<bool>`.

## Tokens and scopes

Every API request carries `Authorization: Bearer <token>`. A token belongs to one team, optionally to one project, and holds a list of actions:

| Action | Allows |
|---|---|
| `projects:create` | create projects (team wide tokens only) |
| `projects:read` | list projects and their services |
| `projects:update` | change project settings (private egress, GitHub link), and create, change and delete services. With `deploys:create` it can run any command in a service (`command`), so the two together can read its env values |
| `deploys:create` | deploy a project's services |
| `deploys:read` | list and read deploys |
| `deploys:rollback` | roll back to an earlier deploy |
| `env:write` | set env values (values are write only) |
| `logs:read` | stream build and runtime logs, redacted |
| `tokens:create` | create and revoke tokens |
| `audit:read` | read the team audit log (team wide tokens only) |
| `settings:admin` | box settings such as the GitHub App (unscoped tokens of the default team only; anyone else gets 404) |
| `previews:read` | list a project's previews |
| `previews:approve` | approve a fork pull request's preview build |
| `databases:read` | list databases and links (never credentials) |
| `databases:write` | create databases, change their limits, link them to services, take backups |
| `databases:delete` | delete databases and backups, and restore over a database |
| `backups:target` | set or remove the bucket a project's backups are copied to; its holder can send all of the data anywhere |

- Tokens minted before an action existed do not hold it, and a token can never grant itself more. After an upgrade that adds an action (such as `projects:update`), create a new admin token holding every action with `hanrel token bootstrap --data DIR --force`, then revoke the old one (`hanrel token revoke ID`). A general way to extend existing admin tokens comes with the Phase 9 auth work.
- A token can only grant actions it holds itself, and a project scoped token can only create tokens for its own project. Token lifetimes are 1 to 365 days (default 90), and never longer than the lifetime left on the token that creates them.
- Anything in another team, or outside a scoped token's project, answers 404. A missing action answers 403. A missing, unknown or expired token answers 401.
- A client (an IPv4 address, or an IPv6 /64) that sends 10 bad tokens within a minute gets 429 until its budget refills.
- Project and service creation, changes and deletion, applied blueprints, deploys, rollbacks, env writes (key only) and token creation and revocation are written to the audit log with the token ID and the client IP. If the audit write fails, the request fails.

## Connect GitHub

hanrel talks to GitHub as one GitHub App per box, created from a manifest, so there is no dashboard form to fill in:

```sh
hanrel github setup [--org ORG]   # box owner (settings:admin, default team)
hanrel github link myapp you/myapp
hanrel github assign INSTALLATION_ID TEAM   # box owner: let another team link repos of an installation
```

1. `hanrel github setup` runs on your machine. It listens on `127.0.0.1` and prints a local URL; open it in a browser on the same machine. The page sends the App manifest to GitHub (`--org` creates the App under an organization). Click "Create GitHub App". GitHub redirects back to the local listener with a one time code, which the CLI checks against a random `state` and passes to `hanrel serve`. The server exchanges it for the App's private key and secrets and stores them sealed with the master key; they never touch your machine, and the code is never printed or logged. The command waits up to 10 minutes and prints the install URL.
2. Install the App on the repos you want (`https://github.com/apps/<slug>/installations/new`). It asks for read access to contents and metadata and write access to checks and pull requests, and listens for `push`, `pull_request` and `check_run` (the fork approval button). An App created before `check_run` was added to the manifest does not send it: enable the `Check run` event in the App's settings on GitHub (Permissions and events, Subscribe to events), or fork approval buttons do nothing.
3. `hanrel github link PROJECT OWNER/REPO` links a project (`projects:update`). The project's `repoUrl` must be `https://github.com/OWNER/REPO` (with or without `.git`). hanrel stores the repo's immutable id, so a rename keeps the link: the project's `repoUrl` follows at the next event from the repo, or within 10 minutes. One repo links to one project.
4. Installations belong to teams, and only the box owner decides which: a team can link only repos of an installation assigned to it. When the box owner (an unscoped default team token with `settings:admin`) links a repo whose installation has no team yet, it is assigned to the default team. For any other team, the box owner runs `hanrel github assign INSTALLATION_ID TEAM` first (the id is in the installation's GitHub settings URL). Reassigning an installation unlinks the previous team's projects from its repos and tears down their previews; their production keeps running. A team linking a repo it has no installation for gets the same 404 as a repo the App is not installed on, so it cannot probe which repos the App covers.

Webhook or polling: by default the App delivers webhooks to `https://api.<base-domain>/api/github/webhook`, which needs the API reachable from GitHub. Start `hanrel serve --github-poll` before `hanrel github setup` on a box GitHub cannot reach: the App is then created with webhooks off and hanrel polls instead (see [Polling and reconcile](#polling-and-reconcile)). App creation, every assignment and every link are audited (`github:app`, `github:assign`, `projects:github`). Back up `master.key` with `hanrel.db`: without it the App's key cannot be opened.

## Zero config builds

A repo without a Dockerfile still deploys. hanrel picks the first path that fits, in this order:

1. A `Dockerfile` at the repo root: built as is.
2. Next.js (`next` in `package.json`): hanrel's cached Next.js template.
3. A static site or SPA: hanrel's static template.
4. Railpack, for everything else it can plan.
5. Otherwise the build fails with a message saying to add a Dockerfile.

The package manager comes from `packageManager` in `package.json`, else the lockfile (pnpm, yarn, bun, npm), else npm. With the lockfile present the install is frozen (`npm ci`, `--frozen-lockfile`, `--immutable`); without it, a plain install. bun is hanrel's pinned version from its GitHub release, checked against a recorded sha256; pnpm and yarn come through Node's corepack, which checks the npm registry signatures.

Next.js notes:

- The app is built with `output: "standalone"`. hanrel keeps your `next.config.*` (object, function or async function, ESM, CJS or TypeScript) and wraps it to set `output`; anything else you set still applies. `output: "export"` is built by the static template instead.
- The image runs `node server.js` as the non-root `node` user, with only the standalone server, `.next/static` and `public`.
- Project env vars are available to `next build` as BuildKit secrets, never as build args or image layers. The dependency install never sees them. Secrets stay out of the image only if the build does not copy them in: `NEXT_PUBLIC_*` values are inlined into the client bundle by design, and any env value a page reads while it is prerendered, or that `next.config` copies into `env`, ends up in the built output and so in the image. Read secrets at request time, never at build time.
- Dependencies, the install layer and `.next/cache` are cached per project (never shared between projects), so a redeploy that only changes source skips the install.
- Only apps at the repo root are supported for now; monorepos need a Dockerfile.

Static site and SPA notes:

- A repo is a static site when it is one of: Vite or Create React App (`vite` or `react-scripts` in `package.json`) with a `build` script; Next.js with `output: "export"` in `next.config.*`; or no `package.json` but an `index.html` at the root (and no marker of another language, such as `go.mod` or `requirements.txt`).
- With a build, hanrel installs and runs `build` like the Next.js template (same per project caches, env only as BuildKit secrets, never seen by the install), then serves the first of `out`, `dist` or `build` that exists. If none exists the build fails. A plain `index.html` repo is served as is, with no build.
- The image is `nginx-unprivileged` running as a non-root user, listening on `$PORT`. A path that is not a file falls back to `/index.html`, so client side routes work.
- Project env vars the bundler inlines end up in the public files: Vite inlines `VITE_*` and Create React App `REACT_APP_*` (and any value your build config copies in), so anyone who loads the site can read them. Never give a static project a secret under those names.
- Dotfiles and dot directories (`.env`, `.git`, anything starting with `.`) are never served (404) and symlinks are never followed. `.git` is left out of the image unless your own `.dockerignore` re-adds it (`!.git`); even then nginx never serves it.

Railpack notes:

- Everything else Railpack can plan builds through Railpack v0.46.1, pinned: Node servers (Express and friends, with a `start` script), Astro, Remix and React Router, SvelteKit, Nuxt, TanStack Start, Angular SSR, Python, Go, Ruby, PHP, Rust, Java (Maven, Gradle), Elixir, Deno, .NET, Gleam, Zig, C++, shell scripts and Procfiles.
- `railpack prepare` runs in a locked down container (see `docs/privileges.md`), never on the host. Railpack's builder and runtime images are pinned by digest; a plan naming one hanrel has no digest for is refused.
- Env vars are available to the running app, not during Railpack builds; use a Dockerfile, or a framework hanrel builds itself, if you need build-time env. The build log names the skipped keys (never the values). Caches and layers are per project, keyed by an unguessable per-project value derived from the master key (see `docs/privileges.md`).
- Railpack images run as root inside the container (railpack#286). Under rootless Docker that is an unprivileged host uid with all capabilities dropped. Add a Dockerfile if you want a non-root image.

## Tests

```sh
go test -race ./...                    # unit tests, no Docker
go test -tags integration ./...        # Docker tests, including the end-to-end tests in test/e2e
node --test internal/build/templates/*.test.mjs   # the Next.js config wrapper (Node 24)
```

On a rootful daemon with AppArmor (GitHub's ubuntu runners) the tests that start a rootless BuildKit builder, including every end-to-end test, skip: Docker's default AppArmor profile blocks the builder and hanrel never runs it unconfined. They run on Docker Desktop and in the rootless job.

The `rootless` tag needs rootless Docker as user `hanrel` with the egress policy loaded, as the CI `rootless` job sets it up; [docs/rootless-local.md](docs/rootless-local.md) runs the same on a dev machine:

```sh
GOOS=linux GOARCH=arm64 go test -c -tags rootless -o /tmp/build.test ./internal/build/
scripts/rootless-local.sh run internal/build /tmp/build.test -test.v          # Railpack, builder gate, builder isolation
GOOS=linux GOARCH=arm64 go test -c -tags rootless,integration -o /tmp/e2e.test ./test/e2e
scripts/rootless-local.sh run test/e2e /tmp/e2e.test -test.v -test.timeout 20m  # egress proof and every end-to-end flow
```

The rootless end-to-end binary adds the GitHub flows against a fake GitHub with real builds: `TestGitHubPreviewFlow` (push, preview, check run, comment), `TestForkPreviewFlow` (approval gate, throwaway builder), `TestTeardownFlow` (branch delete, PR close, limits) and `TestPollingFlow` (polling instead of webhooks).

The end-to-end test starts the real serve path in process (`serve.Run`, what `hanrel serve` calls, with the `--allow-rootful` semantics and test only local repo builds) on loopback listeners against the local Docker daemon. It deploys `test/e2e/testdata/app`, redeploys under load with no failed requests, checks log redaction, rolls back, restarts serve on the same data dir and checks the app is routed again at the rolled back version, and removes every container, image and network it created.

## Speed

The target: a warm push of a typical Next.js app with unchanged dependencies is live in under 20 seconds, `next build` included (the first build of a project is excluded). Two benchmarks measure it on `test/e2e/testdata/next-bench` (Next 16 app router, 12 pages, a shared layout, a client component, a local font, 16 dependencies, `package-lock.json`), each with one cold deploy and then a one line change to `app/page.tsx`:

- `TestWarmNextDeploy`: production, built in the team's build container, timed from the deploy POST until `GET /` through the proxy returns the new text.
- `TestWarmPreviewDeploy`: a preview of branch `bench`, linked through a fake GitHub and built in the project's preview build container, timed from the signed push webhook until the branch host returns the new text.

Both log `cold=<d> warm=<d> load=<d>` and a breakdown (clone and detect, build with per step BuildKit times, the `--load` share of the build, container start, health check, route switch), and fail if warm exceeds `HANREL_BENCH_BUDGET` (default `20s`). `load` is what BuildKit spent exporting the image and streaming it into Docker (`exporting to docker image format` or `exporting to oci image format`, then `importing to docker`): the cost of building outside the Docker daemon.

Warm numbers (2026-12-23, per-team builders, dev Mac):

| Where | Production warm | Preview warm | `load` |
|---|---|---|---|
| Rootless box (`scripts/rootless-local.sh`) | 5.1 to 5.6 s | 4.7 to 4.9 s | 1.2 to 1.3 s |
| Docker Desktop (informational) | 5.5 s | 5.5 s | 1.8 s |

Before per-team builders (Docker's default builder, no `--load`) the rootless box's warm production deploy took 4.0 to 4.7 s, so the builders cost about 1 s per deploy, roughly the size of `load`.

On the reference box (8 vCPU, 32 GB, NVMe, Ubuntu 24.04, rootless Docker as user `hanrel`):

```sh
go test -c -tags integration,bench -o /tmp/bench.test ./test/e2e
cd test/e2e && HANREL_BENCH_BUDGET=20s /tmp/bench.test -test.v -test.run 'TestWarmNextDeploy|TestWarmPreviewDeploy'
```

Elsewhere: `go test -tags 'integration bench' ./test/e2e/ -run 'TestWarmNextDeploy|TestWarmPreviewDeploy' -v` against the local Docker (Docker Desktop numbers are informational), or `scripts/rootless-local.sh run test/e2e /tmp/bench.test -test.v -test.run 'TestWarmNextDeploy|TestWarmPreviewDeploy'` with a `GOOS=linux` binary. The CI `bench` job runs both benches (and `TestLoadTime`, the check of the `load` parser), on every push to `main` and on demand (`workflow_dispatch`). GitHub runners are slower than the reference box, so a CI miss is a finding to look into, not proof the target is missed.

## Build containers

Every production build runs in its team's own rootless BuildKit container, `hanrel-bk-<team ID>`, so teams never share a build cache, a cache mount, or a layer built with a secret. hanrel starts it on the team's first build (well under a second once the image is pulled) and stops it after 15 minutes without a build; its cache lives on in the volume `hanrel-bk-<team ID>-state` (garbage collected at 5 GB). Branch previews of a project build in that project's own preview builder, `hanrel-bkp-<project ID>`, whose state production never reads; each fork pull request build gets a throwaway builder removed after the build. Disk: up to 5 GB of builder state per team and per previewed project, plus one fork builder's state per concurrent fork build while it runs. Each builder gets 2 CPUs, 2 GiB and 4096 PIDs. It runs with a narrow, approved exception to the container rules, listed with its reasons in `docs/privileges.md` (Build containers).

The cost: the finished image is copied from the builder into Docker with `--load`, about 1.2 s on a dev box and 2.5 s on a GitHub runner per build (see Speed). A loopback registry can replace it if the warm deploy target is missed.

Needs one `/etc/subuid` and one `/etc/subgid` range of at least 65536 ids for the hanrel user (the installer's default); serve refuses to start otherwise.

## Previews

Once a project is linked to its GitHub repo (`hanrel github link`), pushes deploy themselves:

- A push to the project's branch (`main` by default) is a production deploy of exactly the pushed commit.
- A push to any other branch builds that commit as the branch's preview: every web, static, private and worker service, on a network of its own where they find each other by name as in production. A cron service runs in previews only with `--previews` (`"previews": true`). Pushing the same commit again does nothing.
- Before deploying, hanrel asks GitHub whether the pushed commit is still the branch's head, so a replayed old delivery never redeploys an old commit.
- At most 2 preview builds run at a time on the box (production builds do not count). A push to a branch whose previous build is still waiting for a slot cancels that build; a build that already started is never cancelled.
- Every preview build gets a check run, `hanrel / <project>`, on its commit, covering all of its services: in progress while it builds, then success (its details link is the branch URL) or failure (with the error and the last 50 lines of the build log, redacted). A cancelled build's check run is marked cancelled.
- Each pull request from a branch of the same repo gets its own comment per project (a branch heading two PRs gets two), created once and edited after every build while the PR is open: the branch URL, the newest push's URL, its commit and status. A reopened PR's comment is edited again, never duplicated. Branch names, fork owners and any other text from GitHub users reach Markdown only as one inline code span, so they never render as links, mentions, issue refs, entities or HTML. A PR whose head is the production branch gets no preview and no comment.
- Pull requests from forks build only after a maintainer approves that exact commit. See [Fork pull requests](#fork-pull-requests).
- Preview build logs and check runs are redacted with the preview's own env only. Production values are never redacted there, so preview code cannot use a check run to confirm a guessed production secret.

Preview hosts live under `--preview-domain` (default: the base domain; see [Preview certificates and the preview domain](#preview-certificates-and-the-preview-domain)). `hanrel previews list NAME` (`GET /api/projects/{name}/previews`, `previews:read`) shows each preview's label, host, state, open pull requests, head commit and last push; never env.

### Teardown and limits

- Deleting a branch tears its preview down: the branch and per-push URLs stop answering (404), its containers are stopped and its images removed. The preview's state becomes `closed`; pushing the branch again (even at the same commit) builds it as an active preview.
- Closing a pull request tears its preview down and edits its comment to `Preview removed (PR closed).` For a same repo PR that is the branch preview, unless another open PR still comes from the branch; the next push to the branch rebuilds it. A fork PR's preview is always torn down.
- A build running when its preview is torn down is cancelled; if it finishes anyway its result is discarded (no route, no container, image removed) and the deploy fails with `preview closed`.
- Uninstalling the GitHub App, or removing a repo from the installation, tears down every preview of the affected projects and unlinks them (production keeps running). Suspending the installation stops builds and token use for its projects until it is unsuspended.
- At most 10 previews per project are live. When a preview goes live and the project has more, the one with the oldest push is stopped (state `stopped`: containers and routes gone, images and the row kept). An hourly pass also stops previews with no push for 7 days. A push to a stopped preview rebuilds it; a rollback does not revive it.
- A branch or PR host stays claimed by its preview after teardown, so no other branch can take it over.

### Polling and reconcile

With `hanrel serve --github-poll` (for a box GitHub cannot reach), hanrel lists each linked repo's branches and open pull requests every 30 s (`--github-poll-interval`, at least `10s`), or less often when GitHub's `X-Poll-Interval` asks for it. Lists are revalidated with ETags, so an unchanged repo costs only `304` answers; every 10 minutes (and at startup) it lists without them. Each change becomes the event the webhook would have delivered and goes through the same checks: a new or moved branch is a push (still checked against the branch head), a branch gone from the list is a delete, a new or changed PR head is an opened PR, a PR gone from the open list is a closed PR. Installations are listed each cycle too: a suspended, unsuspended or uninstalled installation is handled like its webhook, and repos of a suspended installation are not listed. Rate limit answers (429, or 403 with `Retry-After` or `X-RateLimit-Remaining: 0`) back off: doubling, at least as long as GitHub asks, at most 15 minutes. Any other error on one repo (such as a 403 for a repo the App lost access to) is logged and the other repos are still polled.

- Latency: a push shows up within one interval (30 s by default) plus the build, instead of seconds.
- The first listing of a newly linked repo only records it; like webhooks, which see only what happens after the link, the branches and PRs it finds build nothing until they move. Linking, unlinking or reassigning drops the recorded listing, so a relinked repo starts over the same way.
- A polled push to the production branch of a commit production already deployed is skipped, so a listing never undoes a rollback or `hanrel deploy --ref`.
- A pull request is torn down only once GitHub says it is closed, so a stale close (polled or replayed) never removes a reopened PR's preview.
- A change GitHub's API failed on (no answer, a 5xx, a rate limit) is found again by the next cycle; the listing is recorded only once its changes were handled, so a restart loses none.
- Fork PRs found by polling get the same approval gate. Without webhooks, the check run's "Approve and build" button never reaches hanrel: approve with `hanrel previews approve NAME PR` only.

In webhook mode hanrel also reconciles at startup and every 10 minutes, so a webhook missed while the box was down is caught up. A webhook event GitHub's API failed on is retried 5 times over about 15 minutes. Recorded webhook delivery ids are pruned once a day after 30 days.

## Fork pull requests

Anyone on GitHub can open a pull request from a fork, so hanrel never builds fork code on its own:

- A fork PR (opened, reopened or pushed to) gets a `hanrel / <project>` check run that ends `action_required`, titled `Approval needed`, with an "Approve and build" button, and the PR comment says it waits for approval. Nothing builds.
- Approve with the button (it approves the commit its check run is on) or with `hanrel previews approve NAME PR [--sha COMMIT]` (`POST /api/projects/{name}/previews/{pr}/approve`, body `{"sha": "<40 hex>"}`, needs `previews:approve`). The API always needs the exact commit: there is no "approve whatever the head is now", since the author could push between your review and your approval. Without `--sha` the CLI reads the PR (`GET /api/projects/{name}/previews/{pr}`, `previews:read`: head commit, fork repo and branch, author, title, state), shows it and asks `approve <sha>? [y/N]`, then sends that commit; with no terminal it refuses. A SHA that is not the current head, or a closed PR, is refused with 409.
- Who can approve: a token with `previews:approve` for the project, or on GitHub a collaborator whose repository permission (asked from GitHub's collaborator permission API at click time) is admin, maintain or write. Read and triage are refused, and the refusal is shown in the check run; who opened or pushed the PR, or their author association, never counts.
- Approval is per commit. A new push to the fork clears it, cancels a build of the old commit that has not started yet, and asks again. A click is tied to its PR by the check run's id, never by commit alone (two fork PRs can share a head); a click on any run other than the PR's current approval run, such as one on an older commit, is refused. The build fetches `refs/pull/<n>/head` from the base repo and fails if that is not the approved commit, so a push that lands between approval and fetch builds nothing.
- Every approval and refusal is in the audit log (`previews:approve`, `<project> pr=<n> sha=<sha> by=<github:login or token:id>`).
- A fork PR's preview is `<project>-git-pr-<n>`, never a branch host (a fork's `main` is not the project's `main`), and a renamed fork branch keeps the same preview.
- Fork builds run in a throwaway BuildKit builder of their own, removed after the build. The installation token is only used to fetch that one ref of the base repo.
- Fork previews get no env. `--fork-preview-env=true` gives them the preview env: only do that if you trust every commit you approve, because approved fork code can read and send out those values. With it on, a failed fork build's check run shows the error but no build log lines.

## Preview URLs

Previews live under the preview domain, one DNS label per host:

- Branch: `<project>-git-<branch>`, when the branch is already a lowercase label of `[a-z0-9-]` that fits. Any other branch becomes `<project>-git-<slug>-<h6>`: the slug is the branch lowercased with every run outside `[a-z0-9]` turned into one `-`, truncated to fit, and `h6` is the first 6 hex of the branch's SHA-256. Branches named `pr-<n>`, and branches that already end in 6 hex characters, always take the hashed form, so no branch can claim a pull request's or another branch's host.
- Pull request: `<project>-git-pr-<n>`.
- Deploy: `<project>-dpl-<10 base32 characters of the deploy ID's SHA-256>`.
- Another public service has the same hosts with `<project>-<service>` in place of `<project>`, such as `<project>-<service>-git-<branch>`.

A branch URL always serves the newest deploy of that branch. A per-push (deploy) URL serves exactly that deploy and never other code: once a newer push to the same branch is live, the older per-push URL answers `410 Gone` with `This deploy was replaced. The branch URL serves the latest one.` The images of a preview's last 3 deploys are kept. A host, once handed to a branch, pull request or deploy, is never given to anything else: a branch whose label collides with another (or with a project's own name) gets no preview.

Env has two environments. Production deploys get `production` (the default for `hanrel env set` and `PUT /api/projects/{name}/env/{key}`); previews get `preview` only (`hanrel env set NAME KEY --preview`, or `?environment=preview`), never a production value. Fork pull request previews get no env at all unless the project opts in with `hanrel project set NAME --fork-preview-env=true` (`PATCH /api/projects/{name}` `{"forkPreviewEnv": true}`, audited), which warns that code from forks will see the preview env vars. Each preview runs on its own network, `hanrel-<project>_pv_<id>`, and never gets private egress, even when the project has opted in.

Reserved project names: besides `api`, a name may not contain `-git-` or `-dpl-`, may not end in `-git` or `-dpl`, and may not have `--` as characters 3 and 4 (`xn--` and the other reserved LDH labels). Preview URLs need names of at most 48 characters. Projects created before these rules keep working; serve logs a warning for each at startup. There is no rename yet: recreate such a project under a new name before using previews.

## Preview certificates and the preview domain

Previews are served from DNS-01 wildcard certificates, `*.<base-domain>` and, with a separate preview domain, `*.<preview-domain>`, so a new branch or push never asks Let's Encrypt for a certificate of its own (its per domain rate limits would run out). Only Cloudflare DNS is supported.

1. In Cloudflare, create an API token with **Zone, DNS, Edit** on the zone of the base domain (and the preview domain's zone, if that is a different zone). Nothing else.
2. Point `*.<base-domain>` (and `*.<preview-domain>`) at the box with A/AAAA records.
3. Give hanrel the token, on stdin so it never lands in argv or shell history: `hanrel dns set cloudflare` (`PUT /api/settings/dns`, body `{"provider": "cloudflare", "token": "..."}`, `settings:admin`, box owner only, audited as `settings:dns` without the token). It is stored sealed and never shown again.
4. Restart `hanrel serve --tls`. The token is read at startup; changing it needs a restart.

With a DNS provider, every name a wildcard covers (production `<project>.<base-domain>`, every preview host, `api.<base-domain>`) is served by the wildcard once it is issued. Preview hosts are never issued a certificate of their own. Production hosts and `api.<base-domain>` fall back to their own on demand HTTP-01 certificate while no wildcard is available (the first issuance after `dns set`, which can take minutes, a wrong token, or a Cloudflare outage), so turning DNS on never takes production HTTPS or the remote API down; a host that fell back keeps renewing its own certificate. Hosts outside the wildcards (custom domains, later) get one on demand by HTTP-01, only when routed. The token must be 20 to 256 printable characters; a wrong one shows up as wildcard issuance errors in serve's log. Without a DNS provider, production hosts keep their on demand certificates, preview hosts get none (serve logs a warning at startup) and do not work over HTTPS.

`--preview-domain` puts previews on another domain. By default previews share the base domain, so preview code (any branch, or an approved fork) can set a cookie for `<base-domain>` that every production app receives, and could plant a session or CSRF cookie there. A separate preview domain stops that, as long as it is its own registrable domain (`example-preview.com`, not `preview.example.com` or a sibling under `example.com`, which can still set cookies for `example.com`; serve warns when one domain is inside the other). It must be a lowercase domain name and may not be `api.<base-domain>`. Previews never get a host or certificate on the base domain then, and production never gets one on the preview domain.

## Known limitations

- Repos must be `https://` URLs; URLs with userinfo are rejected and ssh is not supported. Private repos work only on GitHub, through a linked GitHub App installation.
- Only Cloudflare is supported as the DNS provider for wildcard certificates.
- On Linux, `DOCKER_HOST` must point at the rootless daemon's socket (for example `unix://$XDG_RUNTIME_DIR/docker.sock`).
- Build cache mounts in a repo `Dockerfile` are shared by the projects of one team (each team has its own builder): a Dockerfile can name any cache mount id, so one project can write into a cache another project of the same team reads. hanrel's own builds (Next.js, static, Railpack) are isolated per project by an unguessable key. Put projects that do not trust each other in different teams (see `docs/privileges.md`, Build cache isolation).
- The egress policy (public internet only for builds and containers) needs Linux with rootless Docker and the files in `install/egress/`; there serve refuses to start without it. On a rootful daemon (`--allow-rootful`, CI only) and on dev Macs it is not enforced and serve logs `INSECURE EGRESS`: do not run hanrel that way on a cloud VM whose metadata service grants real credentials.
