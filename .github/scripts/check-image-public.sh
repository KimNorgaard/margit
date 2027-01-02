#!/usr/bin/env bash
# Fails unless anyone can pull the tag from GHCR, it names the expected index, the index has an SBOM
# for each platform and it still has a provenance bundle there. It asks for an anonymous token, so a
# private package fails.
# It doesn't verify the bundle's signature.
set -euo pipefail
: "${TAG:?}" "${IMAGE:?}" "${DIGEST:?}"

index=application/vnd.oci.image.index.v1+json
manifest=application/vnd.oci.image.manifest.v1+json
bundle=application/vnd.dev.sigstore.bundle.v0.3+json

fail() {
	echo "$IMAGE:$TAG: $*" >&2
	exit 1
}

# GHCR redirects blobs to another host. curl doesn't send the Authorization header there.
get() {
	curl -fsSL --proto-redir =https -K- -H "Accept: $1" \
		"https://ghcr.io/v2/$IMAGE/$2" <<<"header = \"Authorization: Bearer $token\""
}

# A file keeps the exact bytes of a manifest. A shell variable would drop trailing newlines.
raw="$(mktemp)"
trap 'rm -f "$raw"' EXIT

# Downloads an object to $raw and checks its bytes against its digest.
# Usage: fetch <media type> <manifests|blobs> <digest>
fetch() {
	local actual
	[[ "$3" =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
	get "$1" "$2/$3" >"$raw" || return 1
	actual="$(shasum -a 256 <"$raw" | cut -d' ' -f1)" || return 1
	[[ "sha256:$actual" == "$3" ]]
}

# Succeeds if the index in $1 has one image for linux/$2 and one BuildKit attestation manifest for
# it, whose SPDX document names that image and at least one package.
has_sbom() {
	local found image attestation blob
	found="$(jq -er --arg arch "$2" '
		def only: select(length == 1) | .[0];
		([.manifests[]
			| select(.platform.os == "linux" and .platform.architecture == $arch).digest] | only) as $image
		| [.manifests[]
			| select(.annotations["vnd.docker.reference.type"] == "attestation-manifest"
				and .annotations["vnd.docker.reference.digest"] == $image).digest]
		| only
		| "\($image) \(.)"' <<<"$1")" || return 1
	read -r image attestation <<<"$found"
	[[ "$image" =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
	fetch "$manifest" manifests "$attestation" || return 1
	blob="$(jq -er '
		[.layers[] | select(.annotations["in-toto.io/predicate-type"] == "https://spdx.dev/Document").digest]
		| select(length == 1) | .[0]' "$raw")" || return 1
	fetch '*/*' blobs "$blob" || return 1
	jq -e --arg hex "${image#sha256:}" '
		.predicateType == "https://spdx.dev/Document"
		and .predicate.spdxVersion == "SPDX-2.3"
		and any(.predicate.packages | arrays | .[]; (.name | strings) != "")
		and any(.subject[]; .digest.sha256 == $hex)' "$raw" >/dev/null
}

# Succeeds if the manifest with this digest attests DIGEST, and it and its bundle download intact.
attests() {
	local blob
	fetch "$manifest" manifests "$1" || return 1
	blob="$(jq -er --arg subject "$DIGEST" --arg bundle "$bundle" '
		select(.subject.digest == $subject and .artifactType == $bundle)
		| first(.layers[] | select(.mediaType == $bundle)).digest' "$raw")" || return 1
	fetch '*/*' blobs "$blob"
}

token="$(curl -fsS "https://ghcr.io/token?scope=repository:$IMAGE:pull&service=ghcr.io" | jq -er .token)" ||
	fail "GHCR gives no anonymous token, is the package public?"

# The digest of an index is the SHA-256 of its bytes.
get "$index" "manifests/$TAG" >"$raw" || fail "can't read its index anonymously"
actual="$(shasum -a 256 <"$raw" | cut -d' ' -f1)"
[[ "sha256:$actual" == "$DIGEST" ]] || fail "it is sha256:$actual, expected $DIGEST"

platforms="$(cat "$raw")"
for arch in amd64 arm64; do
	has_sbom "$platforms" "$arch" || fail "GHCR has no usable SPDX SBOM for linux/$arch in $DIGEST"
done

# actions/attest lists its attestations under the tag sha256-<hex>.
attestations="$(get "$index" "manifests/${DIGEST/:/-}" | jq -r --arg bundle "$bundle" '
	.manifests[]
	| select(.artifactType == $bundle
		and .annotations["dev.sigstore.bundle.predicateType"] == "https://slsa.dev/provenance/v1")
	| .digest')" || fail "can't read its attestations anonymously"

# A rerun of attest-image adds another attestation, and one usable attestation is enough.
while read -r attestation; do
	if attests "$attestation"; then
		exit 0
	fi
done <<<"$attestations"
fail "GHCR has no usable provenance for $DIGEST, rerun attest-image"
