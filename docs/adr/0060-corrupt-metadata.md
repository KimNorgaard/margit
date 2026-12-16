# 0060. Detect corrupt manifests and name claims

- Status: proposed
- Date: 2026-12-16
- Feature: none, storage audit findings [#526](https://github.com/KimNorgaard/margit/issues/526) and [#527](https://github.com/KimNorgaard/margit/issues/527)

## Context

GC deletes what no manifest and no name claim references ([Spec 3](../spec/03-bucket-layout.md), section 7).
Neither object has a checksum, and both can decode after a bit changes.
One flipped bit in a manifest can turn a `packs` or `entries` field into an unknown protobuf field.
Pods accept that manifest, because the guard compares only refs, default branch and visibility ([ADR 0052](0052-signed-state-hash.md)), and GC deletes the dropped pack.
One flipped bit in a claim's `repo_id` can give another valid ULID, and GC then deletes the whole repository as unnamed.

## Decision

### Manifest checksum

`Manifest` gains `bytes sha384 = 10`, and the manifest's `schema_version` rises to 2.

`manifest.Encode` writes:

1. The message with `schema_version` 2 and without `sha384`.
1. Field 10 as the last 50 bytes, which are the tag `0x52`, the length `0x30` and the SHA-384 of every byte before the tag.

`manifest.Decode` checks the bytes it read, because protobuf encoding isn't canonical.
It checks them before it validates any other field, so every damaged manifest gives the same error:

| `schema_version` | Rule |
|---|---|
| 2 | The last 50 bytes must be field 10 with the SHA-384 of the bytes before it. Otherwise `Decode` returns `ErrCorrupt`. |
| 1 | Accepted without a checksum, unless field 10 is present. Then `Decode` returns `ErrCorrupt`. The next write stores version 2. |
| Other | Refused, as today |

The rule for field 10 in version 1 covers a flipped bit that turns the tag of `seq` into a second `schema_version`.

`Decode` clears `sha384` in the message it returns, so a rewrite can't carry an old checksum.
`wal.MaxManifestSize` counts the 50 bytes.

Every reader gets the check, because all of them call `Decode`:

- `wal.Guard.Read` changes to treat `manifest.ErrCorrupt` as a refusal.
  Today it passes the error on without counting it.
  It returns `ErrStateRefused`, logs an error and increments `margit_manifest_refused_total`.
  The log has no `seq`, because the manifest didn't decode.
- GC skips the repository and deletes nothing in it, as it does for any manifest it can't read.
- GC also deletes nothing in a repository whose manifest has version 1.
  An idle repository may never be rewritten, and its manifest has no checksum.
- Compaction fails, so it never rewrites a damaged manifest.
- `verify` reports the manifest as a problem.

### GC checks claims against the listing

Repository creation writes the manifest before the claim.
GC reads every claim before it lists `repos/`, so every claimed ID is in that listing.

GC deletes no unnamed repository in a run when:

- a claimed ID has no prefix in the `repos/` listing,
- two claims hold the same ID, or
- the `repos/` listing fails partway.

In the first two cases it logs an error with the claim's key.
After a failed listing it doesn't look for missing IDs, because healthy repositories would be missing too.
GC already applies the same rule to a claim that fails to read.
To know this before it deletes, GC collects the `repos/` listing first.
The check needs no extra request.

## Alternatives

- **Keep `schema_version` 1 and add the field.**
  An older pod keeps unknown fields when it rewrites a manifest, so it would store the old checksum with new content, and newer pods would refuse the repository.
  Version 2 makes the older pod refuse the manifest instead.
- **GC keeps every pack a WAL entry names, unless a checkpoint replaced it.**
  It needs no format change, but no entry names the packs that compaction writes.
- **A checksum in object metadata.**
  It would have to pass through the object store interface and each backend.
- **Sign the manifest.**
  ADR 0052 rejected it, because compaction would need to sign and an older signed manifest stays valid.
- **A checksum in the name claim.**
  Claims are never rewritten, so existing ones would stay without one.

## Consequences

- The manifest format changes, and the change is breaking.
  A pod from before this change refuses a repository once a newer pod has written to it.
  Pre-releases before `v0.1.0` don't support rolling upgrades ([Spec 4](../spec/04-formats.md), section 6.2), so operators stop the old pods first and can't go back.
  The release notes say so.
- The checksum finds a change after `Encode`.
  It doesn't find a manifest that was wrong in memory before that, and it doesn't stop a bucket writer, who can compute it.
- A damaged manifest takes its repository offline until an operator restores it.
  Today the repository stays up and loses data later.
- A damaged claim stops the deletion of unnamed repositories in the whole bucket until it is repaired.
  Other GC work continues.
- A pod keeps each claim it has read in memory ([ADR 0045](0045-fetch-store-reads.md)).
  After an operator repairs a claim, pods that read the damaged one must restart.
  The recovery runbook says so.
- Orphaned uploads and replaced packs of a repository with a version 1 manifest stay until its next write.
- Encoding and decoding hash the manifest once, at most 2 MiB.
- The implementation updates Spec 3 section 7, Spec 4 sections 2.1 and 3 and appendix A.1, Spec 5 section 2.1, Spec 12 for the metric, the storage invariants, the threat model and the traceability matrix.
- Tests:
    - Every single-bit flip of an encoded manifest, with `seq` 1 and with a higher `seq`, is refused by `Decode` with `ErrCorrupt` or `ErrSchemaVersion`.
    - A version 1 manifest decodes, and the next write stores version 2.
    - Fixed bytes for an encoded version 2 manifest.
    - The manifest fuzz target gets version 2 seeds.
    - `Guard.Read` refuses and counts a damaged manifest, `verify` reports it, and GC deletes nothing in its repository.
    - Every single-bit flip of a claim that still decodes to another ID makes GC delete no repository.
    - GC with two claims for one ID, or with a `repos/` listing that fails partway, deletes no unnamed repository.
    - GC deletes nothing in a repository with a version 1 manifest.
