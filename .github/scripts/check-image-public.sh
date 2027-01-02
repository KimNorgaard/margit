#!/usr/bin/env bash
# Fails unless anyone can pull the tag from GHCR, it names the expected index and the index still
# has a provenance bundle there. It asks for an anonymous token, so a private package fails.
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

# Succeeds if the manifest with this digest attests DIGEST, and it and its bundle download intact.
attests() {
	local blob actual
	[[ "$1" =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
	get "$manifest" "manifests/$1" >"$raw" || return 1
	actual="$(shasum -a 256 <"$raw" | cut -d' ' -f1)" || return 1
	[[ "sha256:$actual" == "$1" ]] || return 1
	blob="$(jq -er --arg subject "$DIGEST" --arg bundle "$bundle" '
		select(.subject.digest == $subject and .artifactType == $bundle)
		| first(.layers[] | select(.mediaType == $bundle)).digest' "$raw")" || return 1
	[[ "$blob" =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
	actual="$(get '*/*' "blobs/$blob" | shasum -a 256 | cut -d' ' -f1)" || return 1
	[[ "sha256:$actual" == "$blob" ]]
}

token="$(curl -fsS "https://ghcr.io/token?scope=repository:$IMAGE:pull&service=ghcr.io" | jq -er .token)" ||
	fail "GHCR gives no anonymous token, is the package public?"

# The digest of an index is the SHA-256 of its bytes.
actual="$(get "$index" "manifests/$TAG" | shasum -a 256 | cut -d' ' -f1)" ||
	fail "can't read its index anonymously"
[[ "sha256:$actual" == "$DIGEST" ]] || fail "it is sha256:$actual, expected $DIGEST"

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
