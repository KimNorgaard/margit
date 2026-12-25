# 0029. Compaction, retention and GC

- Status: accepted, compaction inside the sweep in "Maintenance" superseded by [0039](0039-concurrent-sweeps.md), the repack step and the 16-pack trigger superseded by [0042](0042-geometric-repacking.md), the first row of the table in "GC" and the compaction of every due repository each minute superseded by [0066](0066-compaction-failures-and-gc-timing.md), the chain walk before the listing, the cache of every checkpoint read and the deletion of a WAL entry alone at its `seq` superseded by [0072](0072-gc-memory.md), the deletion of every key of an unnamed repository in "GC", only for `review/` and `review-observations/`, superseded by [0094](0094-review-node-retention.md)
- Date: 2026-12-12
- Feature: Compaction, retention and GC (phase 1), [#21](https://github.com/KimNorgaard/margit/issues/21)

## Context

Every push adds a pack and a WAL entry descriptor to the manifest, so without compaction both grow forever ([compaction, retention and GC](../architecture.md#compaction-retention-and-gc)).
Failed pushes, lost CAS races, crashed creates and pod starts leave objects that nothing references, and only GC removes them.
[Prior art](../prior-art.md#lessons-from-gitaly-and-jgit) sets the rules: a grace period from an object's last possible use, compaction that keeps every object and merges after losing to a push, and GC that deletes only keys it parses.
[ADR 0010](0010-wal-write-path.md) forbids folding an entry younger than twice `wal.CommitTimeout`.
[ADR 0024](0024-webhooks.md) requires that every entry above a webhook cursor stays readable, or that GC defines a resync.

## Decision

### History is kept

GC never deletes a committed WAL entry or a checkpoint on the chain from the manifest.
It deletes only objects that no current state needs: orphan uploads, packs that compaction replaced, old probe objects and unnamed repositories.
Every cursor value therefore keeps its entries, so the bridge needs no resync, and the WAL stays a complete audit trail.
Deleting old history is a later feature with its own ADR.

### Checkpoints

```proto
// checkpoint.proto
message Checkpoint {
  uint32 schema_version = 1;          // 1
  string repo_id = 2;
  repeated ObjectRef entries = 3;     // folded entries, oldest first
  repeated Pack replaced = 4;         // packs this compaction took out of the live set
  ObjectRef previous = 5;             // unset for the first checkpoint
}

// manifest.proto, new field
ObjectRef checkpoint = 9;             // latest checkpoint, unset before the first
```

- A checkpoint is written to `repos/<id>/checkpoints/<ulid>` with `CreateOnly()` and is immutable.
- `internal/checkpoint` has `Encode`, `Decode` and `Read`.
  `Read` checks the size and SHA-384 from the `ObjectRef`, and `Decode` refuses an unknown schema version and a `repo_id` that differs from the key.
- Entries above the checkpoint stay in `Manifest.entries`.
  Walking `previous` from the manifest reaches every committed entry.
- The checkpoint holds no ref snapshot, because nothing in phase 1 reads one.
  Point-in-time restore (#34) adds it if it needs it.

### Compaction

New package `internal/compact`:

```go
func New(s store, runDir string, now func() time.Time) *Compactor
func (c *Compactor) Compact(ctx context.Context, repoID string, foldTo uint64) (manifest.Snapshot, error)
```

1. Read the manifest.
1. If it lists 16 packs or more, repack them.
   `cache.New` builds a temporary repository under `<cache-dir>/.run/compact-<ulid>/` from the manifest, and `git pack-objects --revs --all --keep-unreachable --unpacked` writes one pack with every object of every live pack, reachable or not (checked by hand with git 2.54).
   Compaction compares the object IDs in the new index with those of the old indexes and stops if any is missing.
   It uploads the pack data, then the index, under one fresh ULID and each with `CreateOnly()`, and deletes the temporary repository.
1. Fold the entries with `seq` up to `foldTo`.
1. Upload the checkpoint with the folded entries, the replaced packs and `previous`.
1. CAS a clone of the manifest at the same `seq`, with the new pack set, the remaining entries and the new checkpoint.

The CAS, its read-back and any merge run under `wal.CommitTimeout`, with the timeouts of ADR 0010.
A read-back that finds this checkpoint in the manifest, or on the chain its `checkpoint` field reaches, means the write landed.
A read-back that fails until the deadline, or a manifest with an unknown schema version, returns `ErrUnknownOutcome`.
The next sweep reads the manifest again, so the caller only logs either error.
When a push won first, compaction checks that the manifest's `checkpoint` is still this checkpoint's `previous`, every replaced pack is still live and the folded entries still lead `entries`.
If so, it rebuilds from the new manifest and CASes again, at most three times.
Otherwise it returns `ErrConflict`, and its uploads stay for GC.
A push that loses its CAS to a compaction gets `wal.ErrConflict`, and the client pushes again ([ADR 0010](0010-wal-write-path.md)).

### Commit-point bound

Every writer that uploads before its commit point refuses to send the commit point once `wal.MaxCommitDelay` (1 day) has passed on its monotonic clock since its first upload.
That covers `wal.Writer` (push and metadata entries), `createrepo.Create` before the name claim, and compaction before each CAS.
A stalled writer then can't make an orphan live again after GC judged it old.

### Folding and the read-back window

Compaction folds only entries the maintenance pod saw in a manifest at least 120 seconds earlier on its own monotonic clock.
That is at least twice `wal.CommitTimeout` after the entry's CAS landed, so a writer's read-back still finds its key.
An entry's `LastModified` comes before its CAS, so this meets the rule of [ADR 0010](0010-wal-write-path.md) without reading it.
No pod or store clock is compared.
The maintenance loop keeps, per repository, the `seq` of each manifest it read and when, and passes the highest `seq` read at least 120 seconds ago as `foldTo`.
A pod that just took the lease has no readings and folds nothing on its first sweep.

### GC

New package `internal/gc`, with `Run(ctx)`.
The retention window `gc.Retention` is 7 days, a constant.
Ages come from the store's `LastModified` in `List` results.
A pod clock that runs ahead by minutes shortens the window by minutes.

| Key | Deleted when |
|---|---|
| `repos/<id>/packs/<ulid>.pack`, `.idx`, not live, named in a chain checkpoint's `replaced` | That checkpoint is older than the window |
| The same keys, not live, named nowhere | The object is older than the window |
| `repos/<id>/wal/<seq>-<ulid>`, `repos/<id>/checkpoints/<ulid>`, not in the manifest or on the chain | The object is older than the window |
| Every key under `repos/<id>/`, when no name claim names `<id>` | The newest object under the prefix is older than the window |
| `probe/<hex>` | The object is older than the window |

- GC lists `names/` and reads each claim to find the named IDs, as the bridge does ([ADR 0013](0013-orgs-and-repositories.md)).
  If the listing or any claim fails to read, or a claim has an unknown schema version, the run deletes no unnamed repository.
- For a named repository, GC reads the manifest and walks the whole chain, and only then lists `repos/<id>/`.
  A chain checkpoint missing from that listing counts as younger than the window, so its replaced packs stay.
  Checkpoints are immutable, so a pod keeps the ones it has read in memory.
- GC parses each key against [Spec 3](../spec/03-bucket-layout.md) (`ulid.Valid`, 20-digit `<seq>`, 32 lowercase hex for probes) and leaves every other key alone.
  It judges each key on its own, so a `.pack` without its `.idx` is found, and a failed delete is retried on the next run.
- For a named repository, a manifest or checkpoint that fails to read, or has an unknown schema version, makes GC skip that repository.
  GC doesn't read the manifest of an unnamed repository, which a crashed create may not have written.
- GC never deletes `audit/`, `names/`, `orgs/`, `auth/`, `events/` or `maintenance/`.
  The manifest of an unnamed repository is the one contended object it deletes, as ADR 0013 planned, because no writer reaches an unnamed repository after the commit-point bound.
- Rename and transfer (#33) must keep every repository named by a claim or a redirect at every step.

### Maintenance

New package `internal/maintenance`, started by every `serve` pod, with no flag.

- One lease, `maintenance/lease`, picks the pod that works, with `internal/lease` and the rules of ADR 0024.
  The holder renews it in the background during a long repack and cancels the work when the lease is lost.
- Every minute, the holder lists `names/`, reads each manifest with a plain GET, and compacts a repository that lists 16 packs or more, or 256 entries or more up to `foldTo`.
  It runs GC once an hour.
- Correctness doesn't depend on the lease.
  The manifest CAS picks one compaction, and GC deletes only by the table above, so two pods at once waste work and lose no data.

### Readers

- The cache needs no change.
  A new manifest version at the same `seq` makes `cache.Read` reconcile ([ADR 0016](0016-local-cache.md)).
  A replaced pack stays in the bucket for the whole window, so a pod reconciling to the previous manifest can still download it.
- The event bridge reads the entries above a cursor from the manifest snapshot.
  When the cursor is below the manifest's `seq` and `entries` is empty or starts above the cursor plus one, it also reads the checkpoints that the snapshot's `checkpoint` field reaches, back to the one that holds the entry after the cursor.
  The start for a new webhook, the newest entry at least one hour old, also searches the chain.

## Alternatives

- **Delete history older than the window, with a ref-diff resync for lagging webhooks.**
  The resync needs ref snapshots in cursors or checkpoints, and the WAL is the repository's audit log.
  Entries cost about 5 KB each.
- **Keep the entries above every cursor.**
  A dead receiver, which ADR 0024 retries forever, would hold every entry of every repository it matches.
- **Per-repository leases at `repos/<id>/leases/<name>`.**
  Every pod would read every repository's lease each round, and correctness doesn't need them.
  ADR 0024 rejected sharding the bridge for the same reasons.
- **Judge an entry's age by its store `LastModified`.**
  Compaction would need a request per entry and would compare a pod clock with the store clock.
- **Prune unreachable objects when repacking, as `git gc` does.**
  Choosing them safely needs the ref history of the whole window, and protocol v2 serves every live object anyway ([ADR 0027](0027-protocol-v2-wants.md)).
  Purge (#147) removes leaked objects.
- **Repack inside the pod's cache.**
  The cache never evicts, so the maintenance pod would end up caching every repository.
- **Geometric repacking.**
  A full repack is simpler and fits the target scale.
  It is the upgrade path if #28 shows the cost.
- **A configurable retention window.**
  The window guards only garbage, because history is kept, so no deployment needs another value.
- **A `-maintenance` flag or a separate command.**
  Without compaction the pack count grows without bound, so it isn't optional.

## Consequences

- New format `Checkpoint` with schema version 1, and the manifest field `checkpoint`.
  Pre-releases have no compatibility between them ([ADR 0003](0003-versioning.md)), so nothing needs a version bump.
- New bucket keys `repos/<id>/checkpoints/<ulid>` and `maintenance/lease`.
  The reserved `repos/<id>/leases/<name>` goes.
- A repository never shrinks below the objects pushed to it until purge (#147).
- `docs/architecture.md` changes in the implementation:
  the bucket layout, kept history, one maintenance lease, the fold rule by observation, the commit-point bound, the GC table, the bridge reading the chain instead of resyncing, `Checkpoint` among the formats with a schema version, and the unnamed repository's manifest as the one contended object GC deletes.
  Spec 3 section 4.2 gets the same exception.
  The feature row's "per-repo leases" becomes "one maintenance lease".
- The review skill adds `internal/compact`, `internal/checkpoint` and `internal/maintenance` to the critical class.
- The implementation pull requests update the specs with the `spec` skill:
  Spec 1 section 7, Spec 2 (LIST and DELETE by GC), Spec 3 (checkpoints, the lease, the GC section), Spec 4 (`Checkpoint`), Spec 5 section 8 and the commit-point bound, Spec 6 (the claim bound), Spec 8 section 9 (no compaction after a push), and Spec 10 section 6.
- No new dependencies.
- Tests:
    - Compaction against the fake store with packs from real git: the new pack holds every object, unreachable ones included, and `git fsck` passes on a fresh clone.
      A pack that lacks an object stops compaction before any upload.
    - Crash tests stop compaction after the pack, the index, the checkpoint and a CAS whose reply is dropped, and readers see either manifest whole.
    - A push that wins first is merged, and a second compaction that wins first makes the first one return `ErrConflict`.
    - The porcupine test of ADR 0010 adds compactions as operations that leave refs unchanged, through `faultproxy` under `e2e`.
    - Entries seen less than 120 seconds ago aren't folded, with a fake clock.
    - Each writer stops before its commit point after `MaxCommitDelay`, with a fake clock.
    - GC runs a table of keys and ages: each row of the decision table, unknown keys, `audit/`, contended objects, an unknown schema version and a broken chain.
      A claim that fails to read stops every unnamed deletion, and a chain checkpoint missing from the listing keeps its replaced packs.
    - Pushes, compactions and GC run concurrently through `faultproxy`, and afterwards every acknowledged push reads back and `git fsck` passes on a clone.
    - The bridge delivers in order entries that were folded before delivery, and a new webhook's start is found in a checkpoint.
    - Under `e2e`, many pushes to `serve` trigger compaction, and a clone matches the pushed refs.
    - A fuzz test covers `checkpoint.Decode`.
