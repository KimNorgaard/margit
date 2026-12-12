# Push

A push runs `git receive-pack` on the pod's cache, and git's pre-receive hook calls back into the server to commit the push to the bucket.
The push is durable once the manifest CAS lands, before git updates the cache.

## Request path

The advertisement request, `GET /{org}/{repo}/info/refs?service=git-receive-pack`, runs like the fetch advertisement in [fetch.md](fetch.md), with `Write` access.
The diagram starts at the POST, after the route, `Authorize` and `names.Read` checks.

```mermaid
sequenceDiagram
  participant h as smarthttp handler
  participant cache as cache.Cache
  participant git as git receive-pack
  participant hook as margit-store hook
  participant srv as hook.Server
  participant cb as smarthttp commit
  participant push as push.Commit
  participant wal as wal.Writer
  participant bucket as Bucket
  h->>h: spool body to .run/push-*
  h->>cache: Cache.Write(repoID, fn)
  cache->>cache: Lock, reconcile to snap
  cache->>srv: fn: Register(gitDir, commit)
  srv-->>cache: MARGIT_HOOK_SOCKET, MARGIT_PUSH_ID
  cache->>git: receive-pack --stateless-rpc
  git->>git: unpack to quarantine, fsck
  git->>hook: run hooks/pre-receive
  hook->>srv: Request over hook.sock
  srv->>cb: Commit(quarantine, updates)
  cb->>push: Commit
  push->>push: parse, check names, types, connectivity
  push->>wal: Push(repoID, snap, changes, pack)
  Note over wal,bucket: keys under repos/<id>/
  wal->>bucket: Put packs/<ulid>.pack, CreateOnly
  wal->>bucket: Put packs/<ulid>.idx, CreateOnly
  wal->>bucket: Put wal/<seq>-<ulid>, CreateOnly
  wal->>bucket: Put manifest, IfMatch(snap.Version)
  wal-->>push: new Snapshot
  push-->>cb: nil
  cb-->>srv: Response{Exit: 0}
  srv-->>hook: Response{Exit: 0}
  hook-->>git: exit 0
  git->>git: move objects, write loose refs
  git-->>h: report status, streamed to the client
  cache->>cache: done(), forget snap, Unlock
```

- The body is spooled before `Cache.Write` takes the exclusive lock, so a slow client doesn't block fetches.
  It must be `application/x-git-receive-pack-request` without `Content-Encoding`, and may hold 2 GiB.
- `receive-pack` runs with `core.hooksPath=<cache-dir>/.run/hooks`, `receive.unpackLimit=1`, `receive.fsckObjects=true` and `receive.denyDeleteCurrent=ignore`.
  `receive.unpackLimit=1` makes every push with objects arrive as one pack in quarantine.
- `hook.Server` refuses an unknown push ID, a second hook call for one push, and a non-empty quarantine path that isn't a `tmp_objdir-incoming-*` directory directly under `<gitDir>/objects`.
  A push without objects, such as a delete, has no quarantine.
- The `done` function from `Register` waits for a running commit, so `Cache.Write` never releases the lock while a commit reads the quarantine.
- `push.Commit` refuses with `push.ErrRefused` what git would refuse after the hook, because by then the push is durable.
  It checks ref names, a branch at a non-commit with `git cat-file`, and missing objects with `git rev-list`.
- A delete of a ref that doesn't exist is dropped, and a push with nothing left writes nothing.
- Before any upload, `wal.Writer.Push` checks each old OID against the snapshot and returns `wal.ErrStale` on a mismatch, then runs `manifest.Validate` on the next manifest.
- Pack uploads use the request context.
  The entry upload, the CAS and the read-back share `wal.CommitTimeout`, one minute, and each request gets 10 seconds.
- Uploads aren't retried.
  A failed push leaves its uploads in the bucket, and GC isn't implemented yet.
- After `receive-pack` exits, `Cache.Write` forgets the snapshot, so the next request reconciles the cache from the manifest.

The hook's exit code and message come from the commit result:

| Result | Exit | Message to the client |
|---|---|---|
| nil | 0 | none |
| `push.ErrRefused` | 1 | `margit: ` and the refusal |
| `wal.ErrStale`, `wal.ErrConflict` | 1 | the repository changed, so fetch and push again |
| `wal.ErrUnknownOutcome` | 1 | the push may have succeeded, so fetch to check, and the error is logged |
| any other error | 1 | the push failed, and the error is logged |

## Manifest CAS outcomes

`wal.Writer.commit` resolves a failed manifest `Put` by reading the manifest back and looking for its own entry key in `Manifest.entries`.

```mermaid
flowchart TD
  put["Put manifest<br/>IfMatch(snap.Version)"] -->|ok| done["return new Snapshot"]
  put -->|"ErrPreconditionFailed or<br/>ErrUnknownOutcome"| rb["readBack: manifest.Read,<br/>retried until the deadline"]
  put -->|"other error"| fail["error, or wal.ErrUnknownOutcome<br/>after a resend"]
  rb -->|"reads fail until the deadline"| unk["wal.ErrUnknownOutcome"]
  rb --> own{"entries hold<br/>own entry key?"}
  own -->|yes| back["return read-back Snapshot"]
  own -->|no| same{"version is<br/>snap.Version?"}
  same -->|"yes, fewer than 3 resends"| put
  same -->|"yes, 3 resends sent"| unk
  same -->|no| other{"seq is snap.seq, or another<br/>entry at snap.seq + 1?"}
  other -->|yes| conflict["wal.ErrConflict"]
  other -->|no| unk
```

- A changed version means `IfMatch(snap.Version)` can never succeed, because writer tokens make manifest versions unique.
- The read-back snapshot can be past `snap.seq + 1`, when later pushes landed on top of this one.
- `wal.ErrUnknownOutcome` is returned only after a CAS was sent.
  Every earlier error means the push didn't commit.
- A read-back that finds `manifest.ErrSchemaVersion` returns `wal.ErrUnknownOutcome` at once.
- A push that loses the CAS isn't retried on the newer manifest, and the client pushes again.

## Related

- [ADR 0010](../adr/0010-wal-write-path.md) and [ADR 0019](../adr/0019-push.md).
- [architecture.md, write path](../architecture.md#write-path) and [storage invariants](../architecture.md#storage-invariants).
- [prior-art.md, a 412 does not mean you lost](../prior-art.md#a-412-does-not-mean-you-lost).
