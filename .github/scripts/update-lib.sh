# shellcheck shell=bash
# For update-test.sh and update-apps-test.sh, which source it with DIR, the
# signed releases, as their first argument.
releases=$(realpath "$1")
fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok: $*"; }
pid() { systemctl show -p MainPID --value hanrel; }

# works VERSION WHAT: that version serves the app and still has its data.
works() {
	local page
	[ "$(hanrel version)" = "$1" ] || fail "$2: hanrel is $(hanrel version), want $1"
	systemctl is-active --quiet hanrel || fail "$2: hanrel is not running"
	page=$(curl -fsS -H "Host: demo.apps.example.test" http://127.0.0.1/) || fail "$2: the app is down"
	grep -qi fork <<<"$page" || fail "$2: the app serves something else"
	page=$(hanrel project list)
	grep -q '"name": "demo"' <<<"$page" || fail "$2: the project is gone"
	if [ "$1" != v0.0.1 ]; then floor_required "$2"; fi
	pass "$2"
}
# floor_required WHAT: hanrel's user manager, and nobody else's, needs the
# host egress floor at its next start.
floor_required() {
	local uid
	uid=$(id -u hanrel)
	systemctl show -p DropInPaths --value "user@$uid" | grep hanrel-floor.conf >/dev/null || fail "$1: the user manager does not require the floor"
	if systemctl show -p DropInPaths --value user@0 | grep hanrel >/dev/null; then fail "$1: root's user manager is changed too"; fi
	/usr/local/libexec/hanrel/require-host-floor || fail "$1: the floor is not loaded"
}
# reverts VERSION WHAT [WHY]: the update fails, says so and why, and v0.0.2 runs again.
reverts() {
	local out
	if out=$(hanrel update --from "$releases/$1" --version "$1" 2>&1); then fail "$2: reported success: $out"; fi
	grep -q "v0.0.2 is running again" <<<"$out" || fail "$2: $out"
	[ -z "${3:-}" ] || grep -q "health check (.*$3" <<<"$out" || fail "$2: not said why: $out"
	works v0.0.2 "$2: reverted"
}
in_docker() { (cd / && runuser -u hanrel -- env DOCKER_HOST="unix:///run/user/$(id -u hanrel)/docker.sock" docker "$@"); }
