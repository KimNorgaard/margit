#!/usr/bin/env bash
# Reads file names from stdin and fails unless they are exactly the files of a release.
# A draft also holds the provenance bundle.
set -euo pipefail

usage="usage: check-release-files.sh built|draft <version> <image>..."
stage="${1:?$usage}"
version="${2:?$usage}"
: "${3:?$usage}"
shift 2

expected=(checksums.txt)
case "$stage" in
	built) ;;
	draft) expected+=("margit_${version}_provenance.sigstore.json") ;;
	*)
		echo "$usage" >&2
		exit 1
		;;
esac
for target in linux_amd64 linux_arm64 darwin_amd64 darwin_arm64; do
	archive="margit_${version}_${target}.tar.gz"
	expected+=("$archive" "$archive.sbom.json")
done
for image in "$@"; do
	for arch in amd64 arm64; do
		expected+=("${image}_${version}_linux_${arch}_sources.tar.gz")
	done
done

actual="$(LC_ALL=C sort)"
if ! diff <(printf '%s\n' "${expected[@]}" | LC_ALL=C sort) <(echo "$actual") >&2; then
	echo "the $stage files of $version differ: < is missing, > is unexpected" >&2
	exit 1
fi
