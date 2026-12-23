#!/bin/sh
# CI only: build VERSION for this machine's architecture into DIR/VERSION and
# sign it with a throwaway key (DIR/cosign.pub), without a transparency log.
#   sign-test-release.sh DIR VERSION [exit|die]
# The third argument makes a genuine release that does not work, for the
# update test: serve damages the database and exits at once, or reports
# ready and is gone 5 seconds later.
set -eu
dir=$1 version=$2 broken=${3:-}
arch=$(dpkg --print-architecture)
repo=$(cd "$(dirname "$0")/../.." && pwd)
mkdir -p "$dir"
cd "$dir"
export COSIGN_PASSWORD=
if [ ! -e cosign ]; then
	# The version and sha256 install.sh pins.
	pin() { sed -n "s/^$1=//p" "$repo/install/install.sh"; }
	curl -fsSL --retry 5 -o cosign "https://github.com/sigstore/cosign/releases/download/$(pin cosign_version)/cosign-linux-$arch"
	echo "$(pin "cosign_sha_$arch")  cosign" | sha256sum -c -
	chmod 0755 cosign
	./cosign generate-key-pair
fi
"$repo/scripts/build-release.sh" "$version" "$dir/$version" "linux/$arch"
if [ -n "$broken" ]; then
	x=$(mktemp -d)
	archive=$dir/$version/hanrel_${version}_linux_$arch.tar.gz
	tar -xzf "$archive" -C "$x"
	mv "$x/hanrel" "$x/hanrel-real"
	case $broken in
	exit) serve='echo damaged >/var/lib/hanrel/hanrel.db; exit 1' ;;
	die) serve='(sleep 5; kill $$) & exec "$real" "$@"' ;;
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
./cosign sign-blob --yes --key cosign.key --use-signing-config=false --tlog-upload=false \
	--bundle "$version/checksums.txt.sigstore.json" "$version/checksums.txt"
