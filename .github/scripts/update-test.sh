#!/bin/bash
# Prove hanrel update, as root, on the host installer-test.sh left behind (CI
# job installer): v0.0.1 installed, an app "demo" live, the admin token in
# /root/hanrel-test-token.
#
#   update-test.sh DIR
#
# DIR holds the signed releases v0.0.2 (good), v0.0.3 (damages the database
# and exits) and v0.0.4 (reports ready, then dies); see sign-test-release.sh.
set -euo pipefail
releases=$(realpath "$1")
arch=$(dpkg --print-architecture)
HANREL_TOKEN=$(cat /root/hanrel-test-token)
export HANREL_TOKEN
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
	pass "$2"
}
# reverts VERSION WHAT: the update fails, says so, and v0.0.2 runs again.
reverts() {
	local out
	if out=$(hanrel update --from "$releases/$1" --version "$1" 2>&1); then fail "$2: reported success: $out"; fi
	grep -q "v0.0.2 is running again" <<<"$out" || fail "$2: $out"
	works v0.0.2 "$2: reverted"
}

works v0.0.1 "before"
bad=$(mktemp -d)
cp "$releases/v0.0.2/"* "$bad/"
printf x >>"$bad/hanrel_v0.0.2_linux_$arch.tar.gz"
before=$(pid)
if out=$(hanrel update --from "$bad" --version v0.0.2 2>&1); then fail "a tampered update was applied"; fi
grep -q REFUSED <<<"$out" || fail "tampered update: $out"
[ "$(pid)" = "$before" ] || fail "a refused update restarted hanrel"
works v0.0.1 "a tampered update is refused without touching the running version"
if runuser -u hanrel -- hanrel update --from "$releases/v0.0.2" --version v0.0.2 &>/dev/null; then fail "the hanrel user updated hanrel"; fi

hanrel update --from "$releases/v0.0.2" --version v0.0.2
works v0.0.2 "updated"
if hanrel update --from "$releases/v0.0.1" --version v0.0.1 &>/dev/null; then fail "downgraded"; fi
works v0.0.2 "a downgrade is refused"

reverts v0.0.3 "a version that damages the database and exits"
[ "$(cat /var/lib/hanrel/hanrel.db.failed-v0.0.3)" = damaged ] || fail "the failed version's database was not kept"
reverts v0.0.4 "a version that reports ready and dies"
