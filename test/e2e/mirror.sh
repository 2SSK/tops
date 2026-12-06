#!/bin/sh
# Fills test/e2e/mirror/ with the Temporal release archives the e2e fleet stages, under
# GitHub's paths, for vps-mirror to serve as the fleet's temporal.mirror. Each archive is
# downloaded once and checked against its release's checksums.txt; tops checks it again.
set -eu
cd "$(dirname "$0")"
spec=fleet/environments/lab/cluster.yaml
server=$(awk '$1 == "version:" {print $2; exit}' "$spec")
cli=$(awk '$1 == "cli:" {print $2; exit}' "$spec")

# fetch <repo> <archive prefix> <version>: the linux archives of both arches.
fetch() {
	path=$1/releases/download/v$3
	mkdir -p "mirror/$path"
	cd "mirror/$path"
	curl -fsSL -o checksums.txt "https://github.com/$path/checksums.txt"
	for arch in amd64 arm64; do
		archive=$2_$3_linux_$arch.tar.gz
		grep "  $archive\$" checksums.txt | sha256sum -c --status 2>/dev/null && continue
		echo "mirror: $path/$archive"
		curl -fsSL -o "$archive" "https://github.com/$path/$archive"
		grep "  $archive\$" checksums.txt | sha256sum -c --quiet
	done
	cd - >/dev/null
}

fetch temporalio/temporal temporal "$server"
fetch temporalio/cli temporal_cli "$cli"
