#!/bin/sh
# CI only (job rootless): turn the ubuntu-24.04 runner into the reference
# box: rootful Docker off, rootless Docker running as system user hanrel.
# Run with sudo. Tests then run as hanrel, never as the runner uid.
set -eu
[ "$(id -u)" = 0 ] || { echo "run with sudo" >&2; exit 1; }
repo=$(cd "$(dirname "$0")/../.." && pwd)
export DEBIAN_FRONTEND=noninteractive
# A stalled mirror once hung apt-get update for 14 min; fail fast and retry.
printf 'Acquire::Retries "5";\nAcquire::http::Timeout "30";\nAcquire::https::Timeout "30";\n' >/etc/apt/apt.conf.d/80hanrel-ci-timeouts

ver=$(dpkg-query -W -f '${Version}' docker-ce)
echo "docker-ce $ver"
if ! command -v dockerd-rootless-setuptool.sh >/dev/null && ! [ -e /etc/apt/sources.list.d/docker.list ]; then
	# The runner has docker-ce but not Docker's apt repo. apt checks the
	# repo signature; the key is checked against Docker's fingerprint.
	install -d -m 0755 /etc/apt/keyrings
	curl -fsSL -o /etc/apt/keyrings/docker.asc https://download.docker.com/linux/ubuntu/gpg
	gpg --show-keys --with-colons /etc/apt/keyrings/docker.asc | grep -q '^fpr:::::::::9DC858229FC7DD38854AE2D88D81803C0EBFCD88:$'
	. /etc/os-release
	echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu $VERSION_CODENAME stable" >/etc/apt/sources.list.d/docker.list
fi
apt-get update -q
apt-get install -y -q uidmap slirp4netns nftables
if ! command -v dockerd-rootless-setuptool.sh >/dev/null; then
	apt-get install -y -q "docker-ce-rootless-extras=$ver"
fi
"$repo/.github/scripts/install-crun.sh"

systemctl disable --now docker.service docker.socket

install -m 0644 "$repo/install/rootless/apparmor-rootlesskit" /etc/apparmor.d/usr.bin.rootlesskit
apparmor_parser -r /etc/apparmor.d/usr.bin.rootlesskit

if ! id hanrel >/dev/null 2>&1; then
	useradd --system --create-home --home-dir /home/hanrel --shell /usr/sbin/nologin hanrel
fi
grep -q '^hanrel:' /etc/subuid || usermod --add-subuids 231072-296607 hanrel
grep -q '^hanrel:' /etc/subgid || usermod --add-subgids 231072-296607 hanrel
uid=$(id -u hanrel)
loginctl enable-linger hanrel
i=0
until [ -S "/run/user/$uid/bus" ]; do
	i=$((i + 1))
	[ "$i" -le 30 ] || { echo "user session for hanrel did not start" >&2; exit 1; }
	sleep 1
done

as_hanrel() {
	(cd /home/hanrel && sudo -u hanrel env -i HOME=/home/hanrel XDG_RUNTIME_DIR="/run/user/$uid" \
		DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" PATH=/usr/bin:/bin:/usr/sbin:/sbin "$@")
}
# The runner's /etc/environment names the runner's XDG dirs, and PAM hands
# them to every user manager. hanrel's docker.service gets its own.
grep '^XDG' /etc/environment || true
dropin=/home/hanrel/.config/systemd/user/docker.service.d
as_hanrel mkdir -p "$dropin"
printf '[Service]\nEnvironment=XDG_RUNTIME_DIR=/run/user/%s XDG_CONFIG_HOME=/home/hanrel/.config XDG_DATA_HOME=/home/hanrel/.local/share\n' "$uid" |
	as_hanrel tee "$dropin/10-xdg.conf"

# On failure, show why: the user journal is readable by root only.
trap '[ $? -eq 0 ] || journalctl --no-pager -n 80 _UID="$uid"' EXIT
as_hanrel dockerd-rootless-setuptool.sh install

conf=/home/hanrel/.config/docker/daemon.json
as_hanrel mkdir -p /home/hanrel/.config/docker
# containerd-snapshotter: the railpack frontend uses BuildKit MergeOp, which
# dockerd enables only with the containerd image store (default from Docker
# 29, opt in on 28).
printf '{"features": {"containerd-snapshotter": true}, "runtimes": {"crun": {"path": "%s"}}}\n' /usr/local/bin/crun | as_hanrel tee "$conf" >/dev/null
as_hanrel systemctl --user restart docker

export_host="DOCKER_HOST=unix:///run/user/$uid/docker.sock"
as_hanrel env "$export_host" docker info --format '{{json .SecurityOptions}}' | tee /dev/stderr | grep -q 'name=rootless'
as_hanrel env "$export_host" docker info --format '{{json .Runtimes}}' | grep -q '"crun"'
as_hanrel env "$export_host" docker info --format '{{json .DriverStatus}}' | tee /dev/stderr | grep -q 'io.containerd.snapshotter'
echo "rootless docker up as hanrel (uid $uid)"
