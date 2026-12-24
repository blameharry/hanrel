#!/bin/sh
# Install hanrel on a fresh Ubuntu 24.04 VM (x86_64 or arm64), as root:
#
#   curl -fsSL https://github.com/blameharry/hanrel/releases/latest/download/install.sh |
#     sudo sh -s -- --domain apps.example.com --email you@example.com
#
# Nothing from a release runs before its checksum matches checksums.txt and
# checksums.txt carries a signature made by hanrel's release workflow for
# exactly that version. The verifier, cosign, is pinned by sha256 below.
#
# If it is interrupted, run it again.
set -eu

repo=https://github.com/blameharry/hanrel
root=/usr/local/lib/hanrel
cosign_version=v3.1.7
cosign_sha_amd64=51c91de4d1a42872db0067b48518175e8cb08f6c1d53c21bdc8cb1c552f53afe
cosign_sha_arm64=c84ae4e7cf6e53144927a255cc74f160d737d916332d2e78eec681ec33b90977

usage() {
	cat <<'USAGE'
usage: install.sh --domain D --email E [options]
  --domain D            apps are served at <project>.D; point *.D at this server
  --email E             contact address for Let's Encrypt
  --preview-domain D    serve previews under another domain
  --dns-token-file F    Cloudflare API token (Zone, DNS, Edit on D's zone); asked for if missing
  --mode MODE           public, internal, or auto (default): can the internet reach port 443 here?
  --no-tls              plain HTTP, to try hanrel out; no email, token or mode needed
  --version vX.Y.Z      install this version instead of the latest
  --from DIR            use release files in DIR instead of downloading them (needs --version)
  --trust-key FILE      trust releases signed with this cosign public key instead of
                        hanrel's release workflow (your own builds)
USAGE
}

say() { echo "hanrel: $*" || :; } # never fatal: the terminal may be gone during an update
die() { echo "hanrel: $*" >&2; exit 1; }
fetch() { curl -fsSL --proto '=https' --retry 5 --connect-timeout 30 -o "$2" "$1"; }

preflight() {
	[ "$(id -u)" = 0 ] || die "run as root (sudo)"
	# shellcheck disable=SC1091
	. /etc/os-release
	[ "$ID $VERSION_ID" = "ubuntu 24.04" ] || die "needs Ubuntu 24.04, this is $PRETTY_NAME"
	case $(uname -m) in
	x86_64) arch=amd64 cosign_sha=$cosign_sha_amd64 ;;
	aarch64) arch=arm64 cosign_sha=$cosign_sha_arm64 ;;
	*) die "needs x86_64 or arm64, this is $(uname -m)" ;;
	esac
	[ -d /run/systemd/system ] || die "needs systemd"
	command -v curl >/dev/null || die "needs curl (apt-get install curl)"
	# Private to root. The system's temp cleanup removes it; only the DNS
	# token is removed at once.
	work=$(mktemp -d)
	# The DNS token alone lives in /run, which is memory: if this script is
	# killed or the power goes, no trap runs, and /tmp is on the disk.
	private=$(mktemp -d /run/hanrel-install.XXXXXX)
	trap 'rm -f "$private/dns-token"; rmdir "$private"; [ -z "${noecho:-}" ] || stty echo </dev/tty' EXIT
}

check_version() {
	printf %s "$1" | grep -qxE 'v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?' || die "not a version: $1"
}

# Sets version (unless given) to the latest release.
resolve_version() {
	if [ -z "$version" ]; then
		[ -z "$from" ] || die "--from needs --version"
		version=$(curl -fsSL --proto '=https' --retry 5 -o /dev/null -w '%{url_effective}' "$repo/releases/latest")
		version=${version##*/}
	fi
	check_version "$version"
}

# Sets cosign to a binary with the pinned sha256, kept in $root.
get_cosign() {
	cosign=$root/cosign-$cosign_version
	if echo "$cosign_sha  $cosign" | sha256sum -c --status 2>/dev/null; then return; fi
	say "downloading cosign $cosign_version"
	fetch "https://github.com/sigstore/cosign/releases/download/$cosign_version/cosign-linux-$arch" "$work/cosign"
	echo "$cosign_sha  $work/cosign" | sha256sum -c --status || die "REFUSED: cosign does not match its pinned sha256"
	install -D -o root -g root -m 0755 "$work/cosign" "$cosign"
}

# get SOURCE_NAME LOCAL_NAME: one file of release $version into $work.
get() {
	if [ -n "$from" ]; then
		cp "$from/$1" "$work/$2"
	else
		fetch "$repo/releases/download/$version/$1" "$work/$2"
	fi
}

# Fetches release $version into $work and verifies it. Dies unless the
# signature is good and the archive is the one it covers.
get_release() {
	archive=hanrel_${version}_linux_$arch.tar.gz
	get checksums.txt checksums.txt
	get checksums.txt.sigstore.json bundle.json
	get "$archive" release.tar.gz
	get_cosign
	if [ -n "$trust_key" ]; then
		# A key of your own has no transparency log entry to check.
		set -- --key "$trust_key" --rekor-threshold=0
	else
		set -- --certificate-oidc-issuer https://token.actions.githubusercontent.com \
			--certificate-identity "$repo/.github/workflows/release.yml@refs/tags/$version"
	fi
	HOME=$work "$cosign" verify-blob "$@" --bundle "$work/bundle.json" "$work/checksums.txt" >"$work/cosign.log" 2>&1 ||
		{ cat "$work/cosign.log" >&2; die "REFUSED: checksums.txt of $version has no valid signature"; }
	# The name holds the version and the architecture, so a genuine archive
	# of another version does not pass here either.
	sum=$(awk -v f="$archive" '$2 == f { print $1 }' "$work/checksums.txt")
	printf %s "$sum" | grep -qxE '[0-9a-f]{64}' || die "REFUSED: $archive is not in the signed checksums"
	echo "$sum  $work/release.tar.gz" | sha256sum -c --status || die "REFUSED: $archive does not match the signed checksums"
	say "verified hanrel $version"
}

# Unpacks the verified release into a new directory under $root and sets
# release to its name. Older ones stay, for reverting.
# ponytail: about 20 MB per version, never pruned; remove old directories by
# hand if disk matters.
unpack() {
	install -d -o root -g root -m 0755 "$root"
	release=$(basename "$(mktemp -d "$root/$version.XXXXXX")")
	chmod 0755 "$root/$release"
	tar -xzf "$work/release.tar.gz" -C "$root/$release" --no-same-owner --no-same-permissions
	sync -f "$root" # before anything points at it: a power cut must not leave it empty
}

# Makes $1, a directory in $root, the release that runs: its host setup, then
# its binary.
activate() {
	sh "$root/$1/install/setup.sh"
	use "$1"
}

# Points hanrel at release directory $1, atomically.
use() {
	# Chained: set -e does not reach into a function called from a condition.
	ln -sfn "$1" "$root/current.new" &&
		mv -T "$root/current.new" "$root/current" &&
		ln -sfn "$root/current/hanrel" /usr/local/bin/hanrel
}

is_domain() {
	[ "${#1}" -le 230 ] && printf %s "$1" | grep -qxE '([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]*[a-z0-9]'
}

# Runs a command as hanrel. $1 is the capability to grant, or "".
as_hanrel() {
	cap=$1
	shift
	systemd-run --quiet --wait --pipe --collect -p User=hanrel -p Group=hanrel -p UMask=0077 \
		-p "AmbientCapabilities=$cap" -p NoNewPrivileges=true -p PrivateTmp=true -- "$@"
}

# Puts the DNS token, if there is one, in $private/dns-token (root only).
read_dns_token() {
	if [ -n "$dns_token_file" ]; then
		(umask 077 && cat "$dns_token_file" >"$private/dns-token")
	elif [ "$tls" = 1 ] && (exec </dev/tty) 2>/dev/null; then
		printf "Cloudflare API token for the zone of %s (Zone, DNS, Edit; empty to skip): " "$domain" >/dev/tty
		noecho=1
		stty -echo </dev/tty
		IFS= read -r token </dev/tty || true
		stty echo </dev/tty
		noecho=''
		echo >/dev/tty
		(umask 077 && printf %s "$token" >"$private/dns-token")
		unset token
	fi
}

install_cmd() {
	domain='' email='' preview='' dns_token_file='' mode=auto tls=1 version='' from='' trust_key=''
	while [ $# -gt 0 ]; do
		case $1 in
		--no-tls) tls=0; shift; continue ;;
		-h | --help) usage; exit 0 ;;
		--domain | --email | --preview-domain | --dns-token-file | --mode | --version | --from | --trust-key) ;;
		*) usage >&2; die "unknown option $1" ;;
		esac
		[ $# -ge 2 ] || die "$1 needs a value"
		case $1 in
		--domain) domain=$2 ;;
		--email) email=$2 ;;
		--preview-domain) preview=$2 ;;
		--dns-token-file) dns_token_file=$2 ;;
		--mode) mode=$2 ;;
		--version) version=$2 ;;
		--from) from=$2 ;;
		--trust-key) trust_key=$2 ;;
		esac
		shift 2
	done
	# These end up in serve's arguments: allowlists, not escaping.
	is_domain "$domain" || die "--domain must be a lowercase domain name such as apps.example.com"
	[ -z "$preview" ] || is_domain "$preview" || die "--preview-domain must be a lowercase domain name"
	if [ "$tls" = 1 ]; then
		printf %s "$email" | grep -qxE '[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+' || die "--email must be an email address"
	fi
	case $mode in auto | public | internal) ;; *) die "--mode must be auto, public or internal" ;; esac
	[ -z "$dns_token_file" ] || [ -r "$dns_token_file" ] || die "cannot read $dns_token_file"
	[ -z "$trust_key" ] || [ -r "$trust_key" ] || die "cannot read $trust_key"

	preflight
	! systemctl is-enabled --quiet hanrel.service 2>/dev/null || die "hanrel is already installed here. Update it with: sudo hanrel update. Without an admin token yet: sudo -u hanrel hanrel token bootstrap --data /var/lib/hanrel"
	# One that an interrupted install started would hold ports 80 and 443.
	systemctl stop hanrel.service 2>/dev/null || :
	resolve_version
	get_release
	read_dns_token
	unpack
	activate "$release"
	# Later updates trust the same key; none means the release workflow.
	if [ -n "$trust_key" ]; then
		install -m 0644 "$trust_key" /etc/hanrel/release-key.pub
	else
		: >/etc/hanrel/release-key.pub
	fi

	args="--base-domain $domain"
	[ -z "$preview" ] || args="$args --preview-domain $preview"
	if [ "$tls" = 1 ]; then
		if [ "$mode" = auto ]; then
			say "asking Let's Encrypt staging whether the internet reaches port 443 here (up to 90 s)"
			mode=$(as_hanrel CAP_NET_BIND_SERVICE /usr/local/bin/hanrel detect-mode --base-domain "$domain" --email "$email" 2>"$work/detect.log") ||
				die "could not check: $(tail -n 1 "$work/detect.log"). Free the port, or pass --mode public or --mode internal"
			[ "$mode" = public ] || tail -n 1 "$work/detect.log" >&2
		fi
		say "mode: $mode"
		[ "$mode" = public ] || [ -s "$private/dns-token" ] ||
			die "internal mode gets certificates through DNS only: run again with --dns-token-file"
		args="$args --tls --email $email"
		[ "$mode" = public ] || args="$args --internal"
	fi
	install -d -o hanrel -g hanrel -m 0700 /var/lib/hanrel
	if [ -s "$private/dns-token" ]; then
		as_hanrel "" /usr/local/bin/hanrel dns set cloudflare --data /var/lib/hanrel <"$private/dns-token"
	fi
	printf 'HANREL_SERVE_ARGS=%s\n' "$args" >/etc/hanrel/serve.env
	chmod 0644 /etc/hanrel/serve.env

	say "starting hanrel"
	systemctl restart hanrel.service || {
		journalctl --no-pager -n 50 -u hanrel >&2
		systemctl stop hanrel.service # or it would keep retrying behind a failed install
		die "hanrel did not start; fix the cause and run the installer again"
	}
	sync # enabled means installed, to a rerun too: so everything else is on the disk first
	systemctl enable --quiet hanrel.service
	url=http://localhost:7070
	[ "$tls" = 0 ] || url=https://api.$domain
	echo
	say "hanrel $version is running. Dashboard and API: $url"
	[ "$tls" = 0 ] || say "point *.$domain${preview:+ and *.$preview} at this server if you have not yet"
	# Only ever to a terminal: an unattended install's output is a log file
	# (cloud-init keeps one).
	if [ -t 1 ] && setsid --wait runuser -u hanrel -- /usr/local/bin/hanrel token bootstrap --data /var/lib/hanrel; then return; fi
	say "create the admin token with: sudo -u hanrel hanrel token bootstrap --data /var/lib/hanrel"
}

# start_healthy starts hanrel and succeeds only if it reports ready (see
# hanrel.service, which also limits how long that may take) and is still the
# same process 10 s later.
start_healthy() {
	since=$(date +%s)
	systemctl start hanrel.service || return 1
	pid=$(systemctl show -p MainPID --value hanrel.service)
	sleep 10
	systemctl is-active --quiet hanrel.service && [ "$pid" = "$(systemctl show -p MainPID --value hanrel.service)" ]
}

# apps_word prints what hanrel said, since it was last started here, of apps that
# do not answer after the update, if anything (internal/serve/apps.go).
apps_word() {
	journalctl --sync 2>/dev/null || :
	journalctl --no-pager -o cat -u hanrel --since "@$since" 2>/dev/null | sed -n 's/.*\(after the update .*\)/\1/p' | tail -n 1
}

# Everything in hanrel's own directory is done as hanrel: root would follow a
# link planted there. In its own session, away from root's terminal.
data=/var/lib/hanrel
in_data() { (cd / && setsid --wait runuser -u hanrel -- "$@" 9>&-); }

# check_space dies unless the data disk has room for the copy of the database
# and for the new version to rebuild its own, so that neither fails halfway.
check_space() {
	size=$(in_data sh -c 'cat "$1"/hanrel.db "$1"/hanrel.db-wal 2>/dev/null | wc -c' sh "$data")
	need=$((size * 2 / 1048576 + 200))
	free=$(($(df --output=avail -B1 "$data" | tail -n 1) / 1048576))
	[ "$free" -ge "$need" ] || die "not enough free space for a safe update: $data has $free MiB free and needs $need MiB"
}

# restore puts the copy $before back by renaming it, which needs no space and
# cannot stop halfway. The failed version's database stays as $failed, so
# whatever it recorded (audit entries) is not lost.
restore() {
	in_data ln "$data/hanrel.db" "$failed" || :
	# A WAL left beside the copy would be applied to it.
	for x in -wal -shm; do
		if in_data test -e "$data/hanrel.db$x"; then in_data mv "$data/hanrel.db$x" "$failed$x" || return 1; fi
	done
	in_data mv -T "$before" "$data/hanrel.db" && in_data sync -f "$data"
}

# revert goes back to $old after $version failed. No step may keep it from
# the last one, starting the old version, and none needs the network.
revert() {
	trouble='' why=$(apps_word)
	[ -z "$why" ] || why=" ($why)"
	systemctl stop hanrel.service || :
	use "$old" || trouble="$trouble The link $root/current could not be switched back."
	restore || trouble="$trouble The database could not be put back: the copy from before the update is $before."
	sh "$root/$old/install/setup.sh" --offline 9>&- || trouble="$trouble The host setup of $old_version did not finish: once the cause is fixed, run sudo sh $root/current/install/setup.sh."
	if start_healthy; then
		die "$version failed its health check$why; $old_version is running again.${trouble:- Its data is as it was before the update.}"
	fi
	die "$version failed and $old_version did not come back either: see journalctl -u hanrel.$trouble"
}

# update_cmd replaces the running version by a newer verified one, and puts
# the old one back if the new one is not healthy.
# ponytail: a power cut during the switch is not reverted; the new version
# then simply starts at boot. A marker checked at boot would close that.
update_cmd() {
	version='' from='' trust_key=''
	while [ $# -gt 0 ]; do
		[ $# -ge 2 ] || die "usage: hanrel update [--version vX.Y.Z] [--from DIR]"
		case $1 in
		--version) version=$2 ;;
		--from) from=$2 ;;
		*) die "usage: hanrel update [--version vX.Y.Z] [--from DIR]" ;;
		esac
		shift 2
	done
	preflight
	[ -L "$root/current" ] && [ -e /etc/hanrel/serve.env ] || die "hanrel was not installed by its installer"
	exec 9>/run/hanrel-update.lock
	flock -n 9 || die "another update is running"
	[ ! -s /etc/hanrel/release-key.pub ] || trust_key=/etc/hanrel/release-key.pub
	old=$(readlink "$root/current")
	old_version=$(/usr/local/bin/hanrel version)
	resolve_version
	if [ "$version" = "$old_version" ]; then
		say "already at $version"
		return
	fi
	# "~" sorts a pre-release before its release. An older hanrel cannot be
	# expected to read a newer one's database.
	dpkg --compare-versions "$(echo "${version#v}" | tr - '~')" gt "$(echo "${old_version#v}" | tr - '~')" ||
		die "$version is older than the installed $old_version; hanrel does not downgrade"
	check_space
	get_release
	unpack

	# From here a hangup or Ctrl-C must not leave the switch half done.
	trap '' HUP INT TERM PIPE
	say "updating $old_version to $version"
	if ! sh "$root/$release/install/setup.sh" 9>&-; then
		sh "$root/$old/install/setup.sh" --offline 9>&- || :
		die "the host setup of $version failed; $old_version keeps running"
	fi
	# A name per attempt: nothing of an earlier one can be mistaken for it.
	attempt=$version.$(date +%Y%m%d%H%M%S)
	before=$data/hanrel.db.before-$attempt failed=$data/hanrel.db.failed-$attempt
	systemctl stop hanrel.service || :
	if ! in_data "$root/$old/hanrel" snapshot --data "$data" "$before"; then
		systemctl start hanrel.service || :
		die "could not copy the database, so nothing was changed; $old_version was started again"
	fi
	if use "$release" && start_healthy; then
		say "hanrel $version is running"
		word=$(apps_word)
		[ -z "$word" ] || say "but $word. Their logs say more: hanrel logs DEPLOY_ID"
		return
	fi
	journalctl --no-pager -n 50 -u hanrel >&2 || :
	say "$version is not healthy: going back to $old_version"
	revert
}

# In a function, so a download cut short runs nothing.
main() {
	if [ "${1:-}" = update ]; then
		shift
		update_cmd "$@"
	else
		install_cmd "$@"
	fi
}
main "$@"
