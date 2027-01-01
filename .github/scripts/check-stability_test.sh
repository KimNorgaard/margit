#!/usr/bin/env bash
# Exercise the read-only approval check without a token or a GitHub release.
set -euo pipefail
check="$(dirname "$0")/check-stability.sh"
export REPO=example/test SHA=1234567890123456789012345678901234567890
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
export PATH="$tmp:$PATH"

current='{"mode":"100644","path":"docs/adr/0199-v0.1.0-stability.md"}'
old='{"mode":"100644","path":"docs/adr/0198-v0.1.0-stability.md"}'
export FILES="$current"
cat > "$tmp/gh" <<'STUB'
#!/usr/bin/env bash
set -eu
case "${!#}" in
	*/git/ref/heads/main) echo '{"object":{"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}' ;;
	*/git/trees/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa?recursive=1)
		printf '{"truncated":false,"tree":[%s]}' "$FILES" ;;
	*/releases?per_page=100)
		echo '[{"tag_name":"v0.1.0-rc.11","draft":true,"prerelease":true},{"tag_name":"v0.1.0-rc.9","draft":false,"prerelease":true}]'
		echo '[{"tag_name":"v0.1.0-rc.10","draft":false,"prerelease":true}]' ;;
	*/contents/docs/adr/0198-v0.1.0-stability.md?ref=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa)
		printf '%s\n' "$OLD_ADR" ;;
	*/contents/docs/adr/0199-v0.1.0-stability.md?ref=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa)
		printf '%s\n' "$ADR" ;;
	*/git/ref/tags/v0.1.0-rc.10) echo '{"object":{"type":"tag","sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}' ;;
	*/git/tags/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb)
		printf '{"tag":"v0.1.0-rc.10","verification":{"verified":true},"object":{"type":"commit","sha":"%s"}}\n' "$TARGET" ;;
	*) exit 1 ;;
esac
STUB
chmod +x "$tmp/gh"

export TARGET="$SHA"
approval="- Approval: v0.1.0 v0.1.0-rc.10 $SHA"
accepted=$'# 0199. Stability\n\n- Status: accepted\n'"$approval"
ADR="$accepted" "$check"
refuse() {
	if ADR="$1" "$check" 2>/dev/null; then
		echo "unexpected approval for $1" >&2
		exit 1
	fi
}
refuse ""
refuse "${accepted/accepted/proposed}"
refuse "${accepted/rc.10/rc.9}"
refuse "${accepted/$SHA/0000000000000000000000000000000000000000}"
refuse "$accepted"$'\n'"$approval"
TARGET=0000000000000000000000000000000000000000 refuse "$accepted"
FILES="" refuse "$accepted"
export FILES="$old,$current"
export OLD_ADR="$accepted"
refuse "$accepted"
OLD_ADR="${accepted/accepted/superseded by 0199}" ADR="$accepted" "$check"
