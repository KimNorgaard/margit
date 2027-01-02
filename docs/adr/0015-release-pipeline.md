# 0015. Release pipeline

- Status: accepted, attestations superseded by [0018](0018-release-attestations.md), the tag name rule in `verify` superseded by [0070](0070-release-candidates-for-v0.1.0.md), the ancestry check in new v0.1.0 verifiers superseded by [0150](0150-release-branch.md)
- Date: 2026-12-11
- Feature: Release pipeline (phase 1)

## Context

[ADR 0003](0003-versioning.md) defines releases as signed tags created by an admin, and every release before `v0.1.0` is a pre-release of `0.0.0`.
The `release tags` ruleset already lets only admins create, update or delete `refs/tags/v*`.
A release ships the `margit` CLI as archives and `margit-store` as a container image that contains `git` ([Storage](../architecture.md#storage)).
Users need a signature, an SBOM and build provenance for every artifact.
[ADR 0002](0002-ci.md) pins every action and tool by SHA, only GitHub-owned actions plus an allowlist may run, and OpenSSF Scorecard checks Signed-Releases, Pinned-Dependencies and Token-Permissions.

## Decision

### GoReleaser

- GoReleaser v2 builds the binaries, archives, checksums, SBOMs and image, and creates the GitHub release.
  Its configuration is `.goreleaser.yaml` in the repository root.
- A new `just release` recipe runs `goreleaser release`, as [ADR 0001](0001-project-layout.md) planned.
  `just release --snapshot` builds everything locally without publishing.
- CI installs GoReleaser with `goreleaser/goreleaser-action` in `install-only` mode, with a pinned version, as ADR 0002 does for golangci-lint.
  The action joins the Actions allowlist.

### Build

- `go build -trimpath` with `CGO_ENABLED=0`, so every binary is static.
  `mod_timestamp` is the commit time, so a rebuild with the same Go toolchain gives the same binaries.
- The version comes from `runtime/debug.ReadBuildInfo`.
  Go stamps the tag into the binary when it builds a clean checkout at that tag, so `cmd/*/main.go` doesn't change and no `-X` ldflags are set.
- CLI archives are `margit_<version>_<os>_<arch>.tar.gz` for `linux` and `darwin` on `amd64` and `arm64`.
  Each holds `margit`, `LICENSE` and `README.md`.
- `margit-store` is built for `linux/amd64` and `linux/arm64` for the image only.
  It is not archived.
- `checksums.txt` lists the SHA-256 of every archive.

### Image

- `ghcr.io/kimnorgaard/margit-store:<tag>` is an index for `linux/amd64` and `linux/arm64`, built with GoReleaser's `dockers_v2`.
  No `latest` tag.
- A root `Dockerfile` starts from `alpine`, pinned by digest, installs `git` with `apk`, copies the prebuilt `margit-store` for the target platform and runs as a non-root user.
- `dockers_v2` builds every platform in one `docker buildx` call.
  The `arm64` `RUN apk add` step runs under QEMU, registered by the `tonistiigi/binfmt` container pinned by digest.
- Dependabot gets a `docker` entry for the base image digest.

### Signatures, SBOM and provenance

| Subject | SBOM | Signed attestations |
|---|---|---|
| Each archive | SPDX JSON from syft, through GoReleaser's `sboms` | Build provenance and SBOM |
| Image index digest | SPDX from BuildKit, attached to the index by `dockers_v2` | Build provenance, pushed to GHCR |

- `actions/attest` (GitHub-owned) creates every attestation.
  It signs with a short-lived Sigstore certificate issued for the workflow's OIDC identity, so no signing key or secret exists.
- The image's SBOM manifests are entries in the image index, so the provenance attestation on the index digest covers them.
- The archive SBOMs and attestation bundles (`*.sigstore.json`) are release assets next to the archives.
- syft is downloaded from its GitHub release and checked against a pinned SHA-256, as `just` is.
- Users verify an archive with `gh attestation verify <file> -R KimNorgaard/margit`, and the image with `gh attestation verify oci://ghcr.io/kimnorgaard/margit-store:<tag> -R KimNorgaard/margit`.
- The target is SLSA Build Level 2.

### Workflow

`.github/workflows/release.yml` runs on `push` of tags `v*` and on pull requests that change `release.yml`, `.goreleaser.yaml`, `Dockerfile` or `justfile`.

| Job | Runs on | Does | Permissions |
|---|---|---|---|
| `snapshot` | Pull request | `just release --snapshot` | `contents: read` |
| `verify` | Tag push | Checks the tag (below), outputs the tag object SHA | `contents: read`, `packages: read` |
| `release` | Tag push, after `verify` | `just release`, creates attestations, uploads the bundles, publishes the release | `contents: write`, `packages: write`, `id-token: write`, `attestations: write` |

GoReleaser OSS builds and publishes in one run, so the `release` job holds write permissions while it builds.
GoReleaser creates the release as a draft with the notes from the tag message.
The job publishes it with `gh release edit --draft=false` after the attestation bundles are uploaded.
The workflow sets `permissions: {}` at the top, and `actions/checkout` runs with `persist-credentials: false`.
A `concurrency` group per tag, without `cancel-in-progress`, runs pushes of the same tag one after another.

`verify` refuses the tag unless all of these hold:

- The tag name is `v0.0.0-<pre-release>`, where `<pre-release>` follows the SemVer 2.0.0 grammar.
  Identifiers are not empty, and numeric identifiers have no leading zeros.
  The ADR that declares `v0.1.0` stable widens the rule.
- The tag is annotated, the GitHub API reports its signature as verified, and it points at `github.sha`.
- The tagged commit is reachable from `origin/main`.
- No image tag in GHCR exists for the tag.

Before it builds, `release` checks two more things.
`refs/tags/<tag>` in its checkout must be the tag object that `verify` checked, so a tag moved between the two jobs fails the run.
No release, draft or published, may exist for the tag.
This check runs in `release` because only a token with `contents: write` lists drafts.
Together with the image check, it stops a moved tag or a rerun from overwriting a published image or release.
An admin recovers from a failed run by deleting its draft release and image tag, then pushing the tag again.

## Alternatives

- **`go build`, `tar` and shell in a `just` recipe.**
  It needs no new tool for today's artifacts.
  Each new target, such as a Homebrew cask, Linux packages or another platform, would be more shell to write and maintain, and GoReleaser already has them.
- **cosign with a held key.**
  The key needs storage, rotation and a secret in the repository.
  Keyless signing through `actions/attest` needs none of them.
- **GoReleaser's `signs` with cosign keyless.**
  It gives the same Sigstore signatures, but adds cosign.
  `actions/attest` also stores the attestations where `gh attestation verify` finds them.
- **The SLSA generator (`slsa-framework/slsa-github-generator`) for SLSA Build Level 3.**
  It isolates provenance generation in a reusable workflow, at the cost of a third-party workflow and a separate signing flow.
  Level 3 can come later without changing what users verify.
- **Native `arm64` runners instead of QEMU.**
  `dockers_v2` builds all platforms in one call, and splitting it needs GoReleaser Pro.
- **A distroless base image.**
  It has no `git` and no package manager.
- **Windows archives.**
  Nobody has asked for them, and the CLI's credential helper is untested on Windows.

## Consequences

- An admin releases by pushing a signed, annotated tag whose message holds the release notes.
- `goreleaser/goreleaser-action` joins the Actions allowlist.
  The other new tools are syft, pinned by SHA-256, and the `alpine` and `tonistiigi/binfmt` images, pinned by digest.
- New targets such as a Homebrew cask are configuration in `.goreleaser.yaml`.
  Each is still a new capability and needs its own row in `docs/features.md`.
- The first push creates the `margit-store` package as private.
  An admin makes it public and links it to the repository once.
- The minimum `git` version is set by the Smart HTTP work.
  The image uses an Alpine release whose `git` meets it.
- Release artifacts are a new public contract: archive names, image name and tags, and the verification commands.
  No storage format or API changes.
- Tested by the `snapshot` job, which builds every artifact and image without publishing.
  The tag checks in `verify` are a shell script with a test that runs it against accepted and refused tag names.
  The first real release is `v0.0.0-alpha.1`.
- CI doesn't check that builds are reproducible.
  Two builds on the same runner image would prove little.
