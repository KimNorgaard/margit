# Architecture

margit is a Git server that stores repositories in object storage (S3, GCS or compatible).
It has two deployable parts:

- **Storage**: Git over Smart HTTP and SSH, backed by a per-repository WAL in the bucket.
  It includes authentication and policy.
  No database server to operate.
- **Forge** (optional): pull requests, review and the web UI.
  Built from the storage event stream.

Policy (authorization, ref rules, attestations) runs inside the storage pods, because admission needs the pushed objects while they are still in git's quarantine.
It is a separate package behind interfaces, and it is configured, not deployed.
OpenFGA is the only external service policy talks to.

Every part exposes an API, and a `gh`-style CLI covers all of them.
Server components and the CLI are written in Go.
The web UI talks only to the public APIs (see [ui.md](ui.md)).

## Goals

- Stateless storage pods with no shared filesystem and no database.
- Git reads and writes keep working when the forge or its database is down.
- Ref rules (protected branches, required signatures, required approvals and status checks) enforced on the write path without a database.
- Relationship-based authorization (ReBAC) for users, teams and repositories.
- Signed commits and signed, attributable ref updates.
- Every UI action is available through an API and the CLI.

## Non-goals

- Feature parity with GitHub, GitLab or Gitea.
- A built-in ReBAC engine.
  margit uses OpenFGA.
- Exactly-once event delivery.
  Events are at-least-once with stable IDs.
- Repositories larger than a pod's local disk.
- Object stores without conditional writes.

## Components

```mermaid
flowchart TB
    client[git client / Flux / Tekton]
    cli[margit CLI]
    ui[Web UI]

    subgraph forge[Forge - optional]
        fapi[Forge API]
        proj[WAL projector]
        pg[(Postgres)]
    end

    subgraph storage[Storage pods]
        git[Smart HTTP / SSH + Storage API]
        pol[Policy package]
        events[Event bridge]
    end

    rebac[(OpenFGA)]
    bucket[(Object storage<br/>manifests, WAL entries, packs)]

    client -->|Smart HTTP, SSH| git
    cli --> git
    cli --> fapi
    ui --> fapi
    fapi -->|merge, browse, compare| git
    proj -->|read WAL via Storage API| git
    proj --> pg
    fapi --> pg
    git --> pol
    pol --> rebac
    git --> bucket
    events --> bucket
    events -->|webhooks| client
```

## Storage

margit owns the transports, authentication, policy, the WAL and the bucket.
Pack work is delegated to the `git` binary.
margit runs `git upload-pack` and `git receive-pack` as child processes and pipes the protocol stream through them.
Gitaly, Gitea and Forgejo split the work the same way.

- git does pack negotiation, delta compression, bitmaps, protocol v2, `index-pack` and connectivity checks.
  Reimplementing these is where walgit's and objgit's own implementations went wrong ([prior art](prior-art.md#check-connectivity-on-every-push)).
- margit installs one hook, `pre-receive`.
  It runs the `margit-store` binary in hook mode and calls back to the parent server over a Unix socket, so all push logic lives in the server process.
- git runs with an environment built from scratch, so it never sees the store credentials, and in its own process group, so a canceled request, or git exiting, kills every git process it started ([ADR 0017](adr/0017-clone-and-fetch.md)).
- Every git process starts through `margit-store git-sandbox`, which sets rlimits, a seccomp filter and a Landlock domain that confines git to its own repository directory ([ADR 0049](adr/0049-git-sandbox.md)).
  A pod that can't apply the sandbox refuses to start.
- The server opens files git wrote as untrusted.
  It opens them through `os.Root` and refuses symlinks and anything but regular files.
- The cost is one process per Git request and a `git` dependency in the container image.

### Transports

| Transport | Phase | How it works |
|---|---|---|
| Smart HTTP | 1 | `net/http` handlers run `git upload-pack` and `git receive-pack` with `--stateless-rpc` |
| SSH | 4 | `golang.org/x/crypto/ssh` server runs the same commands over the session channel |

Both transports run the same git commands and the same hooks.
Adding SSH means adding a listener and SSH key authentication, and the push path doesn't change.
For SSH:

- All pods share one host key, loaded from a Kubernetes Secret, so clients never see a host-key change.
- On pod termination, the server stops accepting new connections and lets running sessions finish within the termination grace period.

### Bucket layout

```text
names/<org>/<repo>              name claim → repository ID
orgs/<org>/org                  organization metadata
repos/<id>/manifest             current state, rewritten by CAS
repos/<id>/wal/<seq>-<ulid>     one signed WAL entry per object
repos/<id>/packs/<ulid>.pack    pack data
repos/<id>/packs/<ulid>.idx     pack index
repos/<id>/checkpoints/<ulid>   folded entries and replaced packs
audit/<ulid>                    host-level audit events
auth/signing-keys               public signing keys
auth/revocations                revoked token IDs and subjects
auth/endorsements/<key>/<scope> messages a revoked signing key signed that still count
auth/                           SSH keys
events/lease                    event bridge lease
maintenance/lease               compaction lease
events/cursors/<repo-id>        webhook progress per repository
probe/<id>                      startup CAS probe, four per pod start
```

- The manifest holds the sequence number, full ref state, repository metadata (visibility, default branch, description), the live pack set, descriptors of the WAL entries above the latest checkpoint, and tombstones.
  It holds descriptors only (key, size, SHA-384 hash), never entry bodies or signatures, so it stays small.
  The formats are in [ADR 0008](adr/0008-protobuf-formats.md).
- `<seq>` in a WAL key is zero-padded to 20 digits, so LIST returns entries in sequence order.
  A pack's data and index share one ULID.
- A WAL entry is typed.
  A push entry records the per-ref old and new OIDs, the pack it added (if any), the pusher and the push certificate (if any).
  Other types cover attestations and repository admin actions.
- Every WAL entry is signed by the pod.
  The WAL doubles as the repository's audit log.
  See [signing keys](#signing-keys).
- A checkpoint holds the descriptors of the entries it folds and of the packs its compaction replaced, and points at the previous checkpoint ([ADR 0029](adr/0029-compaction-and-gc.md)).
  The manifest names the latest checkpoint, and walking the chain reaches every committed entry.

### Write path

```mermaid
sequenceDiagram
    participant C as git client
    participant G as git receive-pack
    participant S as margit (pre-receive)
    participant B as Bucket

    C->>G: push (ref updates, pack)
    G->>S: pre-receive (all ref updates, objects in quarantine)
    S->>B: GET manifest (snapshot)
    S->>S: admission, then check old OIDs
    S->>B: PUT packs/<ulid>.pack, then .idx
    S->>B: PUT wal/<seq>-<ulid> (signed entry)
    S->>B: CAS manifest
    alt CAS ok
        S->>S: nudge the event bridge
        S-->>G: exit 0
        G->>G: migrate objects, update local refs
        G-->>C: ok
    else CAS conflict or deny
        S-->>G: exit 1
        G->>G: discard quarantine
        G-->>C: reject (reason)
    end
```

All of the push logic runs in `pre-receive`, while the pushed objects are still in git's quarantine:

1. Run admission on the ref updates (see [policy](#policy)).
   It runs before any check that reads the manifest or the objects, so a refused client learns nothing about which refs exist ([ADR 0020](adr/0020-authn-authz-admission.md)).
1. Refuse every update that git would refuse after `pre-receive`, because by then the push is durable ([ADR 0019](adr/0019-push.md)).
   That covers names git can't store as loose refs, non-commit objects on branches, pushes from shallow clones and directory/file conflicts in the order git applies them.
   An `--atomic` push is one ref transaction in git, so it can't name both a ref and a ref under it.
1. Read the manifest and check that every pushed ref's old OID matches it.
   A push that updates several refs becomes one WAL entry and one CAS, so it succeeds or fails as a whole, with or without `--atomic`.
1. Upload the pack data, then its index, then the signed WAL entry.
   None of them is visible until the manifest names them.
   A push that adds no objects (a delete, or a new ref at an existing commit) uploads only the WAL entry.
1. Refuse the push if the manifest it would write, with its pack and entry, encodes to more than 2 MiB and is larger than the current one ([ADR 0050](adr/0050-read-and-request-limits.md)).
   The check runs again before each retry below, and a push that shrinks a manifest above the cap still commits.
1. CAS the manifest.
   If it wins, the push is durable and `pre-receive` exits 0.
   If another write won and the push's refs don't overlap it, the push commits again on the newer manifest, with a new entry and the pack it already uploaded ([ADR 0043](adr/0043-disjoint-cas-retry.md)).
   The retry rechecks the old OIDs, the visibility and the ref names, and runs at most 5 times within the same `wal.CommitTimeout`.
   If the push still loses, `pre-receive` exits 1, and git discards the quarantine, so rejected objects never reach the local cache.
1. After the CAS wins, the server nudges the event bridge in process.
   The nudge never blocks and can never fail the push.
   A `post-receive` hook would add a process and a socket round trip and still guarantee nothing, because the sweep is what makes delivery reliable ([ADR 0024](adr/0024-webhooks.md)).

A push is never acknowledged before its WAL entry is published.

The hook runs `margit-store hook pre-receive`, which calls the server over a Unix socket in `<cache-dir>/.run/`.
The server registers each push under a random ID before it starts `receive-pack`, and the push's commit runs in the server with the request's context.
The push body is spooled to disk before the cache's exclusive lock is taken, so a slow client doesn't block fetches.

margit runs `git receive-pack` with configuration that makes this hold:

- `receive.unpackLimit=1`, so every push with objects arrives as a pack, not as loose objects.
- `receive.fsckObjects=true`, so malformed objects fail before `pre-receive`.
- `receive.denyDeleteCurrent=ignore`, and no other `receive.deny*` rules.
  Git must not reject a ref update after `pre-receive` has already made it durable.
  All such rules live in margit's policy.
- `receive.shallowUpdate=true`, for the same reason.
  margit's connectivity check ignores shallow roots, so it still refuses incomplete pushes, and reconcile deletes the `shallow` file git writes.
- `receive.certNonceSeed` from a Secret shared by all pods, and `receive.certNonceSlop`, so push certificates verify when the two HTTP requests of a push hit different pods.
  Git derives the nonce from the repository path too, so every pod uses the same cache path for a repository.
- No `reference-transaction` hook.
  Reconciliation writes `packed-refs` directly.

### Local cache

- Each pod keeps a bare repository per repository at `/var/lib/margit/repos/<id>.git` ([ADR 0016](adr/0016-local-cache.md)).
  It is a cache, and git's own housekeeping is disabled on it.
- Before a git process starts, margit reconciles the cache against the manifest.
  It first deletes every file outside the layout, including packs the manifest no longer names, loose refs, and what a killed `receive-pack` leaves.
  It then downloads missing packs, verifies their size and hash, and rewrites `packed-refs` and `HEAD`.
  A cold pod builds a repository from the manifest alone, which names every ref and live pack.
- A local pack is named `pack-<ulid>`, after the ULID in its bucket key.
- A pod deletes its cached repositories at startup, because a crash can leave one half written.
  It also recreates `<cache-dir>/.run/`, with mode 0700, for the hook script, the hook socket and spooled push bodies.
- `-cache-dir` is resolved to an absolute path without symlinks at startup.
  git resolves a relative `core.hooksPath` from the repository, and a missing hook counts as passing.
- A pod refuses to start when it can't execute a script from its hooks directory, as on a `noexec` mount, because git skips a hook it can't execute and accepts the push.
- A per-repository lock on each pod serializes cache changes.
  A fetch holds a shared lock while `upload-pack` runs.
  A push and a reconcile hold the exclusive lock.
  This keeps refs and `HEAD` stable for the lifetime of each git process.
  Because pushes to one repository on one pod are serialized, the local refs a push updates always match the manifest snapshot it was checked against.
- A size budget bounds the cached repositories, and eviction removes whole repositories to stay under it ([ADR 0037](adr/0037-cache-eviction.md)).
  Each repository's size comes from a walk of its directory when its exclusive lock is released, and a reconcile reserves the bytes it is about to download.
  Eviction picks a repository larger than the budget first, then the least recently used.
  It never picks a repository with a call in progress, and it removes one only under its exclusive lock, so no git process loses a file.
  A request that finds its repository evicted reconciles it again.
- Once an hour a pod compares every cached file with the manifest it was reconciled to ([ADR 0061](adr/0061-cache-checks.md)).
  It drops a pack that changed on disk and forgets the snapshot, so the next request downloads the pack again.
  Until then a changed index can make the Storage API return the wrong object, because git doesn't hash objects when it reads them.

The per-pod lock means a long clone delays pushes to the same repository on the same pod.
That is acceptable at the [target scale](performance.md#scale-targets).
The upgrade path is per-request ref views that share one object directory.

### Compaction, retention and GC

- Every pod runs maintenance, and one lease, `maintenance/lease`, picks the pod that works.
  Every minute it compacts each repository that lists 16 packs or more of which the geometric rule below merges at least two, or 256 entries or more old enough to fold.
  It reads up to `-sweep-workers` manifests at once and queues due repositories, first in, first out, for up to `-max-compactions` compactions at once, so a long repack delays no other repository ([ADR 0039](adr/0039-concurrent-sweeps.md)).
  It folds only entries up to the highest `seq` it read in a manifest at least 120 seconds earlier on its own monotonic clock.
  Compaction merges the packs that `git repack --geometric=2` would pick by data size, downloading only those, into one pack that keeps every object of them, unreachable ones included ([ADR 0042](adr/0042-geometric-repacking.md)).
  The large packs stay, so a pod downloads only the merged pack.
  It folds old entries into a checkpoint and commits by CAS at the same `seq`.
  It merges a push that won first, refuses to merge over another checkpoint, and deletes nothing ([ADR 0029](adr/0029-compaction-and-gc.md)).
- The maintenance lease holder runs GC once an hour.
  GC deletes an object only when it is older than the retention window, `gc.Retention` (7 days), by the store's `LastModified`, and no current state references it.
  That covers packs, WAL entries, checkpoints, orphans from lost CAS races, unnamed repositories and old probe objects.
  A replaced pack ages from the checkpoint that replaced it.
- GC reads the manifest and the whole checkpoint chain before it lists a repository, and skips a repository it can't read whole or whose manifest has no checksum yet.
  It deletes no unnamed repository in a run where any claim failed to read, names a repository that isn't in the bucket, or names the same one as another claim ([ADR 0060](adr/0060-corrupt-metadata.md)).
  It never deletes under `audit/`, `names/`, `orgs/`, `auth/`, `events/` or `maintenance/`, and leaves alone any key it doesn't recognize.
- Inside the retention window, a repository can be restored to any WAL sequence, and every entry stays readable.

### Event delivery

- The event bridge runs inside the storage pods when `-webhooks` is set.
  One lease, `events/lease`, picks the pod that sweeps every 10 seconds.
- The sweep lists `names/`, reads each matching repository's manifest with a plain GET, and queues the repository for each webhook whose value in `events/cursors/<repo-id>` is below the manifest's `seq`.
  It waits for no delivery.
- Each webhook has its own queue and up to `-sweep-workers` senders, which send the signed entries above its value.
  A repository gets a turn of about 5 seconds and then goes to the back of the queue, so a slow receiver delays no other webhook, and one repository's backlog delays the webhook's other repositories by a turn at a time ([ADR 0057](adr/0057-webhook-queues.md)).
- After a push commits, the pushing pod queues the repository at once.
  Without the lease it delivers only to webhooks that lack nothing but the new entry, for one turn.
  The holder's sweep delivers the rest, at most about 10 seconds later when its queues are short.
- Delivery is at least once and in sequence order per webhook and repository.
  A cursor value rises only after the receiver accepted every event up to it, and cursor writes only raise values, so the cursor is safe without the lease.
- A failing receiver is retried with backoff up to 5 minutes, forever, and delays only its own events.
- A webhook first seen on a repository starts at the newest entry at least one hour old, written to the cursor before any delivery.
- A webhook whose next entry has been folded out of the manifest reads it through the checkpoint chain ([ADR 0029](adr/0029-compaction-and-gc.md)).
  History is kept, so no webhook falls behind the oldest entry and none needs a resync.
- Webhooks are signed and delivered at least once, and every event has an ID consumers can dedupe on.

The sweep handles up to `-sweep-workers` repositories at once, 16 by default ([ADR 0039](adr/0039-concurrent-sweeps.md)).
Beyond the [target scale](performance.md#scale-targets) of 1,000 repositories, the upgrade path is a change feed in the bucket.

### Storage invariants

These invariants come from bugs in the walgit and objgit implementations, and from a design review.
See [prior art](prior-art.md#lessons-from-open-issues-and-prs).

- Every uploaded object gets a fresh ULID in its key, and keys are never overwritten or reused.
  Endorsements are the exception, with a fixed key so readers find them by GET, written once and never overwritten.
  The manifest records each object's hash and size, and readers verify both.
- Readers verify both signatures of a WAL entry, an audit event or an endorsement before they decode it.
  A signature by a revoked key counts only for a message an endorsement lists ([ADR 0031](adr/0031-signing-key-revocation.md)).
  The entry's repository ID and sequence number must match its key, because the manifest that names the key isn't signed ([ADR 0012](adr/0012-signing.md)).
- A timeout or 5xx on a conditional write means the outcome is unknown.
  The writer reads the manifest back and looks for its own entry's key.
  The key holds a fresh ULID, so it is the entry's writer token.
  The entry upload, the CAS and the read-back finish within `wal.CommitTimeout`.
  No writer sends a commit point, a manifest CAS or a name claim, more than `wal.MaxCommitDelay` (1 day) after its first upload, so an orphan GC judged old never becomes live ([ADR 0029](adr/0029-compaction-and-gc.md)).
  The writer measures the delay on its monotonic and its wall clock and refuses when either passes the bound, because the monotonic clock stops during a VM suspend.
  Compaction folds only entries it saw in a manifest at least twice `wal.CommitTimeout` earlier, so the key is still in the manifest during the read-back ([ADR 0010](adr/0010-wal-write-path.md)).
  SDK retries are disabled on conditional writes.
- Readers never discover packs, WAL entries or checkpoints by LIST.
  LIST is used only to enumerate repositories and names, to read the audit log under `audit/`, by GC, and by `margit-store key revoke`.
  `key revoke` lists `repos/<id>/wal/` only for each entry's `LastModified`, and finds the entries through the manifest and its checkpoints ([ADR 0031](adr/0031-signing-key-revocation.md)).
  An audit event depends on no object but its signing keys, so listing `audit/` can't expose a partial write.
- Uploads finish in order: pack data, its index, the WAL entry, then the manifest CAS.
- A failed CAS never deletes anything.
- Every mutation of a contended object (manifest, signing key set, token revocations, leases, cursors, organizations, name claims) is a conditional write.
  Contended objects are never deleted, apart from the manifest of an unnamed repository, which GC deletes with the rest of the repository after the retention window.
  No writer reaches a repository except through a name claim, and creation sends its claim within `wal.MaxCommitDelay`.
  A lease is released by a conditional write that marks it free.
- A lease holds no expiry time, because pod clocks disagree.
  A pod takes over a held lease only after it has seen one version for 30 seconds on its own monotonic clock.
  A holder works only until 20 seconds after it sent its last write that landed, so it stops before anyone can take over ([ADR 0024](adr/0024-webhooks.md)).
- No code checks a version and then acts on it in a separate request.
- At startup, a pod probes the store for conditional-write support and refuses to start if the probe fails ([ADR 0007](adr/0007-cas-probe.md)).
  The probe includes three races of four concurrent writers, and each must have exactly one winner ([ADR 0062](adr/0062-probe-concurrent-writers.md)).
  The probe rewrites each of its own `probe/<id>` objects once, the only exception to the rule that keys are never overwritten.
  Each pod start uses new random ids, and GC deletes old probe objects, although writers of one probe contend for some of them.
- WAL entries, attestations and events are typed protobuf messages, and consumers skip types they don't know.
  The manifest, checkpoints, endorsements, the signing key set, the token revocations, organizations, name claims, leases, cursors and the admission contract carry schema versions.
  The manifest also carries a SHA-384 of its own bytes, and every reader refuses one that doesn't match ([ADR 0060](adr/0060-corrupt-metadata.md)).
  A pod that reads a manifest or name claim schema version it doesn't know refuses to serve that repository.
  Organization and repository IDs are ULIDs, and decoders refuse any other value, because the IDs become part of object keys ([ADR 0013](adr/0013-orgs-and-repositories.md)).
  A pod that reads a key set schema version it doesn't know refuses to start.
  A pod that reads a revocations schema version it doesn't know refuses every token.
- The signing key set at `auth/signing-keys` only grows.
  A rewrite keeps every key and field, including those the writer doesn't know ([ADR 0012](adr/0012-signing.md)).
  New features add types and don't change existing ones.
- The token revocations at `auth/revocations` only grow, except that a writer drops entries older than 367 days, whose tokens have all expired.
  A subject's revocation time only moves forward ([ADR 0022](adr/0022-access-tokens.md)).
- The manifest holds only refs git can hold.
  Encoding and decoding refuse a name that fails `git check-ref-format`, an OID that isn't a non-zero SHA-1 in lowercase hex, and a ref whose name is a directory of another ref's name ([ADR 0016](adr/0016-local-cache.md)).
  A push that would break this fails before it uploads anything.
- HEAD and the default branch come from the manifest.
  The cache rewrites its copy whenever it reads a new manifest version, before any git process runs against that version.
- Each WAL entry signs the hash of the refs, default branch and visibility its manifest holds after the entry commits ([ADR 0052](adr/0052-signed-state-hash.md)).
  A pod reads every manifest it serves, authorizes on or commits on top of through `wal.Guard`.
  The guard refuses a manifest whose `seq` is below the highest the pod accepted or committed before the read, or whose state differs from the hash in the entry at its `seq`.
  The cache serves its copy only at or above that `seq`.
  `Manifest.seq` never goes down, and compaction never changes the state.

## Organizations and repositories

Repositories live in organizations, addressed as `<org>/<repo>`.
Two levels, no nesting.

- An organization is a namespace that has members and owns repositories.
- The organization name `api` is reserved for the Gitea-compatible status API under `/api/v1/`.
- Users have no personal namespaces.
  A user who wants one creates an organization.
- Repositories are created through the API or the CLI.
  A push to an unknown name is rejected, so a typo never creates a repository.

Names map to immutable ULIDs, so a rename or a transfer between organizations doesn't copy repository data.

- Creating a repository claims its name with a create-only write (`If-None-Match: *`).
  Two creates of the same name can't both succeed.
- The name claim is written last, after the first WAL entry and the manifest, so a name always resolves to a manifest.
  A crash before the claim leaves a `repos/<id>/` that no name points at, and GC removes it.
- A repository exists only while a name claim names it.
  Code that enumerates repositories lists `names/`, never `repos/`.
- A pod keeps the repository ID of every claim its request handlers have read, and never reads that claim again ([ADR 0045](adr/0045-fetch-store-reads.md)).
  This holds only while claims are never changed or deleted.
  A feature that changes or deletes claims must first let a pod detect a stale ID from the manifest.
- A rename or transfer is serialized through the repository's manifest:
  1. CAS the manifest to record the pending new name.
     A second rename of the same repository fails here.
  1. Claim the new name with a create-only write.
  1. Replace the old name with a redirect.
  1. CAS the manifest to finish the rename.

  A crash between steps leaves the pending name in the manifest, and the next operation on the repository completes or rolls back the rename.
- Listing an organization's repositories is a prefix LIST on `names/<org>/`.

### Visibility

| Visibility | Read | Write |
|---|---|---|
| Private (default) | Members with access | Members with write access |
| Public | Anyone, including anonymous clients | Members with write access |

- Visibility is stored in the repository's manifest, so a change is atomic and recorded in the WAL.
- Readers treat every visibility other than public as private, including one a later release adds.
  Writers store only private or public ([ADR 0021](adr/0021-visibility-and-builtin-authorizer.md)).
- A public repository allows anonymous clone and fetch.
  Its API reads and browse pages are public too.
- The host baseline policy can forbid public repositories entirely, which suits internal deployments.

## Authentication

Authentication lives in storage behind the `authn` seam.
Every request resolves to a principal before any authorization runs.
A principal carries a subject, groups and token scopes.

| Client | Credential | Phase |
|---|---|---|
| Human, browser | OIDC authorization code flow against any issuer | 1 |
| Human, CLI | OIDC device flow via `margit auth login` | 1 |
| git over HTTP | margit-issued access token, as the Basic password or a Bearer header | 1 |
| Flux, Tekton, automation | margit-issued scoped token for a service account | 1 |
| git over SSH | SSH public key registered to a principal through the API | 4 |
| Behind an identity-aware proxy | Proxy-asserted identity, with mTLS or a shared secret | 4 |

- Access tokens are MACed by margit (see [signing keys](#signing-keys)).
  Pods verify them locally, so no request needs a session store.
- A token is `mgt_` and the unpadded base64url of a protobuf `SignedToken`, at most 4 KiB ([ADR 0022](adr/0022-access-tokens.md)).
  Every token expires, at most 366 days after it was issued.
- The HMAC keys come from a Kubernetes Secret mounted at `-token-key-dir`, and every key in it verifies.
  A key ID is the SHA-384 of a domain prefix and the key, never the plain hash of the key.
- Human tokens live 8 hours and are refreshed through OIDC ([ADR 0023](adr/0023-oidc-login.md)).
  With `-oidc-issuer`, `serve` issues them under `/-/auth/`, for an ID token from the device flow or at the end of a browser login.
  Their subject is `oidc-<issuer-key>:<sub>`, where the issuer key is the first 16 bytes of the SHA-256 of `-oidc-issuer` in hex ([ADR 0025](adr/0025-oidc-subject-issuer.md)).
  A scope map turns the IdP's groups into token scopes.
  The token authenticator refuses a token whose subject is in the old `oidc:<sub>` format.
  The browser login keeps its state in a cookie MACed with the token keys, so any pod can end it.
  Service-account tokens live up to 366 days, because Flux and Tekton read them from Secrets and can't refresh.
  `margit-store token issue` makes them, with the subject `serviceaccount:<name>`, after it records them in the audit log.
  It and `token revoke` need the bucket and the signing keys, so operators run them in a storage pod ([ADR 0026](adr/0026-audit-log.md)).
- Scoped tokens limit a credential to named repositories and actions.
  A Flux token can be read-only on one repository.
- Every token has an ID.
  Revocation applies to a single token ID or to every token of a subject issued before a given time.
- Revocations live in one object, `auth/revocations`, which always exists.
  `serve` creates it before it opens the listener, and `margit-store token revoke` adds to it.
  Pods cache it and revalidate it with a conditional GET once their copy is 10 seconds old.
  If that GET fails, the request fails with 500, so a revoked token never outlives a store outage.
- SSH keys are stored in the bucket per principal, so SSH needs no database either.

### Signing keys

NSA's December 2026 advisory lists EdDSA and every elliptic curve except P-384 and P-521 as dependencies to inventory and replace.
The reason hasn't been published, and experts disagree on whether these curves are weakened.
Wherever margit chooses the algorithm, it doesn't rely on Ed25519, X25519 or P-256 alone.

| Data | Verified by | Algorithm |
|---|---|---|
| Access tokens | margit only | HMAC-SHA-384 |
| WAL entries, attestations, audit events | Anyone, for as long as the data exists | ML-DSA-87 and ECDSA P-384 (hybrid), both must verify |

- margit issues and verifies its own tokens inside one trust domain, so tokens need no public-key signature.
  HMAC depends on no curve or lattice assumption, stays small enough for HTTP headers, and comes from the standard library.
  An ML-DSA signature would make every token several kilobytes, which breaks proxies with 8 KB header limits.
- WAL signatures have to be verifiable by third parties for years, so they use public keys.
  ML-DSA-87 is the CNSA 2.0 signature algorithm.
  P-384 is the classical curve the advisory leaves out.
  The hybrid survives a break in either one, including implementation bugs in the much younger ML-DSA code.
- Every signature and MAC records its algorithm and key ID.
  Verifiers accept only key IDs from configuration, so rotating a key is a configuration change.
  The required algorithms are fixed in code until a second set exists ([ADR 0012](adr/0012-signing.md)).
- All pods share one key pair per algorithm, loaded from a Kubernetes Secret.
  Private keys never go in the bucket, because bucket read access would then be enough to forge entries.
- The public keys live in the bucket, in `auth/signing-keys`, so third parties can fetch them.
  A key ID is the SHA-384 of the key's DER `SubjectPublicKeyInfo`.
  Anyone with bucket write access can add a key, but it isn't trusted until an operator configures its ID.
- Retired keys stay in the key set and the configuration, verify-only, for as long as data signed with them exists.
- A compromised key is revoked, not retired.
  Its ID moves to a separate revoked list, and a signature by it counts only for a message that an endorsement lists.
  An endorsement is signed by a key that wasn't compromised, and lists the digests of the messages the revoked key signed before the cut-off, per repository and for the audit log ([ADR 0031](adr/0031-signing-key-revocation.md)).
- TLS prefers SecP384r1MLKEM1024 and also accepts X25519MLKEM768 for clients that lack it.
  A hybrid key exchange stays secure if either half holds, so X25519 is never the only protection.
- OIDC ID tokens are signed by the issuer.
  margit accepts a configured list of algorithms and can reject EdDSA and ES256.
- Commit signatures and push certificates use whatever keys users choose.
  Policy has a per-algorithm allowlist, so an operator can stop accepting `ssh-ed25519` without a release.

## Policy

Policy is a Go package in the `margit-store` binary.
Storage defines the interfaces and calls them at two points:

- **admit** once per push, from `pre-receive`, with every ref update, the quarantined objects and the manifest snapshot.
- **authorize-read** on every `upload-pack`, ref advertisement and Storage API read.

Smart HTTP authenticates the request, looks up the name and reads the manifest's visibility, then authorizes ([ADR 0021](adr/0021-visibility-and-builtin-authorizer.md)).
A repository that can't be read, because the name is unknown or for any other reason, is authorized as private.
It gets 404 or 500 only when the principal may read that name, so a refused client can't tell which repositories exist.
A Smart HTTP or Storage API git read authorized on a public manifest is authorized again as private when the snapshot git serves is not public, so a repository that turned private during the request isn't served on the authorization of its public state.

Admission runs in this order, and each step fails closed:

1. Authorization: may this principal write these refs?
1. Host baseline policy.
1. Repository ref rules.
1. Signature, approval and status-check requirements.
1. External admission webhooks, for secret scanning or org-specific checks.

Policy data comes from three places:

| Data | Source | Evaluated |
|---|---|---|
| Ref rules (protected refs, required signatures, approvals and checks) | Versioned policy data in the repository, plus the host baseline | Locally, against the same manifest snapshot as the CAS |
| Attestations (approvals, status checks) | Typed WAL entries | Locally, from the manifest snapshot and the WAL |
| Identity relations (members, teams, roles) | OpenFGA | Remote call, with a short-TTL decision cache |

- A host baseline policy applies to every repository from the first push.
  Repository policy can add restrictions but never remove the baseline's.
- Without OpenFGA, the built-in authorizer allows reads of public repositories and decides everything else from token scopes.
  A scope is `<org>/<repo>:read`, `<org>/<repo>:write` or `<org>/<repo>:admin`, where `<repo>` may be `*` for every repository of the organization, `admin` implies `write`, and `write` implies `read` ([ADR 0033](adr/0033-storage-api-foundation.md)).
  `Admin` changes a repository's settings, and on an organization it creates a repository, which only `<org>/*:admin` grants.
  `host:admin` grants `HostAdmin`, for actions on the host such as creating an organization, and no repository action.
  A host admin can issue a token with any repository scope through the Storage API, so `host:admin` is in effect full access, and the API never issues `host:admin` itself ([ADR 0036](adr/0036-storage-api-admin.md)).
  A scope it can't parse grants nothing, and an anonymous principal's scopes are ignored.
- With OpenFGA, facts margit owns, such as which organization a repository belongs to, are sent as contextual tuples on each check.
  margit never writes them to OpenFGA, so they can't drift.
  Facts OpenFGA owns (organization members, teams and roles) are managed through the membership API in storage.
- If OpenFGA is unreachable, pushes and reads that need it are rejected.

Policy calls OpenFGA through the `authz` interfaces.
See [principles](principles.md#abstractions-at-known-seams).

### CODEOWNERS

- Path-scoped approval rules read `CODEOWNERS` from the target ref's current tip in the manifest snapshot, never from the pushed commit.
  A push can't grant its author ownership.
- For a new ref, `CODEOWNERS` is read from the default branch.
  If neither exists, only organization owners can approve.
- A change to `CODEOWNERS` needs approval from the current owners of that file.
- Team entries resolve through OpenFGA.

### Merging protected refs

A protected ref accepts only a fast-forward to a commit that already satisfies its rules.
The forge's merge button moves the ref to the pull request's head commit.
It never creates a merge or squash commit on the server.

- Approvals and status checks bind to the head commit, so they stay valid at merge time.
- Commit signatures are the authors', made on their own machines.
- A pull request whose head isn't a descendant of the target tip must be rebased first, and the new head needs fresh approvals and checks.

Server-created merge commits need a margit merge key in the trust root and a rule for matching the merged tree to the approved one.
That is a later ADR.

## Attestation

| What | Proves | Mechanism |
|---|---|---|
| Commit signature | Who authored the commit | SSH first. GPG, x509 and gitsign later |
| Ref-update record | Who moved the ref, from which OID to which | Push certificate (`git push --signed`) verified in `pre-receive`. The WAL entry records the signer, or the authenticated principal for unsigned pushes |
| Approval | A reviewer approved a head commit for a target ref | Typed WAL entry |
| Status check | A CI system reported a result for a commit | Typed WAL entry, posted through the Storage API |

- A push certificate is signed by the client, so it proves the pusher's intent.
  `pre-receive` checks both `GIT_PUSH_CERT_STATUS` and `GIT_PUSH_CERT_NONCE_STATUS`, because git doesn't reject a bad certificate on its own.
- Approvals and status checks posted through the API are signed by margit, so they prove which authenticated principal reported them.
  An approval signed with the reviewer's own key is a later addition.
- Storing attestations as WAL entries makes them ordered, signed and atomic with ref updates, with no ref namespace to manage.

Verifying a signature is the easy part.
Most of the work is trust-root management: which keys are valid for which identity at signing time, plus rotation and revocation.

## Audit

- Repository admin actions (visibility, rename, policy changes) are WAL entries in that repository.
- Every WAL entry records its actor's subject, the ID of the token the actor used, and the request ID ([ADR 0026](adr/0026-audit-log.md)).
  They are signed and committed with the change, so the record can't diverge from it.
- Every HTTP request gets a ULID as its request ID.
  The server returns it in `X-Request-Id`, adds it to the request's log lines, and ignores a client's value.
- Host-level actions (token issuance, organization changes, membership changes, SSH keys, key rotation and revocation) are signed events under `audit/<ulid>`, written create-only ([Spec 11](spec/11-audit-log.md)).
  An event's ID is inside the signed bytes and must equal the ULID in its key.
- A host action writes its event first and fails if the write fails, so no action goes unrecorded.
  A pod's new signing key is the exception: its event follows the key's publication, and a crash in between loses the event.
- A bucket attacker can delete an audit event undetected.
  A deployment that needs more stores `audit/` with versioning or S3 Object Lock.

## APIs

| API | Served by | Covers |
|---|---|---|
| Smart HTTP | Storage | Clone, fetch, push |
| Storage API | Storage | Repo create, rename, transfer, refs, browse (tree, blob, log), compare, provenance, WAL read, approvals, status checks, organizations, membership, admin (verify, compact, GC, usage) |
| Status compat | Storage | Gitea-compatible subset for commit statuses, so Tekton and Flux work unmodified |
| Forge API | Forge | Pull requests, versions, reviews, comments |

- Browse and compare need git objects, so they stay in storage.
  The Forge API proxies them.
- The forge reads the WAL through the Storage API and never reads the bucket.
  Its projector cursor lives in Postgres.
- All APIs use the same access tokens and the same read-authz hook as Smart HTTP.
- The web UI and the CLI use only the public APIs.

## CLI

`margit` is one Go binary modeled on `gh` ([ADR 0040](adr/0040-cli-commands-and-client.md)).
It calls the Storage API through `pkg/client` and links no server code.

- `margit auth login` uses the OIDC device flow and stores the token for both API calls and git's credential helper.
- The CLI keeps each host's token and IdP refresh token in `hosts.json` in the user's config directory, with mode 0600, or in a Docker credential helper that the user names ([ADR 0041](adr/0041-cli-login-and-git-credentials.md)).
- `margit org`, `margit repo`, `margit status`, `margit approve` and `margit admin` map to the Storage API and work without a forge.
- `margit pr` maps to the Forge API.
- Subcommands for a part that isn't deployed report that it is missing.
  They don't fail in some other way.

## Forge

- The projector reads the WAL through the Storage API and writes pull requests, versions and comments to Postgres.
  Replays are idempotent from any WAL sequence.
- Postgres is a projection and is never the source of truth for Git state, approvals or status checks.
- Merging a pull request is a fast-forward push through storage, so it goes through admission like any other push.
- The merge API waits (up to ~500 ms) for the projector to reach the new WAL sequence before returning, so the UI reads its own writes.

## Prior art

See [prior-art.md](prior-art.md) for the walgit and objgit comparison and the lessons taken from them.
Other relevant projects:

| Project | Relevance |
|---|---|
| Gitaly (GitLab) | Git storage as a separate service. Needs local disk |
| Gerrit | ACLs stored in the repository (`refs/meta/config`) |
| gittuf | In-repo policy and a signed reference state log (RSL). Alpha, recent CVEs |

## Open questions

- The admission contract in detail: inputs, timeouts and webhook payloads.
- API style: Connect RPC (one proto generates the Go server, the Go CLI client and a TypeScript client) or REST with OpenAPI.
  Status compat is REST either way.
- How admission looks up attestations for a commit efficiently, through an index in the manifest or in checkpoints.
- The decision cache TTL for OpenFGA checks, which trades check latency against how fast revocation takes effect.
- Post-quantum SSH host keys and key exchange, and what `x/crypto/ssh` supports when SSH lands in phase 4.
- Which Go version first supports SecP384r1MLKEM1024 in `crypto/tls`.
