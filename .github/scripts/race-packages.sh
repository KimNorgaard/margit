#!/usr/bin/env bash
# Keep the PostgreSQL migration packages on the uncached runner. Start the
# long storage API tests there too, so they overlap the WAL tests elsewhere.
set -euo pipefail

case "$1" in
  uncached|rest) ;;
  *) exit 2 ;;
esac
module=$(go list -m)
go list ./... | while read -r pkg; do
  case "${pkg#"$module"/}" in
    internal/forge/collabdb|internal/forge/profiles|internal/forge/pulls|internal/transport/storageapi)
      shard=uncached ;;
    *) shard=rest ;;
  esac
  if [[ "$shard" == "$1" ]]; then
    echo "$pkg"
  fi
done
