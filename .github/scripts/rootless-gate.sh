#!/bin/bash
# CI only (job rootless): green only if every part was, and every test of the
# two packages ran exactly once over all of them. From the parts: RESULT, ALL
# (what the binaries hold), GATES, EGRESS and REST (what ran), and DOCKER from
# plan.sh, "false" when the parts had nothing to do.
set -euo pipefail
[ "$RESULT" = success ] || { echo "the parts of rootless: $RESULT" >&2; exit 1; }
if [ "$DOCKER" = false ] && [ -z "$ALL$GATES$EGRESS$REST" ]; then
	echo "nothing to do: see the step plan of the parts"
	exit 0
fi
for v in ALL GATES EGRESS REST; do [ -n "${!v}" ] || { echo "nothing from $v" >&2; exit 1; }; done
words() { tr -s ' ' '\n' <<<"$*" | sed '/^$/d' | LC_ALL=C sort; }
if ! diff <(words "$ALL") <(words "$GATES $EGRESS $REST"); then
	echo "not every test ran exactly once (< did not run, > ran twice)" >&2
	exit 1
fi
echo "$(words "$ALL" | wc -l) tests, each ran exactly once"
