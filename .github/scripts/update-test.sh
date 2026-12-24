#!/bin/bash
# Prove hanrel update, as root, on the host installer-test.sh left behind (CI
# job installer): v0.0.1 installed, an app "demo" live, the admin token in
# /root/hanrel-test-token.
#
#   update-test.sh DIR
#
# DIR holds the signed releases v0.0.2 (good), v0.0.3 (damages the database
# and exits), v0.0.4 (reports ready, then dies), v0.0.5 (brings no app up),
# v0.0.6 (good) and v0.0.7 (its app is away for 5 seconds soon after the start); see sign-test-release.sh.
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

# As on a server installed before the floor was required at boot: the update
# brings it. The running user manager, and so every app, is left alone.
rm -r "/etc/systemd/system/user@$(id -u hanrel).service.d" /usr/local/libexec/hanrel/require-host-floor
systemctl daemon-reload
manager=$(systemctl show -p MainPID --value "user@$(id -u hanrel)")
dockerd=$(pgrep -u hanrel -x dockerd)
hanrel update --from "$releases/v0.0.2" --version v0.0.2
works v0.0.2 "updated"
[ "$(pgrep -u hanrel -x dockerd)" = "$dockerd" ] || fail "the update restarted Docker, and so every app"
[ "$(systemctl show -p MainPID --value "user@$(id -u hanrel)")" = "$manager" ] || fail "the update restarted hanrel's user manager"
if hanrel update --from "$releases/v0.0.1" --version v0.0.1 &>/dev/null; then fail "downgraded"; fi
works v0.0.2 "a downgrade is refused"

reverts v0.0.3 "a version that damages the database and exits"
[ "$(cat /var/lib/hanrel/hanrel.db.failed-v0.0.3.*)" = damaged ] || fail "the failed version's database was not kept"
since=$(date +%s)
reverts v0.0.4 "a version that reports ready and dies"
journalctl --sync
journalctl --no-pager --since "@$since" -u hanrel >/tmp/dies.log
[ "$(grep -c 'hanrel is ready' /tmp/dies.log)" -ge 2 ] || fail "it died before it was ready, so this proves nothing" # it, then v0.0.2

# A second attempt at a version that failed before brings back today's data,
# not that of the first attempt.
hanrel project create between --repo https://github.com/octocat/Spoon-Knife.git >/dev/null
reverts v0.0.3 "a second attempt at a failed version"
page=$(hanrel project list)
grep -q '"name": "between"' <<<"$page" || fail "the revert restored the data of an earlier attempt"

# The way back works when the old version's host setup does not (a package
# mirror that is down, for one).
setup=/usr/local/lib/hanrel/current/install/setup.sh
cp "$setup" /root/setup.sh.good
sed -i '2i echo "mirror unreachable" >&2; exit 1' "$setup"
reverts v0.0.4 "a revert whose host setup fails"
cp /root/setup.sh.good "$setup"

# Too little space for the copy: refused with nothing touched.
free=$(($(df --output=avail -B1 /var/lib/hanrel | tail -n 1)))
fallocate -l $((free - 50 * 1048576)) /var/lib/hanrel-test-filler
before=$(pid)
if out=$(hanrel update --from "$releases/v0.0.4" --version v0.0.4 2>&1); then fail "updated without space"; fi
rm /var/lib/hanrel-test-filler
grep -q "not enough free space" <<<"$out" || fail "full disk: $out"
[ "$(pid)" = "$before" ] || fail "an update without space restarted hanrel"
works v0.0.2 "too little disk space is refused"

# An older database put back by hand: the app it does not know goes, with its
# place on the network; everything it knows is served as before.
in_docker() { (cd / && runuser -u hanrel -- env DOCKER_HOST="unix:///run/user/$(id -u hanrel)/docker.sock" docker "$@"); }
data=/var/lib/hanrel
put_back() { # FILE: hanrel is stopped, and its database replaced by a copy of FILE
	systemctl stop hanrel
	rm -f $data/hanrel.db-wal $data/hanrel.db-shm
	runuser -u hanrel -- cp "$1" $data/hanrel.db
}
runuser -u hanrel -- hanrel snapshot --data $data $data/older.db
hanrel project create late --repo https://github.com/octocat/Spoon-Knife.git >/dev/null
hanrel deploy late --wait >/dev/null || fail "deploy late"
[ -n "$(in_docker ps -q --filter name=hanrel-late-)" ] || fail "late does not run"
runuser -u hanrel -- hanrel snapshot --data $data $data/newer.db
put_back $data/older.db
systemctl start hanrel || fail "hanrel does not start with an older database"
[ -z "$(in_docker ps -aq --filter name=hanrel-late-)" ] || fail "a container the older database does not know still runs"
works v0.0.2 "an older database put back: the app it does not know is stopped"

# An empty database: hanrel refuses, and stops nobody's app.
demo=$(in_docker ps -q --filter name=hanrel-demo-)
[ -n "$demo" ] || fail "demo does not run"
systemctl stop hanrel
mv $data/hanrel.db $data/aside.db
rm -f $data/hanrel.db-wal $data/hanrel.db-shm
if systemctl start hanrel; then fail "hanrel started with an empty database"; fi
systemctl stop hanrel
journalctl --no-pager -n 50 -u hanrel >/tmp/empty.log
grep -q -- '--remove-unknown-containers' /tmp/empty.log || fail "no word of how to go on: $(cat /tmp/empty.log)"
[ "$(in_docker ps -q --filter name=hanrel-demo-)" = "$demo" ] || fail "an empty database stopped demo"
put_back $data/aside.db
systemctl start hanrel || fail "hanrel does not start with its own database again"
works v0.0.2 "an empty database is refused and stops nothing"

# Somebody removes a live app's container behind hanrel: it is back within a
# minute or two, by itself.
in_docker rm -f "$(in_docker ps -q --filter name=hanrel-demo-)" >/dev/null
for _ in $(seq 30); do
	if curl -fsS -o /dev/null -H "Host: demo.apps.example.test" http://127.0.0.1/ 2>/dev/null; then break; fi
	sleep 5
done
works v0.0.2 "a removed container is started again"
journalctl --no-pager -n 50 -u hanrel >/tmp/reconcile.log
grep -q 'a live service was down' /tmp/reconcile.log || fail "the repair is not in the log: $(cat /tmp/reconcile.log)"

# hanrel itself is well after the update, but no app is.
reverts v0.0.5 "a version that brings no app up" "none of the apps that answered before it does: demo"

# The only app was broken before the update, so it says nothing about it: its
# processes are stopped, and the container goes on.
container=$(in_docker ps -q --filter name=hanrel-demo-)
frozen=$(in_docker top "$container" -eo pid | tail -n +2)
# shellcheck disable=SC2086 # one word per process
kill -STOP $frozen
if curl -fsS -m 3 -o /dev/null -H "Host: demo.apps.example.test" http://127.0.0.1/; then fail "demo is not broken"; fi
hanrel update --from "$releases/v0.0.6" --version v0.0.6 || fail "a box whose only app was broken cannot be updated"
[ "$(in_docker ps -q --filter name=hanrel-demo-)" = "$container" ] || fail "the broken app's container was replaced, so this proves nothing"
# shellcheck disable=SC2086
kill -CONT $frozen
works v0.0.6 "a box whose only app was broken before is updated"

# The only app is away for a moment while hanrel looks: no reason to go back.
started=$(in_docker inspect -f '{{.State.StartedAt}}' "$container")
hanrel update --from "$releases/v0.0.7" --version v0.0.7 || fail "a short hiccup of the only app reverted the update"
[ "$(in_docker inspect -f '{{.State.StartedAt}}' "$container")" != "$started" ] || fail "the app was never away, so this proves nothing"
works v0.0.7 "an update whose only app is away for a moment stands"
