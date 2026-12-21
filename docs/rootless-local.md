# Rootless tests locally

`scripts/rootless-local.sh` runs any `go test -c` binary the way the CI
`rootless` job does: as user `hanrel` against rootless Docker on Ubuntu 24.04,
set up by the unchanged `.github/scripts/rootless-setup.sh`.

```sh
# build for the box's arch (arm64 on Apple silicon, amd64 elsewhere)
GOOS=linux GOARCH=arm64 go test -c -tags rootless -o /tmp/build.test ./internal/build/
# run it: <pkg-dir> is copied in as the cwd (for testdata), args go to the binary
scripts/rootless-local.sh run internal/build /tmp/build.test -test.v -test.run TestRailpackGate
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
- The kernel has `ip_tables` built in but no `modules.builtin`; the harness
  writes that file (only when `/proc/config.gz` says `CONFIG_IP_NF_IPTABLES=y`)
  so `dockerd-rootless-setuptool.sh` accepts it.
- The box is nested: hanrel's rootless Docker runs inside a privileged
  container, and its slirp4netns egress goes through Docker Desktop's network.
- The runner's `/etc/environment` XDG leak does not exist here; the setup
  script's workaround is harmless.
- Arch is the Mac's (arm64), CI is amd64.
