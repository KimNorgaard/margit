# 0018. Release attestations

- Status: accepted, attestation count and publication dependencies for releases with both images superseded by [0145](0145-forge-release-image.md)
- Date: 2026-12-11
- Feature: Release pipeline (phase 1)
- Supersedes: the attestations in [0015](0015-release-pipeline.md)

## Context

[ADR 0015](0015-release-pipeline.md) attests each release with six `actions/attest` calls in the `release` job: provenance for the archives, one SBOM attestation per archive, and provenance for the image.
In GitHub Actions, the first attestation in a job has always succeeded, and later ones failed about half the time with `error creating tlog entry - (500)` from Rekor, whatever the predicate ([actions/attest#547](https://github.com/actions/attest/issues/547)).
The `v0.0.0-alpha.1` tag failed twice this way.
A failure leaves a draft release and a pushed image, which the `release` job's guards then refuse to overwrite, so every retry needs manual cleanup and a new tag push.

## Decision

Releases have two attestations, both build provenance from `actions/attest`.
Each runs in its own job, so each is the first and only call in its job, and "Re-run failed jobs" retries only the job that failed.

| Job | Needs | Does | Permissions |
|---|---|---|---|
| `release` | `verify` | As in ADR 0015, without the attestation steps. Uploads the archives, their SBOMs and `checksums.txt` as a workflow artifact, and outputs the image index digest | `contents: write`, `packages: write` |
| `attest-files` | `release` | Downloads the workflow artifact and attests every file in it. Uploads the bundle as a workflow artifact | `contents: read`, `id-token: write`, `attestations: write` |
| `attest-image` | `release` | Attests the image index digest and pushes the attestation to GHCR | `packages: write`, `id-token: write`, `attestations: write` |
| `publish` | both `attest` jobs | Uploads the bundle to the draft as `margit_<version>_provenance.sigstore.json` with `--clobber`, then publishes the draft | `contents: write` |

- Workflow artifacts can't change after upload, and a rerun job reads the same artifact.
  So the `attest-files` job signs exactly what `release` built, however often it reruns.
- The archive SBOMs are signed as provenance subjects.
  There are no SBOM-type attestations.
- The image is unchanged from ADR 0015.
  BuildKit attaches its SBOMs to the index, and the index provenance covers them.
- A rerun creates a second attestation for subjects that already have one.
  `gh attestation verify` passes when any attestation verifies.
- Users verify an archive or an SBOM with `gh attestation verify <file> -R KimNorgaard/margit`, and the image as before.

## Alternatives

- **Keep the calls in one job and add a retry step after each.**
  Later calls in a job failed even 60 seconds apart, and each retry doubles the steps.
- **Sign with cosign keyless in a retry loop.**
  ADR 0015 rejected cosign for adding a tool.
  Whether cosign keyless in Actions avoids the 500 is unverified.
- **Keep SBOM attestations, one job per archive.**
  It adds four jobs for SBOMs that the provenance already signs.
  SBOM attestations can come back in a new ADR when actions/attest#547 is resolved.
- **Wait for a fix upstream.**
  Releases stay blocked until then.

## Consequences

- `gh attestation verify --predicate-type https://spdx.dev/Document/v2.3` finds no SBOM attestation for an archive.
  The SBOM file itself verifies as signed build output.
- A transient Sigstore failure costs a job rerun, not a cleanup and a new tag.
- The release asset contract changes, because one provenance bundle replaces the five bundles from ADR 0015.
  No release has published those bundles, so the change breaks nothing.
- No storage format or API changes.
- Tested by the next tag push.
  The pull request run of `release.yml` doesn't reach the new jobs.
