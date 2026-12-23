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

"To confirm" marks what was not checked when this was written.

### Tested since this list was first written

- **A reboot after install:** workflow `reboot`, a real VM (Ubuntu's cloud image and kernel under QEMU with KVM, x86_64). A clean reboot, and a power cut with `ufw` and `nftables.service` enabled, both bring back the app, its disk and both egress layers with nobody logging in; the first run served the app about 12 s after boot. Without the egress table neither Docker, nor a container, nor hanrel starts. Not covered: arm64, whose runners were not checked for KVM.
- **DNS-01:** the `acme` job issues the wildcard and a custom domain against Pebble with an in-memory DNS server. Not covered: Cloudflare's real API, which takes a real zone, a token limited to it and Let's Encrypt's staging CA (`serve.Options.CA`), so a go-ahead.

**Found by the reboot test, and fixed:** without the host egress floor (Layer 2) hanrel stayed down, but rootless Docker started and brought the app containers back behind Layer 1 alone. hanrel's user manager now requires the floor at boot. A floor lost later is noticed by testing what it does, before every build and container start and every 30 s (docs/privileges.md).

### 1. A power cut during an update

The README says it is not reverted. The VM of the `reboot` workflow can kill itself at each step of the switch and record what boots. It needs a decision only if the result is worse than "the new version starts".

### 2. Keyless signing, publishing, and installing from GitHub

Three separate gaps. Dry runs sign with a throwaway key, stop before **publish**, and install with `--from DIR`:

- **Signing:** the `sign` job's OIDC token, Fulcio and Rekor. Sigstore has a public staging instance for this: a manual job with `id-token: write` could sign there and verify with the staging trust root. The identity would name a branch, not a tag, so it shows that the flow and the flags work, not that `install.sh` accepts the result. To confirm: the pinned cosign's flags for staging. It writes an entry to a public test log.
- **Publishing:** the `gh release create` and `edit` calls, only in a throwaway repository, which has to be created and so needs a go-ahead.
- **Downloading:** `install.sh` without `--from`, and finding the latest version. Nothing here tests it before a release exists.

The first tag is the only complete test, and it is built to fail safely: if signing is wrong, **try** fails and nothing is published. So make it a pre-release, `v0.1.0-rc.1`: `latest` skips it, but `install.sh --version v0.1.0-rc.1` and then an update to `rc.2` cover all three gaps for real. The cost: release tags cannot be deleted, and each one is in Sigstore's public log for good.

### 3. Detection against the real staging CA

`detect-mode` is tested against Pebble only. It needs a machine on the internet with a real DNS name: run it once with port 443 open and once with it blocked in the cloud firewall. Let's Encrypt's staging CA publishes nothing that browsers trust. Needs a VM and a DNS record, so a go-ahead; the first real install covers half of it.
