#!/usr/bin/env bash
# Prints the index digest of one image from GoReleaser's artifacts.json. It fails unless
# exactly one image has that name.
set -euo pipefail

artifacts="${1:?usage: image-digest.sh <artifacts.json> <image:tag>}"
image="${2:?no image}"

digest="$(jq -r --arg image "$image" '
	[.[] | select(.type == "Docker Image" and .name == $image)]
	| if length == 1 then .[0].extra.Digest else "\(length) entries" end' "$artifacts")"
if [[ ! "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]; then
	echo "expected one digest for $image in $artifacts, got: $digest" >&2
	exit 1
fi
echo "$digest"
