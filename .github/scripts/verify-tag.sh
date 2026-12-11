#!/usr/bin/env bash
# Refuses a release tag that ADR 0015 doesn't allow, and prints the tag object SHA.
set -euo pipefail
: "${TAG:?}" "${SHA:?}" "${REPO:?}" "${IMAGE:?}" "${GH_TOKEN:?}"

fail() {
	echo "refusing tag $TAG: $*" >&2
	exit 1
}

"$(dirname "$0")/check-tag-name.sh" "$TAG"

read -r type object < <(gh api "repos/$REPO/git/ref/tags/$TAG" --jq '"\(.object.type) \(.object.sha)"')
[[ "$type" == tag ]] || fail "not an annotated tag"
read -r verified target_type target < <(gh api "repos/$REPO/git/tags/$object" \
	--jq '"\(.verification.verified) \(.object.type) \(.object.sha)"')
[[ "$verified" == true ]] || fail "GitHub doesn't report its signature as verified"
[[ "$target_type" == commit && "$target" == "$SHA" ]] || fail "it doesn't point at $SHA"

# compare base...head reports "ahead" when base is an ancestor of head.
status="$(gh api "repos/$REPO/compare/$SHA...main" --jq .status)"
[[ "$status" == ahead || "$status" == identical ]] || fail "$SHA is not on main"

# GHCR answers 404 for a tag or repository that doesn't exist. Any other answer refuses.
token="$(curl -fsS -K- "https://ghcr.io/token?scope=repository:$IMAGE:pull&service=ghcr.io" \
	<<<"user = \"token:$GH_TOKEN\"" | jq -r .token)"
code="$(curl -sS -o /dev/null -w '%{http_code}' -K- \
	-H 'Accept: application/vnd.oci.image.index.v1+json' \
	"https://ghcr.io/v2/$IMAGE/manifests/$TAG" <<<"header = \"Authorization: Bearer $token\"")"
[[ "$code" == 404 ]] || fail "GHCR answered $code for $IMAGE:$TAG"

echo "$object"
