#!/bin/sh
# Sign DIST/checksums.txt and check the signature the way install.sh will.
#
#   sign-release.sh DIST            as hanrel's release workflow: keyless,
#                                   recorded in Sigstore's public log. Only
#                                   release.yml's sign job, on a tag.
#   sign-release.sh DIST KEYDIR     with the throwaway key KEYDIR/cosign.key
#                                   (made if missing), recorded nowhere
set -eu
dist=$1 keydir=${2:-}
repo=$(cd "$(dirname "$0")/../.." && pwd)
pin() { sed -n "s/^$1=//p" "$repo/install/install.sh"; } # the cosign users verify with
arch=$(dpkg --print-architecture)
cosign=/tmp/cosign-$(pin cosign_version)
sum=$(pin "cosign_sha_$arch")
if ! echo "$sum  $cosign" | sha256sum -c --status 2>/dev/null; then
	curl -fsSL --retry 5 -o "$cosign" "https://github.com/sigstore/cosign/releases/download/$(pin cosign_version)/cosign-linux-$arch"
	echo "$sum  $cosign" | sha256sum -c -
	chmod 0755 "$cosign"
fi
bundle=$dist/checksums.txt.sigstore.json
if [ -n "$keydir" ]; then
	mkdir -p "$keydir"
	export COSIGN_PASSWORD=
	[ -e "$keydir/cosign.key" ] || (cd "$keydir" && "$cosign" generate-key-pair)
	"$cosign" sign-blob --yes --key "$keydir/cosign.key" --use-signing-config=false --tlog-upload=false --bundle "$bundle" "$dist/checksums.txt"
	"$cosign" verify-blob --key "$keydir/cosign.pub" --rekor-threshold=0 --bundle "$bundle" "$dist/checksums.txt"
else
	"$cosign" sign-blob --yes --bundle "$bundle" "$dist/checksums.txt"
	"$cosign" verify-blob --bundle "$bundle" --certificate-oidc-issuer https://token.actions.githubusercontent.com \
		--certificate-identity "https://github.com/$GITHUB_WORKFLOW_REF" "$dist/checksums.txt"
fi
