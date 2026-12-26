#!/usr/bin/env bash
# Checks that `just trace` refuses a reused ID, however its table cell is padded.
set -euo pipefail

cd "$(dirname "$0")/../.."
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cp -R justfile docs .github "$tmp"
cd "$tmp"

just trace || { echo "refused the unchanged matrix"; exit 1; }

matrix=docs/traceability/13-storage-api.md
cp "$matrix" original.md
failed=0
for cell in '| API-31 |' '|  API-31 |' '|API-31|' $'|\tAPI-31\t|' ' | API-31 |'; do
	sed "s/^| API-101 |/$cell/" original.md > "$matrix"
	if just trace 2> errors || ! grep -q 'duplicate ID API-31,' errors; then
		echo "missed the duplicate '$cell'"
		failed=1
	fi
done
exit "$failed"
