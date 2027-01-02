#!/usr/bin/env bash
# Prints the images that a release tag ships, see docs/adr/0145-forge-release-image.md.
# check-tag-name.sh decides separately which tags may be released.
set -euo pipefail

case "${1-}" in
	v0.2.0) echo margit-store margit-forge ;;
	v0.0.0-* | v0.1.*) echo margit-store ;;
	*)
		echo "refusing tag ${1-}: no decision says which images it ships" >&2
		exit 1
		;;
esac
