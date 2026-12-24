#!/bin/bash
# Prints the URL of a CI run that tested the exact tree of COMMIT in full and
# was green, or fails. CI asks it on main (plan.sh); ask it before tagging a
# release:
#   GH_TOKEN=... .github/scripts/full-run.sh COMMIT
#
# The job rootless leaves an artifact full-run-<tree> when nothing was left out.
# That name alone proves nothing, so the run must also be: of ci.yml, of this
# repository and not a fork, for COMMIT itself or the branch it merged, and
# green, with every required check there and green. The same tree has the same
# workflow files.
set -euo pipefail
repo=${GITHUB_REPOSITORY:-blameharry/hanrel}
required=(lint test web acme rootless
	"integration (build)" "integration (rest)"
	"installer (ubuntu-24.04)" "installer (ubuntu-24.04-arm)"
	"nextjs (14, ubuntu-24.04)" "nextjs (15, ubuntu-24.04)" "nextjs (16, ubuntu-24.04)" "nextjs (16, ubuntu-24.04-arm)")
commit=$(git rev-parse --verify "$1^{commit}")
tree=$(git rev-parse --verify "$commit^{tree}")
merged=$(git rev-parse -q --verify "$commit^2" || true)
found=$(gh api "repos/$repo/actions/artifacts?name=full-run-$tree&per_page=100" \
	--jq '.artifacts[] | select(.expired | not) | .workflow_run | select(.repository_id == .head_repository_id) | "\(.id) \(.head_sha)"')
while read -r id sha; do
	[ -n "$id" ] || continue
	[ "$sha" = "$commit" ] || [ "$sha" = "$merged" ] || continue
	run=$(gh api "repos/$repo/actions/runs/$id" --jq '"\(.path) \(.conclusion) \(.event)"')
	case ${run#.github/workflows/ci.yml success } in push | pull_request | workflow_dispatch) ;; *) continue ;; esac
	green=$(gh api "repos/$repo/actions/runs/$id/jobs?filter=latest&per_page=100" --jq '.jobs[] | select(.conclusion == "success") | .name')
	for name in "${required[@]}"; do grep -qxF -- "$name" <<<"$green" || continue 2; done
	echo "https://github.com/$repo/actions/runs/$id"
	exit 0
done <<<"$found"
echo "no green full run of tree $tree" >&2
exit 1
