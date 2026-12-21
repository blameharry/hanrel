# hanrel

A self-hosted Vercel plus Render style platform in one Go binary. Point it at a git repo with a Dockerfile, and it builds the image, runs it in a hardened container, and serves it at `<project>.<base-domain>` with on-demand TLS.

Security rules are non-negotiable: read [SECURITY-RULES.md](SECURITY-RULES.md). The privileges the daemon needs are listed in [docs/privileges.md](docs/privileges.md).

## What Phase 1 does

- Projects from **https** git repos with a `Dockerfile` at the root (ssh arrives with deploy keys in phase 3; framework detection in phase 2).
- Builds with `docker buildx`, with git URLs validated and pinned to public addresses.
- Runs every app container rootless, with all capabilities dropped, `no-new-privileges`, the default seccomp profile, and limits of 1 CPU, 1 GiB memory and 512 PIDs, published on loopback only.
- Zero downtime deploys: the new container must pass a health check before traffic moves; the old one is drained for 2 seconds, then stopped.
- Rollback to any of the newest 10 images, without rebuilding.
- Env values sealed with AES-256-GCM under a 0600 key file, never returned by the API, and redacted from build and runtime logs.
- Scoped, expiring API tokens (only SHA-256 hashes stored) and an append-only audit log.
- A host routing proxy on ports 80 and 443 with Let's Encrypt certificates obtained on demand, only for hosts with a live deploy.

## Running serve locally

Needs Go, git, and Docker with buildx. On Linux, Docker must run in rootless mode with a seccomp profile; `serve` refuses to start otherwise (`--allow-rootful` exists for CI only). On macOS it warns and continues, for development.

```sh
go build ./cmd/hanrel
./hanrel serve --data "$PWD/data" --base-domain localtest \
  --http 127.0.0.1:8080 --https 127.0.0.1:8443 --api 127.0.0.1:7070
```

- `--data` must be an absolute path. It is created with mode 0700 and holds the SQLite database, the master key, certificates and build logs.
- The API binds to loopback by default. A non loopback `--api` address requires `--tls` (the API then serves a certificate for `api.<base-domain>`).
- `--tls --email you@example.com` turns on ACME for the proxy on `--http` and `--https` (default `:80` and `:443`).
- When no valid token exists (the first start, or after every token expired or was revoked), `serve` prints a new admin token for the default team, with every action and a 90 day expiry. It is shown once and never written to disk.

Apps are then reachable through the proxy by Host header, for example `curl -H 'Host: myapp.localtest' http://127.0.0.1:8080/`.

## CLI

The client commands live in the same binary. They read `HANREL_URL` (default `http://127.0.0.1:7070`; plain http is only allowed to loopback) and `HANREL_TOKEN` (required).

```sh
export HANREL_TOKEN=<admin token>
hanrel project create myapp --repo https://github.com/you/myapp.git [--branch main] [--port 3000]
hanrel project list
printf '%s' "$DATABASE_URL" | hanrel env set myapp DATABASE_URL   # value on stdin, never in argv
hanrel deploy myapp [--ref v1.2.0] [--wait]
hanrel deploys myapp
hanrel logs DEPLOY_ID [--build] [-f]
hanrel rollback DEPLOY_ID
hanrel token create [--project myapp] --actions deploys:create,deploys:read [--ttl-days 30]
hanrel token revoke TOKEN_ID
hanrel audit
```

`env set` reads the value from stdin (one trailing newline is stripped; `KEY=-` means the same). `KEY=VALUE` still works but warns, since it exposes the value in the process list and shell history.

`deploy --wait` polls every 500 ms and exits 1 if the deploy fails. The app listens on the project's port, which is also passed in as `PORT`.

Deploys are immutable: each one keeps a sealed snapshot of the env at deploy time. Env changes apply to the next deploy only, and a rollback restores the old image together with its env.

## Tokens and scopes

Every API request carries `Authorization: Bearer <token>`. A token belongs to one team, optionally to one project, and holds a list of actions:

| Action | Allows |
|---|---|
| `projects:create` | create projects (team wide tokens only) |
| `projects:read` | list projects |
| `deploys:create` | deploy a project |
| `deploys:read` | list and read deploys |
| `deploys:rollback` | roll back to an earlier deploy |
| `env:write` | set env values (values are write only) |
| `logs:read` | stream build and runtime logs, redacted |
| `tokens:create` | create and revoke tokens |
| `audit:read` | read the team audit log (team wide tokens only) |

- A token can only grant actions it holds itself, and a project scoped token can only create tokens for its own project. Token lifetimes are 1 to 365 days (default 90), and never longer than the lifetime left on the token that creates them.
- Anything in another team, or outside a scoped token's project, answers 404. A missing action answers 403. A missing, unknown or expired token answers 401.
- A client (an IPv4 address, or an IPv6 /64) that sends 10 bad tokens within a minute gets 429 until its budget refills.
- Project creation, deploys, rollbacks, env writes (key only) and token creation and revocation are written to the audit log with the token ID and the client IP. If the audit write fails, the request fails.

## Tests

```sh
go test -race ./...                    # unit tests, no Docker
go test -tags integration ./...        # Docker tests, including the end-to-end test in test/e2e
```

The end-to-end test runs the API, deployer and proxy in process against the local Docker daemon, deploys `test/e2e/testdata/app`, redeploys under load with no failed requests, checks log redaction, rolls back, and removes every container, image and network it created.
