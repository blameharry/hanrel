#!/bin/sh
# CI only: build VERSION for this machine's architecture into DIR/VERSION and
# sign it with a throwaway key (DIR/cosign.pub), without a transparency log.
#   sign-test-release.sh DIR VERSION [exit|die|mute|hiccup]
# The third argument makes a genuine release that does not work, for the
# update test: serve damages the database and exits at once, or reports ready
# (about 26 seconds after its start, 24 of them for its look at the apps) and is
# gone soon after, or is fine itself but brings no app up, or its app is away for
# 5 seconds while hanrel looks.
set -eu
dir=$1 version=$2 broken=${3:-}
arch=$(dpkg --print-architecture)
repo=$(cd "$(dirname "$0")/../.." && pwd)
mkdir -p "$dir"
"$repo/scripts/build-release.sh" "$version" "$dir/$version" "linux/$arch"
if [ -n "$broken" ]; then
	x=$(mktemp -d)
	archive=$dir/$version/hanrel_${version}_linux_$arch.tar.gz
	tar -xzf "$archive" -C "$x"
	mv "$x/hanrel" "$x/hanrel-real"
	case $broken in
	exit) serve='echo damaged >/var/lib/hanrel/hanrel.db; exit 1' ;;
	mute) serve='(while sleep 0.1; do for c in $(docker ps -q --filter name=hanrel-demo-); do docker kill "$c"; done; done) >/dev/null 2>&1 & exec "$real" "$@"' ;;
	hiccup) serve='(sleep 6; c=$(docker ps -q --filter name=hanrel-demo-); docker stop -t 1 "$c"; sleep 5; docker start "$c") >/dev/null 2>&1 & exec "$real" "$@"' ;;
	die) serve='(sleep 31; kill $$) & exec "$real" "$@"' ;;
	esac
	cat >"$x/hanrel" <<BROKEN
#!/bin/sh
real=\$(dirname "\$(readlink -f "\$0")")/hanrel-real
if [ "\${1:-}" = serve ]; then $serve; fi
exec "\$real" "\$@"
BROKEN
	chmod 0755 "$x/hanrel"
	tar --owner=0 --group=0 -C "$x" -czf "$archive" .
	(cd "$dir/$version" && sha256sum -- hanrel_* install.sh >checksums.txt)
fi
"$repo/.github/scripts/sign-release.sh" "$dir/$version" "$dir"
