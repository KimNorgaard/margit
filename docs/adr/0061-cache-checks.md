# 0061. Check cached repositories in the background

- Status: accepted, the read error rule in "What happens on a mismatch" superseded by [0065](0065-cache-lock-waits.md)
- Date: 2026-12-16
- Feature: none, storage audit finding [#525](https://github.com/KimNorgaard/margit/issues/525)

## Context

A pod compares each pack and index with the manifest's SHA-384 when it downloads them, and never again ([ADR 0016](0016-local-cache.md)).
If a pack file changes on the pod's disk later, the pod keeps using it until eviction, a compaction that replaces the pack, or a restart.
git doesn't hash objects when it reads them, so a changed index can make the Storage API return another file's contents with status 200.
A clone never takes wrong data, because the client hashes every object, but every clone that needs the changed object fails.

## Decision

Each pod checks every cached repository against its manifest in the background, and drops what doesn't match.

### What a pass checks

`internal/cache` gains:

```go
func (c *Cache) Check(ctx context.Context)

type Options struct {
	// ...
	OnCorrupt func(repoID, file string) // called after each mismatch, may be nil
}
```

`Check` goes through the cached repositories one at a time, and returns when `ctx` ends.

| File | Compared with | Lock |
|---|---|---|
| `pack-<ulid>.pack`, `.idx` | The size and SHA-384 in the manifest | None while hashing |
| `config`, `packed-refs`, `HEAD` | The bytes reconcile writes for the cached snapshot | Shared |

- Next to its snapshot, each repository keeps the pack descriptors of its last reconcile.
  A push forgets the snapshot, and a repository that only gets pushes would otherwise never be checked.
  A pack file never changes under its name, so old descriptors stay valid.
- `Check` opens a pack file under the shared lock and hashes it after it releases the lock.
  Hashing a large pack therefore never delays a push.
- An eviction or a reconcile may delete or replace the file meanwhile.
  A deleted file that is still open takes disk space that the cache's budget ([ADR 0037](0037-cache-eviction.md)) no longer counts.
  `Check` therefore looks after each MiB whether the path still names the open file, and closes and skips it if not.
- A missing file is a mismatch when the cached snapshot names it, and is skipped otherwise.
- `config`, `packed-refs` and `HEAD` are skipped when there is no snapshot, because `receive-pack` may have changed them and the next reconcile rewrites them.
- `Check` doesn't pin a repository or count as a use, so it doesn't change the eviction order.

### What happens on a mismatch

A wrong size, a wrong hash and a read error count as a mismatch.
A canceled `ctx` doesn't.

1. `Check` takes the exclusive lock, which waits for running git processes.
1. It skips a pack file that was replaced since it was hashed, because the new one was checked on download.
1. It deletes the pack's two files, forgets the snapshot and measures the repository.
   For the other three files, it only forgets the snapshot.
1. It releases the lock and calls `OnCorrupt`.
   `serve` logs an error with the repository ID and the file name, and increments the new counter `margit_cache_corrupt_total`.

The next request reconciles, which downloads the pack again or rewrites the file.
If deleting a pack fails, the next pass tries again.

### When it runs

- `serve` runs `Check` in one goroutine and waits an hour after each pass.
- Hashing is limited to 50 MiB per second.
  A full 20 GiB cache takes about 7 minutes.
- Both values are constants.

## Alternatives

- **Hash each file the Storage API returns.**
  It covers file contents but not trees, commits, diffs or fetches, and it repairs nothing.
- **Hash the packs before each request.**
  A request for one file would read the repository's whole pack set.
- **Check only after git fails.**
  git doesn't fail when a changed index points to another valid object.
- **`git fsck`.**
  It parses every object and costs far more CPU than a hash of the file.
- **Rely on the disk's checksums.**
  They differ between volume types, and margit can't see whether a node has them.

## Consequences

- Wrong data can still be served until the next pass reaches the file, about an hour plus the length of a pass.
- A pass reads the whole cache from disk once, and pushes other data out of the page cache.
- The exclusive lock on a mismatch waits for running fetches of that repository, and new requests for it wait too.
- `cache.Options` gains `OnCorrupt`, as ADR 0037 added `OnEvict`.
- No format or protocol changes, and the change isn't breaking.
- The implementation updates `docs/architecture.md` "Local cache", Spec 8 section 4, Spec 12 for the metric, the threat model and the metrics table in `docs/deployment.md`.
- Tests:
    - A changed byte in a cached pack, index, `config`, `packed-refs` and `HEAD` is each found, counted once and repaired by the next `Read`.
    - A truncated, an unreadable and a missing file are found.
    - A pack evicted or replaced while `Check` hashes it is closed, and the new copy stays.
    - A canceled `ctx` during a pass deletes nothing and counts nothing.
    - A repository with only pushes is checked.
    - A clean cache is left alone, and no pack is downloaded again.
    - `Check` runs under `-race` with fetches, pushes and evictions, and each call succeeds.
    - A push commits while `Check` hashes a pack of the same repository.
    - The Storage API returns the right file after a pass over a changed index.
    - `serve` runs a pass and the metric shows it.
