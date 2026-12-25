# 0094. Retention of review nodes

- Status: accepted
- Date: 2026-12-25
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)
- Supersedes:
    - "Index" in [0087](0087-review-storage.md#index): the rules that GC deletes nodes that the current tree doesn't name once they are older than 7 days, and no nodes of a repository whose whole tree it can't read
    - "GC" in [0029](0029-compaction-and-gc.md#gc): the deletion of every key of an unnamed repository, only for `review/` and `review-observations/`

## Context

[ADR 0087](0087-review-storage.md#index) counts a review node's 7 days from its upload.
A [backup](../recovery.md#backup) copies the manifests first and then has 6 days to copy the objects.
If a push replaces an 8-day-old root after the manifest is copied, GC can delete that root before the backup reaches it.
The [GC lessons](../prior-art.md#garbage-needs-a-grace-period-from-its-last-possible-use) require the 7 days to start when the last manifest that names the node is replaced, and nothing in the bucket records that time.

## Decision

Once a day, GC records the current review tree, and except for the nodes of an abandoned `review enable`, it deletes only nodes that a record at least 7 days old shows as unreferenced.
Each GC run fixes its cutoff, 7 days before its start, before it reads any manifest.

### Observations

An observation is a new message, `margit.v1.ReviewObservation`, at the new key `repos/<id>/review-observations/<ulid>`.
It holds a schema version, the repository ID, a copy of `Manifest.review` and the ULID from its key, whose time the pod takes just before it reads the manifest.
GC stores it with `CreateOnly()` in a `SignedToken`, as [browser sessions](0075-browser-sessions.md) are, with the existing token keys and the new MAC prefix `margit.v1.ReviewObservation` and a zero byte.

- An observation is valid if its MAC matches a configured token key, its schema version is known, its repository ID and ULID equal those in its key, and its marker equals the pod's [marker](0087-review-storage.md#marker).
  GC ignores every other observation, also when it decides whether to write a new one.
- GC writes one if no valid observation is younger than 1 day and the manifest is usable, which means that its checksum is valid, its signed head entry matches its `review` ([ADR 0089](0089-review-index.md#signed-root)), its marker equals the pod's, and its `through_seq` equals its `seq`.

### Deletion

A pass uses the newest valid observation whose `LastModified` is before the cutoff.
Without one, or without an issue key, GC deletes no nodes except those of an abandoned enable.
A candidate is a node whose `LastModified` is more than 7 days before the time in the observation's ULID.

GC first lists `review/` and splits the candidates at every millionth key into key ranges, which stay fixed for the pass, so deletions don't move a batch.
The pass starts at a random batch, wraps around, and does this for each one:

1. Read the current manifest, and check that it is usable and that its `through_seq` is at least the observation's.
1. List `review/` and collect the batch's candidates.
1. Read the current and the observed tree whole, with up to 32 reads at a time, and drop every node they name.
1. List `review/` again, and delete the remaining nodes that are still candidates.

If a check, listing or read fails, GC deletes nothing in that batch and ends the pass, but deletes from earlier batches stand.
This replaces ADR 0087's rule that an unreadable tree stops every node deletion in the repository.
After a pass without errors, GC deletes the observation and all older ones, valid or not.

If `review enable` uploads nodes and fails to commit, GC needs no observation.
It deletes nodes older than the cutoff if the manifest's checksum is valid, neither it nor its signed head entry has review state, and the pod's marker isn't a `restored-` marker.

A commit names only nodes of the tree it replaces and nodes it uploaded at most `wal.MaxCommitDelay`, 1 day, before its CAS, so a candidate outside the observed tree can't become live again.
Clock errors and delayed requests must stay below the margins of 6 days for late commits and 1 day for a 6-day backup.

### Repairs and backups

- Never restore a review node while pods run, because `DELETE` is unconditional and the second listing doesn't protect a node restored after it.
  Stop every pod and other writer, which stops all Git access, get the [confirmation](0087-review-storage.md#restore) that no earlier request can still land, restore the node and start the pods.
- Backups and restores leave out `review-observations/`.
- GC of an unnamed repository leaves `review/` and `review-observations/` alone until a later ADR.
  [ADR 0029](0029-compaction-and-gc.md#gc) still applies to its other keys.

## Alternatives

- **Copy the manifest without a MAC.** An older manifest at a newer key passes its own checks, and GC would delete nodes that a backup needs.
- **Record when GC first saw each node unreferenced.** The records grow with garbage and need rules to merge them.
- **Keep the time in memory, or list replaced nodes in WAL entries.** Each restart would start the 7 days again, or make GC read 7 days of entries.
- **Store the position of a pass.** This guarantees progress across restarts but adds mutable state to the bucket.
- **Keep every node.** At 1 push per second and 5 nodes of 16 KiB per push, that adds 2.35 TiB a year (calculated).

## Consequences

- When GC keeps up, a node older than 7 days goes about 8 days after its replacement and a younger one about 15 days after its upload, so the bucket holds up to 100 GiB of garbage instead of 46 GiB.
  This and the figures below are calculated for that push rate and unmeasured.
- With 1.1 million live nodes and a day's 432,000 dead ones, a pass has two batches and reads up to 4.4 million nodes.
  At 20 ms per read that is ideally 46 minutes with 32 at a time, and deleting the dead nodes one by one adds 2.4 hours.
  A backlog that brings the candidates, live and dead, above 2 million adds batches, and each reads both trees again.
- GC of other repositories waits for the pass, its reads compete with pushes for the store's request quota, and a batch holds up to 26 MB of raw node IDs, before Go's overhead.
- A restart loses the unfinished batch and starts a new pass at a random batch, which doesn't guarantee that every batch is reached.
  If pods restart too often or the store is too slow, garbage grows without a bound, so GC logs finished batches and deleted nodes.
- Removing a token key early delays deletion until newer observations are 7 days old.
- The shared `objects/` of a backup keeps every node, and a restore brings them back under a `restored-` marker, which stops GC from deleting them.
- The bucket gains one key and one message, which isn't breaking because GC must follow this ADR before any release can enable review.
- Update the architecture, Specs 3, 4 and 5, the formal model, `cryptography.md`, `deployment.md` and `recovery.md` with the implementation.
- Test with a fake clock:
    - Copy a manifest, replace its 8-day-old root, run GC hourly for 6 days, and restore the backup whole, both with synchronized clocks and with a skew just below 1 day in each direction.
    - Give observations a wrong MAC, schema version, repository, key or marker, or remove their token key, and expect no deletes from them and no delay of new ones.
      Without an issue key, expect no new observations and no deletes except those of an abandoned enable.
    - With synchronized clocks, check both sides of each age limit.
      Then test a late write, a fast pod clock, and an enable that commits during a GC run.
    - Damage each tree, the manifest and the head entry, and fail each listing, in the first and second batch, and expect no deletes in that batch, earlier deletes to stand and the observation to remain.
    - Restore a node with the supported procedure and expect it to stay, then hold a `DELETE` in the fault proxy across a restore without the drain and expect the node to be lost.
    - Abandon an enable, and with synchronized clocks expect its nodes to go after 7 days, but not under a `restored-` marker, with a signed `review` or in an unnamed repository.
    - With a low batch limit and fixed seeds, delete and restart between batches during pushes, and expect no candidate skipped in a full pass.
    - With synchronized clocks, race pushes, observations and two GC runs, and check that every node named in the last 7 days exists.
- Before a release can enable review, add a `just perf` run with 1.1 million live nodes, a day's dead nodes, 20 ms of store latency, 1 push per second and a pod restart during the pass, and record the pass time, garbage left, memory and push p95.
