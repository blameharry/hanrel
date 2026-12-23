#!/bin/sh
# CI only: build VERSION for this machine's architecture into DIR/VERSION and
# sign it with a throwaway key (DIR/cosign.pub), without a transparency log.
#   sign-test-release.sh DIR VERSION
set -eu
dir=$1 version=$2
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
./cosign sign-blob --yes --key cosign.key --use-signing-config=false --tlog-upload=false \
	--bundle "$version/checksums.txt.sigstore.json" "$version/checksums.txt"
