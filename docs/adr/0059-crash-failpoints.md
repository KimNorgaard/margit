# 0059. Crash failpoints

- Status: accepted
- Date: 2026-12-15
- Feature: Crash failpoints (phase 2), [#448](https://github.com/KimNorgaard/margit/issues/448)

## Context

The [storage audit](../storage-audit.md#consistency-and-durability) asks for a kill between every step of a push, a compaction and a GC run, and between each step and the cache update.
The crash tests in `internal/wal` and `internal/compact` make a store call fail inside the test process.
The goroutines, the memory and the local cache survive, and no process restarts.
The bucket changes only through store requests, so the fault proxy ([ADR 0005](0005-fault-proxy.md)) can stop a process around each one.
The proxy can't see steps that touch only the local disk.

## Decision

A test stops a real process at a named point, kills it with SIGKILL, checks the bucket and a second pod, and restarts it.

### Points at store requests

The proxy holds the request, and the test kills the process while it waits.
This needs no change to product code.

- `Delay` holds a request before it is forwarded, and drops it when the client is gone.
  The store never sees the request.
- `DelayReply` holds the reply after the store applied the request.
- `faultproxy.Rule` gains `Held func()`, which the proxy calls when one of these two starts to hold.
  It tells the test when to kill.
  It may also block while the test commits another push, which forces a retry on a newer manifest.

Each write is killed at both positions.
Each read is killed while its reply is held.

| Path | Requests |
|---|---|
| Push | pack, index, entry, manifest CAS, read-back, resent CAS, and the entry and CAS of a retry on a newer manifest |
| Compaction | first manifest read, pack and index download, pack, index, checkpoint, manifest CAS, read-back, resent CAS, and the CAS of a merge onto a newer manifest |
| GC | each kind of LIST, claim read, manifest read, checkpoint read, and the first, a middle and the last DELETE, for a named and for an unnamed repository |
| Cache | manifest read, read of the entry at its `seq`, pack download, index download |

### Points on the local disk

New package `internal/failpoint` has one function, `Hit(name string)`.

- Under the existing `e2e` build tag, `Hit` compares `name` with the environment variable `MARGIT_FAILPOINT`.
  On a match, it creates the file that `MARGIT_FAILPOINT_HELD` names and blocks.
  The test waits for the file and then kills the process.
- In every other build, `Hit` tests a constant that is false, so the compiler removes the call.
  A prototype's binary held neither the call nor the variable name.

| Name | Where |
|---|---|
| `cache-pruned` | `cache.reconcile`, after it deletes what the manifest doesn't name |
| `cache-rename-<file>` | `cache.writeFile`, between the temporary file and its rename, for a pack, an index, `config`, `packed-refs` and `HEAD` |
| `cache-written` | `cache.reconcile`, after the last file and before it keeps the snapshot |
| `push-committed` | `smarthttp`, after the commit and before the hook gets its reply |
| `push-received` | `smarthttp`, after `receive-pack` exits and before the cache forgets its snapshot |

`reconcile` writes `config`, `packed-refs` and `HEAD` in a fixed order instead of map order, so a point always leaves the same files.

### Processes

The tests are in `cmd/margit-store` and start the test binary again as a child process, as they already do for the Git hook.

- For a push and a fetch, the child runs `margit-store serve`.
- For a compaction and a GC run, the child calls `Compact` or `GC.Run` once and exits.
  `serve` folds no entry in its first two minutes, and GC deletes nothing younger than 7 days.
  The child passes the fold bound and a clock 8 days ahead.
- The test holds the maintenance lease itself.
  Otherwise the first sweep of a `serve` process could send the request a rule waits for, or compact the repository under test.
- git runs in its own process groups and outlives a killed `margit-store`.
  A container exit kills them all, so the test stops the child, finds its descendants, and kills those too.

### Checks after a kill

1. The manifest is the one the point implies, the old one before the store applied the CAS and the new one after it.
   The entries on the checkpoint chain and in the manifest have the `seq` values from 1 to the manifest's, each once, and every acknowledged push is among them.
1. Every live pack, every entry and every checkpoint on the chain exists and matches its size and SHA-384.
   Packs that a checkpoint lists as replaced may be gone, because GC deletes them.
1. A second pod that ran throughout serves a clone at that state, and `git fsck --full` passes on it.
1. The child restarts on the same cache directory, serves the same state, and accepts a push.
   `serve` deletes the cache at startup, so this shows that the cleanup removes every partial state.
1. A new `cache.Cache` on a copy of the killed process's cache directory, without the cleanup, reconciles to the same state, and `git fsck --full` passes.
   This shows that reconcile doesn't trust a partial file either.
1. A compaction or GC run that is started again finishes.
   After GC, the bucket holds the same keys as after a run that wasn't killed.

### History

`faultproxy.Request` gains the start and end time and the ETag of the reply.
Each process gets its own proxy, so a log belongs to one process, and the test merges the logs by time.
A failed test writes the merged log as JSON to its artifact directory.
A later change can check these logs against the model ([ADR 0056](0056-formal-model.md#conformance)).

### Where it runs

- `just e2e` runs the tests, so CI runs them against versitygw.
  `backends.yml` runs them against SeaweedFS and RustFS, but only for changes to the paths it lists, such as `internal/objectstore`.
- A new test in `internal/gc` fails every store call from the nth DELETE on, against the fake store, so `just race` covers a stopped GC run too.
  GC continues after a single failed DELETE, so one failure isn't enough.
- The proxy speaks only S3.
  Against GCS, only the points on the local disk can run, by hand.

### What it leaves out

- A CAS that the store applies after its writer died.
  The model covers late delivery.
- A node crash that loses unsynced disk writes.
  `serve` deletes the cache and its run directory at startup.
- The checkpoint reads of a compaction that finds another compaction's checkpoint on read-back.
  They follow no new write, so the bucket is in a state that another point covers.
- Deletes of old probe objects, repository creation, the maintenance lease, webhooks and the audit log.

## Alternatives

- **`Hit` at every step.**
  It puts about 25 calls in the commit, compaction and GC code, and it can't record what the store did.
- **`pingcap/failpoint` or `gofail`.**
  Both rewrite the source or use a compiler wrapper to turn points on.
  They add a dependency for what is one function here.
- **A hook variable that tests set.**
  It stays in release builds, and a test can't set it in another process.
- **A separate `failpoint` build tag.**
  It needs its own CI job and lint run.
  Release builds already leave out `e2e`.
- **SIGKILL at random times.**
  A failure would be hard to repeat, and nothing shows which steps were hit.

## Consequences

- Cache and push code gains calls to `failpoint.Hit`.
- Cache, corruption and recovery tests of the audit can use the same harness.
- `just e2e` takes longer.
  The time is unverified, and the implementation reports it.
- No storage format, protocol, flag or API changes, and nothing is breaking.
- A crash that shows a partial state or loses an acknowledged push becomes an issue of high severity or above before it is fixed.
- Tests:
    - Every point in the tables is killed once, and a test fails if its point was never reached.
    - `failpoint` blocks at the named point only.
    - A build without the `e2e` tag doesn't contain `MARGIT_FAILPOINT`.
    - The proxy calls `Held` once per held request, and logs times and ETags.
