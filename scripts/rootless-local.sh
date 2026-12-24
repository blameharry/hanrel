#!/bin/sh
# Local stand-in for the CI rootless-part jobs: an Ubuntu 24.04 container with
# systemd as PID 1 on the local Docker, set up by the unchanged
# .github/scripts/rootless-setup.sh, running test binaries as user hanrel.
#
#   scripts/rootless-local.sh run <pkg-dir> <test-binary> [test args...]
#   scripts/rootless-local.sh shell     # root shell in the box
#   scripts/rootless-local.sh down      # remove the box and its volume
#
# Build the binary for the box's arch, for example:
#   GOOS=linux GOARCH=arm64 go test -c -tags rootless -o /tmp/build.test ./internal/build/
# See docs/rootless-local.md for what differs from CI.
set -eu
name=hanrel-rootless
repo=$(cd "$(dirname "$0")/.." && pwd)
export DOCKER_CONTEXT="${DOCKER_CONTEXT:-default}"

up() {
	if [ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null)" = true ]; then
		docker exec "$name" test -e /var/lib/hanrel-rootless-ready && return
	else
		docker rm -f "$name" >/dev/null 2>&1 || true
		# Same docker-ce as the ubuntu-24.04 runner, so the setup script
		# installs the matching docker-ce-rootless-extras.
		docker buildx build --builder default --load -q -t "$name:local" - >/dev/null <<'EOF'
FROM ubuntu:24.04@sha256:541f4bc68ba6724c7bbf055e3f8e9fd1be134f690a5521a22e7904249ed82f09
ARG DOCKER_VERSION=5:28.0.4-1~ubuntu.24.04~noble
RUN set -eu; export DEBIAN_FRONTEND=noninteractive; \
    apt-get update -q; \
    apt-get install -y -q --no-install-recommends systemd systemd-sysv dbus dbus-user-session sudo curl ca-certificates gnupg jq iproute2 iptables kmod; \
    install -d -m 0755 /etc/apt/keyrings; \
    curl -fsSL -o /etc/apt/keyrings/docker.asc https://download.docker.com/linux/ubuntu/gpg; \
    gpg --show-keys --with-colons /etc/apt/keyrings/docker.asc | grep -q '^fpr:::::::::9DC858229FC7DD38854AE2D88D81803C0EBFCD88:$'; \
    echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable" >/etc/apt/sources.list.d/docker.list; \
    apt-get update -q; \
    apt-get install -y -q --no-install-recommends "docker-ce=$DOCKER_VERSION" "docker-ce-cli=$DOCKER_VERSION" containerd.io docker-buildx-plugin; \
    rm -rf /var/lib/apt/lists/*
# Docker Desktop's kernel has no AppArmor (and so no userns restriction to
# lift): load the profile only where AppArmor exists.
RUN mkdir -p /etc/apparmor.d && printf '#!/bin/sh\nif [ -d /sys/kernel/security/apparmor ]; then exec /usr/sbin/apparmor_parser "$@"; fi\necho "apparmor_parser: no AppArmor in this kernel, skipped" >&2\n' >/usr/local/sbin/apparmor_parser && chmod 0755 /usr/local/sbin/apparmor_parser
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
EOF
		# privileged: systemd, newuidmap and rootlesskit's namespaces.
		# /home is a volume so hanrel's dockerd stores images on ext4, not
		# overlay on overlay.
		# A 10.x network like the runner's: on Docker Desktop's default
		# 172.17.0.0/16 the box's address would sit inside the rootless
		# daemon's own docker0 subnet and the egress fixture would prove nothing.
		docker network inspect "$name" >/dev/null 2>&1 || docker network create --subnet 10.213.0.0/24 "$name" >/dev/null
		docker run -d --name "$name" --hostname "$name" --network "$name" --privileged --cgroupns=private \
			--tmpfs /run --tmpfs /run/lock -v "$name-home:/home" -v "$repo:/repo:ro" "$name:local" >/dev/null
		i=0
		until docker exec "$name" systemctl is-system-running 2>/dev/null | grep -qE 'running|degraded'; do
			i=$((i + 1))
			[ "$i" -le 60 ] || { echo "systemd did not start in $name" >&2; exit 1; }
			sleep 1
		done
		# Docker Desktop's kernel has ip_tables and nf_tables built in but ships no
		# modules.builtin, which dockerd-rootless-setuptool.sh checks.
		docker exec "$name" sh -c 'zcat /proc/config.gz | grep -qx CONFIG_IP_NF_IPTABLES=y && d=/lib/modules/$(uname -r) && mkdir -p "$d" && printf "kernel/net/ipv4/netfilter/ip_tables.ko\nkernel/net/netfilter/nf_tables.ko\n" >"$d/modules.builtin"' || true
	fi
	docker exec "$name" /repo/.github/scripts/rootless-setup.sh
	docker exec "$name" touch /var/lib/hanrel-rootless-ready
}

case "${1:-}" in
run)
	[ $# -ge 3 ] || { echo "usage: $0 run <pkg-dir> <test-binary> [test args...]" >&2; exit 2; }
	pkg=$2 bin=$3
	shift 3
	up
	# Like the CI job: a world readable copy of the package dir (testdata)
	# as cwd, the binary run by hanrel with a clean env plus the egress
	# fixture variables the setup script wrote.
	docker exec "$name" rm -rf /tmp/run
	docker exec "$name" mkdir -p /tmp/run
	docker cp "$pkg/." "$name:/tmp/run/pkg"
	docker cp "$bin" "$name:/tmp/run/test"
	docker exec "$name" chmod -R a+rX /tmp/run
	# mapfile, as in CI, keeps each line of hanrel-ci.env one argument.
	docker exec -w /tmp/run/pkg "$name" bash -c 'uid=$(id -u hanrel); mapfile -t ci_env </etc/hanrel-ci.env; exec sudo -u hanrel env -i HOME=/home/hanrel XDG_RUNTIME_DIR="/run/user/$uid" DOCKER_HOST="unix:///run/user/$uid/docker.sock" PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin "${ci_env[@]}" /tmp/run/test "$@"' bash "$@"
	;;
shell) up && docker exec -it "$name" bash ;;
down) docker rm -f "$name" >/dev/null 2>&1 || true; docker volume rm "$name-home" >/dev/null 2>&1 || true; docker network rm "$name" >/dev/null 2>&1 || true; echo removed ;;
*) sed -n '2,12p' "$0" >&2; exit 2 ;;
esac
