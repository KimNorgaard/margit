#!/usr/bin/env bash
# Prints the image of a tool in .github/tools/Dockerfile, or with --version only its
# version without the "v".
set -euo pipefail

version=false
if [[ "${1:-}" == --version ]]; then
  version=true
  shift
fi
name="${1:?usage: tool-image.sh [--version] <tool>}"

image="$(awk -v name="$name" '$1 == "FROM" && $4 == name { print $2 }' "$(dirname "$0")/../tools/Dockerfile")"
if [[ -z "$image" ]]; then
  echo "no tool $name in .github/tools/Dockerfile" >&2
  exit 1
fi
if "$version"; then
  tag="${image%@*}"
  tag="${tag##*:}"
  image="${tag#v}"
fi
echo "$image"
