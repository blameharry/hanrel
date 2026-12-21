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
```

The bounding set limits the process to this one capability. `PrivateTmp=true`
gives hanrel its own `/tmp`, invisible to unprivileged host processes (see
build checkouts below).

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
limits of 1 CPU, 1 GiB memory and 512 PIDs. `crun` is used when the daemon has
it registered.

On Linux, `hanrel serve` refuses to start against a rootful daemon. The
`--allow-rootful` flag overrides this and exists for CI only: GitHub's
`ubuntu-24.04` runners ship a rootful Docker. The `integration` job in
`.github/workflows/ci.yml` runs the e2e test, which starts the real serve
path in process (`serve.Run`, the function `hanrel serve` calls) with
`AllowRootful` set, the option `--allow-rootful` sets. Nothing else sets it.
Never pass `--allow-rootful` on a real host.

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

- the SQLite database (mode 0600): projects, deploys, sealed env values,
  token hashes, and the append-only audit log
- the 32-byte AES-256-GCM key file (mode 0600). hanrel refuses to load it if
  it is group or world accessible. It never goes in the database or the repo.
  It is created only while the database holds no sealed values; if it goes
  missing later, `serve` refuses to start until it is restored from backup.
- `certs/` (0700): ACME account and TLS certificates managed by certmagic
- `logs/` (0700): build logs (0600), with known secret values redacted

## Build checkouts

Each build clones the project repo into a fresh temporary directory. Under the
systemd unit above that is hanrel's private `/tmp` (`PrivateTmp=true`), not the
host's shared `/tmp`. The checkout is removed after each build.

Besides the data directory and these build checkouts, hanrel writes nowhere
else on the host except what Docker itself stores for the `hanrel` user.

## Outbound network

- **Git hosts** over `https://` only in Phase 1 (`ssh` arrives with per-project
  deploy keys in Phase 3), to clone project repos. Hosts must resolve to
  public IPs: private, loopback, link-local and metadata addresses (such as
  `169.254.169.254`) are blocked, and git is pinned to the checked address.
- **The ACME CA** (Let's Encrypt) when `--tls` is on, to issue certificates.
  On-demand issuance is default deny: only hosts with a live deployment get one.
- **Container registries** (Docker Hub and any registry a project's
  Dockerfile pulls from), via the rootless Docker daemon.

Inbound, hanrel listens on 80 and 443 for the proxy, and the API binds
loopback (`127.0.0.1:7070`) by default. A non-loopback API address requires
`--tls`.

## What hanrel never does

- No sudo, no root. hanrel itself ships and uses no setuid helpers (the
  rootless Docker prerequisites above are the host's, not hanrel's).
- No host-network containers. User containers never use `--network host`.
- No Docker socket inside containers. The socket is never mounted into a user
  container.
- No privileged containers. User workloads get no capabilities back; managed
  Postgres and Redis (later phases) add back only what their images need.
- No shell commands built from strings. Subprocesses use `exec.Command` with
  separate args. Docker is driven through its API for runtime control
  (containers, networks, images, logs); builds run `docker buildx` via
  `exec.Command` with separate args.
