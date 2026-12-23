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
# git and python3 are on the runner already; the local box needs them for
# the e2e tests (git) and the egress fixtures (python3).
apt-get install -y -q uidmap slirp4netns nftables git python3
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

# Egress policy, exactly as the installer ships it (docs/privileges.md):
# Layer 1 wrapper and ruleset root owned, Layer 2 host floor loaded now.
install -D -o root -g root -m 0644 "$repo/install/egress/egress.nft" /etc/hanrel/egress.nft
install -D -o root -g root -m 0755 "$repo/install/egress/dockerd-egress" /usr/local/libexec/hanrel/dockerd-egress
install -D -o root -g root -m 0644 "$repo/install/egress/host-egress.nft" /etc/hanrel/host-egress.nft
nft -f /etc/hanrel/host-egress.nft
# daemon.json sets userland-proxy false, which needs br_netfilter: dockerd
# refuses to start without /proc/sys/net/bridge. Rootless dockerd cannot
# load a module, so root loads it now and at every boot. (Built into
# Docker Desktop's kernel, so the local box already has the sysctls.)
[ -e /proc/sys/net/bridge/bridge-nf-call-iptables ] || modprobe br_netfilter
echo br_netfilter >/etc/modules-load.d/hanrel.conf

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

# Before the first start: the egress drop-in and daemon.json (dns 10.0.2.3,
# no network.host entitlement, containerd image store, crun).
as_hanrel tee "$dropin/hanrel-egress.conf" <"$repo/install/egress/hanrel-egress.conf" >/dev/null
as_hanrel mkdir -p /home/hanrel/.config/docker
as_hanrel tee /home/hanrel/.config/docker/daemon.json <"$repo/install/egress/daemon.json" >/dev/null
as_hanrel systemctl --user daemon-reload

# On failure, show why: the user journal is readable by root only.
trap '[ $? -eq 0 ] || journalctl --no-pager -n 80 _UID="$uid"' EXIT
as_hanrel dockerd-rootless-setuptool.sh install
# Rerun on a box that was already set up: pick up the files above.
as_hanrel systemctl --user restart docker

export_host="DOCKER_HOST=unix:///run/user/$uid/docker.sock"
as_hanrel env "$export_host" docker info --format '{{json .SecurityOptions}}' | tee /dev/stderr | grep -q 'name=rootless'
as_hanrel env "$export_host" docker info --format '{{json .Runtimes}}' | grep -q '"crun"'
as_hanrel env "$export_host" docker info --format '{{json .DriverStatus}}' | tee /dev/stderr | grep -q 'io.containerd.snapshotter'
# The wrapper loaded Layer 1 into the rootlesskit netns (netns file when
# rootlesskit detaches it, else the child's own).
state=/run/user/$uid/dockerd-rootless
ns=$state/netns
[ -e "$ns" ] || ns=/proc/$(cat "$state/child_pid")/ns/net
as_hanrel nsenter --user=/proc/"$(cat "$state/child_pid")"/ns/user --net="$ns" --preserve-credentials nft list table inet hanrel_egress | grep -q 'comment "hanrel-egress v1"'
echo "rootless docker up as hanrel (uid $uid), egress policy loaded"

# Egress test fixtures, run by nobody (the host floor applies to uid hanrel
# only): HTTP on the host's private address and on loopback, HTTP and UDP
# echo on a private address that is not the host's.
ip=$(ip -4 route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p')
[ -n "$ip" ]
# Inside Docker's default address pools the address would be routed to a
# bridge in the rootless netns, not out to the host: the test would pass
# without exercising the policy.
case $ip in
172.1[6-9].* | 172.2[0-9].* | 172.3[01].* | 192.168.*) echo "host address $ip overlaps Docker's bridge pools; egress fixture unusable" >&2; exit 1 ;;
esac
install -d -m 0755 /run/hanrel-egress-fixture
echo ok >/run/hanrel-egress-fixture/index.html
# A private address that is not the host's: a netns behind a veth, so the
# host floor (which leaves private ranges open) does not cover it and only
# Layer 1 stands between it and a container, a build step or dockerd.
nonhost=10.214.0.2
ip netns del hanrel-fix 2>/dev/null || true
ip link del hfix0 2>/dev/null || true
# The fixture subnet must be free on this host, or the probes would test a
# real network instead of the fixture.
if [ -n "$(ip -4 route show root 10.214.0.0/24)$(ip -4 route show match 10.214.0.0/24 | grep -v '^default')" ]; then
	echo "10.214.0.0/24 overlaps an existing route on this host; egress fixture unusable:" >&2
	ip -4 route >&2
	exit 1
fi
ip netns add hanrel-fix
ip link add hfix0 type veth peer name eth0 netns hanrel-fix
ip addr add 10.214.0.1/24 dev hfix0
ip link set hfix0 up
ip -n hanrel-fix addr add "$nonhost/24" dev eth0
ip -n hanrel-fix link set eth0 up
ip -n hanrel-fix link set lo up
fixture() { # unit, netns or "", command...
	unit=hanrel-egress-fixture-$1 ns=$2
	shift 2
	systemctl stop "$unit" 2>/dev/null || true
	if [ -n "$ns" ]; then set -- -p NetworkNamespacePath="/run/netns/$ns" "$@"; fi
	systemd-run --quiet --collect --unit="$unit" -p User=nobody "$@"
}
fixture host-tcp "" python3 -m http.server --bind "$ip" --directory /run/hanrel-egress-fixture 18080
fixture loopback-tcp "" python3 -m http.server --bind 127.0.0.1 --directory /run/hanrel-egress-fixture 18081
fixture nonhost-tcp hanrel-fix python3 -m http.server --bind "$nonhost" --directory /run/hanrel-egress-fixture 18080
fixture nonhost-udp hanrel-fix python3 -c 'import socket, sys
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind((sys.argv[1], 18082))
while True:
    _, a = s.recvfrom(512)
    s.sendto(b"pong\n", a)' "$nonhost"
# Positive controls as root: the targets the tests expect BLOCKED are
# really reachable from this host, so BLOCKED proves the policy.
udp_ok() {
	python3 -c 'import socket, sys
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.settimeout(1)
s.sendto(b"ping", (sys.argv[1], 18082))
sys.exit(s.recv(16) != b"pong\n")' "$nonhost" 2>/dev/null
}
i=0
until curl -sf -o /dev/null "http://$ip:18080/" && curl -sf -o /dev/null http://127.0.0.1:18081/ &&
	curl -sf -o /dev/null "http://$nonhost:18080/" && udp_ok; do
	i=$((i + 1))
	[ "$i" -le 20 ] || { echo "egress fixtures did not start" >&2; exit 1; }
	sleep 0.5
done
# The metadata endpoint exists on cloud runners (GitHub's are on Azure or
# AWS): there the control must pass. The local box has none: the control is
# skipped and the tests still require a fast reject from containers and
# builds. Prints the cloud whose metadata service answered. AWS answers a
# token: it goes to /dev/null, never to a variable or the log.
metadata_cloud() {
	i=0
	while [ "$i" -lt 6 ]; do
		[ "$i" = 0 ] || sleep 3
		if curl -sf -m 5 -o /dev/null -H Metadata:true 'http://169.254.169.254/metadata/instance?api-version=2021-02-01'; then
			echo "Azure IMDS"
			return 0
		fi
		if curl -sf -m 5 -o /dev/null -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' http://169.254.169.254/latest/api/token; then
			echo "AWS IMDSv2"
			return 0
		fi
		i=$((i + 1))
	done
	return 1
}
metadata=0
if cloud=$(metadata_cloud); then
	metadata=1
	echo "positive control: metadata endpoint reachable from the host ($cloud)"
elif [ "${GITHUB_ACTIONS:-}" = true ]; then
	echo "positive control FAILED: no metadata endpoint at 169.254.169.254 on the CI runner" >&2
	exit 1
else
	echo "positive control skipped: no metadata endpoint at 169.254.169.254 on this host (not GitHub Actions)"
fi
printf 'EGRESS_PRIVATE_IP=%s\nEGRESS_NONHOST_IP=%s\nEGRESS_METADATA=%s\n' "$ip" "$nonhost" "$metadata" >/etc/hanrel-ci.env
cat /etc/hanrel-ci.env
