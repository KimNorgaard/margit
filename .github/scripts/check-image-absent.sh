#!/usr/bin/env bash
# Refuses when GHCR has an image for the tag. GHCR answers 404 for a tag or
# repository that doesn't exist, and any other answer refuses.
set -euo pipefail
: "${TAG:?}" "${IMAGE:?}" "${GH_TOKEN:?}"

token="$(curl -fsS -K- "https://ghcr.io/token?scope=repository:$IMAGE:pull&service=ghcr.io" \
	<<<"user = \"token:$GH_TOKEN\"" | jq -r .token)"
code="$(curl -sS -o /dev/null -w '%{http_code}' -K- \
	-H 'Accept: application/vnd.oci.image.index.v1+json' \
	"https://ghcr.io/v2/$IMAGE/manifests/$TAG" <<<"header = \"Authorization: Bearer $token\"")"
if [[ "$code" != 404 ]]; then
	echo "refusing tag $TAG: GHCR answered $code for $IMAGE:$TAG" >&2
	exit 1
fi
