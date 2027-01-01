#!/usr/bin/env bash
# Build a tiny local binary with the tag fields used by the release template.
set -euo pipefail
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
unset GITHUB_TOKEN GH_TOKEN GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
grep -qx '  prerelease: auto' .goreleaser.yaml
{
	echo 'version: 2'
	sed -n '/^changelog:/,$p' .goreleaser.yaml
	cat <<CONFIG
builds:
- binary: demo
  goos: ["$(go env GOOS)"]
  goarch: ["$(go env GOARCH)"]
  ldflags:
  - "-X 'main.subject={{ .TagSubject }}' -X 'main.body={{ .TagBody }}' -X 'main.pre={{ .Prerelease }}'"
CONFIG
} > "$tmp/.goreleaser.yaml"

cd "$tmp"
git init -q
git config user.name test
git config user.email test@example.invalid
git config tag.gpgsign false
git config commit.gpgsign false
git remote add origin https://github.com/example/demo.git
echo dist/ > .gitignore
go mod init example.org/demo
cat > main.go <<'GO'
package main
import (
	"fmt"
	"runtime/debug"
)
var subject, body, pre string
func main() {
	info, _ := debug.ReadBuildInfo()
	fmt.Printf("%s/%s/%s/%s", info.Main.Version, subject, body, pre)
}
GO
git add .
git commit -qm candidate

build() {
	local tag="$1" notes="$2" pre="$3"
	git tag -a "$tag" -m "margit $tag" -m "$notes"
	GORELEASER_CURRENT_TAG="$tag" goreleaser release --clean --skip=publish,announce
	jq -e --arg tag "$tag" --arg commit "$(git rev-parse HEAD)" \
		'.tag == $tag and .version == $tag[1:] and .commit == $commit' dist/metadata.json
	local binary=(dist/*/demo)
	[[ "$("${binary[0]}")" == "$tag/margit $tag/$notes/$pre" ]]
}
build v0.1.0-rc.10 'candidate notes' rc.10
build v0.1.0 'stable notes' ''
