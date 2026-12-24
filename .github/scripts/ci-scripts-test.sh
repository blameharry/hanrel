#!/bin/bash
# Checks the scripts that decide what CI leaves out and what counts as green
# (job lint; needs only git): plan.sh, full-run.sh, rootless-gate.sh, and the
# retries of apt-fetch.sh. gh and apt-get are stand-ins.
# shellcheck disable=SC2016 # the stand-ins expand their own variables
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
mkdir "$tmp/bin" "$tmp/repo"
export PATH="$tmp/bin:$PATH" GITHUB_OUTPUT=$tmp/output GITHUB_REPOSITORY=o/r GITHUB_BASE_REF=main
script() { cat >"$tmp/bin/$1"; chmod +x "$tmp/bin/$1"; }

cd "$tmp/repo"
g() { git -c user.name=t -c user.email=t@t -c commit.gpgsign=false -c init.defaultBranch=main "$@"; }
g init -q
mkdir -p docs/a cmd
echo 1 | tee README.md docs/a/x.md cmd/main.go docs/tool.sh >/dev/null
g add . && g commit -q -m base

# plan EVENT WANT NAME
plan() {
	: >"$GITHUB_OUTPUT"
	GITHUB_EVENT_NAME=$1 "$here/plan.sh" >/dev/null 2>&1 || true
	[ "$(cat "$GITHUB_OUTPUT")" = "docker=$2" ] || fail "plan: $3: $(cat "$GITHUB_OUTPUT"), want docker=$2"
}
# pr NAME WANT COMMAND...: the merge of a pull request that runs COMMAND
pr() {
	local name=$1 want=$2
	shift 2
	g checkout -q -B pr main
	"$@"
	g add -A && g commit -q --allow-empty -m "$name"
	g checkout -q -B merge main && g merge -q --no-ff -m merge pr
	plan pull_request "$want" "$name"
}
write() { for f; do mkdir -p "$(dirname "$f")"; echo 2 >"$f"; done; }
pr "Markdown only" false write README.md docs/a/x.md docs/new.md
# Stacked on a code branch: once retargeted to main, nothing runs again.
GITHUB_BASE_REF=feature pr "Markdown only, into another branch" true write README.md
GITHUB_BASE_REF='' pr "Markdown only, base unknown" true write README.md
pr "code" true write cmd/main.go
pr "Markdown and code" true write README.md cmd/main.go
pr "a script in docs" true write docs/tool.sh
pr "Markdown elsewhere" true write test/e2e/testdata/README.md
pr "code renamed to Markdown" true git mv cmd/main.go docs/main.md
pr "code removed" true git rm -q cmd/main.go
pr "a strange name" true write $'docs/a\nb.md'
pr "a symlink named like Markdown" true ln -s ../cmd/main.go docs/link.md
pr "Markdown turned into a symlink" true ln -sf cmd/main.go README.md
pr "nothing" true true
g checkout -q pr
plan pull_request true "no merge commit"
plan workflow_dispatch true "by hand"

# main: only for the same tree, proved by a green full run.
pr "code" true write cmd/main.go
merge=$(git rev-parse merge) head=$(git rev-parse pr) tree=$(git rev-parse 'merge^{tree}')
script gh <<'G'
#!/bin/bash
case $2 in
*"artifacts?name=full-run-$TREE&"*) json=$ARTIFACTS ;;
*/artifacts*) json='{"artifacts":[]}' ;;
*/runs/7) json=$RUN ;;
*/runs/7/jobs*) json=$JOBS ;;
*) exit 1 ;;
esac
[ "$3" = --jq ] && jq -r "$4" <<<"$json"
G
defaults() {
	export TREE=$tree RUN='{"path":".github/workflows/ci.yml","conclusion":"success","event":"pull_request"}'
	ARTIFACTS='{"artifacts":[{"expired":false,"workflow_run":{"id":7,"head_sha":"'$head'","repository_id":1,"head_repository_id":1}}]}'
	JOBS=$(sed -n '/^required=(/,/)$/p' "$here/full-run.sh" | bash -c 'eval "$(cat)"; printf "%s\n" "${required[@]}"' | jq -Rn '{jobs: [inputs | {name: ., conclusion: "success"}]}')
	export ARTIFACTS JOBS
}
g checkout -q merge
defaults
[ "$(jq '.jobs | length' <<<"$JOBS")" = 13 ] || fail "full-run.sh does not name 13 required checks"
plan push false "the same tree, green in full"
[ "$("$here/full-run.sh" "$merge")" = https://github.com/o/r/actions/runs/7 ] || fail "full-run.sh does not print the run"
refused() { plan push true "$1"; defaults; }
TREE=other refused "another tree"
ARTIFACTS=${ARTIFACTS/'"head_repository_id":1'/'"head_repository_id":2'} refused "a fork"
ARTIFACTS=${ARTIFACTS/"$head"/"$(git rev-parse main)"} refused "a commit that was not merged here"
ARTIFACTS=${ARTIFACTS/'"expired":false'/'"expired":true'} refused "an expired artifact"
RUN=${RUN/success/failure} refused "a red run"
RUN=${RUN/success/null} refused "a run that goes on"
RUN=${RUN/ci.yml/other.yml} refused "another workflow"
JOBS=$(jq '.jobs[4].conclusion = "skipped"' <<<"$JOBS") refused "a required check that was skipped"
JOBS=$(jq 'del(.jobs[12])' <<<"$JOBS") refused "a required check that is missing"
printf '#!/bin/sh\nexit 1\n' >"$tmp/bin/gh"
plan push true "GitHub's API is down"

# gate WANT NAME RESULT DOCKER ALL GATES EGRESS REST
gate() {
	local got=red
	if RESULT=$3 DOCKER=$4 ALL=$5 GATES=$6 EGRESS=$7 REST=$8 "$here/rootless-gate.sh" &>/dev/null; then got=green; fi
	[ "$got" = "$1" ] || fail "gate: $2: $got, want $1"
}
gate green "each once" success true "b:A e:A e:B e:C" "b:A e:A" "e:B" "e:C"
gate red "one did not run" success true "b:A e:A e:B e:C" "b:A" "e:B" "e:C"
gate red "one ran twice" success true "b:A e:A e:B" "b:A e:A" "e:B" "e:A"
gate red "a part says nothing" success true "b:A e:A" "b:A" "" "e:A"
gate red "no list" success true "" "b:A" "e:B" "e:C"
for r in failure cancelled skipped ""; do gate red "parts: $r" "$r" false "" "" "" ""; done
gate green "nothing to do" success false "" "" "" ""
gate red "nothing ran, and nobody said why" success "" "" "" "" ""
gate red "the parts disagree" success false "b:A e:A" "b:A" "" "e:A"

# The third try works; the first mirror is dropped, the others stay.
script apt-get <<'A'
#!/bin/bash
echo x >>"$APT_ETC/tries"
case $(wc -l <"$APT_ETC/tries") in *1) exit 100 ;; *2) exec sleep 30 ;; esac
A
export APT_ETC=$tmp/apt APT_LIMIT=1 APT_PAUSE=0
mkdir -p "$APT_ETC/apt.conf.d"
printf 'http://azure.example/\tpriority:1\nhttp://other.example/\tpriority:2\n' >"$APT_ETC/apt-mirrors.txt"
command -v timeout >/dev/null || fail "needs timeout (coreutils)"
"$here/apt-fetch.sh" &>/dev/null || fail "apt-fetch.sh gave up"
[ "$(wc -l <"$APT_ETC/tries" | tr -d ' ')" = 3 ] || fail "apt-fetch.sh: not 3 tries"
[ "$(cat "$APT_ETC/apt-mirrors.txt")" = $'http://other.example/\tpriority:2' ] || fail "mirrors: $(cat "$APT_ETC/apt-mirrors.txt")"
script apt-get <<<$'#!/bin/sh\nexit 100'
if "$here/apt-fetch.sh" &>/dev/null; then fail "apt-fetch.sh hides an apt that never works"; fi
echo "the CI scripts do what they say"
