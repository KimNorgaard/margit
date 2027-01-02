#!/usr/bin/env bash
# Exercise the tag checks without a token, a network or a real tag.
set -euo pipefail
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
cp "$(dirname "$0")/verify-tag.sh" "$(dirname "$0")/check-tag-name.sh" "$tmp"
export PATH="$tmp/bin:$PATH"

# verify-tag.sh runs its siblings, so these stand in for the approval and image checks.
cat > "$tmp/check-stability.sh" <<'STUB'
#!/usr/bin/env bash
[[ "$STABILITY" == ok ]] || { echo "no approval" >&2; exit 1; }
STUB
cat > "$tmp/check-image-absent.sh" <<'STUB'
#!/usr/bin/env bash
[[ "$IMAGE_ABSENT" == ok ]] || { echo "image exists" >&2; exit 1; }
STUB

# Like gh, print the error body on stdout and fail when the ref doesn't exist.
cat > "$tmp/bin/gh" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
[[ $# == 4 && "$1" == api && "$3" == --jq ]] || { echo "unexpected gh $*" >&2; exit 1; }
case "$2" in
	"repos/$REPO/git/ref/tags/$TAG") body="$TAG_REF" ;;
	"repos/$REPO/git/tags/$OBJECT") body="$TAG_OBJECT" ;;
	"repos/$REPO/git/ref/heads/release/v0.1") body="$BRANCH" ;;
	"repos/$REPO/compare/$SHA...main") body="{\"status\":\"$COMPARE\"}" ;;
	*) echo "unexpected gh $*" >&2; exit 1 ;;
esac
[[ -n "$body" ]] || { echo '{"message":"Not Found","status":"404"}'; exit 1; }
jq -r "$4" <<<"$body"
STUB
chmod +x "$tmp"/*.sh "$tmp/bin/gh"

ref() {
	printf '{"ref":"%s","object":{"type":"%s","sha":"%s"}}' "$@"
}
tag_object() {
	printf '{"verification":{"verified":%s},"object":{"type":"%s","sha":"%s"}}' "$@"
}

export REPO=example/test IMAGE=example/test GH_TOKEN=unused STABILITY=ok IMAGE_ABSENT=ok
export SHA=1234567890123456789012345678901234567890
export OBJECT=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
other=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
branch=refs/heads/release/v0.1
TAG_REF="$(ref refs/tags/any tag "$OBJECT")"
TAG_OBJECT="$(tag_object true commit "$SHA")"
tip="$(ref "$branch" commit "$SHA")"
export TAG_REF TAG_OBJECT BRANCH="$tip" COMPARE=diverged TAG

accept() {
	local out
	out="$("$tmp/verify-tag.sh")" || { echo "refused $TAG" >&2; exit 1; }
	[[ "$out" == "$OBJECT" ]] || { echo "$TAG printed '$out'" >&2; exit 1; }
}
# Match the reason, so a case can't pass because another check refused it.
refuse() {
	local err
	if err="$("$tmp/verify-tag.sh" 2>&1 >/dev/null)"; then
		echo "accepted $TAG, expected: $1" >&2
		exit 1
	fi
	[[ "$err" == *"$1"* ]] || { echo "$TAG: expected '$1', got '$err'" >&2; exit 1; }
}

for TAG in v0.1.0 v0.1.0-rc.7 v0.1.0-rc.10; do
	accept

	# A development commit on main, and a release commit the branch has moved past.
	BRANCH="$(ref "$branch" commit "$other")" COMPARE=ahead refuse "not the tip"
	BRANCH="$(ref "$branch" commit "$other")" COMPARE=identical refuse "not the tip"

	BRANCH="" COMPARE=ahead refuse "can't read release/v0.1"
	BRANCH="not json" refuse "can't read release/v0.1"
	BRANCH="[$tip]" refuse "can't read release/v0.1"
	BRANCH="{}" refuse "not the tip"
	BRANCH="$(ref "$branch" commit "${SHA:0:39}")" refuse "not the tip"
	BRANCH="$(ref "$branch" tag "$SHA")" refuse "not the tip"
	BRANCH="$(ref refs/heads/release/v0.10 commit "$SHA")" refuse "not the tip"
	BRANCH="$(ref refs/heads/main commit "$SHA")" refuse "not the tip"

	TAG_REF="$(ref refs/tags/any commit "$SHA")" refuse "not an annotated tag"
	TAG_OBJECT="$(tag_object false commit "$SHA")" refuse "signature"
	TAG_OBJECT="$(tag_object true commit "$other")" refuse "doesn't point at"
	IMAGE_ABSENT=no refuse "image exists"
done
TAG=v0.1.0 STABILITY=no refuse "no approval"
TAG=v0.1.0-rc.7 STABILITY=no accept

# Other pre-releases need only be on main and never read the release branch.
TAG=v0.0.0-alpha.1
BRANCH="" COMPARE=ahead accept
BRANCH="" COMPARE=identical accept
COMPARE=diverged refuse "not on main"
COMPARE=behind refuse "not on main"

TAG=v0.2.0 refuse "expected v0.0.0-<pre-release>"
