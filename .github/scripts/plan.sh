#!/bin/bash
# CI only: must this run do the Docker jobs' work? Writes docker=true or false
# to GITHUB_OUTPUT. Each such job asks in a step of its own and never through
# "needs": GitHub takes a required check that was skipped for a green one.
#
# false for a pull request into main that changes nothing but Markdown files in
# docs/ or at the top, and for a push to main whose exact tree was green in full
# already (full-run.sh). Everything else, and every doubt, is true. So is a pull
# request into another branch: retargeted to main later, it brings that branch's
# code along, and nothing runs again.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
docker=true why="this run does everything"
case $GITHUB_EVENT_NAME in
pull_request)
	# HEAD is GitHub's merge of the pull request into its base, HEAD^1.
	# Plain files only (mode 100644): a symlink can bring in anything.
	if [ "${GITHUB_BASE_REF:-}" = main ] && git rev-parse -q --verify 'HEAD^2' >/dev/null &&
		files=$(git diff --raw --no-renames HEAD^1 HEAD) && [ -n "$files" ] &&
		! grep -qvE $'^:(000000|100644) (000000|100644) [^\t]*\t(docs/([A-Za-z0-9._-]+/)*)?[A-Za-z0-9._-]+\\.md$' <<<"$files"; then
		docker=false why="only Markdown changed"
	fi
	;;
push)
	if run=$("$here/full-run.sh" HEAD); then docker=false why="the same tree was green in full: $run"; fi
	;;
esac
echo "docker=$docker ($why)"
echo "docker=$docker" >>"$GITHUB_OUTPUT"
