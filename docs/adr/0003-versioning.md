# 0003. Versioning and compatibility

- Status: accepted, "Until margit is declared stable, every release is a pre-release of `0.0.0`" superseded by [0070](0070-release-candidates-for-v0.1.0.md), the rule in "From v0.1.0" that a new format is written only from release N+1, only for commits to and compaction of a manifest that already has version 5, superseded by [0114](0114-version-five-review-hash.md), the rule in "From v0.1.0" that a new field is written only from release N+1, only for preserving existing SSH signer pins, superseded by [0134](0134-required-ssh-signatures.md)
- Date: 2026-12-10
- Feature: Versioning and compatibility policy (phase 0)

## Context

margit ships three binaries, the Go packages in `pkg/`, the Storage API and a set of bucket formats.
A rolling update on Kubernetes runs old and new `margit-store` pods against the same bucket at the same time.
The formats carry schema versions ([storage invariants](../architecture.md#storage-invariants)), but nothing says how they may change.
The formats will change often until the design settles.

## Decision

### Versions

- margit follows [Semantic Versioning 2.0.0](https://semver.org/) strictly.
- One version covers every binary and the Go module.
- Releases are signed tags `vX.Y.Z` or `vX.Y.Z-<pre-release>`, created by an admin.
- Until margit is declared stable, every release is a pre-release of `0.0.0`: `v0.0.0-alpha.1`, `v0.0.0-alpha.2`, and so on.
- `v0.1.0` is released only when the bucket formats and the Storage API are declared stable.
  A new ADR records that decision.

### Before v0.1.0

- No compatibility between pre-releases.
  Any release may change formats, APIs, flags and configuration.
- Release notes say when existing buckets must be recreated.
- Upgrades use the `Recreate` deployment strategy.
  Rolling upgrades are not supported.
- Formats carry versions from the first release anyway.
  The manifest and the admission contract have a schema version.
  WAL entries, attestations and events are typed protobuf messages.
- A pod that reads a schema version newer than it knows refuses to serve that repository.

### From v0.1.0

- Two adjacent minor versions can run against one bucket at the same time.
- A new format or field is readable in release N and written from release N+1.
- Protobuf field numbers are never reused, and field types never change.
- Unknown protobuf fields are kept when a pod rewrites a message, such as the manifest during a CAS.
- Removing a configuration key is a breaking change, because unknown keys are rejected ([principles](../principles.md#simplicity)).

## Alternatives

- **Start at `v0.1.0` and bump the minor version for each release.**
  A new minor version would suggest a stability step that hasn't happened.
- **Calendar versioning.**
  It says nothing about compatibility.
- **Separate versions per binary.**
  They are built from one module, so separate versions add bookkeeping and no information.
- **Support rolling upgrades from the first release.**
  The read-then-write rule would slow down format changes while the design still moves.

## Consequences

- Pre-release users recreate buckets when a format changes.
- From `v0.1.0`, every pull request that changes a format says which release starts writing it.
- The schema version check becomes a storage invariant in `docs/architecture.md`, in the change that implements it.
- The release pipeline ADR uses these tag rules.
- Before `v0.1.0`, format tests check that a newer schema version is refused.
- From `v0.1.0`, golden files from the previous release in `testdata/` check that old data still decodes.
  An e2e test runs releases N-1 and N against one bucket.
