# hanrel Phase 4: services and blueprint

Spec: `docs/superpowers/specs/2026-12-21-hanrel-design.md`. `SECURITY-RULES.md` overrides this plan.

## The shape (phases 5, 6, 7 and 9 build on this)

A project is a repo, a branch and a team. A **service** is one thing the project runs. Deploys, env and hosts belong to a service. Every project has one **primary** service, whose host is the project name; it is created with the project (`web`, type `web`) and it is what the project level routes (`/deploys`, `/env/{key}`) act on, so existing clients keep working.

### Tables

```sql
CREATE TABLE services (
  id         TEXT PRIMARY KEY,                 -- "s_..."
  project_id TEXT NOT NULL REFERENCES projects(id),
  name       TEXT NOT NULL,                    -- DNS label, unique in the project; the name on the project network
  type       TEXT NOT NULL CHECK (type IN ('web','private','worker','cron','static')),
  host       TEXT NOT NULL DEFAULT '',         -- first label of the public host; '' is not public
  is_primary INTEGER NOT NULL DEFAULT 0,       -- exactly one per project
  config     TEXT NOT NULL DEFAULT '{}',       -- ServiceConfig as JSON
  managed_by TEXT NOT NULL DEFAULT '',         -- 'blueprint' makes it read only in the API
  created_at INTEGER NOT NULL,
  UNIQUE (project_id, name)
);                                             -- plus UNIQUE(host) WHERE host != '', UNIQUE(project_id) WHERE is_primary = 1

deploys: + service_id, + config (ServiceConfig snapshot: a deploy is immutable, so is how it runs)
env:     PRIMARY KEY (service_id, environment, key)   -- was (project_id, ...)
projects: - port (moved into the primary service's config)
```

`config` is JSON so that a new setting (sleep, disk, schedule) is a new field, not a migration. Anything queried on is a column.

### Service JSON

```json
{
  "id": "s_...", "projectId": "p_...", "name": "web", "type": "web",
  "host": "shop", "primary": true, "managedBy": "",
  "config": {
    "port": 3000, "healthPath": "", "command": [],
    "cpuMillis": 0, "memoryMB": 0, "pids": 0,
    "rootDir": "", "dockerfile": "", "drainSeconds": 0, "diskPath": ""
  },
  "createdAt": "..."
}
```

0 or empty means the default (port 3000, any answer under 500 on `/`, the image's own command, 1 CPU, 1024 MB, 512 PIDs). The last four arrive with PR 2; PRs 3 and 4 add `schedule`, `timeoutSeconds`, `publishPath` and `previews`. Deploy JSON gains `serviceId` and `config`. Project JSON keeps `port` (the primary service's).

### Routes

| Route | Action |
|---|---|
| `GET /api/projects/{name}/services` | `projects:read` |
| `POST /api/projects/{name}/services` | `projects:update` |
| `GET /api/projects/{name}/services/{service}` | `projects:read` |
| `PATCH /api/projects/{name}/services/{service}` (body: config fields; applies at the next deploy) | `projects:update` |
| `DELETE /api/projects/{name}/services/{service}` (not the primary) | `projects:update` |
| `POST /api/projects/{name}/services/{service}/deploys` | `deploys:create` |
| `GET /api/projects/{name}/services/{service}/deploys` | `deploys:read` |
| `PUT /api/projects/{name}/services/{service}/env/{key}?environment=` | `env:write` |

`{service}` is a name or ID. `POST /api/projects/{name}/deploys` and `PUT .../env/{key}` act on the primary; `GET /api/projects/{name}/deploys` lists every service's deploys. `GET /api/deploys/{id}`, its logs and rollback are unchanged.

### Hosts

The primary keeps `<project>.<base>`. Another public service gets `<project>-<service>.<base>` (one label, so the wildcard covers it). The label must pass the project name rules and be free: project names, service hosts and preview hosts are one namespace, first come first served. A preview host derives from the service's label exactly as it did from the project name, so `<project>-<service>-git-<branch>`.

### Migration

Runs once, in one transaction, when `projects.port` still exists: each project gets a primary `web` service with its port and host, its deploys get that service and a config snapshot, its env rows move to it (both environments), then `projects.port` is dropped. Hosts, containers, images and URLs do not change, and a running container is not restarted.

## PRs, in order (each stacked on the one before)

1. **Service model.** The shape above, `web` services only. Several web services per project; a push to the production branch deploys all of them. Limits, port, health path and command per service. Previews cover the primary only until PR 4.
2. **Service types.** `private` and `worker`, reachable by name on the project network; `rootDir` and `dockerfile` for monorepos; graceful drain (wait for in-flight requests, then SIGTERM with a configurable grace); persistent disks.
3. **Cron and static.** One-off containers on a schedule with run history and redacted logs; static sites.
4. **Full-stack previews.** Every service in a preview, on a network per preview, under one check run.
5. **Blueprint.** `hanrel.yaml` parsed strictly, applied by a release, managed services read only in the API, export, previews of a branch's own file.

## Decisions

| Decision | Why | Cost if wrong |
|---|---|---|
| Settings in one JSON column, snapshotted on each deploy | No migration per setting; a rollback restores how the deploy ran | Cannot index a setting; move it to a column if that is ever needed |
| Env is per service, no project shared env | Least privilege: a worker does not see the web service's secrets unless told to. Phase 5 references (`fromDatabase`) fill shared values | Users repeat a value across services; add a shared scope later without changing this table's meaning |
| Existing env moves to the primary service | Same containers see the same env | None known |
| Host `<project>-<service>`, first come first served | Readable; the wildcard needs one label | A project and a service of another project can want the same label; the second gets a 409 |
| No new token actions; services use `projects:read` and `projects:update` | Existing tokens keep working after an upgrade | Coarser grants; split later |
| One build per service per push | Simplest; BuildKit cache makes the repeat cheap | A second to fetch and a few for `--load` per extra service |
| Private service overlap: both containers carry the service name while they overlap | The alternative, reconnecting the new one under the name once healthy, silently kills the database pools it opened while booting | A client that never tries a second address can see one refused connection per deploy |
| A private service is probed from a helper container on its network | Its port is never published on the host, not even on loopback | About half a second per deploy |
| A service with a disk stops the old container before starting the new one | Two writers corrupt data | Seconds of downtime per deploy, stated in the docs; a failed deploy starts the old one again |
| Cron expressions parsed by hand (5 fields, UTC) | About 80 lines, no dependency | No `@daily` or seconds until asked for |
| One bridge network per preview | Services find each other by name, and two previews must not share the name `api` | One /24 per live preview, out of 512 in `daemon.json` |
| YAML by `go.yaml.in/yaml/v3`, the maintained fork, with known fields only | No YAML in the standard library | One dependency |

## Blueprint (PR 5)

`services.managed_by` is `blueprint` for a service the production branch's file declares. `services.left_commit` (JSON `leftBlueprint`) is the commit that stopped declaring it: that commit never redeploys it. Services only a branch's file declares are in `preview_services`, by preview, never in `services`; `Store.DeployService` finds the service of any deploy. The values the file sets live in `blueprint_env`, next to `env`, which a file changes in one case only: values the file stops setting for a service it drops, or marks `sync: false`, become the service's own. A key with a value in both is refused. `env.generated` marks a `generate: true` value nobody replaced, and `deploys.plain_env` the keys of a deploy that need no redaction. Read a service's env with `Store.Env`, or `OwnEnv` for what the API may list and delete. Whether a file may take over the primary service is `primaryFree`: custom domains (phase 8) must count there once they exist.

Routes: `POST /api/projects/{name}/releases` (`{"ref"}`, answers `{"deploys": [...], "left": [...]}`) and `GET /api/projects/{name}/blueprint`. `Deployer.PrepareRelease` and `PreparePreview` are the two places that read the file; phase 5 resolves `fromDatabase` where `Deployer.declared` seals the file's values.


```yaml
services:
  - name: web
    type: web
    port: 3000
    healthPath: /healthz
    env:
      - key: LOG_LEVEL
        value: info
      - key: STRIPE_KEY
        sync: false        # set through the API; the file never holds secrets
  - name: digest
    type: cron
    schedule: "0 6 * * *"
    command: [node, digest.js]
    previews: true
```

Env entries take `value` (with an optional `previewValue`), `sync: false` or `generate: true`.

Unknown keys are errors, so phase 5 adds `databases:` and `fromDatabase:` as new keys with no ambiguity about older files.

## Tests

Each PR: store migration test from the previous schema, authz tables extended for every route (other team 404, other project 404, missing action 403), deploy tests on the in-memory fakes, and one integration test for each thing only Docker can prove (name resolution, disk persistence, cron run). The full rootless suite runs in CI.
