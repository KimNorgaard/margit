#!/usr/bin/env bash
# ADR 0140. Run from the candidate before signing and again on the stable tag.
set -euo pipefail
: "${REPO:?}" "${SHA:?}"

fail() {
	echo "refusing v0.1.0: $*" >&2
	exit 1
}

[[ "$SHA" =~ ^[0-9a-f]{40}$ ]] || fail "expected a full candidate commit ID"
api="repos/$REPO"

# Read a single snapshot as data. Never check out or execute main.
main="$(gh api "$api/git/ref/heads/main" | jq -er '.object.sha | select(test("^[0-9a-f]{40}$"))')"
paths="$(gh api "$api/git/trees/$main?recursive=1" | jq -er '
	select(.truncated == false)
	| [.tree[] | select(.path | test("^docs/adr/[0-9]{4}-v0[.]1[.]0-stability[.]md$"))]
	| select(length > 0 and all(.mode == "100644")) | .[].path')" ||
	fail "expected stability ADRs on main"

# Compare the numeric suffix by length first. rc.10 follows rc.9.
rc="$(gh api --paginate "$api/releases?per_page=100" | jq -esr '
	[.[][] | select(.draft == false and .prerelease == true) | .tag_name
	 | select(test("^v0[.]1[.]0-rc[.][1-9][0-9]*$"))]
	| max_by([length, .]) // empty')" || fail "no published candidate"

# A failed rebuild can require another trial. Keep the superseded decision.
approved=
while IFS= read -r path; do
	status="$(gh api -H 'Accept: application/vnd.github.raw+json' "$api/contents/$path?ref=$main" |
		jq -eRsr --arg approval "- Approval: v0.1.0 $rc $SHA" '
			split("\n")
			| select((.[0] | startswith("# ")) and .[1] == "")
			| select(map(select(startswith("- Status:"))) == [.[2]])
			| if (.[2] | startswith("- Status: superseded by ")) then "superseded"
			  elif .[2] == "- Status: accepted" and .[3] == $approval and
			       (map(select(startswith("- Approval:"))) == [$approval]) then "accepted"
			  else empty end')" || fail "$path must approve $rc at $SHA or be superseded"
	[[ "$status" == superseded ]] && continue
	[[ -z "$approved" ]] || fail "multiple accepted stability ADRs"
	approved="$path"
done <<<"$paths"
[[ -n "$approved" ]] || fail "no accepted stability ADR"

object="$(gh api "$api/git/ref/tags/$rc" | jq -er '
	select(.object.type == "tag") | .object.sha | select(test("^[0-9a-f]{40}$"))')"
gh api "$api/git/tags/$object" | jq -e --arg rc "$rc" --arg sha "$SHA" '
	.tag == $rc and .verification.verified == true and
	.object.type == "commit" and .object.sha == $sha' >/dev/null ||
	fail "$rc must be a verified tag pointing to $SHA"

echo "approved by $approved at $main" >&2
