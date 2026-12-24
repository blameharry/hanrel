# Privileges

Every privilege `hanrel serve` needs on a host, and why. If a change needs a
privilege that is not on this page, it must be added here with its reason
first (see `SECURITY-RULES.md`).

## The `hanrel` user

hanrel runs as a dedicated, unprivileged `hanrel` system user. It never runs
as root and has no sudo rights.

## `CAP_NET_BIND_SERVICE`

The only extra capability. It lets the unprivileged process bind ports 80
(HTTP and ACME HTTP-01 challenges) and 443 (HTTPS). It is granted by the
systemd unit, not by a setuid bit or file capability:

```ini
[Service]
User=hanrel
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
StateDirectory=hanrel
```

(`install/systemd/hanrel.service` is the whole unit.) `ProtectSystem=strict`
makes the file system read-only to hanrel except its data directory,
`/var/lib/hanrel`. hanrel's binary and units are root's, so hanrel cannot
replace what runs at the next start.

The bounding set limits the process to this one capability. `PrivateTmp=true`
gives hanrel its own `/tmp`, invisible to unprivileged host processes. hanrel
keeps no build files there (see build checkouts below).

## The rootless Docker socket

hanrel talks to the Docker daemon of the `hanrel` user, which runs in
rootless mode. The client honors `DOCKER_HOST`, for example
`unix://$XDG_RUNTIME_DIR/docker.sock`. hanrel needs this socket to build
images, start and stop user containers, and read their logs.

Why it is acceptable: in rootless mode the daemon and every container run
inside the `hanrel` user's namespace, so access to the socket is equivalent to
being the `hanrel` user, not root. A container escape lands as an unprivileged
user. All Docker calls live in `internal/runtime`, and every user container
gets `CapDrop: ALL`, `no-new-privileges`, the default seccomp profile, and
limits of 1 CPU, 1 GiB memory and 512 PIDs unless its service sets others
(a container always has all three limits). A service's command is an argument
list passed to the Docker API as the entrypoint, never a shell string. The
only mounts a user container can have are its own service's disk, its own
service's Next.js cache and empty volumes for its image's `VOLUME`s (see Service disks and helper containers). `crun` is used when the daemon has
it registered: the installer ships crun 1.31 at `/usr/local/bin/crun`
(release binary checked against its sha256, as
`install/crun.sh` does) and registers it in `daemon.json`,
because Ubuntu 24.04's crun 1.14 rejects the OCI spec version Docker 28
writes.

On Linux, `hanrel serve` refuses to start against a rootful daemon. The
`--allow-rootful` flag overrides this and exists for CI only: GitHub's
`ubuntu-24.04` runners ship a rootful Docker. The `integration` job in
`.github/workflows/ci.yml` runs the e2e test, which starts the real serve
path in process (`serve.Run`, the function `hanrel serve` calls) with
`AllowRootful` set, the option `--allow-rootful` sets. Nothing else sets it.
Never pass `--allow-rootful` on a real host.

## The installer (root, once)

`install/install.sh` runs as root and is the only part of hanrel that does.
Before it runs or unpacks anything from a release it checks:

1. cosign, the verifier, against the sha256 written in the script.
2. the signature on `checksums.txt`: made by `release.yml` in this
   repository for exactly the version being installed (GitHub's OIDC issuer,
   certificate identity `.../release.yml@refs/tags/<version>`), and recorded
   in Sigstore's transparency log. With `--trust-key` it is your own key
   instead, and only your key.
3. the archive against the signed checksum listed under its own name, which
   includes version and architecture.

Any mismatch stops it with nothing installed. What it then does as root is
`install/setup.sh`: the packages (Docker's apt key is checked against its
published fingerprint, Docker's versions are pinned), crun (checked against
a sha256), the `hanrel` user, and the files and settings described below.
It puts each release in its own root owned directory under
`/usr/local/lib/hanrel/` and points `/usr/local/bin/hanrel` at it. Commands
that touch hanrel's data (`detect-mode`, `dns set`, `token bootstrap`) run
as `hanrel`; `detect-mode` gets `CAP_NET_BIND_SERVICE` to answer on port 443
once. It refuses a host with another Docker version already installed.
`setup.sh` runs again on every update, so it never opens a path hanrel can
change (`/home/hanrel`, `/run/user/<uid>`, `/var/lib/hanrel`) as root: it
reads and writes there as `hanrel`, in a session of its own.

Either script can be cut off at any point and run again. Files a rerun takes as
done because they are there (which Docker this is, Docker's apt key and source, hanrel's units)
are written under another name, flushed and renamed. Docker's own setup tool
writes its unit file in place, so `setup.sh` has an incomplete one made anew. The `hanrel` user's home is 0700. Fetching packages stops after 15
minutes per step and names the package servers; installing them is never cut
off.

`curl | sudo sh` trusts GitHub over HTTPS for the script itself. To check it
first, download `install.sh`, `checksums.txt` and
`checksums.txt.sigstore.json` from the release and verify them with cosign
(README, Install).

## Updates (root, run by an admin)

`sudo hanrel update` runs the installed release's `install.sh update` as
root. No service, timer or socket starts it, and hanrel serve cannot: the
binary, the script, the trusted key and `/usr/local/lib/hanrel` are root's.
So a compromised hanrel process can neither update itself nor pick what the
next version is. It checks a release exactly like the installer, refuses an
older version, and works on hanrel's data directory only as `hanrel`,
because root would follow a link planted there.

## Rootless Docker host prerequisites

Rootless Docker for the `hanrel` user needs a few things set up once on the
host by the installer (as root). hanrel itself does not perform or need any of
them at runtime.

- **`newuidmap` and `newgidmap`** (the `uidmap` package). These are setuid
  root helpers from shadow-utils. The rootless daemon calls them to map the
  `hanrel` user's subordinate ID ranges into its user namespace, so containers
  can have more than one UID. They only grant mappings listed in
  `/etc/subuid` and `/etc/subgid`.
- **`/etc/subuid` and `/etc/subgid` entries for `hanrel`** (for example
  `hanrel:100000:65536`). These are the subordinate UID and GID ranges that
  container users map onto. They are unprivileged IDs on the host, so a
  process escaping a container lands as one of them, not as root.
- **`loginctl enable-linger hanrel`**. Without lingering, systemd only starts
  the `hanrel` user manager (and so `XDG_RUNTIME_DIR` and the rootless Docker
  user service) when `hanrel` logs in. Lingering starts them at boot, so
  deployed apps come back after a reboot.
- **AppArmor profile for `rootlesskit`** (`install/rootless/apparmor-rootlesskit`,
  installed to `/etc/apparmor.d/usr.bin.rootlesskit` and loaded with
  `apparmor_parser -r`). Ubuntu 24.04 sets
  `kernel.apparmor_restrict_unprivileged_userns=1`, which blocks the user
  namespace rootlesskit creates. The profile grants `userns` to
  `/usr/bin/rootlesskit` only, as in Docker's rootless docs; nothing else on
  the host gains unprivileged user namespaces.
- **The containerd image store** (`"features": {"containerd-snapshotter":
  true}` in the `hanrel` user's `~/.config/docker/daemon.json`; the default
  from Docker 29). Railpack builds use BuildKit MergeOp, which dockerd 28
  refuses without it. It changes where the daemon stores images, not any
  privilege.

The rootless daemon runs as a separate systemd user service, not as a child of
`hanrel serve`, so `NoNewPrivileges=true` on hanrel's unit does not block the
setuid helpers the daemon needs.

## The data directory (0700)

Owned by `hanrel`, mode 0700, created on first start. It holds:

- `serve.lock`: empty; `serve` holds a lock on it, so a second one on the same
  directory refuses to start
- `builds/` (0700): one temp directory per running build, removed when it
  ends. It never holds a secret (see Build checkouts). If hanrel is killed
  during a build, `serve` clears it at its next start, before anything builds
- the SQLite database (mode 0600): projects, services, deploys, sealed env values,
  token hashes, argon2id password hashes, session id hashes, sealed
  TOTP secrets, passkey public keys, and the append-only audit log
- the 32-byte AES-256-GCM key file (mode 0600). hanrel refuses to load it if
  it is group or world accessible. It never goes in the database or the repo.
  It is created only while the database holds no sealed values; if it goes
  missing later, `serve` refuses to start until it is restored from backup.
- `certs/` (0700): ACME account and TLS certificates managed by certmagic. The
  certificates and keys of a deleted project's hosts are deleted with it
- `logs/` (0700): build and cron run logs, and the last output of apps that did not
  come up (0600), with known secret values redacted
- `backups/` (0700): database backups (0600). Not encrypted, so that they restore
  without the master key; they hold whatever the apps store
- `buildkit/` (0700): the builders' `buildkitd.toml`, `subuid` and `subgid`
  (0644, no secrets) and buildx's builder list

Whoever can write this directory is the box's admin: `hanrel token bootstrap
--data DIR` creates an admin token in the database directly, for the first
login and for when every token has expired. It needs no privilege beyond
owning the database (it refuses any other user, root included, whose WAL files
would lock serve out), writes only the token's hash and an audit entry, and
prints the token to its own stdout. `hanrel serve` never prints one, because
its output goes to journald.

## Sleeping services

Pausing, stopping and waking user containers uses the same Docker socket and
adds no privilege. A stopped container starts only after the egress policy
check that every container start passes; a paused one never lost its place
behind the table. To leave memory for services that do not sleep, serve reads
`/proc/meminfo`, which every local user can.

## Service disks and helper containers

A service with a disk mounts one named volume, `hanrel-disk-<service ID>` (or
`hanrel-disk-<service ID>-<preview ID>` in a preview, so preview code never
sees production data). hanrel names it, labels it `hanrel=1`, and refuses to
mount or remove a volume without that label. The mount path must be absolute
and clean, and may not be `/` or under `/proc`, `/sys` or `/dev`. No host path
is ever mounted into a user container. The volume's root is world writable
inside it, so an image can run as any user; only its own service mounts it.
Before a container starts with a disk, hanrel asks Docker whether any other
container that runs or may restart mounts it, and refuses to start if so.

An image with the label `hanrel.next-cache=1`, which hanrel's Next.js template
sets, also gets the volume `hanrel-next-<service ID>` (in a preview
`hanrel-next-<service ID>-<preview ID>`) at `/hanrel-cache`, made and checked
like a disk. A Dockerfile that sets the label gets its own service's volume and
nothing else. Unlike a disk it is shared by the containers of that one slot
while a deploy overlaps; no other service, preview or project ever mounts it.
It goes with its preview or service. hanrel's handler in the image keeps it
under about 650 MB, whatever visitors ask for, but like a disk it has no quota: the app's own code can
write to it.

If the service asks for it (`nextCacheRedis`) and is linked to that managed
Redis with its password, hanrel also passes the connection as
`HANREL_NEXT_REDIS`, and the handler keeps entries there, below `hanrel:next:`
and under a key that names the service. The setting alone gives no service a
password it was not linked to. Whoever can write to that Redis can change
what the app serves from its cache: the project's own services that are linked
to it, and nobody else.

The key a Next.js app encrypts server action arguments with is derived from the
master key (HKDF-SHA256, info `hanrel next action key v1`, then HMAC-SHA256 over
the service and preview ID), so every service and preview has its own and it
says nothing about the master key. The build gets it as a BuildKit secret and
Next.js writes it into the server files of the image, as it does with the key
it would otherwise make itself. hanrel redacts it from logs, and removes Next's
copy from the build cache, and in branch previews, which share that cache, also
Next's draft mode keys (`.previewinfo`). So a draft cookie of a preview ends with
its next deploy. Production, with a builder of its own, keeps them for 14 days.

For each `VOLUME` an image declares, hanrel mounts an empty named volume
(`<container>-v<n>`, label `hanrel.scratch`) instead of letting Docker make an
anonymous one: Docker's copy of the image's files into it fails in rootless
mode. It is removed with its container, or by a sweep
when `serve` starts once it is an hour old and its container is gone. The
sweep also takes ones that lost their label, which it knows by the random ID
of the container in their name; no other unlabelled volume is ever removed.
Nor is one whose deploy or run is not in the database, or was cut off by a
restart.

Every container and volume carries `hanrel.install`, an ID derived from the
master key (HKDF-SHA256, info `hanrel install id v1`), which says nothing about
the key. By it a restored `hanrel.db` still knows its own containers. When
`serve` starts, before anything else does, it removes those whose owner is not
in the database, but never a volume. It refuses to start instead if the
database never had a project (the audit log knows), or knows none of the
containers and they are not its own, unless it is told to with
`--remove-unknown-containers`. A volume is removed only for a decision of the
running process, for a deletion that has begun, which nothing takes back, or for
what the volume or its server says itself, never because a row says so at a
start: `hanrel.db` can be older than the volumes.

hanrel runs three short lived helper containers of its own, from an alpine image
pinned by digest (`runtime.HelperImage`): one makes a new volume writable (no
network), one checks the health of a private service from inside the
project network, so its port is never published on the host, and one joins the
network namespace of a container that failed its health check, to read from
`/proc/net/tcp` which ports it listens on. That one sees no process, file or
variable of the app. All have
`CapDrop: ALL`, `no-new-privileges`, the default seccomp profile, a read-only
rootfs and limits of half a CPU, 64 MiB and 32 PIDs, get no env, and are
removed as soon as they are done. The probe runs as uid 65534. Commands are
argument lists, never a shell string.

A cron run is a user container like any other (same hardening, limits,
network and egress policy), except that Docker never restarts it. Its output
is redacted before it is written to `logs/<run ID>.run.log` (0600).

## Disk space

There is no size limit per container, volume or build, and hanrel does not
pretend there is one. `docker run --storage-opt size=` works only with the
`overlay2` driver on XFS mounted with `pquota`. hanrel needs the containerd image
store (Railpack's merged layers), whose `overlayfs` snapshotter accepts the
option and ignores it (tried: 60 MB written under `size=20m`). Project quotas
also need root, which hanrel does not have. A file system per container, or a
root helper that sets quotas, would be a new privilege. Instead hanrel watches
the free space and stops previews and builds, which needs none (README, Disk
space).

## Managed databases

Each managed Postgres or Redis is one container, `hanrel-<database ID>`, with
one named volume of the same name, labelled `hanrel=1`. **No capability is
added back**: the official images need `CHOWN`, `SETUID` and the like only to
start as root and step down, so hanrel starts them as the unprivileged user
they step down to (Postgres 70:70, Redis 999:1000), on a volume that user can
write. `runtime.StartDatabase` refuses a root user. Each container has:

- `CapDrop: ALL`, `no-new-privileges`, the default seccomp profile, a
  read-only rootfs, tmpfs on `/tmp` (and on Postgres' socket directory), and
  CPU, memory and PID limits. Postgres gets a quarter of its memory limit as
  `/dev/shm`, counted inside that limit.
- Its project's bridge network. No port is published, not even on loopback.
- Its volume mounted where the image declares its `VOLUME`, without Docker's
  copy-up. No host path is mounted. Its root holds `.hanrel-initialized` once
  the database has answered; a short lived helper container without a network
  reads it, on a read-only mount, when `hanrel.db` says otherwise.
- An image pinned by digest (`internal/data/engines.go`).

hanrel administers a database by running the image's own client inside the
container through the Docker API. SQL and passwords travel on stdin or in the
environment, never in an argument list, which every local user could read in
`ps`. The Postgres superuser has no password, so it can log in only from inside
its container. The password is in the container's environment, as every user
env value is, readable by whoever holds the Docker socket: the `hanrel` user.

**Accepted exception (Harshit): the environment of existing containers is on
the disk in plain text.** Docker writes the environment of every container,
an app's env values and a database's password included, to its own
`containers/<id>/config.v2.json` under the `hanrel` user's home (0700). This is
the one place where the rule "encrypt all secrets at rest" does not hold for a
value hanrel seals itself.

- Why: Docker has to be able to start the container again after a crash or a
  reboot, and has no way to encrypt that file. An app expects its settings in
  its environment.
- Who can read it: the `hanrel` user and root on the server, and whoever gets
  hold of the disk or a copy of it. No app, build or other user can.
- How long: as long as the container exists. The file goes with it, when a
  deploy replaces it or its service, preview, database or project is deleted.
- What to do: **encrypt the server's disk** (LUKS, or your provider's volume
  encryption). That protects a stolen or discarded disk and its snapshots, not
  a server that is running.

Previews never reach a server that holds production's data. A project's
previews share a Postgres container of their own (`hanrel-ps_<id>`), built like
the ones above with a volume of its own. It is on a network of its own and on
those of the active previews that have a database on it, never on production's.
Being on several bridges does not connect them: forwarding is off in the
container (`net.ipv4.ip_forward=0`), and it has no capability to change that. A preview's role there owns one database
and can connect to no other (`CONNECT` is revoked from `PUBLIC` on every one),
is not a superuser, and can create no roles or databases. It can still take the
other previews of its project down, by using up connections or memory. Disk it
cannot use up: hanrel stops the server over its cap, when its size cannot be
measured, or when the box runs low, which it reads from the host.
A preview that is removed loses its login and sessions first, so nothing it did
to its database (marking it a template, granting on it) keeps the data there. A fork's preview gets a role there only with
the project's opt-in, and no data of production's in any case.

Every container hanrel creates, of apps, jobs, builds and databases, keeps at
most 30 MB of output (three files of 10 MB; `internal/runtime/logs_limit.go`),
whatever the daemon's default is: a full disk would stop everything.

A preview's Redis is a container of its own (`hanrel-pd_<id>`), also built like
the ones above, on that preview's network only, with 128 MB and no volume.

A `previewSeed` command runs as a user container like a cron run, with the
preview's env, on the preview's network.

A restore of Redis uses a second container of the same kind,
`hanrel-<database ID>-load`, with no network, on a new volume that becomes
the database's own once it has loaded. The old one is set aside until the next
restore. A restore of Postgres runs in the
database's container as the app's role, never as the superuser, because a dump
can run the app's own functions while it loads. The text of a dump is never given
to `psql`, which obeys shell commands in its input.

Alerts go to a webhook a team's owner names, straight from hanrel too, with the
same client as the copies below and 10 seconds for all of it (`internal/alerts`).
Its URL is sealed like an env value, and nothing shows more of it than the host.

Copies of backups go to an S3 compatible bucket a user names, straight from
`hanrel serve`. It connects to https on public addresses only, checked on the
address it dials, after DNS; it follows no redirect and uses no proxy
(`internal/s3`). The bucket's secret key is sealed like an env value.

## Build checkouts

Each build clones the project repo into a fresh 0700 temporary directory under
`<data dir>/builds` (created 0700 on first use), never `/tmp`. The data
directory is 0700 and owned by `hanrel`, so the checkout is private to the
`hanrel` uid. It cannot live in `/tmp`: under the unit's `PrivateTmp=true` that
is a mount namespace only hanrel serve sees, and the Railpack planner
bind-mounts the checkout through rootless dockerd, which runs in a different
mount namespace. The temp directory (checkout, generated files, planner
output) is removed when the build ends, however it ends. Only if hanrel itself
is killed (out of memory, a power cut) it stays, until `serve` clears
`builds/` at its next start.

So no secret goes there. Env values reach the build as BuildKit secrets, and
buildx reads each from a variable of its own process
(`--secret id=<KEY>,env=HANREL_SECRET_<n>`): they exist in the memory of
hanrel, buildx and the step that mounts them, never in a file or in argv. Only
the `hanrel` user and root can read a process's environment. Files on a tmpfs
would outlive a killed hanrel; a process's environment goes with the process.
Like any memory, both can reach the disk through swap, if the server has it.
Versions before this wrote them to files under `builds/`; the first start of
this one removes what is left of them, but not from backups of the disk.

Only https repository URLs are fetched; ssh is refused, because OpenSSH would
offer the `hanrel` user's own keys and config to any host a tenant names.
Private GitHub repos are reached by linking the repo to the project: each
build of a linked project asks the GitHub App for an installation token scoped
to that one repo with only `contents: read`, which GitHub expires after 1 hour.
The token lives only in hanrel's memory and in the environment of the one
`git fetch` child, as `GIT_CONFIG_COUNT`/`GIT_CONFIG_KEY_0`/`GIT_CONFIG_VALUE_0`
setting `http.https://<host>/.extraHeader` to
`Authorization: Basic base64(x-access-token:<token>)`, so it is sent only to
the repo's host. It is never in argv (visible to every local user in `ps`),
the URL, `.git/config`, the build log, build secrets, the Railpack planner or
the image. The git child inherits no `GIT_ASKPASS`, `SSH_ASKPASS` or
`GIT_CONFIG_*` from hanrel, runs with `GIT_TERMINAL_PROMPT=0` and an empty
`credential.helper`, and refuses redirects; the host's IP stays pinned as for
public repos. hanrel redacts the token and its base64 form from the build log
and from a failed deploy's error. Deploys from GitHub fetch the commit by SHA,
and the build fails before anything is built if the fetched HEAD is not that
commit.

Before a push or a release is built, hanrel reads `hanrel.yaml` from its
commit the same way: the same URL checks, address pin, token handling and
refused redirects, in a fresh 0700 directory under `builds/` that is removed
right after. It asks for the commit's tree and that one file only
(`--filter=blob:none`), refuses anything but a regular file of at most 256 KiB,
and parses it strictly. A fork's file is never read. The file can only set what
the API can set: it cannot add a privilege, a capability, a host path or a
network. Its limits are bounded: on the production branch by the box (every
CPU, three quarters of the memory, 8192 processes per service), on any other
branch by what the same service has in production, or the defaults. A
branch's file is applied to that branch's preview only and writes nothing
production reads.

An uploaded directory (`hanrel deploy --dir`) is streamed into a fresh 0700
directory there too, and deleted when the last of its builds ends, on every
error, and at the next start if hanrel was killed; that sweep also removes what
such a start finds of git checkouts. The archive is untrusted: files,
directories and symlinks only, relative names without `..`, no symlink that
could lead out and nothing written through one, no sparse file, no setuid bit,
at most 200 MB compressed, 50,000 entries, 64 directories deep, and 1 GB counted
by what is written to the disk. Sending and unpacking share one limit of 15
minutes. The box holds 4 uploads at a time, a team 2. All writes go through Go's
`os.Root`, which holds even if a check misses something.

**Secrets in plain text on the disk.** Every secret in `hanrel.db` is sealed or
hashed. These are not, each readable by `hanrel` and root only:

- the env of every container that exists, app or database, in Docker's own
  `containers/<id>/config.v2.json` under the `hanrel` user's home. Docker
  needs it to restart them, and it goes with the container;
- database backups (`backups/`), and what the databases and disks hold;
- the private keys in `certs/`, and `master.key` itself;
- images: Next.js puts its server action key into the server files, and a build
  can put any value it reads into its output;
- the cache volume of a builder, which keeps the layers of those builds, and
  Next's draft mode keys (`.previewinfo`);
- container logs, at most 30 MB each, with whatever the app prints. hanrel
  redacts them when it shows them, not in Docker's file.

The copies of the database that `hanrel update` keeps
(`hanrel.db.before-*`, `hanrel.db.failed-*`) hold sealed values, as the database
does, those deleted since included.

Besides the data directory and these build checkouts, hanrel writes nowhere
else on the host except what Docker itself stores for the `hanrel` user.

## Build containers (rootless BuildKit per scope)

Every build runs in a rootless BuildKit container
(`moby/buildkit:<version>-rootless`, pinned by digest in
`internal/build/pins.go`) chosen by its scope:

| Scope | Container | Used by | Lifetime |
|---|---|---|---|
| team | `hanrel-bk-<team ID>` | production deploys of the team's projects | stopped after 15 minutes idle, kept |
| preview | `hanrel-bkp-<project ID>` | previews of one project | stopped after 15 minutes idle, kept |
| fork | `hanrel-bkf-<preview ID>_<commit>` | the services of one push of a fork pull request | removed after the last of their builds |

hanrel creates each through the Docker API on its first build, registers it
with buildx (`docker buildx create --driver remote
docker-container://<name>`, kept in `<data dir>/buildkit/buildx` via
`BUILDX_CONFIG`, never in the hanrel user's `~/.docker`), stops team and
preview builders after 15 minutes with no build, and starts them again on
the next one. A fork builder's buildx entry, container and state volume are
removed as soon as the last build using it ends (success, failure or
cancellation), and
serve removes every `hanrel.builder=fork` container, `hanrel-bkf-*-state`
volume and buildx entry left by a crash at startup, before the API listens.
All three scopes use the same flags and the same `buildkitd.toml`. The Railpack planner image (hanrel's own Dockerfile)
stays on the daemon's `default` builder. Flags, all set by
`internal/runtime/builder.go`:

- Network `bridge` (`docker0`) only, never a project network. Restart policy
  `no`.
- User `1000:1000` (the image's `user`), a hanrel subuid on the host.
- `CapDrop: ALL`, `CapAdd: SETUID, SETGID` (rootlesskit's `newuidmap` and
  `newgidmap` need them). Never `Privileged`.
- Read-only rootfs; tmpfs (64 MB, 0700, uid 1000) on `/run/user/1000`,
  `/home/user/.local/tmp`, `/tmp`, and on `runc-*/executor` in the state
  volume: BuildKit writes each running step's environment there, build secrets
  included, and leaves it if the builder is killed. On a tmpfs it never reaches
  the disk.
- 2 CPUs, 2 GiB memory (no extra swap), 4096 PIDs.
- Mounts: the volume `<name>-state` on
  `/home/user/.local/share/buildkit` (the scope's cache and image store, no
  copy-up; an existing volume without `hanrel=1` is refused); read-only binds of `<data dir>/buildkit/buildkitd.toml`,
  `subuid` and `subgid` (written 0644 at every start: the builder's subuid
  reads them; they hold no secrets). Their contents are part of the
  builder's spec hash, so a changed config recreates the container. The state volume is handed to uid 1000
  by a one shot `chown` container: no network, `CapDrop: ALL` plus `CHOWN`,
  `no-new-privileges`, the default seccomp profile. A second one, as uid 1000
  with no capability at all, empties `runc-*/executor` of what older versions
  of hanrel left there. Both run when the container is made, so a builder made
  by an older version is cleaned at its first build with this one.
- No Docker socket, no host network, no other mounts.
- `buildkitd.toml`: `insecure-entitlements = []` (the daemon itself refuses
  `RUN --security=insecure` and `--network=host`, whatever the client asks),
  GC at 5 GB, `max-parallelism = 2`, build history kept 1 day or 50 entries,
  and a frontend allowlist of exactly `docker.io/docker/dockerfile` and
  `ghcr.io/railwayapp/railpack-frontend`.
- `subuid` and `subgid`: `user:1:999` and `user:1001:<n-1000>`, where n is
  the size of hanrel's own range in `/etc/subuid` (or `/etc/subgid`). Step
  uid 0 is the builder's uid 1000; no step uid maps to the builder's uid 0,
  which is hanrel itself. serve refuses to start if hanrel has no range,
  several ranges, or one under 65536 ids (steps need 65534, nobody).

**Approved exception (Harshit, builder container only).** Three of the
default container rules are off for this container and nothing else:

- No Docker default seccomp profile (`seccomp=unconfined`): rootlesskit
  creates a nested user namespace and mounts inside it, which the default
  profile blocks.
- `systempaths=unconfined` (sent through the API as empty `MaskedPaths` and
  `ReadonlyPaths`): buildkitd mounts a fresh `/proc` for each build step,
  which the kernel refuses while `/proc` has masked or read-only sub-mounts.
- No `no-new-privileges`: `newuidmap` and `newgidmap` are setuid, and
  no-new-privileges disables setuid.

`apparmor=unconfined` is not set: it is not part of the exception and is a
no-op under rootless Docker.

What still applies: every build step runs under BuildKit's own process
sandbox with its own seccomp filter (`Seccomp: 2`, proven by the builder
gate test) and no capabilities beyond BuildKit's default set; steps run in
the builder's user namespace, so step root is a hanrel subuid on the host;
the builder sits on `docker0`, behind the egress table like every other
build (public internet only); and `"icc": false` in the daemon config drops
traffic between containers on `docker0`, so one team's builder (or step)
cannot reach another's.

Residual risk: a build step that escapes BuildKit's sandbox lands in the
builder container with `SETUID`/`SETGID`, no Docker seccomp filter and
unmasked `/proc`, as a hanrel subuid. From there the kernel's user namespace
code is more reachable than from a user container, so a kernel bug in that
area is the main path out. It still cannot reach the Docker socket, other
teams' builders or state volumes, hanrel's data directory, or the network
beyond what the egress table allows.

## Build cache isolation

Each team has its own builder, so its BuildKit cache, cache mounts
(`RUN --mount=type=cache`, any id), layers built with secret mounts
(BuildKit leaves secret contents out of cache keys), and the builder's image
store are its own. Cross-team leaks through any of them are closed, for
repo Dockerfiles too. `--load` copies the finished image into dockerd's
image store under `hanrel/<project>:<deploy ID>`.

Previews and production never share a builder. Each project's previews
build in `hanrel-bkp-<project>`, so a preview never reads production's
cache (production layers built with secret mounts would otherwise be reused
under the preview's different secrets, and preview code would see
production values), and production never reads a preview's cache mounts or
layers. A project's first preview build is therefore cold. A fork pull
request (code from outside the team) gets a fresh `hanrel-bkf-<preview>_<commit>`
builder that reads nothing and is removed after the push's builds, so it can
neither read nor poison any other cache.

| Scope | Can read |
|---|---|
| team | cache of the team's earlier production builds |
| preview | cache of the project's earlier preview builds |
| fork | builds of the same push, all of one approved commit |

Projects in one team still share their team's builder. Inside it, hanrel
keeps the builds it generates (the Next.js and static templates and Railpack
plans) apart with a per-project cache key: the first 32 hex characters of
HMAC-SHA256(K, "hanrel-cache-key\0" + project ID), where K is derived from
the master key with HKDF-SHA256 (info `hanrel cache key v1`; the build env
hash uses its own subkey, and the master key itself is only the AES-256-GCM
key). It names every cache mount hanrel's templates and Railpack plans use,
and it is set in every build step's environment (`HANREL_CACHE_KEY`), so two
projects with identical inputs never share a layer either. It is never shown
to users (it does end up in the image environment of its own project). A
repo Dockerfile gets no key: its cache mounts and layers are shared with the
other projects of the same team, which can write into a cache another
project's build then reads. Teams are the trust boundary.

## Railpack planner

Repos that fall through to Railpack are planned by `railpack prepare` in a
one-shot container, never on the host:

- The image is built by hanrel from `internal/build/planner/Dockerfile`
  (`hanrel-internal/railpack-planner:<version>-<hash>`), on pinned base images,
  with railpack and mise checked against sha256 values recorded in that file.
  The baked mise sits where railpack looks for it (`/tmp/railpack/mise`), so
  railpack never downloads its own unchecked copy (railpack#867). hanrel
  builds it once per process (the first Railpack build after a start) and
  runs it by the image ID buildx reports for that build, never by the tag,
  which anyone can compute from the public Dockerfile.
- Network: the default bridge, behind the egress table. mise resolves tool
  versions online (mise-versions, nodejs.org, GitHub) and railpack builds
  mise's env from scratch, so it cannot run offline. Deploy checks the egress
  table before every build, so the planner gets the same public internet only
  policy as a build step.
- Writable rootfs: railpack writes lock files and mise's cache, data and state
  directories next to the checked mise binary in `/tmp/railpack/mise`. A
  read-only rootfs fails, and a tmpfs there would hide the checked binary. The
  writable layer is removed with the container.
- All capabilities dropped, `no-new-privileges`, the daemon's default seccomp
  profile, hanrel's default CPU, memory and PID limits.
- Runs as uid 65532 (distroless nonroot), a subuid on the host.
- The checkout is mounted read only at `/src`. The only writable mount is a
  fresh output directory inside the build's 0700 temp directory (mode 0777 so
  the subuid can write it; nothing outside hanrel's temp directory can reach
  it). hanrel reads `plan.json` and `info.json` from it only as size-capped
  regular files, never through a symlink, and writes the processed plan to a
  separate 0700 directory. To let uid 65532 read the checkout, hanrel adds
  world read to its files and dirs; the checkout stays inside the 0700 temp dir.
- Killed and removed after 2 minutes. Its output in the build log is capped.
- No env from hanrel: only `HOME=/root`. No secrets, no GitHub token.

Railpack-built runtime images run as root inside the container (railpack#286,
accepted). Under rootless Docker that root is an unprivileged host uid, with
all capabilities dropped and `no-new-privileges`, like every user container.
The upgrade path is a hand-written template for a language when it matters.

## Egress policy

Builds and user containers reach the public internet and nothing else: no
cloud metadata (`169.254.169.254`, all of `169.254.0.0/16`, Azure WireServer
`168.63.129.16`, `fd00:ec2::254`), no host loopback, no address of the host
itself, no private or reserved range. Two layers enforce it.

**Layer 1: a table in the rootlesskit network namespace.** Every runtime
container (on its project bridge `br-<id>`) and every BuildKit `RUN` step (on
the default bridge `docker0`) egresses through that namespace before
slirp4netns turns its packets into host sockets. So does dockerd itself:
with Docker 28 it runs inside that namespace, and it makes the fetches a
Dockerfile asks for (`ADD <url>`, git build contexts, `FROM` pulls). The
table `inet hanrel_egress` (comment `hanrel-egress v1`) has three base
chains at priority -10, ahead of Docker's own:

- `egress_fwd` (forward: containers and build steps) allows reply traffic
  on flows a container did not open itself (`ct direction reply`) and DNS
  to `10.0.2.3:53`, then checks every other packet, not only the first of
  a connection, so a connection opened while a bridge was in `@optin` is
  refused at its next packet once it is not: it rejects `@never4` (link-local, metadata,
  WireServer, loopback, `0.0.0.0/8`, the slirp4netns subnet `10.0.2.0/24`),
  rejects `@private4` from `docker0` unconditionally (build steps never opt
  in, even if `docker0` were put in `@optin`), lets bridges in `@optin`
  reach `@private4`, rejects `@private4` (RFC 1918, CGNAT, reserved, 6to4
  relay, documentation, multicast, class E) for every other bridge, and
  allows IPv6 only to global unicast `2000::/3` minus `@never6` (Teredo,
  6to4, documentation `2001:db8::/32` and `3fff::/20`). Established
  connections skip only the IPv6 checks, which never change at runtime.
- `egress_in` (input) rejects new connections from the bridges to
  listeners in the namespace itself (dockerd, the bridge gateways).
- `egress_out` (output: dockerd's own connections, which is where `ADD
  <url>`, git contexts and pulls come from) allows established traffic,
  published port flows (`ct status dnat`, see below), ICMPv6 neighbour
  discovery and MLD and IGMP reports on lo and the bridges, and DNS to
  `10.0.2.3:53`. It rejects every other connection to lo or a bridge
  (container IPs, bridge gateways, loopback listeners), `@never4`,
  `@private4`, and IPv6 outside `2000::/3` or in `@never6`. There is no
  opt-in here: a private registry or private `ADD` source for dockerd is a
  later phase's opt-in.

`daemon.json` sets `"userland-proxy": false`, so a published port is not a
docker-proxy listener in the namespace but a DNAT rule: rootlesskit's port
driver dials `127.0.0.1:<host port>` inside the namespace and Docker's nat
`OUTPUT` rule rewrites it to the container. That is the one way in from
`egress_out`, and it reaches exactly what the app's public URL reaches
(hanrel publishes every app on `127.0.0.1` only). At the filter hook the
packet still carries the pre-DNAT output interface (lo), so the rule matches
the DNAT, not the interface; only Docker's publish rules DNAT in this
namespace.

Every refusal jumps to one `deny` chain: TCP gets a reset, so the caller
fails at once (an ICMP error is a soft error to a connecting TCP socket, which
retries the SYN), everything else `icmpx admin-prohibited`. Never `drop`.
`@optin` is runtime only and is empty after every docker restart, which fails
closed; hanrel serve fills it again at its next sync, within 30 s (below). (The chains are not named `fwd` and `in`: `fwd` is an nft keyword.)

The table is loaded before dockerd starts, by a wrapper the rootless docker
service runs in place of dockerd, so a container restarted by
`unless-stopped` never runs without it. The wrapper uses `set -e`: if the
ruleset does not load, dockerd does not start and nothing deploys.

**Layer 2: a static floor on the host.** Table `inet hanrel_host_egress`
rejects, for sockets owned by uid `hanrel` (slirp4netns carrying all container
and build traffic, dockerd, hanrel serve): `169.254.0.0/16`, `168.63.129.16`,
`fd00:ec2::254`, `fe80::/10`, and new connections to the host's own
addresses except loopback (`fib daddr type local`). Replies from hanrel's
listeners to a client on a host address still pass. Private ranges and
loopback stay open here (hanrel serve proxies to `127.0.0.1`, and runtime
opt-in must pass). TCP is refused with a reset (slirp4netns passes it on to the
container as a refused connection, which fails at once; an ICMP error reaches
the container as a soft "host unreachable" and hangs until its timeout),
everything else with `icmpx admin-prohibited`.

**The limit.** Layer 1 is enforced by the uid it constrains: it stops tenant
code (containers and build steps have their own netns, no `CAP_NET_ADMIN`,
and no handle on this one), not a compromised hanrel process, which owns the
namespace and its own systemd drop-ins and could flush the table. Layer 2 is
root owned and holds even then, but only for the destinations that are never
opt-in. It is also the only layer that knows the host's own addresses: without
it a container can reach whatever listens on a public address of the host,
and an opted-in project the host's private ones.

**Layer 2 is required at boot.** A drop-in for hanrel's user manager,
`user@<uid of hanrel>.service` and no other user's, runs
`require-host-floor` as root first. If the floor is not loaded, the user
manager does not start, and with it neither rootless Docker nor any
container; `hanrel.service` needs `hanrel-egress.service` anyway. The journal
(`journalctl -u user@<uid>`) says what is missing and how to repair it. The
drop-in uses `Wants=`, not `Requires=`: systemd would otherwise stop every app
whenever `hanrel-egress.service` restarts. An update installs it on servers
that lack it, without restarting anything for it.

**Layer 2 is tested while hanrel runs.** Listing the host's tables takes
root, so hanrel serve tests what the floor does instead: it is the uid the
floor matches, so it listens on one of the host's own addresses for a moment
and dials it, for IPv4 and for IPv6 as far as the host has them
(`internal/egress/floor.go`). Refused means the floor works, on a private
address or behind NAT as well, because the rule matches every address the
host itself has. This runs with every Layer 1 check (startup, before every
build and every container start) and every 30 s. If the connection succeeds
twice, a second apart, or times out because something else filters it:

- builds, deploys and other container starts are refused, and private egress
  can be turned off but not on. For any failed egress check, Layer 1's too,
  what a team can see (the stored error of a deploy, a cron run or a database,
  the API's answer, and the GitHub check run and comment, which can be public)
  is one plain sentence. The reason and the repair are in the server's log;
- hanrel serve logs `EGRESS POLICY NOT ENFORCED` every 30 s, and
  `GET /api/network` says `"egress": "failing"` to signed in users, and the
  repair in `egressError` to the box owner only;
- running apps keep running: hanrel does not stop them by itself. An app that
  is only paused counts as running, so a request still resumes it; starting a
  stopped one goes through the check and is refused.

The test covers the rule for the host's own addresses, which is loaded and
lost together with the rest of the table. It would not notice somebody
editing single rules out of it, which takes root.

**To restore the floor:** `sudo systemctl reload-or-restart hanrel-egress`.
If `/etc/hanrel/host-egress.nft` itself is gone, first run
`sudo sh /usr/local/lib/hanrel/current/install/setup.sh --offline`.

**Other firewalls.** Ubuntu's `nftables.service` runs `flush ruleset` when it
starts, reloads and stops, which removes the floor. A drop-in for it loads
the floor again right after, without restarting anything. ufw, firewalld and
`iptables -F` touch only their own tables. The `reboot` workflow does all of
these on a running server. What is left is root running `nft flush ruleset`
or `nft -f /etc/nftables.conf` by hand: the test above notices that within
about 30 s.

**Files** (shipped in `install/egress/`, installed by the installer as root,
once):

| File | Installed at | Owner, mode |
|---|---|---|
| `egress.nft` | `/etc/hanrel/egress.nft` | root:root 0644 |
| `dockerd-egress` | `/usr/local/libexec/hanrel/dockerd-egress` | root:root 0755 |
| `hanrel-egress.conf` | `~hanrel/.config/systemd/user/docker.service.d/hanrel-egress.conf` | hanrel 0644 |
| `daemon.json` | `~hanrel/.config/docker/daemon.json` | hanrel 0644 |
| `host-egress.nft` | `/etc/hanrel/host-egress.nft`, loaded by `hanrel-egress.service` | root:root 0644 |
| `require-host-floor` | `/usr/local/libexec/hanrel/require-host-floor` | root:root 0755 |
| `../systemd/hanrel-user-floor.conf` | `/etc/systemd/system/user@<uid>.service.d/hanrel-floor.conf` | root:root 0644 |
| `../systemd/nftables-floor.conf` | `/etc/systemd/system/nftables.service.d/hanrel-floor.conf` | root:root 0644 |

What the installer does as root, once: installs the `nftables`,
`slirp4netns` and `util-linux` (`nsenter`) packages; writes the files above;
loads the host table through its own unit, `hanrel-egress.service`, which
`hanrel.service` requires and which runs at boot before hanrel's user
manager (not through `/etc/nftables.conf`: Ubuntu's starts with `flush
ruleset`, which could wipe another firewall's rules);
loads the `br_netfilter` kernel module and persists it in
`/etc/modules-load.d/hanrel.conf`. `"userland-proxy": false` needs it
(dockerd checks `/proc/sys/net/bridge/bridge-nf-call-iptables`), and rootless
dockerd cannot load a module. Without it dockerd does not start (the wrapper says why), so
nothing deploys. Kernels with `CONFIG_BRIDGE_NETFILTER=y` (Docker Desktop)
have it built in.
hanrel's own home files (drop-in, `daemon.json`) are hanrel's to edit, which
is the Layer 1 limit above.

- **`hanrel-egress.conf`** sets `DOCKERD` to the wrapper, pins the rootlesskit
  network driver to `slirp4netns` (a missing package must not silently switch
  drivers) and keeps host loopback disabled.
- **`dockerd-egress`** runs in the rootlesskit child: it enters the
  containers' network namespace (`$ROOTLESSKIT_STATE_DIR/netns` when
  rootlesskit detaches it, else its own, which is the case with Docker 28),
  loads `egress.nft`, then `exec`s dockerd.
- **`daemon.json`** sets `"dns": ["10.0.2.3"]`: on clouds the host's real
  resolver is the metadata address (GCP), WireServer (Azure) or a VPC private
  address (AWS), all blocked; `10.0.2.3` is slirp4netns's own DNS forwarder,
  which resolves through the host, and is the one hole in `10.0.0.0/8` (port
  53 only). It sets the builder entitlements `network-host: false` and
  `security-insecure: false`: hanrel never passes `--allow`, and the daemon
  refuses `RUN --network=host` even if something did (with the entitlement a
  build step would share dockerd's namespace, past Layer 1). It sets
  `"userland-proxy": false` (published ports become DNAT flows, above). It also sets
  BuildKit garbage collection (`defaultKeepStorage` 20GB), the containerd
  image store and the crun runtime. It sets `"default-address-pools":
  [{"base": "172.18.0.0/15", "size": 24}]`: every project has a bridge and
  every running preview one of its own, and Docker's default pools run out
  at about 30 networks. That is 512 `/24`s inside `172.16.0.0/12`,
  which `@private4` already covers, so the table needs no change.

- **`hanrel-egress.conf`** also sets
  `DOCKERD_ROOTLESS_ROOTLESSKIT_DETACH_NETNS=false`. Docker 29 detaches the
  network namespace by default, which leaves dockerd outside the namespace
  the table is loaded into, so its own fetches would skip `egress_out`.
  Docker 28 ignores the variable (it never detaches).

**hanrel serve fails closed.** hanrel serve gets **no new capability** for
this. To check the table and manage `@optin` it execs `nsenter` and
`/usr/sbin/nft` (separate args, no shell, environment `PATH` only) as uid
`hanrel` to enter its own rootless user and network namespaces, where it holds
`CAP_NET_ADMIN` over that namespace only (`internal/egress`). It reads
`$XDG_RUNTIME_DIR/dockerd-rootless/child_pid` (and `netns` when rootlesskit
detaches it) and `$XDG_RUNTIME_DIR/docker.pid`, and stats the
`/proc/<pid>/ns/net` of the rootlesskit child and of dockerd. On Linux with a
rootless daemon it requires that dockerd is in the namespace that holds the
table, and that `table inet hanrel_egress` there equals the ruleset
`egress.nft` loads (its `nft -j` listing is embedded in the binary,
`internal/egress/egress-table.json`), ignoring only handles, counter values
and the members of `@optin`. A flushed table (chains still there, all policy
accept, no rules), a dropped or changed rule, or a dropped set element fails
the check like a missing table. It checks this once at startup and refuses to start
without it, then again before every build and every container start
(deploys, rollbacks, restoring live deploys after a restart). A missing table
(a docker restart outside the wrapper, a flush) fails the build or deploy
with a plain `Deploys are paused` sentence, starts nothing, and leaves the live
deploy serving. Running containers keep running; `systemctl --user restart
docker` reloads the table through the wrapper. On a rootful daemon
(`--allow-rootful`, CI only) and on dev Macs serve does not check it and logs
`INSECURE EGRESS`.

**Private egress opt-in.** Right after each check (startup, every build,
every container start, every opt-in toggle, and every 30 s, which refills
`@optin` after a docker restart) hanrel serve syncs `@optin` to the bridges of the
projects that opted in (`hanrel project set NAME --private-egress=true`):
the interface of the project network `hanrel-<name>`, `br-` plus the first
12 hex of its Docker network ID (each network inspect limited to 30 s; a
project whose inspect fails is logged and left out, so its opt-in stays off
while the sync goes on for the rest). It adds and removes only names matching
`^br-[0-9a-f]{12}$`, one `nft add element` or `nft destroy element` per
name (both idempotent; `destroy` needs nft 1.0.8 and Linux 6.3, which
Ubuntu 24.04 has), with the same `nsenter` and `nft` exec as the check, and
one sync at a time; it never touches
any other set, chain or rule. The check refuses a table whose `@optin`
holds anything else (`docker0`, a wildcard), so a member hanrel would never
add fails closed. `docker0` could not open private ranges anyway: build
steps on it are rejected before the `@optin` rule. A toggle syncs before
the API answers, so an opt-out cuts the project's running containers off at
once, including connections they opened while opted in (a connection pool
to a private database): the next packet a container sends on one is
refused, TCP with a reset. If that sync fails the API says the setting is saved but not applied,
and it applies at the next successful sync.

**Previews never get private egress.** The containers of
each preview run on a bridge of their own, `hanrel-<name>_pv_<preview id>`,
never on the production network `hanrel-<name>` or another preview's. It is
removed with the preview's last container. The sync only ever adds production networks to
`@optin`, and the `_` keeps a preview network name from equalling any
project's production network (project names have no `_`), so preview
containers always get the default deny for private ranges, whatever the
project's opt-in. Preview builds never run in the team builder: same repo
branches use the project's preview builder, fork pull requests a throwaway
one per deploy.

## Outbound network

- **Builds, user containers and the daemon's own build fetches** (`ADD
  <url>`, git contexts, image pulls) reach the public internet and DNS
  through slirp4netns (`10.0.2.3:53`). Blocked for all of them: cloud
  metadata and all of `169.254.0.0/16`, Azure WireServer, loopback, the
  host's own addresses, the slirp4netns subnet, every private, shared,
  reserved, documentation, multicast and class E IPv4 range, and IPv6
  outside global unicast (plus Teredo, 6to4 and documentation). Inside the
  rootless namespace, containers and build steps cannot open connections
  to the bridge gateways or other listeners there, and the daemon's fetches
  cannot reach container IPs, bridge gateways or loopback listeners.
  Allowed on purpose: container to container traffic, which Docker's own
  network isolation governs (same project bridge only); a runtime project
  in `@optin` reaching private ranges (never metadata, never the host); and
  a daemon fetch to `127.0.0.1:<published port>`, which reaches the same
  app as its public URL. See Egress policy above.
- **Git hosts** over `https://` only (ssh is refused, see Build checkouts),
  to clone project repos. Hosts must resolve to public IPs: private,
  loopback, link-local and metadata addresses (such as `169.254.169.254`)
  are blocked, and git is pinned to the checked address.
- **GitHub sign in** (`github.com/login/oauth/access_token` and
  `api.github.com/user`) when a user signs in with GitHub or links an
  account. The user token is read once and dropped.
- **The GitHub API** (`api.github.com`) once a GitHub App is set up: App
  JWT calls (installation tokens, installations), and installation token
  calls for branches, pull requests, check runs, PR comments and
  collaborator permissions. The repo picker mints one token per listing that
  covers a whole installation but can read metadata only; every other token
  names a single repo. See The GitHub App below.
- **The ACME CA** (Let's Encrypt) when `--tls` is on, to issue certificates.
  On-demand issuance is default deny: only hosts with a live deployment get
  one (or the API host), and never a preview host. Production and API hosts
  under a wildcard use their own certificate only while no wildcard is
  available. A custom domain gets one only after its project proved control
  of it with a TXT record at `_hanrel.<host>`, and at most one project on
  the box holds a host.
- **DNS** through the host's resolver, for `_hanrel.<host>` TXT lookups when
  a project verifies a custom domain or someone who can read the project
  checks on it, and for the addresses of the project's own host and of its
  verified domains. A custom domain's addresses are never looked up before
  its owner is proven, and are never told, only whether they are the box's:
  the resolver may know internal names. Names are looked up fully
  qualified, so the host's search domains cannot answer for them.
- **The Cloudflare API** (`api.cloudflare.com`) when a DNS provider is set,
  to create and delete `_acme-challenge` TXT records. See The Cloudflare DNS
  token below.
- **Container registries** (Docker Hub and any registry a project's
  Dockerfile pulls from) on public addresses, via the rootless Docker daemon.

Inbound, hanrel listens on 80 and 443 for the proxy, and the API binds
loopback (`127.0.0.1:7070`) by default. A non-loopback API address requires
`--tls`. With `--tls` the proxy also answers `https://api.<base-domain>`
with the API, so whoever reaches port 443 reaches the API: every route needs
a token (or a webhook signature) and failed attempts are rate limited per
address. Port 80 only redirects there, so no token crosses the network in
the clear, and without `--tls` the proxy does not serve the API at all.
GitHub webhooks arrive at `POST /api/github/webhook` on that host;
`--internal` and `--github-poll` need no inbound path from GitHub (hanrel
polls instead). `hanrel detect-mode`, run once by the installer, asks Let's
Encrypt's staging CA to connect to port 443.

## The Cloudflare DNS token

With `hanrel dns set cloudflare`, hanrel holds a Cloudflare API token to
obtain the `*.<base-domain>` (and `*.<preview-domain>`) wildcard
certificates by ACME DNS-01.

- **Scope:** create it with Zone, DNS, Edit on the one zone holding the base
  domain (plus the preview domain's zone if that is a separate zone), and no
  other permission. Add a custom domain's zone only if that domain should
  use DNS-01. hanrel only creates and deletes `_acme-challenge` TXT
  records with it, through `github.com/libdns/cloudflare`, while a wildcard
  is issued or renewed.
- **At rest:** sealed with AES-256-GCM under `master.key` in the `settings`
  table, like env values. The CLI reads it from stdin, never argv.
- **Set on the box:** `hanrel dns set cloudflare --data DIR` writes it to the
  database directly, as the database's owner only, audited with actor
  `local`. Internal mode needs this: without a token it has no certificate
  for the API.
- **Never shown:** the API never returns it, the audit entry
  (`settings:dns`) records only the provider, and errors from the DNS
  provider have it replaced with `[redacted]` before certmagic logs them.
  serve adds it to the log redactor at startup.
- **Who:** only the box owner (an unscoped default team token with
  `settings:admin`) can set it; anyone else gets 404.
- **Changes** apply at the next `hanrel serve` start.
- What a leaked token can do: edit DNS in that zone, so it could point the
  base domain anywhere. Revoke it in Cloudflare and set a new one.

## The GitHub App

`hanrel github setup` creates one GitHub App per box from a manifest. The
server, never the CLI, exchanges GitHub's one time code for the App's
credentials.

- **What is held:** the App's RSA private key (at least 2048 bits), its
  webhook secret and its client secret. All three are sealed with
  AES-256-GCM under `master.key` in the `github_app` table, never returned
  by the API, never logged. The webhook receiver reads only the App id and
  the webhook secret, so a webhook never decrypts the private key.
- **App JWTs:** RS256, signed with `crypto/rsa` (no JWT library), issued a
  minute back for clock drift and valid 9 minutes. Used only to mint
  installation tokens and read installations.
- **Installation tokens:** narrowed to one repo and the one permission the
  call needs (`contents: read` to fetch, `pull_requests:
  read` or `write`, `checks: write`, `metadata: read`), kept in memory only
  and refreshed 5 minutes before GitHub's 1 hour expiry. A token is only
  sent to the GitHub API base URL, or to git as described in Build
  checkouts. Tokens are minted only for the installation stored on the
  project's GitHub link. A signed repo event (webhook, or the same event
  synthesized by polling) can move that link to the installation it names
  only when that installation is assigned to the project's team (a repo
  moved between installations, or renamed); the link then follows, but the
  event is acted on only if the installation is not suspended. An event
  naming any other installation leaves the link alone and is dropped. A
  suspended installation's tokens are not used until it is unsuspended.
- **Webhooks:** each delivery is authenticated before anything is parsed:
  `X-Hub-Signature-256` (HMAC-SHA256 with the webhook secret, compared with
  `hmac.Equal`), unsigned or SHA-1 only deliveries refused, the App id in
  `X-GitHub-Hook-Installation-Target-ID` checked, bodies capped at 5 MiB and
  read within 30 s, at most 8 bodies over 64 KiB held at once (more get
  503), delivery ids deduplicated (kept 30 days). Failed
  signatures count against the per-IP auth limiter, which only ever refuses
  further failed signatures: GitHub sends every customer's webhooks from
  shared IPs, so a validly signed delivery is never rate limited. A pushed
  commit is checked against the branch head before it deploys, so a
  replayed delivery never redeploys an old commit.
- **Who:** only the box owner (an unscoped default team token with
  `settings:admin`) can create the App or assign installations to teams.
  Linking a repo needs `projects:update` and an installation assigned to the
  token's team.
- **Fork code:** fork pull requests build only after a maintainer approves
  the exact commit (a token with `previews:approve`, or a GitHub
  collaborator with write, maintain or admin, asked from GitHub at click
  time), in a throwaway builder, with no env unless the project opts in.
- What a leaked private key can do: act as the App on every installation
  (read the repos it covers, write check runs and PR comments). Revoke the
  key in the App's GitHub settings. A box holds one App and
  `hanrel github setup` refuses a second one, so there is no in place key
  rotation yet.

## What hanrel never does

- No sudo, no root. hanrel itself ships and uses no setuid helpers (the
  rootless Docker prerequisites above are the host's, not hanrel's).
- No host-network containers. User containers never use `--network host`.
- No Docker socket inside containers. The socket is never mounted into a user
  container.
- No privileged containers, and no capabilities back: not for user workloads,
  and not for managed databases (see that section).
- No shell commands built from strings. Subprocesses use `exec.Command` with
  separate args. Docker is driven through its API for runtime control
  (containers, networks, images, logs); builds run `docker buildx` via
  `exec.Command` with separate args.
