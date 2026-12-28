# 0089. Review index format

- Status: accepted, schema version 3 for a manifest with `review` in a repository with a ref policy superseded by [0093](0093-ref-policy.md), the eight record kinds in "Nodes and records" superseded by [0098](0098-required-status-checks.md), schema version 3 for a manifest with `review`, in a repository with an automatic version, superseded by [0112](0112-automatic-pull-request-versions.md), the bytes that `wal.ReviewHash` covers in "Signed root", only for a version 5 manifest, superseded by [0114](0114-version-five-review-hash.md)
- Date: 2026-12-23
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39), for [Forge API #50](https://github.com/KimNorgaard/margit/issues/50) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)

## Context

[ADR 0087](0087-review-storage.md) stores review records in a B-tree that `Manifest.review` names.
It leaves out the node encoding, the bytes that `review_sha384` covers and the commit that enables review.

## Decision

ADR 0087 stays in force, and the specs will list every field.

### Nodes and records

- A node is a `margit.v1.ReviewNode` of at most 16 KiB with a schema version, repository ID and level.
  A leaf has level 0 and records of at most 4 KiB, and a branch has each child's first key and `ObjectRef`.
- Keys sort in byte order, and their first byte is 1 to 8 for introducer, ref, pull request, version, approval, withdrawal, account operation and forge operation.
  The parts of the ADR 0087 key follow, as hex OIDs, text ULIDs and raw digests.
  An introducer without an account has the ASCII literal `unattributed` in place of the account ID.
- A forge client ID is 1 to 64 bytes of lowercase ASCII `a-z`, `0-9` and `-`, and a zero byte ends it in the key.
  An operation ID is a 26-byte text ULID, so an operation key is at most 92 bytes.
- Every `ReviewOperation` adds its kind and request digest to the values in ADR 0087.
  The kinds are approve, withdraw and merge, and cancellations use merge so a late merge finds them.
  Reusing an ID with another kind or digest is a conflict.
  A withdrawal receipt always names the withdrawn reviewer's account ID.
- In a complete index, no withdrawal record means no earlier withdrawal.
  A missing introducer, ref or registration that an operation needs means refusal.
- An overfull node splits near the middle by size until each part fits, so branches below the root keep at least 30 children.
  A commit that needs level 9 fails before any upload.
  The approval limit never refuses a withdrawal.
- An encoded `MergeBinding` is at most 3,584 bytes, a limit in the Storage API contract.
  The other 512 bytes of the record fit the largest key and receipt, with a 10-byte `seq`.
  The forge checks this before reserving a merge, so size never blocks its cancellation.
- A lookup checks only the nodes it visits, against their `ObjectRef`, level, key order and inherited key range.
  GC and `verify` check the whole tree.
- Readers refuse unknown fields in nodes and `ReviewState`.

### Signed root

- A version 3 manifest must have `review` and keeps the trailing checksum of [ADR 0060](0060-corrupt-metadata.md).
- `wal.ReviewHash` is SHA-384 over `margit.v1.Review`, a zero byte, the marker, `through_seq`, and the root's key, size and SHA-384.
  The marker and key follow 4-byte lengths, and numbers take 8 bytes, all big-endian.
- Every entry that commits a version 3 manifest signs this hash.
- `wal.Guard` refuses a manifest of any version without `review` if its head entry has `review_sha384`.
- GC and `verify` also check the signed head entry against `review` or its absence.
  Unless they match, GC deletes no review nodes there and `verify` reports a problem.
- Out-of-band rollback is unsupported, and the [limits of ADR 0052](0052-signed-state-hash.md#what-stays-undetected) remain.
  A restarted pod, GC and `verify` can accept an older manifest, or a losing entry of the same state with its own root.
  GC can then delete nodes that only the committed tree names.

### Commits

- `Entry` bodies 20 to 25 are `EnableReview`, `RegisterPullRequest`, `RegisterVersion`, `Approve`, `Withdraw` and `CancelMerge`, and `Push.merge` is field 3.
- `EnableReview` writes a ref record with its own `seq` for every live ref, and no introducer records.
- Each CAS attempt chooses the entry key, uploads the nodes, then the entry, and sends the CAS.
- An attempt reads and writes each shared node once, with at most 32 requests at a time.
  Retries reuse nodes already read.

## Alternatives

- Hashing the encoded `ReviewState` fails because protobuf encoding isn't canonical.
- Signing every node proves nothing beyond the signed root.

## Consequences

- The manifest, WAL and bucket formats change, which breaks older pods only in enabled repositories.
- A push of 1,000 commits can read and write 1,000 leaves.
  At 20 ms per request that is 40 seconds serially or 1.3 seconds with 32 at a time (calculated), before branches, splits, retries and admission.
- The performance gate of ADR 0087 adds pushes of 5,000 refs without commits and of 1,000 commits into full leaves.
- [Spec 13](../spec/13-storage-api.md) must define the request digest before release N+1.
- Update Specs 3, 4, 5, 7 and 13, the invariants and the threat model.
- Test downgrades to versions 1 and 2, substituted roots, receipt conflicts, level overflow, withdrawal at the approval limit and cancellation of the largest binding.
