#!/bin/bash
# Prove that hanrel update judges a version by the apps it brings up, as root,
# on a clean host (CI job installer-part, on a runner of its own for its time):
#
#   update-apps-test.sh DIR
#
# DIR holds the signed releases v0.0.1, v0.0.2 (good), v0.0.5 (brings no app
# up), v0.0.6 (good) and v0.0.7 (its app is away for 5 seconds soon after the
# start), and cosign.pub; see sign-test-release.sh.
set -euo pipefail
# shellcheck source=.github/scripts/update-lib.sh
. "$(dirname "$0")/update-lib.sh"

# What installer-test.sh and update-test.sh prove at length: v0.0.2 with an app.
sh "$releases/v0.0.1/install.sh" --domain apps.example.test --no-tls --from "$releases/v0.0.1" --version v0.0.1 --trust-key "$releases/cosign.pub"
HANREL_TOKEN=$(runuser -u hanrel -- hanrel token bootstrap --data /var/lib/hanrel)
export HANREL_TOKEN
hanrel project create demo --repo https://github.com/octocat/Spoon-Knife.git >/dev/null
hanrel deploy demo --wait || fail "deploy"
hanrel update --from "$releases/v0.0.2" --version v0.0.2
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

# The only app is away for a moment while hanrel looks: no reason to go back.
started=$(in_docker inspect -f '{{.State.StartedAt}}' "$container")
hanrel update --from "$releases/v0.0.7" --version v0.0.7 || fail "a short hiccup of the only app reverted the update"
[ "$(in_docker inspect -f '{{.State.StartedAt}}' "$container")" != "$started" ] || fail "the app was never away, so this proves nothing"
works v0.0.7 "an update whose only app is away for a moment stands"
