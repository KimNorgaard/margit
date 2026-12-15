#!/usr/bin/env bash
# Fails unless the packages in an image are the ones whose sources were collected.
# See docs/adr/0058-image-package-sources.md.
set -euo pipefail

image="${1:?usage: check-image-sources.sh <image> <platform> <packages.txt>}"
platform="${2:?no platform}"
packages="${3:?no packages.txt}"

# docker cp reads the database without running the image, so it works for every platform.
container="$(docker create --platform "$platform" "$image")"
trap 'docker rm "$container" > /dev/null' EXIT
shipped="$(docker cp "$container:/lib/apk/db/installed" - | tar -xO | awk -f "$(dirname "$0")/apk-sources.awk" | LC_ALL=C sort -u)"
if ! diff <(LC_ALL=C sort -u "$packages") <(echo "$shipped"); then
  echo "$image ($platform) has other packages than $packages" >&2
  exit 1
fi
