#!/bin/sh
# CI only: take the runner's own Docker away, so the installer meets a host
# like a fresh VM. Run with sudo.
set -eu
systemctl disable --now docker.service docker.socket containerd.service
apt-get purge -y -q 'docker-ce*' docker-buildx-plugin docker-compose-plugin containerd.io
ip link del docker0 2>/dev/null || true
if command -v docker; then echo "docker is still here" >&2; exit 1; fi
