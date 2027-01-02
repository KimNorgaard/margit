#!/usr/bin/env bash
# Prints the ID of the tag's only release. It fails unless that is a draft and the remote tag is
# still TAG_OBJECT. If DRAFT_ID is set, the draft must have that ID. If files are named, the draft
# must hold exactly those, by name and SHA-256.
set -euo pipefail
: "${TAG:?}" "${TAG_OBJECT:?}" "${REPO:?}" "${GH_TOKEN:?}"

fail() {
	echo "refusing the draft of $TAG: $*" >&2
	exit 1
}

gh api "repos/$REPO/git/ref/tags/$TAG" |
	jq -e --arg object "$TAG_OBJECT" '.object.type == "tag" and .object.sha == $object' >/dev/null ||
	fail "the tag is not $TAG_OBJECT, or GitHub didn't answer"

# An empty DRAFT_ID is a lost job output and matches no release.
draft="$(gh api --paginate "repos/$REPO/releases?per_page=100" |
	jq -es --arg tag "$TAG" --arg id "${DRAFT_ID-any}" '
		[add[] | select(.tag_name == $tag)]
		| if length == 1 and .[0].draft == true and ($id == "any" or (.[0].id | tostring) == $id)
			then .[0] else empty end')" ||
	fail "expected one release with ID ${DRAFT_ID-any}, still a draft"

if (($#)); then
	expected="$(for file in "$@"; do
		echo "${file##*/} sha256:$(shasum -a 256 <"$file" | cut -d' ' -f1)"
	done | LC_ALL=C sort)"
	actual="$(jq -r '.assets[] | .name + " " +
		if .state == "uploaded" and (.digest // "" | test("^sha256:[0-9a-f]{64}$"))
			then .digest else "no valid digest" end' <<<"$draft" | LC_ALL=C sort)"
	diff <(echo "$expected") <(echo "$actual") >&2 || fail "its assets differ: < is expected, > is in the draft"
fi

jq -r .id <<<"$draft"
