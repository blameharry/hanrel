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
- Vercel style functions: files under `api/` in a repo that is not a Next.js app, served next to its static site (see [Functions](#functions)).
- Scale to zero: previews, and production services that ask for it, are paused after 5 minutes without requests, stopped after 30, and wake on the next request (see [Sleep](#sleep)).
- GitHub App integration: one App per box created from a manifest, repos linked to projects, private repos fetched with short lived installation tokens (see [Connect GitHub](#connect-github)).
- Push to deploy and previews: the production branch deploys on push, every other branch and pull request gets a preview with a branch URL and per push URLs, a check run and a PR comment (see [Previews](#previews)). Fork pull requests build only after a maintainer approves the exact commit.
- Custom domains with a DNS ownership check and automatic certificates (see [Custom domains](#custom-domains)).
- Webhooks, or polling for a box GitHub cannot reach, with a reconcile pass that catches up missed deliveries.
- Env values per environment (production and preview), sealed with AES-256-GCM under a 0600 key file, never returned by the API, and redacted from build and runtime logs.
- Scoped, expiring API tokens (only SHA-256 hashes stored) and an append-only audit log.
- A host routing proxy on ports 80 and 443. Production hosts get Let's Encrypt certificates on demand, only for hosts with a live deploy; previews are served from a DNS-01 wildcard certificate (Cloudflare), optionally on a separate preview domain.
- Alerts to Discord, Slack or any webhook when a deploy, an app, a database, a backup or a cron run fails, and once more when it is fine again (see [Alerts](#alerts)).
- Egress policy: builds and containers reach the public internet only (see [Private network egress](#private-network-egress)).

## Install

On a fresh Ubuntu 24.04 VM (x86_64 or arm64), with `*.apps.example.com` pointing at it:

```sh
curl -fsSL https://github.com/blameharry/hanrel/releases/latest/download/install.sh |
  sudo sh -s -- --domain apps.example.com --email you@example.com
```

> There is no published release yet, so this command has nothing to download until the first one.

It asks for a Cloudflare API token (Zone, DNS, Edit on the domain's zone; needed for preview certificates and in internal mode), finds out whether the internet can reach the box (see [Public and internal mode](#public-and-internal-mode)), sets up rootless Docker, crun, the egress policy and the `hanrel` systemd service, and ends with the dashboard's URL and an admin token, printed once: the dashboard asks for it on the first visit and creates the owner. An unattended install (output not a terminal, such as cloud-init) prints the command that creates the token instead, so that no log holds it. `install.sh --help` lists the options: a DNS token file, a separate preview domain, a fixed mode or version.

If the install is interrupted, run the same command again.

**Use a server with an encrypted disk** (LUKS, or your provider's volume encryption). hanrel encrypts the secrets it stores, but Docker keeps the environment of every existing container, env values and database passwords included, in plain text in its own files, and database backups are not encrypted either. Only the `hanrel` user and root can read them on a running server; disk encryption covers a stolen disk or a copy of it. Details: `docs/privileges.md`, Managed databases.

Nothing from a release runs before it is verified: cosign is pinned by sha256, `checksums.txt` must be signed by this repository's release workflow for that exact version, and the archive must match it. To check the script itself before running it:

```sh
v=v1.2.3; for f in install.sh checksums.txt checksums.txt.sigstore.json; do curl -fsSLO https://github.com/blameharry/hanrel/releases/download/$v/$f; done
cosign verify-blob --bundle checksums.txt.sigstore.json --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/blameharry/hanrel/.github/workflows/release.yml@refs/tags/$v checksums.txt
sha256sum -c --ignore-missing checksums.txt
```

Settings live in `/etc/hanrel/serve.env`, data in `/var/lib/hanrel`, logs in `journalctl -u hanrel`. For your own builds, `scripts/build-release.sh` makes the release files and `--from DIR --version V --trust-key KEY.pub` installs them. What the installer does as root is in [docs/privileges.md](docs/privileges.md).

## Update

```sh
sudo hanrel update                    # the latest release
sudo hanrel update --version v1.3.0   # or a particular newer one
```

The new release is verified like a first install, before hanrel is touched. Then hanrel stops, its database is copied, and the new version starts. It must report ready (runtime and egress checks passed, every live app answers or had a minute to, proxy and API answering) within 15 minutes and still be running 10 seconds later. If not, the old version and the database copy go back and the command fails. Going back needs no network and no disk space; an update that has too little free space for the copy is refused before anything changes.

- **An update that leaves no app answering goes back too.** When hanrel stops, it asks each production app with a public host that is awake for its health check. Under the new version it asks those that answered again, every 2 seconds for 24 seconds after production is back. An app is up if it answers steadily at the end of that; one whose container was restarted meanwhile has to answer for 24 seconds since. If none is up, hanrel goes on asking for up to a minute in all, so that a short hiccup of the only app reverts nothing, and then it is not ready. An app that lost its container or its route meanwhile, as for an error of Docker's, is repaired at once and gets its full time after that, three minutes in all at most. If only some do not, the update stands. Either way the command and the log name them. Apps that did not answer before are left out, so a server with one broken app can be updated. If hanrel did not get to ask, as in an update from v0.1.0-rc.1, or the server was rebooted in between, the apps that do not answer are named and the update stands.
- **Until the new version is ready it changes nothing**, since going back would lose it: the API and the dashboard show everything, but answer changes, signing in and webhooks with `503` and `Retry-After`; the dashboard waits and then goes on by itself. Cron runs, nightly backups, builds and the closing of old previews wait too. Apps are served and woken meanwhile. A push whose webhook was refused is found when hanrel lists the linked repos, right after; an approval clicked on GitHub is not, so click it again.
- Apps keep running, but nothing is served while hanrel restarts. If a release changes the Docker setup, Docker restarts too, and the apps with it.
- After a revert, the failed version's database stays as `/var/lib/hanrel/hanrel.db.failed-<version>.<time>`. After a good update, the copy from before it stays as `hanrel.db.before-<version>.<time>`. Old releases stay in `/usr/local/lib/hanrel/`. Remove them by hand when you need the space.
- hanrel does not downgrade, because an older version may not read a newer database.
- A power cut in the middle of the switch is not reverted: the new version starts at boot.
- A revert puts an older database back, so what [Putting an older hanrel.db back](#putting-an-older-hanreldb-back) says holds for the minutes the new version ran.

## Releasing

Pushing a tag such as `v1.2.3` on a commit of `main` runs `.github/workflows/release.yml`:

1. **build** builds the dashboard, then archives for Linux and macOS (amd64 and arm64) with it embedded, CycloneDX SBOMs for each and for the dashboard's npm packages, `install.sh` and `checksums.txt`. It does so twice and fails if the archives differ or the dashboard is missing.
2. **sign** signs `checksums.txt` with cosign, keyless. It is the only job that can sign as hanrel, and it runs none of the code it signs.
3. **try** installs those files with `install.sh` on clean amd64 and arm64 runners, with the trust a user gets, and deploys an app.
4. **publish** creates the GitHub release once all of that passed. A tag with a suffix (`v1.2.3-rc.1`) becomes a pre-release, which `latest` skips.

A tag publishes, so pushing one is the decision to release. If a run fails after **sign**, fix the cause and use a new version number, never the same tag again: the failed one is already signed and in Sigstore's public log. The same goes for a bad release: replace it with a new version. A repository ruleset on `refs/tags/v*` blocks moving and deleting release tags, for everyone. A manual run, or a pull request that changes the release files, does the same with a throwaway key and publishes nothing.

## Running serve locally

Needs Go, git, and Docker with buildx. On Linux, Docker must run in rootless mode with a seccomp profile; `serve` refuses to start otherwise (`--allow-rootful` exists for CI only). On macOS it warns and continues, for development.

```sh
(cd web && npm ci --ignore-scripts && npm run build)   # the dashboard, embedded by the next line; needs Node 24
go build ./cmd/hanrel
./hanrel serve --data "$PWD/data" --base-domain localtest \
  --http 127.0.0.1:8080 --https 127.0.0.1:8443 --api 127.0.0.1:7070
```

- `--data` must be an absolute path. It is created with mode 0700 and holds the SQLite database, the master key, certificates and build logs.
- Back up `master.key` together with `hanrel.db`: the database's env values are sealed under that key and cannot be recovered without it. `serve` creates a key only while the database holds no sealed values; if the key is missing later it refuses to start until you restore it.
- The API binds to loopback by default. A non loopback `--api` address requires `--tls` (the API then serves a certificate for `api.<base-domain>`: the `*.<base-domain>` wildcard when there is one, otherwise its own, obtained on demand). With `--tls` the API speaks only HTTPS, on a loopback address too, and the proxy also serves it on `https://api.<base-domain>` (port 443), for the CLI on other machines and for GitHub webhooks. Point the CLI there with `HANREL_URL=https://api.<base-domain>`; the default `http://127.0.0.1:7070` then fails.
- `--tls --email you@example.com` turns on ACME for the proxy on `--http` and `--https` (default `:80` and `:443`).
- `--internal` is for a box the internet cannot reach; see [Public and internal mode](#public-and-internal-mode).
- `--preview-domain D` serves previews under another domain; see [Preview certificates and the preview domain](#preview-certificates-and-the-preview-domain).
- An admin token holds every action, including ones later releases add. Tokens you create list their actions and never gain any; the API refuses to grant "every action". Bootstrap tokens from older releases are upgraded the first time this release opens the database.
- `serve` never prints a token (under systemd its output is kept by journald). Create the admin token yourself, once `serve` has started for the first time: `hanrel token bootstrap --data DIR`, run as the user `serve` runs as (`sudo -u hanrel hanrel token bootstrap --data /var/lib/hanrel`). It prints a token for the default team with every action and a 90 day expiry, once, stores only its hash, and is audited as `tokens:bootstrap`. While a valid token exists it refuses; if you lost yours, `--force` creates another. After every token expired or was revoked it works again, without a restart. After replacing the binary, restart `serve` before running it: the command migrates the database, and the old `serve` still running may not cope with the new schema.

Apps are then reachable through the proxy by Host header, for example `curl -H 'Host: myapp.localtest' http://127.0.0.1:8080/`.

## Dashboard

The API address also serves the dashboard: `https://api.<base-domain>`, or `http://localhost:7070` without TLS (use Chrome or Firefox there: Safari can refuse `Secure` cookies on plain http). The first visit asks for the admin token and creates the owner.

It covers projects, connecting GitHub and deploying a repo, the deploy timeline, live build and runtime logs, rollback, services (web, private, worker, cron and static, with limits and disks), databases with their links, backups (also those of deleted projects) and restores, cron runs with their logs and Run Now, sleep, functions, previews, variables, custom domains, team, tokens, audit log and account security. **Deploy** on a project is a full release, like `hanrel deploy NAME --all`: it applies `hanrel.yaml` if the repo has one. What that file declares is read only here. `Cmd K` or `Ctrl K` jumps anywhere. Everything it does is a call to the same API the CLI uses, so hanrel works the same with it closed.

The source is in `web/` (React, TypeScript, Vite). `npm run dev` there serves it on `http://localhost:5173` against a hanrel on port 7070; `npm test` runs its tests, against a fake API. The CI job `web` walks through the built one in Chromium against a real `hanrel serve` (`web/smoke.mjs`): owner setup, sign in, import, deploy, rollback, variables, a database. The build goes to `internal/web/dist`, which is not committed: a binary built without it works, but serves a note instead of the dashboard.

A GitHub App created before this release needs one change to return you to the dashboard after you install it: set its Setup URL to `https://api.<base-domain>/new`.

## Users and sign in

The first user is the box's owner. The dashboard creates it on the first visit, or do it here with a valid admin token, once:

```sh
printf %s "$PASSWORD" | hanrel owner create you@example.com --name "Your Name"
```

Browsers sign in with `POST /api/auth/login` on `https://api.<base-domain>` (or on loopback without TLS) and get a session cookie.

- **Passwords** are at least 12 characters, hashed with argon2id (64 MiB, 3 passes).
- **Sessions** live in a `__Host-` cookie that is `HttpOnly`, `Secure` and `SameSite=Strict`. Only a hash is stored. A session ends after 24 hours without use, or 14 days after login, and gets a new id at every login and re-auth. Changing the password ends every other session.
- **Cross-origin requests** that change anything are refused unless the browser says they come from the dashboard's own origin. Apps on `<project>.<base-domain>` are the same site, so `SameSite` alone would not stop them. Reads without a token are refused too when the browser says another site or a sibling app made them (`Sec-Fetch-Site`), so an app cannot find out which project names exist.
- **Re-auth**: revealing a secret, creating a token, changing the password, and anything about members, invites or teams needs the password again within the last 5 minutes. A login does not count.
- **TOTP**: an authenticator app can be added as a second step after a password or GitHub login. Each code works once. The secret is sealed with the master key and shown once, at setup. 10 codes per 15 minutes per user.
- **Passkeys** sign in on their own, with no password or code: they must verify the user (fingerprint, face or PIN). A passkey belongs to the host it was made on, and needs a host name: use `http://localhost:7070`, not `127.0.0.1`, without TLS.
- **GitHub**: a signed in user links their GitHub account in settings, then can sign in with it. GitHub login never creates a user and never matches by email. hanrel uses the box's GitHub App for it and keeps no GitHub user token. An App created before this release needs its callback URL added by hand: in the App's settings on GitHub, add `https://api.<base-domain>/auth/github` under Callback URL.
- **Limits**: 30 sign in attempts a minute per client (IPv4 address or IPv6 /64), 10 a minute per account, and 10 re-auths a minute per user.
- **Late requests**: a request is authorized after its whole body arrived (30 seconds at most), and the riskiest changes check their caller again as they are written, so nobody keeps rights by holding a request open.
- **Roles**: an `owner` can do everything in the team; a `member` everything but the audit log, box settings, deleting databases and giving previews production's data. A token made by a user never exceeds that user's current role and stops working when the user leaves the team.
- Someone in several teams names one per request in the `X-Hanrel-Team` header.

**Invites.** An owner invites an address with a role (`POST /api/invites`) and gets a one-time link, good for 7 days. hanrel sends no email: hand the link over yourself. A new user picks a name and password; someone who already has an account signs in first. Demoting or removing an owner cancels the invites they made. A team always keeps at least one owner.

**Locked out.** The box owner makes a one-time link, good for 24 hours, that sets a new password, ends every session of that user, and removes their TOTP, passkeys and GitHub link. The admin token can do it too, which is the owner's own way back in: Changing the password some other way cancels the link.

```sh
hanrel user reset you@example.com
```

**Secrets.** Env values belong to one service and are listed by key only. A signed in user can reveal one after a re-auth, and every reveal is in the audit log. No token can reveal a value, manage members or send invites, admin tokens included: a token that could invite an owner could give itself anything.

**What cannot be rotated yet.** hanrel has no way to replace these in place, so protect the box and its copies of `hanrel.db` and `master.key`:

- **The password of a managed database.** Way out: make a new database from a backup, which gets a password of its own, link it to the services, deploy them, and delete the old one. What was written after the backup is not in it.
- **The GitHub App's private key and webhook secret.** If the key leaked, revoke it in the App's settings on GitHub: that stops whoever has it, and hanrel's access to GitHub too, since hanrel cannot take a new key.
- **`master.key`.** It seals every stored secret. If it leaked together with `hanrel.db`, replace the secrets themselves where they come from.

Logins, failed logins, logouts, re-auths and password changes are in the audit log of every team the user is in, or of the default team for a user in none. Failed logins to addresses without an account are recorded there too, without the address. `GET /api/audit?before=ID` pages back through it.

## CLI

The client commands live in the same binary. They read `HANREL_URL` (default `http://127.0.0.1:7070`; plain http is only allowed to loopback) and `HANREL_TOKEN` (required).

```sh
export HANREL_TOKEN=<admin token>
hanrel project create myapp --repo https://github.com/you/myapp.git [--branch main] [--port 3000]
hanrel project list
hanrel project set myapp [--private-egress=true|false] [--fork-preview-env=true|false] [--branch release]
hanrel project delete myapp                    # asks for the name; owners only
printf '%s' "$DATABASE_URL" | hanrel env set myapp DATABASE_URL   # value on stdin, never in argv
printf '%s' "$STAGING_DB_URL" | hanrel env set myapp DATABASE_URL --preview   # the preview environment
hanrel env list myapp                          # keys only
hanrel env rm myapp DATABASE_URL [--preview]
hanrel env link myapp API_URL api               # the address of service api, in a preview the preview's own
hanrel deploy myapp [--ref v1.2.0] [--wait]
hanrel deploy myapp --dir . [--prod] [--wait]   # upload a local directory, to a preview of your own by default
hanrel deploys myapp
hanrel service create myapp api --port 4000 -- node api.js   # a second web service, at myapp-api.<base-domain>
hanrel logs DEPLOY_ID [--build] [-f]
hanrel rollback DEPLOY_ID
hanrel token create [--project myapp] --actions deploys:create,deploys:read [--ttl-days 30] [--name ci]
hanrel token list
hanrel token revoke TOKEN_ID
hanrel audit
printf '%s' "$DISCORD_WEBHOOK" | hanrel alerts add --name ops   # say there what breaks; owners only
hanrel previews list myapp
hanrel previews close myapp my-branch             # ends that preview and deletes its databases and disks; the next push makes it again, empty
hanrel previews approve myapp 42 [--sha COMMIT]   # build exactly that commit of fork PR 42; without --sha it shows the head and asks
printf '%s' "$CF_API_TOKEN" | hanrel dns set cloudflare   # box owner: wildcard certificates; restart serve to apply
```

`env set` reads the value from stdin (one trailing newline is stripped; `KEY=-` means the same). An empty value is refused unless `--allow-empty` is passed, so a closed stdin never silently blanks a secret. `KEY=VALUE` still works but warns, since it exposes the value in the process list and shell history.

**When a build fails,** its error has the line of the build's output that says best what went wrong (`sh: 1: vite: not found`), with known secret values redacted as in the log, and the command that shows the whole log: `hanrel logs DEPLOY_ID --build`. For a fork pull request built with the preview env the line is left out, because the check run that shows the error is public.

**When a deploy does not come up,** its error says why: the app exited, with which code and after how long; the command does not exist; or it runs and nothing answers on its port, and then which port it does listen on. The last 100 lines it printed (16 KB at most, with known secret values redacted) are kept as the deploy's runtime log: `hanrel logs DEPLOY_ID`, or Runtime on its page in the dashboard. A preview's check run on GitHub shows the error and a link, never what the app printed.

`deploy --wait` polls every 500 ms and exits 1 if the deploy fails. The app listens on its service's port, which is also passed in as `PORT`. hanrel also tells each service its own address, see [Service addresses](#service-addresses).

**Deploy a local directory.** `hanrel deploy myapp --dir .` uploads the directory and deploys it as a preview, with no commit and no push; `--prod` deploys it to production.

- It sends what git would track there (`.gitignore` counts, also in a directory that is no repo), without what the `.dockerignore` at its root leaves out. `.git`, `node_modules`, `.env`, `.env.*` and `.envrc` never go, even if they are tracked: set those values with `hanrel env set`. The command says what it left out. Other files with secrets, such as an `.npmrc` or a key, go like in a push unless git ignores them. It needs git installed.
- The preview is yours: each user has one per project, which the next upload replaces. It runs every service of the directory with the preview env, like a branch's, and counts towards the same limits. With no upload for 7 days it closes, database included, and `hanrel previews close NAME PREVIEW` closes it now; the next upload makes a new one. `--prod` deploys one service (`--service`, else the primary one) and does not apply `hanrel.yaml`.
- Deploy lists show `from a local directory by you@example.com` in place of a commit, and rollback works as for any deploy.
- At most 200 MB compressed, 1 GB unpacked and 50,000 files and directories, in 15 minutes and at least 256 KB every 30 seconds. While the server is low on [disk space](#disk-space) an upload is refused before it is sent, and one that is coming in is cut off like a build. A team has at most 2 uploads going, the box 4. Links that lead out of the directory, and anything but files, directories and symlinks, are refused. hanrel deletes the directory once it is built.
- **It needs its own right, `deploys:upload`.** A token with only `deploys:create` runs what is in the repo and cannot read a service's variables. An upload runs any code with them, so whoever may upload can read them. Members have the right. No token made before this release gained it; make one with `hanrel token create --project myapp --actions deploys:upload,deploys:read --name laptop` (`deploys:read` is for `--wait`).
- API: `POST /api/projects/{name}/uploads[?environment=production[&service=S]]` with a tar.gz as the body, answered with `deploys` and the preview's `host`, and audited as `deploys:upload`.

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

**The health check asks as a visitor does**, so an app may refuse hosts it does not know (Django's `ALLOWED_HOSTS`, Rails' `config.hosts`): the `Host` is the service's own public host, in a preview the preview's branch host, and for a private service `<service>:<port>`. **An app that lists its hosts has to accept its hanrel host as well as its [custom domains](#custom-domains)**. With a `healthPath`, one that refuses it fails the deploy, and the error names the host to add. Without one, any answer under 500 passes, a refusal too. For a public host `X-Forwarded-Proto` says `https` as for visitors (`http` if hanrel runs without TLS), so an app that forces https answers with its real page. A redirect counts as an answer and is not followed.

**Changing `--base-domain` or turning on `--tls` changes what the check asks for.** Let the apps accept the new host first and deploy them: one that refuses it is not served for up to 60 seconds at each restart of hanrel. An app that takes its host from `HANREL_SERVICE_URL` gets the new one with its first deploy after the change, and refuses visitors until then. **A live web or static service that does not pass its health check after a restart** is served all the same, and says why where restarts are shown: `unhealthy` (`at`, `reason`) in `hanrel deploys NAME` and the API, a line in `hanrel logs DEPLOY_ID`, and its page and its service's in the dashboard. If hanrel's host for it changed since it was deployed, that is said first. hanrel asks again after 1 minute and then every 2.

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
| `--root-dir`, `rootDir` | the directory of the repo to build; nothing outside it is in the build, unless it is a package of a [workspace](#zero-config-builds) | the repo root |
| `--dockerfile`, `dockerfile` | a Dockerfile, as a path inside `rootDir` | detected |
| `--drain-seconds`, `drainSeconds` | how long a replaced container may finish its open requests (WebSockets included), and then again after SIGTERM (1 to 300). With a [disk](#disks) only the time after SIGTERM. A container keeps the time it was started with, so a new value counts from the second deploy on | 30 s, then 10 s; with a disk 10 s |
| `--sleep auto\|on\|off`, `sleep` (`""`, `"on"`, `"off"`) | when a web, static or private service [sleeps](#sleep): in previews only, in production too, or never | previews only |
| `--next-cache-redis`, `nextCacheRedis` | Next.js only: the managed Redis for its [cache](#nextjs-caching-and-deploys). A full Redis evicts the app's own keys with a TTL too, such as sessions: use one that holds nothing else | none, the cache is on disk |
| `--disk-path`, `diskPath` | mounts the service's persistent disk there | no disk |
| `--schedule`, `schedule` | cron only, required: minute, hour, day of month, month, day of week, in **UTC** | |
| `--timeout-seconds`, `timeoutSeconds` | cron only: ends a run (1 to 86400) | 3600 |
| `--previews`, `previews` | cron only: run it in previews too | false |
| `--publish-path`, `publishPath` | static only: the directory to serve, as a path inside `rootDir` | `out`, `dist` or `build` after a build, else `rootDir` if it is a plain site |

**Cron jobs.** Each run is a fresh container of the live deploy, with its env, settings and disk, on the project network. A schedule field is `*`, `n`, `a-b` or a list of these, each with an optional `/step`; names and `@daily` are not supported. A run still going when the next is due makes hanrel skip that one, and minutes missed while hanrel is down are not made up. At most 5 production runs go at a time on the box, and apart from them 2 of previews; the others wait, listed as running, and their timeout starts when they do. A run is not retried, and restarting hanrel ends it. `hanrel run NAME SERVICE` starts one now, `hanrel runs NAME SERVICE` lists them with exit codes, and `hanrel logs RUN_ID [-f]` shows the output, redacted. The newest 100 production runs of a service are kept, and apart from them the newest 100 of its previews (`hanrel runs NAME SERVICE --preview`, `?environment=preview`; it finds a service that only a branch's `hanrel.yaml` has too, and so does `hanrel deploys NAME --service SERVICE`), with up to 10 MiB of output each. API: `POST` (`deploys:create`) and `GET` (`deploys:read`) `/api/projects/{name}/services/{service}/runs`, `GET /api/runs/{id}` and `GET /api/runs/{id}/logs?follow=1` (`logs:read`).

**Static sites.** hanrel runs the `build` script of `package.json` if there is one, then serves the result as described in [Zero config builds](#zero-config-builds). Without one, set `publishPath`: hanrel serves `rootDir` itself only if it has an `index.html` and no `package.json`, `Dockerfile` or other language's files, and otherwise fails the deploy, so source code is never published by accident. Custom headers and redirects are not supported yet.

### Sleep

A service that sleeps is **paused** once none of its hosts has had a request for 5 minutes: it uses no CPU and keeps its memory. After 30 minutes it is **stopped**, which frees the memory. The next request wakes it and is held until it is up. Previews sleep unless a service says `--sleep off`; production sleeps only with `--sleep on`. Workers and cron jobs never sleep.

- An open request keeps a service awake for as long as it lasts, WebSockets and streams included.
- The services of one preview (or of one project's production) that sleep do so together, and wake together. Private services sleep with them only if *everything* there can sleep: a worker, a cron job or a service with `--sleep off` may call them at any time, so any of those keeps them awake.
- **Only requests through the public host wake a service.** A worker that calls a sleeping web service at `http://web:3000` gets no answer. Set `--sleep off` on that web service, or move what the worker needs to a private one.
- Background work in a web service (timers, queues, in-memory schedules) stops while it is paused. Put it in a worker or a cron job.
- What a paused service holds in memory survives; what a stopped one holds does not. Its log, filesystem and disk do (a preview's log and filesystem not when [disk space](#disk-space) is low). Stopping sends SIGTERM and waits 5 seconds, whatever `drainSeconds` says.
- A request waits at most 30 seconds (then `504`, while the wake goes on). If the service does not start, requests get `503` and hanrel tries again after 10 seconds. At most 100 requests wait for one wake, and 1000 on the box for production and 1000 for previews; more get `503` at once.
- At most 8 stopped containers of production start at a time, and separately at most 8 of previews. One project gets at most 4 of either. So no preview, and no single project, can keep your production from waking. **Limit:** two projects together can: 4 hanging production services in each hold all 8, for up to a minute.
- Nothing starts while less than a tenth of the box's memory is free. A preview first stops paused previews, the longest idle first, then answers `503`. **Production comes first:** to wake a production service hanrel stops previews, forks' included: paused ones, then awake ones, the least recently used first and those with an open request last, which cuts it. Only when no preview is left to stop, and no other production service is paused, does production get a `503`.
- A preview stopped that way wakes on its next request. Its workers and `--sleep off` services stop too, and come back by themselves once a fifth of the memory is free. **Limit:** a preview that is being deployed, a build and a cron run are never stopped for memory. If they alone hold it, a production wake can still get a `503`.
- A preview's wake is given up 5 seconds after the last client waiting for it has left, unless one was told by a `504` that it goes on. Production always finishes its wakes.
- A preview's own Redis sleeps with the preview under the same rule as a private service, and is up before any service of the preview is. It is not persistent: paused it keeps its data, stopped after 30 minutes it **starts empty**. The Postgres the project's previews share sleeps when none of them is awake, and keeps its data. Production databases never sleep.
- The API and the dashboard say so: a deploy in `GET /api/overview`, `GET /api/deploys/{id}` and the deploy list, and a preview in the preview list, has `sleep`: `asleep`, `waking`, `failed` (the last request could not wake it) or `parked` (stopped to free memory for production, in a preview with a worker or a service that never sleeps), and nothing while awake. `served` marks a replaced preview deploy that its own URL still serves.
- After hanrel or the box restarts, services that slept, or did not come back by themselves, wait for their next request.

**What should run is kept running.** Docker restarts an app or database that crashes. When a live app ends by itself, because it crashed or used all of its memory, its deploy says how often that has happened, when it last did and why: `restarts` (`count`, `outOfMemory` for how many of them were for memory, `killed` for how many more were killed without Docker saying why, `at`, `reason`) in `hanrel deploys NAME` and the API, a line in `hanrel logs DEPLOY_ID`, and its page and its service's in the dashboard. Docker now and then does not report that a kill was for memory; the reason then says `killed`, `probably` for memory. The next deploy starts at none. What ended while hanrel itself was not running is not counted, nor is a process the app started and went on without. If a container was removed, or stopped for good, behind hanrel, hanrel notices within a minute and starts it again: live services that are not asleep, databases, and what awake previews use. From then until it is up its host answers `503`. So it does while hanrel itself restarts or updates: a host gets `404` only once hanrel has read which ones there are. Then each app comes back for itself: one that does not answer is served as it is after a minute, and keeps neither the API and the dashboard nor any other app waiting. After a reboot, 8 apps start at a time, each for 10 seconds at most unless memory is short, production before previews. An app that runs but that hanrel could not serve again after a restart, for one error of Docker's, is served within a minute too if it passes its health check, and otherwise asked again after 1 minute and then every 2. Production comes first, one service at a time in each project. One that does not come up is tried again after 1, 2, 4 minutes and so on, up to an hour. The rules for memory, disk space and the firewall check hold here too; a start they refuse does not count as a try, so it goes ahead within a minute once they allow it. What hanrel stopped itself stays stopped. Each repair is in the log. After one that fails, `hanrel logs DEPLOY_ID` shows why, with the app's last output, as for a failed deploy. If the image is gone, the deploy becomes `failed` and says `its image is not on this server, deploy again`. To stop an app on purpose, delete its service instead of stopping its container.

**Deploys that overlap.** The new container starts, becomes healthy and takes over before the old one stops. For a private service both answer to the same name for that moment: a connection to the one that is not listening is refused at once and clients try the next address, but a client that never retries another address can see one failed connection. Two copies of a worker run side by side until the old one exits.

<a id="disks"></a>**Disks.** A disk is a Docker volume that belongs to one service and starts empty. Two containers must never write it at once, so a service with a disk is **down for a few seconds on each deploy and rollback**: the old container stops, then the new one starts, and its host answers 503 meanwhile.

- **If the new version does not become healthy, the old one is started again.** One that does not build takes nothing down, and one that exits at the start costs about a second. **One that runs but never answers costs up to about a minute**: hanrel waits 60 seconds for it, because an app that is slow to start looks the same until it answers. Deploy it as a [preview](#previews-1) first to find that out while production runs: the preview has an empty disk of its own.
- **Open requests are not waited for before the stop.** The old container gets SIGTERM at once and then `drainSeconds`, 10 seconds if it is not set, to finish them; what is still open then, such as a long upload, is cut. The service is down for as long as that takes, for everyone, which is why the default is short. If uploads take longer, raise `drainSeconds`. An app that ends as soon as its last request is done keeps the outage as short as it can be; one that ignores SIGTERM is down for all of it, every time.

Rolling back never rolls back the disk. Clearing `diskPath` keeps the data; `service delete` is refused until you pass `--delete-disk` (`?deleteDisk=true`), which deletes it for good. A preview gets its own empty disk, deleted when the preview closes. Disks have no size limit and are not backed up yet.

**`VOLUME` in an image.** Each path an image declares as a `VOLUME` gets an empty volume that any user can write and that is deleted with the container. Files the image has at that path are not copied in. To keep the data, set `diskPath` to exactly that path; a disk path above it is refused.

- Another web service is served at `<project>-<service>.<base-domain>`. Project names and service hosts are one namespace: a host that is already taken is refused with 409. The combined label is at most 48 characters and follows the project name rules.
- Env belongs to one service. A service never sees another's, but it can be given another's [address](#service-addresses).
- A push to the production branch deploys every service of the project (see [Blueprint](#blueprint)), and a push to any other branch builds a preview of all of them (see [Previews](#previews)).
- `service set` changes only what it names, and applies at the next deploy. `service delete` stops the service and removes its route, env and images; its deploys stay listed. The name and host stay taken until its last deploy has ended. The primary service cannot be deleted.
- API: `GET` and `POST /api/projects/{name}/services`, `GET`, `PATCH` and `DELETE /api/projects/{name}/services/{service}`, and under the latter `deploys` (`GET`, `POST`) and `env/{key}` (`PUT`), with the same actions as the project's own routes. The body of `POST` is `{"name", "type", "config"}`, and of `PATCH` the settings to change. Changes are audited as `services:create`, `services:update` and `services:delete`.
- Upgrading: each existing project becomes one primary service with the same port, host, env and deploys the first time the new version starts. Running containers are not restarted. The database cannot be opened by an older hanrel afterwards, so back it up first.

## Blueprint

A `hanrel.yaml` at the root of the repo declares the project's services. A push to the production branch applies it and deploys everything in it; so does `hanrel deploy NAME --all [--ref R]` (`POST /api/projects/{name}/releases`, needs `deploys:create` and `projects:update`). Importing a repo in the dashboard applies it too. The dashboard marks the variables it sets as read only.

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
      - key: SITE_URL
        fromService: {name: web}     # its public URL; see Service addresses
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
- **The project's own host** (`<project>.<base-domain>`) is the primary service's, called `web`, so name your main service `web`. Under another name it gets that host only if the primary was never used (never deployed, no variables, disk or custom domain set) or is in the file already, and only if it is the file's one new `web` or `static` service. Otherwise it is a service of its own, at `<project>-<service>.<base-domain>`.
- **Removing a service from the file does not touch it.** It is not deployed or deleted by that commit: it runs on as it is, becomes editable, and keeps the file's last values as its own variables. The release lists it under `left`, and the service says which commit dropped it in `leftBlueprint`. Later pushes deploy it like any service made through the API; `hanrel service delete` removes it.
- A file cannot give a service more than the box has room for: every CPU, three quarters of the memory, 8192 processes. A service that already has more, set through the API, keeps it.
- A file that is wrong, or that cannot be read, changes nothing. It shows up as a failed deploy of the primary service, or as a failed check run on a branch.
- **Previews** run the file of their own commit, and a branch's file reaches nothing but that branch's preview. Services it adds or gives another type exist only there and never get in production's way; they start without variables set through the API. Each preview gets its own generated values, the same on every push. CPU, memory, processes, cron timeouts and `drainSeconds` are lowered to what the same service has in production, or to the defaults if it has none, and the build log says so. A preview has at most five services more than the project, or ten. A fork pull request's `hanrel.yaml` is not read: forks run the project's own services and settings.
- Services start side by side, in no set order. Make a service that needs another retry.

## Service addresses

Services of a project find each other without anything set by hand, in production and in every preview. The usual case is a static site that needs its API's URL when it is built, and an API that needs the site's for CORS:

```yaml
services:
  - name: web
    type: static
    env:
      - {key: VITE_API_URL, fromService: {name: api}}
  - name: api
    type: web
    env:
      - {key: WEB_ORIGIN, fromService: {name: web}}
      - {key: STORE_ADDR, fromService: {name: store, property: hostport}}
  - {name: store, type: private, port: 4000}
```

| `property` | web and static | private |
|---|---|---|
| `url` (the default) | `https://myapp-api.example.com` | an error: it has no public URL |
| `host` | `myapp-api.example.com` | `store`, its name on the project network |
| `port`, `hostport` | an error | `4000`, `store:4000` |

All these values are fixed when a service is deployed. **After a change of `--base-domain`, deploy every service that uses `fromService` or `HANREL_SERVICE_URL` again**; until then it has the old addresses.

Every service also gets these about itself:

| Variable | Value |
|---|---|
| `HANREL_ENV` | `production` or `preview` |
| `HANREL_SERVICE_URL` | its own public URL; web and static services only |

- They are there at build time and at run time. Railpack builds get no variables at all, so there they are for the running app only.
- **In a preview** the address is the branch's (or pull request's) host, which stays the same on every push, never the host of one deploy. A preview of a local directory has a lasting host too.
- **In production** it is `<project>[-<service>].<base-domain>`. If the project has a verified [custom domain](#custom-domains) whose DNS points at this box, that is the primary service's address instead, because it is the origin browsers send: an API that lets in only the hanrel host would refuse the site's visitors. With several, it is the shortest, then the first by name. For another one, set the variable by hand for production. hanrel asks DNS where the domains point when a production deploy or release starts, once for all its services. If DNS does not answer, it goes by the last answer it got. A domain behind a proxy such as Cloudflare's always counts as elsewhere, because it points at the proxy: set the variable by hand there.
- **After you switch a domain's DNS to this box, or remove a domain, redeploy the services that refer to the primary one**, and the primary itself. Verifying it alone changes nothing yet. A deploy keeps the values it was made with, and a built static site has them in its files. So a rollback brings back the addresses of that deploy, a custom domain you have removed since included: deploy again instead.
- **A preview never gets production's address by itself.** If it does not run the other service, or runs it as a type without that address, the preview is not deployed and its error names the service and the variable. To use production's on purpose, set a value for previews: `hanrel env set --preview`.
- A variable of the same name set by hand wins, in production and previews separately. As with `fromDatabase`, a file refuses a key that has a production value set through the API: mark it `sync: false`, and previews still get the address if you link it with `hanrel env link`.
- Two services may refer to each other, and a service to itself. An address is known before anything is deployed. Whether something answers there yet is another matter: services start in no set order.
- A reference stays inside its project, and in a file inside the file. A service that others refer to cannot be deleted (409) until those references are gone. That does not hold up deleting the project.
- The values are not secrets and are not redacted from logs. Fork previews get them too: they are the addresses of that preview.
- Without a `hanrel.yaml`: `hanrel env link NAME KEY OTHER [--service S] [--property P]`, `env links` and `env unlink`, or `GET /api/projects/{name}/services/{service}/service-links` (`env:read`), `PUT` with `{"service", "property"}` and `DELETE` on `.../service-links/{key}` (`env:write`, audited as `env:link` and `env:unlink`). They count from the next deploy.

## Deleting a project, changing its branch, deleting a team

**Deleting a project** (`hanrel project delete`, `DELETE /api/projects/{name}?confirm=<name>`; `projects:delete`, owners only) answers 202 and goes on in the background:

1. It takes a final backup of every database, while everything still runs. If one fails, or hanrel restarts meanwhile, the deletion ends there: nothing was deleted, the project works as before, and `deleteError` says why. `--skip-final-backup` (`&skipFinalBackup=true`) does without. What is written after a database's backup is lost.
2. Then it removes the services, previews, disks, databases, images, network, logs, domains, certificates, variables, tokens made for the project, history and GitHub link. There is no way back from here. If something stops it, `deleting` stays true with a `deleteError`; delete the project again, or restart hanrel, and it goes on where it was.

- While `deleting` is true, a request that changes the project answers 409, and pushes are ignored.
- The name, hosts, domains and repo are free once the project is gone, not before.
- **All backups of its databases stay**, on this server and in the bucket, until an owner deletes them ([Backups of a deleted project](#backups-of-a-deleted-project)). The audit log stays too.
- hanrel does not touch the repo, except for its own comment on open pull requests.
- The team's production build cache is shared, so layers of the project age out of it. It is removed with the team's last project.

**Changing the production branch** (`hanrel project set myapp --branch release`, `PATCH` with `{"branch": "release"}`; `projects:branch`, owners only) deploys nothing by itself: the next push to that branch does, or `hanrel deploy myapp`, and `hanrel.yaml` is read from there from then on. A preview of that branch is closed. The old branch gets a preview at its next push, like any other. For a linked repo the branch must exist.

**Deleting a team** (`DELETE /api/teams/{id}?confirm=<name>`) needs an owner who is signed in, not a token, so the CLI cannot do it. It is refused while the team has a project or backups of a deleted one, and always for the default team. Members keep their accounts; invites, tokens and the assignment of GitHub installations go.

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
- A database whose volume is gone becomes `failed`; restore a backup into it. hanrel never starts an empty one in its place, and never removes the volume a database is in except when you delete the database. A volume that holds a database carries a mark, so the right one is found even if `hanrel.db` is older than it. If the very first start was cut off, it begins again in a new volume and `error` names the old one; after three such volumes it stops trying.
- `hanrel db volumes myapp main` lists the volumes a database has set aside, with size and reason: `replaced` (a Redis restore put another in its place; the next one removes it), `unfinished` (a first start that did not finish) or `data` (it holds data and is not the one in use). They go with the database. An owner can delete one before that with `hanrel db delete-volume myapp main <volume>` (`databases:delete`, audited). The one in use, and the last one known to hold the data, are refused. If several hold data and hanrel cannot tell which is current, deleting the wrong ones is how you decide.
- A failed statement is not written to the Postgres log, and neither are its parameters or an error's details: they hold your data. The error's one line is, in production.
- A project has at most 10 databases. When hanrel starts, databases and apps come back side by side, so an app may have to retry its first connection.
- API: `GET` and `POST /api/projects/{name}/databases`, `GET`, `PATCH` and `DELETE /api/projects/{name}/databases/{db}` (`DELETE` needs `?confirm=<name>`), `GET .../{db}/volumes` and `DELETE .../{db}/volumes/{volume}`, `GET /api/projects/{name}/services/{service}/links`, and `PUT` (`{"database", "property"}`) and `DELETE` on `links/{key}`. Create, change and delete answer 202 and finish in the background. Audited as `databases:create`, `databases:update`, `databases:delete`, `databases:link`, `databases:unlink` and `databases:delete-volume`.

### In hanrel.yaml

- A database made through the API is taken over by the file that names it, with its data, password and settings: a setting the file does not name stays as it is. Its engine and version cannot change there. A link the file repeats is the API's again when its line goes, and changing the line changes the link.
- A file can raise how many backups are kept (`backups`), never lower it for a database that exists: that deletes the oldest. The push is refused until an owner lowers it with `hanrel db set myapp main --backups N`, which needs `databases:delete` and works for a database the file declares too.
- Taking a database out of the file **never deletes it**: it keeps running and becomes editable.
- A file cannot take a key from a database if that key already has a production value or another link set through the API: the push is refused and says so.
- A branch that adds a database gets it in its preview only, like any other preview database; production gets it when the file is merged.
- `previewCopy: true` in a file is refused until an owner has turned it on through the API (`hanrel db set --preview-copy=true`): whoever can push must not decide that previews see production's data.

### Previews

- A preview never touches a database server of production's. The previews of a project share **one small Postgres of their own** (one per Postgres version in use): 1 CPU, 768 MB, its own volume and passwords. Each preview has a database and a role there that can connect to nothing else, under the same env vars its services have in production. It exists from the preview's first deploy until the preview closes; stopping a preview keeps it.
- That server starts when the first preview needs it, is paused 5 minutes after the last awake preview used it, stopped after 30, and removed with the last preview. When production needs the memory it stops as soon as none of its previews is awake. A request that wakes a preview wakes it first.
- **Its disk is capped**: 10 GiB (`hanrel serve --preview-postgres-gb N`), checked every 10 seconds, every project's by itself. Over that, when the size cannot be measured (a preview with very many tables that also keeps the server busy), or when the box has under 5 GiB of disk left, hanrel stops that server, never production's. Deploys and wakes of the project's previews then fail with the reason, which `hanrel db preview-servers myapp` shows too. Close a preview that holds much data, or raise the cap. The server comes back at the next push or wake, or by itself for a preview that is awake: 5 minutes later at the earliest, once it fits its cap, the box has 6 GiB of disk left and memory is not short. Each comeback that fails doubles that wait, up to 4 hours, and one server a minute comes back at most.
- **One preview can take the project's other previews down**, not only slow them: they share the server's 210 connections, CPU and memory. It reaches neither their data, nor production, nor other projects.
- A preview database starts empty. `hanrel service set myapp web --preview-seed -- npm run db:seed` (`previewSeed`) runs a command once in each new preview, in the service's image and with its env, before the service first starts: use it for migrations and sample data. Its output is in the build log. If it fails, the deploy fails, and the next push starts over with a new database. Migrations a later push adds are for the app to run when it starts.
- `hanrel db set myapp main --preview-copy=true` fills new previews from the newest backup instead, without touching production. Preview code then sees **production's data**, so it is off by default and only an owner can turn it on (`databases:delete` for a token). It needs a backup to exist. Turning it off holds from the next fill on, also for a preview that starts over; copies that are there stay until their previews close.
- A preview's **Redis is a container of its own**: 128 MB, nothing on disk, any key may be evicted when it is full. `REDIS_PREFIX` is set beside it, for apps written to share one Redis; you need not use it.
- **How many fit.** Measured on a GitHub runner with 4 CPUs and 15.6 GiB (2026-12-23): 40 awake previews of one project beside its production, each with a Next.js app, a private API, a database and a Redis, used 5.8 GiB and 0.3 cores of the whole box. That is **112 MiB for each awake preview**. The bench stopped at 40, not the box. These were small apps, nearly idle: one request every 2 seconds. Paused previews keep their memory and use almost no CPU; stopped ones give nearly all of it back.
- **Extrapolated, not measured:** on the reference box (8 vCPU, 32 GB), 20 such previews and production need 3.6 GiB, which leaves room for apps ten times that size (1.3 GiB for each preview). What runs out first is the Postgres a project's previews share: its 210 connections are 42 previews with 5 each, and its 768 MiB about 49. The limits are ceilings, not what is used: if every container used all of its own (1024 MB for a service), only 12 previews with two services would fit. Builds take up to 2 GiB each while they run. See [Speed](#speed) for the bench.
- Fork pull requests get a Redis like that too, but no Postgres unless the project gives them the preview env (`--fork-preview-env`), and then always an empty one. A fork never gets production's data.

### Backups

```sh
hanrel db backup myapp main                               # one now; one a night is automatic
hanrel db backups myapp                                   # all of the project's, deleted databases included
hanrel db restore myapp main bk_...                       # asks for the name
hanrel db create myapp main2 --engine postgres --from-backup bk_...
hanrel db kept                                            # backups of deleted projects
hanrel db delete-kept bk_...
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
- A Redis restore leaves the volume it replaced on the disk, until the next restore or the deletion of the database.
- A restore into a database whose volume is lost checks the backup first. If it fails, the database stays `failed` and waits for its volume as before: nothing empty takes its place.

#### Backups of a deleted project

- They stay until an owner deletes them. `hanrel db kept` (`GET /api/backups`, `databases:read`) lists the team's, with the project's old name. A token made for one project sees none.
- An owner can make a new database from one in any project of the same team: `hanrel db create other main --engine postgres --from-backup bk_...` (`databases:delete`, audited with the old project's name). Not over a database that exists.
- hanrel keeps the bucket settings, sealed, as long as the deleted project has a backup, so copies in the bucket can still be used.
- `hanrel db delete-kept bk_...` (`DELETE /api/backups/{id}`, `databases:delete`) deletes one here and in the bucket. If the bucket is gone or refuses the key, `--keep-copy` (`?keepCopy=true`) leaves the copy there and deletes the rest.

#### Moving to a new box

`hanrel.db` holds projects, settings, env, users and deploys. It does not hold the images of your apps, the contents of their disks or those of databases, so each of these needs its own step.

1. Install hanrel and stop it. Take a last backup of each database on the old box (`hanrel db backup myapp main`), then stop the old hanrel, so the last writes are in its files. Copy `hanrel.db`, `master.key` and `backups/` from the old data directory into the new one, owned by the `hanrel` user, files 0600 and directories 0700.
2. **Disks**, for each service with a `diskPath`, before anything is deployed on the new box. The volume is `hanrel-disk-<service id>`, with the `id` that `hanrel service list myapp` shows. On both boxes run Docker as the `hanrel` user, for example after `alias d='sudo -u hanrel env DOCKER_HOST=unix:///run/user/$(id -u hanrel)/docker.sock docker'`, from a directory that user can read:

   ```sh
   d stop $(d ps -q --filter volume=hanrel-disk-s_...)                                        # old box: nothing writes any more
   d run --rm -v hanrel-disk-s_...:/disk:ro alpine:3 tar -C /disk -cf - . >disk.tar           # old box
   d volume create --label hanrel=1 hanrel-disk-s_...                                         # new box
   d run -i --rm -v hanrel-disk-s_...:/disk alpine:3 tar -C /disk -xf - <disk.tar             # new box
   ```

3. Start hanrel. Each database shows as `failed` because its volume is not on this box; none is started empty. Each deploy that was live shows as `failed` too, with `its image is not on this server, deploy again`, and there is nothing to roll back to.
4. `hanrel db backups myapp`, then `hanrel db restore myapp main bk_...` for each database. It comes back under the same name and password, so apps need no change. If `backups/` was lost too, the copies in the bucket are used.
5. `hanrel deploy myapp --all` for each project builds and starts its services again. Previews come back with their next push.

Without `hanrel.db`, the files still restore with stock tools: `pg_restore -d ...` for Postgres, or as the `dump.rdb` of a Redis server without an append only file.

- API: `GET` and `POST .../databases/{db}/backups`, `POST .../databases/{db}/restore` (`{"backup", "confirm": "<name>"}`), `GET .../databases/{db}/restores`, `GET /api/projects/{name}/backups`, `DELETE .../backups/{id}`, and `GET`, `PUT`, `DELETE /api/projects/{name}/backup-target`. Audited as `databases:backup`, `databases:restore`, `backups:delete` and `backups:target`.

#### Putting an older hanrel.db back

Stop hanrel, put the copy in place of `hanrel.db` (owned by `hanrel`, 0600), remove `hanrel.db-wal` and `hanrel.db-shm`, keep `master.key`, and start hanrel. `sudo -u hanrel hanrel snapshot --data /var/lib/hanrel FILE` makes such a copy while hanrel runs.

- **What the older database does not know is stopped.** Before it starts or routes anything, hanrel removes the containers of deploys, cron runs, databases, preview servers and builders that are not in the database, and logs each one. Otherwise they would run for ever, and share network and service names with a project made again under the same name.
- **Volumes are never removed for it**, not even on the word of the older database: it can say that a preview is closed which was opened again since, or that a restore is half done which has long finished. `hanrel leftovers` (box owner, `GET /api/leftovers`) lists the volumes nothing uses, with the project's name and the size: those no project has, disks and the shared Postgres of closed previews that a cut off teardown left, or whose Postgres did not start, and scratch volumes of deploys a restart cut off. So does the log at every start. If you are sure you do not need one, remove it with `docker volume rm` as the `hanrel` user. The images of forgotten deploys stay too, and are not listed: `docker image ls 'hanrel/*'`.
- **A copy taken while a backup was being loaded into a database whose volume was lost** counts that restore as cut off. The database is `failed`, and its `error` names the volume with what was loaded (`hanrel db volumes` lists it). Restore the backup again, or, if the restore had finished and newer data matters, make that volume the database's again and restart hanrel: `docker run --rm -v VOLUME:/v alpine:3 sh -c 'rm /v/.hanrel-replaced; touch /v/.hanrel-initialized'`, as the `hanrel` user. A copy taken while a database was being created from a backup loads that backup again; what is there is backed up first.
- A preview whose database was being made at the moment of the copy gets a new, empty one.
- **The wrong database stops nothing.** If it never had a project, or knows none of the containers on this server (a wrong `--data`), hanrel does not start and says so. Put the right one back, or, to go on with this one, add `--remove-unknown-containers` to the arguments in `/etc/hanrel/serve.env`, start hanrel once, and take it out again.
- **Revoked access comes back.** API tokens you revoked, passwords and second factors you changed, members you removed, and sessions that were signed out are as they were in the copy, as long as they have not expired. Right after the start, check `hanrel token list` and revoke again (`hanrel token revoke ID`), look through the members of each team, and have everyone whose password changed since set a new one (`hanrel user reset EMAIL`). If you put the copy back because somebody got in, do this for every token and every user before you let traffic in.
- Audit entries, deploys and settings from after the copy are gone from hanrel. Keep the database you replaced if you may need them.

## Disk space

Docker cannot hold an app, a disk or a build to a size here (see [docs/privileges.md](docs/privileges.md#disk-space)), and a full disk would stop databases and hanrel itself. So hanrel looks every second at how much is free where Docker and hanrel keep their data. **Under 5 GiB**, and until 6 GiB are free again:

- New builds are refused, production's too: `Deploys are paused because this server is low on disk space. Ask the server owner to free some.` Builds, deploys and cron runs of previews that are going on are cancelled; production's builds only under 2.5 GiB.
- So **a server needs more than 6 GiB free** to deploy again. One that has 5.5 GiB at the best of times stays paused after a single dip: give it a larger disk.
- **The writing stops first.** Every awake preview is paused at once, workers included, which loses nothing. Then the containers of previews are killed and removed to get space back, those that wrote the most first, until there is enough; what they wrote outside a disk or a database is lost. One that wrote next to nothing keeps its container and goes on as it was.
- No preview wakes meanwhile; a visitor reads that it is stopped because the server is low on disk space. After it, the next request wakes it as usual. A preview with a worker comes back by itself. If its container was removed, or it has a disk, that is 5 minutes later at the earliest, and twice as long each time it did not last, up to 4 hours, so that one that fills the disk does not do so over and over. The Postgres that previews share stops and returns by the same limits.
- **A preview's own disk stays**, so one that filled it keeps the space low for everyone. The box owner is told which previews use the most: project, preview and size, nothing else of another team (dashboard, `diskPreviews` in `GET /api/network`, log). [Closing the preview](#teardown-and-limits) frees its disk. The box owner can close those, and only while the disk is low, whichever team they are of: `hanrel previews close --box PREVIEW` (`DELETE /api/box/previews/{preview}`). The audit logs of both teams say so.
- Free inodes count too, since each file takes one: under 10% is low, until 12% are free.
- **Production is never stopped for it**: its apps, databases, cron jobs, rollbacks and domains go on. **Limit:** so an app or a disk of production that grows without end can still fill the box.
- The dashboard, `GET /api/network` (`disk`; the numbers and what to do for the box owner only) and the log say so.

To get space back, `hanrel leftovers` lists volumes no project has, and `docker system df` (as the `hanrel` user) shows what uses it.

What is bounded without this: container output (30 MB each), build logs (10 MiB each, the newest 50 of each service, and of each service in each preview; they go with the service or preview), cron logs, production images (10 per service), previews (3 images per service, none once stopped), builder caches (5 GB each), the Next.js cache, preview Postgres (`--preview-postgres-gb`) and backups.

## Alerts

hanrel tells a team's webhooks when something of theirs breaks, and once more when it is fine again. Add one under Settings, Alerts, or with the CLI:

```sh
printf '%s' "$URL" | hanrel alerts add [--name ops] [--format discord|slack|json] [--kinds app,backup] [--previews]
hanrel alerts test WEBHOOK_ID     # send a test, and see what the other side answers if it fails
hanrel alerts list
```

| Kind | Sent when |
|---|---|
| `deploy` | the newest deploy of a service failed. The message says whether the version before it is still live. One that a newer push took the place of is no failure |
| `app` | a live app crashed, was ended for memory, does not pass its health check after a restart, or cannot be started again or woken from [sleep](#sleep) |
| `database` | a database crashed or does not start |
| `backup` | a nightly backup failed, or its copy to the bucket did |
| `cron` | a cron run failed |
| `disk` | this server is low on [disk space](#disk-space); only for the team that owns it |

- **All kinds are on, and previews are off,** until you switch them. Previews have no `database` or `backup` alerts.
- **One message for one problem.** An app that crashes over and over is one message, then at most a reminder with a count every 6 hours. One that is just down gets a reminder a day. After a crash, 10 minutes without another count as fine again; if it comes back, that doubles each time, up to 6 hours. Every failed deploy is news, not a repeat.
- **Several problems at once are one message**, and each webhook gets at most 20 in an hour. What is over that waits and goes out together. What waits is told as it is by then: three failed deploys of a service while its webhook is down arrive as one, the newest.
- **What was wrong before is no news:** a new webhook, or a kind that was just switched on, does not hear of it, but for the daily reminder. What you delete, or what goes to sleep, says nothing either.
- **Starts are quiet.** After a start of hanrel or of the server, apps and databases have until 2 minutes after production is restored to come back, and those of previews until 2 minutes after previews are. A restart neither repeats an alert nor forgets one. If hanrel is killed right after a webhook took a message, that one can come twice.
- **If a webhook does not answer** within 10 seconds, or says no, hanrel tries again after 30 seconds, 2 minutes, 10 minutes and then every hour, and shows the reason next to the webhook: the status code, or what went wrong on the way. What the other side wrote is shown once, to the owner who sends a test, and is not kept. What was fine again for a day is not told any more. Nothing else in hanrel waits for a webhook.
- **The URL is a secret.** It is sealed like env values and never shown again, only its host. It must be https on a public address, checked at each connection, and redirects are not followed. So a chat server inside your network does not work.
- Messages hold the project, the service, the time, the short reason that hanrel shows on its pages, and a link to the page. That reason can quote a line of a failed build, with the values hanrel knows redacted. Env values and app logs are never sent. In Discord and Slack, text from apps and commits can neither mention anyone nor add links.
- With `json` the body is `{"source": "hanrel", "test", "text", "alerts": [{"state", "kind", "title", "subject", "preview", "reason", "since", "lastAt", "count", "url"}]}`, where `state` is `problem`, `still`, `fine`, or `over` for one that ended before it could be told.
- **hanrel cannot report its own outage.** Let an uptime check outside this server ask for the dashboard's address, `https://api.<base-domain>`.
- **Limit:** hanrel notices a database that ends or does not start, not one that runs and hangs. A database that is down while the firewall check fails is not told of either.
- API: `GET` and `POST /api/alerts/webhooks`, `PATCH` and `DELETE /api/alerts/webhooks/{id}`, `POST /api/alerts/webhooks/{id}/test`. Audited with the host as `alerts:create`, `alerts:update`, `alerts:delete` and `alerts:test`.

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
| `projects:delete` | delete a project with everything in it; owners only, and someone signed in confirms their password first |
| `projects:branch` | change the production branch (with `projects:update`); owners only, with the same confirmation |
| `deploys:create` | deploy a project's services |
| `deploys:upload` | deploy a local directory. It can run any code in a service, so it can read its env values. Also closes any preview of the project, with its databases and disks |
| `deploys:read` | list and read deploys |
| `deploys:rollback` | roll back to an earlier deploy |
| `env:read` | list env keys (never values) |
| `env:write` | set and remove env values (values are write only) |
| `logs:read` | stream build and runtime logs, redacted |
| `tokens:create` | create and revoke tokens |
| `audit:read` | read the team audit log (team wide tokens only) |
| `alerts:read` | list the team's alert webhooks: the host of each URL, never the URL (team wide tokens only) |
| `alerts:write` | add, change, test and remove them; its holder sends what breaks in the team anywhere. Owners only, with the same confirmation as `projects:delete` (team wide tokens only) |
| `settings:admin` | box settings such as the GitHub App, and closing a preview of any team that holds up a low disk (unscoped tokens of the default team only; anyone else gets 404) |
| `previews:read` | list a project's previews |
| `previews:approve` | approve a fork pull request's preview build |
| `databases:read` | list databases and links (never credentials) |
| `databases:write` | create databases, change their limits, link them to services, take backups. Showing previews production's data and keeping fewer backups need `databases:delete` too |
| `databases:delete` | delete databases and backups, restore over a database, and use the backups of a deleted project; owners only, and someone signed in confirms their password first |
| `backups:target` | set or remove the bucket a project's backups are copied to; its holder can send all of the data anywhere. Owners only, with the same confirmation |

- A token made with `hanrel token create` holds the actions it was given and never grants itself more: after an upgrade that adds an action (such as `projects:update`), create a new token for it. Admin tokens hold new actions at once (see [Running serve locally](#running-serve-locally)).
- A token can only grant actions it holds itself, and a project scoped token can only create tokens for its own project. Token lifetimes are 1 to 365 days (default 90), and never longer than the lifetime left on the token that creates them.
- Anything in another team, or outside a scoped token's project, answers 404. A missing action answers 403. A missing, unknown or expired token answers 401.
- A client (an IPv4 address, or an IPv6 /64) that sends 10 bad tokens within a minute gets 429 until its budget refills.
- Project and service creation, changes and deletion, applied blueprints, deploys, rollbacks, env writes (key only) and token creation and revocation are written to the audit log with the token ID and the client IP. If the audit write fails, the request fails. A changed service or database names the settings that changed (`changes=memoryMB,sleep`), not their values.
- **Deploys from GitHub** are entries too: `deploys:push` for production and `previews:deploy` for a preview, with the branch, commit and deploy IDs, `previews:approve` for a fork, and `previews:teardown`. The actor is `github:<login>`, as GitHub signed it in the webhook. A box that polls cannot know who pushed: the actor is then `github:unknown`, and `claimed_author` is the name in the commit, which anyone can write. Without its entry nothing deploys, and the push is tried again. A preview whose branch or PR is gone is removed even if its entry cannot be written, and the entry is tried again; a removed installation takes nothing down before its entries are written.
- **The server itself:** when `serve` starts as another release than before, or with other flags, that is a `server:update` or `server:settings` entry of the default team, by `local`: an admin of the box. When an update fails its health check, the database from before it is put back; the entries the failed release wrote stay in the copy that is set aside beside it.
- Not in the audit log, since they are listed elsewhere and nobody did them: scheduled cron runs, nightly backups, sleep and wake, and restarts of databases and apps.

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

Webhook or polling: by default the App delivers webhooks to `https://api.<base-domain>/api/github/webhook`, which needs the API reachable from GitHub: with `--tls` the proxy serves the API on `https://api.<base-domain>`. Start `hanrel serve --internal` (or `--github-poll`) before `hanrel github setup` on a box GitHub cannot reach: the App is then created with webhooks off and hanrel polls instead (see [Polling and reconcile](#polling-and-reconcile)). App creation, every assignment and every link are audited (`github:app`, `github:assign`, `projects:github`). Back up `master.key` with `hanrel.db`: without it the App's key cannot be opened.

## Zero config builds

A repo without a Dockerfile still deploys. hanrel picks the first path that fits, in this order:

1. A `Dockerfile` at the repo root: built as is.
2. Next.js (`next` in `package.json`): hanrel's cached Next.js template.
3. Files under `api/`, in a static site, an SPA or a repo with no server of its own: [functions](#functions).
4. A static site or SPA: hanrel's static template.
5. Railpack, for everything else it can plan.
6. Otherwise the build fails with a message saying to add a Dockerfile.

The package manager comes from `packageManager` in `package.json`, else the lockfile (pnpm, yarn, bun, npm), else npm. With the lockfile present the install is frozen (`npm ci`, `--frozen-lockfile`, `--immutable`); without it, a plain install. bun is hanrel's pinned version from its GitHub release, checked against a recorded sha256; pnpm and yarn come through Node's corepack, which checks the npm registry signatures.

**Monorepos (npm, pnpm, yarn and bun workspaces).** To build the whole workspace, leave `rootDir` at its root: the install covers every package. To build one package, set `rootDir` to it (`apps/web`). If it has no lockfile of its own, Next.js apps, static sites and functions are then installed from the workspace and built in their own directory, so they can use its other packages.

- **Commit your lockfile.** If a package of the workspace needs another one, the deploy fails without it, before the install. With it the install is frozen, as with `npm ci`. If only packages other than the app need each other, the app is built without the workspace, and does not see what is installed at its root.
- An app built without its workspace is refused if the workspace's `.npmrc`, `.yarnrc`, `.yarnrc.yml`, `bunfig.toml` or `pnpm-workspace.yaml` names a registry: put the same file next to the app.
- **Private package names.** Anyone can register a free name on the public registry, and package managers ask there whenever they do not take the repo's copy. hanrel does not make that riskier than an install at the root of your own checkout, and does not protect you from what is unsafe there too: ranges that do not fit the package's version, `npm:` aliases, `overrides`, `resolutions`, catalogs, `file:` dependencies, and yarn 1, which installs what `yarn.lock` lacks even when frozen. Commit a lockfile, write `workspace:*` where your package manager knows it, and use a scope you own on the registry, or register the names.
- hanrel refuses a workspace it cannot read for certain: a list of packages or a package that does not parse, a symlinked package, `package.yaml`, or package patterns with other syntax than `*`, `**`, `[ab]` and `{a,b}`. The list is the one your package manager reads: `pnpm-workspace.yaml` for pnpm, `workspaces` in `package.json` for the others.
- Packages that need a build step of their own can have a `prepare` or `postinstall` script: the source is then there during the install, which runs again with every change. Or build them in the app's `build` script (for Next.js, `transpilePackages` works too).
- **Railpack** (a Node server, Astro and so on) installs `rootDir` alone, so a package that needs others of the workspace cannot be its `rootDir`. Build the workspace's root instead, with a `build` script there and a `command` for the service, such as `node apps/api/dist/server.js`, or use a `Dockerfile`. An app that needs packages of its workspace is installed with `npm ci` in place of Railpack's `npm install`, with yarn's immutable installs, and only if the package manager Railpack picks has its lockfile there. An install command in your `railpack.json` is your choice and stays as it is, and so does what your `Dockerfile` installs: neither is protected.

Next.js notes:

- The app is built with `output: "standalone"`. hanrel keeps your `next.config.*` (object, function or async function, ESM, CJS or TypeScript) and wraps it to set `output`, `distDir` and, unless you have your own, `cacheHandler` and `cacheHandlers`; anything else you set still applies. `output: "export"` is built by the static template instead.
- Next.js 15 and 16 are tested in CI against real deploys, 14 on a best effort basis. See [Next.js caching and deploys](#nextjs-caching-and-deploys) for what a redeploy keeps.
- The image runs the standalone server as the non-root `node` user, with only that server, `.next/static`, `public` and hanrel's cache handler.
- Project env vars are available to `next build` as BuildKit secrets, never as build args or image layers. The dependency install never sees them. Secrets stay out of the image only if the build does not copy them in: `NEXT_PUBLIC_*` values are inlined into the client bundle by design, and any env value a page reads while it is prerendered, or that `next.config` copies into `env`, ends up in the built output and so in the image. Read secrets at request time, never at build time.
- Dependencies, the install layer and `.next/cache` are cached per project (never shared between projects), so a redeploy that only changes source skips the install.
- **The project's database cannot be reached during `next build`**, though `DATABASE_URL` is set: builds run outside the project's network, so a page that queries it while it is prerendered, or a `generateStaticParams` that does, fails the build with `getaddrinfo ENOTFOUND`. Query at request time instead: `export const dynamic = "force-dynamic"`, or `await connection()` (Next 15 and 16) before the query. To keep a page cached, return `[]` from `generateStaticParams` and set `revalidate`: each page is then rendered on its first visit and kept (not with `cacheComponents`, which refuses an empty list).
- **Images:** `next/image` works without setup on x86_64 and arm64. hanrel adds a pinned `sharp` when the app has none that loads (Next 14, or a lockfile made on another system). `remotePatterns` applies as usual. The optimizer's requests are under the [egress policy](#private-network-egress) like the rest of the app: private addresses outside the project are blocked, unless the project opted in to them, but the project's own private services and the app itself on localhost are not. A redirect matters here, because Next checks `remotePatterns` for the first address only:
  - **Next 14 and 15** follow redirects and have no option against it. If a host in `remotePatterns` redirects where a visitor likes, the visitor can make the app send a GET to any path of the project's private services, see the pictures they answer with, and learn the error status of other answers. Only allow hosts that do not redirect to addresses others choose.
  - **Next 16** checks every redirect and refuses private addresses. If you set `images.dangerouslyAllowLocalIP`, that check is off, so hanrel sets `images.maximumRedirects` to 0 unless you set it yourself.

### Next.js caching and deploys

Next keeps ISR pages, `fetch` and `unstable_cache` data and `use cache` entries in a cache volume of the service, not in the container, so they survive a restart, and the old and the new container of a deploy share them.

| | After a redeploy |
|---|---|
| `fetch` and `unstable_cache` data | kept, until its own `revalidate` time or a `revalidateTag` or `revalidatePath` |
| `revalidateTag`, `revalidatePath`, `res.revalidate` | reach both containers while they overlap, and pages prerendered in an image built before them |
| Rendered pages and `use cache` entries | belong to one build: a new build starts from its own prerendered pages, and a rollback finds its old ones |
| Optimized images | made again when asked for |
| Browser files of the last 5 builds (128 MB at most) | still served, so a tab opened before the deploy can load its chunks |
| Server actions | a form opened before the deploy still works, if the action still exists. The key is hanrel's, one per service and per preview; set `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` to bring your own |

- `next build` never reuses `fetch` results of an earlier build: it could bring back what `revalidateTag` removed since.
- The cache is bounded: 512 MB per service, what was not read for longest goes first. If the volume is full the app renders without it, and if there is none to use Next caches in memory only.
- **Visitors cannot use it against each other.** Only the app invalidates: a made up `x-prerender-revalidate` header is ignored. A new entry stays in a quarter of the room until it is asked for again a minute later, so a flood of paths or queries asked for once only replaces itself. Paths a visitor asks for again a minute apart do get through, and can then push out what nobody reads for some minutes: those pages are rendered again, never wrong. Whoever can switch on draft mode can also call `res.revalidate()`, by Next's design, so protect the route that does it. Pictures from `next/image` have 256 MB of their own in the container; set `images.maximumDiskCacheSize` for another size (Next 15 and 16). A route handler of yours that revalidates whatever path it is given still needs its own check of who calls it.
- A file of an older build stays downloadable until newer builds push it out. If a secret got into a browser file (`NEXT_PUBLIC_*`), replace the secret: a new deploy alone does not take the file away.
- The server action key does not change by itself. To replace a leaked one, set `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` (`openssl rand -base64 32`) and deploy.
- **In a Redis, if you ask for it.** The volume is the default and the better place on one box: it is faster, and it already survives deploys and is shared by both containers. `hanrel service set myapp web --next-cache-redis pages` (`nextCacheRedis: pages` in `hanrel.yaml`) keeps entries in the managed Redis `pages` instead, which must be linked to the service with its URL or password.
  - **Give it a Redis of its own** (`hanrel db create myapp pages --engine redis`). A Redis that is full evicts any key with a TTL, whoever wrote it. If the app keeps sessions in the same one, the cache costs them room, and a visitor who asks for many pages twice can sign out thousands of users. Sharing is safe only while a quarter of its memory stays free.
  - The cache takes at most that quarter by its own count, and follows within minutes when the Redis is resized. Every key starts with `hanrel:next:` and has a TTL of a day from its last read.
  - Only entries asked for again after a minute go there. New ones, those over 1 MB and every invalidation stay in the volume, so a Redis that is slow, down or emptied costs speed only, and nothing invalidated comes back with it. Its backups include the entries.
  - A preview uses its own Redis of that name.
- A preview has a cache of its own, deleted when it closes. Nothing is shared between production, previews or projects.
- Setting the service's `command` to `node server.js` works, but skips the step that keeps older browser files. A disk mounted at `/hanrel-cache` takes the cache's place.

Static site and SPA notes:

- A repo is a static site when it is one of: Vite or Create React App (`vite` or `react-scripts` in `package.json`) with a `build` script; Next.js with `output: "export"` in `next.config.*`; or no `package.json` but an `index.html` at the root (and no marker of another language, such as `go.mod` or `requirements.txt`).
- With a build, hanrel installs and runs `build` like the Next.js template (same per project caches, env only as BuildKit secrets, never seen by the install), then serves the first of `out`, `dist` or `build` that has an `index.html`. If none does, the build fails. A plain `index.html` repo is served as is, with no build.
- The image is `nginx-unprivileged` running as a non-root user, listening on `$PORT`. A path that is not a file falls back to `/index.html`, so client side routes work.
- Project env vars the bundler inlines end up in the public files: Vite inlines `VITE_*` and Create React App `REACT_APP_*` (and any value your build config copies in), so anyone who loads the site can read them. Never give a static project a secret under those names.
- Dotfiles and dot directories (`.env`, `.git`, anything starting with `.`) are never served (404) and symlinks are never followed. `.git` is left out of the image unless your own `.dockerignore` re-adds it (`!.git`); even then nginx never serves it.

### Functions

A web service whose repo has function files under `api/` runs them, and serves the static site next to them, in one container per deploy. It [sleeps](#sleep) like any web service, so previews scale to zero by default and production does with `--sleep on`.

| File | URL |
|---|---|
| `api/index.ts` | `/api` |
| `api/users/me.ts` | `/api/users/me` |
| `api/users/[id].ts` | `/api/users/42` |
| `api/docs/[...path].ts` | `/api/docs/a/b` |

```ts
// api/users/[id].ts: a method per export, Request in, Response out
export function GET(request: Request, { params }: { params: { id: string } }) {
  return Response.json({ id: params.id });
}

// or Node's (req, res), with Vercel's helpers
import type { VercelRequest, VercelResponse } from "@vercel/node";
export default function handler(req: VercelRequest, res: VercelResponse) {
  res.status(200).json({ id: req.query.id, body: req.body });
}
```

- `export default { fetch(request) {} }` and `export const config = { runtime: "edge" }` work too; an edge function runs on Node like the others.
- It applies when nothing else would serve `api/`. A `Dockerfile`, Next.js, another server framework, a `start` script, a root `index.js` or `server.js`, or another language's marker file all win over it. The service type must be `web`: a `static` service ignores `api/`.
- Function files are `.js`, `.mjs`, `.cjs`, `.ts`, `.mts`, `.cts`, `.jsx` and `.tsx`. Files and directories starting with `_` or `.`, `*.d.ts`, `*.test.*` and `*.spec.*`, and symlinks are not functions. A literal path beats `[param]`, which beats `[...rest]`. Two files for one path fail the build.
- **Only files under `api/` can run.** The routes are a table made while the image builds, and a request is only looked up in it. Code a function imports from elsewhere in the repo is part of that function, not a route.
- The build installs dependencies, runs the `build` script if there is one, and bundles each function with esbuild (pinned and checked against a recorded sha256; packages stay in `node_modules`). Types are not checked.
- The static part is the first of `out`, `dist` or `build` that has an `index.html` after a build, else `public`, without dotfiles. **The repo root is never published**, since it holds the functions' source: an `index.html` there fails the build and asks you to move the site to `public`, and so does a `build` script that makes none of these directories. A repo with functions only needs no site.
- **Known difference from Vercel:** Vercel serves a plain site from the repo root next to `api/`. Here, move `index.html` and its assets to `public/`; `api/` stays where it is.
- A path with a `..` segment, encoded or not, gets `400` before any function runs.
- Env vars are in `process.env` at run time. The build step sees them as BuildKit secrets, as for static sites.
- All functions of a deploy share one Node process: one that blocks the CPU slows the others, and an uncaught exception restarts them all. There is no time limit per request. A `(req, res)` function gets bodies up to 4.5 MB.
- `GET /api/deploys/{id}/functions` (`deploys:read`) lists the functions of a deploy and their paths, as the dashboard shows them. The list comes from a label the build puts on the image, `hanrel.functions`; images built before this release have none until the next build.
- Not supported yet: `vercel.json` (rewrites, headers, crons, function settings) and functions in other languages.

Railpack notes:

- Everything else Railpack can plan builds through Railpack v0.46.1, pinned: Node servers (Express and friends, with a `start` script), Astro, Remix and React Router, SvelteKit, Nuxt, TanStack Start, Angular SSR, Python, Go, Ruby, PHP, Rust, Java (Maven, Gradle), Elixir, Deno, .NET, Gleam, Zig, C++, shell scripts and Procfiles.
- If Railpack finds no way to start the app and the service has no `command`, the deploy fails before the build and says so, with an example. A FastAPI app in `app/main.py` needs `uvicorn app.main:app --host 0.0.0.0 --port 3000`. A command runs without a shell, so `$PORT` stays as it is: write the number, or use `sh -c`.
- `railpack prepare` runs in a locked down container (see `docs/privileges.md`), never on the host. Railpack's builder and runtime images are pinned by digest; a plan naming one hanrel has no digest for is refused.
- Env vars are available to the running app, not during Railpack builds; use a Dockerfile, or a framework hanrel builds itself, if you need build-time env. The build log names the skipped keys (never the values). Caches and layers are per project, keyed by an unguessable per-project value derived from the master key (see `docs/privileges.md`).
- hanrel takes the Linux file capabilities off every program in a Railpack image, as the last step of the build. A container has no capabilities, and the kernel refuses to start a program whose file asks for one. FrankenPHP, which serves PHP apps, is one.
- Ruby apps need a `Gemfile.lock` in the repo.
- Railpack images run as root inside the container (railpack#286). Under rootless Docker that is an unprivileged host uid with all capabilities dropped. Add a Dockerfile if you want a non-root image.

## Tests

`main` is protected, for everybody: a change gets in through a pull request with all 13 required checks green, and nobody can bypass that.

CI on a pull request into `main` leaves out the work of the Docker jobs (not the checks themselves) when only Markdown at the top or in `docs/` changed; one into another branch always runs everything. On `main` it leaves it out when that exact tree was already green in full in the pull request, and says which run that was; `lint`, `test`, `web` (without its walk through the dashboard), `acme` and `bench` always run. `languages` and `reboot` run on pull requests that touch what they depend on, and always on `main`. Before tagging a release, check that its tree had a full run: `.github/scripts/full-run.sh <commit>` prints the run, or fails. If it fails, start one by hand (`gh workflow run ci.yml --ref main`).

```sh
go test -race ./...                    # unit tests, no Docker
go test -tags integration ./...        # Docker tests, including the end-to-end tests in test/e2e
node --test internal/build/templates/*.test.mjs   # the Next.js config wrapper and cache, and the functions runtime (Node 24)
(cd test/e2e && HANREL_NEXT=16 go test -tags integration,nextjs -run "^TestNext" -v .)   # the Next.js matrix: 14, 15 or 16
(cd test/e2e && HANREL_LANGUAGES="php ruby" go test -tags integration,languages -run "^TestLanguages$" -timeout 60m -v .)   # an app of every promised language and framework; all without HANREL_LANGUAGES
(cd web && npx playwright-core install --only-shell chromium) && go test -tags integration,browser -run "^TestDashboard$" -v ./test/e2e   # the dashboard in a real browser; build web/ first
```

On a rootful daemon with AppArmor (GitHub's ubuntu runners) the tests that start a rootless BuildKit builder, including every end-to-end test, skip: Docker's default AppArmor profile blocks the builder and hanrel never runs it unconfined. They run on Docker Desktop and in the rootless jobs.

The `rootless` tag needs rootless Docker as user `hanrel` with the egress policy loaded, as the CI job `rootless-part` sets it up (three runners, split in `.github/scripts/rootless-part.sh`; the check `rootless` is green only if every test ran exactly once over all of them); [docs/rootless-local.md](docs/rootless-local.md) runs the same on a dev machine:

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

**Waking.** `TestWakeTimes` measures a request to a [sleeping](#sleep) service, from sending it through the proxy to the end of the answer. Medians of 10 samples, with the range (2026-12-23):

| | From paused | From stopped | Target from stopped |
|---|---|---|---|
| Small Node app | 6.5 ms (3.8 to 15.1) | 144 ms (102 to 706) | under 1 s |
| Function (cold start) | 5.6 ms (4.2 to 14.0) | 101 ms (90 to 125) | under 1 s |
| Next.js app (`next-bench`) | 6.7 ms (5.5 to 10.7) | 289 ms (251 to 341) | 1 to 2 s |

These are from a laptop, not the reference box: an Apple M3 (8 cores, 16 GB) under load from other work, with rootless Docker 28.0.4 and crun 1.31 on Ubuntu 24.04 in Docker Desktop's VM (8 CPUs, 8 GB). The test fails if a median from stopped misses its target, or one from paused takes over 1 s.

On the reference box (8 vCPU, 32 GB, NVMe, Ubuntu 24.04, rootless Docker as user `hanrel`):

```sh
go test -c -tags integration,bench -o /tmp/bench.test ./test/e2e
cd test/e2e && HANREL_BENCH_BUDGET=20s /tmp/bench.test -test.v -test.run 'TestWarmNextDeploy|TestWarmPreviewDeploy|TestWakeTimes'
```

Elsewhere: `go test -tags 'integration bench' ./test/e2e/ -run 'TestWarmNextDeploy|TestWarmPreviewDeploy|TestWakeTimes' -v` against the local Docker (Docker Desktop numbers are informational), or `scripts/rootless-local.sh run test/e2e /tmp/bench.test -test.v -test.run 'TestWarmNextDeploy|TestWarmPreviewDeploy|TestWakeTimes'` with a `GOOS=linux` binary. The CI `bench` job runs all three (and `TestLoadTime`, the check of the `load` parser), on every push to `main` and on demand (`workflow_dispatch`). GitHub runners are slower than the reference box, so a CI miss is a finding to look into, not proof the target is missed.

**Capacity.** `TestCapacity` measures what a full-stack preview costs beside production, awake, paused and stopped: a Next.js app, a private API with five open Postgres connections, a database on the shared preview Postgres and a Redis, with a request every 2 seconds. It adds previews until under an eighth of the memory would be free or there are `HANREL_CAPACITY_PREVIEWS` (20) of them, and reports what was measured apart from what that means for the reference box. It needs a box that does nothing else, and says so in the report if that was not the case. The CI job `capacity` runs it, only when started by hand.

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
- **Closing one by hand** does the same, for any preview: `hanrel previews close NAME PREVIEW` (`DELETE /api/projects/{name}/previews/{id}`, `deploys:upload`, which members have). It is the only way for a preview of [a local directory](#deploy-a-local-directory), which has no branch, besides waiting 7 days. Its databases and disks are deleted without a last backup, and a build or upload going on for it is cancelled. The branch can stay open: **the next push makes the preview again**, empty (a fork's after a new approval), and so does the next upload. If a teardown was cut off, by a restart for example, closing it again finishes it.
- Closing a pull request tears its preview down and edits its comment to `Preview removed (PR closed).` For a same repo PR that is the branch preview, unless another open PR still comes from the branch; the next push to the branch rebuilds it. A fork PR's preview is always torn down.
- A build running when its preview is torn down is cancelled; if it finishes anyway its result is discarded (no route, no container, image removed) and the deploy fails with `preview closed`.
- Uninstalling the GitHub App, or removing a repo from the installation, tears down every preview of the affected projects and unlinks them (production keeps running). Suspending the installation stops builds and token use for its projects until it is unsuspended.
- At most 10 previews per project are live. When a preview goes live and the project has more, the one with the oldest push is stopped (state `stopped`: containers, routes and images gone; the row, its build logs, disk and databases kept). An hourly pass also stops previews with no push for 7 days. A push to a stopped preview rebuilds it. The per-push URLs of its earlier deploys do not come back, and there is nothing to roll back to.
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
- Fork previews get no env, except the [addresses](#service-addresses) of their own services. `--fork-preview-env=true` gives them the preview env: only do that if you trust every commit you approve, because approved fork code can read and send out those values. With it on, a failed fork build's check run shows the error but no build log lines.

## Preview URLs

Previews live under the preview domain, one DNS label per host:

- Branch: `<project>-git-<branch>`, when the branch is already a lowercase label of `[a-z0-9-]` that fits. Any other branch becomes `<project>-git-<slug>-<h6>`: the slug is the branch lowercased with every run outside `[a-z0-9]` turned into one `-`, truncated to fit, and `h6` is the first 6 hex of the branch's SHA-256. Branches named `pr-<n>`, and branches that already end in 6 hex characters, always take the hashed form, so no branch can claim a pull request's or another branch's host.
- Pull request: `<project>-git-pr-<n>`.
- Deploy: `<project>-dpl-<10 base32 characters of the deploy ID's SHA-256>`.
- Another public service has the same hosts with `<project>-<service>` in place of `<project>`, such as `<project>-<service>-git-<branch>`.

A branch URL always serves the newest deploy of that branch. A per-push (deploy) URL serves exactly that deploy and never other code: after a newer push it goes on serving the older deploy for as long as that image is kept, which is the last 3 deploys of each service while the preview is not [stopped](#teardown-and-limits). Older ones answer `410 Gone` with `This deploy was replaced. The branch URL serves the latest one.`, and so do replaced deploys of a service with a disk, which two containers must never write. A replaced deploy [sleeps](#sleep) from the start: its first request starts it. At most 4 of them are awake or paused on the box; one more takes the place of the longest idle one, or gets `503` while all are in use. Its calls to private services reach the preview's current ones. A host, once handed to a branch, pull request or deploy, is never given to anything else: a branch whose label collides with another (or with a project's own name) gets no preview.

Env has two environments. Production deploys get `production` (the default for `hanrel env set` and `PUT /api/projects/{name}/env/{key}`); previews get `preview` only (`hanrel env set NAME KEY --preview`, or `?environment=preview`), never a production value. Fork pull request previews get none of it unless the project opts in with `hanrel project set NAME --fork-preview-env=true` (`PATCH /api/projects/{name}` `{"forkPreviewEnv": true}`, audited), which warns that code from forks will see the preview env vars. Each preview runs on its own network, `hanrel-<project>_pv_<id>`, and never gets private egress, even when the project has opted in.

Reserved project names: besides `api`, a name may not contain `-git-` or `-dpl-`, may not end in `-git` or `-dpl`, and may not have `--` as characters 3 and 4 (`xn--` and the other reserved LDH labels). Preview URLs need names of at most 48 characters. Projects created before these rules keep working; serve logs a warning for each at startup. There is no rename yet: recreate such a project under a new name before using previews.

## Preview certificates and the preview domain

Previews are served from DNS-01 wildcard certificates, `*.<base-domain>` and, with a separate preview domain, `*.<preview-domain>`, so a new branch or push never asks Let's Encrypt for a certificate of its own (its per domain rate limits would run out). Only Cloudflare DNS is supported.

1. In Cloudflare, create an API token with **Zone, DNS, Edit** on the zone of the base domain (and the preview domain's zone, if that is a different zone). Nothing else.
2. Point `*.<base-domain>` (and `*.<preview-domain>`) at the box with A/AAAA records.
3. Give hanrel the token, on stdin so it never lands in argv or shell history: `hanrel dns set cloudflare`, or on the box itself `hanrel dns set cloudflare --data DIR` (`PUT /api/settings/dns`, body `{"provider": "cloudflare", "token": "..."}`, `settings:admin`, box owner only, audited as `settings:dns` without the token). It is stored sealed and never shown again.
4. Restart `hanrel serve --tls`. The token is read at startup; changing it needs a restart.

With a DNS provider, every name a wildcard covers (production `<project>.<base-domain>`, every preview host, `api.<base-domain>`) is served by the wildcard once it is issued. Preview hosts are never issued a certificate of their own. Production hosts and `api.<base-domain>` fall back to their own on demand HTTP-01 certificate while no wildcard is available (the first issuance after `dns set`, which can take minutes, a wrong token, or a Cloudflare outage), so turning DNS on never takes production HTTPS or the remote API down; a host that fell back keeps renewing its own certificate. Hosts outside the wildcards are custom domains (see [Custom domains](#custom-domains)). The token must be 20 to 256 printable characters; a wrong one shows up as wildcard issuance errors in serve's log. Without a DNS provider, production hosts keep their on demand certificates, preview hosts get none (serve logs a warning at startup) and do not work over HTTPS.

`--preview-domain` puts previews on another domain. By default previews share the base domain, so preview code (any branch, or an approved fork) can set a cookie for `<base-domain>` that every production app receives, and could plant a session or CSRF cookie there. A separate preview domain stops that, as long as it is its own registrable domain (`example-preview.com`, not `preview.example.com` or a sibling under `example.com`, which can still set cookies for `example.com`; serve warns when one domain is inside the other). It must be a lowercase domain name and may not be `api.<base-domain>`. Previews never get a host or certificate on the base domain then, and production never gets one on the preview domain.

## Public and internal mode

A box behind a firewall runs with `hanrel serve --tls --internal`. The difference:

| | public (default) | internal |
|---|---|---|
| Certificates | DNS-01 wildcard, and on demand for hosts without one | DNS-01 only; nothing is issued on demand |
| Custom domains | HTTP-01 or DNS-01 | DNS-01, also for domains added with HTTP-01 before |
| GitHub | webhooks (polling with `--github-poll`) | polling |
| Needs | ports 80 and 443 open to the internet | a DNS provider (`hanrel dns set`); outbound access only |

An internal box has no certificate at all, not even for its own API, until it has a DNS provider. So give it the token first, on the box, as the user `serve` runs as; the token is read from stdin:

```sh
sudo -u hanrel hanrel dns set cloudflare --data /var/lib/hanrel < token
```

This writes to the database directly, works before the first `serve` start, and is audited as `settings:dns`. Restart `serve` to apply it. It is also the way back in if the stored token stops working and the wildcard expires.

A GitHub App created in internal mode has webhooks switched off. If you later run without `--internal`, turn them on in the App's settings on GitHub, or pushes wait for the reconcile every 10 minutes.

`GET /api/network` (`projects:read`) reports the mode, the domains, whether TLS and a DNS provider are on, and `webhook` or `poll`. To a signed in user, not to a token, it also gives the installed version. The box owner sees both in the dashboard under Settings, Box, with the command that updates hanrel; the dashboard itself cannot update it. Signed in users also get `egress`: `enforced`, or `failing` when the egress policy of builds and containers is not in place. hanrel then refuses builds and deploys and keeps running apps running. How to repair it is in `egressError`, for the box owner only (docs/privileges.md, Egress policy).

`hanrel detect-mode --base-domain D --email E` prints which one fits. It asks Let's Encrypt's staging CA for a throwaway certificate for `api.<D>` by TLS-ALPN-01, so an outside party has to connect to port 443 of this machine, the way GitHub would. Run it before `serve`, with DNS in place. Anything that keeps the CA out (a firewall, a missing record, a CDN in front) gives `internal`, which also works on a public box. If something else holds port 443 on the machine it fails instead, because then it cannot tell.

## Custom domains

```sh
hanrel domains add shop www.example.com      # prints a TXT record: _hanrel.www.example.com = hanrel-verify=...
hanrel domains verify shop www.example.com   # once the record is in place
hanrel domains list shop
hanrel domains remove shop www.example.com
```

If the app checks the host (`ALLOWED_HOSTS`, `config.hosts`), let it accept the custom domain and keep its hanrel host, which [health checks](#services) ask for.

A custom domain serves the production deploy of the project's primary service, through every later deploy and rollback. The API is `POST` and `GET /api/projects/{name}/domains`, `POST .../domains/{host}/verify` and `DELETE .../domains/{host}` (`projects:update`, and `projects:read` to list), audited as `domains:add`, `domains:verify` and `domains:remove`. `GET .../domains/{host}/status` (`projects:read`) looks at the DNS and the certificate now and changes nothing: whether the TXT record of a pending domain is there, and for a verified one whether it points to this box, which addresses the box has, and whether its certificate is active or why it could not be obtained (`dns`, `connection`, `unauthorized`, `caa`, `rateLimited` or `other`; the full error is in serve's log). The dashboard does all of it under a project's **Domains**.

- **Ownership comes first.** Until the TXT record holds the project's own random value, the host is not routed and no certificate is requested. An A or CNAME record pointing at the box proves nothing, because every project's domains point at the same box. The record is checked when you run `verify`, not again later.
- **One holder.** A pending claim blocks nobody. Once a project has verified a host, no other project or team can add or verify it (`409`) until the holder removes it. If a domain changes hands, its old project keeps receiving the traffic until it removes the domain, or until the box owner runs `hanrel domains release HOST` (`DELETE /api/domains/{host}`, `settings:admin` in the default team, audited as `domains:release` in both teams). The new owner can then verify it.
- **Names at or under the base domain and the preview domain are refused**: hanrel serves those itself. That includes the bare base domain.
- **Certificates.** `--challenge http-01` (the default) obtains one on the first HTTPS request, so point the domain at the box first and keep port 80 reachable. `--challenge dns-01` obtains one right after verification and needs no inbound port, but the box's DNS provider token must cover the domain's zone. It never falls back to HTTP-01.
- A project can have 50 domains, because all teams share the box's Let's Encrypt account limits. Wildcard custom domains are not supported.

## Known limitations

- Repos must be `https://` URLs; URLs with userinfo are rejected and ssh is not supported. Private repos work only on GitHub, through a linked GitHub App installation.
- Only Cloudflare is supported as the DNS provider for wildcard certificates.
- On Linux, `DOCKER_HOST` must point at the rootless daemon's socket (for example `unix://$XDG_RUNTIME_DIR/docker.sock`).
- Build cache mounts in a repo `Dockerfile` are shared by the projects of one team (each team has its own builder): a Dockerfile can name any cache mount id, so one project can write into a cache another project of the same team reads. hanrel's own builds (Next.js, static, Railpack) are isolated per project by an unguessable key. Put projects that do not trust each other in different teams (see `docs/privileges.md`, Build cache isolation).
- The egress policy (public internet only for builds and containers) needs Linux with rootless Docker and the files in `install/egress/`; there serve refuses to start without it. On a rootful daemon (`--allow-rootful`, CI only) and on dev Macs it is not enforced and serve logs `INSECURE EGRESS`: do not run hanrel that way on a cloud VM whose metadata service grants real credentials.
