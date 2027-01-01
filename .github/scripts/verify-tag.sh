#!/usr/bin/env bash
# Refuses a release tag that ADRs 0015, 0070 and 0140 don't allow, and prints the tag object SHA.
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

if [[ "$TAG" == v0.1.0 ]]; then
	"$(dirname "$0")/check-stability.sh"
fi

"$(dirname "$0")/check-image-absent.sh"

echo "$object"
