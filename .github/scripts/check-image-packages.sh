#!/usr/bin/env bash
# Fails when two images differ in the packages ADR 0055 lists, or when one lacks
# any of them. Usage: check-image-packages.sh <fresh image> <released image>
set -euo pipefail

# apk info -e exits 1 when a package isn't installed.
versions() {
	docker run --rm --network none --entrypoint apk "$1" \
		info -e -v git pcre2 zlib musl ca-certificates-bundle
}

fresh="$(versions "$1")"
released="$(versions "$2")"
if [[ "$fresh" != "$released" ]]; then
	echo "$2 has other package versions than a fresh build, so a new release is needed:" >&2
	diff <(echo "$released") <(echo "$fresh") >&2 || true
	exit 1
fi
