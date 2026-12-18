# 0066. Compaction failures, rollup size and GC timing

- Status: accepted
- Date: 2026-12-18
- Feature: none, storage audit findings [#581](https://github.com/KimNorgaard/margit/issues/581), [#582](https://github.com/KimNorgaard/margit/issues/582), [#584](https://github.com/KimNorgaard/margit/issues/584) and [#585](https://github.com/KimNorgaard/margit/issues/585)
- Supersedes: the first row of the table in "GC" and the compaction of every due repository each minute in "Maintenance" in [0029](0029-compaction-and-gc.md), GC after a sweep in "Maintenance" in [0039](0039-concurrent-sweeps.md), and step 4 of "Rule" and the repack step in "Compaction" in [0042](0042-geometric-repacking.md)

## Context

The maintenance holder compacts every due repository each minute and runs GC after a sweep ([ADR 0029](0029-compaction-and-gc.md), [ADR 0039](0039-concurrent-sweeps.md), [compaction, retention and GC](../architecture.md#compaction-retention-and-gc)).
A compaction that always fails, such as one that meets a damaged pack, runs every minute, downloads its rollup each time and may leave an orphan pack each time.
It also returns before it folds, so the manifest grows until pushes fail with `ErrManifestTooLarge` (#581).
Nothing limits a rollup's size, and S3 takes at most 5 GiB in one `PutObject`, so a large repository can stop compacting for good (#582).
While GC runs, no sweep runs, and a slow GC can stop compaction for every repository (#584).
GC judges a replaced pack only by the age of the checkpoint that replaced it, so it deletes a pack that an operator has just restored (#585).

## Decision

### Fold after a failed repack

`Compact` folds even when the repack fails.
It writes the checkpoint with the folded entries and no replaced packs, does the CAS, and then returns the repack error.
When the fold fails too, `Compact` returns both errors with `errors.Join`.
When there is nothing to fold, it returns the repack error at once, as today.

### Back off per repository

The maintainer keeps a backoff for each repository whose compaction failed.

| Failure | What backs off |
|---|---|
| The repack fails | The repack. Later compactions fold without repacking until the backoff ends |
| The checkpoint upload or the CAS fails | The whole compaction |
| Any other error, such as a failed manifest read | The whole compaction |

- The first failure waits 5 minutes, and each further failure in a row doubles the wait, up to 1 hour.
- A repository in backoff for its repack is due only by the fold rule (`FoldAt`, 256 entries).
  `Compact` gains a parameter that skips the repack.
  A repository in backoff for the whole compaction isn't queued.
- When `Compact` returns both a repack error and a fold error, both rows apply.
- `ErrConflict` and a canceled context aren't failures, so they don't back off.
  A repack error joined with `ErrConflict` still backs off the repack.
- A successful repack clears the repack backoff.
  A compaction that writes its checkpoint and lands its CAS clears the backoff of the whole compaction.
- The backoff lives in memory.
  A pod that takes the lease starts with none, which costs at most one failed try per repository.

### Limit the rollup

`compact.Rollup` gets two new steps, 1 and 5, around the current steps.

1. Leave out every pack larger than half of `MaxRollup` (new constant, 4 GiB).
   Such a pack is never merged again.
1. Sort the rest, as today.
1. Find the progression, as today.
1. Build the rollup, as today.
1. While the rollup's data size is over `MaxRollup`, remove its largest pack.
1. Return the rollup if it holds 2 packs or more, otherwise nothing.

- git reuses the stored objects of the input packs, so a merged pack is about the size of its inputs or smaller, which leaves room below the 5 GiB of S3.
- Step 1 keeps a large repository from rewriting a large pack on every push.
  Without it, packs between 2 and 4 GiB never form a progression, and step 5 would merge one of them with each new small pack.
- A merged pack over 2 GiB is left out from then on, so a repository gains about one pack for every 2 to 4 GiB.

### GC on its own goroutine

- `hold` starts GC on its own goroutine once an hour, under the lease's work context.
  At most one GC runs at a time, and the next start waits until the last run ends.
- The sweep runs every minute whether GC runs or not.
- `hold` waits for GC, as for the compactions, before it returns, so the lease is written free only after GC stops.

### A replaced pack needs its own age too

The first row of the GC table in ADR 0029 becomes this row.

| Key | Deleted when |
|---|---|
| `repos/<id>/packs/<ulid>.pack`, `.idx`, not live, named in a chain checkpoint's `replaced` | That checkpoint and the object are both older than the window |

A pack is always uploaded before the checkpoint that replaces it, so this changes nothing for a pack that was never restored.

## Alternatives

- **Back off without folding after a failed repack.**
  At one push per second, an hour in backoff adds 3,600 entries to the manifest.
- **Skip the repack for good after a failed one.**
  A full cache volume or a short outage would then stop compaction until the pod restarts.
- **Keep the backoff in the bucket.**
  It saves one try per repository after a lease handover, and costs a write for every failure.
- **Multipart uploads to S3.**
  The store contract would need `CreateOnly` for a multipart upload, and how the S3 servers in the backend matrix handle it is unverified.
  Geometric repacking merges the largest pack whenever the packs below it reach half its size, so every repository over a few GiB would need it.
- **A size limit only for S3.**
  Compaction doesn't know the store.
  On GCS the limit costs a large repository one live pack for every 2 to 4 GiB, which a fetch reads as easily as one large pack.
- **Run GC in its own lease.**
  Correctness doesn't depend on the lease, and a second lease adds reads and a second holder for no gain.
- **Warn in `docs/recovery.md` and keep the GC rule.**
  The rule costs nothing to change, and an operator under stress may skip the warning.

## Consequences

- A repository whose packs can't be merged keeps folding, so its manifest stays below the limit.
- A compaction that always fails runs at most once an hour after the first few tries, and leaves at most one orphan pack an hour.
- No rollup is over 4 GiB, and no pack over 2 GiB is rewritten.
  A 40 GiB repository keeps 10 to 20 large packs plus its progression.
- A slow GC no longer delays compaction.
  Compactions and GC may run at once on the holder, which ADR 0029 already allows.
- A restored pack stays for at least the window after its restore.
- No format, bucket key or protocol changes, and the change isn't breaking.
- The implementation updates `docs/architecture.md` "Compaction, retention and GC", Spec 3 (the GC table), Spec 5 sections 8.1 and 8.4 with the `spec` skill, and `docs/recovery.md`.
- Tests:
    - A store that refuses the merged pack makes 10 sweeps download the rollup at most 3 times, and every entry is still folded.
    - A failing checkpoint upload leaves at most 3 orphan packs in 10 sweeps, with a fake clock.
    - A successful repack after failures clears the repack backoff, a fold alone doesn't, and `ErrConflict` sets none.
    - A table test of `Rollup` with packs that add up to more than `MaxRollup` and with packs over 2 GiB.
      The result fits, and a simulation of 1,000 pushes into packs of 2.5 and 3 GiB never rewrites a pack over 2 GiB.
    - With a GC that blocks, sweeps still run every minute, and `hold` returns only after GC stops.
    - GC keeps a replaced pack whose checkpoint is old and whose object is new.
