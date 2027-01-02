# Storage engine and commit protocol

Object stores do not provide multi-object transactions or POSIX file locks.
They provide one atomic primitive: a conditional `PUT` that succeeds only if an object does not exist (`If-None-Match: *`) or still matches the exact version a writer read (`If-Match: <etag>` on S3, or generation preconditions on GCS).

margit builds a linearizable Git server on top of that single primitive.
Each repository has one mutable pointer object, its **manifest**, which lists every ref, the default branch, visibility, branch policy, live Git pack files, and recent write-ahead log (WAL) entries.
Every other repository object is written once under a fresh key containing a ULID and is never overwritten.

## Names, organizations, and repository IDs

Repositories are addressed as `<org>/<repo>`, with two levels and no personal user namespaces.
Only a host administrator creates organizations, and repositories must be created explicitly through the Storage API or CLI before anyone pushes to them.

A repository name is a pointer stored at `names/<org>/<repo>`.
All repository data lives under `repos/<id>/`, keyed by an immutable 26-character ULID.
During repository creation, `margit-store` writes the initial manifest and signed `CreateRepository` WAL entry first, and writes the name claim last with `If-None-Match: *`.
Because the name claim appears last, readers never observe a half-created repository, and two concurrent creations of the same name cannot both succeed.

## Bucket layout

| Prefix | Contents |
|---|---|
| `orgs/`, `names/` | Organization records and create-only claims mapping `<org>/<repo>` to a repository ULID |
| `repos/<id>/manifest` | The single mutable state object for repository `<id>`, updated only via compare-and-swap (CAS) |
| `repos/<id>/packs/` | Immutable Git `.pack` and `.idx` files |
| `repos/<id>/wal/` | Dual-signed protobuf WAL entries recording every ref update, setting change, approval, check, and merge |
| `repos/<id>/checkpoints/` | Immutable rollups of older WAL entry descriptors so the manifest stays below 2 MiB |
| `repos/<id>/review-nodes/`, `review-observations/` | Persistent tree nodes for registered pull requests, approvals, and checks, plus daily GC observations |
| `auth/` | Public signing keys, key revocation endorsements, token revocations, canonical account directory, SSH signer keys, and the SSH login registry |
| `sessions/<id>/` | MAC-protected browser session records and create-only logout markers |
| `audit/` | Dual-signed host-level audit events |
| `events/`, `maintenance/` | Per-repository webhook cursors and the two coordination leases |
| `compat/statuses/` | Optional unsigned Gitea commit statuses for display |
| `probe/` | Temporary keys used by the startup conditional-write probe |

[Spec 3, Bucket layout](../spec/03-bucket-layout.md) lists every key pattern and its precondition rule.

### SSH login registry

`internal/sshlogin.Reader` fetches and verifies [`auth/ssh-login-keys`](../spec/03-bucket-layout.md#411-ssh-login-keys) on every read.
It pins the first verified epoch and remembers the highest verified generation per pod.
Replies can arrive out of order, so the reader checks each generation against the highest it knew before sending that request.
A missing or invalid registry, a changed epoch or a lower generation disables the reader until restart after repair.

With SSH enabled, the pod checks the registry in the background at startup.
Until the first verified epoch, the listener refuses connections and the login pages are unavailable.
A transient failure delays the next attempt by a minute.
Neither this wait nor a disabled reader affects HTTP Git or readiness.

Authentication, commands, browser requests and revocation each have one slot.
A caller waits at most 30 seconds in all, but the worker holds its slot through verification because another signing key read can block it past that deadline.

The registry is one signed bucket object, independent of PostgreSQL.
`internal/sshlogin.Writer` creates it once with explicit confirmation and can sign it again before signing key retirement.
It records a new audit event before each conditional write and checks the full proposal after a lost reply or a failed precondition.
Initialization writes once.
Re-signing retries from the latest verified registry within 30 seconds, so it preserves concurrent revocations.
For owner additions, renewals and revocations, the writer checks the confirmed epoch and key against each fresh read.
It calls back to check authority before recording the attempt and again before the conditional write.
A stale confirmation cannot overwrite a concurrent change to that key.
After a lost reply, the complete key entry and its event ID can confirm any attempt even if another key has changed.

The writer also supports operator revocation and exemption.
Revocation leaves a permanent tombstone, and exemption excludes it only from the owner's total.
After a lost reply the writer stops if the requested state is already in effect and refuses to overwrite a concurrent renewal.
The [audit API](../spec/13-storage-api.md#10-audit-log) can show a proposed registry change to a host administrator.
A signed `SSHLoginKeysChanged` event cannot prove that the write succeeded.
Operators use [`margit-store ssh-login-keys init`](../how-to/authentication.md#ssh-login-registry), [`revoke` and `exempt`](../how-to/authentication.md#revoke-an-ssh-login-key) and [`sign`](../how-to/keys-and-secrets.md#rotate-signing-keys-without-downtime).

`sshlogin.PlanRestore` combines a verified backup with [independent audit evidence](../spec/03-bucket-layout.md#4111-planning-a-restore).
It clears grants and keeps attempted revocations and new fingerprints as tombstones, even if the original writes lost a race.
The [offline restore command](../how-to/recovery.md#restore-the-ssh-login-registry) authenticates the backup by its external digest because the old signing keys may be compromised.
It verifies the retained events and signs the replacement with current keys under a fresh epoch.
A verified live registry can expose incomplete evidence but supplies no keys to the plan.
The writer sends one conditional write and checks the full proposal after a lost reply.

## How a push commits

margit does not reimplement Git pack negotiation or object graph traversal in Go.
Instead, `margit-store` runs the real `git upload-pack` and `git receive-pack` binaries, confined inside a Linux Landlock and seccomp sandbox (`margit-store git-sandbox`) with a clean environment.
Smart HTTP uses `--stateless-rpc`.
[Git over SSH](../spec/15-git-ssh.md#6-pushes) keeps one process from advertisement through transfer.
If the manifest changed before the hook, SSH refuses the push even for disjoint refs.
After that check both transports use the same commit protocol.

During a push, `git receive-pack` unpacks incoming objects into a temporary quarantine directory and invokes margit's `pre-receive` hook before updating any local ref.
The hook communicates back to `margit-store` over a local Unix socket so bucket credentials and signing keys never enter the `git` child process:

```mermaid
sequenceDiagram
    participant Client as git client
    participant Store as margit-store
    participant Git as sandboxed git receive-pack
    participant Bucket as Object store

    Client->>Store: POST /org/repo.git/git-receive-pack
    Store->>Store: Spool body, take repo lock, reconcile cache
    Store->>Git: Pipe pack stream (objects quarantined)
    Git->>Store: pre-receive callback over Unix socket
    Store->>Store: Authorize push, check connectivity and ref policy
    Store->>Bucket: PUT pack, PUT idx, PUT signed WAL entry (fresh ULIDs)
    Store->>Bucket: Conditional PUT repos/<id>/manifest (If-Match)
    alt CAS succeeds
        Bucket-->>Store: 200 OK
        Store-->>Git: Exit 0
        Git-->>Client: Report refs updated
    else Disjoint ref conflict
        Bucket-->>Store: 412 Precondition Failed
        Store->>Bucket: Read newer manifest, re-verify, upload new entry, retry CAS
    else Conflicting ref or policy failure
        Store-->>Git: Exit 1
        Git->>Git: Discard quarantine directory
        Git-->>Client: Reject push
    end
```

Several properties fall out of committing inside `pre-receive`:

- **Atomic multi-ref pushes:** all ref updates in a push land in one WAL entry and one manifest CAS, so they succeed or fail together whether or not the client passed `--atomic`.
- **Disjoint conflict retries:** if two writers push to different branches at the same time, the writer whose CAS got HTTP `412` reads the winning manifest, [checks the push against that manifest](../spec/05-wal.md#61-retrying-on-the-newer-manifest), signs a fresh WAL entry at `seq + 1`, and retries up to five times within 10 seconds without forcing the client to push its pack again.
- **Lost replies:** if a manifest CAS times out or returns `5xx`, the writer cannot tell whether its write landed.
  It reads the manifest back and checks whether the head entry carries the unique ULID key it uploaded, resolving the outcome before replying to the client.
- **Clean local cache on rejection:** when a push fails, the hook exits `1` and `git receive-pack` deletes its quarantine directory, so unaccepted objects never pollute the pod's cache.

Admission runs once per push.
The push code can also supply a [final write check](../adr/0147-checked-write-access.md#final-write-check) to the WAL writer.
Neither Smart HTTP nor SSH supplies it, so the built-in authorizer makes no extra check after upload.

[Spec 5, The write-ahead log and commit protocol](../spec/05-wal.md) defines the commit rules and time bounds in full.

For a [signed push](identity-and-policy.md#push-certificates), storage records the signing key fingerprint and SSH signature format alongside the actor's account in the [WAL](../spec/04-formats.md#43-push-and-refupdate).
It discards the certificate, so readers can verify storage's verdict even after a key removal but cannot check the client's signature again.
Unsigned pushes and merges have no certificate record.

## Disposable local cache

Each `margit-store` pod maintains bare repositories under `-cache-dir` (default `/var/lib/margit/repos`).
On startup, the pod wipes the cache directory because an earlier crash could have left files half-written.

Before running `git` for a fetch, push, or Storage API browse request, the pod reconciles its cached repository with the current manifest: it downloads any missing pack and index files, verifies their byte length and SHA-384 digest, deletes unreferenced files, and writes the manifest's exact refs and `HEAD`.
Every manifest read passes through `wal.Guard`, which verifies that the manifest's sequence number never moves backward on that pod and that the manifest's refs, visibility, default branch, review state, and ref policy match the SHA-384 state hashes signed inside the head WAL entry.

Each SSH command downloads a private copy under `-cache-dir/.run` and removes it after Git and the hook finish.
A slow client preparing a push holds the push slot and repository turn, but leaves the shared cache available to readers.

Within the shared cache, a per-repository reader/writer lock keeps files stable while `git` runs:

- Concurrent fetches and browse calls share the read lock, and fetches queued behind a push share a single reconciliation pass once the push finishes.
- Pushes and cache reconciliations take the exclusive lock.
  When an exclusive waiter is queued, `margit-store` tightens write deadlines on slow clone streams so a stalled reader cannot block pushes indefinitely.
- When `-cache-max-bytes` is configured, least-recently-used repositories that are not currently locked are evicted to make room for new downloads.
- Once an hour, a background checker re-hashes cached pack files against the manifest to catch silent local disk corruption.

## Compaction, retention, and garbage collection

Every push that carries objects uploads a new pack and appends a WAL entry descriptor to the manifest.
Left unchecked, manifests would hit their 2 MiB size cap and cold pods would have to fetch thousands of tiny packs.

Any pod can perform repository maintenance; a cooperative lease object (`maintenance/lease`) selects one active pod at a time to avoid duplicate work:

- **Compaction** triggers when a repository accumulates 16 or more packs or 256 or more unfolded WAL entries.
  It uses geometric repacking, merging small packs into one combined pack while leaving large base packs untouched until smaller packs reach half their size (capped at 4 GiB per merge to stay under S3's 5 GiB single-`PUT` limit).
  In the same step, it folds older WAL entry descriptors (at least `2 * CommitTimeout` old, so in-flight writers can still read back their keys) into an immutable checkpoint object, then publishes the compacted state via manifest CAS.
  Compaction never deletes objects and never drops unreachable Git commits.
- **Garbage collection (GC)** runs hourly and deletes unreferenced packs, orphan uploads from aborted pushes, startup probe objects, and expired browser sessions only after they are older than the **7-day retention window**.
  Because compaction checkpoints and replaced packs must both age past 7 days before deletion, recent manifests remain restorable from bucket versioning or backups.
  Committed WAL entries and host audit events are never deleted.

## Event delivery

When `-webhooks` is configured, the pod that commits a push immediately attempts to deliver matching webhook events without delaying the `git push` response.
Independently, the pod holding `events/lease` sweeps repositories every 10 seconds, compares each repository's WAL against `events/cursors/<repo-id>`, and queues any undelivered events.

Each configured webhook gets its own delivery queue so a slow or failing receiver never blocks other endpoints.
Cursors advance monotonically via conditional writes, giving per-repository ordered, at-least-once delivery.

## Assurance and verification

Because bugs in the commit protocol or garbage collector can lose data, the storage layer is checked by several overlapping mechanisms:

- **TLA+ formal model and conformance checks:** `model/` models concurrent pushes, lost replies, compaction, GC, cache reads, and review operations, and CI verifies recorded execution histories from the Go implementation against the model.
- **Startup CAS probe:** before serving traffic, every pod runs 28 conditional-write checks, including four-way concurrent write races, against `probe/<id>` keys and exits if the backend violates conditional-write semantics.
- **Crash failpoints:** end-to-end tests kill storage processes between individual object uploads and CAS steps to verify that readers never observe partial state and restarted pods recover cleanly.
- **Traceability matrix:** `just trace` verifies in CI that every normative `MUST` in `docs/spec/` and every claim in the storage invariants below maps to implementation code and a failing test in `docs/traceability/`.

### Storage invariants

These invariants come from bugs in the walgit and objgit implementations, and from a design review.
See [prior art](https://github.com/KimNorgaard/margit/blob/main/docs/prior-art.md#lessons-from-open-issues-and-prs).

- Every uploaded object gets a fresh ULID in its key, and keys are never overwritten or reused.
  Endorsements and browser logout markers have fixed keys so readers find them by GET, written once and never overwritten.
  The manifest records each object's hash and size, and readers verify both.
- Readers verify both signatures of a WAL entry, an audit event or an endorsement before they decode it.
  A signature by a revoked key counts only for a message an endorsement lists ([ADR 0031](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0031-signing-key-revocation.md)).
  The entry's repository ID and sequence number must match its key, because the manifest that names the key isn't signed ([ADR 0012](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0012-signing.md)).
- A timeout or 5xx on a conditional write means the outcome is unknown.
  The writer reads the manifest back and looks for its own entry's key.
  The key holds a fresh ULID, so it is the entry's writer token.
  The entry upload, the CAS and the read-back finish within `wal.CommitTimeout`.
  No writer sends a commit point, a manifest CAS or a name claim, more than `wal.MaxCommitDelay` (1 day) after its first upload, so an orphan GC judged old never becomes live ([ADR 0029](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0029-compaction-and-gc.md)).
  The writer measures the delay on its monotonic and its wall clock and refuses when either passes the bound, because the monotonic clock stops during a VM suspend.
  Compaction folds only entries it saw in a manifest at least twice `wal.CommitTimeout` earlier, so the key is still in the manifest during the read-back ([ADR 0010](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0010-wal-write-path.md)).
  SDK retries are disabled on conditional writes.
- Readers never discover packs, WAL entries or checkpoints by LIST.
  LIST is used only to enumerate repositories and names, to read the audit log under `audit/`, by GC, and by `margit-store key revoke`.
  `key revoke` lists `repos/<id>/wal/` only for each entry's `LastModified`, and finds the entries through the manifest and its checkpoints ([ADR 0031](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0031-signing-key-revocation.md)).
  An audit event depends on no object but its signing keys, so listing `audit/` can't expose a partial write.
- Uploads finish in order: pack data, its index, any review index nodes, the WAL entry, then the manifest CAS.
- A failed CAS never deletes anything.
- Every mutation of a contended object (manifest, signing key set, SSH login registry, token revocations, leases, cursors, organizations, name claims, Gitea commit statuses) is a conditional write.
  Contended objects are never deleted, apart from the manifest of an unnamed repository, which GC deletes with the rest of the repository after the retention window.
  No writer reaches a repository except through a name claim, and creation sends its claim within `wal.MaxCommitDelay`.
  A lease is released by a conditional write that marks it free.
- A lease holds no expiry time, because pod clocks disagree.
  A pod takes over a held lease only after it has seen one version for 30 seconds on its own monotonic clock.
  A holder works only until 20 seconds after it sent its last write that landed, so it stops before anyone can take over ([ADR 0024](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0024-webhooks.md)).
- No code checks a version and then acts on it in a separate request.
- At startup, a pod probes the store for conditional-write support and refuses to start if the probe fails ([ADR 0007](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0007-cas-probe.md)).
  The probe includes three races of four concurrent writers, and each must have exactly one winner, whose write the pod reads back ([ADR 0062](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0062-probe-concurrent-writers.md), [ADR 0063](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0063-missing-buckets-and-probe-gaps.md)).
  The probe rewrites each of its own `probe/<id>` objects once, the only exception to the rule that keys are never overwritten.
  Each pod start uses new random ids, and GC deletes old probe objects, although writers of one probe contend for some of them.
- WAL entries, attestations and events are typed protobuf messages, and consumers skip types they don't know.
  The manifest, checkpoints, endorsements, the signing key set, the SSH login registry, the token revocations, organizations, name claims, leases, cursors, Gitea commit statuses and the admission contract carry schema versions.
  The manifest also carries a SHA-384 of its own bytes, and every reader refuses one that doesn't match ([ADR 0060](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0060-corrupt-metadata.md)).
  Encoding and decoding refuse a manifest of schema version 1 or 2 that has review state, which needs version 3, 4 or 5 ([ADR 0087](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0087-review-storage.md)).
  They also refuse a version 3 manifest whose review state is missing or invalid, and a rewrite stays at version 3 unless the writer sets a ref policy or registers an automatic version.
  They refuse a ref policy in schema versions 1 to 3, because it needs version 4 or 5 ([ADR 0093](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0093-ref-policy.md)).
  They also refuse a version 4 manifest whose ref policy is missing or invalid, and a rewrite keeps the policy and stays at version 4 unless the writer registers an automatic version.
  A version 5 manifest needs valid review state and can have a ref policy, and a rewrite stays version 5 and keeps both ([ADR 0114](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0114-version-five-review-hash.md)).
  A pod that reads a manifest or name claim schema version it doesn't know refuses to serve that repository.
  Organization and repository IDs are ULIDs, and decoders refuse any other value, because the IDs become part of object keys ([ADR 0013](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0013-orgs-and-repositories.md)).
  A pod that reads a key set schema version it doesn't know refuses to start.
  A pod that reads a revocations schema version it doesn't know refuses every token.
- The signing key set at `auth/signing-keys` only grows.
  A rewrite keeps every key and field, including those the writer doesn't know ([ADR 0012](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0012-signing.md)).
  New features add types and don't change existing ones.
- The token revocations at `auth/revocations` only grow, except that a writer drops entries older than 367 days, whose tokens have all expired.
  A subject's revocation time only moves forward ([ADR 0022](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0022-access-tokens.md)).
- The manifest holds only refs git can hold.
  Encoding and decoding refuse a name that fails `git check-ref-format`, an OID that isn't a non-zero SHA-1 in lowercase hex, and a ref whose name is a directory of another ref's name ([ADR 0016](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0016-local-cache.md)).
  A push that would break this fails before it uploads anything.
- HEAD and the default branch come from the manifest.
  The cache rewrites its copy whenever it reads a new manifest version, before any git process runs against that version.
- Each WAL entry signs the hash of the refs, default branch and visibility its manifest holds after the entry commits ([ADR 0052](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0052-signed-state-hash.md)).
  If the manifest has review state, the entry signs its hash too ([ADR 0089](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0089-review-index.md)).
  If the manifest has a ref policy, the entry signs its hash as well ([ADR 0093](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0093-ref-policy.md)).
  A pod reads every manifest it serves, authorizes on or commits on top of through `wal.Guard`.
  The guard refuses a manifest whose `seq` is below the highest the pod accepted or committed before the read, or whose state differs from the hash in the entry at its `seq`.
  It also refuses a manifest whose review state, or its absence, doesn't match the review hash in that entry ([ADR 0089](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0089-review-index.md)).
  It refuses a manifest whose ref policy, or its absence, doesn't match the ref policy hash in that entry too ([ADR 0093](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0093-ref-policy.md)).
  The cache serves its copy only at or above that `seq`.
  `Manifest.seq` never goes down, and compaction never changes the state.
- The live account directory at `auth/accounts` is usable only after its signed generation and audit intent match the independent archive and its history connects to the pinned epoch start.
