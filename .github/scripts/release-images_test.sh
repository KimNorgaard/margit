#!/usr/bin/env bash
# Exercise the checks for releases with two images, without a network or a token.
set -euo pipefail
dir="$(cd "$(dirname "$0")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

refuse() {
	if "$@" >/dev/null 2>&1 </dev/null; then
		echo "unexpected success: $*" >&2
		exit 1
	fi
}
equal() {
	[[ "$1" == "$2" ]] || { echo "got '$1', expected '$2'" >&2; exit 1; }
}

# Images per tag.
equal "$("$dir/release-images.sh" v0.2.0)" "margit-store margit-forge"
for tag in v0.0.0-alpha.2 v0.1.0-rc.6 v0.1.0 v0.1.1; do
	equal "$("$dir/release-images.sh" "$tag")" margit-store
done
for tag in "" v0.2.0-rc.1 v0.2.1 v0.20.0 v0.3.0 v1.0.0 0.2.0; do
	refuse "$dir/release-images.sh" "$tag"
done

# GoReleaser has to skip the forge image for the same tags.
grep -qxF "    disable: '{{ and (not .IsSnapshot) (ne .Tag \"v0.2.0\") }}'" "$dir/../../.goreleaser.yaml" ||
	{ echo "the forge image in .goreleaser.yaml isn't limited to v0.2.0" >&2; exit 1; }

# Digest by exact image name.
store=ghcr.io/kimnorgaard/margit-store:v0.2.0
forge=ghcr.io/kimnorgaard/margit-forge:v0.2.0
a="sha256:$(printf 'a%.0s' {1..64})"
b="sha256:$(printf 'b%.0s' {1..64})"
entry() {
	printf '{"name":"%s","type":"%s","extra":{"Digest":"%s"}}' "$1" "$2" "$3"
}
digest() {
	"$dir/image-digest.sh" "$tmp/artifacts.json" "$1"
}
archive='{"name":"margit_0.2.0_linux_amd64.tar.gz","type":"Archive"}'
echo "[$archive,$(entry "$store" "Docker Image" "$a"),$(entry "$forge" "Docker Image" "$b")]" > "$tmp/artifacts.json"
equal "$(digest "$store")" "$a"
equal "$(digest "$forge")" "$b"
refuse digest ghcr.io/kimnorgaard/margit-forge
refuse digest ghcr.io/kimnorgaard/margit-forge:v0.2

echo "[$(entry "$store" "Docker Image" "$a")]" > "$tmp/artifacts.json"
refuse digest "$forge"
echo "[$(entry "$forge" "Docker Image" "$b"),$(entry "$forge" "Docker Image" "$b")]" > "$tmp/artifacts.json"
refuse digest "$forge"
echo "[$(entry "$forge" Binary "$b")]" > "$tmp/artifacts.json"
refuse digest "$forge"
echo "[$(entry "$forge" "Docker Image" sha256:abc)]" > "$tmp/artifacts.json"
refuse digest "$forge"
echo "[{\"name\":\"$forge\",\"type\":\"Docker Image\"}]" > "$tmp/artifacts.json"
refuse digest "$forge"
echo 'not JSON' > "$tmp/artifacts.json"
refuse digest "$forge"

# Files of a release.
cat > "$tmp/store" <<'FILES'
checksums.txt
margit_0.2.0_darwin_amd64.tar.gz
margit_0.2.0_darwin_amd64.tar.gz.sbom.json
margit_0.2.0_darwin_arm64.tar.gz
margit_0.2.0_darwin_arm64.tar.gz.sbom.json
margit_0.2.0_linux_amd64.tar.gz
margit_0.2.0_linux_amd64.tar.gz.sbom.json
margit_0.2.0_linux_arm64.tar.gz
margit_0.2.0_linux_arm64.tar.gz.sbom.json
margit-store_0.2.0_linux_amd64_sources.tar.gz
margit-store_0.2.0_linux_arm64_sources.tar.gz
FILES
{
	cat "$tmp/store"
	echo margit-forge_0.2.0_linux_amd64_sources.tar.gz
	echo margit-forge_0.2.0_linux_arm64_sources.tar.gz
} > "$tmp/built"
{
	cat "$tmp/built"
	echo margit_0.2.0_provenance.sigstore.json
} > "$tmp/draft"
files() {
	local names="$1" stage="$2"
	shift 2
	"$dir/check-release-files.sh" "$stage" 0.2.0 "$@" < "$names"
}
files "$tmp/store" built margit-store
files "$tmp/built" built margit-store margit-forge
files "$tmp/draft" draft margit-store margit-forge
refuse files "$tmp/store" built margit-store margit-forge
refuse files "$tmp/built" built margit-store
refuse files "$tmp/built" draft margit-store margit-forge
refuse files "$tmp/built" other margit-store margit-forge
refuse files "$tmp/built" built
refuse files /dev/null draft margit-store margit-forge
while read -r name; do
	grep -vxF "$name" "$tmp/draft" > "$tmp/names"
	refuse files "$tmp/names" draft margit-store margit-forge
	{ cat "$tmp/draft"; echo "$name"; } > "$tmp/names"
	refuse files "$tmp/names" draft margit-store margit-forge
done <<<"$(cat "$tmp/draft")"

# GHCR, with a stub that answers like the registry.
cat > "$tmp/curl" <<'STUB'
#!/usr/bin/env bash
set -eu

# The token goes to ghcr.io only, and never into the arguments.
if [[ "${!#}" == https://ghcr.io/v2/* ]]; then
	[[ "$*" != *Bearer* && "$*" != *--location-trusted* ]] || exit 2
	[[ "$(cat)" == 'header = "Authorization: Bearer test"' ]] || exit 2
fi
case "${!#}" in
	"https://ghcr.io/token?scope=repository:kimnorgaard/margit-forge:pull&service=ghcr.io")
		[[ "$PUBLIC" == yes ]] || exit 22
		echo '{"token":"test"}' ;;
	https://ghcr.io/v2/kimnorgaard/margit-forge/manifests/v0.2.0)
		if [[ " $* " == *http_code* ]]; then
			printf '%s' "$CODE"
		else
			[[ "$CODE" == 200 ]] || exit 22
			printf '%s' "$INDEX"
		fi ;;
	https://ghcr.io/v2/kimnorgaard/margit-forge/*)
		url="${!#}"
		cat "${0%/*}/registry/${url##*/margit-forge/}" 2>/dev/null || exit 22 ;;
	*) exit 1 ;;
esac
STUB
chmod +x "$tmp/curl"
export PATH="$tmp:$PATH" TAG=v0.2.0 IMAGE=kimnorgaard/margit-forge GH_TOKEN=test

# An index like BuildKit's, with two images and an attestation manifest for each.
registry="$tmp/registry"
mkdir -p "$registry/manifests" "$registry/blobs"
sha256() {
	echo "sha256:$(shasum -a 256 | cut -d' ' -f1)"
}
# Usage: put <manifests|blobs> <content>. Prints the digest.
put() {
	local digest
	digest="$(printf '%s' "$2" | sha256)"
	printf '%s' "$2" > "$registry/$1/$digest"
	echo "$digest"
}
spdx() {
	jq -nc --arg hex "${1#sha256:}" '{predicateType: "https://spdx.dev/Document",
		subject: [{digest: {sha256: $hex}}],
		predicate: {spdxVersion: "SPDX-2.3", packages: [{name: "git"}]}}'
}
# Usage: sbom <SPDX statement>. Prints the digest of its attestation manifest.
sbom() {
	put manifests "$(jq -nc --arg slsa "$a" --arg spdx "$(put blobs "$1")" '{layers: [
		{digest: $slsa, annotations: {"in-toto.io/predicate-type": "https://slsa.dev/provenance/v1"}},
		{digest: $spdx, annotations: {"in-toto.io/predicate-type": "https://spdx.dev/Document"}}]}')"
}
# Usage: buildkit <amd64 attestation manifest> <arm64 attestation manifest>. Prints the index.
buildkit() {
	jq -nc --arg a "$a" --arg b "$b" --arg amd64 "$1" --arg arm64 "$2" '
		def image($arch; $digest): {digest: $digest, platform: {os: "linux", architecture: $arch}};
		def attestation($image; $digest): {digest: $digest, platform: {os: "unknown", architecture: "unknown"},
			annotations: {"vnd.docker.reference.type": "attestation-manifest", "vnd.docker.reference.digest": $image}};
		{schemaVersion: 2, manifests: [image("amd64"; $a), image("arm64"; $b),
			attestation($a; $amd64), attestation($b; $arm64)]}'
}
amd64="$(sbom "$(spdx "$a")")"
arm64_spdx="$(spdx "$b")"
arm64="$(sbom "$arm64_spdx")"
INDEX="$(buildkit "$amd64" "$arm64")"
export PUBLIC=yes CODE=404 INDEX

"$dir/check-image-absent.sh"
for code in 200 401 403 500 000; do
	CODE="$code" refuse "$dir/check-image-absent.sh"
done

DIGEST="sha256:$(printf '%s' "$INDEX" | shasum -a 256 | cut -d' ' -f1)"
export DIGEST
refuse "$dir/check-image-public.sh"
export CODE=200

# Provenance in GHCR. Each attestation is a manifest that names the image and its bundle.
sigstore=application/vnd.dev.sigstore.bundle.v0.3+json
attest() {
	local blob manifest digest
	blob="$(printf '%s' "$1" | sha256)"
	printf '%s' "$1" > "$registry/blobs/$blob"
	manifest="$(printf '{"artifactType":"%s","subject":{"digest":"%s"},"layers":[{"mediaType":"%s","digest":"%s"}]}' \
		"$sigstore" "$DIGEST" "$sigstore" "$blob")"
	digest="$(printf '%s' "$manifest" | sha256)"
	printf '%s' "$manifest" > "$registry/manifests/$digest"
	printf '{"artifactType":"%s","digest":"%s","annotations":{"dev.sigstore.bundle.predicateType":"%s"}}' \
		"$sigstore" "$digest" "${2-https://slsa.dev/provenance/v1}"
}
attestations() {
	local IFS=,
	echo "{\"manifests\":[$*]}" > "$registry/manifests/${DIGEST/:/-}"
}

refuse "$dir/check-image-public.sh"
attestations
refuse "$dir/check-image-public.sh"
attestations "$(attest sbom https://spdx.dev/Document/v2.3)"
refuse "$dir/check-image-public.sh"
first="$(attest first)"
attestations "$first"
"$dir/check-image-public.sh"

# The first attestation loses its bundle, and a retry adds a second one.
rm "$registry/blobs/$(printf first | sha256)"
refuse "$dir/check-image-public.sh"
second="$(attest second)"
attestations "$first" "$second"
"$dir/check-image-public.sh"
attestations "$second" "$first"
"$dir/check-image-public.sh"

attestations "$(jq -c '.artifactType = "other"' <<<"$second")"
refuse "$dir/check-image-public.sh"
second_manifest="$registry/manifests/$(jq -r .digest <<<"$second")"
cp "$second_manifest" "$registry/manifests/unsafe"
attestations "$(jq -c '.digest = "unsafe"' <<<"$second")"
refuse "$dir/check-image-public.sh"

# Each edited manifest gets its own digest, so only its content can be refused.
edited() {
	local digest
	jq -c "$1" "$second_manifest" > "$tmp/edited"
	digest="$(sha256 < "$tmp/edited")"
	cp "$tmp/edited" "$registry/manifests/$digest"
	attestations "$(jq -c --arg digest "$digest" '.digest = $digest' <<<"$second")"
}
# jq ends the manifest with a newline, which the digest covers.
edited .
"$dir/check-image-public.sh"
for edit in '.subject.digest = "other"' 'del(.subject)' '.artifactType = "other"' \
	'.layers[].mediaType = "other"' '.layers = []'; do
	edited "$edit"
	refuse "$dir/check-image-public.sh"
done

# A valid manifest whose bytes don't match its digest.
attestations "$second"
for extra in ' ' $'\n'; do
	printf '%s' "$extra" >> "$second_manifest"
	refuse "$dir/check-image-public.sh"
	cp "$registry/manifests/unsafe" "$second_manifest"
done
"$dir/check-image-public.sh"
echo altered > "$registry/blobs/$(printf second | sha256)"
refuse "$dir/check-image-public.sh"
printf second > "$registry/blobs/$(printf second | sha256)"
"$dir/check-image-public.sh"

PUBLIC=no refuse "$dir/check-image-public.sh"
INDEX=other refuse "$dir/check-image-public.sh"
DIGEST="$a" refuse "$dir/check-image-public.sh"

# SBOMs in GHCR. Each index has valid provenance, and the message shows that the SBOM was refused.
refuse_sbom() {
	local arch="$1" output
	local -x INDEX="$2" DIGEST
	DIGEST="$(printf '%s' "$INDEX" | sha256)"
	attestations "$(attest first)"
	if output="$("$dir/check-image-public.sh" 2>&1)" ||
		[[ "$output" != *"no usable SPDX SBOM for linux/$arch in $DIGEST" ]]; then
		echo "expected a refused SBOM for linux/$arch, got '$output': $INDEX" >&2
		exit 1
	fi
}
for edit in 'del(.manifests[0])' '.manifests[0].platform.os = "other"' '.manifests += [.manifests[0]]' \
	'.manifests[0].digest = "unsafe" | .manifests[2].annotations["vnd.docker.reference.digest"] = "unsafe"' \
	'del(.manifests[2])' '.manifests += [.manifests[2]]' '.manifests[2].digest = "unsafe"'; do
	refuse_sbom amd64 "$(jq -c "$edit" <<<"$INDEX")"
done
for edit in 'del(.manifests[1])' 'del(.manifests[3])' 'del(.manifests[3].annotations)' \
	'.manifests[3].annotations["vnd.docker.reference.type"] = "other"'; do
	refuse_sbom arm64 "$(jq -c "$edit" <<<"$INDEX")"
done

# The arm64 attestation holds the SBOM of the amd64 image, or a statement that isn't SPDX 2.3 or names
# no package.
refuse_sbom arm64 "$(buildkit "$amd64" "$amd64")"
for edit in '.subject = []' 'del(.subject)' '.predicateType = "other"' \
	'.predicate.spdxVersion = "other"' 'del(.predicate)' \
	'.predicate.packages = []' 'del(.predicate.packages)' '.predicate.packages = {git: {name: "git"}}' \
	'.predicate.packages = [{}]' '.predicate.packages[0].name = ""' '.predicate.packages[0].name = 1'; do
	changed="$(sbom "$(jq -c "$edit" <<<"$arm64_spdx")")"
	refuse_sbom arm64 "$(buildkit "$amd64" "$changed")"
done
for edit in 'del(.layers[1])' '.layers += [.layers[1]]' '.layers[1].digest = "unsafe"' 'del(.layers)'; do
	changed="$(put manifests "$(jq -c "$edit" "$registry/manifests/$arm64")")"
	refuse_sbom arm64 "$(buildkit "$amd64" "$changed")"
done

# A missing or altered attestation manifest or SBOM.
for object in "manifests/$arm64" "blobs/$(printf '%s' "$arm64_spdx" | sha256)"; do
	mv "$registry/$object" "$tmp/object"
	refuse_sbom arm64 "$INDEX"
	{ cat "$tmp/object"; echo; } > "$registry/$object"
	refuse_sbom arm64 "$INDEX"
	mv "$tmp/object" "$registry/$object"
done
"$dir/check-image-public.sh"

# The draft, its tag and its assets, with gh printing saved answers.
gh() {
	case "${!#}" in
		repos/example/test/git/ref/tags/v0.2.0) cat "$tmp/ref" ;;
		"repos/example/test/releases?per_page=100") cat "$tmp/releases" ;;
		*) return 1 ;;
	esac
}
export -f gh
TAG_OBJECT="$(printf 'a%.0s' {1..40})"
export tmp TAG_OBJECT REPO=example/test
guard() {
	bash "$dir/check-draft.sh" "$@"
}
ref() {
	printf '{"object":{"type":"%s","sha":"%s"}}' "$1" "$2" > "$tmp/ref"
}
release() {
	printf '[{"id":%s,"tag_name":"v0.2.0","draft":%s,"assets":[%s]}]\n' "$1" "$2" "$3"
}
asset() {
	printf '{"name":"%s","state":"%s","digest":%s}' "$1" "$2" "$3"
}
mkdir "$tmp/files"
echo archive > "$tmp/files/a.tar.gz"
echo bundle > "$tmp/files/b.json"
sum="\"sha256:$(shasum -a 256 < "$tmp/files/a.tar.gz" | cut -d' ' -f1)\""
archive="$(asset a.tar.gz uploaded "$sum")"
bundle="$(asset b.json uploaded "\"sha256:$(shasum -a 256 < "$tmp/files/b.json" | cut -d' ' -f1)\"")"

# Two pages, with the draft on the second.
older='[{"id":1,"tag_name":"v0.1.0","draft":false,"assets":[]}]'
{ echo "$older"; release 7 true "$archive,$bundle"; } > "$tmp/releases"
ref tag "$TAG_OBJECT"
equal "$(guard)" 7
export DRAFT_ID=7
equal "$(guard "$tmp"/files/*)" 7
refuse guard "$tmp/files/a.tar.gz"
refuse guard "$tmp"/files/* "$tmp/files/missing"
DRAFT_ID=8 refuse guard
DRAFT_ID="" refuse guard

ref commit "$TAG_OBJECT"
refuse guard
ref tag "$(printf 'b%.0s' {1..40})"
refuse guard
rm "$tmp/ref"
refuse guard
ref tag "$TAG_OBJECT"

echo "$older" > "$tmp/releases"
refuse guard
release 7 false "$archive,$bundle" > "$tmp/releases"
refuse guard
{ release 7 true ""; release 8 true ""; } > "$tmp/releases"
refuse guard

for bad in \
	"$(asset a.tar.gz uploaded null)" \
	"$(asset a.tar.gz uploaded '"sha256:"')" \
	"$(asset a.tar.gz uploaded "\"$b\"")" \
	"$(asset a.tar.gz starter "$sum")" \
	"$(asset c.tar.gz uploaded "$sum")" \
	"$archive,$archive"; do
	release 7 true "$bad,$bundle" > "$tmp/releases"
	equal "$(guard)" 7
	refuse guard "$tmp"/files/*
done
