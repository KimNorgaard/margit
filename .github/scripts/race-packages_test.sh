#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/../.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
.github/scripts/race-packages.sh uncached > "$tmp/uncached"
.github/scripts/race-packages.sh rest > "$tmp/rest"
go list ./... | sort > "$tmp/all"
sort "$tmp/uncached" "$tmp/rest" | diff -u "$tmp/all" -
for pkg in collabdb profiles pulls; do
  grep -Fxq "$(go list "./internal/forge/$pkg")" "$tmp/uncached"
done
