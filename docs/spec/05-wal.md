# 5. The write-ahead log and commit protocol

- Status: draft
- Updated: 2027-01-02

## Abstract

This document specifies how a writer commits a change to a repository's write-ahead log and manifest in margit.
A commit uploads any new pack data, pack index, and signed log entry as write-once objects, then makes them visible with one compare-and-swap on `repos/<id>/manifest`.
When that compare-and-swap returns a precondition failure or an unknown outcome, the writer resolves what happened by reading the manifest back within a bounded time window.
The protocol provides linearizable, atomic commits per repository using only single-object conditional writes from the object store.

## 1. Introduction

Every change to a repository in margit becomes one entry in its write-ahead log and one replacement of `repos/<id>/manifest`.
There is no lock service, no coordinator node, and no database holding ref state.
The object store's conditional write is the only synchronization between pods.

Because a pod holds no durable state of its own, any pod can commit to any repository by reading a snapshot of `repos/<id>/manifest`, uploading write-once objects for its change, and racing to replace the manifest with a compare-and-swap ([Spec 1, Overview and terminology](01-overview.md)).
If two pods commit at the same time, the object store lets one compare-and-swap succeed and rejects the other.
The winner's change becomes visible as a unit, and the loser's uploads remain unreferenced and invisible.

When every request returns cleanly, the protocol is four PUTs in sequence.
When the network drops the reply to a compare-and-swap, the writer does not know whether its change landed, and neither does anyone else until they read the manifest back.
This document defines the write-ahead log, the commit sequence, the time bounds, the read-back procedure that resolves ambiguous writes, and the guarantees that callers and readers get.
For conditional-write semantics and outcome classification, see [Spec 2, The object store contract](02-object-store.md).
For protobuf message layouts, see [Spec 4, Data formats](04-formats.md).

## 2. The log

A repository's write-ahead log is an ordered sequence of immutable objects, one per committed change.
Each entry carries a strictly increasing sequence number, `seq`, starting at 1 when the repository is created ([Spec 6, Names and repository creation](06-names.md)).
Every subsequent commit advances `Manifest.seq` by exactly one.

Each entry lives at `repos/<id>/wal/<seq>-<ulid>`, where `<seq>` is the decimal sequence number zero-padded to 20 digits and `<ulid>` is a fresh ULID chosen for that commit attempt ([Spec 3, Bucket layout](03-bucket-layout.md)).
Zero-padding makes lexical key order match numeric sequence order.
Readers MUST NOT discover log entries by listing `repos/<id>/wal/`.
Instead, `Manifest.entries` holds an `ObjectRef` for every committed entry, ordered from oldest to newest.
Compaction later folds older entries out (Section 8).
Storing descriptors rather than entry bodies keeps `repos/<id>/manifest` small as the log grows.

Each WAL object contains a `SignedEntry` protobuf message whose `entry` field holds the encoded bytes of an `Entry` message.
`Entry` records `seq`, `time` (taken from the writing pod's clock), `repo_id`, who caused the change (`actor`, `actor_token_id`, `request_id`, and `actor_account_id`), and a typed `oneof` `body` (`Push`, `CreateRepository`, `SetDefaultBranch`, `SetVisibility`, `EnableReview`, `RegisterPullRequest`, `RegisterVersion`, `Approve`, `Withdraw`, `CancelMerge`, `SetRefPolicy`, `ReportCheck`, or `RegisterAutomaticVersion`).
New change types add new `oneof` cases, so an older consumer decodes an unknown case with no body and skips it ([Spec 4, Data formats](04-formats.md)).

Because every `SignedEntry` carries hybrid `ML-DSA-87` and `ECDSA-P384-SHA384` signatures from the writing pod ([Spec 7, Signatures](07-signatures.md)), the log also serves as the repository's signed audit trail.
`repos/<id>/manifest` itself is unsigned, so a reader of any entry referenced by a manifest MUST check three things before trusting its `body`:

1. The fetched bytes match the `size` and `sha384` recorded in the `ObjectRef`.
1. Both required signatures verify against trusted key IDs over the domain-prefixed message built from the exact `SignedEntry.entry` bytes ([Spec 7, Signatures](07-signatures.md)).
1. The decoded `Entry.repo_id` and `Entry.seq` match the repository ID and sequence number in the key that the manifest supplied.

That third check prevents an altered manifest from substituting a valid signed entry taken from another repository or another sequence number.

### 2.1. Checking a manifest

The three checks above cover an entry.
They say nothing about the manifest that named it, and the manifest is what a pod builds on.
A bucket writer can roll a manifest back to an older version, or rewrite its refs, default branch, or visibility without writing an entry.
Each entry therefore signs `state_sha384`, the hash of the state its commit produces ([Spec 4, Data formats](04-formats.md)), and a pod checks a manifest against the one entry at the manifest's `seq`.

A pod keeps two values per repository for as long as it runs.
The high-water `seq` is the highest `seq` the pod has accepted or committed.
The accepted version is the object-store version of the last manifest it accepted.
A pod that restarts starts with neither.

A pod checks a manifest in these steps:

1. It notes the high-water `seq` before it sends the GET.
1. It refuses the manifest if it doesn't decode, its checksum doesn't match, or its `review` or `ref_policy` breaks the rules for its version ([Spec 4, Data formats](04-formats.md), sections 3.4 to 3.6).
   The manifest is damaged in the bucket, so reading it again gives the same bytes.
1. It refuses the manifest if its `seq` is below that value.
   A manifest committed or accepted before the GET started is visible to the GET ([Spec 2, The object store contract](02-object-store.md), section 3.1), so only a rollback reads lower.
1. If the manifest's version equals the accepted version, it accepts the manifest without reading anything else.
1. Otherwise it finds the entry at the manifest's `seq`, first in `Manifest.entries` and then through the checkpoint chain, and reads it with the three checks above.
1. It refuses the manifest if no entry at that `seq` is listed, if the entry or a checkpoint fails its checks or is missing from the bucket, or if the entry has a `state_sha384` that differs from the hash of the manifest's state.
   An entry without `state_sha384` passes this comparison, because pods older than the field wrote entries without it.
1. It refuses the manifest if its `review`, or its absence, doesn't match the entry's `review_sha384` ([Spec 4, Data formats](04-formats.md), section 4.2), also when the entry has no `state_sha384`.
   A manifest with `review`, which has version `3`, `4` or `5`, needs an entry that signs its hash, and any other manifest needs one with an empty `review_sha384`.
   A bucket writer can produce a mismatch by removing `review` and storing the manifest as version `2` with a new checksum.
   Storing a version `5` manifest as version `3` or `4` gives one too, because the hash depends on the version.
1. It refuses the manifest if its `ref_policy`, or its absence, doesn't match the entry's `ref_policy_sha384` in the same way, also when the entry has no `state_sha384`.
   A manifest with `ref_policy`, which has version `4` or `5`, needs an entry that signs its hash, and any other manifest needs one with an empty `ref_policy_sha384`.
1. It refuses the manifest if the entry registers an automatic version and the manifest's `schema_version` is below `5` ([Spec 4, Data formats](04-formats.md), section 4.13).
1. It accepts the manifest, raises the high-water `seq` to the manifest's `seq` when that is higher, and records the manifest's version.

A failed GET is not a refusal, and the reader may try again.
A writer whose compare-and-swap succeeds raises the high-water `seq` to the `seq` it committed.

Read-back (Section 5) checks every manifest it reads.
So does every read whose result a pod serves, authorizes on, or commits on top of.
That covers the repository lookup and the upload-pack target of [Spec 8, Git over HTTP](08-git-http.md), section 3, the local cache's reconciliation ([Spec 8, Git over HTTP](08-git-http.md), section 4), the repository lookup of [Spec 13, Storage API](13-storage-api.md), section 4, and the read before a default-branch or visibility change.
The local cache notes the high-water `seq` while it handles a request, and serves its copy only when that copy's `seq` is at or above the noted value.
A request therefore never gets a state older than one the pod had accepted or committed before the request arrived.
Another request can raise the high-water `seq` right after it is noted, and the older copy is still a correct answer, because the two requests overlapped.
Compaction, garbage collection, webhook delivery, and verify read the manifest without the check.
Compaction writes no entry, so a manifest it rewrites from a forged state fails the check on every pod.

- A pod MUST refuse a manifest that is corrupt under [Spec 4, Data formats](04-formats.md), section 3.4.
- A pod MUST refuse a manifest whose `seq` is below the high-water `seq` it noted before the GET.
- Unless the manifest's version equals the accepted version, a pod MUST refuse a manifest when the entry at its `seq` can't be read with the three checks above, or when that entry's non-empty `state_sha384` differs from the hash of the manifest's state.
- Unless the manifest's version equals the accepted version, a pod MUST refuse a manifest whose `review`, or its absence, doesn't match the `review_sha384` of the entry at its `seq`, also when that entry has no `state_sha384`.
- Unless the manifest's version equals the accepted version, a pod MUST refuse a manifest whose `ref_policy`, or its absence, doesn't match the `ref_policy_sha384` of the entry at its `seq`, also when that entry has no `state_sha384`.
- Unless the manifest's version equals the accepted version, a pod MUST refuse a manifest with a `schema_version` below `5` if the entry at its `seq` holds a `RegisterAutomaticVersion`.
- A pod MUST raise the high-water `seq` when it accepts a manifest or wins a compare-and-swap, and MUST NOT lower it while it runs.
- A pod MUST check every manifest whose refs, default branch, or visibility it serves, authorizes on, or commits on top of.
- A pod MUST note the high-water `seq` after a request arrives and before it serves the request from a cached copy, and MUST NOT serve a copy whose `seq` is below the noted value.

## 3. Committing a change

A commit starts from a snapshot, which is a decoded `Manifest` paired with the object-store version returned when `repos/<id>/manifest` was read.
Repository creation at `seq` 1 has no prior manifest and writes the first manifest with a create-only PUT ([Spec 6, Names and repository creation](06-names.md)).
Every commit after creation replaces an existing manifest with a compare-and-swap against the snapshot version.

### 3.1. Preconditions

Before writing any object to the bucket, the writer MUST validate the snapshot, the proposed change, and the resulting manifest.
Checking preconditions first avoids uploading packs and log entries for a change that is invalid or already out of date.

For a `Push` entry, the writer MUST check `updates` against `Manifest.refs`:

- `updates` MUST contain at least one `RefUpdate`.
- If `old_oid` is empty, the ref MUST be absent from the snapshot.
- If `old_oid` is non-empty, the ref MUST exist in the snapshot with that exact OID.
- A push MUST NOT list the same ref name more than once in `updates`.

If any of those checks fails, the writer MUST reject the commit as stale without writing any object to the bucket.
At the HTTP layer, a push that changes no ref, such as deleting only refs that do not exist, writes nothing ([Spec 8, Git over HTTP](08-git-http.md)).
For a `SetDefaultBranch` entry, the target branch MUST exist in `Manifest.refs`, unless it is already `Manifest.default_branch`, in which case nothing is written ([Spec 6, Names and repository creation](06-names.md)).
For a `SetVisibility` entry, the writer MUST accept only private (1) or public (2), treat an unset stored value as private, and write nothing when the value does not change.
An unknown stored value differs from both, so setting private over it writes an entry.
For an `EnableReview` entry, the writer checks its marker and that the manifest has no `review`, and builds every node of the new index ([Spec 4, Data formats](04-formats.md), section 4.7).

A `SetRefPolicy` entry replaces all rules, so the caller names the `revision` it has seen, or an empty one if the repository had no policy.

- For a `SetRefPolicy` entry, the writer MUST set a fresh ULID as the `revision`, also when the rules equal the stored ones.
  An admin renews the revision after a restore this way, and a delayed request that names the older one can then no longer change the rules ([ADR 0093](../adr/0093-ref-policy.md#restore)).
- If the snapshot's policy has another `revision` than the caller names, the writer MUST NOT write anything.
  It succeeds if the stored rules equal the requested ones, because the caller may be repeating a request whose reply was lost, and otherwise reports a conflict.
- The writer MUST report a conflict when a `SetRefPolicy` entry loses its compare-and-swap, and MUST NOT retry on the newer manifest.

After the revision check, release N refuses any addition to a branch's SSH signer pins, even a pair already on another branch ([ADR 0134](../adr/0134-required-ssh-signatures.md)).
Preserving or removing pins needs no live signer evidence, so an admin can renew a restored policy even if a key has been removed.
Replaying a signed `SetRefPolicy` uses its recorded policies without consulting today's keys.

For commits after creation, the writer MUST refuse a snapshot that carries no object-store version.
Before uploading anything, the writer MUST also validate the constructed next manifest, checking ref names, OID form, and ref name prefixes.
Those failures are reported as failed before commit rather than stale, and none of them writes any object to the bucket.
The same holds for a push that has to advance the review index and can't prepare its new nodes, for a registration, an approval, a withdrawal, a merge, a merge cancellation or a check report that can't (Sections 3.4 to 3.7 and 3.9), and for any commit that has to advance it while the writer holds another marker than the manifest, or none ([Spec 4, Data formats](04-formats.md), section 3.5.6).

### 3.2. Manifest construction and upload order

Readers reach packs and log entries only through `repos/<id>/manifest`, so objects uploaded before the manifest compare-and-swap stay invisible until the swap lands.
Because those earlier uploads are unreferenced, a failed commit leaves the visible repository state untouched without needing to delete anything.

A writer MUST construct the next manifest from the decoded snapshot while preserving any unknown protobuf fields ([Spec 4, Data formats](04-formats.md)).
The next manifest carries:

- `schema_version` set to that of a version 3, 4 or 5 snapshot and to 2 otherwise, except for an `EnableReview` entry ([Spec 4, Data formats](04-formats.md), section 4.7), and the checksum that [Spec 4, Data formats](04-formats.md), section 3.4 requires.
- A fresh 16-byte random `writer_token`.
- `seq` set to `snapshot.seq + 1`.
- The updated `refs`, sorted by ref name with no duplicates.
- The existing `packs`, with the new `Pack` (data and index `ObjectRef`s) appended if the commit adds objects.
- The existing `entries`, with the new signed entry's `ObjectRef` appended at the end.
- The updated `default_branch`, if the entry changes it.
- The existing `review`, if the snapshot has one, changed as [Spec 4, Data formats](04-formats.md), section 3.5.6 requires, or the new one of an `EnableReview` entry (section 4.7 there).
- The existing `ref_policy`, if the snapshot has one, unchanged.

The writer computes each `ObjectRef`'s byte `size` and `sha384` digest from the bytes it uploads.
Before it uploads a pack, the writer MUST check that the pack and the index each end with the SHA-1 of the bytes before it, and that the index names that pack, and MUST NOT upload either file otherwise.
It MUST also stop before the commit when the bytes it sent don't match the recorded digest.
A disk can damage a file after Git wrote it, and the recorded digest would then make every pod accept the damage, or refuse a pack that the commit named.
Every upload before the manifest MUST use a create-only PUT, and SDK retries MUST be disabled on every PUT ([Spec 2, The object store contract](02-object-store.md)).
The writer MUST send the uploads in this order:

1. Pack data at `repos/<id>/packs/<ulid>.pack`, if the commit adds objects.
1. Pack index at `repos/<id>/packs/<ulid>.idx`, sharing the pack data's ULID, if the commit adds objects.
1. The new nodes of the review index at `repos/<id>/review/<ulid>`, in any order among themselves, if the commit changes the index ([Spec 4, Data formats](04-formats.md), section 3.5.6).
1. Signed WAL entry at `repos/<id>/wal/<seq>-<ulid>`, where `<seq>` is `snapshot.seq + 1` zero-padded to 20 digits and `<ulid>` is a fresh ULID.
1. Manifest at `repos/<id>/manifest` with compare-and-swap (`If-Match` on S3, `ifGenerationMatch` on GCS) against the snapshot version.

Each step comes before the objects that point to it.
Uploading pack data before its index keeps an index from existing before its pack data.
Uploading both pack objects before the signed entry means the objects named by `Push.pack` already exist in the bucket, with `size` and `sha384` computed from the uploaded bytes, before the entry is signed and written.
Uploading every new review node before the signed entry means that the entry exists only after every node this attempt writes is stored.
This does not cover the nodes that the new root keeps from the old index, because the writer doesn't read all of them and one can already be missing ([Spec 4, Data formats](04-formats.md), section 3.5.6).
The writer picks the entry's key before it uploads the nodes, because a record in them can name that key.
Uploading the signed entry before the manifest compare-and-swap means every object the writer uploaded for the commit is already durable at the instant the manifest becomes visible.

Write access can change during an upload.
The optional final write check for a push runs once per attempt, after step 4 and before the deadline checks for step 5.
It repeats only admission's `Write` check with the original principal, account ID, organization and repository names and IDs, and the visibility of the manifest the attempt would replace.
The check has up to 10 seconds on the first attempt and only the time left in the retry window on a newer manifest (Section 6.1).
The commit deadline still applies (Section 4).
A denial, error or timeout stops the push before the manifest compare-and-swap and leaves the uploads for garbage collection.
Read-back and identical resends resolve the same attempt without another check (Section 5).

A commit that adds no objects, such as a ref deletion, a ref update to an existing commit, a default-branch change, a visibility change, a ref policy change, a registration, an approval, a withdrawal, a merge, a merge cancellation, or a check report, skips steps 1 and 2.
A commit that adds no node to the review index skips step 3.
If step 1, 2, 3, or 4 fails with any error, including precondition failed or unknown outcome from the object store, the writer MUST stop without sending the manifest compare-and-swap and MUST NOT retry the upload.
Retrying a create-only upload after a lost reply would receive a precondition failure from the writer's own first upload, while failing cleanly lets the caller retry with fresh keys.
If the first compare-and-swap in step 5 fails locally before anything is sent, the writer MUST report failed before commit.
If step 5 returns success with a new version, the commit is durable and the writer returns the new manifest paired with that version.

```mermaid
sequenceDiagram
    participant W as Writer
    participant S as Object store

    W->>S: PUT repos/<id>/packs/<ulid>.pack (create-only)
    S-->>W: 200 OK
    W->>S: PUT repos/<id>/packs/<ulid>.idx (create-only)
    S-->>W: 200 OK
    W->>S: PUT repos/<id>/wal/<seq>-<ulid> (create-only)
    S-->>W: 200 OK
    W->>S: PUT repos/<id>/manifest (If-Match: v1)
    S-->>W: 200 OK (version v2)
```

### 3.3. Manifest size cap

Every pod reads the whole manifest on each request, so a manifest that grows without bound slows every request to the repository, on every pod.
A push can add refs without limit, and long ref names grow the manifest as fast as many refs do, so the cap counts bytes, not refs.
A registration (Section 3.4) moves no ref and puts its records in the review index, but its entry stays in the manifest until compaction folds it (Section 8).
Someone who keeps refreshing a pull request could therefore grow the manifest without a push while compaction is behind ([ADR 0102](../adr/0102-registration-manifest-cap.md)).
So could a reviewer who approves the same version again and again (Section 3.5, [ADR 0106](../adr/0106-approval-manifest-cap.md)).
So could a forge that keeps reserving merges and cancelling them (Sections 3.6 and 3.7, [ADR 0107](../adr/0107-merge-manifest-cap.md)).
So could an admin who sets the same ref policy again and again (Section 3.1, [ADR 0119](../adr/0119-check-and-policy-manifest-cap.md)).
So could a CI system that reports the same check again and again (Section 3.9, [ADR 0119](../adr/0119-check-and-policy-manifest-cap.md)).

Before each manifest compare-and-swap of a push that is no merge, including each retry of Section 6.1, the writer MUST refuse the push when the next manifest encodes to more than 2 MiB (2,097,152 bytes) and to more bytes than the manifest it replaces.
The writer measures the next manifest with its new pack, its new entry's `ObjectRef` and the 50 bytes of its checksum.
The entry counts, because otherwise a push that moves a ref would leave the refs the same size and add an entry each time.
A push that shrinks a manifest already above the cap still commits, so a repository over the cap can always get back under it.
It has to remove more bytes of refs than its entry's `ObjectRef` adds, about 140, so above the cap a push that deletes one short ref is refused, and one that deletes several commits.

A registration and an approval have the same limit, whoever sends them.

In every commit attempt of a `RegisterPullRequest`, `RegisterVersion` or `Approve` entry, the writer MUST refuse the registration or approval before the first compare-and-swap when the next manifest encodes to more than 2 MiB and to more bytes than the manifest it replaces.
The writer measures the next manifest after it uploaded the entry, with the entry's `ObjectRef`, the new `review` and the checksum.
A resend of the same compare-and-swap (Section 5) writes the same bytes over the same version, so it needs no new check.
A registration or an approval always makes the manifest larger, so a manifest at or above the cap takes none until compaction or a push makes it smaller.
The writer refuses an ID that the index already holds while it prepares the nodes, before it measures anything, so a registration that landed at the cap is never reported as too large.
It answers an approval that it already recorded from the receipt, before it uploads or measures anything (Section 3.5), so the same holds for an approval.

A merge and a merge cancellation have the same limit, but the writer measures them earlier.
A forge whose cancellation is refused for the size sends it again until it commits, without a limit, and each refusal after the uploads would leave more unreferenced objects.

- In every commit attempt of a merge or a `CancelMerge` entry, the writer MUST refuse the merge or cancellation before it uploads any node or the entry when the next manifest encodes to more than 2 MiB and to more bytes than the manifest it replaces.
  The writer has built the nodes and signed the entry by then, so it knows the entry's `ObjectRef` and measures the exact manifest that the compare-and-swap would write.

A ref policy change has the same limit and the same order as a merge.

- The writer MUST refuse a `SetRefPolicy` entry before it uploads anything when the next manifest encodes to more than 2 MiB and to more bytes than the manifest it replaces.
  It compares the expected revision first (Section 3.1), so a request whose rules are already stored succeeds at the cap, and one that names an old revision for other rules is a conflict there.
  Equal rules under the current revision are refused, because they would add an entry as any other rules do.
  A change that removes more bytes of rules than its entry's `ObjectRef` adds commits, also above the cap.

A renewal after a restore has no exemption, because the writer can't tell that a manifest was restored.

An automatic registration also measures the manifest before uploading anything.
A forge can send the same request again after it loses a reply, and each refusal after an upload would leave more objects for GC.

- In every commit attempt of a `RegisterAutomaticVersion` entry, the writer MUST refuse the registration before it uploads any node or the entry when the next manifest encodes to more than 2 MiB and to more bytes than the manifest it replaces.

A check report has the same limit at the same point, because a reporter can send a refused report again without a limit too.

- In every commit attempt of a `ReportCheck` entry, the writer MUST refuse the report before it uploads any node or the entry when the next manifest encodes to more than 2 MiB and to more bytes than the manifest it replaces.
  A check that a rule requires has no exemption and no reserved space, because its reporter could otherwise fill the manifest.

`SetDefaultBranch`, `SetVisibility` and `Withdraw` commits have no such limit.
No limit may stop a withdrawal ([ADR 0087](../adr/0087-review-storage.md#index)), so one can take the manifest over the cap.

A refused push, registration, approval, merge, cancellation, ref policy change or check report reports manifest too large and sends no further compare-and-swap.
For all of them except a push, this says only that this commit attempt committed nothing.
Another attempt to commit the same registration, approval, merge, cancellation, ref policy or check report can still land.

Waiting doesn't always make room, even if maintenance is healthy.
Compaction goes by the number of entries and packs, never by the size of the manifest in bytes (Section 8.4).
Once 256 entries are old enough, compaction folds them, but that doesn't always make enough room.
Withdrawals committed since then can leave the manifest above the cap with fewer than 256 entries.
With fewer than 256 entries in total, whatever their age, and either fewer than 16 packs or no packs to merge, time alone never makes room.
A withdrawal can add the 256th entry, allowing compaction once enough entries have aged.
Another way to free space is to push a deletion of unused refs.
That push has to free room for its own entry and for the entry of the cancellation or other write that waits, about 300 bytes together, plus any bytes by which the manifest already exceeds the cap.
Another write can take the room first.

A pack, review node or entry uploaded before the refusal stays unreferenced until garbage collection removes it, as after a lost compare-and-swap.
10,000 refs of typical length encode to about 609 KiB, so the cap leaves room for about 33,000.

### 3.4. Registrations

An approval counts only for a pull request version that storage registered itself ([ADR 0087](../adr/0087-review-storage.md#operations)).
For a person, a `RegisterPullRequest` or `RegisterVersion` entry holds the registration, and the review index gets the same values in the same compare-and-swap ([Spec 4, Data formats](04-formats.md), sections 3.5.6 and 4.8).
A registration carries no pack and changes no ref, default branch or visibility.

For a forge client acting on its own, Section 3.4.5 applies instead.
Before it uploads anything, the writer refuses a person's registration if the index can't take its records, if the index already holds one of its IDs, or if the opener or the author isn't the entry's actor.
All of these are failures before commit (Section 6).
The commit makes one attempt.
The retry of Section 6.1 is only for pushes, because a registration depends on the tips of two branches and another write can have moved either.
An attempt that loses its compare-and-swap therefore ends in a conflict, and the next one starts again with the checks below (Section 3.4.2).

[Spec 13, Storage API](13-storage-api.md), sections 4.5 and 14.3, specifies the routes that read and write a registration, and who may send each request.

#### 3.4.1. Checking a request

The forge asks for a registration and can be wrong about any value, so the writer checks each one against the repository.
A request names the repository ID, the marker, the pull request ID, the version ID, the tip commits of the source and the target branch, and their merge base.
The first one for a pull request also names both refs.

- A writer MUST take the opener and the author from the authenticated caller, and MUST refuse a caller without a human account.
  A request has no field for either, because the opener can't approve and the forge must not choose who that is.
- It MUST refuse a request that names another repository ID than its own, or a marker other than the one it holds and the one in `review`, or a repository whose `through_seq` differs from `seq`.
  After a restore, the writer holds a `restored-` marker, which is never in `review`, so it refuses every request ([ADR 0087](../adr/0087-review-storage.md#restore)).
- If the index holds the pull request ID or the version ID with any other value, the writer MUST refuse the request, and if it holds both with the same values, the writer MUST answer with them and write nothing.
  The writer looks here before it looks at the branches, so a request whose reply was lost gets its answer even after a branch has moved or the manifest has reached the cap.
  The account ID and the subject are among the values, so only the same login can send a request again.
  An automatic version ([Spec 4, Data formats](04-formats.md), section 3.5.15) has no person among its values, so it never matches a request, even one with the same commits.
- A writer MUST refuse a later version of a pull request that the index doesn't hold, and MUST take the refs of a later version from the pull request record.
  A pull request that was opened without registration can't become eligible for independent review later.

If the index holds neither ID, or only the pull request of a later version, the writer checks the commits.

- Both branches MUST be at the commits that the request names, in the manifest that the compare-and-swap replaces.
- The merge base MUST be the one that `git merge-base <target> <source>` prints.
  Compare in the [Storage API](13-storage-api.md) runs the same command, so both name the same commit where a history has several merge bases.
  Branches without a common history have none, and the writer refuses them.
- The version MUST have at most 1,000 proposed commits, and these MUST have at most 2,000 introducer records together.
  The proposed commits are those that the source reaches and the target doesn't, whatever their dates are ([ADR 0086](../adr/0086-approval-attestations.md#who-introduced-a-commit)).
  The limits bound what an approval and a merge have to read later.

Git reads the local copy, under the same checks of its packs and indexes as for a push that raises `through_seq` ([Spec 4, Data formats](04-formats.md), section 3.5.6).
The local copy can be newer than the manifest that the writer replaces.
It then still has both commits, their history never changes, and the compare-and-swap fails.

The writer MUST fail the request if its local copy lacks a commit that Git listed as proposed.
A push can bring such a commit in its quarantine, but a registration has none, so the two answers of Git contradict each other.

#### 3.4.2. Attempts

Git can run for most of a minute, and other writers don't wait for it.
Both the repository and the caller's access can therefore change before the commit.

The writer MUST check in every attempt that the caller may still write to the repository, first before it reads the manifest and again after the checks of Section 3.4.1, and MUST end the request if the check fails or finds another account, subject or token than the request started with.
The caller can lose access between two attempts, and the second check is there because the first is old once the writer has read the index and Git has run.
It therefore also comes before the answer to a request whose registration exists.

After a lost compare-and-swap, the writer MUST repeat every check of Section 3.4.1 on the newer manifest before it commits there, or report conflict.
Another push can move a branch, or another request can register the same ID, between two attempts.
It MUST NOT retry more than 5 times, and MUST NOT start a retry once 10 seconds have passed since the request's first attempt began.

It MUST stop an attempt that isn't ready to commit 60 seconds after it began.
Git may have to walk the whole history of the target branch to tell which commits are proposed, and it holds up pushes to the repository on this pod meanwhile.
The commit then has its own 60 seconds (Section 4).
All attempts share the review nodes they read ([Spec 4, Data formats](04-formats.md), section 3.5.6).

#### 3.4.3. What an outcome proves

A conflict or a manifest too large (Section 3.3) proves that this request registered nothing.
It proves nothing about another request for the same registration that is still running, which can commit once compaction makes room ([ADR 0102](../adr/0102-registration-manifest-cap.md#refusal-and-unknown-outcome)).
The writer doesn't retry a registration that is too large.

After an unknown outcome, the caller keeps the registration pending and reads it by its IDs, or sends the same request again.
A registration that it finds was committed.
One that it doesn't find can still appear, because the compare-and-swap can land after the read.

A request to read a registration names the repository ID, the marker and both IDs, and passes the same checks of the first two.
The answer comes from the current index and holds the pull request and the version, or says that they aren't registered.
The version can be one that a person registered or an automatic one, and the answer says which.

#### 3.4.4. Reading branch movement

A forge that wants to register a version by itself needs to know whether a branch has moved since the last one ([ADR 0112](../adr/0112-automatic-pull-request-versions.md)).
Equal tips don't tell it, because a branch can move away and back.
The review index does, because every update and deletion of a ref replaces its record with one that holds the new `seq` ([Spec 4, Data formats](04-formats.md), section 3.5.1).

A reader answers for a list of registered versions, each named by its pull request ID and version ID.
For the source and the target branch of each, the answer holds whether the branch has moved and the `seq` of its ref record.
If the branch hasn't moved since review was enabled, that is the `seq` at which it was enabled.
[Spec 13, Storage API](13-storage-api.md), section 4.5.2, has the route that returns this answer.
No configuration lets a client use it yet.

- A reader MUST take every value of one answer from the index that one manifest names, and MUST make the checks of the repository ID, the marker and `through_seq` in Section 3.4.1 on that manifest.
  Values from two manifests could describe branches that never existed at the same time.
- It MUST refuse a request that lists no version.
  Each listed version comes with the repository ID and the marker to check, so an empty list would get an answer even after a restore or from an incomplete index.
- It MUST report a branch as moved if the `seq` of its ref record is greater than that of the version's record, and as not moved if it is smaller.
  For an automatic version ([Spec 4, Data formats](04-formats.md), section 3.5.15) this is the `seq` of the record and not `source_seq`, because its tips come from the manifest that the registration replaced.
- It MUST refuse the whole request if a version isn't registered, if a record is missing or invalid, or if a node that it needs can't be read.
  An unknown answer must not look like a branch that stayed where it was.
- It MUST also refuse the whole request if a ref record has the same `seq` as the version's record, or if a branch that hasn't moved isn't at the version's commit in the manifest.
  A registration moves no branch and commits only while both are at its commits, so such an index is damaged.
- It MUST also refuse the whole request if a ref record has a `seq` below 2, because `seq` 1 creates the repository and no branch has its last move there.
- If the source branch of an automatic version hasn't moved, it MUST also refuse the whole request unless the `seq` of the ref record is the `source_seq` of the version.
  An automatic version registers the last move of its source branch ([ADR 0112](../adr/0112-automatic-pull-request-versions.md#storage-routes)), so any other value means that one of the two records is wrong.
- An answer MUST NOT hold a ref name, a commit ID, an account ID, a subject or a forge client ID, because the forge that asks presents no person's credentials.

#### 3.4.5. Deciding on an automatic version

A forge that saw the source branch move asks for a version of its own ([ADR 0112](../adr/0112-automatic-pull-request-versions.md#storage-routes)).
It names the repository ID, the marker, the pull request ID, the new and the previous version ID, and `source_seq`, the `seq` of the last move that it observed.
It names no commit, because storage takes the tips from the manifest.
The forge can lose the reply, or lose its own record of the request, and another push can come first.
The review index decides all of these cases before Git runs.

| First match | Decision |
| --- | --- |
| The new version ID is an automatic version with the same client, previous version ID and `source_seq` | The registered tips and merge base, and no write |
| The new version ID is any other version, or the pull request or the previous version isn't registered | Refused |
| `source_seq` is greater than the `seq` of the source branch's ref record | Refused as ahead, which isn't final, because a newer manifest can hold the move |
| `source_seq` is less than that `seq`, isn't greater than the `seq` of the previous version's record, or is the one in the source move record | Refused as superseded, which is final, because `seq` only grows |
| The source or the target branch is gone | Refused |
| None of these | Both tips in the manifest, which Git compares next |

If the source branch hasn't moved since review was enabled, its ref record holds the `seq` at which it was enabled.
That is before every version, so such a request is superseded.

- It MUST take the client ID from the authenticated forge credential and never from the request.
  Another client could otherwise get the first answer to a request that it didn't make.
- A writer MUST take every value of one decision from one manifest and the index that it names, and MUST make the checks of the repository ID, the marker and `through_seq` in Section 3.4.1 on that manifest.
  A move from one manifest and a tip from another could belong to different commits.
- It MUST answer with the first row of the table that applies.
  A request whose reply was lost therefore gets its answer even after a branch moved or was deleted.
- It MUST fail the request without a decision if a record that it needs is missing or invalid, or if a node on the path to one can't be read.
  A pull request, version or source move record that no other record requires can be absent, and the table says what that means.
  An automatic version requires its previous version, so the index is also damaged if the previous version in the request itself follows the new version ID.
- It MUST also fail the request without a decision if Section 3.4.4 refuses the movement of the previous version, or of the registered one in the first row.
  Such an index is damaged, and an answer from it could be final.
- It MUST also fail the request without a decision if the source move record contradicts the ref record of either branch, or a version that the decision reads.
  The commit that registers an automatic version moves no branch, names the last move before it and replaces the source move record.
  For every such version, the source move record therefore holds its two sequence numbers, or a `source_seq` greater than the `seq` of its record.
  The commit that registers a person's version moves no branch either, and registers no automatic version, so neither number in the source move record can be the `seq` of that version's record.
  That `seq` can lie between the two numbers, because an automatic version can follow an older version than the person's.
  The first version has no older one, so `source_seq` in the source move record is greater than the `seq` of the first version's record.
  A decision that doesn't read that record still knows that `source_seq` is at least `5`, because the creation of the repository, a push of the branches, the commit that enabled review and the first version take four commits before it.
  This holds for the source move record and for every automatic version that the decision reads, even one whose ID the request can't use.
  A later automatic version replaces the source move record, so that record can be valid while an earlier version is not.
  Both branches exist when an automatic version is registered, so the `seq` of the source move record can't be greater than that of the ref record of a branch that is gone.
- A refusal MUST NOT name a ref, a commit ID, an account ID, a subject or a forge client ID, because the forge that asks presents no person's credentials.

The tips of the last row can still be ones that no version may have.
The writer therefore makes the same checks with Git and the index as for a person's version, but the forge named no merge base that it could compare.

- It MUST NOT run Git unless the last row applies.
  A repeated or refused request then never waits for the local copy or for a walk of the history.
- In the last row, it MUST take the merge base of the two tips from the command in Section 3.4.1, and MUST refuse the request if they have none.
- It MUST apply the limits of Section 3.4.1 to the proposed commits of those tips, with the introducer records in the index of the same manifest.
  The local copy can be newer than that manifest, for the reason in Section 3.4.1.
- It MUST fail the request without a decision if Git can't answer, or if it can't read a node for the count of the introducer records.
  Such a failure can be temporary, and a refusal would report a merge base or a limit that nobody checked.

The last row allows one commit attempt against the manifest used for the checks.
The writer MUST stop an automatic registration attempt that isn't ready to commit 60 seconds after it began.
The commit then has its own 60 seconds (Section 4).

- The writer MUST commit the `RegisterAutomaticVersion` entry, the automatic version and the source move together in a version `5` manifest, with the same marker and any existing ref policy.
  The writer signs the review hash of version `5` even on the first such commit.
  It changes no ref and checks the cap of Section 3.3 before uploading anything.

A lost compare-and-swap ends the attempt.
Another attempt needs the checks above on the new manifest, because either branch can have moved.
A size refusal proves only that this attempt committed nothing.
Compaction can make room, and another attempt can still commit.
After a size refusal or an unknown outcome, the forge retries the same request while it remains pending ([ADR 0112](../adr/0112-automatic-pull-request-versions.md#forge)).
It has no person's token for a registration lookup, and the first row returns an existing registration on a retry.
[Spec 13, Storage API](13-storage-api.md), section 4.5.3, specifies the route.
Only the index of a version `5` manifest can hold an automatic version or a source move record ([Spec 4, Data formats](04-formats.md), section 3.5.15), so with an older manifest the first row never applies and no move has a version.

### 3.5. Approvals and withdrawals

An approval that arrives late must not undo a withdrawal, and a client that lost a reply must not record its decision twice ([ADR 0086](../adr/0086-approval-attestations.md#withdrawal-replay-and-races)).
An `Approve` or a `Withdraw` entry holds the decision, and the same compare-and-swap puts the decision and its receipt in the review index ([Spec 4, Data formats](04-formats.md), sections 3.5.6, 3.5.9 and 3.5.11).
The receipt names the entry's key, so the writer picks that key before it builds the index.
Neither entry carries a pack or changes a ref, the default branch or the visibility.

A request names the repository ID, the marker, an operation ID, the pull request ID and the version ID.
An approval also names both refs, both tips, the merge base and the latest withdrawal, or that there is none.
A withdrawal also names the reviewer whose approval it withdraws.

- A writer MUST take the account ID, the subject and the token ID of an approval or a withdrawal from the authenticated caller, and MUST compute the request digest itself ([Spec 13, Storage API](13-storage-api.md), section 17).
  A value that the client chose could approve as someone else, or give another request the receipt of this one.
- A writer MUST refuse an approval or a withdrawal unless the marker that the request names, the one it holds and the one in `review` are the same and `through_seq` equals `seq`, and it MUST check this before it looks for a receipt.
  After a restore, a receipt can be missing, and its absence would prove nothing.
- If the index holds an operation record for the caller's account ID and the operation ID, the writer MUST write nothing, MUST answer with that record if its kind and digest are those of the request, and MUST refuse the request otherwise ([ADR 0100](../adr/0100-review-request-digest.md#retries)).
  The receipt comes before the rules for a new approval, so a retry gets its answer even if the version is stale or the approval withdrawn by then.
- A writer MUST check a new approval against the rules of [Spec 4, Data formats](04-formats.md), section 3.5.13, in the index of the manifest that the compare-and-swap replaces.
- A writer MUST NOT refuse a withdrawal because the index holds no approval, because the version is stale or because a limit is reached.
  The person who withdraws may not know whether the approval landed, and a limit would leave it counting.

- A writer MUST refuse a withdrawal unless the index holds the pull request and the version that it names.
  Otherwise a withdrawal could come before the registration, and the reviewer's first approval would be refused because it names no withdrawal.
  A missing record means refusal here as elsewhere, and a record that the reader refuses is not a registration ([ADR 0087](../adr/0087-review-storage.md#index)).

A refused request leaves no receipt.
All refusals come before the first upload, except that of an approval for the size of the manifest (Section 3.3).
The writer applies that one last, after it uploaded the nodes and the entry.
The commit makes one attempt, because the winner of a lost compare-and-swap can be a withdrawal, a push that moved a branch, or the same request from another send.

- After a lost compare-and-swap, the writer MUST repeat every check of this section on the newer manifest before it commits there, or report conflict.

A conflict or a manifest too large proves that this attempt recorded nothing.
It proves nothing about another request with the same operation ID, which can still commit, or about an approval under another ID ([ADR 0106](../adr/0106-approval-manifest-cap.md#refusal-and-retries)).
While another request with the ID is running or has an unknown outcome, the client therefore treats the outcome as unknown.
After an unknown outcome, the client can send the same request again.
It gets the receipt if the first one landed.
If it finds none, the request is new, and the first compare-and-swap can still land.
Both replace the same manifest version then, so only one of them commits.
After a withdrawal, a replay of a committed approval gets its receipt, and the approval stays withdrawn.
A delayed approval that never committed is refused, because it doesn't name the withdrawal.
No send of it ever gets a receipt, so the client may stop, and the outcome can stay unknown to it forever ([Spec 13, Storage API](13-storage-api.md), section 4.6).

#### 3.5.1. Who may decide

An approval lets a change through a rule that asks for a second person, so the writer has to know which person sent it.
A withdrawal can block a merge, so nobody may withdraw another person's approval without administering the repository ([ADR 0086](../adr/0086-approval-attestations.md#withdrawal-replay-and-races)).

- A writer MUST refuse an approval or a withdrawal that names another repository ID than its own, or whose caller has no human account.
- It MUST refuse an approval if the ID of the caller's token isn't a ULID, because the approval records the time in that ID as the issue time of the credential.
- It MUST refuse an approval unless the caller may write to the repository.
- It MUST refuse a withdrawal of the caller's own approval unless the caller may write to the repository, and of anyone else's unless the caller may administer it.

The rules apply to a retry too, so a person who lost access gets no receipt.

#### 3.5.2. Attempts

The proposed commits of an approval come from Git, which can run for most of a minute.
As for a registration (Section 3.4.2), the repository and the caller's access can change meanwhile.

The writer MUST check the caller's account and access in every attempt, first before it reads the manifest and again after Git has run, and MUST end the request if the check fails or finds another account, subject or token than the request started with.
The writer then reads the index for the rules of [Spec 4, Data formats](04-formats.md), section 3.5.13, and commits.
Access that is lost during these last steps doesn't stop the attempt.

Unless the index holds a receipt under the operation ID, both branches MUST be at the commits that an approval names, in the manifest that the compare-and-swap replaces.
This keeps Git from running on commits that the repository may lack.
It doesn't replace the comparison with the registration or the check for a stale version, because a branch can move away and back.
A receipt needs neither branch and no Git, so a retry gets its answer after the branches have moved or are gone.

After a lost compare-and-swap, the writer starts again with the newer manifest and lists the proposed commits again.
All attempts share the review nodes they read ([Spec 4, Data formats](04-formats.md), section 3.5.6).
It MUST NOT retry a decision more than 5 times, and MUST NOT start a retry once 10 seconds have passed since the request's first attempt began.
It MUST stop an attempt whose authorization, manifest read and Git commands aren't done 60 seconds after it began.
An authorization that arrives at the 60 seconds or later doesn't count, even if it allows the request.
The rest of the attempt has its own limits (Section 4).

[Spec 13, Storage API](13-storage-api.md), section 4.6, specifies the routes that take these requests.

### 3.6. Merge cancellations

A merge request can still be on its way when the forge gives up on it.
If the forge reopened the pull request then, that merge could commit later, so the forge first asks storage to cancel the merge ([ADR 0087](../adr/0087-review-storage.md#operations)).
A `CancelMerge` entry records this, and the same compare-and-swap puts a receipt with the outcome `REVIEW_OUTCOME_CANCELLED` in the review index ([Spec 4, Data formats](04-formats.md), sections 3.5.11 and 4.11).
The entry carries no pack and changes no ref, default branch or visibility, and the index gets no other record.

A request names the whole binding of the merge ([Spec 4, Data formats](04-formats.md), section 3.5.10), with the marker and the digest that the forge computed.
The forge credential alone authenticates it, so there is no caller, and the person in the binding is the forge's claim ([ADR 0101](../adr/0101-forge-cancellation-actor.md)).
[Spec 13, Storage API](13-storage-api.md), section 4.7, has the route.

- A writer MUST refuse a cancellation whose binding is invalid, or names another forge client than the authenticated one or another repository than its own.
  Otherwise one forge could cancel the merges of another.
- A writer MUST refuse a cancellation unless the marker in the binding, the one it holds and the one in `review` are the same, `through_seq` equals `seq`, and the digest in the binding is the one that the writer computes from the other values ([Spec 13, Storage API](13-storage-api.md), section 17), and it MUST check all of this before it looks for a receipt.
  A receipt with a wrong digest would turn the retry of the right request into a conflict.
- If the index holds an operation record for the forge client ID and the operation ID, the writer MUST write nothing, MUST answer with that record if its digest is that of the binding, and MUST refuse the cancellation otherwise.
  A merge has the same key, so the record can say that the merge committed first, and the forge learns the outcome from the answer.
- A writer MUST NOT refuse a cancellation because the index lacks the pull request or the version, because the version is stale or because the merge isn't a fast-forward.
  Storage refuses to commit such a merge, and the forge must still be able to cancel it.

The writer signs the `request_id` of the HTTP request in every attempt.
The size of the manifest is the last check (Section 3.3), and every refusal comes before the first upload.
As for an approval, the commit makes one attempt, because the winner of a lost compare-and-swap can be the merge itself.

- After a lost compare-and-swap, the writer MUST repeat every check of this section on the newer manifest before it commits there, or report conflict.

A conflict or a manifest too large proves only that this attempt recorded nothing.
The merge can still commit, and so can another send of the cancellation, so the forge keeps the merge pending and sends the same cancellation again ([ADR 0107](../adr/0107-merge-manifest-cap.md#refusal-and-retries)).
After an unknown outcome it does the same, and gets the receipt if one of them landed.
Only a receipt with the whole binding ends the merge for the forge.
The wait for room has no time limit (Section 3.3).
How the forge keeps a merge pending is not specified yet ([Spec 14, Forge API](14-forge-api.md), section 9).
Section 3.7.2 has the attempts of a cancellation, which are those of a merge.

### 3.7. Merges

A merge moves the target branch of a pull request to the commit of a registered version ([ADR 0076](../adr/0076-pull-request-versions.md)).
Its entry is a `Push` with `merge` set ([Spec 4, Data formats](04-formats.md), section 4.11).
One compare-and-swap moves the branch and puts a receipt with the outcome `REVIEW_OUTCOME_COMMITTED` in the review index, so neither exists without the other.
The commit adds no pack and no introducer record, because the source branch already reaches every commit.

A request names the binding with the marker and the digest that the forge computed, as for a cancellation.
A person sends it through the forge, so the writer knows both the caller and the forge client.
[Spec 13, Storage API](13-storage-api.md), section 4.7, has the route.

- A writer MUST refuse a merge whose binding is invalid, or names another forge client than the authenticated one, another repository than its own, or another account or subject than the caller's.
  The entry would otherwise say that someone else merged.
- A writer MUST refuse a merge unless the marker in the binding, the one it holds and the one in `review` are the same, `through_seq` equals `seq`, and the digest in the binding is the one that the writer computes from the other values, and it MUST check all of this before it looks for a receipt.
- If the index holds an operation record for the forge client ID and the operation ID, the writer MUST write nothing, MUST answer with that record if its digest is that of the binding, and MUST refuse the merge otherwise.
  A cancellation has the same key, so the record can say that the merge was cancelled.
  The answer doesn't depend on the branches, because the merge itself moved one of them.
- Without such a record, a writer MUST refuse a merge unless `merge_base` equals `target_oid` and `source_oid` differs from it.
  Storage computed the registered merge base with Git (Section 3.4.1), and the last rule of this list compares it with the binding, so the merge is then a fast-forward.
- Without such a record, a writer MUST refuse a merge unless the source branch is at `source_oid` and the target branch at `target_oid` in the manifest that the compare-and-swap replaces.
- Without such a record, a writer MUST refuse a merge unless the index holds the pull request and the version with the refs, tips and merge base of the binding, and neither branch has a ref record that is missing or later than the version.
  This also holds for a branch that requires no approvals.
  A branch that moved away and back is at the right commit, and only its ref record shows the movement.

The size of the manifest is the last check (Section 3.3), and every refusal comes before the first upload.
The commit makes one attempt, because the winner of a lost compare-and-swap can be a cancellation, a push to either branch or a withdrawal.

- After a lost compare-and-swap, the writer MUST repeat every check of this section on the newer manifest before it commits there, or report conflict.

A conflict, a manifest too large or an unknown outcome leaves the merge pending for the forge, as Section 3.6 says for a cancellation.

#### 3.7.1. Who may merge

A person has to be allowed to move the branch, and only the forge knows whether the pull request is open and reserved for this merge.
A merge therefore needs both of them, and neither credential stands in for the other ([ADR 0087](../adr/0087-review-storage.md#operations)).

- A writer MUST refuse a merge unless the caller has a human account and may write to the repository, and the forge credential is valid for the repository.
  A merge confirmed in the browser carries neither a token nor a forge credential, and [Spec 9, Authentication and authorization](09-auth.md), section 8.13, says what stands in for them.
- Without a receipt, a writer MUST refuse a merge unless push admission and the ref policy allow its ref update ([Spec 9, Authentication and authorization](09-auth.md), sections 9 and 9.2).

The first rule applies to a retry too, so a person who lost access gets no receipt.
The second one doesn't, because the merge has committed and a newer policy can't undo it.
It makes no difference whether the caller opened the pull request, pushed its commits or approved it.

#### 3.7.2. Attempts

As for an approval (Section 3.5.2), Git can run for most of a minute, and access can end meanwhile.
A merge checks the credentials of the person and of the forge, and a cancellation only that of the forge.

- The writer MUST check every credential of a merge or a cancellation in every attempt, first before it reads the manifest and again before it calls for the commit, and MUST end the request if a check fails or finds another account, subject, token or forge client than the request started with.
- After a lost compare-and-swap, the writer MUST repeat admission, the ref policy check and the count of approvals on the newer manifest before it commits a merge there, or report conflict.
  A push can keep its answer for a policy without signer pins at the same revision (Section 6.1).
  A withdrawal or a new check result can change the answer for a merge without changing the revision.
- It MUST NOT retry a merge or a cancellation more than 5 times, and MUST NOT start a retry once 10 seconds have passed since the request's first attempt began.
- It MUST stop an attempt whose preparation isn't done 60 seconds after it began.
  The preparation is everything before the writer calls for the commit.
  It covers the credential checks and the manifest read, and for a merge also the receipt lookup, admission, the ref policy check and the count of approvals.

The commit looks for the receipt again, and for a merge checks the version, before it uploads anything.
It has limits of its own for that and for the rest (Section 4), which start after the preparation.
An attempt that used most of its 60 seconds can therefore still commit after they are over.

The writer compares both branches with the binding before it runs Git, because the repository may lack the commits of a stale one.
A merge into a branch without a rule runs no Git at all, unless a person confirmed it in the browser, where Git has to print the patch.
All attempts share the review nodes they read ([Spec 4, Data formats](04-formats.md), section 3.5.6).
An account can be suspended without a change to the manifest, so a merge can still commit if that happens after the count.

### 3.8. Reading merge receipts

A forge that lost the reply to a merge or a cancellation asks for the receipt under its client ID and the operation ID, or lists all of its receipts in the repository.
The answer comes from the review index of one manifest that passed the checks of Section 2.1, and reading it commits nothing.
A cancelled merge has a receipt too, with the outcome `REVIEW_OUTCOME_CANCELLED`.

Every other review operation stops for good after a restore, but the forge still has merges whose outcome it doesn't know.
These reads therefore go on ([ADR 0087](../adr/0087-review-storage.md#restore)).
The index then holds the receipts up to the point where it stopped growing, each with the marker that its merge or cancellation committed under.

- A reader MUST refuse to answer unless the manifest has a `review` that follows the rules of [Spec 4, Data formats](04-formats.md), section 3.5.
  A repository without `review` has no index to ask, and an empty answer would hide that.
- A reader MUST NOT refuse to answer because `marker` differs from the marker it holds, or because `through_seq` is below `seq`.
  After a restore the marker differs.
  If the restored index was complete, the first subsequent commit opens the sequence gap.
  In either case the receipt can be the only evidence of the merge outcome.
- A reader MUST return only records whose key has the client ID of the authenticated forge client.
  A binding names a person, a pull request and its branches, and another forge has no right to them.
- A reader MUST NOT report a receipt as missing, or return a page, if a node it needs is missing, cannot be read or is refused, or if a record it would return is invalid.
  The forge would otherwise take a damaged index for one without the receipt.
- A reader MUST NOT return more than 100 receipts in one page, and MUST say whether more follow.
  The limit is the one for every list ([Spec 13, Storage API](13-storage-api.md), section 3.4).
- A forge MUST NOT take a missing receipt as proof that the merge didn't commit.
  The merge can still commit, and after a restore it can have committed in the part of the log that was lost.

A forge compares every value of the binding with the merge it recorded, and the marker with that merge's own and never with the current one.

A list has the byte order of the operation IDs, which need not be the order of the commits.
Each page comes from the manifest that is current when the forge asks for it.
A receipt that appears between two pages is therefore missing from the list if its operation ID sorts before the place where the next page starts.
A forge that waits for one operation asks for it by its ID.

The merge and cancellation routes return these receipts ([Spec 13, Storage API](13-storage-api.md), section 4.7).
Two more routes get and list them, and section 4.7.1 there has their answers, also for a repository without `review`.
They take only the forge credential, so the forge can use them without a signed-in person ([ADR 0108](../adr/0108-merge-receipt-credentials.md)).

### 3.9. Check reports

A CI system reports what it found for one commit, and a branch that requires the check moves only after a success ([ADR 0098](../adr/0098-required-status-checks.md)).
A `ReportCheck` entry records the report, and the same compare-and-swap makes it the current result of that commit, check name and reporter in the review index ([Spec 4, Data formats](04-formats.md), sections 3.5.12 and 4.12).
The entry carries no pack and changes no ref, default branch, visibility or ref policy.

Reports can arrive late.
If an old run's success could replace the result of a newer run, a merge would pass on a commit that the newer run is still checking.
Each report therefore names in `after` the `seq` of the result that it replaces, or `0` if there is none.
A run reads the current `seq`, reports pending with it, and then reports its result with the `seq` that its own pending got.
Once a newer run has reported pending, the older run's `after` is wrong for good.

A request names the repository ID, the marker, the commit, the name of the check, the state, an ID that the reporter chose, `after`, and optionally a description and a link.
The writer takes the reporter and the token ID from the credential.
[Spec 13, Storage API](13-storage-api.md), section 4.9, has the routes.

The writer checks a report in this order, on the manifest that the compare-and-swap replaces.

1. The writer MUST refuse a report whose caller isn't a service account, that names another repository ID than its own, or that has a value that breaks the rules of [Spec 4, Data formats](04-formats.md), section 3.5.12.
1. The writer MUST refuse a report unless the marker in the request, the one it holds and the one in `review` are the same and `through_seq` equals `seq`, and it MUST check this before it looks for a result.
   After a restore, a delayed success could otherwise match an old `seq`.
1. If the current result has the ID of the report, the writer MUST write nothing, MUST answer with that result if every value that the request chose is the same, and MUST refuse the report otherwise.
   The token isn't compared, so a reporter whose token was renewed after a lost reply still gets its answer, with the ID of the first token.
1. The writer MUST refuse a report whose `after` isn't the `seq` of the current result, or isn't `0` if there is none.
1. The writer MUST refuse a report for a commit that the repository doesn't have.
   An annotated tag, a tree or a blob is no commit.
   A commit that no ref reaches counts for as long as its pack exists.
1. The writer MUST refuse a report that would add a result to a commit that already has 100 or more results of checks and reporters that no rule of the `ref_policy` requires, unless a rule requires the check from this reporter.
   A policy change can leave a commit with more than 100 of them.
   Replacing a result adds none, so it is always allowed.
   The writer stops counting at the 100th, so a commit with many old results costs no more than one at the limit.
1. The writer applies the manifest size cap (Section 3.3).

Every refusal comes before the first upload.
A result that is damaged or can't be read is an error, because treating it as absent would let a late report in.

The writer keeps no receipt apart from the current result.
A report that was committed and then replaced by a newer one is refused when it is sent again, like any other late report.

A reporter that got no answer, an unknown outcome or a manifest too large sends the same report again, with the same ID and `after`.
If the first one never landed, the writer judges the second as a new report, which can commit or be refused for any reason above.
If other writes won every attempt, the reporter can resend the same report within the [contention limits](13-storage-api.md#491-reporting).
After any other conflict the reporter stops, because a newer run may have reported.
Sending an old result with a newer `after` would undo the order.

A pending refused for size or contention leaves an earlier success current, and the commit can still merge.
A CI system therefore starts its work only after its pending has committed, or fails visibly ([ADR 0119](../adr/0119-check-and-policy-manifest-cap.md#earlier-success)).

#### 3.9.1. Attempts of a report

Git looks for the commit, so an attempt can take as long as one of an approval (Section 3.5.2).

- The writer MUST check in every attempt that the caller may report checks for the repository ([Spec 9, Authentication and authorization](09-auth.md), section 8.3), first before it reads the manifest and again before it calls for the commit, and MUST end the request if a check fails or finds another subject or token than the request started with.
  This holds for a repeated report too, so a reporter that lost access gets no result.
- After a lost compare-and-swap, the writer MUST repeat every check of Section 3.9 on the newer manifest before it commits there, or report conflict.
  The winner can be a newer run, or a policy change that no longer requires the check.
- It MUST NOT retry a report more than 5 times, and MUST NOT start a retry once 10 seconds have passed since the request's first attempt began.
- It MUST stop an attempt whose access checks, manifest read, index lookup and Git command aren't done 60 seconds after it began.

The commit of each attempt has its own limits (Section 4), and looks at the current result again before it uploads anything.

#### 3.9.2. Reading check results

A reader gets the current results of one commit, each with its `seq`, from the review index of one manifest that passed the checks of Section 2.1.

- A reader MUST refuse to answer unless the marker it holds equals the one in `review` and `through_seq` equals `seq`.
  After a restore, the results could be older than what the reporters last sent.
- A reader MUST return the marker with every answer, also without results.
  A run needs it for its first report.
- A reader MUST NOT leave a result out because a node or record is missing, damaged or can't be read, and MUST fail instead.

A commit that the repository doesn't have has no results, and the answer doesn't say that the commit is missing.
The number of results has no fixed limit.
Required checks don't count toward the 100 of Section 3.9, and a policy change can require new ones while the results of the old ones stay.
A reader can therefore read them in parts, so that its memory doesn't grow with their number.

- A reader that reads the results in parts MUST take every part from the same manifest, and MUST NOT present the results as complete before it has read the last part.
  Parts of two manifests could show a set of results that never existed.

## 4. Time bounds

A commit separates pack uploads from metadata writes because their transfer sizes differ by orders of magnitude.
A Git push request body can be up to 2 GiB ([Spec 8, Git over HTTP](08-git-http.md)), so pack data and pack index uploads MUST NOT be bound by the short metadata deadlines.
Pack uploads run under the caller's request deadline instead.

A push that advances the review index has 60 seconds to prepare its first attempt, before any upload.
If the preparation takes longer, the writer uploads nothing, even if it finished.
Once any pack uploads finish, the preparation of the index for each retry, the review node uploads, the signed entry upload, the manifest compare-and-swap, and any read-back resolution share one combined deadline of 60 seconds, or the caller's deadline if earlier.
A push that retries on a newer manifest (Section 6.1) runs every attempt under that same deadline, so a retry never extends it.
A registration has no pack to upload first, so it prepares its index under that deadline too.
Each attempt of a registration, an approval, a withdrawal, a merge, a merge cancellation or a check report has its own 60 seconds for this, which start once its checks are done (Sections 3.4.2, 3.4.5, 3.5 to 3.7 and 3.9.1).
It uploads a new entry, so the entry is still never older than the commit bound at its read-back.
An attempt of an approval, a withdrawal, a merge, a merge cancellation or a check report has two separate limits before that.
Its preparation has 60 seconds, and then the lookup of the receipt and the check of the index, which are the first steps of its commit, have another 60 seconds.
A check report has no receipt, so its commit starts with the lookup of the current result and the count of the optional ones instead.
Each individual object-store request inside that phase, and each review node GET of the first preparation, MUST carry its own 10-second timeout, which for a GET covers the body too.
These requests are each review node GET and PUT, the signed entry PUT, each manifest PUT, and each manifest GET during read-back.
A 10-second per-request timeout stops one stalled network request from consuming the whole 60-second budget and leaves time for read-back to determine whether a compare-and-swap landed.
The 60-second commit bound also sets the minimum age compaction must respect before folding an entry out of `Manifest.entries`, as specified in Section 8.2.

A pack upload has no deadline of its own, and a pod can stall anywhere, so the whole commit needs one more bound.
A writer MUST NOT send a manifest compare-and-swap, first or resent, once one day has passed on its monotonic clock or on its wall clock since its first upload for the commit, pack, review node or entry.
It checks both clocks because each can miss the delay.
The monotonic clock on Linux stops while a virtual machine is suspended, and the wall clock can step back.
A wall clock that steps forward makes the writer fail a commit it could have sent, which is safe.
Garbage collection deletes an unreferenced object once it is older than the retention window ([Spec 3, Bucket layout](03-bucket-layout.md)).
Without this bound, a writer that woke up after that could commit a manifest that names an object GC already deleted.

| Phase or request | Time bound | Reason |
| --- | --- | --- |
| Pack data and pack index PUTs | Caller request deadline | Large packs can take longer than metadata timeouts |
| Preparation of the review index for the first attempt | 60 seconds, or caller's deadline if earlier | Stops a hung Git command or node read before any upload |
| Preparation of a registration, an approval, a withdrawal, a merge, a merge cancellation or a check report, for each attempt | 60 seconds, or caller's deadline if earlier | Stops a hung access check, Git command or node read before any upload |
| Receipt lookup and index check at the start of the commit of an approval, a withdrawal, a merge or a merge cancellation, or result lookup and count at the start of the commit of a check report, for each attempt | 60 seconds, or caller's deadline if earlier | Stops a hung node read before any upload |
| Preparation of the review index for each retry, review node PUTs, entry PUT, manifest CAS, and read-back combined, across every retry, except for a registration, an approval, a withdrawal, a merge, a merge cancellation or a check report | 60 seconds, or caller's deadline if earlier | Caps commit resolution and bounds the compaction safety window |
| The same for a registration, an approval, a withdrawal, a merge, a merge cancellation or a check report, with the preparation of its review index, for each attempt | 60 seconds, or caller's deadline if earlier | Caps commit resolution and bounds the compaction safety window |
| Each review node GET or PUT, entry PUT, manifest PUT, or manifest GET, with the body of a GET | 10 seconds | Leaves time inside the 60-second window after a hung request |
| First upload to each manifest CAS | 1 day | Keeps a stalled writer from naming an object GC may have deleted |

## 5. Resolving a failed CAS

When the manifest compare-and-swap returns precondition failed or unknown outcome ([Spec 2, The object store contract](02-object-store.md)), the writer cannot tell from that reply alone whether its commit landed.
An unknown outcome is ambiguous because a timeout, 5xx response, or dropped connection can happen after the store already applied the write.
A precondition failure is also ambiguous.
Even with SDK retries disabled, an earlier compare-and-swap whose reply was lost can land while a resend is in flight, causing the resend to fail with HTTP 412 against the writer's own manifest, and an intermediate proxy can replay a request on its own.

To resolve either result, the writer reads `repos/<id>/manifest` back with GET requests (each under its 10-second timeout), retrying every failed read until the commit deadline expires, including a missing manifest (for commits after creation) or one that fails to decode.
Only an unrecognized `schema_version` or a manifest that the check of Section 2.1 refuses stops read-back at once, in which case the writer MUST NOT retry and MUST immediately report unknown outcome.
A refused manifest doesn't pass on a second read, and a retry built on it would sign an entry on top of a forged state.
If the commit deadline expires before a decision is reached, the writer MUST report unknown outcome.

Once the writer reads and decodes the manifest, it applies the rules below in order and stops at the first matching rule:

1. `Manifest.entries` contains this writer's own entry key (`repos/<id>/wal/<seq>-<ulid>`).
   The commit landed.
   The writer returns the read-back manifest and its version as committed, even if later commits have already moved `Manifest.seq` past `snapshot.seq + 1`.
1. The read-back version equals the snapshot version.
   The compare-and-swap did not land.
   The writer sends the exact same manifest compare-and-swap again, at most 3 times.
   It SHOULD wait before each resend, because the store may be throttling writes to the manifest ([Spec 2, Appendix A.4](02-object-store.md#a4-write-rate-per-object)), and resends sent at once are then refused too.
   margit waits at most 500 ms, then 1 s, then 2 s, and picks each wait at random from the upper half of that range so that throttled writers spread out.
   After 3 resends without landing or seeing another version, the writer MUST stop and report unknown outcome.
   If a resend fails with an error before sending, the writer MUST report unknown outcome, because an earlier compare-and-swap may still land.
   For repository creation at `seq` 1, where the first manifest is written create-only, finding no manifest on read-back counts as unchanged and resends the create-only write under the same 3-resend limit.
1. `Manifest.seq` equals `snapshot.seq` (the manifest changed without advancing `seq`), or `Manifest.entries` lists a different entry key at `snapshot.seq + 1`.
   Another writer replaced the manifest first.
   The writer reports conflict.
1. Any other manifest state.
   The entry at `snapshot.seq + 1` may already have been folded by compaction (Section 8), so the writer cannot tell who won that sequence number.
   The writer MUST report unknown outcome.

```mermaid
flowchart TD
    get["GET manifest (retry errors until deadline)"]
    fail{"Deadline expired or unknown schema?"}
    own{"Own entry key in entries?"}
    ver{"Version equals snapshot version?"}
    lim{"Resends #lt; 3?"}
    resend["Resend same CAS"]
    other{"seq == snapshot.seq, or other key at seq + 1?"}
    ok["Committed"]
    conf["Conflict"]
    unk["Unknown outcome"]

    get --> fail
    fail -->|"Yes"| unk
    fail -->|"No"| own
    own -->|"Yes"| ok
    own -->|"No"| ver
    ver -->|"Yes"| lim
    lim -->|"Yes"| resend
    lim -->|"No"| unk
    resend -->|"Success"| ok
    resend -->|"Precondition failed or unknown"| get
    resend -->|"Error before sending"| unk
    ver -->|"No"| other
    other -->|"Yes"| conf
    other -->|"No"| unk
```

The entry key works as proof of commit because it is globally unique to this attempt and known only to this writer.
Each commit attempt generates a fresh ULID for `repos/<id>/wal/<seq>-<ulid>`, and no WAL entry key is ever reused.
No other writer could place that key in `Manifest.entries`, so finding it there proves this writer's compare-and-swap succeeded even if later commits already landed on top of it.

The `writer_token` field makes rule 3 safe.
Because every manifest write carries a fresh 16-byte random `writer_token`, an object-store version never repeats even when two manifests carry identical refs ([Spec 1, Overview and terminology](01-overview.md)).
Once `repos/<id>/manifest` has a version different from the snapshot version, no delayed copy of this writer's `If-Match` request can ever succeed later.

```mermaid
sequenceDiagram
    participant W as Writer
    participant S as Object store

    W->>S: PUT repos/<id>/manifest (If-Match: v1)
    Note over S: v1 matches, manifest replaced with v2
    S--xW: Reply lost (timeout or dropped connection)
    Note over W: Unknown outcome, start read-back
    W->>S: GET repos/<id>/manifest
    S-->>W: 200 OK (version v2, entries lists writer's key)
    Note over W: Own entry key found, commit succeeded
```

## 6. Outcomes reported to the caller

Every commit attempt ends in one of six outcomes.
Callers rely on the boundary between errors before the compare-and-swap and errors after it, because reporting an ambiguous result when no manifest write was ever attempted misleads users into thinking a rejected push might have landed ([Spec 8, Git over HTTP](08-git-http.md)).

A writer MUST report unknown outcome only after it has sent a manifest compare-and-swap.
Every error before the first compare-and-swap is sent, including validation failures, a missing snapshot version, a cancelled request, upload errors (even a timeout or lost reply on a pack or signed entry upload), or a first compare-and-swap rejected locally before sending, falls under failed before commit and means the change definitely did not happen.
Once a compare-and-swap has been sent, a resend that fails before sending reports unknown outcome, because the earlier compare-and-swap may still land.
A writer that loses a race may commit again on top of the newer manifest, under the rules of Section 6.1.
Otherwise the caller or Git client fetches and retries from a fresh snapshot.
On any outcome other than committed, the writer MUST NOT delete any object it uploaded.

| Outcome | Condition | Change happened? | Caller response |
| --- | --- | --- | --- |
| Committed | CAS returned success, or read-back found this writer's entry key in `Manifest.entries` | Definitely yes | Acknowledge the change and adopt the returned snapshot |
| Stale | Push precondition check failed before any upload (no updates, mismatched `old_oid`, or duplicate ref) | Definitely no | Reject the change without retrying |
| Conflict | Read-back showed a changed version with `seq` unchanged or a different entry at `snapshot.seq + 1`, and the writer didn't retry, or its retries ran out or were refused | Definitely no | Tell the client the repository changed and to fetch and push again |
| Manifest too large | The next manifest of a push, a registration, an approval, a merge, a merge cancellation, a ref policy change or a check report was above 2 MiB and larger than the manifest it replaces, before a compare-and-swap (Section 3.3) | Definitely no | Tell the client the push would grow the manifest past 2 MiB. For a ref policy or a check report (Section 3.9), tell the client to make room and send the same request again. For the others, see Sections 3.4.3, 3.4.5 and 3.5 to 3.7 |
| Failed before commit | Any error before the manifest CAS was sent (missing snapshot version, manifest validation, upload error, cancelled request before the CAS, a first CAS rejected locally, or a day passed before the first CAS) | Definitely no | Report failure and let the client retry |
| Unknown outcome | CAS was sent and read-back hit the commit deadline, an unknown `schema_version`, a refused manifest, 3 unchanged resends, a resend error before sending, a day passed before a resend, or an advanced manifest without `snapshot.seq + 1` | Maybe | For an automatic version, see Section 3.4.5. Otherwise tell the client the change may have succeeded and to fetch to check |

### 6.1. Retrying on the newer manifest

Most conflicts are between pushes that never touched the same ref.
Two bots on their own branches race at the compare-and-swap, one wins, and the other did nothing wrong.
So a push writer retries a conflict on the manifest it read back, when the push still means the same thing there.

Only a conflict qualifies.
It proves that this writer's compare-and-swap can never land, because the manifest's version has moved on and versions never repeat.
An unknown outcome is never retried, because the earlier compare-and-swap may still land, and two landed attempts would apply the push twice.

Before a retry, the writer checks the push again on the read-back manifest:

- Every pushed ref's old OID still matches it.
- The repository's visibility is unchanged.
  Admission saw the visibility, so a change would mean admission judged a different request.
  Its other inputs, the principal, the repository, and the ref updates, can't change.
- The ref policy has the same `revision`, or both manifests have no `ref_policy` ([Spec 4, Data formats](04-formats.md), section 3.6).
  Every policy write takes a new `revision`, so the same one means the same rules.
  For a push to a branch with signer pins, admission repeats the signature check within the remaining retry window ([Spec 9, Authentication and authorization](09-auth.md), section 9.1).
  A key can be removed or an account suspended without a policy change.
  A policy with equal rules under a new `revision` also stops the retry.
- For a signed push, the authenticated account is still active and owns the signing key ([Spec 9, Authentication and authorization](09-auth.md#93-push-certificates)).
  The signed bytes and the decision about the nonce stay the same.
- The ref names pass the checks of [Spec 8, Git over HTTP](08-git-http.md) against the newer refs, including directory/file conflicts.
- No ref that the push deleted while it was absent exists now.
  Spec 8 drops such a line before the commit, so the commit protocol never saw it.
- The next manifest passes manifest validation.
- If the retry has to advance the review index, the writer can find the commits that the push introduces on the read-back manifest, and prepare the new nodes ([Spec 4, Data formats](04-formats.md), section 3.5.6).
  The other write can have deleted the only branch that reached a commit, and an answer from an earlier attempt would then leave out an introducer.
  A local copy that lacks a pack of the read-back manifest can't give this answer, so the writer first downloads the packs that the other writes added ([Spec 8, Git over HTTP](08-git-http.md), section 4.3).
  Most of these conflicts are lost to a push through another pod, whose pack this pod has never seen.

If any check fails, the writer reports conflict and doesn't retry.
The object checks of Spec 8, branch types and connectivity, aren't repeated, because a newer manifest keeps every object that the older one had.

A retry builds the next manifest from the read-back manifest at its `seq + 1`, with the pack the writer already uploaded.
It signs a new entry with that sequence number and uploads it under a fresh `repos/<id>/wal/<seq>-<ulid>` key, because the old entry names the old sequence number.
The old entry stays unreferenced until garbage collection removes it.
The retry then runs Sections 3.2 to 5 against the read-back manifest's version.
The one-day bound of Section 4 still counts from the first upload, so it keeps covering the reused pack.

A writer MUST NOT retry more than 5 times, and MUST NOT start a retry once 10 seconds have passed since it began its first entry upload.
Other pushes to the repository on the pod wait behind this one for up to 30 seconds ([Spec 8, Git over HTTP](08-git-http.md)), and 10 seconds leaves them most of that.
The checks above and the download take time too, so the writer stops them when the 10 seconds or its deadline run out.
It looks at both again before it signs the new entry, and reports conflict if either has run out.
A push whose retries run out reports conflict.
Two pushes to the same ref still conflict, as they must.

## 7. Guarantees

Commits to one repository are linearizable.
Each successful commit takes effect atomically at the instant the object store applies its manifest compare-and-swap, in strict `seq` order.
A push that updates multiple refs produces one `SignedEntry` and one manifest compare-and-swap, so every ref update in that push becomes visible together or not at all, with or without `--atomic`.

An acknowledged commit is durable.
Its pack objects, its signed entry, and the updated manifest are all stored in the bucket before the writer returns committed, and every later read of `repos/<id>/manifest` observes a `seq` at or above that commit's sequence number.

An unacknowledged commit, whether it returned unknown outcome or its pod crashed mid-flight, either took effect as a whole or did not take effect at all.
Because readers follow only `repos/<id>/manifest`, no reader ever sees half-updated refs or a manifest pointing at objects that have not been uploaded yet.
A reader that fetches `repos/<id>/manifest` can find a writer's entry key in `Manifest.entries` only while that entry is still listed.
Matching refs in `Manifest.refs` does not prove which writer made a change.

A pod never serves or commits on top of a manifest whose `seq` is below one it had accepted or committed, while it ran, before it read that manifest.
Every state it accepts, when the entry at the manifest's `seq` carries `state_sha384`, is a state a signed entry produced (Section 2.1).
The check has limits.
A pod accepts an older manifest whose state matches the entry at its `seq` when that `seq` is at or above the pod's high-water `seq`, and a pod that hasn't read the repository since it started has none.
A losing writer's signed entry, left behind by a lost compare-and-swap race, can stand in for the winning entry at its `seq`.
A head entry written before `state_sha384` existed carries no hash, so a pod accepts any state on it at or above its high-water `seq`, unless the entry has a `review_sha384` or a `ref_policy_sha384`.
The `review_sha384` check finds removed review state only through the one entry at the manifest's `seq`.
A bucket writer who also replaces that entry with another signed entry for the same `seq` and state, but without `review_sha384`, passes the check.
A pod from before the check accepts a manifest without its `review`, and after it commits on top, the entry at the new `seq` has no `review_sha384` and every pod accepts the result.
The same three limits apply to `ref_policy` and `ref_policy_sha384`.
A manifest that stays frozen, or a bucket that shows each pod a different history, needs a copy of the state outside the bucket to detect.

One consequence cannot be eliminated over an asynchronous network that loses replies.
If a writer times out and returns unknown outcome while its compare-and-swap is still in flight, that request can still reach the object store and succeed later if the manifest is still at the snapshot version.
The manifest remains consistent and the history remains linearizable at the moment the store applies the write, even though the caller saw an unknown outcome.

| Crash or fault point | Objects left in the bucket | Visible to readers | Resulting commit state |
| --- | --- | --- | --- |
| After pack data or pack index upload | Unreferenced `.pack` (and `.idx`, if uploaded) under `repos/<id>/packs/` | No, manifest is unchanged | Definitely did not happen |
| During or after review node uploads, before signed entry upload | Unreferenced pack objects and nodes under `repos/<id>/packs/` and `repos/<id>/review/` | No, manifest is unchanged | Definitely did not happen |
| After signed entry upload, before CAS | Unreferenced pack objects, nodes and signed entry under `repos/<id>/packs/`, `repos/<id>/review/` and `repos/<id>/wal/` | No, manifest is unchanged | Definitely did not happen |
| CAS sent, reply lost or pod crashes in flight | Either manifest is unchanged, or manifest advanced atomically to `seq + 1` | Either none of the change or all of it | Unknown until `repos/<id>/manifest` is read |
| After CAS succeeds, before caller acknowledgment | Manifest at `seq + 1` references the new pack and signed entry | Yes, entire commit is visible | Durable, caller must fetch to observe it |

## 8. Compaction

Every push adds a pack to `Manifest.packs` and an entry to `Manifest.entries`, and every commit rewrites the manifest.
Left alone, both lists grow forever.
Compaction shrinks them without deleting anything.
It merges the small packs into one and moves the oldest entry descriptors into a checkpoint ([Spec 4, Data formats](04-formats.md)), then commits through the same compare-and-swap as a push.
One pod at a time compacts every repository (Section 8.4).

### 8.1. Procedure

A compaction reads the manifest and builds everything on that snapshot:

1. If the manifest lists 16 packs or more and the rollup below holds at least two packs, the compactor downloads only the rollup's packs and writes one pack that holds every object of those packs, whether a ref reaches it or not.
   It MUST check that the new index names every object ID that the rollup's indexes name, and stop before any upload if one is missing.
   It MUST check every downloaded index against the SHA-1 at its end before it reads object IDs from it, and MUST check the new pack and its index as a push does (Section 3.2).
   It uploads the pack data, then the index, under one fresh ULID, each with a create-only PUT.
1. It folds the entries at the head of `Manifest.entries` that are old enough (Section 8.2).
1. It uploads a `Checkpoint` with a create-only PUT.
   The checkpoint lists the folded entries, the packs the new pack replaces, and the manifest's `checkpoint` as `previous`.
1. It sends a compare-and-swap of a copy of the manifest at the same `seq`, with a new `writer_token`, the new pack in place of the ones it replaces, the remaining entries, and the new checkpoint in `checkpoint`.
   The copy of a version 3, 4 or 5 manifest keeps that version, and its `review` and `ref_policy` if it has them.

A compaction with nothing to fold and no rollup writes nothing.

If step 1 fails, the compaction still folds, with no replaced packs in the checkpoint, and then reports the failure.
A repack that fails every time therefore never lets the entries grow past the manifest size cap.
The holder can also ask for a compaction without step 1 (Section 8.4).

The rollup is the set of packs that `git repack --geometric=2` would merge, ranked by the data size the manifest records, within a limit of 4 GiB.
The compactor leaves out every pack over 2 GiB, then sorts the rest by size, smallest first, and ties by key.
From the largest down, it keeps packs while each is at most half the one above it.
The packs below that run are the rollup.
While twice the rollup's size exceeds the smallest pack of the run, that pack joins the rollup.
While the rollup holds more than 4 GiB, its largest pack leaves it.
The packs left over each hold at least twice the bytes of everything smaller, so there are about log2 of the repository size over the push size of them.

We repack this way because a full repack rewrites the whole repository, and every pod that serves it then downloads the whole repository again.
A pod downloads only the packs it lacks, so after a rollup it downloads the merged pack and nothing else.
The rollup takes in the largest pack once the packs below it reach half its size, so no full repack is ever scheduled ([ADR 0042](../adr/0042-geometric-repacking.md)).

The limit exists because S3 takes at most 5 GiB in one `PutObject`, and git reuses the stored objects of the input packs, so a merged pack is about the size of its inputs or smaller.
A pack over 2 GiB is never merged again.
Without that rule, packs between 2 and 4 GiB never form a progression, and the limit alone would merge one of them with each new small pack.
A repository therefore gains one live pack for every 2 to 4 GiB ([ADR 0066](../adr/0066-compaction-failures-and-gc-timing.md)).

The new pack keeps unreachable objects because the server serves any object in a live pack to a fetch, reachable or not ([Spec 8, Git over HTTP](08-git-http.md)).
Dropping them would also repeat the failures that [prior art](../prior-art.md#compaction-keeps-every-object) records, where a repack lost an object that a ref still needed.
Unreachable objects stay until a purge, which is not specified yet.

### 8.2. Fold age

Compaction MUST NOT fold any WAL entry younger than twice the 60-second commit bound (120 seconds).
A writer resolving an ambiguous compare-and-swap can spend up to 60 seconds retrying manifest reads.
Doubling that bound leaves margin so a freshly committed entry stays listed in `Manifest.entries` while its writer is reading the manifest back.
Without that margin, compaction could fold an entry while its writer is still in read-back, forcing the writer to report unknown outcome for a commit that actually succeeded.

The compactor learns an entry's age by watching for it.
It keeps, per repository, the `seq` of each manifest it read and the time it read it, on its own monotonic clock.
It folds only entries up to the highest `seq` it read at least 120 seconds earlier.
An entry listed in a manifest was committed before that read, so it is at least 120 seconds past its compare-and-swap.
No pod clock is compared with another, or with the store's.
A compactor with no readings old enough folds nothing.
A pod that has just started therefore folds nothing for its first two minutes.

### 8.3. Resolving the compare-and-swap

Compaction commits like a push.
The checkpoint upload, the compare-and-swap, its read-back and any merge share the 60-second deadline and the 10-second request timeouts of Section 4.
The checkpoint upload is inside the deadline because garbage collection counts a replaced pack's age from the checkpoint's `LastModified` ([Spec 3, Bucket layout](03-bucket-layout.md)).
A checkpoint uploaded long before the compare-and-swap would start that count while the pack is still in the manifest.
The one-day bound of Section 4 counts from the compaction's first upload.

After a `412` or a lost reply, the compactor reads the manifest back.
The compaction landed if the manifest's `checkpoint` is the new checkpoint, or if the chain from it reaches the new checkpoint before it reaches `previous`.
Otherwise a push or another compaction won first.
The compactor MAY rebuild its copy on the newer manifest and send the compare-and-swap again, at most 3 times, but only while all three of these hold:

- The newer manifest's `checkpoint` is still the new checkpoint's `previous`.
- Every pack the new pack replaces is still in `Manifest.packs`.
- The folded entries still lead `Manifest.entries`.

The first rule keeps the chain whole.
Without it, a compaction that only repacked could replace a checkpoint that another compaction had just written, and the entries folded into it would drop off the chain.
When a rule fails, the compaction stops, and its uploads stay for garbage collection.
A read-back that fails until the deadline, or that finds a `schema_version` it does not know, leaves the outcome unknown.
No caller depends on the outcome, because the next compaction starts from the manifest again.

A push that loses its compare-and-swap to a compaction retries on the compacted manifest (Section 6.1), because a compaction moves no ref.

### 8.4. Scheduling

Every pod runs the compaction loop, and a lease picks the one that works.
The lease is `maintenance/lease`, a `Lease` with the rules of [Spec 4, Data formats](04-formats.md).
The holder renews it while it works, so a long repack does not outlast it.
When a renewal finds the lease lost, the holder cancels its work, including a compaction in progress.

Every minute, the holder lists `names/` and reads each named repository's manifest with a plain `GET`.
It compacts a repository whose manifest lists 16 packs or more with a rollup of at least two (Section 8.1), or 256 entries or more that are old enough to fold (Section 8.2).
A repository whose packs already form the progression is left alone, whatever their number.
A push never starts a compaction itself.

The holder reads several manifests at once, as many as `serve -sweep-workers` allows (16 by default), because one at a time takes about a minute at 1,000 repositories ([ADR 0039](../adr/0039-concurrent-sweeps.md)).
It does not compact inside the sweep.
A repack of a large repository takes seconds to minutes, and every repository behind it would wait.
Instead, a due repository joins a first-in, first-out queue, unless it is already queued or compacting, and up to `serve -max-compactions` compactions (2 by default) take repositories from the queue.
A repository joins the queue again only after its compaction ends, so a busy repository cannot keep the others waiting.
The holder takes the fold bound when the compaction starts, from manifests it read at least the fold age earlier, so a compaction that waited in the queue folds nothing too young.
A holder that loses the lease cancels its compactions and stops, and a new holder starts with an empty queue.

A compaction that fails backs off its repository, so one that always fails does not download its rollup and leave an orphan pack every minute.
The first failure waits 5 minutes, and each further failure in a row doubles the wait, up to 1 hour.

| Failure | What backs off |
| --- | --- |
| The repack (Section 8.1, step 1) | The repack. The repository is due only by its entries, and its compactions skip step 1 |
| The checkpoint upload, the compare-and-swap or anything else | The whole compaction. The repository is not queued |

A compaction whose repack and fold both fail backs off both.
A lost race (Section 8.3) and a canceled compaction are not failures, although a repack that failed before a lost race still backs off the repack.
A compaction that succeeds clears the repack backoff, and one that lands its fold, or finds nothing to do, clears the backoff of the whole compaction.
An error before the repack, or a failed repack with nothing to fold, clears neither, so the waits keep doubling.
The holder keeps the backoffs in memory, so a new holder starts with none and spends at most one failed try per repository.

Correctness does not depend on the lease.
A paused holder can still send one more compare-and-swap after another pod has taken over, and the rules of Section 8.3 make that safe.
Two compactions of one repository at once waste work and lose nothing.

The lease holder also runs garbage collection once an hour ([Spec 3, Bucket layout](03-bucket-layout.md)).
It runs one garbage collection at a time beside the sweeps, so a slow run delays no compaction.
A holder that stops waits for garbage collection to end, as for its compactions, before it frees the lease.

## 9. What this protocol learned from prior systems

Three rules in this protocol come directly from bugs documented in earlier object-store Git servers, specifically `tobi/walgit` ([ADR 0010](../adr/0010-wal-write-path.md)).

### 9.1. A 412 does not mean you lost

Object-store SDKs retry conditional PUTs by default.
When a manifest compare-and-swap succeeded on the store but its reply was lost, the retry received HTTP 412 from the writer's own committed manifest.
Because `tobi/walgit` treated every 412 as a lost race and deleted its uploaded log segment inline, it deleted the segment that the newly committed manifest pointed at and corrupted the repository for every later reader.
We prevent that failure by disabling SDK retries on every PUT, resolving both precondition failed and unknown outcome through manifest read-back, and never deleting uploaded objects when a commit fails.

### 9.2. Never reuse an object key

When log entries live at one key per sequence slot, such as `log/<seq>.pb`, deleting a committed segment frees that slot for a stale writer to overwrite with an uncommitted entry.
In `tobi/walgit`, a later replay applied that stale entry and a checkpoint made it permanent.
Pure content-addressed keys do not eliminate key reuse either, because retrying the same pack would reuse an orphan's key that garbage collection could delete after the retry committed.
Every pack and WAL entry in margit gets a fresh ULID and a create-only write, so no pack or WAL entry key is ever overwritten or reused.

### 9.3. Compaction must not outrun read-back

In `tobi/walgit`, compaction folded log entries before consumers read them, and a check-then-use race took bounds from one manifest while reading log entries through a newer one.
In margit, every operation reads through one manifest snapshot, compaction leaves entries younger than twice the commit bound in `Manifest.entries` so read-back finds them, and compaction deletes nothing.

## References

This specification depends on BCP 14 for requirement keywords, builds on the companion specifications in this series, and draws its design history from the ADRs below.

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- [Spec 1, Overview and terminology](01-overview.md).
- [Spec 2, The object store contract](02-object-store.md).
- [Spec 3, Bucket layout](03-bucket-layout.md).
- [Spec 4, Data formats](04-formats.md).
- [Spec 6, Names and repository creation](06-names.md).
- [Spec 7, Signatures](07-signatures.md).
- [Spec 8, Git over HTTP](08-git-http.md).
- [ADR 0008](../adr/0008-protobuf-formats.md).
- [ADR 0010](../adr/0010-wal-write-path.md).
- [ADR 0076](../adr/0076-pull-request-versions.md).
- [ADR 0086](../adr/0086-approval-attestations.md).
- [ADR 0087](../adr/0087-review-storage.md).
- [ADR 0093](../adr/0093-ref-policy.md).
- [ADR 0100](../adr/0100-review-request-digest.md).
- [ADR 0101](../adr/0101-forge-cancellation-actor.md).
- [ADR 0102](../adr/0102-registration-manifest-cap.md).
- [ADR 0106](../adr/0106-approval-manifest-cap.md).
- [ADR 0107](../adr/0107-merge-manifest-cap.md).
- [ADR 0108](../adr/0108-merge-receipt-credentials.md).
- [ADR 0119](../adr/0119-check-and-policy-manifest-cap.md).
