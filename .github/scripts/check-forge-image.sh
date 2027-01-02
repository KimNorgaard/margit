#!/usr/bin/env bash
# Checks a margit-forge image that is already in the local Docker, and runs it without
# a network. check-image-sources.sh checks its package list.
# See docs/adr/0145-forge-release-image.md.
set -euo pipefail

image="${1:?usage: check-forge-image.sh <image> <platform>}"
platform="${2:?no platform}"

tmp="$(mktemp -d)"
container=""
cleanup() {
  local status=$?
  if [[ -n "$container" ]]; then
    ((status == 0)) || docker logs "$container" >&2 || true
    docker rm -f "$container" > /dev/null || true
  fi
  rm -rf "$tmp"
}
trap cleanup EXIT

docker image save --platform "$platform" -o "$tmp/image.tar" "$image"
mkdir "$tmp/image"
tar -xf "$tmp/image.tar" -C "$tmp/image"
jq -e 'length == 1' "$tmp/image/manifest.json" > /dev/null || {
  echo "$image doesn't have exactly one manifest for $platform" >&2
  exit 1
}

# The only environment variable is the base image's PATH. jq's errors can quote a
# variable's value, so drop them.
config="$(jq -er '.[0].Config' "$tmp/image/manifest.json")"
jq -e --arg platform "$platform" '
  "\(.os)/\(.architecture)" == $platform
  and .config.User == "65532:65532"
  and .config.Entrypoint == ["/sbin/tini", "--", "/usr/local/bin/margit-forge"]
  and [.config.Env[] | split("=")[0]] == ["PATH"]
' "$tmp/image/$config" > /dev/null 2>&1 || {
  echo "$image has another platform, user, entrypoint or environment" >&2
  exit 1
}

# A file that a later layer deletes still ships, so look in every layer.
jq -er '.[0].Layers[]' "$tmp/image/manifest.json" > "$tmp/layers"
while read -r layer; do
  tar -tf "$tmp/image/$layer" >> "$tmp/files"
done < "$tmp/layers"
if grep -E '(^|/)(git|git-[^/]+|margit-store)$|(^|/)git-core/' "$tmp/files" >&2; then
  echo "$image holds Git or the storage binary" >&2
  exit 1
fi
diff <(echo usr/local/bin/margit-forge) <(grep -E '^(\./)?usr/local/bin/.' "$tmp/files" | sed 's|^\./||') || {
  echo "$image has other files in /usr/local/bin than margit-forge" >&2
  exit 1
}

container="$(docker run -d --pull never --platform "$platform" --network none "$image" \
  serve -storage-url https://storage.invalid)"
docker exec -i "$container" sh -eu << 'EOF'
die() {
  echo "$*" >&2
  exit 1
}

tries=0
until wget -q -O /dev/null http://127.0.0.1:8090/-/assets/style.css; do
  tries=$((tries + 1))
  [ "$tries" -lt 30 ] || die "the forge doesn't answer"
  sleep 1
done

ids="$(awk '/^[UG]id:/ { print $2, $3, $4, $5 }' /proc/1/status | sort -u)"
[ "$ids" = "65532 65532 65532 65532" ] || die "the forge runs as $ids"
[ -s /etc/ssl/certs/ca-certificates.crt ] || die "no root certificates"

# serve starts its render child with this environment.
rendered="$(echo '[{"kind":"comment","text":"**bold**"}]' |
  env -i GOMAXPROCS=1 /usr/local/bin/margit-forge render)" || die "the render child fails"
printf '%s\n' "$rendered" | grep -qF '<strong>bold</strong>' || die "the render child returns the wrong HTML"

cd /usr/share/licenses
grep -qF 'margit-forge_<version>_linux_<arch>_sources.tar.gz' README || die "README doesn't name the source archive"
! grep -F margit-store README || die "README names margit-store"
for file in margit/LICENSE margit/THIRD_PARTY_LICENSES.txt; do
  [ -s "$file" ] && [ -r "$file" ] || die "no $file"
done

# A package without an origin would skip the licence check.
origins="$(awk '/^P:/ { p++ } /^o:./ { o++; print substr($0, 3) } END { exit !(p && p == o) }' /lib/apk/db/installed)" ||
  die "can't list the packages and their origins"
for name in $origins; do
  [ -n "$(find "$name" -type f -size +0c -exec test -r {} \; -print)" ] || die "no licence text for $name"
done
EOF

# tini forwards SIGTERM, and docker kills the forge with status 137 if it doesn't stop.
docker stop -t 20 "$container" > /dev/null
status="$(docker inspect --format '{{.State.ExitCode}}' "$container")"
if [[ "$status" != 0 ]]; then
  echo "the forge exited with $status after SIGTERM" >&2
  exit 1
fi
echo "ok    $image ($platform)"
