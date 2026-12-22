# 0072. Memory of garbage collection

- Status: proposed
- Date: 2026-12-22
- Feature: none, soak finding [#659](https://github.com/KimNorgaard/margit/issues/659)
- Supersedes: in "GC" in [0029](0029-compaction-and-gc.md), the walk of the whole chain before the listing, the cache of every checkpoint read, and the deletion of a WAL entry that is the only one at its `seq`

## Context

GC keeps every WAL entry forever and must not delete one that the manifest or a checkpoint on the chain names ([ADR 0029](0029-compaction-and-gc.md)).
To know them, it holds the object IDs of every entry and replaced pack in memory, both between runs and in a second set during each run.
The soak for #615 measured about 90 bytes per push between runs.
At 1 push per second that is about 2.6 GiB a year (extrapolated), above the 2 GiB pod memory target after about 9 months.
Few of these objects are up for deletion in any one run.

## Decision

GC collects the objects it might delete, then removes from that set what the chain names.
It no longer builds the set of all live objects.

### One run for a named repository

1. Read the manifest.
1. List `repos/<id>/` and keep only the candidates in the table and the times of the checkpoints.
1. Walk the checkpoint chain from the manifest read in step 1, one checkpoint at a time, and drop each candidate that a rule keeps.
   A checkpoint read that fails with a store error, or whose body breaks off, is tried again with backoff for up to 5 minutes.
1. List the candidates that are left again, and delete each one that is still older than the window.
   Packs take one listing of `packs/`, which holds little beyond the last 7 days.
   Entries and checkpoints are few, so GC lists each by its key.

If steps 1 to 3 fail, GC deletes nothing in this repository.
Step 4 keeps an object that an operator copied back during the walk, such as when undoing a restore ([recovery.md](../recovery.md#restore-a-manifest)).

| Key, older than the window | Candidate when |
|---|---|
| `packs/<ulid>.pack`, `.idx` | The manifest doesn't name it |
| `wal/<seq>-<ulid>` | The manifest doesn't name it, and another listed entry has the same `seq` or `seq` is above the manifest's |
| `checkpoints/<ulid>` | It isn't known to be on the chain |

- Every `seq` up to the manifest's has exactly one committed entry, so an entry that is alone at its `seq` is the committed one.
  If the committed entry is missing, the one left is an orphan, and GC now keeps it.
- For a candidate entry at or below the manifest's `seq`, GC must find the committed entry at that `seq` in the manifest or on the chain.
  If the chain ends without one, the candidates at that `seq` stay.
- LIST returns keys in order, so entries with the same `seq` are adjacent, and GC finds them by comparing neighbors.
- The chain that a manifest names is immutable, and GC never deletes from it.
  Walking it after the listing finds the same objects as walking it before.
  The manifest is still read before the listing.
- The rules for replaced packs in [ADR 0066](0066-compaction-failures-and-gc-timing.md) stay.
  A checkpoint missing from the listing still counts as young.

### What GC keeps between runs

For each named repository, GC keeps:

- The ID of the newest checkpoint of the last complete walk, and the IDs of all checkpoints on that chain in a sorted slice.
- The entries and replaced packs of the chain's checkpoints that are younger than the window.

A walk stops when all of these hold:

- It reached the newest checkpoint of the last complete walk.
- GC has in memory every checkpoint on the chain that is young or missing from the listing.
- It found the committed entry for every candidate entry at or below the manifest's `seq`.

A walk that goes past the checkpoints in memory reads the older ones from the bucket again.
A walk that never meets the newest checkpoint of the last one, such as after an operator restored an older manifest, goes to the end of the chain and replaces what GC kept.
GC drops what it kept for a repository that no claim names, but only in a run that read every claim.

### Resulting memory

| Kept | Grows with | At 1 push per second (estimated) |
|---|---|---|
| Entries and replaced packs of young checkpoints | Pushes in the last 7 days | About 55 MB |
| Checkpoint IDs | Compactions, at most one per repository per minute | At most 14 MB a year |
| Candidates | Garbage, and packs replaced in the last 7 days | Less than the first row |

After a [bucket restore](../recovery.md#restore-a-bucket), every checkpoint is young for 7 days, so GC holds the entries of the whole history for that time, as it does today.

## Alternatives

- **Start each run from the last verified checkpoint and ignore everything below it.**
  An orphan below that checkpoint whose delete failed would stay until the pod loses the lease.
- **Keep nothing between runs.**
  Every hourly run would read the whole chain, up to 525,600 checkpoints for each year of history.
- **Read the young checkpoints from the bucket on every run.**
  It saves the 55 MB and costs up to 10,080 GETs an hour for each busy repository.
- **Store GC's state in the bucket.**
  It adds a format that can disagree with the chain.
- **Delete old history.**
  ADR 0029 keeps it as the audit trail.

## Consequences

- Memory still grows with history, at most 14 MB a year for each repository that compacts every minute, in place of 2.6 GiB.
- The first run after a pod takes the lease still reads the whole chain, as today.
  It holds one checkpoint at a time, plus what the table above lists.
- A run with pack candidates lists `packs/` twice, at 1 push per second about 1,200 more LIST requests (estimated).
- A walk that fails starts from the newest checkpoint again in the next run, where today it goes on from the checkpoints in memory.
- An operator who restores an old checkpoint, or an orphan entry whose delete failed, makes one run read the chain down to that point again.
  A delete that keeps failing repeats this every hour.
- An old checkpoint that is missing from the bucket makes every run read the chain down to it, and stops deletes in the repository until an operator restores it.
  Today a pod that has it in memory goes on.
- The [formal model](../../model/README.md) needs no change.
  It takes the chain and the manifest in one step, which is the same because the chain is immutable, and GC deletes no object there that the model's GC keeps.
  The model has no operator restores.
- An orphan entry that is alone at its `seq` stays in the bucket.
  That happens only when the committed entry is lost, which `margit admin verify` reports.
- No format, bucket key or protocol changes, and the change isn't breaking.
- The implementation updates Spec 3, section 7 (the table, the rule that orders the chain walk and the listing, and the rule that judges each key on its own), `docs/traceability/03-bucket-layout.md`, `docs/prior-art.md`, `docs/performance.md` and `docs/architecture.md`.
- Tests:
    - `TestMemoryPerPush` checks that memory kept after a run doesn't grow with pushes older than the window.
    - The live heap during a run over old history doesn't grow with its number of entries.
    - Two old entries at one `seq` leave the committed one, whether the manifest, a young checkpoint or an old one names it.
    - A lone entry at or below the manifest's `seq` stays, and an old one above it goes.
    - An orphan whose delete failed is deleted by a later run, after its checkpoint left memory.
    - An idle repository whose newest checkpoint has no entries keeps the committed entry of an old duplicated `seq`.
    - An object overwritten during the walk stays.
    - A checkpoint read that fails, or whose body breaks off, is tried again, and the walk completes.
    - A claim that fails to read drops nothing that GC kept.
    - A manifest restored to an older checkpoint makes GC walk the whole chain and keep every object that manifest reaches.
    - A checkpoint that fails to read during the walk stops every delete in the repository.
    - `TestRun` gets a committed entry beside its orphan entry, and `TestReadBeforeList` checks the order manifest, listing, chain.
