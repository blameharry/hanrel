#!/bin/bash
# CI only: one part of the rootless tests (job rootless-part), about 5.5 min each:
#   rootless-part.sh gates|egress|rest
# "rest" is every end to end test the other two do not name, so a new test is
# always in a part. What ran goes to GITHUB_OUTPUT for rootless-gate.sh.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
part=$1
in_gates='^(TestPollingFlow|TestServiceAddresses)$'
# The egress tests restart Docker and count refused packets: never beside another test.
in_egress='^(TestEgress.*|TestStartFailures|TestDeployDirectory)$'
log=$(mktemp)
binary() { # NAME TAGS PACKAGE: /tmp/NAME/test, beside a copy of its testdata
	mkdir -p "/tmp/$1"
	go test -c -tags "$2" -o "/tmp/$1/test" "$3"
	cp -R "$3/testdata" "/tmp/$1/"
	chmod -R a+rX "/tmp/$1"
}
run() { # NAME [ARGS...]
	local name=$1
	shift
	"$here/as-hanrel.sh" "/tmp/$name" "/tmp/$name/test" -test.v -test.timeout 15m "$@" 2>&1 | tee "$log"
	sed -nE "s|^=== RUN +(Test[^/ ]+)\$|$name:\\1|p" "$log" >>/tmp/ran
}
: >/tmp/ran
binary e2e rootless,integration ./test/e2e
case $part in
gates)
	# TestRailpackGate, TestBuilderGate (the scoped rootless BuildKit containers
	# under Ubuntu's AppArmor userns restriction; the local box has no AppArmor)
	# and the builder isolation tests, with the package's unit tests.
	binary build rootless ./internal/build
	run build
	run e2e -test.run "$in_gates"
	/tmp/build/test -test.list '^Test' | sed 's/^/build:/' >/tmp/all
	/tmp/e2e/test -test.list '^Test' | sed 's/^/e2e:/' >>/tmp/all
	echo "all=$(paste -sd ' ' /tmp/all)" >>"$GITHUB_OUTPUT"
	;;
# TestEgressHostFloor and TestEgressFailClosed delete the Layer 1 table and
# restart Docker (also on failure), so the tests after them see it loaded again.
egress) run e2e -test.run "$in_egress" ;;
rest) run e2e -test.skip "$in_gates|$in_egress" ;;
*) echo "no part $part" >&2; exit 2 ;;
esac
echo "$part=$(paste -sd ' ' /tmp/ran)" >>"$GITHUB_OUTPUT"
