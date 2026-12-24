#!/bin/bash
# CI only, as root: apt-get update, then fetch PACKAGES without installing them.
# A slow mirror once took 10 minutes for this and a stalled one 14, so every
# try has a time limit, and after a bad one apt stops using the runner's first
# mirror (Azure's). Killing apt while it only fetches is harmless.
#   apt-fetch.sh [PACKAGES...]
set -euo pipefail
etc=${APT_ETC:-/etc/apt} limit=${APT_LIMIT:-90} pause=${APT_PAUSE:-5}
printf 'Acquire::Retries "5";\nAcquire::http::Timeout "30";\nAcquire::https::Timeout "30";\n' >"$etc/apt.conf.d/80hanrel-ci-timeouts"
fetch() {
	local n
	for n in 1 2 3 4; do
		if timeout --kill-after=10 "$limit" apt-get -q -o DPkg::Lock::Timeout=60 "$@"; then return 0; fi
		echo "apt-get $1: try $n failed or took over $limit s" >&2
		if grep -qs azure "$etc/apt-mirrors.txt" && grep -qv azure "$etc/apt-mirrors.txt"; then sed -i.bak /azure/d "$etc/apt-mirrors.txt"; fi
		sleep $((n * pause))
	done
	return 1
}
fetch update
[ $# = 0 ] || fetch install -y --download-only --no-install-recommends "$@"
