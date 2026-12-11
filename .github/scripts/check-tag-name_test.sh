#!/usr/bin/env bash
set -euo pipefail

check="$(dirname "$0")/check-tag-name.sh"
failed=0
for tag in v0.0.0-alpha.1 v0.0.0-alpha.10 v0.0.0-rc.0 v0.0.0-0 v0.0.0-x-y.1 v0.0.0-01a; do
	"$check" "$tag" 2>/dev/null || { echo "refused $tag"; failed=1; }
done
for tag in "" v0.0.0 v0.1.0 v1.0.0 v1.0.0-alpha.1 v0.1.0-alpha.1 v0.0.1-alpha.1 \
	v0.0.0- v0.0.0-alpha. v0.0.0-.alpha v0.0.0-alpha..1 v0.0.0-alpha.01 v0.0.0-01 \
	v0.0.0-alpha+build v0.0.0-alpha_1 0.0.0-alpha.1 refs/tags/v0.0.0-alpha.1 "v0.0.0-alpha.1 "; do
	"$check" "$tag" 2>/dev/null && { echo "accepted '$tag'"; failed=1; }
done
exit "$failed"
