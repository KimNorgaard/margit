#!/bin/sh
# Collects the source and the licence texts of every package in an apk database. The
# Dockerfile runs it in Alpine, see docs/adr/0058-image-package-sources.md.
set -eu

if [ $# != 4 ]; then
  echo "usage: fetch-image-sources.sh <apk database> <standard licences> <sources out> <licences out>" >&2
  exit 1
fi
db="$1" standard="$2" sources="$3" licences="$4"
tmp="$(mktemp -d)"

die() {
  echo "$*" >&2
  exit 1
}

mkdir -p "$sources" "$licences"
awk -f "$(dirname "$0")/apk-sources.awk" "$db" > "$tmp/packages"
sort -u "$tmp/packages" > "$sources/packages.txt"
[ -s "$sources/packages.txt" ] || die "no packages in $db"

# Alpine's own mirror of aports. Its GitLab refuses requests from GitHub's runners.
git init -q "$tmp/aports"
git -C "$tmp/aports" remote add origin https://github.com/alpinelinux/aports

# abuild tries this mirror first and then the upstream server.
# shellcheck source=/dev/null
. /etc/os-release
export DISTFILES_MIRROR="https://distfiles.alpinelinux.org/distfiles/v${VERSION_ID%.*}"

while read -r name version commit; do
  [ -n "$commit" ] || die "$name: no version or commit in $db"
  dir="$sources/$name-$version"
  mkdir "$dir"

  git -C "$tmp/aports" fetch -q --depth 1 --filter=blob:none origin "$commit" < /dev/null ||
    die "$name: can't fetch aports commit $commit"

  # The database doesn't say which aports repository a package is from.
  path="$(git -C "$tmp/aports" ls-tree -d --name-only "$commit" "main/$name" "community/$name")"
  [ -n "$path" ] || die "$name: not in aports at $commit"
  git -C "$tmp/aports" archive -o "$tmp/aports.tar" "$commit:$path" < /dev/null
  tar -xf "$tmp/aports.tar" -C "$dir"

  # abuild checks each file against the SHA-512 in APKBUILD. -F lets it run as root.
  # It gets no input, or it could read the rest of the package list.
  (cd "$dir" && SRCDEST="$dir" abuild -F fetch verify && SRCDEST="$dir" abuild -F unpack) < /dev/null > "$tmp/log" 2>&1 || {
    cat "$tmp/log" >&2
    die "$name: can't fetch its source"
  }

  mkdir "$licences/$name"
  : > "$tmp/files"
  [ ! -d "$dir/src" ] || find "$dir/src" -maxdepth 2 -type f \
    \( -iname 'licen[cs]e*' -o -iname 'copying*' -o -iname 'copyright*' -o -iname 'notice*' \) > "$tmp/files"
  while read -r file; do
    target="$licences/$name/$(basename "$file")"
    [ ! -e "$target" ] || die "$name: two files named $(basename "$file")"
    cp "$file" "$target"
  done < "$tmp/files"
  rm -rf "$dir/src"

  if [ ! -s "$tmp/files" ]; then
    # These have no licence file in their source.
    case "$name" in
      alpine-base | alpine-keys) set -- MIT ;;
      alpine-baselayout) set -- GPL-2.0-only ;;
      ca-certificates) set -- MPL-2.0 MIT ;;
      *) die "$name: no licence file in its source" ;;
    esac
    for licence; do
      cp "$standard/$licence.txt" "$licences/$name/"
    done
  fi
  echo "$name $version"
done < "$sources/packages.txt"

cat > "$licences/README" <<'EOF'
Each directory holds the licence texts of one part of this image.

margit: the margit-store binary, and the Go modules linked into it.
Other directories: the Alpine source package of that name.

The source of every Alpine package in this image is published with the margit release
of the same version, in margit-store_<version>_linux_<arch>_sources.tar.gz:
https://github.com/KimNorgaard/margit/releases

The source of ca-certificates is under the Mozilla Public License 2.0.
EOF
chmod -R a+rX "$licences"
