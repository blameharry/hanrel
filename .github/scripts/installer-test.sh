#!/bin/bash
# Prove install.sh on a clean Ubuntu 24.04 host, as root (CI job installer):
#
#   installer-test.sh DIST VERSION [KEY.pub]
#
# DIST holds release files of VERSION built by scripts/build-release.sh and
# signed with KEY, or without KEY by hanrel's release workflow. First every tampered release must be refused before
# anything of it runs or is installed, then the real one must install, serve,
# deploy an app under the hardened systemd unit, and keep the admin token out
# of the journal.
set -euo pipefail
dist=$(realpath "$1") version=$2
trust=()
[ $# -lt 3 ] || trust=(--trust-key "$(realpath "$3")")
arch=$(dpkg --print-architecture)
archive=hanrel_${version}_linux_$arch.tar.gz
domain=apps.example.test
fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok: $*"; }

# refused NAME DIR VERSION WANT [install.sh args]: must fail with WANT.
refused() {
	local name=$1 dir=$2 v=$3 want=$4 out
	shift 4
	if out=$(sh "$dist/install.sh" --domain $domain --no-tls --from "$dir" --version "$v" "$@" 2>&1); then fail "$name: installed"; fi
	grep -q "$want" <<<"$out" || fail "$name: refused for another reason: $out"
	if id hanrel &>/dev/null || [ -e /etc/hanrel ] || [ -e /usr/local/bin/hanrel ] || compgen -G '/usr/local/lib/hanrel/v*' >/dev/null; then fail "$name: something was installed"; fi
	pass "refused: $name"
}
copy() { local d; d=$(mktemp -d); cp "$dist"/* "$d/"; echo "$d"; }

d=$(copy)
printf x >>"$d/$archive"
refused "archive changed after signing" "$d" "$version" "does not match the signed checksums" "${trust[@]}"
(cd "$d" && sha256sum "$archive" install.sh >checksums.txt)
refused "archive and checksums changed" "$d" "$version" "has no valid signature" "${trust[@]}"
d=$(copy)
mv "$d/$archive" "$d/hanrel_v9.9.9_linux_$arch.tar.gz"
refused "genuine archive renamed to another version" "$d" v9.9.9 REFUSED "${trust[@]}"
d=$(copy)
echo '{}' >"$d/checksums.txt.sigstore.json"
refused "signature missing" "$d" "$version" "has no valid signature" "${trust[@]}"
[ $# -lt 3 ] || refused "signed by someone other than hanrel's release workflow" "$dist" "$version" "has no valid signature"
refused "shell in an argument" "$dist" "$version" "must be a lowercase domain name" "${trust[@]}" --preview-domain 'a.com;id'

# interrupted NAME STATE...: runs the installer until the command STATE
# succeeds, then kills it with everything it started, as a power cut or a lost
# VM would. It looks at the host, not at the output, which can come late.
interrupted() {
	local name=$1 out=/run/interrupted.log unit=hanrel-interrupted end=$((SECONDS + 1200)) why=''
	shift
	: >"$out"
	systemd-run --quiet --unit "$unit" -p StandardOutput="append:$out" -p StandardError="append:$out" \
		sh "$dist/install.sh" --domain $domain --no-tls --from "$dist" --version "$version" "${trust[@]}"
	until "$@"; do
		# Only a definite answer counts: systemctl gets none for a moment
		# while an upgrade re-executes systemd.
		case $(systemctl show -p ActiveState --value "$unit" 2>/dev/null || true) in
		inactive | failed) why="the installer ended by itself, $(systemctl show -p Result -p ExecMainStatus "$unit" | paste -sd ' ' -)," ;;
		esac
		[ "$SECONDS" -lt "$end" ] || why="the installer was still running after 20 minutes"
		if [ -n "$why" ]; then
			tail -n 200 "$out"
			fail "$why before: $name"
		fi
		sleep 0.05
	done
	systemctl kill --signal=KILL "$unit" || fail "the installer was over at: $name"
	while systemctl is-active --quiet "$unit"; do sleep 0.1; done
	systemctl reset-failed "$unit" 2>/dev/null || true
	if systemctl is-enabled --quiet hanrel 2>/dev/null; then fail "an interrupted install counts as installed"; fi
	pass "killed at: $name"
}
unpacking() { [[ $(dpkg-query -W -f '${db:Status-Status}' docker-ce 2>/dev/null) =~ ^(half-installed|unpacked|half-configured|triggers-awaited|triggers-pending|installed)$ ]]; }
starting() { [[ $(systemctl show -p ActiveState --value hanrel 2>/dev/null) =~ ^(activating|active)$ ]]; }
unit=/home/hanrel/.config/systemd/user/docker.service

interrupted "dpkg unpacks Docker" unpacking
# What a kill inside useradd leaves: the user, without a home.
useradd --system --user-group --no-create-home --home-dir /home/hanrel --shell /usr/sbin/nologin hanrel
interrupted "Docker's unit file is there" test -e "$unit"
# What a kill or a power cut at that moment can leave: the file, but empty.
runuser -u hanrel -- truncate -s 0 "$unit"
interrupted "hanrel starts" starting

log=$(mktemp)
sh "$dist/install.sh" --domain $domain --no-tls --from "$dist" --version "$version" "${trust[@]}" 2>&1 | tee "$log"
if grep -qE '[0-9a-f]{64}' "$log"; then fail "an unattended install wrote a token to its log"; fi
token=$(runuser -u hanrel -- hanrel token bootstrap --data /var/lib/hanrel)
[[ $token =~ ^[0-9a-f]{64}$ ]] || fail "no admin token"
[ "$(hanrel version)" = "$version" ] || fail "hanrel version"
systemctl is-active --quiet hanrel || fail "hanrel is not running"
systemctl is-enabled --quiet hanrel hanrel-egress || fail "units not enabled"
journalctl --no-pager >"$log.journal"
grep -q 'hanrel serving' "$log.journal" || fail "the journal was not read"
if grep -q "$token" "$log.journal"; then fail "the admin token is in the journal"; fi
pass "installed after three interrupted runs; token not in the journal"
if systemctl is-active --quiet docker.service || systemctl is-enabled --quiet docker.service; then fail "the rootful Docker daemon was left on"; fi
if sh "$dist/install.sh" --domain $domain --no-tls --from "$dist" --version "$version" "${trust[@]}" &>/dev/null; then fail "a second install ran"; fi

pid=$(systemctl show -p MainPID --value hanrel)
[ "$(stat -c %U "/proc/$pid")" = hanrel ] || fail "hanrel does not run as hanrel"
grep -qE '^CapEff:\s*0000000000000400$' "/proc/$pid/status" || fail "capabilities: $(grep ^Cap "/proc/$pid/status")"
grep -qE '^NoNewPrivs:\s*1$' "/proc/$pid/status" || fail "no_new_privs is off"
[ "$(stat -c '%U %a' /var/lib/hanrel)" = "hanrel 700" ] || fail "data directory: $(stat -c '%U %a' /var/lib/hanrel)"
[ "$(stat -c '%U %a' /usr/local/lib/hanrel/current/hanrel)" = "root 755" ] || fail "hanrel can replace its own binary"
pass "runs as hanrel with CAP_NET_BIND_SERVICE only"

# The dashboard is in the binary: its page, and the script that page loads.
page=$(curl -fsS http://127.0.0.1:7070/) || fail "no dashboard"
script=$(sed -n 's/.*src="\(\/assets\/[^"]*\.js\)".*/\1/p' <<<"$page" | head -n 1)
[ -n "$script" ] || fail "the dashboard page loads no script: $page"
curl -fsS -o /dev/null "http://127.0.0.1:7070$script" || fail "the dashboard's script is missing"
pass "the dashboard is served"

# A hanrel that was taken over points the files setup.sh needs from it at a
# secret of root's. Running setup.sh again, as an update does, must neither
# read it nor pass it on.
secret=$(head -c 24 /dev/urandom | base64 | tr -d '+/=')
echo "$secret" >/root/only-root
chmod 600 /root/only-root
uid=$(id -u hanrel)
state=/run/user/$uid/dockerd-rootless
pidfile=$(runuser -u hanrel -- cat "$state/child_pid")
runuser -u hanrel -- ln -sf /root/only-root "$state/child_pid"
if out=$(/usr/local/lib/hanrel/current/install/setup.sh --offline 2>&1); then fail "setup.sh accepted a planted child_pid"; fi
# Denied: it was hanrel who tried to read it. Root would have succeeded.
grep -q 'child_pid: Permission denied' <<<"$out" || fail "planted child_pid: $out"
if grep -q "$secret" <<<"$out"; then fail "setup.sh printed a root only file"; fi
runuser -u hanrel -- sh -c 'rm -f "$1" && printf %s "$2" >"$1"' sh "$state/child_pid" "$pidfile"
/usr/local/lib/hanrel/current/install/setup.sh --offline >/dev/null
pass "setup.sh reads nothing for hanrel that hanrel cannot read"

# A real build and container under the unit (PrivateTmp, ProtectSystem):
# GitHub's own static demo page.
export HANREL_TOKEN=$token
hanrel project create demo --repo https://github.com/octocat/Spoon-Knife.git >/dev/null
if ! hanrel deploy demo --wait; then
	hanrel logs --build "$(hanrel deploys demo | sed -n 's/.*"id": "\(.*\)".*/\1/p' | head -1)" || true
	journalctl --no-pager -n 50 -u hanrel
	fail "deploy"
fi
page=$(curl -fsS -H "Host: demo.$domain" http://127.0.0.1/)
grep -qi 'fork' <<<"$page" || fail "the app is not served"
pass "deployed and served an app"
echo "$token" >/root/hanrel-test-token
