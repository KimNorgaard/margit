# 0106. Manifest size cap for approvals

- Status: accepted
- Date: 2026-12-27
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)

## Context

[ADR 0102](0102-registration-manifest-cap.md) caps the manifest at 2 MiB for registrations and leaves approvals undecided.
Each approval adds about 140 bytes to the manifest until [compaction](../architecture.md#compaction-retention-and-gc) folds its WAL entry.
Repeated approvals with new operation IDs can therefore grow it past the cap while compaction is behind or failing.

## Decision

`wal.MaxManifestSize` also applies to commits with the entry body `Approve`, with no exception for a role or credential.

### Check

Each commit attempt, including one after a lost CAS, runs these steps on the manifest it replaces:

1. Check the caller, the repository ID, the markers and that the index is complete.
   A receipt is never read across a [gap](0087-review-storage.md#formats).
1. Look up the operation ID.
   A recorded one gives its receipt or a conflict, as in [ADR 0087](0087-review-storage.md#operations), and the cap doesn't apply.
1. Apply the other approval rules, then upload the review nodes and the entry.
1. Apply the [size check of ADR 0102](0102-registration-manifest-cap.md#check), then send the CAS.

A withdrawal is [never refused for a limit](0087-review-storage.md#index), even if it takes the manifest over the cap.

### Refusal and retries

- The writer returns `wal.ErrManifestTooLarge`, not wrapped in `ErrConflict`, and records nothing about the operation ID.
- The refusal proves only that this request committed nothing.
  Another request with the same ID can still commit, and an approval under another ID can still count.
- If another request with the ID is running or has an unknown outcome, the client reports an unknown outcome and sends the same ID and values again.
- After a withdrawal, the [replay rules of ADR 0086](0086-approval-attestations.md#withdrawal-replay-and-races) apply.
  A replay of a committed approval returns its receipt, and the approval stays withdrawn.
  A delayed approval that never committed is refused, because it doesn't name the withdrawal.

## Alternatives

- **No cap for approvals.**
  Nothing would bound the growth while compaction fails.
- **Check the size before the operation ID.**
  A client that lost the reply to a committed approval would get a refusal.

## Consequences

- At the cap, nobody can add an approval until [compaction or deleted refs](0102-registration-manifest-cap.md#consequences) make room.
  Existing approvals still count.
- GC removes the uploads of a refused approval under its existing rules.
- No format, bucket key or existing contract changes, and nothing breaks, because no release writes approvals yet.
- The implementation updates [Spec 5](../spec/05-wal.md#33-manifest-size-cap), [Spec 13](../spec/13-storage-api.md), the architecture and T1.19b in the [threat model](../threat-model.md).
- Tests cover the exact limit, a lost CAS, a lost reply at the cap, an index gap, overlapping requests, and replay and delayed delivery after a withdrawal.
