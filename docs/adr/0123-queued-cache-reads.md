# 0123. Recheck the cache after waiting for the exclusive lock

- Status: proposed
- Date: 2026-12-28
- Feature: none, performance upkeep in [#1254](https://github.com/KimNorgaard/margit/issues/1254)
- Supersedes: step 3 of `Read` in [0016](0016-local-cache.md), which [0045](0045-fetch-store-reads.md) kept

## Context

`cache.Read` tests the cached snapshot under the repository's shared lock.
A reader that fails the test waits for the exclusive lock and reconciles, which always reads the manifest from the bucket ([local cache](../architecture.md#local-cache)).
It does so even when another reader made the cache current during the wait.
In an experiment, a new regression test ran against the unchanged `cache.go` of `512cdbdf`.
The 8 readers it queued behind one `Write` sent 8 manifest GETs.

## Decision

`Read` keeps its signature and its test under the shared lock.
When that test fails, `Read` does this:

1. Release the shared lock and take the exclusive lock.
1. Call `Guard.HighWater` again, and repeat the same test with the reader's target.
1. If the snapshot fails, reconcile as today and make the reconciled snapshot the target.
   If it passes, send no store request and keep the target.
1. Release the exclusive lock and go back to the shared test.

- **High-water timing.**
  The high-water `seq` is read after the wait, because another request can raise it meanwhile.
  `Read` notes it again just before it takes the shared lock, and the shared test uses that value for the check in [ADR 0052](0052-signed-state-hash.md).
- **Same `seq`, other version.**
  The reader still reconciles.
  Compaction changes the pack set without raising `seq`, so `seq` can't show which version is newer.

`fn` never runs under the exclusive lock of a `Read`, and `Write` always reconciles.

## Alternatives

- **Run `fn` under the exclusive lock.**
  Readers would run git one at a time, and a slow client would block the repository.
- **Share one reconcile with `singleflight`.**
  One reader's canceled context or error would reach the others, and each would still need the test.
- **Accept any version at the target's `seq`.**
  The target can be the newer version, and the cache would then lack its packs.

## Consequences

- A queued reader sends no manifest GET of its own when an earlier reconcile made the cache current for it.
  It still takes the exclusive lock briefly.
- That reader may serve a snapshot older than the bucket's manifest, but never one below its target's `seq` or the high-water `seq` noted for its last shared test.
  Another request can raise the high-water `seq` after that, as [Spec 5](../spec/05-wal.md), section 2.1, and [ADR 0056](0056-formal-model.md) already allow.
- No format, protocol or API changes, and the change isn't breaking.
- The implementation updates Spec 8 section 4.3 and `docs/architecture.md`.
- `model/Margit.tla` and `just conformance` must cover a queued reader that reuses another reader's reconcile.
  The history "stale reads queue for the lock" now requires `r2` and `r3` to each read the manifest again, and has to change.
- The regression test must fail before the change with 8 manifest GETs and pass after it with 1.
- Other tests cover a high-water `seq` that rises during the wait, and a target with the reconciled `seq` but another version.
