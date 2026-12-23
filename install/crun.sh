#!/bin/sh
# Install a pinned crun release at /usr/local/bin/crun, checked against its
# sha256 from the release CHECKSUMS file: Ubuntu 24.04's crun (1.14) rejects
# the OCI spec version Docker 28 writes ("unknown version specified"). Run as
# root, by install/setup.sh and by the CI integration job.
set -eu
ver=1.31
case "$(dpkg --print-architecture)" in
amd64) arch=amd64; sum=8cacae171bb0e5f9e275adac2eeb2c6ec8c69fdedff7b008eadd8cdd25b0d349 ;;
arm64) arch=arm64; sum=f54fd58603ae031aa7a255af550bcffb035f28058aa1a971e6691b53f7f5a32e ;;
*) echo "unsupported arch" >&2; exit 1 ;;
esac
if echo "$sum  /usr/local/bin/crun" | sha256sum -c --status 2>/dev/null; then exit 0; fi
tmp=$(mktemp)
curl -fsSL --retry 5 -o "$tmp" "https://github.com/containers/crun/releases/download/$ver/crun-$ver-linux-$arch"
echo "$sum  $tmp" | sha256sum -c -
install -m 0755 "$tmp" /usr/local/bin/crun
rm -f "$tmp"
/usr/local/bin/crun --version | head -1
