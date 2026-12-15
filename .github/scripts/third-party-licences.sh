#!/usr/bin/env bash
# Prints the licence and notice files of Go and of every module linked into a release
# binary. It fails when a linked module has no licence file.
set -euo pipefail

names=(-iname 'licen[cs]e*' -o -iname 'copying*' -o -iname 'notice*' -o -iname 'patents*' -o -iname 'copyright*')

# print_files <title> <file>... prints each file under a heading.
print_files() {
  local title="$1" file
  shift
  for file in "$@"; do
    printf '%s\n%s: %s\n%s\n\n' "$rule" "$title" "$(basename "$file")" "$rule"
    cat "$file"
    printf '\n'
  done
}
rule="$(printf '=%.0s' {1..80})"

# Homebrew keeps Go's LICENSE one level above GOROOT.
goroot="$(go env GOROOT)"
go_licence="$goroot/LICENSE"
[[ -f "$go_licence" ]] || go_licence="$goroot/../LICENSE"
print_files "Go standard library" "$go_licence" "$goroot/PATENTS"

# The platforms in .goreleaser.yaml. Build constraints can link different modules on each.
# set -e doesn't reach into $(...), so the loops exit on their own.
packages="$(
  for platform in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
    CGO_ENABLED=0 GOOS="${platform%/*}" GOARCH="${platform#*/}" go list -deps \
      -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}} {{$.Dir}}{{end}}{{end}}' ./cmd/... || exit 1
  done | LC_ALL=C sort -u
)"

# A module can carry code under another licence in a subdirectory, so look in every
# directory from each linked package up to the module root.
files="$(
  while read -r module version root dir; do
    while :; do
      find "$dir" -maxdepth 1 -type f \( "${names[@]}" \) ! -name '*.go' | sed "s|^|$module $version $root |" || exit 1
      [[ "$dir" != "$root" ]] || break
      dir="$(dirname "$dir")"
    done
  done <<<"$packages" | LC_ALL=C sort -u
)"

missing="$(LC_ALL=C comm -23 <(cut -d' ' -f1 <<<"$packages" | LC_ALL=C sort -u) \
  <(grep -iE '/(licen[cs]e|copying)[^/]*$' <<<"$files" | cut -d' ' -f1 | LC_ALL=C sort -u))"
if [[ -n "$missing" ]]; then
  printf 'no licence file in:\n%s\n' "$missing" >&2
  exit 1
fi

while read -r module version root file; do
  dir="$(dirname "${file#"$root"/}")"
  [[ "$dir" == . ]] && dir="" || dir="/$dir"
  print_files "$module$dir $version" "$file"
done <<<"$files"
