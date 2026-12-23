#!/bin/sh
# Build the release files of VERSION into OUT (a new directory): archives for
# Linux (the installer's) and macOS (CLI only), an SBOM per archive,
# install.sh and checksums.txt over all of them. Signs and publishes nothing:
# .github/workflows/release.yml does. Needs GNU tar.
#
#   scripts/build-release.sh v1.2.3 dist [linux/amd64 ...]
set -eu
[ $# -ge 2 ] || { echo "usage: $0 VERSION OUT [OS/ARCH...]" >&2; exit 2; }
version=$1 out=$2
shift 2
[ $# -gt 0 ] || set -- linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
printf %s "$version" | grep -qxE 'v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?' || { echo "not a version: $version" >&2; exit 2; }
mkdir "$out"
out=$(cd "$out" && pwd)
cd "$(dirname "$0")/.."
epoch=$(git log -1 --format=%ct)
work=$(mktemp -d) # left for the system's temp cleanup
for target; do
	os=${target%/*} arch=${target#*/}
	name=hanrel_${version}_${os}_$arch
	dir=$work/$name
	mkdir "$dir"
	# No VCS stamp: it would record that OUT itself dirties the checkout.
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$version" -o "$dir/hanrel" ./cmd/hanrel
	[ "$os" != linux ] || cp -R install "$dir/install"
	go run github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@v1.12.0 bin -json -version "$version" -output "$out/$name.cdx.json" "$dir/hanrel"
	# Same input, same bytes: fixed order, owner, mode and time.
	tar --sort=name --owner=0 --group=0 --numeric-owner --mode=go-w,a+rX --mtime="@$epoch" -C "$dir" -cf - . | gzip -n >"$out/$name.tar.gz"
done
cp install/install.sh "$out/install.sh"
(cd "$out" && sha256sum -- * >"$work/checksums.txt" && mv "$work/checksums.txt" .)
