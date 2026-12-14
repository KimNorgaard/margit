# 0052. Sign the repository state in each WAL entry

- Status: proposed
- Date: 2026-12-14
- Feature: none, storage audit finding [#343](https://github.com/KimNorgaard/margit/issues/343), threat T3.7 in [threat-model.md](../threat-model.md)

## Context

The manifest is unsigned ([Spec 7](../spec/07-signatures.md), section 1), and pods serve refs and packs from it without reading the WAL.
A bucket writer can roll a manifest back, freeze it, show pods different manifests, or move refs to any commit whose objects are in the bucket without a WAL entry.
`cache.reconcile` accepts any manifest whose version differs from the cached one, including a lower `seq`.
`wal.Writer` signs entries on top of manifests it read without a check, including the newer manifest a CAS retry rebases onto ([ADR 0043](0043-disjoint-cas-retry.md)).
`POST /-/api/v1/repos/{org}/{repo}/verify` ([ADR 0036](0036-storage-api-admin.md)) never compares the manifest's state with the entries.

## Decision

The state of a manifest is its refs, default branch and visibility.
Unset visibility reads as private everywhere this ADR compares or hashes a state.
Each entry signs a hash of the state it produces, so a reader checks a manifest against one signed entry.

### State hash

`wal.StateHash(m *margitv1.Manifest) []byte` is SHA-384 over these bytes, in order:

1. The 15 ASCII bytes `margit.v1.State` and one zero byte.
1. One byte for visibility, 1 for private and 2 for public.
1. The default branch, as a 4-byte big-endian length and the bytes.
1. Each ref in byte order of its name, as a 4-byte big-endian length, the name, and the 40-byte hex OID.

`Entry` gains `bytes state_sha384 = 7`.
`Writer.attempt`, which signs every entry, sets it to `StateHash(next)`, the manifest the entry commits.
Entries written before this change have no hash.

### Reading a manifest

A new `wal.Guard` in `internal/wal` reads manifests for every reader whose result is served or signed on.
It keeps the high-water `seq` and the last accepted version of each repository's manifest.

```go
func NewGuard(g objectstore.Getter, v Verifier) *Guard
func (g *Guard) Read(ctx context.Context, repoID string) (manifest.Snapshot, error)
func (g *Guard) Committed(repoID string, seq uint64)
```

`Read` reads the manifest and refuses it with `wal.ErrStateRefused` when either check fails:

1. Its `seq` is below the pod's high-water `seq` for the repository, as read before the GET started.
   A manifest committed or accepted before the GET started is visible to it, so only a rollback reads lower.
1. The entry at its `seq` has a `state_sha384` that differs from `StateHash(m)`.
   `Read` skips this check when the version equals the last accepted one.
   Otherwise it finds that entry in `m.entries`, or through the checkpoint chain when compaction folded it, and reads it with every check of [Spec 5](../spec/05-wal.md), section 2.
   An entry without a hash passes.

An accepted manifest raises the high-water `seq` and sets the accepted version, and `Committed` raises the high-water `seq` after a CAS wins.
The map holds one `seq` and one version per repository and lives until the pod stops.
A store error while reading the entry or a checkpoint is returned as itself, not as `ErrStateRefused`.
A refusal logs an error with the repository ID and both `seq` values and increments the new counter `margit_manifest_refused_total`.

| Caller | Today | With the guard |
|---|---|---|
| `cache.reconcile` | `manifest.Read` | `Guard.Read`, so every push and every reconciled read starts from a checked state |
| `Cache.Read` serving its cached snapshot | no check | Serves it only when its `seq` is at or above the high-water `seq`, and reconciles otherwise |
| Smart HTTP and Storage API manifest reads before `Cache.Read`, `lookup` and the `git-upload-pack` target | `manifest.Read` | `Guard.Read` |
| `Writer.readBack` | `manifest.Read` | `Guard.Read`, so a CAS retry rebases only onto a checked state. `ErrStateRefused` ends the read-back without retries |
| `setvisibility`, `setdefaultbranch` | `manifest.Read` | `Guard.Read` |
| `Writer.commit` after a winning CAS | nothing | `Guard.Committed` |

Compaction, GC, the event bridge and verify keep `manifest.Read`.
Compaction writes no entry, so a manifest it rewrites from a forged state fails the guard on every pod.

### Verify replays the WAL backward

`verify` already walks the entries from the manifest's `seq` down to 1.
It also replays them backward from the manifest's state, undoing each entry on the way:

- A push requires each ref at its `new_oid` and sets it to `old_oid`.
  An empty OID means the ref is absent.
- `SetDefaultBranch` and `SetVisibility` require the field at `new` and set it to `old`.
- `CreateRepository` at `seq` 1 requires no refs, its default branch and private visibility.
- Before undoing an entry with a hash, the current state must hash to it.
- An entry type verify doesn't know is undone as no change when it and the entry below it have equal, non-empty hashes.
  Otherwise the replay stops there, and the new `VerifyReport` field `replay_stopped_at` names its `seq`.
  This is not a `Problem`, because a newer pod may have written the entry.

A failed requirement is a `Problem` keyed by the entry, and the replay stops.
Replay runs during the walk and stops at the first sequence break, which the walk already reports.
It holds one state, so its memory grows with the refs, not the history, and it reads no more objects than verify does today.
An operator who wants a periodic check schedules `margit admin verify` outside margit.

### What stays undetected

- A pod with no high-water `seq` for a repository, after it starts, accepts an older manifest whose state matches its signed head entry.
- A losing writer's signed entry, left by a lost CAS race, can stand in for the winning entry at the newest `seq`.
  A pod whose high-water `seq` is below it accepts that state.
  Below the newest `seq`, verify finds the swap when the two entries produce different states, because the swapped entry's hash doesn't match the state the replay reached.
  When they produce the same state, only the entry's actor, time and pack change, and verify can't tell.
- A freeze, and a split view in which each pod only ever sees its own branch, need a copy of the state outside the bucket.
  That copy stays a deployment's choice, as in [Spec 11](../spec/11-audit-log.md#9-what-an-audit-log-cannot-prove), section 9.
- A head entry written before this change has no hash.
  A bucket writer can point a manifest at such an entry with any state, and a pod with no high-water `seq` accepts it.
  Verify finds a forged state there, because the backward replay from it doesn't reach the state `CreateRepository` sets.
- Packs aren't bound to entries, because compaction replaces them.
  Git's object IDs bind the objects that a checked ref reaches.

### Rules for later changes

- `Manifest.seq` never goes down.
  Point-in-time restore ([#34](https://github.com/KimNorgaard/margit/issues/34)) commits a new entry at `seq + 1` with the restored state's hash.
- Compaction never changes the state.

## Alternatives

- **Replay each manifest change on the pod from its last verified state.**
  A cold or evicted pod has no state to replay from, a bucket writer can force evictions with large pack sizes, and an idle pod's catch-up has no bound.
- **Chain each entry to the hash of the entry before it.**
  The writer would need the previous entry's descriptor, which compaction may have moved into a checkpoint, and a reader still couldn't check the manifest's refs.
  The state hash links consecutive entries through the replay and checks the manifest with one GET.
- **Sign the manifest.**
  Every manifest rewrite, compaction included, would need a signature, and an older signed manifest is still valid, so rollback stays open.
- **Only a high-water `seq` on pods.**
  A bucket writer moves refs by writing a manifest with a higher `seq`, and only a later verify finds it.
- **A scheduled verify inside margit.**
  Verify reads every pack, gigabytes per repository, and an operator can schedule it already.
- **A transparency log or witness built into margit.**
  It adds an external service that every deployment must run.

## Consequences

- A pod reads one more object, about 10 KB, each time it accepts a new manifest version, and two when the head entry sits in a checkpoint.
  A version it already accepted costs nothing.
  At 1 push per second on one repository that is 1 to 2 GETs per second per pod, next to the pack it downloads already.
- Hashing the state costs one pass over the refs, about 600 KB at 10,000 refs, on each write and each accepted manifest.
- Restoring a manifest from a backup lowers `seq`, so pods refuse it until they restart.
  The recovery runbook in [storage-audit.md](../storage-audit.md#consistency-and-durability) says so.
- `Entry` gains one field.
  Older pods skip the field when they read an entry and write entries without it, which the guard passes, so the change isn't breaking in either direction of a rolling upgrade.
  `VerifyReport` gains `replay_stopped_at` and new problem messages, and the metrics gain one counter.
- The implementation updates the storage invariants in [architecture.md](../architecture.md#storage-invariants), Spec 4 for the field and the state hash, Spec 5 sections 2 and 7, Spec 7 section 1, Spec 13 section 12, T3.7 and T3.8 in the threat model, and the properties in [storage-audit.md](../storage-audit.md#consistency-and-durability).
- The audit's formal model gains a bucket-writer action that writes any manifest.
  It checks that a pod never accepts a `seq` below one it accepted or committed, and that every state a pod accepts, whose head entry has a hash, is the state a signed entry produced.
- Tests:
    - `StateHash` against fixed vectors, including unset visibility and ref order.
    - `Guard.Read` against the fake store with a lower `seq`, a changed ref, visibility or default branch at the same or a higher `seq`, a missing head entry, a head entry in a checkpoint, a head entry without a hash, and a compaction at the same `seq`.
      Each forged case is refused and counted, and the others are accepted.
    - A read that starts before a concurrent commit and returns the older manifest is accepted.
    - A CAS retry onto a forged manifest is refused before it signs, without read-back retries.
    - `Cache.Read` reconciles instead of serving a cached snapshot below the high-water `seq`.
    - Verify reports a ref, visibility and default branch changed without an entry, an entry swapped for a losing entry below the newest `seq`, and an unknown entry type with and without a state change.
