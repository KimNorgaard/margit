# 0145. Publish the forge image alongside storage

- Status: accepted
- Date: 2027-01-01
- Feature: Forge container image [#1542](https://github.com/KimNorgaard/margit/issues/1542)
- Supersedes only the count of two attestations and the corresponding job dependencies in [ADR 0018](0018-release-attestations.md) for releases with both images.

## Context

Operators need the [forge and storage](../concepts/architecture.md#why-storage-and-the-forge-are-split) from one release without building Go binaries.
[ADR 0015](0015-release-pipeline.md) ships only storage as an image.
A registry push can succeed before the release fails, as [rc.1 showed](https://github.com/KimNorgaard/margit/pull/680).
[ADR 0018](0018-release-attestations.md) isolates each attestation in its own job after repeated signing failures.

## Decision

For v0.2.0, GoReleaser builds `ghcr.io/kimnorgaard/margit-forge:<tag>` from the same signed revision as `margit-store`.
Each index includes `linux/amd64`, `linux/arm64` and their BuildKit SBOMs.
Pin each index by SHA-256 digest.
There is no `latest` tag.

### Runtime

Use a separate digest-pinned Alpine base with CA certificates and [tini as PID 1](../prior-art.md#git-child-processes-need-a-reaper).
Run `margit-forge` as 65532:65532 and forward all arguments.
Keep the binary executable so `serve` can start and wait for its [render child](0103-rendered-repository-text.md#child-process) with only `GOMAXPROCS=1` in its environment.
Exclude Git, the storage binary and server secrets from every runtime layer.
Supply forge secrets at runtime only.
The forge never receives bucket credentials or storage signing keys.

### Publication

1. Both `verify` and `release` require GHCR to return 404 for both image tags before building.
   Keep the existing tag and draft guards.
   Apply [ADR 0058](0058-image-package-sources.md) separately to each image.
   Collect Alpine sources before pushing and include licence texts, `LICENSE` and `THIRD_PARTY_LICENSES.txt` in each image.
1. Read exactly one index digest per image by name from GoReleaser.
   Check each platform manifest by digest against its own package list.
   Add `margit-forge_<version>_linux_<arch>_sources.tar.gz` for each architecture to the immutable `release-files` artifact.
1. Keep one file provenance bundle covering all files, including both images' sources.
   Run `attest-image` once per image in separate jobs with the existing permissions and one `actions/attest` call each.
   Push each index's provenance to GHCR.
   Index provenance covers the SBOMs.
1. Only `publish` makes the draft public after all three jobs succeed, both tags resolve publicly to the recorded digests and the draft holds the bundle and all expected files.
   An admin makes the new GHCR package public and links it to the repository before first publication.
   The workflow gains no privileges.

Retry failed attestation or publication jobs against the same outputs.
If the build fails after a push, an admin [checks publication state](../releasing.md#when-a-run-fails) before retrying.
For an unpublished attempt, remove only its draft, tag and [unshared package versions](../releasing.md#delete-an-image) from both packages, including untagged manifests, SBOMs and attestations.
Never replace a published release.

### Offline copy

On a connected host, [verify provenance](../dependencies.md#verifying-a-release) for both original image names and index digests against the published tag and release workflow.
Export each image attestation separately because copying an index alone omits it.
Transfer the signed tag, its commit, both complete indexes, all referenced manifests and blobs, the source archives and the provenance bundles.
Use independently trusted verification roots offline.
Verify the published tag signature and require both image attestations and the file provenance bundle to identify the exact commit it names.
A retry can reuse a tag name after an unpublished attempt.
Verify the bundles against the original subjects, workflow and tag, then check both mirrored digests and every referenced object before deploying by digest.
Reject a rewritten index or a missing platform or SBOM.

## Alternatives

- A shared runtime ships Git and storage tools to the forge.
- Independent releases let one image appear successful while the other fails.

## Consequences

- The release gains one image and two source archives without breaking existing consumers.
  Storage formats, APIs, 0.1.x releases and [tag approval](0140-stable-release-tag.md) stay unchanged.
  Publishing v0.2.0 requires a separate [tag decision](../releasing.md).
- Run the final forge image as non-root on each platform with disposable services.
  Exercise anonymous browsing, rendered Markdown, database bootstrap, migration and checks and an authenticated pull request comment.
  Check that cancellation and shutdown leave no render children.
- Test partial pushes, failed attestations, missing assets and retries without publishing.
  Rehearse a disconnected registry copy and reject altered or incomplete copies.
