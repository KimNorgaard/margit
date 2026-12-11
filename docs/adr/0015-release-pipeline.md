# 0015. Release pipeline

- Status: proposed
- Date: 2026-12-11
- Feature: Release pipeline (phase 1)

## Context

[ADR 0003](0003-versioning.md) defines releases as signed tags created by an admin, and every release before `v0.1.0` is a pre-release of `0.0.0`.
The `release tags` ruleset already lets only admins create, update or delete `refs/tags/v*`.
A release ships the `margit` CLI as archives and `margit-store` as a container image that contains `git` ([Storage](../architecture.md#storage)).
Users need a signature, an SBOM and build provenance for every artifact.
[ADR 0002](0002-ci.md) pins every action and tool by SHA, only GitHub-owned actions plus an allowlist may run, and OpenSSF Scorecard checks Signed-Releases, Pinned-Dependencies and Token-Permissions.

## Decision

### Build

- A new `just release` recipe builds the artifacts into `dist/`, as [ADR 0001](0001-project-layout.md) planned.
  It runs `go build -trimpath` with `CGO_ENABLED=0`, so every binary is static.
- The version comes from `runtime/debug.ReadBuildInfo`.
  Go stamps the tag into the binary when it builds a clean checkout at that tag, so `cmd/*/main.go` doesn't change and no ldflags are set.
  `dist/` is in `.gitignore`, so build output doesn't mark the checkout as modified.
- CLI archives are `margit_<version>_<os>_<arch>.tar.gz` for `linux` and `darwin` on `amd64` and `arm64`.
  Each holds `margit`, `LICENSE` and `README.md`.
- The recipe also builds `dist/margit-store_linux_amd64` and `dist/margit-store_linux_arm64` for the image.
  They are not release assets.
- `tar` writes entries sorted by name with owner 0 and the mtime of the tagged commit, and `gzip -n` omits the timestamp.
  With the same Go toolchain, a rebuild gives the same bytes.
- `dist/checksums.txt` lists the SHA-256 of every archive.

### Image

- `ghcr.io/kimnorgaard/margit-store:<tag>` is an index for `linux/amd64` and `linux/arm64`.
  No `latest` tag.
- A root `Dockerfile` starts from `alpine`, pinned by digest, installs `git` with `apk`, copies the `margit-store` binary for the target platform from `dist/` and runs as a non-root user.
  Building outside Docker keeps the VCS stamp, because the build context has no `.git`.
- Each platform builds on a native runner (`ubuntu-24.04` and `ubuntu-24.04-arm`), so `RUN apk add` needs no emulation.
- Dependabot gets a `docker` entry for the base image digest.

### Signatures, SBOM and provenance

| Subject | SBOM | Signed attestations |
|---|---|---|
| Each archive | SPDX JSON from syft | Build provenance and SBOM |
| Each platform image digest | SPDX JSON from syft, scanning the local image | Build provenance and SBOM, pushed to GHCR |
| Image index digest | None | Build provenance, pushed to GHCR |

- `actions/attest` (GitHub-owned) creates every attestation.
  It signs with a short-lived Sigstore certificate issued for the workflow's OIDC identity, so no signing key or secret exists.
- The archive SBOMs and attestation bundles (`*.sigstore.json`) are release assets next to the archives.
- syft is downloaded from its GitHub release and checked against a pinned SHA-256 per runner architecture, as `just` is.
- Users verify an archive with `gh attestation verify <file> -R KimNorgaard/margit`.
  They verify the image by tag with `gh attestation verify oci://ghcr.io/kimnorgaard/margit-store:<tag> -R KimNorgaard/margit`, which checks the index digest.
  A platform digest verifies the same way with `@sha256:<digest>`, and `--predicate-type https://spdx.dev/Document/v2.3` selects its SBOM.
- The target is SLSA Build Level 2.

### Workflow

`.github/workflows/release.yml` runs on `push` of tags `v*` and on pull requests that change `release.yml`, `Dockerfile` or `justfile`.

| Job | Runs on | Does | Permissions |
|---|---|---|---|
| `verify` | Tag push | Checks the tag (below) | `contents: read` |
| `build` | Both | `just release`, syft on the archives, uploads `dist/` as a workflow artifact | `contents: read` |
| `image` | Pull request, per platform | Builds the image and runs syft on it | `contents: read` |
| `image-push` | Tag push, per platform | Same steps as `image`, then pushes by digest | `contents: read`, `packages: write` |
| `publish` | Tag push | Joins the platform digests into the tagged index with `docker buildx imagetools create`, creates attestations, creates the GitHub release | `contents: write`, `packages: write`, `id-token: write`, `attestations: write` |

`image-push` and `publish` start only after `verify` succeeds, and `publish` also waits for `build` and `image-push`.
`image` and `image-push` repeat a few steps so that no pull request run holds a write token.
The workflow sets `permissions: {}` at the top, and `actions/checkout` runs with `persist-credentials: false`.

`verify` refuses the tag unless all of these hold:

- The tag name is `v0.0.0-<pre-release>`, where `<pre-release>` follows the SemVer 2.0.0 grammar.
  Identifiers are not empty, and numeric identifiers have no leading zeros.
  The ADR that declares `v0.1.0` stable widens the rule.
- The tag is annotated, and the GitHub API reports its signature as verified.
- The tagged commit is reachable from `origin/main`.
- No GitHub release exists for the tag.
  An admin who moves a published tag therefore can't overwrite its image.

`publish` runs `gh release create <tag> --verify-tag --prerelease --notes-from-tag`.
The tag message is the release notes, so the admin writes the bucket recreation note from ADR 0003 into it.

## Alternatives

- **GoReleaser.**
  It builds archives, images, SBOMs and signatures from one config file.
  It adds a tool and an action to the allowlist for work that `go build`, `tar` and a dozen lines of shell do.
- **cosign with a held key.**
  The key needs storage, rotation and a secret in the repository.
  Keyless signing through `actions/attest` needs none of them.
- **cosign keyless.**
  It gives the same Sigstore signatures as `actions/attest`, but needs a third-party action or a downloaded binary.
  `actions/attest` also stores the attestations where `gh attestation verify` finds them.
- **The SLSA generator (`slsa-framework/slsa-github-generator`) for SLSA Build Level 3.**
  It isolates provenance generation in a reusable workflow, at the cost of a third-party workflow and a separate signing flow.
  Level 3 can come later without changing what users verify.
- **CycloneDX with `cyclonedx-gomod`.**
  It covers Go modules only and misses the Alpine packages in the image, so the image would need a second tool.
- **A distroless base image.**
  It has no `git` and no package manager.
- **QEMU emulation for the `arm64` image.**
  It needs a third-party action or a privileged container, and runs slower than the native arm runner.
- **Windows archives.**
  Nobody has asked for them, and the CLI's credential helper is untested on Windows.

## Consequences

- An admin releases by pushing a signed, annotated tag whose message holds the release notes.
- No action is added to the allowlist.
  The new tools are syft, pinned by SHA-256, and the `alpine` base image, pinned by digest.
- The first push creates the `margit-store` package as private.
  An admin makes it public and links it to the repository once.
- The minimum `git` version is set by the Smart HTTP work.
  The image uses an Alpine release whose `git` meets it.
- Release artifacts are a new public contract: archive names, image name and tags, and the verification commands.
  No storage format or API changes.
- Tested by the pull request run of `release.yml`, which builds every artifact and SBOM without pushing or publishing.
  The tag checks in `verify` are a shell script with a test that runs it against accepted and refused tag names.
  The first real release is `v0.0.0-alpha.1`.
- CI doesn't check that builds are reproducible.
  Two builds on the same runner image would prove little.
