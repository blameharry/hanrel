#!/bin/sh
# CI only: turn the ubuntu-24.04 runner into the reference
# box: rootful Docker off, rootless Docker running as system user hanrel.
# Run with sudo. Tests then run as hanrel, never as the runner uid.
set -eu
[ "$(id -u)" = 0 ] || { echo "run with sudo" >&2; exit 1; }
repo=$(cd "$(dirname "$0")/../.." && pwd)
export DEBIAN_FRONTEND=noninteractive

# What setup.sh installs from Ubuntu too, so that a slow mirror shows here,
# where every try has a time limit.
# shellcheck disable=SC2046 # one word per package
"$repo/.github/scripts/apt-fetch.sh" git python3 $(sed -n 's/^\tapt_install --no-install-recommends \(ca-certificates .*\)$/\1/p' "$repo/install/setup.sh")
# git and python3 are on the runner already; the local box needs them for
# the e2e tests (git) and the egress fixtures (python3).
apt-get install -y -q git python3
# The installer's own setup, so every test runs on the host the installer
# makes. The runner ships its own docker-ce: replace it, rootful daemon off.
HANREL_REPLACE_DOCKER=1 "$repo/install/setup.sh"
systemctl disable --now docker.service docker.socket

# The images every test with a builder needs, pulled here because a pull may be
# tried again (the registry's rate limit, a lost connection) and a test may not.
# hanrel and the tests use the daemon's copy when it has one.
pins=$repo/internal/build/pins.go
buildkit=moby/buildkit:$(sed -n 's/^const BuildKitVersion = "\(.*\)"$/\1/p' "$pins")-rootless@$(sed -n 's/^const buildkitImage = .*@\(sha256:[0-9a-f]*\)"$/\1/p' "$pins")
helper=$(sed -n 's/^const HelperImage = "\(.*\)"$/\1/p' "$repo/internal/runtime/services.go")
for image in "$buildkit" "$helper"; do
	n=1
	until (cd / && timeout 240 runuser -u hanrel -- env HOME=/home/hanrel DOCKER_HOST="unix:///run/user/$(id -u hanrel)/docker.sock" docker pull -q "$image"); do
		[ "$n" -lt 5 ] || { echo "could not pull $image" >&2; exit 1; }
		sleep $((n * 15))
		n=$((n + 1))
	done
done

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
# For the Next.js matrix: a picture next/image may ask for but must not reach.
install -m 0644 "$repo/test/e2e/testdata/next-matrix/common/public/pic.png" /run/hanrel-egress-fixture/pic.png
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
