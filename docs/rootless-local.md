# Rootless tests locally

`scripts/rootless-local.sh` runs any `go test -c` binary the way the CI
`rootless-part` jobs do: as user `hanrel` against rootless Docker on Ubuntu 24.04,
set up by the unchanged `.github/scripts/rootless-setup.sh`.

```sh
# build for the box's arch (arm64 on Apple silicon, amd64 elsewhere)
GOOS=linux GOARCH=arm64 go test -c -tags rootless -o /tmp/build.test ./internal/build/
# run it: <pkg-dir> is copied in as the cwd (for testdata), args go to the binary
scripts/rootless-local.sh run internal/build /tmp/build.test -test.v -test.run TestRailpackGate
# what the CI rootless-part jobs run between them: every rootless build test, then egress and every e2e flow
scripts/rootless-local.sh run internal/build /tmp/build.test -test.v -test.timeout 18m
GOOS=linux GOARCH=arm64 go test -c -tags rootless,integration -o /tmp/e2e.test ./test/e2e
scripts/rootless-local.sh run test/e2e /tmp/e2e.test -test.v -test.timeout 20m
scripts/rootless-local.sh shell   # root shell in the box
scripts/rootless-local.sh down    # remove the box and its /home volume
```

The box is a privileged `ubuntu:24.04` container (pinned by digest) with
systemd as PID 1 on the local Docker (context `default` unless
`DOCKER_CONTEXT` is set). The first `run` builds it, installs docker-ce
5:28.0.4 (the runner's version) and runs the setup script, about 2 minutes.
Later runs reuse it. The repo is mounted read only at `/repo`; `/home` is a
volume so hanrel's dockerd stores images on ext4, not overlay on overlay.

## What differs from CI

- Kernel: Docker Desktop's LinuxKit kernel, not the Azure Ubuntu kernel.
  It has no AppArmor and no `apparmor_restrict_unprivileged_userns`, so the
  box's `apparmor_parser` is a shim that skips loading the rootlesskit
  profile. The profile itself is only exercised in CI.
- The kernel has `ip_tables` and `nf_tables` built in but no `modules.builtin`; the harness
  writes that file (only when `/proc/config.gz` says `CONFIG_IP_NF_IPTABLES=y`)
  so `dockerd-rootless-setuptool.sh` accepts it.
- The box is nested: hanrel's rootless Docker runs inside a privileged
  container, and its slirp4netns egress goes through Docker Desktop's network.
- The runner's `/etc/environment` XDG leak does not exist here; the setup
  script's workaround is harmless.
- Arch is the Mac's (arm64), CI is amd64.
- No cloud metadata endpoint: the setup script's metadata positive control
  is skipped (it logs why); the egress tests still require 169.254.169.254
  to be rejected fast from containers and builds. The egress fixtures
  (`EGRESS_PRIVATE_IP` and friends, in `/etc/hanrel-ci.env`) are passed to
  every `run`.
- Docker 28's `dockerd-rootless.sh` does not detach the network namespace,
  so dockerd itself runs in the rootlesskit netns, here and in CI.
