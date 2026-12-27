# 0107. Manifest size cap for merges and cancellations

- Status: accepted, the sentence in "Check" that registrations keep their order, only for automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md)
- Date: 2026-12-27
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)

## Context

[ADR 0050](0050-read-and-request-limits.md#manifest-size-cap) refuses a push that would grow the manifest past 2 MiB.
[ADR 0102](0102-registration-manifest-cap.md) and [ADR 0106](0106-approval-manifest-cap.md) extend that cap to registrations and approvals, and ADR 0102 leaves merges undecided.
A merge or a cancellation adds about 140 bytes to the manifest until [compaction](../architecture.md#compaction-retention-and-gc) folds its WAL entry.
A refused merge leaves no receipt, so the forge must [cancel it](0087-review-storage.md#operations) before it releases the pull request.
A cap on cancellations can therefore delay that release, but without one, repeated merges and cancellations could grow the manifest without bound while compaction fails.

## Decision

`wal.MaxManifestSize` also applies to a `Push` entry with `merge` set and to a `CancelMerge` entry.
No role or credential is exempt, and cancellations have no reserved space.

### Check

Each commit attempt, including one after a lost CAS, runs these steps on the manifest it replaces:

1. Check the credentials in the table below, then the repository ID, the markers, that the index is complete, and the request digest.
1. Look up the operation ID.
   A recorded one gives its receipt or a conflict, as in [ADR 0100](0100-review-request-digest.md#retries), and the cap doesn't apply.
1. Apply the other rules for the operation.
1. Build the review nodes and the signed entry in memory, and apply the [size check of ADR 0102](0102-registration-manifest-cap.md#check) to the exact manifest that the CAS would write.
1. Upload the nodes and the entry, then send the CAS.

| Request | Credentials checked before the receipt lookup |
|---|---|
| Merge through the API | The caller's token with `Write` and the forge credential, [both required](0087-review-storage.md#operations) |
| Merge in the browser | The access check and the forge client check that [ADR 0092](0092-browser-merge.md#confirmation) repeats for each attempt |
| Cancellation | The forge credential alone, and [no `Authorization` header](0101-forge-cancellation-actor.md#decision) |

The size check comes before the uploads, unlike in ADR 0102, because recovery repeats a refused cancellation without a limit.
Pushes, registrations and approvals keep their order.

### Refusal and retries

- The writer returns `wal.ErrManifestTooLarge`, not wrapped in `ErrConflict`, and records nothing about the operation ID.
  The Storage API answers 409 with the code `manifest_too_large`, as for an approval.
- The refusal proves only that this request committed nothing.
  Another merge or cancellation with the same operation ID can still commit.
- The writer resolves a lost CAS reply by [reading the manifest back](../spec/05-wal.md#5-resolving-a-failed-cas).
  If that proves a conflict, the CAS can never land, and the next attempt can be refused for size.
  If the outcome is still unknown, the writer reports that, starts no other attempt and never reports a refusal for size.
- A refusal of either operation never releases the reservation.
  The pull request stays `merging`, and [recovery](0092-browser-merge.md#recovery) continues with the same operation ID and binding.
  Only a receipt that matches the whole binding ends it.
- Once there is room, either the merge or the cancellation can commit, and the other gets its receipt.
  A merge must still pass every rule at that time, including its deadline if it has one.

## Alternatives

- **No cap for merges.**
  Direct pushes would stop at the cap while merges continued past it.
- **No cap for cancellations, as for withdrawals.**
  At the cap, anyone with `Write` could repeat a refused merge and its cancellation, and each round would grow the manifest.
  A withdrawal has to take effect at once because it removes an approval.
  A delayed cancellation only keeps the pull request reserved.
- **The size check after the uploads, as for registrations.**
  Every retry of a refused cancellation would leave new unreferenced objects.
- **Reserved space above the cap for cancellations.**
  It needs a second limit, and cancellations still fail once it is full.
- **Release the reservation after a refusal for size.**
  A delayed merge could commit after the pull request was closed or refreshed.

## Consequences

- At the cap, nobody can merge, and a pull request with a pending merge can't be closed, refreshed or merged under another operation until there is room.
- This has no time limit, even when maintenance is healthy.
  Compaction starts only at 256 entries that are old enough to fold, or at 16 packs if some can merge.
  Below both, a full manifest stays full until someone makes room.
- To make room, someone with `Write` deletes unused branches or tags that no [ref policy](0093-ref-policy.md) protects.
  At the cap, one push must free about 300 bytes (calculated), because the deletion and the cancellation each add an entry.
  A manifest above the cap needs more.
  If no refs can safely be deleted and compaction cannot run, the reservation stays in place.
  The recovery guide must describe this limit and how to confirm the receipt after space becomes available.
- Other writes can take the freed space first, so a cancellation can need several tries.
- A refusal for size uploads nothing in that attempt.
  An earlier attempt that lost its CAS leaves unreferenced objects, which GC removes under its existing rules.
- The size of a merge binding still [never blocks its cancellation](0089-review-index.md#nodes-and-records).
  Only a full manifest does.
- No format, bucket key or existing contract changes, and nothing breaks, because no release writes merges or cancellations yet.
- The implementation updates [Spec 5](../spec/05-wal.md#33-manifest-size-cap), [Spec 13](../spec/13-storage-api.md), the architecture and T1.19b in the [threat model](../threat-model.md).
  The forge's part updates [Spec 14](../spec/14-forge-api.md) and the [recovery guide](../recovery.md).
- Tests, for both operations unless stated:
    - Commit at exactly 2 MiB, and refuse one byte more, and any on a manifest already at the cap, without an upload or a CAS.
    - Lose the first CAS to a write that fills the manifest, and expect a refusal.
      Lose it to a compaction that makes room, and expect a commit.
    - Lose the reply to a commit that reaches the cap, retry, and expect the receipt and no new entry.
    - Lose a CAS reply while another write fills the manifest.
      Expect a refusal for size if read-back proves the conflict, and an unknown outcome with no other attempt if read-back fails until the deadline.
    - Leave out or invalidate each credential in the table, and add an `Authorization` header to a cancellation.
      Expect a denial at the cap, with and without a receipt.
    - Fill the manifest with 255 old entries and fewer than 16 packs, and run maintenance and several cancellations.
      Expect no compaction, no uploads and the pull request still `merging`.
      Delete unused refs, and expect the next cancellation to commit.
    - Refuse a merge and its cancellation at the cap, then make room and race them.
      Expect one receipt, and the target ref to move only if the merge won.
    - In the forge, refuse both at the cap and restart the pod.
      Expect the pull request to stay `merging`, and one matching receipt to end the operation after room is made.
