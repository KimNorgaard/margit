# 0016. Local cache and reconcile

- Status: accepted, "Eviction" and the order of reconcile steps 5 and 6 superseded by [0037](0037-cache-eviction.md), the `Read` signature and step 1 of `Read` superseded by [0045](0045-fetch-store-reads.md), the `sync.RWMutex` in "Package" superseded by [0065](0065-cache-lock-waits.md), step 3 of `Read` superseded by [0123](0123-queued-cache-reads.md)
- Date: 2026-12-11
- Feature: Stateless pods, disposable cache (phase 1), [#13](https://github.com/KimNorgaard/margit/issues/13)

## Context

margit runs `git upload-pack` and `git receive-pack` against a bare repository on the pod's local disk ([local cache](../architecture.md#local-cache)).
That repository is a cache of the bucket, and the manifest is the source of truth.
Before a git process starts, margit reconciles the cache against the manifest, under a per-repository lock that is shared for fetches and exclusive for pushes and reconciles.
The manifest holds every ref, the default branch and the live pack set ([ADR 0008](0008-protobuf-formats.md), [ADR 0013](0013-orgs-and-repositories.md)).
No transport exists yet, so this ADR builds the cache, and the clone, fetch and push ADRs call it.

## Decision

### Package

New package `internal/cache`:

```go
func New(dir string, g objectstore.Getter) *Cache
func (c *Cache) Read(ctx context.Context, repoID string, fn func(gitDir string, snap manifest.Snapshot) error) error
func (c *Cache) Write(ctx context.Context, repoID string, fn func(gitDir string, snap manifest.Snapshot) error) error
```

- Fetch runs `upload-pack` inside `Read`, and push runs `receive-pack` inside `Write`.
- `fn` gets the snapshot that the files on disk match.
- The locks are a `sync.RWMutex` per repository ID, in a map that only grows.
  Next to each lock, the cache keeps the snapshot the files match, or none.
- Reconcile always reads the manifest itself while it holds the exclusive lock.
  A manifest read before the lock never decides what is written to disk, so a request that read an older manifest can't move the cache backward.

`Write`:

1. Take the lock exclusive and reconcile.
1. Run `fn`, and wait for it to return.
1. Forget the snapshot, because `receive-pack` may have changed the files, and release the lock.

`Read`:

1. Call `manifest.Read` without the lock, and make its snapshot the target.
1. Take the lock shared.
   If the cache holds a snapshot with a higher `seq` than the target, or the target's version, run `fn` and return.
1. Otherwise release the lock, take it exclusive, and reconcile.
   Make the snapshot the reconcile read the new target, release the lock, and go back to step 2.

A different version at the same `seq` means compaction rewrote the pack set, so `Read` reconciles.
If the first read was older than the cached snapshot, the reconcile reads the current manifest, finds the cache up to date, and writes nothing.
`Read` loops at step 3 only while pushes keep forgetting the snapshot.

Both refuse a `repoID` that fails `ulid.Valid` before they touch the lock map or the disk, because the ID becomes a path.

### Layout

The repository for `<id>` is `<dir>/<id>.git`.
margit writes every file itself and runs no git command to create it.

| Path | Content |
|---|---|
| `config` | `core.repositoryformatversion=0`, `core.bare=true`, `gc.auto=0`, `maintenance.auto=false` |
| `HEAD` | `ref: <default_branch>` |
| `packed-refs` | Header `# pack-refs with: sorted`, then `<oid> <name>` for each manifest ref, in manifest order |
| `refs/` | Empty. Loose refs override `packed-refs` |
| `objects/pack/pack-<ulid>.pack`, `.idx` | One pair per manifest pack, named by the ULID in its bucket key |

Nothing else exists after a reconcile.

- The pack name is the ULID from its key, not git's checksum, so the name maps a local pack to its manifest entry without reading it.
  git 2.54 reads, `fsck`s and clones from a pack named this way (checked by hand).
- Repositories use SHA-1 object IDs, which is git's default.
  SHA-256 repositories need a manifest field and are later work.

### Reconcile

Under the exclusive lock:

1. Read the manifest.
   If the cache holds a snapshot with the same version, stop.
1. Forget the snapshot, so a failure in a later step leaves the cache marked as not matching.
1. Check every pack key.
   The data key must be `repos/<id>/packs/<ulid>.pack` and the index key the same with `.idx`, where `<ulid>` passes `ulid.Valid`.
   A key that fails this would let the manifest choose a file name, so reconcile refuses the manifest.
1. Create the directories if they are missing.
1. Download each pack that isn't on disk.
   Each file streams to a temporary file in `objects/pack/`, is checked against the manifest's size and SHA-384, and is then renamed into place.
   The `.pack` is renamed before the `.idx`, because git ignores a pack without an index.
   A pack counts as on disk only when both files exist.
1. Delete every file and directory that isn't in the layout.
   This removes packs the manifest no longer names, loose refs, and what a killed `receive-pack` leaves behind, such as `packed-refs.lock` and `objects/incoming-*` quarantine directories.
1. Write `config`, `packed-refs` and `HEAD`, each to a temporary file that is then renamed into place.
1. Keep the snapshot.

No git process uses the repository while reconcile runs, so nothing removed in step 6 is in use.
`upload-pack` runs under the shared lock, and `Write` starts `receive-pack` only after its reconcile and waits for it to exit.

`git receive-pack` writes the pushed objects and loose refs into the cache.
The next reconcile replaces both with what the manifest names.
The push ADR decides whether a pushed pack can skip that second download.

### Manifest checks

`manifest.Decode` and `manifest.Encode` share one validation, which gains three checks.
Every reader gets them, and `wal.Writer.Push` fails before any upload when its new manifest breaks one.

- Each ref name starts with `refs/` and passes a new `refname.Check`, which applies `git check-ref-format` without `--branch`.
  A name with a newline could otherwise add lines to `packed-refs`.
- Each ref OID is 40 lowercase hex characters and not all zeros.
  git uses the all-zero OID for a missing ref, and the manifest stores a deleted ref by leaving it out.
- No ref name is a prefix of another followed by `/`, such as `refs/heads/a` and `refs/heads/a/b`.
  git's files backend can't hold both, so `receive-pack` would reject the update after `pre-receive` had made it durable.
  The check looks up each prefix that ends before a `/` in a set of all names, because such pairs aren't always adjacent in sorted order.

### Startup

- A new flag `-cache-dir` sets `dir`, with the default `/var/lib/margit/repos`.
  Every pod must use the same value, because git derives push-certificate nonces from the repository path ([write path](../architecture.md#write-path)).
- `serve` deletes every `<ulid>.git` entry in `dir` before it listens.
  A crash can leave a partial repository or temporary files, and the cache is disposable.
  It deletes nothing else, so a mistyped `-cache-dir` doesn't remove unrelated files.

### Eviction

None.
A pod's cache grows to the size of the repositories it has served since it started.
An `emptyDir` with a `sizeLimit` bounds it, and Kubernetes evicts the pod when the limit is reached, which empties the cache.
Eviction comes later, if the cache-size metric from #28 shows the need.

## Alternatives

- **Materialize from the latest checkpoint and the WAL entries above it.**
  The manifest already names every ref and live pack.
  Checkpoints and entries serve history and events, not the cache.
- **Verify the refs against the signed WAL entries.**
  The unsigned manifest is trusted, as on the write path, and checking it would mean replaying the WAL on every reconcile.
  A later admin verify command can detect a manifest changed without a signed entry.
- **`git init` and `git update-ref`.**
  A git process per step, and host git configuration would change the result.
  The files are a few lines each.
- **Packs named by git's checksum.**
  Mapping a manifest pack to a local file would mean reading the index trailer.
- **A conditional GET of the manifest.**
  It saves bandwidth on a manifest of a few kilobytes and adds a second read function.
- **Empty the whole cache directory at startup.**
  A wrong `-cache-dir` would delete unrelated files.
- **Evict least recently used repositories.**
  Needs size accounting and lock coordination, before any measurement shows the need.

## Consequences

- `docs/architecture.md` changes in the implementation:
  the cold-pod sentence says the cache is built from the manifest alone, and the local cache section names the pack files and the startup cleanup.
- `manifest.Decode` refuses manifests that it accepted before, with invalid ref names or OIDs, or with refs that conflict as a directory and a file.
  Released buckets hold no repositories, so nothing breaks.
- No change to the encoding of any stored format.
- New flag `-cache-dir`, with its test.
- Tests:
    - Reconcile from the fake store, with packs built by `git pack-objects` and `git index-pack` and pushed through `wal.Writer`.
      Real git then runs `fsck --full`, `log` and `clone` against the cache.
    - A newer manifest replaces refs, `HEAD` and packs, and deletes loose refs and packs it no longer names.
    - Reconcile deletes `packed-refs.lock`, an `objects/incoming-*` directory and a stray file in `objects/pack/`.
    - A `Read` whose manifest read is older than the cached snapshot writes nothing, and a `Write` after another `Write` reconciles to the newer manifest, not to the one it could have read before the lock.
    - A reconcile that fails after deleting files leaves no snapshot, so a concurrent `Read` that read the older manifest reconciles instead of running `fn`.
    - A pack whose size or hash doesn't match, or whose body fails mid-download through the fake's faults, fails the call and leaves no file under its name.
      The next call succeeds.
    - A pack key outside `repos/<id>/packs/`, or with a path separator or `..`, is refused before any download.
    - `Read` and `Write` refuse a `repoID` with `/` or `..` and create nothing on disk.
    - A same-`seq` manifest with a new version, written while a `Read` waits, ends that `Read` after one reconcile.
    - Many concurrent `Read` and `Write` calls under `-race`, while a writer pushes new manifests.
      Each `fn` sees a cache whose `packed-refs` matches its snapshot, and `git fsck` passes at the end.
    - `serve` deletes `<ulid>.git` entries at startup and keeps other files.
    - `manifest.Decode` refuses ref names that `git check-ref-format` refuses, OIDs that aren't 40 lowercase hex characters, the all-zero OID, and directory/file conflicts such as `refs/heads/a` with `refs/heads/a-1` and `refs/heads/a/b`, checked in a table and a fuzz test against the git binary.
