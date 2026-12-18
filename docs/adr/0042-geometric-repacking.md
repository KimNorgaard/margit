# 0042. Geometric repacking

- Status: accepted, step 4 of "Rule" and the repack step in "Compaction" superseded by [0066](0066-compaction-failures-and-gc-timing.md)
- Date: 2026-12-14
- Feature: Compaction, retention and GC (phase 1), upkeep in [#291](https://github.com/KimNorgaard/margit/issues/291)
- Supersedes: the repack step and the 16-pack trigger in "Compaction" and "Maintenance" in [0029](0029-compaction-and-gc.md), and the "Geometric repacking" alternative there

## Context

Compaction repacks every live pack into one when a repository lists 16 packs or more ([ADR 0029](0029-compaction-and-gc.md)).
At one push per second a repository gains about 55 packs per sweep, so a busy repository is fully repacked every minute ([performance.md](../performance.md#compaction-under-load)).
Each pod then downloads the whole repository again under the cache's exclusive lock, which made a push at 1 GiB take 21 seconds with no bandwidth limit.
The maintenance pod also downloads the whole repository for every repack.
The cache's reconcile downloads only the packs it lacks ([ADR 0016](0016-local-cache.md)), so a repack that keeps the large packs costs each pod only the new pack.

## Decision

Compaction merges only the small packs, chosen as `git repack --geometric=2` chooses them, and downloads only those.

### Rule

`compact.Rollup(packs []*margitv1.Pack) []*margitv1.Pack` (new) returns the packs to merge.
It uses each pack's data size from the manifest, so it needs no download.

1. Sort the packs by data size, smallest first, ties by key.
1. From the largest pack down, take packs while each is at most half the one above it.
   These packs form the progression.
1. The packs below the progression are the rollup.
   While twice the rollup's size exceeds the smallest pack of the progression, move that pack into the rollup.
1. Return the rollup if it holds 2 packs or more, otherwise nothing.

A repository is due when it lists `RepackAt` (16) packs or more and `Rollup` returns packs, or under the unchanged fold rule (`FoldAt`, 256 entries).
A repository whose packs already form a progression is not due for its packs.

### Compaction

1. Read the manifest.
   Repack only when it lists `RepackAt` packs or more and `Rollup` returns packs.
   Otherwise skip to the fold, and write nothing when there is also nothing to fold.
1. Download the rollup's packs into a bare repository under `<cache-dir>/.run/compact-<ulid>/`, with the size and SHA-384 checks of the cache.
   No other pack and no refs are needed.
1. Run `git pack-objects --stdin-packs --quiet` with the rollup's pack names on stdin.
   It writes every object of those packs, reachable or not (checked by hand with git 2.56.1).
1. Check that the new index holds every object of the rollup's indexes, as now, and stop with `ErrMissingObjects` otherwise.
1. Upload the pack and index, and record the rollup in the checkpoint's `replaced`.

Folding, the checkpoint, the CAS and the merge after a push wins don't change.
The merge already requires every replaced pack to be live, and packs outside the rollup are left alone.

### No full repack

Nothing schedules a repack of every pack.
The rule merges the largest pack once the packs below it reach half its size.
A full repack would only improve deltas across packs, because unreachable objects are kept ([ADR 0029](0029-compaction-and-gc.md)).

### Expected cost

Simulated at 60 pushes per sweep for 24 hours (unverified until `TestPerfCompact` and `TestPerfSoak` run again).

| Size | Push | Live packs after compaction | Mean rewritten per sweep | Largest rewrite |
|---|---|---|---|---|
| 50 MiB | 1 KiB | 5 | 352 KiB | 80 MiB |
| 50 MiB | 4 KiB | 3 | 1.4 MiB | 260 MiB, the base included |
| 1 GiB | 1 KiB | 5 | 338 KiB | 60 MiB |
| 1 GiB | 4 KiB | 5 | 1.3 MiB | 240 MiB |

Today every sweep rewrites the whole repository, and each pod downloads all of it.
The live pack count just before a sweep stays at about 60 plus the progression, because the sweep interval sets it.

## Alternatives

- **Rank packs by object count, as git does.**
  The count is in each `.idx`, so the rule would download every index.
  Bytes are also what a pod downloads.
- **A periodic full repack.**
  It rewrites and redistributes the whole repository for better deltas only.
- **A full repack at a pack-count ceiling.**
  The progression holds about log2(repository size / push size) packs, about 20 for 1 GiB of 1 KiB pushes, so a ceiling never fires in practice.
- **A larger `RepackAt`.**
  Each repack still rewrites everything, only less often, and the pack count grows between repacks.
- **Keep `git pack-objects --revs --all` on a full download.**
  It finds the same objects, but the maintenance pod downloads the whole repository for every compaction.

## Consequences

- No format, bucket key or protocol changes.
  The change isn't breaking.
  A `replaced` list now names some live packs, not all, which ADR 0029 already allows.
- Compaction needs git 2.32 or later for `--stdin-packs`.
  The image's Alpine git is newer.
- The `sizeLimit` rule of [ADR 0039](0039-concurrent-sweeps.md) stays, because a rollup can include the largest pack.
  A typical compaction holds twice the rollup, not twice the repository.
- `docs/architecture.md` and `docs/deployment.md` change in the implementation, where they describe the 16-pack trigger and the repack into one pack.
- The implementation updates Spec 5 sections 8, 8.1 and 8.4 with the `spec` skill.
- Tests:
    - A table test of `Rollup`: an empty and a one-pack manifest, a progression, a cascade that absorbs the largest pack, and ties.
    - `due` is false for 16 packs in a progression with nothing to fold.
    - Compaction against the fake store with packs from real git downloads only the rollup, and `git fsck` passes on a fresh clone of the result.
    - A new pack that lacks an object of the rollup stops compaction before any upload.
    - The crash, merge, concurrency and porcupine tests of ADR 0029 run as before.
    - `TestPerfCompact` and `TestPerfSoak` run again, and their rows go into `docs/performance.md`.
