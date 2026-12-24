#!/bin/bash
# Prove that hanrel update judges a version by the apps it brings up, as root,
# on a clean host (CI job installer-part, on a runner of its own for its time):
#
#   update-apps-test.sh DIR
#
# DIR holds the signed releases v0.0.2 (good), v0.0.5 (brings no app up) and
# v0.0.6 (good), and cosign.pub; see sign-test-release.sh. update-test.sh has the
# case of an app that is away for a moment, since it has the time.
set -euo pipefail
# shellcheck source=.github/scripts/update-lib.sh
. "$(dirname "$0")/update-lib.sh"

# installer-test.sh proves the install at length.
sh "$releases/v0.0.2/install.sh" --domain apps.example.test --no-tls --from "$releases/v0.0.2" --version v0.0.2 --trust-key "$releases/cosign.pub"
HANREL_TOKEN=$(runuser -u hanrel -- hanrel token bootstrap --data /var/lib/hanrel)
export HANREL_TOKEN
hanrel project create demo --repo https://github.com/octocat/Spoon-Knife.git >/dev/null
hanrel deploy demo --wait || fail "deploy"
works v0.0.2 "before"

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
