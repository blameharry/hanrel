#!/bin/bash
# CI only: run a command as user hanrel against its rootless Docker (after
# rootless-setup.sh), with a clean environment plus the egress fixtures.
#   as-hanrel.sh DIR [KEY=VALUE...] COMMAND [ARGS...]
# hanrel cannot read the runner's checkout, so DIR is a world readable copy.
set -euo pipefail
cd "$1"
shift
uid=$(id -u hanrel)
# One KEY=VALUE per line; mapfile keeps each line one argument whatever it holds.
mapfile -t ci_env </etc/hanrel-ci.env
exec sudo -u hanrel env -i HOME=/home/hanrel XDG_RUNTIME_DIR="/run/user/$uid" DOCKER_HOST="unix:///run/user/$uid/docker.sock" PATH="$PATH" "${ci_env[@]}" "$@"
