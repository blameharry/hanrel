# Phase 8: networking and install

Spec: `docs/superpowers/specs/2026-12-21-hanrel-design.md` (Networking, Security). Rules: `SECURITY-RULES.md`. The DNS-01 wildcard already shipped in Phase 3.

## Pull requests, in order (stacked)

1. **Bootstrap token.** `serve` never prints a token. `hanrel token bootstrap --data DIR`, run as the hanrel user, creates one and prints it once.
2. **Custom domains.** `domains` table, add / verify / list / remove (API and CLI), TXT ownership proof, router aliases, HTTP-01 or DNS-01 per domain.
3. **Internal mode.** `serve --internal` (DNS-01 only, GitHub polling), the API served on `api.<base-domain>` through the proxy, `GET /api/network`, `hanrel detect-mode` for the installer.
4. **Installer.** `scripts/build-release.sh`, `install/install.sh` (download and verify), `install/setup.sh` (configure the box), the systemd unit, a CI job on clean amd64 and arm64 runners.
5. **Self-update.** `sudo hanrel update`: verify, snapshot, switch, health check, revert. CI proves a failing update reverts.
6. **Release workflow.** Tag driven, keyless cosign, checksums, SBOMs. Manual runs build and verify everything and publish nothing.

## Decisions (and the cost if wrong)

- **Bootstrap: the command, not a 0600 file.** The design says the token is never written to disk; a file breaks that until someone deletes it, and a crash between write and delete leaves an admin credential in every backup of the data directory. The command writes nothing, only the database owner can run it, and it is also the recovery path when every token has expired, with no restart. Cost: one extra command for people who run `serve` by hand.
- **A pending domain claim blocks nobody; a verified one is exclusive.** Otherwise anyone could squat a name by adding it. Cost: a domain that changes owner stays with its old project until that project removes it.
- **Ownership proof is a TXT record at `_hanrel.<host>`** with a random value per project and host. A record pointing at the box is not proof: every tenant's domains point at the same box.
- **Names at or under the base and preview domains cannot be custom domains.** They are hanrel's own namespace. Cost: no app on the bare base domain yet.
- **A custom host is a router alias of the project's production host,** so deploys, rollbacks and restarts need no change, and Phase 4 can point an alias at a service host.
- **HTTP-01 certificates are issued on the first request** (which shows the name points here); DNS-01 ones right after verification. DNS-01 for a custom domain needs the box's DNS token to cover its zone; no CNAME delegation yet.
- **Reachability is detected with a Let's Encrypt staging order** for `api.<base-domain>` by TLS-ALPN-01: an outside party must connect to port 443, the path a webhook takes, and no other service learns about the box. Cost: needs DNS in place at install; otherwise the answer is internal, and `--mode` overrides it.
- **With `--tls` the API is served on `api.<base-domain>:443`.** Webhooks were already configured to go there but nothing answered. Cost: the API is exposed wherever 443 is; it is token authenticated, rate limited and HTTPS only.
- **Self-update runs as root, by an admin (`sudo hanrel update`), never triggered by `hanrel serve`.** A one-click update from the dashboard would let the unprivileged daemon start a root process, a new privilege that needs Harshit's yes.
- **cosign keyless, run as a pinned binary** rather than linking sigstore into hanrel. Keyless needs no repository secret, and the certificate names the exact workflow and tag, so an old release cannot pose as a new one. Cost: the box keeps a cosign binary.
- **systemd `Type=notify` is the health check.** `serve` reports ready only after its own checks (runtime, egress, restored apps, API and proxy answering), so `systemctl restart` fails exactly when the new version is unhealthy.
- **Reverting restores the database snapshot** taken with the service stopped, because an old binary may not read a newer schema. The failed version's database is kept beside it, so no audit entry is lost.

## Needs a go-ahead, so not done here

- The first tag. Until then `install.sh` has nothing to download.
- Updates started from the dashboard (see above).

## Still untested, and how to test it without publishing

In order of value. "To confirm" marks what was not checked when this was written.

### 1. A reboot after install (most valuable)

Never run. Install, updates and reverts are tested, but always on a host that stays up, and boot is where the parts that only exist to survive a reboot matter: `hanrel-egress.service` ordered before hanrel's user manager, `br_netfilter` from `/etc/modules-load.d`, the AppArmor profile, lingering, and `hanrel.service` retrying until rootless Docker is up. A mistake there means every customer box comes back without its apps, or with them running before the egress floor is loaded.

A CI job cannot reboot its own runner, so the installed system has to be a VM:

- **In CI, x86_64:** boot Ubuntu's 24.04 cloud image (pinned by sha256) with QEMU inside the job, set up through cloud-init. Copy in a release from `sign-test-release.sh`, run the installer and `installer-test.sh`, `systemctl reboot`, wait for ssh, run the checks below. To confirm first: that `/dev/kvm` is usable on `ubuntu-24.04` runners (a one line job). Without it QEMU emulates, which is probably too slow. arm64 would stay untested here.
- **On a Mac, arm64:** the same script against a local VM (Lima, for example), with Ubuntu's own kernel and AppArmor. Good for a first run and for debugging, not a gate.
- **Not enough:** restarting a systemd container. It shares the host's kernel, so modules, AppArmor and the early boot order are not exercised.

After the reboot, with no login and nobody touching the box:

1. `/proc/sys/kernel/random/boot_id` changed (it really rebooted).
2. `hanrel` and `hanrel-egress` are active, and the journal of this boot has no "ordering cycle".
3. The app deployed before the reboot answers through the proxy within 3 minutes.
4. The host table `inet hanrel_host_egress` is loaded, and was loaded before `user@<uid>` started (compare `ActiveEnterTimestampMonotonic`).
5. A container still cannot reach a private address, and an opted in project can (the opt-in set is empty after a Docker restart and serve has to refill it).
6. The admin token from before still works, and the rootful Docker daemon is still off.

Then the same with `ufw` enabled and with `nftables.service` enabled, whose default config flushes every table: the reason the floor has a unit of its own.

The same VM can test a **power cut during an update**, which the README says is not reverted: kill the VM at each step of the switch and record what boots. That needs a decision only if the result is worse than "the new version starts".

### 2. DNS-01 for a custom domain

HTTP-01 issuance for a custom domain and TLS-ALPN-01 detection run against Pebble in the `acme` job. The DNS-01 path does not; unit tests only show when it is and is not asked for a certificate.

- **Offline, in the `acme` job:** Pebble as now, plus a small DNS server in the test that answers SOA and TXT from memory, and a fake `certmagic.DNSProvider` that writes to that memory. `proxy.Config.DNS` already takes any provider. One change is needed: certmagic looks up the zone and the propagation through the system's resolvers, so `proxy.Config` must be able to pass `DNSManager.Resolvers`, for tests only. Check that `ManageDNS` gets a certificate, that the handshake serves it, that the TXT record is gone afterwards, that no HTTP-01 or TLS-ALPN-01 challenge was tried, and the wildcard in the same run, which has never been issued in a test either.
- **What that leaves:** Cloudflare's real API. That takes a real zone, a token limited to it and Let's Encrypt's staging CA (`serve.Options.CA`). It publishes nothing but touches real DNS, so it needs Harshit's go-ahead and a token made for it.

### 3. Keyless signing, publishing, and installing from GitHub

Three separate gaps. Dry runs sign with a throwaway key, stop before **publish**, and install with `--from DIR`:

- **Signing:** the `sign` job's OIDC token, Fulcio and Rekor. Sigstore has a public staging instance for this: a manual job with `id-token: write` could sign there and verify with the staging trust root. The identity would name a branch, not a tag, so it shows that the flow and the flags work, not that `install.sh` accepts the result. To confirm: the pinned cosign's flags for staging. It writes an entry to a public test log.
- **Publishing:** the `gh release create` and `edit` calls, only in a throwaway repository, which has to be created and so needs a go-ahead.
- **Downloading:** `install.sh` without `--from`, and finding the latest version. Nothing here tests it before a release exists.

The first tag is the only complete test, and it is built to fail safely: if signing is wrong, **try** fails and nothing is published. So make it a pre-release, `v0.1.0-rc.1`: `latest` skips it, but `install.sh --version v0.1.0-rc.1` and then an update to `rc.2` cover all three gaps for real. The cost: release tags cannot be deleted, and each one is in Sigstore's public log for good.

### 4. Detection against the real staging CA

`detect-mode` is tested against Pebble only. It needs a machine on the internet with a real DNS name: run it once with port 443 open and once with it blocked in the cloud firewall. Let's Encrypt's staging CA publishes nothing that browsers trust. Needs a VM and a DNS record, so a go-ahead; the first real install covers half of it.
