# hanrel Phase 5: data

Spec: `docs/superpowers/specs/2026-12-21-hanrel-design.md`. Builds on the service model in `2026-12-23-hanrel-phase4-services-blueprint.md`. `SECURITY-RULES.md` overrides this plan.

## The shape (phases 7 and 9 build on this)

A **database** is a managed Postgres or Redis server of one project. Its name is its host name on the project network, so services and databases of a project share one set of names. A service gets a database's credentials only through a **link**: "env key K of service S is property P of database D". Links are resolved when a deploy is made and sealed into the deploy's env snapshot, like every other env value.

`internal/deploy/databases.go` is the one place that says how to reach a database: `Conn` (host, port, user, password, database, `URL()`). Phase 7 reads the project's Redis from there.

### Tables

```sql
CREATE TABLE databases (
  id         TEXT PRIMARY KEY,           -- "db_..."
  project_id TEXT NOT NULL REFERENCES projects(id),
  name       TEXT NOT NULL,              -- DNS label, unique among the project's databases and services
  engine     TEXT NOT NULL CHECK (engine IN ('postgres', 'redis')),
  version    TEXT NOT NULL,              -- major version, fixed at creation
  config     TEXT NOT NULL DEFAULT '{}', -- DatabaseConfig as JSON
  password   BLOB NOT NULL,              -- sealed
  volume     TEXT NOT NULL,              -- the Docker volume holding the data now
  status     TEXT NOT NULL CHECK (status IN ('creating', 'available', 'restoring', 'failed', 'deleting')),
  error      TEXT NOT NULL DEFAULT '',
  managed_by TEXT NOT NULL DEFAULT '',   -- 'blueprint' makes it read only in the API
  created_at INTEGER NOT NULL,
  UNIQUE (project_id, name)
);
CREATE TABLE database_links (
  service_id  TEXT NOT NULL REFERENCES services(id),
  key         TEXT NOT NULL,             -- the env key
  database_id TEXT NOT NULL REFERENCES databases(id),
  property    TEXT NOT NULL,             -- url, host, port, user, password or database
  PRIMARY KEY (service_id, key)
);
-- PR 2 (databases also gains skip_final)
CREATE TABLE backups (
  id TEXT PRIMARY KEY, project_id, database_id, database_name, engine, version,
  kind   TEXT,                           -- scheduled, manual, final or restore (taken just before one)
  status TEXT,                           -- running, done or failed
  error TEXT, size INTEGER, sha256 TEXT, local INTEGER, remote TEXT, started_at, finished_at
);                                       -- no foreign key to databases: a final backup outlives its database
CREATE TABLE restores (                  -- one row per request, consumed once
  id TEXT PRIMARY KEY, project_id, database_id, backup_id,
  status TEXT,                           -- pending, running, switched, done or failed
  error TEXT, fresh INTEGER, tries INTEGER, old_volume TEXT, created_at, finished_at
);
CREATE TABLE backup_targets (project_id PRIMARY KEY, endpoint, region, bucket, prefix, access_key, secret BLOB /* sealed */);
-- PR 3
CREATE TABLE preview_servers (id, project_id, version, password BLOB /* sealed */, ready, UNIQUE (project_id, version));
CREATE TABLE preview_databases (id, preview_id, name, engine, version, server_id, password BLOB /* sealed */, network, copy_from, ready, replaced); -- one live row per preview and name
CREATE TABLE preview_seeds (preview_id, service_id);  -- where previewSeed has run
```

### Routes

| Route | Action |
|---|---|
| `GET /api/projects/{name}/databases`, `GET .../databases/{db}` | `databases:read` |
| `POST /api/projects/{name}/databases` (`name`, `engine`, `version`, `config`, `services`) | `databases:write` |
| `PATCH .../databases/{db}` (config fields; restarts the database) | `databases:write` |
| `DELETE .../databases/{db}?confirm=<name>` | `databases:delete` |
| `GET .../services/{service}/links` | `databases:read` |
| `PUT, DELETE .../services/{service}/links/{key}` (`database`, `property`) | `databases:write` |
| PR 2: `GET, POST .../databases/{db}/backups`, `GET .../backups` | `databases:read`, `databases:write` |
| PR 2: `POST .../databases/{db}/restore` (`backup`, `confirm`), `DELETE .../backups/{id}` | `databases:delete` |
| PR 2: `GET, PUT, DELETE .../backup-target` | `databases:read`, `backups:target` |

The API never returns a password or a URL. Every write rechecks, inside its transaction, that the token is still valid and still covers the project.

## Runtime

One container per database, named `hanrel-db-<id>`, on the project's network with the database's name as alias, nothing published. It runs as the image's own unprivileged user with **no capabilities**, a read-only rootfs, tmpfs for run files, `no-new-privileges`, the default seccomp profile and CPU, memory and PID limits. The named volume is mounted exactly where the image declares its `VOLUME`, with `NoCopy`, so Docker never makes an anonymous volume and never does the copy-up that fails in rootless mode. Images: `postgres` 16, 17, 18 and `redis` 7, 8 (alpine), pinned by digest.

hanrel administers Postgres with `psql` run in the container over its local socket. SQL and passwords go through stdin, never argv. The network superuser login is removed; the app's role owns its database and is not a superuser.

## PRs, in order

1. **Databases.** The first two tables, runtime, links, API, CLI, start after a restart.
2. **Backups.** Nightly and manual, retention, S3, restore, final backup on delete, new database from a backup.
3. **Previews.** A Postgres server per project for its previews with a database and role for each, a Redis per preview, sleep with the previews (phase 6), seed command, optional copy from a backup, teardown.
4. **Blueprint.** `databases:` and `fromDatabase:`, after the blueprint PR.

## Backups and restore

- Postgres: `pg_dump -Fc` of the app's database. Redis: an RDB snapshot. Streamed to `<data>/backups/<id>` (directory 0700, file 0600), synced, then renamed into place; size and SHA-256 recorded, checked before a restore.
- Scheduled once a day after 03:00 UTC. A missed night runs when hanrel is back. Retention is 7 scheduled backups by default; manual and final ones stay until deleted.
- S3: one request per object, signed with Signature V4. https only, redirects refused, and the address is checked at dial time against the same non-public ranges as git URLs, so DNS cannot be swapped between check and use.
- Restore, Postgres: into a new database beside the current one, in one transaction with exit on first error. Only then are the two renamed, also in one transaction. Until that commit the current data is untouched.
- Restore, Redis: into a new volume, loaded by a server that is not on any network. Only then does the database switch volumes. The old one is set aside until the next restore.
- A restore first takes a backup of what it replaces.
- A restore is a job row, claimed once. Starting a database never loads a backup. After a restart, what the server holds decides: a swap that is in place is finished, anything else is failed with the old data untouched; only a database still being filled from a backup is run again, after a backup of what it has.
- Errors carry the engine's error code only. Client output quotes rows.

## Decisions

| Decision | Why | Cost if wrong |
|---|---|---|
| No capability added back; containers start as the image's user | Both images support it, and hanrel's volumes start world writable | A future image that insists on root needs a documented exception |
| Links are explicit rows; creating a database links it to the primary service unless told otherwise | Env is per service (phase 4), and the common case still needs no config | Someone wants a project wide link; add it in the API, not the table |
| A plain env value wins over a link with the same key | Setting `DATABASE_URL` by hand is a deliberate override | A forgotten override hides the managed database; the README says so |
| New actions `databases:read`, `databases:write`, `databases:delete` | Deleting and overwriting data deserve their own grant | Tokens made before the upgrade need replacing to manage databases |
| Major version fixed at creation; move with a backup and a new database | A major upgrade in place can lose data | Upgrades take minutes of downtime by hand |
| Minor versions change only when hanrel's pins do; the container is recreated at the next start | Pinned digests; security fixes arrive with hanrel releases | A restart of each database per hanrel upgrade that moves a pin |
| `previewSeed` runs once per preview, not on every push | Most seed scripts insert rows and fail the second time | Migrations of later pushes need the app to run them at start |
| A file that disagrees with a value or link set through the API is refused | The blueprint's rule for env values | The user has to remove one of the two by hand |
| A database only a branch declares runs on the preview server, and production gets nothing of it | A push to a branch must not start a production server | Nothing before the merge says that the file would exceed the ten databases |
| A file never turns `previewCopy` on or lowers retention, only keeps what an owner set | Whoever can push would decide both | An owner sets them once through the API |
| Previews have a Postgres server of their own per project, never production's (Harshit's decision) | Preview code, forks included, must not share a server with production's data | Up to 768 MB per project with awake previews; see the design doc |
| One preview server per Postgres major version in use | A preview should run the version production runs | A project with two versions has two servers |
| The preview server is shared, so a preview only wakes it; hanrel puts it to sleep when no preview that uses it is awake | One preview falling asleep must not stop it under another | It runs up to 6 minutes longer than the last preview |
| `previewCopy` loads the newest backup and never dumps production | A dump holds a lock that blocks migrations and loads production once per push of a new branch | The copy is up to a day old, and a database without a backup cannot be copied yet |
| Turning `previewCopy` on needs an owner who confirmed it is them, or a token with `databases:delete` | It shows production's data to the code of every branch | Members ask an owner |
| Previews of one project share connections and memory; only the disk is capped, by measuring every 10 seconds (hanrel-1's decision) | A full disk stops production, the rest only that project's previews | One preview can take the project's others down; a very fast writer can pass the cap by what it writes in 10 seconds, so 5 GiB of the box stay free |
| A role that something in another preview's database still refers to stays, without a login, until that database goes | Removing it earlier means working as the superuser inside a database whose settings a preview controls | A harmless role name for a while |
| `previewCopy` runs without the server's lock, and never on a wake | It can take an hour; other previews and a visitor would wait | A preview whose server lost its volume needs a push to be filled again |
| A preview server whose volume is lost starts empty | It holds only what previews put there | Those previews are seeded again at their next push |
| A preview's Redis has 128 MB and evicts any key | It is a cache for one preview | An app that uses Redis as a store can lose data in a preview |
| A fork's preview has no Postgres unless forks get the preview env; it always gets a Redis | A Redis container of its own holds nothing of the project's | A fork PR of an app that needs Postgres fails until the project opts in |
| The volume that carries the mark is the database, whatever the row says; others are set aside, at most three plus one a restore replaced | `hanrel.db` can go back in time and point at any of them | Up to four unused volumes per database |
| Settings of a database are read from the catalog and stored sealed with the backup; dump text never reaches `psql` | `psql` runs shell commands found in its input, as a system user who may become the superuser | A backup file restored by hand brings no settings |
| `backups:target` is an action of its own, for owners | Whoever sets the bucket receives all data | Members ask an owner |
| Backups are not encrypted | They must restore with stock tools when the box and its master key are gone | Anyone who reads the bucket reads the data; the README says to use a private bucket |
| Signature V4 by hand | About 80 lines over `crypto/hmac`; the SDKs are dozens of modules | No multipart upload, so one object is at most 5 GiB; a larger backup stays local and says so |
| S3 on a private address is refused | `SECURITY-RULES.md`, SSRF | A company's internal MinIO cannot be a target until there is an owner level allowance |
| Redis evicts only keys with a TTL (`volatile-lru`), append only file on | A cache fills safely and nothing without a TTL is ever dropped | An app that wants another policy cannot set one yet |

## Still to do, and where

- **When this meets the auth PRs** (whoever merges second, expected to be this phase): `recheck` in `internal/store/databases.go` must accept a session user's membership; `freshSession()` guards `backups:target` (PUT, DELETE), `databases:delete` and the restore route; members get `databases:read` and `databases:write`, and never `databases:delete` or `backups:target`. Done in #22, #24 and #27.
- **Volumes set aside** (one per Redis restore, one per first start that was cut off): list them in the API with size and reason, and let an owner delete one, audited.
