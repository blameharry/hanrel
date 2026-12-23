#!/bin/sh
# Make this Ubuntu 24.04 host match this version of hanrel: rootless Docker
# with crun as user hanrel, the egress policy, and the systemd units. Run as
# root by install.sh (install and update) and by CI. Safe to run again: it
# restarts Docker only when something Docker reads has changed. It does not
# start hanrel. docs/privileges.md explains every step.
#
# A run cut short at any point is finished by running it again: each step
# checks what is there, or does the same thing twice.
#
# setup.sh --offline does everything except packages and crun, so it needs no
# network: hanrel update uses it to go back to an older version.
#
# Root never opens a path that hanrel can change (/home/hanrel, /run/user,
# /var/lib/hanrel): a compromised hanrel would point it at a root only file.
# Everything there goes through as_hanrel.
set -eu
offline=0
[ "${1:-}" != --offline ] || offline=1
[ "$(id -u)" = 0 ] || { echo "setup.sh: run as root" >&2; exit 1; }
here=$(cd "$(dirname "$0")" && pwd)
export DEBIAN_FRONTEND=noninteractive
# Ubuntu's needrestart restarts services after apt upgrades a library, down to
# re-executing systemd. Not in the middle of this: it could restart hanrel
# during an update. The admin's next apt run catches up.
export NEEDRESTART_SUSPEND=1
docker_version='5:28.5.2-1~ubuntu.24.04~noble'
containerd_version='1.7.29-1~ubuntu.24.04~noble'
buildx_version='0.30.1-1~ubuntu.24.04~noble'
say() { echo "hanrel setup: $*"; }
die() { echo "hanrel setup: $*" >&2; exit 1; }

# keep FILE: writes stdin to FILE whole or not at all, and to the disk. For
# files a rerun takes as done because they are there: a kill or a power cut
# must not leave one empty.
keep() {
	cat >"$1.new"
	sync "$1.new"
	mv "$1.new" "$1"
	sync "$(dirname "$1")"
}

# download APT_ARGS: an apt step that only fetches, with a limit. Killing apt
# there is harmless, and the next run goes on with what it got.
download() {
	code=0
	# --foreground: else Ctrl-C would not reach apt, nor end this script.
	# shellcheck disable=SC2086 # a command and its options
	timeout --foreground --kill-after=30 "$apt_limit" $apt "$@" || code=$?
	[ "$code" != 0 ] || return 0
	# Hosts only: a source can hold a password.
	mirrors=$(cat /etc/apt/sources.list /etc/apt/sources.list.d/* 2>/dev/null | grep -v '^ *#' | grep -oE 'https?://[^/ ]+' | sed 's|.*[/@]||' | sort -u | paste -sd ' ' -)
	case $code in
	124 | 137) die "apt got no further with its package servers for $((apt_limit / 60)) minutes ($mirrors). Check the network or try another mirror, then run this again: it goes on where it stopped" ;;
	*) die "apt could not get what it needs (exit code $code; the lines above say what) from its package servers ($mirrors)" ;;
	esac
}
# apt_install APT_ARGS: fetches with the limit, then installs without one, for
# dpkg must not be killed halfway.
apt_install() {
	download install -y --download-only "$@"
	$apt install -y "$@"
}

install -d -o root -g root -m 0755 /etc/hanrel
# Docker packages. Docker that somebody else installed is not ours to change:
# another version is refused unless HANREL_REPLACE_DOCKER=1 (CI runners).
packages() {
	have=$(dpkg-query -W -f '${db:Status-Abbrev}${Version}' docker-ce 2>/dev/null | sed -n 's/^ii *//p')
	ours=/etc/hanrel/docker-installed-by-hanrel
	if [ -n "$have" ] && [ "$have" != "$docker_version" ] && [ ! -e "$ours" ] && [ "${HANREL_REPLACE_DOCKER:-}" != 1 ]; then
		die "this host already has docker-ce $have and hanrel needs $docker_version. Use a fresh VM, or set HANREL_REPLACE_DOCKER=1 to replace it"
	fi
	apt_limit=900
	apt="apt-get -q -o Acquire::Retries=5 -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 -o DPkg::Lock::Timeout=300"
	# Recorded before apt runs, so that a rerun after an interruption still knows
	# whose Docker this is: "fresh" is ours alone, "replaced" was here before.
	if [ -z "$have" ] && [ ! -e "$ours" ]; then
		echo fresh | keep "$ours"
	elif [ "$have" != "$docker_version" ] && [ ! -e "$ours" ]; then
		echo replaced | keep "$ours"
	fi
	say "installing packages"
	dpkg --configure -a # finishes what an interrupted run left
	download update
	apt_install --fix-broken
	apt_install --no-install-recommends ca-certificates curl gnupg git uidmap slirp4netns nftables iproute2 iptables kmod util-linux apparmor dbus-user-session
	if ! grep -rqs download.docker.com/linux/ubuntu /etc/apt/sources.list.d; then
		# apt checks the repo's signature; the key is checked against Docker's
		# published fingerprint.
		install -d -m 0755 /etc/apt/keyrings
		curl -fsSL --retry 5 --connect-timeout 30 --max-time 120 https://download.docker.com/linux/ubuntu/gpg | keep /etc/apt/keyrings/docker.asc
		keys=$(gpg --show-keys --with-colons /etc/apt/keyrings/docker.asc)
		[ "$(echo "$keys" | grep -c '^pub:')" = 1 ] || die "the Docker apt key file does not hold exactly one key"
		echo "$keys" | grep -q '^fpr:::::::::9DC858229FC7DD38854AE2D88D81803C0EBFCD88:$' || die "the Docker apt key does not have Docker's fingerprint"
		echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable" | keep /etc/apt/sources.list.d/docker.list
		download update
	fi
	# Every version is named on reruns too: apt would upgrade an unnamed one.
	apt_install --no-install-recommends --allow-downgrades "docker-ce=$docker_version" "docker-ce-cli=$docker_version" \
		"docker-ce-rootless-extras=$docker_version" "containerd.io=$containerd_version" "docker-buildx-plugin=$buildx_version"
	if [ "$(cat "$ours" 2>/dev/null)" = fresh ]; then
		# The package starts a rootful daemon, which hanrel never uses. One that
		# was here before stays.
		systemctl disable --now docker.service docker.socket containerd.service
	fi
	sh "$here/crun.sh"
}
[ "$offline" = 1 ] || packages

# Ubuntu 24.04 blocks unprivileged user namespaces; rootlesskit gets one.
install -m 0644 "$here/rootless/apparmor-rootlesskit" /etc/apparmor.d/usr.bin.rootlesskit
apparmor_parser -r /etc/apparmor.d/usr.bin.rootlesskit

# The user, and 65536 subordinate ids no other user has.
if ! id hanrel >/dev/null 2>&1; then
	say "creating user hanrel"
	useradd --system --user-group --create-home --home-dir /home/hanrel --shell /usr/sbin/nologin hanrel
fi
# Apart from the user: a kill inside useradd leaves one without the other.
install -d -o hanrel -g hanrel -m 0700 /home/hanrel
touch /etc/subuid /etc/subgid
for kind in uid gid; do
	if grep -q '^hanrel:' "/etc/sub$kind"; then continue; fi
	first=$(awk -F: 'BEGIN { m = 231072 } { if ($2 + $3 > m) m = $2 + $3 } END { print m }' "/etc/sub$kind")
	usermod "--add-sub${kind}s" "$first-$((first + 65535))" hanrel
done
uid=$(id -u hanrel)

# Egress policy, all root owned: Layer 1 is loaded by the Docker wrapper,
# Layer 2 by hanrel-egress.service. Without Layer 2 hanrel's user manager,
# so Docker and every container, does not start.
install -D -o root -g root -m 0644 "$here/egress/egress.nft" /etc/hanrel/egress.nft
install -D -o root -g root -m 0755 "$here/egress/dockerd-egress" /usr/local/libexec/hanrel/dockerd-egress
install -D -o root -g root -m 0644 "$here/egress/host-egress.nft" /etc/hanrel/host-egress.nft
install -D -o root -g root -m 0755 "$here/egress/require-host-floor" /usr/local/libexec/hanrel/require-host-floor
install -D -o root -g root -m 0644 "$here/systemd/hanrel-user-floor.conf" "/etc/systemd/system/user@$uid.service.d/hanrel-floor.conf"
install -D -o root -g root -m 0644 "$here/systemd/nftables-floor.conf" /etc/systemd/system/nftables.service.d/hanrel-floor.conf
for unit in hanrel.service hanrel-egress.service; do
	sed "s/@UID@/$uid/g" "$here/systemd/$unit" | keep "/etc/systemd/system/$unit"
	chmod 0644 "/etc/systemd/system/$unit"
done
systemctl daemon-reload
systemctl enable hanrel-egress.service
# A reload, not a restart: hanrel.service requires it and would restart too.
systemctl start hanrel-egress.service
systemctl reload hanrel-egress.service
# daemon.json sets userland-proxy false, which needs br_netfilter, and
# rootless dockerd cannot load a module.
[ -e /proc/sys/net/bridge/bridge-nf-call-iptables ] || modprobe br_netfilter
echo br_netfilter >/etc/modules-load.d/hanrel.conf

as_hanrel() {
	# Its own session: what hanrel runs cannot type into root's terminal.
	(cd / && setsid --wait runuser -u hanrel -- env -i HOME=/home/hanrel XDG_RUNTIME_DIR="/run/user/$uid" \
		DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" DOCKER_HOST="unix:///run/user/$uid/docker.sock" \
		PATH=/usr/bin:/bin:/usr/sbin:/sbin "$@")
}
# hanrel's user manager runs from boot, without a login.
loginctl enable-linger hanrel
systemctl start "user@$uid.service" # down if it once lacked the host floor
i=0
until systemctl is-active --quiet "user@$uid.service" && as_hanrel test -S "/run/user/$uid/bus"; do
	i=$((i + 1))
	[ "$i" -le 30 ] || die "the user session of hanrel did not start"
	sleep 1
done
dropin=/home/hanrel/.config/systemd/user/docker.service.d
as_hanrel mkdir -p "$dropin" /home/hanrel/.config/docker
# /etc/environment may name another user's XDG dirs, and PAM hands them to
# every user manager.
printf '[Service]\nEnvironment=XDG_RUNTIME_DIR=/run/user/%s XDG_CONFIG_HOME=/home/hanrel/.config XDG_DATA_HOME=/home/hanrel/.local/share\n' "$uid" |
	as_hanrel tee "$dropin/10-xdg.conf" >/dev/null
as_hanrel tee "$dropin/hanrel-egress.conf" <"$here/egress/hanrel-egress.conf" >/dev/null
as_hanrel tee /home/hanrel/.config/docker/daemon.json <"$here/egress/daemon.json" >/dev/null
as_hanrel systemctl --user daemon-reload

stopped() {
	[ "$1" != 0 ] || return 0
	echo "hanrel setup: the log of hanrel's user session:" >&2
	journalctl --no-pager -n 80 _UID="$uid" >&2
	echo "hanrel setup: stopped with exit code $1; the error is above that log" >&2
}
trap 'stopped $?' EXIT
# Restarting Docker interrupts every app, so only when it would read
# something new: these files, not all of egress/.
stamp=$( (echo "$docker_version $containerd_version"; cat "$here/crun.sh" "$here/egress/egress.nft" "$here/egress/dockerd-egress" "$here/egress/hanrel-egress.conf" "$here/egress/daemon.json" "$here/rootless/apparmor-rootlesskit") | sha256sum)
if [ "$(cat /etc/hanrel/docker.stamp 2>/dev/null)" != "$stamp" ] || ! as_hanrel systemctl --user is-active --quiet docker; then
	say "starting rootless Docker"
	# No stamp until Docker is known to run with these files: if this fails,
	# whoever runs next (a revert, for one) has to restart it again.
	rm -f /etc/hanrel/docker.stamp
	# Docker's tool writes this file in place and skips it if it is there. One
	# that a kill or a power cut left empty is "masked" to systemd, and Docker
	# would never start again. So one without its last line is made anew.
	dockerunit=/home/hanrel/.config/systemd/user/docker.service
	as_hanrel grep -qs '^WantedBy=default.target' "$dockerunit" || as_hanrel rm -f "$dockerunit"
	as_hanrel dockerd-rootless-setuptool.sh install
	as_hanrel systemctl --user restart docker
	echo "$stamp" >/etc/hanrel/docker.stamp
fi

info=$(as_hanrel docker info --format '{{json .SecurityOptions}} {{json .Runtimes}} {{json .DriverStatus}}')
for want in name=rootless '"crun"' io.containerd.snapshotter; do
	case $info in *"$want"*) ;; *) die "rootless Docker is up but its info lacks $want: $info" ;; esac
done
# Layer 1 is in the network namespace containers use (its own file when
# rootlesskit detaches it, else the child's).
state=/run/user/$uid/dockerd-rootless
child=$(as_hanrel cat "$state/child_pid")
case $child in '' | *[!0-9]*) die "rootlesskit's child_pid is not a process id" ;; esac
ns=$state/netns
as_hanrel test -e "$ns" || ns=/proc/$child/ns/net
as_hanrel nsenter --user="/proc/$child/ns/user" --net="$ns" --preserve-credentials nft list table inet hanrel_egress |
	grep 'comment "hanrel-egress v1"' >/dev/null || die "the egress policy is not loaded"
say "rootless Docker is up as hanrel (uid $uid) with the egress policy loaded"
