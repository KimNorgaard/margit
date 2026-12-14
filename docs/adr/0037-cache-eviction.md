# 0037. Local cache eviction

- Status: accepted, the compaction term of the `sizeLimit` rule superseded by [0039](0039-concurrent-sweeps.md)
- Date: 2026-12-13
- Feature: Stateless pods, disposable cache (phase 1), [#13](https://github.com/KimNorgaard/margit/issues/13), upkeep in [#214](https://github.com/KimNorgaard/margit/issues/214)
- Supersedes: "Eviction" and the order of the download and delete steps in "Reconcile" in [0016](0016-local-cache.md)

## Context

A pod's [local cache](../architecture.md#local-cache) never evicts a repository ([ADR 0016](0016-local-cache.md)).
Requests reach any pod, so under round-robin each pod's cache grows toward the sum of all active repositories.
When the cache fills the `emptyDir` `sizeLimit`, Kubernetes evicts the pod, which restarts with an empty cache and downloads each repository again.
With many repositories and little local disk, pods cycle through these evictions.
This ADR gives the cache a size budget and evicts whole repositories, least recently used first, without removing one that a git process uses.

## Decision

### Budget

- A new flag `-cache-max-bytes` sets the budget.
  The default 0 turns eviction off, which keeps today's behavior.
  `serve` refuses a negative value.
- The budget counts only `<ulid>.git` directories.
  Spooled push bodies and compaction's repository under `<cache-dir>/.run/` can't be evicted, so they don't count.
- The operator sets `sizeLimit` to at least the budget, plus `-max-pushes` times 4 GiB, plus twice the largest repository.
  A push keeps its spooled body of up to 2 GiB while `receive-pack` writes about as much into the repository.
  The written pack can be somewhat larger than the body, because `index-pack --fix-thin` adds the bases of a thin pack and writes an index.
  Compaction holds a copy of the repository and the new pack it builds from it.
  A default derived from the volume isn't possible, because `statfs` on an `emptyDir` reports the node's filesystem, not `sizeLimit`.

### Package

`internal/cache` gains options:

```go
type Options struct {
	MaxBytes int64             // 0 means no eviction
	OnEvict  func(bytes int64) // called after each eviction, may be nil
}

func New(dir string, g objectstore.Getter, o Options) *Cache
```

Compaction passes the zero `Options`.
`serve` passes `-cache-max-bytes` and an `OnEvict` that adds to the metrics below.

### Accounting and recency

Next to each repository's lock, the cache keeps, under `c.mu`:

| Field | Meaning |
|---|---|
| `size` | Bytes in regular files under `<id>.git`, from the last walk |
| `lastUse` | When the last `Read` or `Write` started |
| `pins` | `Read` and `Write` calls in progress, those waiting for the lock included |

The cache also keeps `total`, the sum of every `size`.

- `Read` and `Write` increment `pins` and set `lastUse` when they look up the repository, and decrement `pins` when they return.
  Fetch, advertisement, push and Storage API git reads all go through them, so each counts as a use.
  Compaction builds its own `Cache` under `.run/` and doesn't touch the pod's.
- The cache walks one repository's directory and stores its `size` whenever a reconcile or a `Write` ends, success or failure, while it still holds the exclusive lock.
  The walk counts what git writes during a push, such as packs, indexes, loose refs and leftover temporary files.
  A reconcile that fails after some downloads leaves files on disk, and the walk keeps them counted and evictable.
  `upload-pack` writes nothing, because `gc.auto=0` and `maintenance.auto=false`, so `Read` doesn't walk.
- Nothing is persisted.
  The startup wipe ([ADR 0016](0016-local-cache.md#startup)) empties the cache, so the counts start at zero after a restart or a crash.
- `total` can exceed the budget while a push writes, until its `Write` ends.

### Eviction

`evict` removes repositories until `total` is at most `MaxBytes`, or no candidate is left:

1. Under `c.mu`, pick a repository with `pins` at 0 and `size` above 0 that this call hasn't tried yet.
   Prefer one whose `size` alone exceeds `MaxBytes`, then the oldest `lastUse`.
1. Still under `c.mu`, take its lock with `TryLock`, and skip it if that fails.
   Subtract its `size` from `total` and set `size` to 0, so a concurrent `evict` doesn't pick it.
1. Release `c.mu`, set the snapshot to none, and remove `<id>.git`.
   If the removal fails, walk what is left.
1. If the removal failed, take `c.mu`, add the walked size back to `size` and `total`, and release `c.mu`.
1. Release the repository's lock.
   On success, call `OnEvict` with the removed size, with no lock held.

Each repository is tried at most once per call, so a removal that keeps failing doesn't make `evict` loop.

It runs at two points:

- At the end of every `Read` and `Write`, after the unpin.
- In reconcile, before the downloads.

Reconcile deletes what the new manifest doesn't name before it downloads, which reverses steps 5 and 6 of ADR 0016's reconcile.
The exclusive lock is held and the snapshot is already none, so no reader sees the gap.
Reconcile then walks the repository, adds the summed size of the packs that aren't on disk to its `size` and to `total` under `c.mu`, and calls `evict`.
Concurrent reconciles see each other's reservations, and the pinned repository can't evict itself.
The walk at the end of reconcile replaces the reservation.
After a compaction, the old packs are gone before the new pack arrives, so a repository never holds both.
Disk use then peaks near the budget plus pushes in progress, instead of the budget plus the largest repository.

A repository is served even when `evict` can't make room.
A cold download larger than the budget proceeds, and that repository is the first candidate once its last call returns.

### Locks

- A repository with a call in progress is never a candidate.
  Its git process runs inside `fn`, so no file a git process has open is removed.
  The pin covers the gap in `Read` between its reconcile and its shared lock, which the lock alone doesn't cover.
  Without the pin, a repository larger than the budget would be evicted in that gap on every pass of the `Read` loop.
- A call that starts during an eviction pins the repository, waits for the lock, finds no snapshot, and reconciles.
  It never sees a half-removed directory, because eviction holds the exclusive lock until the removal ends.
- A failed removal leaves no snapshot.
  Reconcile already downloads a pack that is missing either file and prunes what the layout doesn't name.
- `evict` takes locks only with `TryLock`, so a reconcile that holds one repository's lock can evict others without a deadlock.
- The lock map still only grows.
  Entries keep their counters after eviction.

### Metrics

Following [ADR 0032](0032-health-endpoints-and-metrics.md):

| Name | Type | Labels | Counts |
|---|---|---|---|
| `margit_cache_evictions_total` | counter | none | Each repository removed by eviction |
| `margit_cache_evicted_bytes_total` | counter | none | The `size` of each repository removed |

`margit_cache_size_bytes` keeps its directory walk, spooled push bodies included.

### Common practice

No git server or git caching proxy checked evicts whole repositories under a size budget, so this design follows general disk caches.

- Gitaly and Praefect remove a repository only when it is deleted.
  Gitaly's pack-objects cache removes cache files by age ([Gitaly configuration](https://docs.gitlab.com/administration/gitaly/configure_gitaly/)).
- goblet keeps every mirror and never evicts ([managed_repository.go](https://github.com/google/goblet/blob/master/managed_repository.go)).
  Gitea runs `git gc` and age-based cleanups of archives and LFS objects, not repository eviction ([config cheat sheet](https://docs.gitea.com/administration/config-cheat-sheet)).
- kubelet image GC keeps last use in memory, skips images in use, and evicts least recently used images above a disk threshold ([garbage collection](https://kubernetes.io/docs/concepts/architecture/garbage-collection/)).
  margit does the same with pins in place of in-use images.
- ccache keeps a running total checked after each store ([manual](https://ccache.dev/manual/latest.html)).
  Bazel's disk cache walks its directory and removes the oldest entries first ([DiskCacheGarbageCollector.java](https://bazel.googlesource.com/bazel/+/refs/heads/master/src/main/java/com/google/devtools/build/lib/remote/disk/DiskCacheGarbageCollector.java)).
- GitLab Geo secondaries and Gerrit are unverified.

## Alternatives

- **Walk the whole cache before each eviction.**
  The cost grows with the number of files on the pod.
  Walking one repository when its exclusive lock is released already counts what git writes.
- **Recency from file mtimes or atimes.**
  Volumes are often mounted `noatime`, and nothing in the cache outlives the process, so memory is enough.
- **Evict on a timer.**
  The cache overshoots between ticks, and the timer needs a goroutine with its own shutdown.
- **Count spooled push bodies against the budget.**
  A push would evict repositories to make room for a body that is deleted when the push ends.
- **Plain least recently used order.**
  A repository larger than the budget would be the most recent, so every other repository would go first.
- **Wait for the lock instead of `TryLock`.**
  Eviction would stall behind a long fetch while other repositories are free to remove.
- **Refuse a request that doesn't fit the budget.**
  A repository that fits on the volume must be served.
- **Evict packs instead of whole repositories.**
  Reconcile and its snapshot work per repository, and a repository without some of its packs is unusable.
- **Hash repositories to pods at the ingress.**
  It reduces how many repositories each pod caches but doesn't bound the cache.
  It belongs in the deployment docs ([#215](https://github.com/KimNorgaard/margit/issues/215)).

## Consequences

- ADR 0016's status names this ADR for its "Eviction" section and the order of reconcile steps 5 and 6.
- `docs/architecture.md` "Local cache" describes the budget, the pins and eviction, in the change that adds eviction.
- New flag `-cache-max-bytes` and two new counters, added to [Spec 12, Operations](../spec/12-operations.md).
  The default is off, so nothing breaks.
- No stored format changes.
- `cache.New` gains an argument.
  Its callers are `serve` and compaction.
- A repository larger than the budget is downloaded again on each request that finds it evicted.
  `margit_cache_evictions_total` shows the churn, and the fix is a larger budget.
- Tests, with the fake store and real git:
    - With a budget for two repositories, reading a third evicts the least recently used one, and the next read of it reconciles again.
    - A repository larger than the budget is served, and is evicted before older smaller ones once its call returns.
    - A pinned repository is never removed, checked by holding `fn` open while other reads push the total over budget.
    - A push that adds a pack raises `size` to the walked size of the directory.
    - A cold reconcile evicts older repositories before its downloads, so `total` stays within the budget after it.
    - Two concurrent cold reconciles each count the other's reservation and evict enough between them.
    - A reconcile after compaction deletes the old packs before it downloads the new one.
    - `OnEvict` reports each eviction's bytes.
    - Races under `-race`, with a budget of one byte, between eviction and a fetch, a push and a Storage API read through the real handlers.
      Each call succeeds, each `fn` sees `packed-refs` matching its snapshot, and `git fsck` passes.
    - `serve` refuses a negative `-cache-max-bytes`, and the metrics count an eviction.
