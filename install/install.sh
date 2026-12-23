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

say() { echo "hanrel: $*"; }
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
	trap 'rm -f "$work/dns-token"; [ -z "${noecho:-}" ] || stty echo </dev/tty' EXIT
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
}

# Makes $1, a directory in $root, the release that runs: its host setup, then
# its binary.
activate() {
	sh "$root/$1/install/setup.sh"
	ln -sfn "$1" "$root/current.new"
	mv -T "$root/current.new" "$root/current"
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

# Puts the DNS token, if there is one, in $work/dns-token (root only).
read_dns_token() {
	if [ -n "$dns_token_file" ]; then
		(umask 077 && cat "$dns_token_file" >"$work/dns-token")
	elif [ "$tls" = 1 ] && (exec </dev/tty) 2>/dev/null; then
		printf "Cloudflare API token for the zone of %s (Zone, DNS, Edit; empty to skip): " "$domain" >/dev/tty
		noecho=1
		stty -echo </dev/tty
		IFS= read -r token </dev/tty || true
		stty echo </dev/tty
		noecho=''
		echo >/dev/tty
		(umask 077 && printf %s "$token" >"$work/dns-token")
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
		[ "$mode" = public ] || [ -s "$work/dns-token" ] ||
			die "internal mode gets certificates through DNS only: run again with --dns-token-file"
		args="$args --tls --email $email"
		[ "$mode" = public ] || args="$args --internal"
	fi
	install -d -o hanrel -g hanrel -m 0700 /var/lib/hanrel
	if [ -s "$work/dns-token" ]; then
		as_hanrel "" /usr/local/bin/hanrel dns set cloudflare --data /var/lib/hanrel <"$work/dns-token"
	fi
	printf 'HANREL_SERVE_ARGS=%s\n' "$args" >/etc/hanrel/serve.env
	chmod 0644 /etc/hanrel/serve.env

	say "starting hanrel"
	systemctl restart hanrel.service || {
		journalctl --no-pager -n 50 -u hanrel >&2
		systemctl stop hanrel.service # or it would keep retrying behind a failed install
		die "hanrel did not start; fix the cause and run the installer again"
	}
	systemctl enable --quiet hanrel.service
	url=http://127.0.0.1:7070
	[ "$tls" = 0 ] || url=https://api.$domain
	echo
	say "hanrel $version is running. API: $url"
	[ "$tls" = 0 ] || say "point *.$domain${preview:+ and *.$preview} at this server if you have not yet"
	# Only ever to a terminal: an unattended install's output is a log file
	# (cloud-init keeps one).
	if [ -t 1 ] && setsid --wait runuser -u hanrel -- /usr/local/bin/hanrel token bootstrap --data /var/lib/hanrel; then return; fi
	say "create the admin token with: sudo -u hanrel hanrel token bootstrap --data /var/lib/hanrel"
}

# In a function, so a download cut short runs nothing.
main() { install_cmd "$@"; }
main "$@"
