# 0043. Retry the manifest CAS when pushed refs don't overlap

- Status: accepted, only the `wal.Recheck` signature in "API" superseded by [0134](0134-required-ssh-signatures.md), reuse of write authorization on disjoint retries requiring OpenFGA superseded by [0147](0147-checked-write-access.md)
- Date: 2026-12-14
- Feature: Object storage backend (phase 1), upkeep in [#290](https://github.com/KimNorgaard/margit/issues/290)
- Supersedes: the "Retry a lost CAS on the newer manifest" alternative and the sentence "A push that loses the CAS isn't retried on the newer manifest" in [0010](0010-wal-write-path.md)

## Context

`wal.Push` returns `ErrConflict` when another write changed the manifest after the push read it ([ADR 0010](0010-wal-write-path.md)).
This happens even when the other write touched different refs, or was a compaction that moved no ref.
git doesn't retry a push, so the client must fetch, commit again and push.
With bots on their own branches on 3 pods, 32% to 60% of attempts failed on the manifest CAS from 5 bots on ([performance](../performance.md#pushes-on-one-repository)).
ADR 0010 deferred a retry for two reasons.
Admission ran against the older snapshot, and the retry needs a new entry key, because the key holds the sequence.

## Decision

`wal.Push` commits again on the newer manifest after a definite conflict, when the push's refs don't overlap the other write.

### API

```go
// internal/wal

// Recheck checks a push again on a newer manifest before Push retries it.
// An error refuses the retry, and Push returns ErrConflict with the error's
// text.
type Recheck func(older, newer *margitv1.Manifest) error

func (w *Writer) Push(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot,
	updates []*margitv1.RefUpdate, pack *Pack, recheck Recheck) (manifest.Snapshot, error)
```

A nil `recheck` keeps the current behavior and never retries.

### Retry

1. `commit` returns `ErrConflict` with the snapshot it read back.
   Only the two conflict rows of ADR 0010's table lead here.
   Both prove that this push's CAS can never land.
   `ErrUnknownOutcome` is never retried.
1. `Push` calls `recheck(snap.Manifest, back.Manifest)`, then `apply(back.Manifest, updates)` and `manifest.Validate`.
   `apply` fails when a pushed ref's old OID no longer matches.
   Any failure here returns `ErrConflict`, because the push already wrote.
   `ErrStale` keeps its meaning, a refusal before any write.
1. The next manifest is built from `back` at `back.seq + 1`, with the pack that was already uploaded.
1. A new entry is signed with that seq and uploaded under a new key, `<seq>-<ulid>` with a fresh ULID.
   No key is reused.
   The abandoned entry is an orphan, which GC removes as after any failed push ([ADR 0029](0029-compaction-and-gc.md)).
1. The CAS and read-back run as in ADR 0010, with `IfMatch(back.Version)`.

Every attempt runs under the one `CommitTimeout` deadline that starts before the first entry upload.
The commit phase therefore holds the pod turn no longer than today, and every entry is younger than `CommitTimeout` at its read-back, inside compaction's margin of twice that.

The entry's time and `start` stay at the first upload, so the `MaxCommitDelay` check before each CAS still guards the reused pack against GC ([ADR 0029](0029-compaction-and-gc.md)).
The pack keeps its key within one push, so the key reuse in [prior art](../prior-art.md#never-reuse-an-object-key), a later push that uploads the same pack under an orphan's key, doesn't arise.

### Bounds

- At most 5 retries, so 6 CAS attempts.
- No new retry starts once 10 seconds have passed since the first entry upload.
  Other pushes to the repository on the pod wait for its turn for up to 30 seconds ([ADR 0030](0030-push-concurrency-limit.md)).
- No backoff, because the read-back already holds the newer manifest.

When a bound is reached, `Push` returns `ErrConflict`, as today.

### What the recheck covers

`usecases/push` passes a `Recheck` that refuses a retry when:

- the visibility changed,
- `checkNames` fails against the newer refs, or
- a ref now exists that a line of the push deleted while it was absent.
  `Commit` drops such a line before `Push`, so `apply` never sees it.

| Check from pre-receive | On a retry |
|---|---|
| Admission | Not called again. Its request holds the principal, org, repo, repo ID, the updates and the visibility. The retry requires the same old OIDs and visibility, so the input is identical |
| `checkNames` | Runs again on the newer refs |
| Dropped deletes of absent refs | Refused when the ref now exists. On the newer manifest, `Commit` would keep the line and `apply` would refuse it |
| Old OIDs, ref order, directory/file conflicts | `apply` and `manifest.Validate` run again |
| `checkTypes`, `checkConnected` | Not run again. They read only objects, and the newer manifest keeps every object, unreachable ones included ([ADR 0029](0029-compaction-and-gc.md), [ADR 0042](0042-geometric-repacking.md)) |
| Authentication and authorization | Done at request start, as for any push in flight |

A change made only by compaction leaves refs and visibility alone, so it always passes.
A changed default branch passes, because no push check reads it.
A newer schema version fails the read-back with `ErrUnknownOutcome`, as today.

Two pushes to the same ref still conflict.
The merge queue under "Later" in [features](../features.md) covers shared branches.

## Alternatives

- **Retry in `usecases/push` by calling `Push` again.**
  Each attempt would upload the pack again, and a large pack takes longer than the whole budget.
- **Call admission again on the newer manifest.**
  Its input is identical, so the call adds the admitter's latency to every retry and can't change the result.
- **Retry after a visibility change and call admission again.**
  Visibility changes are rare, and refusing them keeps the retry fail-closed without a second admission path.
- **Backoff between retries.**
  Turns serialize pushes to one repository on a pod, so a retry competes with about one writer per pod and compaction.
  Waiting adds latency without lowering that number.
- **Retry inside `commit` without a new entry.**
  The entry names its seq, and its key holds it, so an entry can't move to another seq.

## Consequences

- No format or protocol change, and no breaking change.
  A client sees fewer `fetch and push again` refusals.
- The storage invariants hold.
  Every manifest write is conditional, a failed CAS deletes nothing, and entry keys are never reused.
- A push can now commit on a manifest the cache didn't hold.
  `cache.Write` drops its snapshot after `receive-pack`, so the next request reconciles.
- A retried push holds its pod turn for its retries' requests, unverified at about 40 to 100 ms each with 20 ms per request, and never past the existing `CommitTimeout` deadline.
- The implementation updates the write path in `docs/architecture.md` and the conflict rules in `docs/spec/05-wal.md` and `docs/spec/08-git-http.md`.
- Tests:
    - Unit tests against the fake cover a retry after another push to a different ref, after a compaction, after a default branch change, and the refusals for a stale ref, a visibility change, a `checkNames` failure, a dropped delete whose ref now exists, and each bound.
      Each refusal returns `ErrConflict`.
    - The linearizability test gains a model with several refs, and writers that push to their own ref and to a shared one.
    - Crash tests stop a retry after its entry upload and after a CAS whose reply is dropped.
    - `TestPerfPush` runs again, and its rows update `docs/performance.md` and the "Many concurrent writers on one repository" row in `docs/limitations.md`.
