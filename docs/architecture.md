# Architecture

margit is a Git server that stores repositories in object storage (S3, GCS or compatible).
Stateless pods serve Git over HTTP and keep every durable byte in one bucket, so there is no database to operate and no shared filesystem.

This document describes how the parts that run today fit together, and why.
The [specs](spec/01-overview.md) define formats, protocols and limits, and the [ADRs](adr/) record the decisions.
Where this document and a spec disagree, the spec is right.
The design of features that are not built yet, such as SSH, OpenFGA, attestation and the rest of the forge, is in [planned-design.md](planned-design.md).

## Goals

- Stateless storage pods with no shared filesystem and no database.
- Git reads and writes keep working when the forge or its database is down.
- Ref rules (protected branches, required signatures, required approvals and status checks) enforced on the write path without a database.
- Relationship-based authorization (ReBAC) for users, teams and repositories.
- Signed commits and signed, attributable ref updates.
- Every UI action is available through an API and the CLI.

A branch that requires approvals or status checks moves only in a repository with review enabled, which no release can do yet.
A ref rule can't require a signature yet, ReBAC is not built yet, commit signatures are checked but never required, and the UI only browses repositories.

## Non-goals

- Feature parity with GitHub, GitLab or Gitea.
- A built-in ReBAC engine.
  margit will use OpenFGA.
- Exactly-once event delivery.
  Events are at-least-once with stable IDs.
- Repositories larger than a pod's local disk.
- Object stores without conditional writes.

## Components

Every storage pod runs the same `margit-store` process with all the parts below except the web UI and the CLI.
Pods share nothing but the bucket, so any pod can serve any repository.

```mermaid
flowchart TB
    client["git client, Flux, Tekton"]
    cli["margit CLI"]
    browser["Browser"]
    forge["Web UI (margit-forge)"]
    idp["Identity provider"]
    recv["Webhook receivers"]

    subgraph pod["Storage pod"]
        http["Smart HTTP, Storage API"]
        auth["Authentication, authorization, admission"]
        git["git in a sandbox"]
        cache[("Local cache")]
        wal["WAL writer"]
        bridge["Event bridge"]
        maint["Compaction and GC"]
    end

    bucket[("Bucket")]

    client --> http
    cli --> http
    cli -->|"device flow"| idp
    browser --> forge
    forge -->|"sessions, read tokens"| http
    forge -->|"OIDC"| idp
    http --> auth
    auth -->|"OIDC"| idp
    auth -->|"token revocations, browser sessions"| bucket
    http --> git
    git --> cache
    cache -->|"reads manifest, packs"| bucket
    git -->|"pre-receive"| http
    http -->|"commits a push"| wal
    wal -->|"pack, entry, then manifest CAS"| bucket
    wal -->|"nudge"| bridge
    bridge -->|"reads WAL, writes cursors"| bucket
    bridge -->|"push events"| recv
    maint -->|"merges packs, folds entries, deletes"| bucket
```

| Part | Does | Defined in |
|---|---|---|
| Bucket | Holds all durable state and orders all writes through conditional writes | [Spec 2](spec/02-object-store.md), [Spec 3](spec/03-bucket-layout.md), [Spec 4](spec/04-formats.md) |
| Smart HTTP | Clone, fetch and push | [Spec 8](spec/08-git-http.md) |
| Storage API | Everything else a client does with storage | [Spec 13](spec/13-storage-api.md) |
| Authentication, authorization, admission | Establishes who makes a request, issues access tokens and decides what the caller may do | [Spec 9](spec/09-auth.md) |
| git in a sandbox | Pack negotiation, pack building and object checks | [Spec 8](spec/08-git-http.md), [ADR 0049](adr/0049-git-sandbox.md), [ADR 0054](adr/0054-git-sandbox-revisions.md) |
| Local cache | Bare repositories on the pod's disk, rebuilt from the bucket | [Spec 8](spec/08-git-http.md#4-the-local-cache) |
| WAL writer | Signs and commits each change to a repository | [Spec 5](spec/05-wal.md), [Spec 7](spec/07-signatures.md) |
| Event bridge | Turns pushes into webhooks | [Spec 10](spec/10-webhooks.md) |
| Compaction and GC | Keeps manifests and pack counts small, and deletes what nothing references | [Spec 5](spec/05-wal.md#8-compaction), [Spec 3](spec/03-bucket-layout.md#7-garbage-collection) |
| Probes and metrics | Tell Kubernetes and Prometheus how the pod is doing, on a listener of their own. The forge has metrics too, on a listener that is off by default | [Spec 12](spec/12-operations.md) |
| Web UI | Sign-in, read-only repository pages, and pull request pages with optional forms to comment, close and edit the description, and optional pages to list oneself as a reviewer and to find, assign and remove reviewers, in a separate process | [ADR 0074](adr/0074-web-ui-architecture.md), [ADR 0075](adr/0075-browser-sessions.md) |
| CLI | Login, organizations, repositories and admin tasks | [ADR 0040](adr/0040-cli-commands-and-client.md) |

Server components and the CLI are written in Go.
[principles.md](principles.md#loose-coupling) has the rules for how the parts depend on each other.

## Request trace recorder

`internal/tracing` records requests in memory, encodes one sealed trace per OTLP message and reads the collector's rejection count ([ADR 0130](adr/0130-optional-request-tracing.md)).
Storage and the forge can [send traces](deployment.md#request-tracing) independently.
When enabled, each `serve` command starts its own recorder and ignores incoming trace context and baggage.
The depguard rule `tracing` allows only the standard library, the four OTLP message packages and `google.golang.org/protobuf/proto`.

With no collector settings and the default sampling percentage, `tracing.New` returns a nil recorder and starts no worker.
With a collector, one worker takes sealed traces from the queue and sends them one at a time.
A recorder admits up to 64 active requests and queues up to 64 sealed traces without waiting for space.
Ending a root detaches the recording from all handles and drops unfinished children.
`Drops` reports spans lost to active and span limits, sealing and a full queue.
Shutdown and export failures leave these counts unchanged.

Each trace has one root and up to 127 direct children.
Storage claims slots when steps start, so an overlapping git process still has its slot when publication ends.
The groups have separate limits to keep cold reads, git processes and review node uploads from consuming the slots for commit.

| Storage step | Slots |
|---|---:|
| Queue waits, cache waits and reconciles | 18 |
| Git processes | 25 |
| Store requests for entry uploads, manifest CAS and read-backs | 24 |
| Other store requests | 48 |
| WAL publication | 6 |
| Manifest CAS | 6 |

The last two groups each cover all six rounds even if individual store requests exceed their limits.

With a recorder, `internal/transport/smarthttp` starts `push` and `fetch` traces after authorization and uses the [intervals and results of Spec 12](spec/12-operations.md#59-push-and-fetch-time).
It renames `fetch` to `ls_refs` for a protocol v2 ref listing and discards successful empty push probes.
Ref advertisements have separate roots, `push.advertise` and `fetch.advertise`.
A refusal or transfer failure marks the root `ERROR` even if the server sent HTTP 200.
A push that committed before its response failed keeps `margit.result=committed`.

`cmd/margit-store` shares the recorder across Smart HTTP, the Storage API and the approval page.
`internal/usecases/decide` starts `approval` and `merge` traces with the [request timer](spec/12-operations.md#515-approvals-and-merges) and records one result for the whole request, including retries.
Withdrawals and merge cancellations have metrics only.

Storage steps read a sampled trace from the request context.
Smart HTTP records queue waits, and the approval and merge use cases record their wait for a read slot.
The cache records each lock wait and reconcile, and `gitexec` records each process that starts under its command label from [Spec 12](spec/12-operations.md#512-git-processes).
The repository store client records each HTTP request until response headers or transport failure.
The account directory uses separate clients that record no spans.
The WAL records publication from the first upload through the outcome, once per push and once per publishing round of an approval or merge.
Each `manifest.cas` spans the first conditional write of a round, its resends and read-backs, while the [attempts counter](spec/12-operations.md#513-publications-and-manifest-writes) counts every send.

Forge traces share all 127 child slots between storage calls and PostgreSQL transactions.
`cmd/margit-forge` starts a trace at the public handler, except under `/-/assets/`, and seals it when the handler returns.
It times both Storage API and session calls through their HTTP transports.
`forgeMetrics.observe` combines tracing and [metrics](#forge-metrics) for a sampled request.
After a transaction ends, `Trace.Transaction` uses its reported duration, including time spent waiting for a connection.
The merge request observer renames the root to `forge.merge`, so a browser reservation stays `forge.request`.
Background work has no request root.

The collector transport opens a fresh [mutual TLS](cryptography.md#tls) connection per trace and sends one HTTP/1.1 POST to `/v1/traces`.
Using `http.Request.Write` and `http.ReadResponse` keeps the dial, handshake and exchange on a single two-second deadline without proxies, redirects, retries or compression.
The request body limit is 64 KiB.
The reply has separate 16 KiB limits for headers (including informational responses) and body.
Only a protobuf 200 reply without trailers and with a valid rejection count confirms delivery.
The transport discards diagnostics and returns only the count and whether delivery was confirmed.
The worker warns at most once per minute each for unconfirmed delivery and rejected spans, with only the rejection count as extra data.

Both servers run `Stop` alongside HTTP shutdown.
`Stop` ends recording and gives the worker two seconds to drain, then cancels any exchange and discards remaining traces without waiting for a blocked log writer.
On timeout each waits up to another 100 ms to log a fixed warning.

## Storage

Each repository has one mutable object, its manifest, which names everything else the repository consists of.
A change uploads new objects under fresh keys and then replaces the manifest with a compare-and-swap (CAS).
That single conditional write makes the change visible and durable, and it is the only coordination between pods.

margit delegates pack work to the `git` binary.
It runs `git upload-pack` and `git receive-pack` as child processes and pipes the protocol stream through them, as Gitaly, Gitea and Forgejo do.

- Reimplementing pack handling and connectivity checks is where walgit and objgit went wrong ([prior art](prior-art.md#check-connectivity-on-every-push)).
- git parses input an attacker controls, so it runs with an environment built from scratch and in a sandbox that confines it to its own repository directory.
  A pod that can't apply the sandbox refuses to start.
- margit treats the files git wrote as untrusted.
  It opens them through `os.Root` and refuses symlinks and anything but regular files.
- The cost is at least one process per Git request and a `git` dependency in the container image.

### Transports

Smart HTTP is the only transport.
`net/http` handlers run the git commands with `--stateless-rpc`, so the two requests of a fetch or a push can reach different pods.
Each pod bounds how many pushes and how many fetches run at once, and cuts off clients that stall ([ADR 0030](adr/0030-push-concurrency-limit.md), [ADR 0050](adr/0050-read-and-request-limits.md)).

### Bucket layout

| Prefix | Holds |
|---|---|
| `orgs/`, `names/` | Organizations, and the claims that map `<org>/<repo>` to a repository ID |
| `repos/<id>/` | The manifest, WAL entries, packs, checkpoints, review nodes and review observations of one repository |
| `sessions/<id>/` | Immutable browser session record and optional logout marker |
| `auth/` | Public signing keys, endorsements and token revocations |
| `audit/` | Host-level audit events |
| `events/`, `maintenance/` | Webhook cursors and the two leases |
| `compat/statuses/` | Gitea commit statuses for display |
| `probe/` | Objects of the startup probe |

[Spec 3](spec/03-bucket-layout.md#2-key-namespace) lists every key with its write condition.

- The manifest holds the full ref state, the visibility, the default branch and the live packs, so a pod can build a repository from it alone.
- A WAL entry records one change, who made it and a hash of the state it produced, and the pod signs it.
  The WAL is therefore also the repository's audit log.
- A checkpoint holds descriptors of older entries, so the manifest stays small while every entry stays reachable.

### Write path

A push is checked and committed in git's `pre-receive` hook, while the pushed objects are still in git's quarantine.
The hook calls back to the server over a Unix socket, so the store credentials and signing keys stay in the server process.

1. The server spools the push body to disk, takes the repository's exclusive lock, brings its cache up to date and starts `git receive-pack`, which calls the hook.
1. Admission decides whether the principal may push.
   It runs before the checks below, so a refused client learns nothing about which refs exist.
1. The server refuses everything git would refuse after the hook, because by then the push is durable.
   It also checks connectivity itself.
1. It checks every ref update against the [ref policy](#ref-policy) of the manifest.
1. It checks the old value of every pushed ref against the manifest.
1. It uploads the pack, its index and the signed WAL entry, and then sends the manifest CAS.
1. If the CAS wins, the hook exits 0 and git acknowledges the push.
   If another write won and the push still means the same on the newer manifest, the server commits again on top of it ([ADR 0043](adr/0043-disjoint-cas-retry.md)).
   Otherwise the hook exits 1 and git discards the quarantine, so rejected objects never reach the cache.

A push that updates several refs is one WAL entry and one CAS, so it succeeds or fails as a whole, with or without `--atomic`.
A push is never acknowledged before its CAS has succeeded.
When the reply to a CAS is lost, the server reads the manifest back to learn whether it landed.

[Spec 5](spec/05-wal.md) defines the commit protocol, and [Spec 8](spec/08-git-http.md#6-push) defines the hook, the git configuration and the messages a client sees.

### Local cache

Each pod keeps a bare repository on local disk for each repository it serves.
The cache is disposable, and a pod deletes it at startup because a crash can leave a repository half written.

- Before git runs, the pod reconciles the repository with the manifest.
  It downloads missing packs, checks their size and hash, removes everything else and rewrites the refs.
- A push that retries after a lost CAS and has to advance the review index first downloads the packs of the newer manifest that the cache lacks ([ADR 0087](adr/0087-review-storage.md#index)).
  It makes the same checks and takes at most 64 MiB in one retry.
  It leaves the refs and older packs alone, because `git receive-pack` is still running, and it evicts nothing.
  If compaction replaced a pack that the cache holds, or the new packs don't fit the size budget, the push is a conflict.
- A pod refuses to start when it can't execute a script from its hooks directory, as on a `noexec` mount.
  git skips a hook it can't execute and accepts the push, which would then never reach the bucket.
- A per-repository lock keeps files stable while git reads them.
  Fetches share it, and pushes and reconciles hold it alone.
  A request stops waiting for it when the request ends ([ADR 0065](adr/0065-cache-lock-waits.md)).
- A fetch that waited to reconcile first checks whether another request made the cache current meanwhile.
  If so, it reads no manifest and goes back to the shared lock, so fetches that queue behind a push can share one reconcile ([ADR 0123](adr/0123-queued-cache-reads.md)).
- A size budget, when set, evicts whole repositories, and never one in use ([ADR 0037](adr/0037-cache-eviction.md)).
- A background check compares cached files with the manifest, because git doesn't hash objects when it reads them ([ADR 0061](adr/0061-cache-checks.md)).

The lock means a long clone delays pushes to the same repository on the same pod, and after a push also delays its other requests there.
While a push, reconcile or cache check waits for the lock, a client that reads a response under it slowly loses the response ([ADR 0065](adr/0065-cache-lock-waits.md), [ADR 0067](adr/0067-tight-deadline-and-send-buffer.md)).
A client at 256 KiB per second or faster keeps it, and the rate below which it loses it is between about 128 and 245 KiB per second, depending on the socket's send buffer.
So the delay is at most the clone's remaining bytes at about 128 KiB per second, under 6 minutes for a 40 MiB repository and up to about 2.3 hours for 1 GiB, plus the time git spends producing them.
That is acceptable at the [target scale](performance.md#scale-targets).
The upgrade path is per-request ref views that share one object directory.

### Compaction, retention and GC

Every push adds a WAL entry to the manifest, and a pack when it carries objects, so something has to shrink it again.
Every pod can do this work, and the lease `maintenance/lease` picks the one that does.

- **Compaction** merges small packs into one and folds old entries into a checkpoint, then commits by CAS.
  It deletes nothing.
  It leaves a large pack alone until the smaller ones add up to half its size, so pods mostly download small merged packs ([ADR 0042](adr/0042-geometric-repacking.md)).
  A merge takes in at most 4 GiB and never a pack over 2 GiB, because S3 takes at most 5 GiB in one PUT.
  It still folds when the merge fails.
  A repository whose compaction fails waits 5 minutes before the next try, doubling up to 1 hour, and a failed merge backs off only the merge ([ADR 0066](adr/0066-compaction-failures-and-gc-timing.md)).
- **GC** deletes an object only when no current state references it and it is older than the retention window of 7 days.
  A pack that compaction replaced must be older than the window and so must the checkpoint that replaced it, so a pack an operator restores stays.
  GC runs on its own goroutine once an hour, so a slow run delays no compaction.
  Between runs it keeps the IDs of all checkpoints and what the checkpoints of the last 7 days hold, so its memory grows little with history ([ADR 0072](adr/0072-gc-memory.md)).
  It skips what it can't read whole, because damaged metadata can make live objects look unreferenced ([ADR 0060](adr/0060-corrupt-metadata.md)).
- **Session GC** runs in the same pass and lists `sessions/`, the only LIST of that prefix.
  Sign-in, token exchange and logout find session objects by GET, so a stale listing can't restore access.
  GC deletes a record or a logout marker only when the session has expired and the object itself is older than the retention window.
  It deletes the marker first, and the record only after a GET shows that the marker is gone.
  It keeps a record it can't check and logs an error, unless the record names its own ID and the fixed 8-hour lifetime.
  That exception covers records whose token key was rotated out ([ADR 0075](adr/0075-browser-sessions.md)).
  Each run lists every session of about the last 7 days, and nothing limits how many there are.
- **Review observations** record a repository's review state once a day, so that GC can later tell how long a review node has been unreferenced ([ADR 0094](adr/0094-review-node-retention.md)).
  GC writes one only from a manifest that `wal.Guard` accepted, with the pod's marker and a complete index.
  Once it has read the manifest, the listing and the checkpoint chain of the repository and deleted the other garbage there, it lists the review nodes and deletes those that are unreferenced.
  If it can't read one of the three, it deletes no node either ([ADR 0072](adr/0072-gc-memory.md)).
  Such a node is more than 7 days older than the newest valid observation from before the window, and neither that observation's tree nor the current one names it.
  GC judges up to a million nodes at a time, starting at a random batch.
  For each batch it reads the current tree and then the observed one, with up to 32 reads at a time.
  It then lists the nodes again, and deletes those that are still old enough only after that listing has ended without an error.
  A check, listing or read that fails ends the pass before any delete in that batch, and the deletes of earlier batches stand.
  An object without a `LastModified` fails the listing.
  After a pass without an error, also one that found no node old enough to judge, GC lists the observations again.
  It then deletes those from before the window up to the one it judged by, valid or not, in the order of their ULIDs, and stops at the first delete that fails.
  An observation that the store applied late can outlive a newer one and name nodes that are gone.
  Each pass that has a node old enough to judge then fails and deletes no node or observation there, until a newer observation is older than the window.
  In a repository without review state, GC deletes the review nodes older than the window, which an abandoned `review enable` left.
  It needs no observation and no issue key for that, but the manifest and its signed head entry must both lack review state, and the pod must hold an `initial-` marker for the repository.
  `serve` turns this on for the repositories in `-review-markers-file`.
  No release can enable review yet, so it can delete only nodes of an abandoned enable.
- WAL entries that were committed are never deleted.

The leases only save duplicate work.
Every write stays safe when two pods hold one at the same time ([Spec 4](spec/04-formats.md#55-lease)).

### Event delivery

Pods send webhooks for pushes when `-webhooks` is set.

- The pod that commits a push tries to deliver its events at once.
  This can never delay or fail the push.
  A merge through the Storage API waits for the next sweep.
- The holder of `events/lease` sweeps all repositories every 10 seconds and delivers what is missing, so delivery doesn't depend on the first attempt.
- A cursor per repository records what each webhook has accepted, and its values only rise.
  Delivery is therefore at least once and in order per webhook and repository, and each event has a stable ID for dropping duplicates.
- Each webhook has its own queue, so a slow receiver delays only itself ([ADR 0057](adr/0057-webhook-queues.md)).

The sweep reads every repository a webhook matches.
Beyond the [target scale](performance.md#scale-targets) of 1,000 repositories, the upgrade path is a change feed in the bucket.

### Storage invariants

These invariants come from bugs in the walgit and objgit implementations, and from a design review.
See [prior art](prior-art.md#lessons-from-open-issues-and-prs).

- Every uploaded object gets a fresh ULID in its key, and keys are never overwritten or reused.
  Endorsements and browser logout markers have fixed keys so readers find them by GET, written once and never overwritten.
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
- Uploads finish in order: pack data, its index, any review index nodes, the WAL entry, then the manifest CAS.
- A failed CAS never deletes anything.
- Every mutation of a contended object (manifest, signing key set, token revocations, leases, cursors, organizations, name claims, Gitea commit statuses) is a conditional write.
  Contended objects are never deleted, apart from the manifest of an unnamed repository, which GC deletes with the rest of the repository after the retention window.
  No writer reaches a repository except through a name claim, and creation sends its claim within `wal.MaxCommitDelay`.
  A lease is released by a conditional write that marks it free.
- A lease holds no expiry time, because pod clocks disagree.
  A pod takes over a held lease only after it has seen one version for 30 seconds on its own monotonic clock.
  A holder works only until 20 seconds after it sent its last write that landed, so it stops before anyone can take over ([ADR 0024](adr/0024-webhooks.md)).
- No code checks a version and then acts on it in a separate request.
- At startup, a pod probes the store for conditional-write support and refuses to start if the probe fails ([ADR 0007](adr/0007-cas-probe.md)).
  The probe includes three races of four concurrent writers, and each must have exactly one winner, whose write the pod reads back ([ADR 0062](adr/0062-probe-concurrent-writers.md), [ADR 0063](adr/0063-missing-buckets-and-probe-gaps.md)).
  The probe rewrites each of its own `probe/<id>` objects once, the only exception to the rule that keys are never overwritten.
  Each pod start uses new random ids, and GC deletes old probe objects, although writers of one probe contend for some of them.
- WAL entries, attestations and events are typed protobuf messages, and consumers skip types they don't know.
  The manifest, checkpoints, endorsements, the signing key set, the token revocations, organizations, name claims, leases, cursors, Gitea commit statuses and the admission contract carry schema versions.
  The manifest also carries a SHA-384 of its own bytes, and every reader refuses one that doesn't match ([ADR 0060](adr/0060-corrupt-metadata.md)).
  Encoding and decoding refuse a manifest of schema version 1 or 2 that has review state, which needs version 3, 4 or 5 ([ADR 0087](adr/0087-review-storage.md)).
  They also refuse a version 3 manifest whose review state is missing or invalid, and a rewrite stays at version 3 unless the writer sets a ref policy or registers an automatic version.
  They refuse a ref policy in schema versions 1 to 3, because it needs version 4 or 5 ([ADR 0093](adr/0093-ref-policy.md)).
  They also refuse a version 4 manifest whose ref policy is missing or invalid, and a rewrite keeps the policy and stays at version 4 unless the writer registers an automatic version.
  A version 5 manifest needs valid review state and can have a ref policy, and a rewrite stays version 5 and keeps both ([ADR 0114](adr/0114-version-five-review-hash.md)).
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
  If the manifest has review state, the entry signs its hash too ([ADR 0089](adr/0089-review-index.md)).
  If the manifest has a ref policy, the entry signs its hash as well ([ADR 0093](adr/0093-ref-policy.md)).
  A pod reads every manifest it serves, authorizes on or commits on top of through `wal.Guard`.
  The guard refuses a manifest whose `seq` is below the highest the pod accepted or committed before the read, or whose state differs from the hash in the entry at its `seq`.
  It also refuses a manifest whose review state, or its absence, doesn't match the review hash in that entry ([ADR 0089](adr/0089-review-index.md)).
  It refuses a manifest whose ref policy, or its absence, doesn't match the ref policy hash in that entry too ([ADR 0093](adr/0093-ref-policy.md)).
  The cache serves its copy only at or above that `seq`.
  `Manifest.seq` never goes down, and compaction never changes the state.
- The live account directory at `auth/accounts` is usable only after its signed generation and audit intent match the independent archive and its history connects to the pinned epoch start.

## Assurance

| Check | Shows |
|---|---|
| [Formal model](../model/README.md) ([ADR 0056](adr/0056-formal-model.md)) | No interleaving within the bounds of its configurations loses an acknowledged push, for commit, compaction, GC and cache reads, and no interleaving of review node GC deletes a live node, one that a backup still needs or one younger than the retention less the clock skew. The [review configurations](../model/README.md#merges-and-cancellations) also show that a merge commits at most once, never after its cancellation, and only with the approvals or the check that its target requires, each checked separately, and that after a [restore by the rules](adr/0087-review-storage.md#restore) no review operation commits while the pods hold only `restored-` markers |
| [Conformance](../model/README.md#conformance) | Recorded runs of the Go code for pushes, compaction, GC and cache reads, with lost writes and pod restarts, are ones the formal model allows |
| Startup probe ([ADR 0007](adr/0007-cas-probe.md), [ADR 0062](adr/0062-probe-concurrent-writers.md)) | The store enforces conditional writes when a pod starts, including in a small race between writers |
| Crash failpoints ([ADR 0059](adr/0059-crash-failpoints.md)) | A pod killed at the tested points of a push, a settings or ref policy change, a review operation, a compaction, a GC run or a cache update leaves nothing partial for readers, and a restart recovers |
| [Traceability matrix](traceability/README.md) ([ADR 0053](adr/0053-ci-drift-checks.md)) | Which code and test stand behind each spec requirement and storage invariant |
| [Threat model](threat-model.md) | Which attacks margit stops, and which risks it accepts |

The formal model checks the parts of review in separate configurations, so none combines node GC, a merge and a restore.
No configuration has a target that requires both approvals and a check.
A merge retry that races both a withdrawal and a newer pending check is therefore outside the model.
The model also leaves out who introduced a commit, which accounts may approve, and account suspension.
Conformance covers none of the review parts, so only the Go tests check that code.

[recovery.md](recovery.md) says how to restore a repository or a bucket from damage.
[storage-audit.md](storage-audit.md) is the plan behind these checks.

## Organizations and repositories

Repositories live in organizations, addressed as `<org>/<repo>`.
There are two levels and no nesting.
Users have no personal namespaces, and only a host admin creates organizations.

- A name maps to an immutable repository ID, and all data lives under the ID.
  A rename or transfer, once built, copies no repository data.
- Repositories are created through the API or the CLI.
  A push to an unknown name is rejected, so a typo never creates a repository.
- Creation writes the name claim last, with a create-only write.
  A name therefore always leads to a complete repository, and two creates of one name can't both succeed.
- A repository exists only while a name claim names it.
  Code that enumerates repositories lists `names/`, never `repos/`.
- A pod remembers the repository IDs its request handlers and webhook sweeps have read from claims ([ADR 0045](adr/0045-fetch-store-reads.md), [Spec 10](spec/10-webhooks.md#52-sweep)).
  This holds only while claims are never changed or deleted.
  A feature that changes or deletes claims must first let a pod detect a stale ID from the manifest.

[Spec 6](spec/06-names.md) defines the name rules, creation and the default branch.

### Visibility

| Visibility | Read | Write |
|---|---|---|
| Private (default) | Principals with access | Principals with write access |
| Public | Anyone, including anonymous clients, except for the WAL, which needs a signed-in caller | Principals with write access |

- Visibility is stored in the manifest, so a change is atomic and recorded in the WAL.
- Anyone can find public repositories as well as read them, because `GET /-/api/v1/repos` lists the repositories of all organizations that the caller may read ([ADR 0118](adr/0118-repository-list.md)).
  It looks up at most 500 names, and `incomplete` says that there are more, that one couldn't be read, or that one was left out for a default branch over 4 KiB.
- Readers treat every value other than public as private, including one a later release adds ([ADR 0021](adr/0021-visibility-and-builtin-authorizer.md)).
- A repository can turn private while a request runs.
  A git read that was authorized on the public state is authorized again when the snapshot git serves is not public.

## Authentication

Every request resolves to a principal before any authorization runs, and a request without credentials resolves to the anonymous one.
The exceptions are the Storage API routes that cancel a merge, read merge receipts, issue merge tickets, report moved versions and register automatic versions, which authenticate only the forge ([ADR 0101](adr/0101-forge-cancellation-actor.md), [ADR 0108](adr/0108-merge-receipt-credentials.md), [ADR 0110](adr/0110-merge-ticket-credential.md), [ADR 0112](adr/0112-automatic-pull-request-versions.md#storage-routes)).
A principal carries a subject, groups and token scopes.
No subject starts with `forge:`, which is reserved for the actor of a merge cancellation and of the registration of an automatic version ([ADR 0101](adr/0101-forge-cancellation-actor.md), [ADR 0112](adr/0112-automatic-pull-request-versions.md#formats)).
Token and session code refuses to issue or accept one.
The authorizer and admission get the same principal that authentication returned.
For a human token that passed the account check below, authentication also returns the ID of the account that the check found, separate from the principal.
The ID goes only into the signed [WAL entries](#audit) that the request causes, so it reaches no authorizer, admission request, log line, webhook or response.

The [account directory format](spec/04-formats.md#59-account-directory) binds subjects from one issuer to stable account IDs.
`internal/accounts` verifies both signatures and checks the directory against the operator's pin and confirmed OIDC clients.
For consecutive generations in one epoch, it checks the preceding envelope digest and rejects changes to existing bindings.
It looks up the account of an exact issuer and subject, and can bind a new one for a caller that provisioning policy has authorized.
Pods that race to bind one subject all return the account ID that won.

One resolver in `internal/accounts` holds the provisioning policy ([ADR 0080](adr/0080-account-provisioning.md)).
The mode decides what happens to a subject without an account:

| Mode | Verified sign-in | Operator request |
|---|---|---|
| `restricted` (default) | Refused | Binds a new account |
| `automatic` | Binds a new account | Binds a new account |
| `disabled`, for recovery | Refused | Refused |

- A subject that has an account gets the same ID in every mode, even when the directory is full.
- An unknown or empty mode is an error.
- The audit intent of a new binding names the login's subject and request ID, or `operator`.
- A binding grants no permissions.
- An unavailable directory or an uncertain write is a failure, separate from a policy refusal, and neither returns an account.

The [recovery bucket](spec/03-bucket-layout.md#45-account-recovery-bucket) holds immutable snapshots and deltas.
A cold start checks the complete history up to the live generation.
A pod that missed later generations rereads the record of the last one it confirmed, verifies it with the archive's trusted keys and client history, and checks only the history after it.
It keeps that generation in memory only, so a restart checks the complete history again.
Keep the historical client configuration for every change in the epoch.

`-account-provisioning` selects the mode in `serve` and defaults to `restricted`.
`margit-store account add` calls the resolver for an operator request on a version 2 directory, and requires the same flag explicitly.
It needs the pin of the epoch, and it prints the account ID only after the archive confirmed the binding.
With the ID it prints the epoch, number and digest of the live generation, which a later recovery needs as evidence.
The output counts only if the command exits with status 0.
After any failure once it has begun to read the directory, it tells the operator to check independent evidence before another run, because a new process doesn't know which records this one found.

An [offline replay](spec/03-bucket-layout.md#46-offline-replay-of-an-epoch) can rebuild the last archived generation of a fenced epoch from the recovery bucket.
If the live bucket is lost, replay requires independently retained verification keys and client history.
It is only the first step of a recovery, because the archive can't show that its last records are missing.
[Reconciliation](spec/03-bucket-layout.md#47-reconciliation-with-the-live-directory) then compares the result with the live directory.
It accepts an exact match, or exports a live generation that is the one valid successor and replays again.
Before the export it checks that the epoch would still end cleanly with the new record, because the record can't be removed afterwards.
It refuses every other state, including a missing or older live directory, and never writes to the live bucket.
Both steps need every writer fenced.
They look for records only at the two generations after the last one, so evidence retained outside both buckets must still show that the history is complete.
A third step [checks the first generation of a new epoch](spec/03-bucket-layout.md#48-the-first-generation-of-a-recovered-epoch) against the generation it continues.
It accepts a version 1 or 2 parent and requires version 2 for the new epoch, with the same clients, bindings and suspension records.
It only compares two signed directories, and trusts no retired or revoked key.
A last step [publishes the new epoch](spec/03-bucket-layout.md#49-publication-of-a-recovered-epoch) over a sound live directory.
It repeats the reconciliation and requires the exact parent that independent evidence names.
On every run it also applies what its repository already knows about the parent epoch.
It then records the audit intent, replaces the parent with a conditional write, exports the first record of the new epoch and replays that epoch.
Running it again after a lost reply or an incomplete export completes the generation that landed.
The same inputs still work if the first run exported a parent that changed the clients, even if that export lands during the second run.
It reads the first record of the new epoch before it exports one, so it never writes over a delete marker that the store reports.
If that archive holds a conflicting record or reports a delete marker, the repository refuses every later run, even after a repair, until an investigation and a restart.
An outage doesn't have that effect.
The repository still remembers a record that it exported or found before the outage, and refuses every later run if that record is gone.
Once it has confirmed the first record of the new epoch, it also refuses every later run if the live directory or its intent was replaced, even if the archive holds a matching record.
It refuses a missing or an old live directory.
[`margit-store account recover`](recovery.md#recover-the-account-directory) runs these steps.
It takes both pins and the evidence from the operator, never from a bucket, and generates a new pin only in a separate step that contacts no bucket.
With `-check-capacity-file` it only checks whether a downloaded version 1 directory matches the evidence, is signed by trusted keys and fits in version 2.
It verifies the signatures before it decodes the directory, reads only the public keys from the live bucket, and writes and signs nothing.
A pod reads its pin at startup, so a new pin needs a restart.

The three sign-in flows (storage login, CLI exchange and browser session) share one optional account policy, `oidc.AccountPolicy`.
Its two hooks fail closed ([Spec 9](spec/09-auth.md#77-account-checks-at-sign-in)):

- `Admit` runs after OIDC verification and before a credential exists.
- `Confirm` runs after the credential and its audit event exist and before anyone receives it.
  It gets the ID token's `iat` and the credential's issue time, and must read the directory without a cache.

When a hook refuses a web UI sign-in, the forge shows a 403 page and sets no session cookie.
A forge secret that storage refuses is a 503 page, because the person can't fix it.

`accountPolicy` in `cmd/margit-store` implements both hooks with the resolver's `SignIn` and `Confirm`.
Only a refusal by the resolver refuses the login.
Every other error, such as an issuer that isn't the directory's or an unavailable directory, archive or audit log, means there is no decision.
A new binding's audit intent has the ID that the pod gave the HTTP request.

`serve` turns accounts on with `-account-pin-file` ([Spec 9](spec/09-auth.md#78-turning-accounts-on)).

- One version 2 `accounts.Repository` serves the sign-in policy, the caller route, the suspension routes, and the credential checker that tokens, sessions and the active accounts route share.
  A pod that suspends an account therefore refuses its credentials at once, and the other pods do so within 10 seconds.
- If the pin doesn't match the issuer and the client IDs of the `-oidc-` flags, there is no repository.
  `closedAccounts` takes its place in the policy, the caller route, the suspension routes and the credential checker, and never reaches a decision about a person.
  `oidc.Closed` replaces the discovered provider, so a wrong issuer can't stop startup.
  Only a discovered provider supplies the issuer for `GET /-/auth/config`.
  A closed pod returns 500 there, before the CLI can start a device login with the wrong issuer or client.
  A browser callback still checks the login cookie and clears it on a matching state, but the pod never exchanges the code.
  The suspension routes return 500 to every host admin.
  The other requests of service accounts, anonymous requests and logout need neither discovery nor the directory.
- Opening it sends no request, so an outage of either bucket's account objects can't stop startup.
- Its live store renews its credentials like the pod's other store client, and refuses the access key of the archive for every request.
  The archive credentials are read once at startup.
  Errors of both stores leave out the SDK's text, which can hold secrets.
- Before a bind, or an export of a generation without a record, the pod checks that the archive still has a default retention.
  A failure counts as an outage and nothing is written.
  Otherwise the bind would go live, its record would be refused, and the pod would refuse every account until a restart.
  Before exporting, the pod reads the record key again because another request can confirm the record during the bucket check.
- A pod that finds an existing record checks its bytes and the COMPLIANCE retention of that object version.
  It needs no check of the bucket default and never writes the record again, because that could hide a loss after the read.
  The pod can reuse the confirmation for identical directory bytes, but checks the record again before replacing the directory.

`internal/accounts` also has a codec for [directory version 2](spec/04-formats.md#595-version-2), which holds [suspension records](spec/04-formats.md#594-account-state-records).
It checks that a suspension or a reactivation changes the record of exactly one account, and that no other change touches these records.
The directory version cannot change within an epoch.
[Archive records](spec/04-formats.md#510-account-archive-records) have the version of their directory, and a version 2 delta holds only the state record that changed.
The archive code, including offline replay and reconciliation, handles one version per epoch.
Its caller selects version 2 explicitly, and it refuses a directory or a record of the other version.
A separate constructor gives a repository for version 2 directories, which can initialize, load, bind, change clients, re-sign, and suspend or reactivate an account.
A suspension or a reactivation changes the state record of one account, and every other write keeps them all.
A reactivation names the event ID of the suspension it lifts, so a delayed request cannot lift a newer one.
It moves the account's cutoff to at least one minute from now, so older credentials stay refused.
The repository checks the change against the generation it replaces, and refuses one that doesn't apply before it writes an audit event.
It records the administrator and token ID it is given.
`accounts.Administrator` is its caller for suspensions and reactivations ([Spec 3](spec/03-bucket-layout.md#44-account-directory)).
It resolves the subject to an account, checks the administrator's own account in the generation each write replaces, and rejects self-reactivation.
After a failed write it compares the event ID in the account's confirmed state record with the one before the write and with the one of the intent it recorded for that write.
Only the latter shows that the change is its own.
It never reads an intent again to find out, because the audit log or the archive could return another signed intent with the same event ID.
An attempt that sent no write has a known outcome, even if it recorded an intent, and a failed reread doesn't replace its error.
It expects a caller that already checked `host:admin`, which the two suspension routes of the Storage API do.
Before that repository uses a generation it has not confirmed, or replaces one, it looks for the next one in the archive ([Spec 3](spec/03-bucket-layout.md#44-account-directory)).
If the archive holds it and the live directory has not advanced, the live directory was restored from an old copy, and the repository refuses it.
It also refuses to initialize a directory whose first generation is already archived.
If the record it looks for is missing, it also looks one generation further on.
A record there shows that the archive lost the one before it, unless other writers archived both in the meantime, so the repository looks for the missing one again.
If that is still absent, the repository refuses every generation until a restart, because a new generation would hide the loss.
In both versions, a repository never uses or replaces a generation below the highest one it has confirmed or found in the archive, even when the archive went back too.
A record counts as soon as any archive operation finds it, even while the lookup of its retention still runs and even if the operation then fails.
A repository never exports a record it already knew about, and permanently refuses a second envelope or signed intent at the generation it confirmed last, or an adjacent generation that doesn't chain to it.
In version 2 it reads the key of a record before every export, writes only if the store says that the key does not exist, and refuses every generation until a restart if a delete marker hides the record.
That read also compares the record with the expected bytes, so a match needs no second read, and a difference makes the repository refuse every generation until a restart.
If a read finds no record where the repository knew one before the read began, the record was lost, and the repository refuses every generation until a restart.
Reconciliation applies the same knowledge before it exports or succeeds, and evidence that is missing, invalid or in conflict makes the repository refuse every generation until a restart.
A successful reconciliation confirms the live generation for the repository.
Loads and reconciliation check what they already know before the next request, so an outage can't hide a proven loss or conflict.
During a load, reconciliation or recovery, replay compares the predecessor's envelope digest with the one in the verified directory before it reads a key to verify the record.
Reconciliation checks the first missing record against the list of client changes before it tries to verify a live successor for export.
The repository does not enforce suspensions itself.
Only such a repository or a published recovery writes a live version 2 directory.
`margit-store account init` creates a new directory in version 2, and no command creates one in version 1.
`margit-store account confirm-init` finishes an interrupted initialization.
It expects version 2 unless the operator states version 1, for a directory that an older build initialized.
Only a published recovery moves a version 1 directory to version 2.
Neither command enables accounts.
With accounts enabled, `serve` reads and writes only version 2.

`GET /-/api/v1/caller` tells a signed-in caller its kind, subject and account ID ([ADR 0081](adr/0081-caller-identity.md)).
For a human it looks the account up in the current confirmed directory and never binds one.
Without an account the ID is null, and a directory that can't be read or confirmed is an error.
A request with a body gets the same body checks as on every other route, and any field in it is refused.
With accounts off, the ID is null for every human.

At most 4 lookups run at once per pod, and a lookup has no time limit beyond its request and the limit on each store request.
A cold start can take longer than 30 seconds, because it reads and verifies one archive record per generation in order.
The pod keeps nothing from a check that is cut off, so requests that give up early never warm it.
So `serve` loads the directory at startup with `accounts.Repository.WarmUp`, on a context that lives as long as the process.
Git access for service accounts runs meanwhile, and `/readyz` doesn't wait for the load ([ADR 0079](adr/0079-storage-account-directory.md)).

The warm-up tries again after a transient failure.
It waits up to 32 seconds between attempts and ends when the directory is confirmed, the process stops or the archive's evidence makes the repository refuse every generation.
It also tries again after a missing or rolled-back directory, because an operator can repair that while the pod runs.
If another call finds a later generation in the archive during a load, the repository may keep no confirmation, and the warm-up then tries again too.
Its log names the kind of failure without the text of the store's error.

`POST /-/api/v1/repos/{org}/{repo}/active-accounts` tells the forge which of up to 100 account IDs are active ([ADR 0084](adr/0084-reviewer-search-and-assignment.md)).

- It needs the token of a human with an account and write access to the repository, and a client secret that only the forge has.
  Both are checked before the body is read.
- A wrong client secret has an error code of its own, so the forge can tell it from a caller without access.
- Unknown and suspended accounts are both left out, and the answer says nothing about what an account may access.
- The pod's one `accounts.CredentialChecker` supplies the account state, from the same copy of the directory as its credential checks.
  Without a recent copy it fails, and never returns a shorter list.
- `serve` reads the client secret from `-reviewer-secret-file`, and a second one from `-previous-reviewer-secret-file` while it rotates.
  Both flags need `-account-pin-file`.
  Without a secret the pod starts as usual and the route refuses every request.
  The same secret opens the [session route](#authentication) for active accounts.
- A pod refuses to start if a reviewer secret equals a session secret or the OIDC client secret, so none of those opens this route.

`internal/authn/forgeclient` verifies the credential that a forge will send with review requests ([ADR 0087](adr/0087-review-storage.md#forge-credential)).

- `serve` reads the clients from `-forge-clients-file`, with digests of their secrets and the IDs of the repositories each may act on.
  The registration, moved versions, automatic versions, merge, cancellation, merge receipt and merge ticket routes require the credential.
  Without the file they refuse every request, those for a person's registrations and merges only after the caller's own checks.
- A pod refuses to start if a client's secret is also a session secret, a reviewer secret or the OIDC client secret.
- The credential has its own header and is never an access token.

`internal/wal` can commit a registration of a pull request with its first version, or of a later version, and its records in the review index with one CAS ([Spec 5](spec/05-wal.md#34-registrations)).
Only `internal/usecases/register` calls it, and no release can enable review.

- `(*Writer).CheckReview` refuses a request unless its marker, the pod's and the manifest's are the same and the index is complete.
- The writer refuses a registration that would grow the manifest past 2 MiB, as it does a push ([ADR 0102](adr/0102-registration-manifest-cap.md)).
- It makes one attempt and checks neither the branch tips, the merge base nor the limits of a version, which `internal/usecases/register` does.
- `(*Writer).ReviewReads` returns a reader for one request, which keeps up to 16 MiB of index nodes, and up to 1 MiB more from the caller's lookups, so that the commit doesn't read them again.

`(*Writer).EnableReview` in `internal/wal` turns on review storage for a repository, with a new index that has a record for each ref ([Spec 4](spec/04-formats.md#47-enablereview)).
Only `margit-store review enable` calls it, which no release has yet.

- The nodes, the signed entry and the manifest go up in that order, and one CAS makes them live.
- It makes one attempt.
  GC deletes the nodes of an attempt that didn't commit.
- The command takes the marker from the pods' marker file.
  It refuses a repository that already has review state, and then loads the account directory as `account add` does, which can export a missing archive record.
  It can't check the flags of the pods.

`internal/usecases/register` registers a pull request with its first version and each later version, and reads a registration back by its IDs ([ADR 0087](adr/0087-review-storage.md#operations)).
It has three routes, which all need the forge credential for the repository.

- `GET /-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/versions/{version_id}` needs the Bearer token of a person or service who may read the repository, and the forge credential for that repository.
  It takes the repository ID and the marker in the query.
- It answers from the manifest that authorized the caller and doesn't read a newer one, which can be private.
- A complete index without the registration is 404 with the code `not_registered`.
  Another repository ID, another marker or an incomplete index is 409, and an index that can't be read is 500, so neither looks like a missing registration.
- It runs no git and takes no read slot.
  The request ends it, and each node read has a limit of 10 seconds.

- `POST /-/api/v1/repos/{org}/{repo}/review/pull-requests` registers a pull request with its first version, and `POST` to `/{pull_request_id}/versions` below it a later version.
  Both need the Bearer token of a person with `Write` and the human account that authentication returned ([ADR 0088](adr/0088-checked-account.md)).
- Authorizing an attempt again means running the same check as for the request itself, on the credential, the account, the repository's name and its current manifest.
  A failed check is answered as 401, 403, 404 or 500 and never as an outcome of the commit.
- A refusal, other values under an ID, a lost race and a full manifest are 409 with a code each, and an unknown outcome is 503 with the code `outcome_unknown` ([Spec 13](spec/13-storage-api.md#451-registering)).
  The forge ends a pending registration after some of these and keeps it after others.
  A 409 without one of these codes can come from a proxy and proves nothing, so the forge keeps the registration pending.
- A time limit before the CAS, the one-day bound on a commit included, is 503 without a code.
- Git takes a read slot, inside the cache's lock.
  A registration that exists needs none.

`POST /-/sessions/register-pull-request` and `POST /-/sessions/register-version` do the same for a person with a [browser session](#authentication) ([ADR 0090](adr/0090-browser-review-actions.md), [Spec 13](spec/13-storage-api.md#143-registering)).

- They take the forge's session secret, the session, the forge client credential and the account that the forge expects.
- `internal/authn/oidc` checks the session secret and the body, and `storageapi.SessionRegistrar` registers through `internal/usecases/register` with the pod's read slots.
- `serve` gives it a function that makes every check of `/-/sessions/write-access` and compares the account.
  That function runs for the request and again each time an attempt authorizes its caller.
- An error of that function is answered like one from the write access route, even if it looks like an outcome of the commit.
- The entry records the session's ID as the token ID, and neither route returns a token.

The code that registers works as follows.

- The opener and the author are the account and subject that authentication returned.
- Each CAS attempt reads the manifest again and checks the marker, both branch tips, the merge base and the limits against it.
- Each attempt also asks its caller to authorize the request again, before these checks and before it commits or returns an existing registration, and stops unless the answer names the same account, subject and token.
  An error from that authorization ends the request, and only a lost CAS leads to another attempt.
- An attempt has 60 seconds for everything before its commit, the wait for the cache and git included.
  A request makes at most 6 attempts, and starts none more than 10 seconds after the first.
- The same request by the same login returns the existing registration and writes nothing, also when the manifest is at its cap.
- A refusal for the manifest cap ends the request without a retry.
  It doesn't show that no other request registered the same IDs.

`(Registrar).Movements` says for a list of registered versions whether each of their two branches has moved since the registration, and the `seq` of its last move ([Spec 5](spec/05-wal.md#344-reading-branch-movement), [ADR 0112](adr/0112-automatic-pull-request-versions.md)).
`getMovedVersions` in `internal/transport/storageapi/movedversions.go` calls it.

- It takes every answer from the one manifest that its caller authorized, runs no git, and reads each index node once per request up to the limits of `ReviewReads`.
- It compares the ref record with the `seq` of the version's own record, for a version of either kind, so a branch that moved away and back counts as moved.
- One version that it can't answer for ends the request, and so does an index that contradicts itself or the tips in the manifest.
  A ref record with a `seq` below 2 is such a contradiction, because `seq` 1 creates the repository.
  An automatic version whose source hasn't moved must name the `seq` of that branch's ref record as its `source_seq`.
- It refuses an empty list, which names no repository ID or marker to check.
- The result names no ref, commit or person.
- It sets no limit on the list, so a route that calls it has to.

`(Registrar).CheckAutomatic` decides what one manifest says about a forge client's request for an automatic version ([Spec 5](spec/05-wal.md#345-deciding-on-an-automatic-version), [ADR 0112](adr/0112-automatic-pull-request-versions.md#storage-routes)).

- It returns the registered version for a repeated request, a refusal, or the current tips, which still need the merge base, the limits and the manifest cap checked.
- `ErrSourceSeqAhead` and `ErrSuperseded` are separate errors, because only the second is final.
- It makes the checks of `Movements` on the previous version, and on the registered one before it repeats an answer.
  An index that fails them, whose source move record doesn't fit, or whose previous version follows the requested one gives an error that is no decision.
  So does a source move record, or an automatic version that it read, with a `source_seq` below 5.
- Its caller passes the client ID from the authenticated credential, and has checked that the client may add automatic versions to the repository.
- It runs no git and writes nothing.

`(Registrar).eligibleAutomatic` calls it and then checks the tips that it returned, on the same snapshot.

- It shares the git comparison and the count of introducer records with a person's registration, the pod's read slots included.
  Only a request that gets the current tips from `CheckAutomatic` reaches git.
- Tips without a merge base and a version over a limit give `ErrRefused`.
  A failure of git, the cache, a slot or an index read gives another error, which can name a commit, so a route must not return its text.
- It writes nothing and doesn't check the manifest cap.

`(Registrar).Automatic` reads one guarded snapshot and gives `eligibleAutomatic` up to 60 seconds including that read.
A replay returns the stored comparison without a write.
For a new version, the WAL writer gets the checked tips and merge base, the same snapshot and the same cache of review index reads.
It checks the manifest cap and has its own 60 seconds for one commit attempt.
If the compare-and-swap loses, `Automatic` returns `wal.ErrConflict`.
Only a new call reads a fresh snapshot and repeats the checks.

POST `/-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/automatic-versions` uses the same `automaticForge` checks as the poll below ([Spec 13](spec/13-storage-api.md#453-automatic-versions)).
After the initial manifest check and the body, `(Registrar).Automatic` takes a fresh snapshot for the registration.
The forge supplies the IDs, marker and source sequence.
Storage supplies the commits and takes the client ID from the credential.

`getMovedVersions` answers POST `/-/api/v1/repos/{org}/{repo}/review/moved-versions` ([Spec 13](spec/13-storage-api.md#452-moved-versions)).

- `admitForge` checks the forge credential as for a merge ticket.
  It then asks `storageapi.Config.AutomaticVersions` whether that client may use the routes for automatic versions of this repository ID, and only then reads the manifest and the body.
- Without that function it refuses every client, with the 403 of a missing repository.
  `serve` supplies `forgeclient.Clients.AutomaticVersions`, which checks the client's `automatic_versions` list for both routes.
  The list defaults to empty and can only name IDs in the same client's `repositories`.
- One request takes 1 to 100 versions.
  The reads of the index have 30 seconds together.
  In the [measured rounds](performance.md#round-results) over 1,000 open pull requests, the most expensive request read 26 index nodes with 100 versions per request and 101 with 1,000.
  At 1 second per read, that is 26 and 101 seconds (calculated), so 100 versions fit in that case and 1,000 don't.
  Another index or a slower store can need more, so the limit doesn't guarantee an answer in time.
- The reads of the manifest and the index have the time limits and the statuses of the routes for receipts.
- A 400 has one fixed message for every body that the decoder refuses.
  The decoder takes null for a missing value, which is a 422.
- No error or log line holds a value of the request except the repository ID.
  If the lookup of the name fails, `admitForge` logs the kind of failure without the text of the error, which holds the name, on every route that takes only the forge credential.

`GetMovedVersions` in `pkg/client/movedversions.go` asks this route.
The forge uses `pulls.AskMoved` for each question in a source poll.

- It sends only the forge credential, never the client's token or a cookie, with the same rules for the server, redirects and the transport as `GetMergeReceipt`.
- It sends the request once and refuses a malformed one, or one without 1 to 100 versions, before it sends anything.
- It returns an answer only if that names the repository ID and the marker of the request and has every value for each version, in the order of the request.
  A missing or null value is an error, because it would otherwise look like a branch that hasn't moved.
  So is a sequence below 2, because sequence 1 creates the repository, and so are two different answers for a version that the request repeats.
- Its errors hold no text from the answer and no value of the request.

`RegisterAutomaticVersion` in `pkg/client/automaticversion.go` sends the request once with the same credential and transport checks as `GetMovedVersions`.
It accepts a 200 only for the requested repository, marker, pull request, version, previous version and source move, with a commit ID for each tip and the merge base.
After a send, only a 409 with a complete error body and a code of that route proves that this attempt registered nothing.
Every other failure gives `client.ErrOutcomeUnknown`, because a proxy can lose or replace an answer after the commit.

`pkg/client` has a method of `Client` for each of the three routes that take a token, and `RegisterPullRequest` and `RegisterVersion` of `Sessions` for the two that take a browser session.
`internal/forge/pulls` calls them when it has the forge's own credential, which `margit-forge` reads from `-forge-credential-file` ([Forge pull requests](#forge-pull-requests)).
It calls the two of `Sessions` only from `PostOpen` and `PostRefresh`, which the [web UI](#web-ui)'s forms to open and refresh use.

- The caller passes the whole registration it expects, and a method succeeds only if storage answers with every value of it.
  Ref names are compared by their raw bytes.
- `RegisterPullRequest` and `RegisterVersion` send their request once.
  Only the codes in [Spec 13](spec/13-storage-api.md#451-registering) that prove a refusal, each with its own status and in a whole error body, count as one.
  Every other answer and a lost reply are `ErrOutcomeUnknown`, also a 401, a 403 and a 409 without a code.
  The methods of `Sessions` share this code, so an ended session, `write_denied` and a pod without the route leave the outcome unknown too.
  Only the methods of `Sessions` report the code `write_denied`, because the token routes never send it.
- The methods of `Sessions` send the author's account from the expected registration as `account_id`, and return no token.
  They look nothing up, because `GetRegistration` accepts the session's read token.
- Values that storage would refuse for their form are refused before anything is sent, so the outcome is known.
  That includes the organization and repository names of [Spec 6](spec/06-names.md#2-name-rules).
  `pkg/client` can't import storage's checks and repeats them, and `TestClientRegistrationForms` and `TestClientRegistrationNames` compare the two.
- The values are checked before a ref is copied or an ID goes into a path, so an oversized one is refused without a copy.
  The refs are copied before the token source runs, so a change to the caller's slices changes neither the request nor the expected answer.
- Both credentials go only to an `https` origin and never to a redirect.
  No error holds text from a response, the transport or the token source, which could echo them, but a cancellation or a deadline stays recognizable.
- An access token that is over 4096 bytes or isn't `mgt_` and canonical unpadded base64url is refused before anything is sent.
  Go refuses to send some of these, and storage answers 401 to the rest, and either would leave the registration pending.
  This checks syntax only.
  Storage alone parses the decoded token and verifies its MAC, claims and revocation, and a 401 from those checks is still `ErrOutcomeUnknown`.
- The client reads at most 64 KiB of an answer.
  It sets no deadline, so the caller's context or `http.Client` has to.

`reviewindex.CheckEligible` decides from the index whether an account may approve a registered version ([Spec 4](spec/04-formats.md#3513-checking-an-approval), [ADR 0086](adr/0086-approval-attestations.md)).
It refuses if a record it needs is missing, and fails if a node can't be read or a record is invalid.
`(*wal.Writer).ApproveWithReads` calls it.

`reviewindex.EvaluateMerge` returns the approvals that can count for a merge into a branch that requires them ([Spec 4](spec/04-formats.md#3514-counting-approvals-for-a-merge)).
It shares the version checks with `CheckEligible`, and leaves out the opener, everyone who introduced a proposed commit, and withdrawn approvals.
`(*accounts.CredentialChecker).CountApprovals` then checks the accounts in the result and returns how many approvals count.

- It decides about all of them from one copy of the directory, the one that the pod's credential checks use.
- If the opener or someone who introduced a commit has no account, it refuses the merge.
  A suspended one stays excluded and doesn't block it.
- An approval doesn't count if its reviewer has no account or is suspended, or if its credential was issued before the account's cutoff.
- Without a recent copy it fails, and the merge must not commit.

`internal/usecases/decide` calls both again for each attempt of a merge into a branch that requires approvals.

`(*wal.Writer).ApproveWithReads` and `(*wal.Writer).WithdrawWithReads` commit a decision, its record and its receipt with one CAS ([Spec 5](spec/05-wal.md#35-approvals-and-withdrawals), [ADR 0087](adr/0087-review-storage.md#operations)).
Only `internal/usecases/decide` calls them.

- Each call makes one attempt on the snapshot it gets.
  It checks the marker and the index, then looks for a receipt.
  It checks a new approval with `CheckEligible`, and a new withdrawal only for the registration of its pull request and version.
  For a new withdrawal, a missing version gives `ErrNotRegistered`.
  A version without its pull request is a damaged index and gives `reviewindex.ErrRecord`.
  So does a version that the pull request names as its first, if it is missing or automatic.
- They take the person and the token from the authenticated actor and compute the request digest themselves.
- The same request returns its receipt and writes nothing, and another request under the same operation ID gives `ErrOperationReused`.
- `ErrConflict`, `ErrManifestTooLarge` and every other error before the CAS mean that the call committed nothing.
  After `ErrUnknownOutcome`, only the same request on a newer snapshot can find the receipt.
- The caller checks the account, its access and the repository ID, lists the proposed commits with git, and calls again after a conflict.
- An approval that would grow the manifest past 2 MiB gives `ErrManifestTooLarge` ([ADR 0106](adr/0106-approval-manifest-cap.md)).
  This check comes last, after the uploads, so a request with a receipt still gets it at the cap.
  The refusal doesn't show that no other request with the same operation ID committed.
- A withdrawal has no cap, and a stale version or a missing approval doesn't stop it.

`(*wal.Writer).CancelMergeWithReads` commits the cancellation of a merge and its receipt with one CAS ([Spec 5](spec/05-wal.md#36-merge-cancellations), [ADR 0101](adr/0101-forge-cancellation-actor.md)).
Only `internal/usecases/decide` calls it.

- It takes the authenticated forge client, the ID of the HTTP request and the binding, and makes one attempt on the snapshot it gets.
- It refuses a binding of another client or repository, or with another digest than its values have.
  Then it looks for a receipt under the client and operation ID, where a merge puts its own.
- It doesn't check the registration, because the forge must be able to cancel a merge that storage refused or never received.
- A cancellation that would grow the manifest past 2 MiB gives `ErrManifestTooLarge` ([ADR 0107](adr/0107-merge-manifest-cap.md)).
  Unlike for an approval, this check comes before the uploads, because the forge repeats a refused cancellation without a limit.
  A manifest with fewer than 256 entries and fewer than 16 packs can stay full even when maintenance is healthy.
  Deleting unused refs can free space, or a withdrawal can bring the entry count to the compaction threshold.
  Storage only refuses and leaves no receipt.
  The forge keeps the pull request reserved until it has a receipt ([Forge pull requests](#forge-pull-requests)).
- Its caller checks the forge credential and calls again after a conflict, with the same request ID.
  It passes the same `ReviewReads` to every call, so a retry reuses the nodes that earlier ones read.

`(*wal.Writer).Merge` commits a fast-forward merge with one CAS, which moves the target branch and writes the entry and the receipt ([Spec 5](spec/05-wal.md#37-merges), [ADR 0087](adr/0087-review-storage.md#operations)).
Only `internal/usecases/decide` calls it.

- It takes the authenticated person and forge client and the binding, and makes one attempt on the snapshot it gets.
- It checks the binding, the marker, the index and the digest, and then looks for a receipt.
  The receipt can be that of a cancellation, so the caller has to look at its outcome.
- A new merge needs both branches at the commits in the binding, in the manifest that the CAS replaces.
  `reviewindex.CheckMergeVersion` then checks that the version is registered with the same values and that neither branch has moved since.
- It uploads no pack and runs no Git, because the source branch already reaches every commit.
  The registered merge base shows that the merge is a fast-forward.
- The manifest cap applies before the uploads, as for a cancellation.
- Its caller checks everything else on the same snapshot before each call: the credentials, the person's access, admission, the ref policy, the approvals with `EvaluateMerge` and `CountApprovals`, and the required checks.
  It looks for a receipt before it refuses a merge for admission, the policy, approvals or checks, and calls again after a conflict.

`(*wal.ReviewReads).MergeReceipt` and `(*wal.ReviewReads).MergeReceipts` get and list the receipts of one forge client, also those of cancellations ([Spec 5](spec/05-wal.md#38-reading-merge-receipts), [ADR 0087](adr/0087-review-storage.md#operations)).
The Storage API has a route for each, `getMerge` and `listMerges` in `internal/transport/storageapi/receipts.go` ([Spec 13](spec/13-storage-api.md#471-reading-receipts)).

- They read the index of the manifest they get, which comes from the guard, and write nothing.
- They compare no marker and accept an index with a gap, so they also work after a restore.
  A repository without a review index gives `ErrReviewUnavailable`, because that isn't the same as having no receipt.
- A list returns at most 100 receipts in the order of their operation IDs, and continues behind the last ID of the page before.
  `reviewindex.ForgeOperations` reads only the path to the first of them and the leaves up to the end of the page.
- `admitForge` checks the forge credential as for a cancellation and then reads the manifest, all before the body, the query and the IDs ([ADR 0108](adr/0108-merge-receipt-credentials.md)).
  A 401 has a challenge of its own, `Margit-Forge-Client realm="margit"`, because the routes refuse every Bearer token.
- The client ID for the lookup comes from the credential, so two clients can use the same operation ID and each gets its own receipt.
- The routes then compare the repository ID and read the index.
  The manifest and the index have 30 seconds each.
  Running out of time is 500 for the manifest, like any other failure to read it, and 503 for the index.
  A missing receipt is 404 with the code `receipt_not_found`, a repository without a review index is 409, and an index that can't be read is 500.
- The forge compares the binding and its marker with its own operation.

`issueMergeTicket` in `internal/transport/storageapi/mergeticket.go` gives a forge the ticket for a merge in the browser ([Spec 13](spec/13-storage-api.md#472-merge-tickets), [ADR 0092](adr/0092-browser-merge.md#ticket), [ADR 0110](adr/0110-merge-ticket-credential.md)).

- `admitForge` checks the forge credential and then reads the manifest, all before the body, with the challenge, the time limit and the 500 of the routes for receipts.
- Without `storageapi.Config.SealMergeTicket` the route is off and answers 501 after these checks.
  With `-browser-merge`, `serve` sets it to `authSetup.sealMergeTicket`, which passes the token key and the pod's clock to `token.SealMergeTicket` and wraps `token.ErrInvalid` in `storageapi.ErrInvalid`.
- The request has the whole binding.
  `decide.CheckBinding` checks it as for a cancellation, and `(*wal.Writer).CheckReview` compares the marker with that manifest.
- A 400 or 422 has a fixed message, and no error or log line holds a value of the request except the repository ID.
- It looks up no registration, writes nothing and trusts the forge that the merge is reserved.

`pkg/client` has a method for each of the two routes for receipts, one for the cancellation, one for the merge itself and one for the ticket.
In the forge, `pulls.RecoverMerge` calls the get and the cancellation, and the merge route calls `SubmitMerge` ([Forge pull requests](#forge-pull-requests)).
With `-browser-merge`, the forge calls `IssueMergeTicket` through `pulls.MergeTicket` when the person who reserved the merge follows the confirmation link.

- `GetMergeReceipt` takes the whole binding that the caller recorded before it sent the merge, and returns a receipt only if storage holds every value of it.
  Another binding under the same operation ID is `ErrReceiptMismatch`.
- `ListMergeReceipts` reads one page.
  It takes only the cursor from the `Link` header, and only if the rest of the link repeats the request, so it never requests a URL that the server names.
  It has no binding to compare a receipt with, so a list alone never settles a merge.
  Before the caller uses an outcome, it must compare the whole binding, digest included, with the one it recorded.
- `CancelMerge` sends the whole binding once and compares the receipt in the answer as `GetMergeReceipt` does.
  The receipt can be that of the merge, so the caller has to look at its outcome.
  A refusal with a 409 code proves only that this request recorded nothing, and after an unknown outcome or a lost reply the cancellation may have committed.
  The operation stays pending in both cases until a matching receipt ends it, and sending the same cancellation again is safe.
  After a restore, storage refuses every cancellation, but `GetMergeReceipt` still finds a receipt that storage holds.
  The client doesn't know the deadline and doesn't look for a receipt first.
  Its caller must do both, because a cancellation can't be undone ([ADR 0092](adr/0092-browser-merge.md#recovery)).
- `SubmitMerge` sends the whole binding once, with the forge credential and the token of the person in the binding, and compares the receipt in the same way.
  The receipt can be that of a cancellation.
  Only a 409 with a code of the route proves that this request recorded nothing.
  Every other answer, a lost reply and a receipt that doesn't match are `ErrOutcomeUnknown`, as for a registration.
  The operation stays pending after every error, because another request for it can still commit.
  It refuses a malformed access token, and a name that storage never accepts, before it sends anything.
- `IssueMergeTicket` in `pkg/client/mergeticket.go` sends the whole binding and the deadline once, with only the forge credential, and returns the ticket.
  It refuses an answer whose ticket isn't 1 to 1,024 characters of canonical unpadded base64url, and can't check what the ticket holds.
  The operation stays pending after every error, and sending the same request again is safe because storage writes nothing.
  Storage alone checks the deadline.
- The client checks the form of a request digest and doesn't compute it.
  The forge computes it before it reserves the merge, and storage computes it again ([ADR 0100](adr/0100-review-request-digest.md#who-computes-it)).
- All of them refuse an answer with a malformed value, and those that return receipts refuse one of another repository or forge client.
  They also refuse a committed receipt that isn't a fast-forward, or whose source and target are the same commit, but accept a cancelled one.
- Only `SubmitMerge` reads the client's token and sends an `Authorization` header.
  The others don't, also after a 401, and none of them sends a cookie.
  The credentials go only to an `https` origin and never to a redirect.
- These rules hold only if the HTTP transport is trusted, because a custom `http.RoundTripper` sees the credentials and can change the request after `pkg/client` built it.
  It must not add credentials or cookies, follow a redirect, bypass HTTPS or certificate checks, or log credentials, and `client.New` states this for every method.
  The transport of an `oauth2` client breaks the first rule.
  A custom transport must not log or export the operation ID in a receipt URL either ([Spec 13](spec/13-storage-api.md#471-reading-receipts)).
  That ID is the last path segment of a lookup, and the cursor in the query and the `Link` header of a list.
  A custom transport must not log or export the body of a request or an answer, because these hold the binding and the ticket.
- A custom transport must not retry the POST of a merge, a cancellation, a registration, an account change, an approval or a [check report](#check-reports) either.
  The client sees only the last answer.
  If the first request gets a 503 with `outcome_unknown` and a retry gets a 409 with `merge_refused`, for example from a pod with another marker, `SubmitMerge` reports a refusal although the first request can still commit.
  The client clears `GetBody` on these requests, which keeps Go's own transport from sending the body again, but it can't stop a wrapper that buffers the body.
- Custom root CAs are supported, and so are wrappers for metrics or tracing that redact these values.
  With [tracing](#request-trace-recorder) on, `cmd/margit-forge` wraps Go's default transport in `tracedTransport` for both `client.New` and `client.NewSessions`.
  The wrapper can see the credentials and body.
  It passes each request to the default transport once, unchanged, and records only the fixed span name `storage.call` and its timing.
- None of them retries, and what a missing receipt means is left to the caller.
  Go's HTTP transport can still send the GET again if a reused connection closes before the answer, which is safe because the routes only read.
- No error holds text from the response, the transport or the token source, or a value of the binding.
  It has no request ID either, because a proxy can put such a value there.

`internal/usecases/decide` approves a version and withdraws an approval for an authenticated person ([Spec 5](spec/05-wal.md#351-who-may-decide)).
It has two routes, below `/-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/versions/{version_id}` ([Spec 13](spec/13-storage-api.md#46-approvals-and-withdrawals)).

- `POST .../approvals` and `POST .../withdrawals` need the access token of a person with an account, and take no forge credential.
- An approval needs `Write` before its body is read.
  A withdrawal needs `Write` or `Admin` there, because only its body says whose approval it is, and each attempt then checks the one that the approval needs.
- Authorizing an attempt again runs the same check as for a registration, and a failed one is never answered as an outcome of the commit.
- A request without `latest_withdrawal_seq` is 422, because the code below reads `0` as a statement that there is no withdrawal.
- A refusal, a reused operation ID, a lost race and a full manifest are 409 with a code each, and an unknown outcome is 503 with the code `outcome_unknown`.
- Git takes a read slot, as for a registration.

`ApproveVersion` in `pkg/client` sends one approval with the reviewer's access token.

- The caller stores the operation ID, destination, login and exact request before sending.
  The client requires an explicit withdrawal sequence, including zero to state there is none.
  Sequence 1 always creates the repository, so it can name neither a withdrawal nor an approval.
- A 200 must carry a receipt with the same repository ID, marker, operation ID, pull request ID and version ID, the expected reviewer account and a sequence after the stated withdrawal.
  The receipt says when storage recorded the approval.
  It can have gone stale or been withdrawn since.
- Only a 409 with one of the four refusal codes proves that this send recorded nothing.
  After any other failure once sent, the outcome stays unknown until the same request under the same login gets its receipt.
  A refusal on retry doesn't settle an earlier send.
- A custom transport must keep the operation ID out of logs, including the bodies of the request and response.
  Errors omit the request ID because a proxy can put the operation ID there.

The code that decides works as follows.

- The caller needs a human account.
  An approval also needs a token whose ID is a ULID, because that ID holds the issue time that the approval records.
- An approval and the withdrawal of one's own approval need `Write`, and the withdrawal of another person's approval needs `Admin`.
- Each attempt asks its caller to authorize the request before it reads the manifest and again before it calls the writer.
  It stops unless both answers name the same account, subject and token.
  The writer reads the index for `CheckEligible` after the second answer, so an approval can commit although access was lost during that read.
- For an approval, an attempt looks for the receipt first and then compares both branch tips with the request.
  Only then does it list the proposed commits with git, in a slot if the pod limits them.
  A request with a receipt, a request at other tips and a withdrawal run no git.
- An attempt has 60 seconds until it calls the writer, whose limits come on top.
- One `ReviewReads` serves the receipt lookup, the check of the patch, the writer and every retry, so a request doesn't read a node again that was kept.
- After a lost CAS, the next attempt repeats all of this on the newer manifest.
  A request makes at most 6 attempts, and starts none more than 10 seconds after the first.
- An unknown outcome ends the request, and the caller sends the same one again.

`decide.BrowserAccess` is the access check of an approval in the browser ([Spec 9](spec/09-auth.md#85-access-check-of-an-approval-in-the-browser), [ADR 0091](adr/0091-browser-approval.md#access-check)).
The routes below call `Check`.
`authSetup.useRepos` in `cmd/margit-store` builds it if `-review-forge-url` is set.

- `LatestWithdrawal` is for the callback, which has a verified ID token and no token ID yet ([ADR 0109](adr/0109-review-grant-event.md#when-it-is-written)).
  It checks access with the ID token's issue time, and refuses a subject whose revocation cutoff is still ahead of the pod's clock.
  It then reads the withdrawal from the index of the manifest that access was checked against.
- `Check` is for a confirmation, on every request and every authorization of a `decide.Caller`.
  It also refuses a confirmation that has expired since the request began, and returns the actor for the `Caller`.
  `main` passes it `token.ConfirmationLifetime`, because a use case can't import that package, and without a lifetime it refuses every confirmation.
- Both use the pod's revocation cache, credential checker, name cache, guard and authorizer, and keep no answer of their own.

`Decider.ApprovalPage` collects what the page shows ([Spec 9](spec/09-auth.md#86-data-of-the-approval-page)).

- It runs `BrowserAccess.Check` before it reads the manifest that it answers from, and again after Git and the index have answered, in the same 60 seconds as an attempt to approve.
- `register.Registrar.Get` reads the registration, and `reviewindex.CheckEligible` applies the rules that the commit applies later.
  Git lists the proposed commits in a slot, and only if both branches are at the registered tips.
- A version that the person can't approve still gives its data, with the reason in `Refusal`.
  `ErrAlreadyApproved` there means that their approval counts already.
- After the eligibility check, Git prints the patch from the registered merge base to the source commit, and then the counts that name the binary files.
  Both runs share one hold of the cache lock and one slot, and only happen if both branches are at the registered tips.
  There is no page if a count is malformed, or if only one of the two outputs is empty.
- `gitexec.Capture` stops Git once the patch passes 1 MiB.
  `ErrPatchNotShown` in `Refusal` then means that the page has no patch, as it does for a patch that isn't UTF-8.
- `ApprovalPatch.Text` has U+FFFD for bidirectional control characters, but keeps others such as CR and NUL.
  `reviewpage` makes those visible, because a browser shows a CR as a line break.
- Only the page refuses a second approval.
  `Decider.Approve` still takes one under a new operation ID, as the API does.
- `Decider.RequirePatch` makes each attempt of `Approve` refuse a patch that the page can't show, after the lookup of the receipt.
  It applies `CheckEligible` first, so Git doesn't compare with a merge base that isn't the registered one.
  Before that it looks up the approval, as the writer does, so the commit finds that path kept even if `CheckEligible` fills the 16 MiB.
  The approval page sets it, and the Storage API doesn't.

`reviewpage.Write` in `internal/transport/reviewpage` renders that data as the page of [Spec 9](spec/09-auth.md#87-the-approval-page).

- It takes the opened `ReviewConfirmation` too, for the name of the repository, the operation ID and the form token, and gives an error if the confirmation and the data differ.
- The page is rendered in memory before anything is sent, so an error leaves the response untouched and the caller answers it.
- `html/template` escapes every value.
  The template marks up the escapes of characters, so no repository text passes through a raw HTML type.
- Refs and the subject are shown in ASCII, and `decide` quotes the paths of binary files in ASCII, also one with a space at either end.
  The patch keeps letters of every script.
  Tabs, spaces at the end of a line and characters that a browser hides are escaped on the page, and `ApprovalPatch.Text` keeps them.
- Each line of the patch is an element that the style sheet numbers, so the rest of a wrapped line has no number.
- The style sheet is part of the page, and the security policy names its hash.

`reviewpage.NewHandler` serves the routes under `/-/review/` ([Spec 9](spec/09-auth.md#88-routes-of-the-approval-page)).
`-review-forge-url` turns them on, together with the callback below.
`checkReviewForgeURL` in `cmd/margit-store/review.go` refuses it without OIDC and accounts, or with the host of `-public-url`.
  `internal/origin` parses both URLs and writes them as a browser does.
  It refuses a host that a browser could read as another one, such as an IPv4 address with leading zeros.
The flag enables review nowhere, so the page and its form refuse a repository without review storage.

- `GET /-/review/approve` checks the five parameters and calls `Config.Start`.
  `GET /-/review/confirm` opens the cookie with `Config.Open`, and calls `Decider.ApprovalPage` and `Write`.
- A transport can't import the packages that implement `authn`, so `main` passes `oidc.StartApproval` as `Start` and `token.OpenConfirmation` as `Open`.
- The version, the person and the scope come from the opened confirmation, and nothing else in the request reaches `ApprovalPage`.
- `Config.ReadSlots` is the pod's channel of read slots, and the handler sets `Decider.Slot` to it.
  `main` takes the channel, the guard, the writer, the cache and Git from the configuration of the Storage API.
- The security headers are set before the request is routed, so error pages have them too.
- `POST /-/review/confirm` checks the origin, the cookie and the form, in that order, and then calls `Decider.Approve` ([Spec 9](spec/09-auth.md#881-submitting-the-form)).
    - `parseForm` accepts only what `Write` writes.
      The confirmation decides the operation ID, the IDs and the withdrawal, `BrowserAccess.Check` the account, and `Approve` compares the marker, the refs and the commits.
    - `Caller.Authorize` is `BrowserAccess.Check`, so each attempt checks the expiry, the revocations, the account and all three actions twice.
      `submit` calls it once before that, to compare the account in the form.
      That call and the form share 60 seconds, because the limits of `Approve` start later.
    - `NewHandler` sets `Decider.RequirePatch`.
    - `Config.Origin` is the origin of `-public-url` as `internal/origin` writes it, because a browser sends that spelling whatever the flag has.
    - A request that is sent again gets the first receipt from `Approve`, because its operation ID is in the cookie.
      The page therefore says only that the approval was recorded.

`GET /-/review/merge` starts the sign-in for a merge in the browser ([Spec 9](spec/09-auth.md#89-starting-a-sign-in-for-a-merge), [ADR 0092](adr/0092-browser-merge.md#confirmation)).

- `NewHandler` serves it only with `Config.Merge`.
  Storage's `-browser-merge` enables the ticket issuer, sign-in and confirmation together.
  It is off by default and requires `-review-forge-url` and `-forge-clients-file`.
  Before reporting readiness, `checkMergeRules` requires admission and the concrete `policy.RefChecker` in the configuration shared by the browser and the Storage API.
  Both apply these checks on every merge attempt.
- `MergeConfig.Open` is `token.OpenMergeTicket` and `MergeConfig.Start` is `oidc.StartMerge`, which needs `HandlerConfig.SealMergeLogin`.
  The code that sets them has to pass the pod's token keys and clock.
- The handler checks the method itself, because a `GET` pattern of `ServeMux` also matches HEAD.
- An error of `Open` can quote the ticket, so the handler logs a fixed reason in its place.
- Nothing is looked up.
  The checks of the person, the version and the forge client belong to the callback and the confirmation.

`internal/authn/oidc` completes the sign-in for an approval in the callback of the ordinary login, and shares its checks up to admission ([Spec 9](spec/09-auth.md#741-callback-of-a-sign-in-for-an-approval)).

- `HandlerConfig.Approvals` turns this on.
  Without `-review-forge-url`, `main` leaves it nil, so the callback refuses every such sign-in.
- The callback asks `LatestWithdrawal`, then `token.IssueConfirmation`, which seals the confirmation and writes the `ReviewGrant` event, and then the account policy.
  Only after all three does it set the `__Host-margit-review` cookie.
- `main` gives the access check and the lookup 30 seconds together, and refuses an answer that comes later.
- The package can't import `decide`, so `approvalError` in `cmd/margit-store` translates the errors of the access check, in this order:
    1. `decide.ErrNoAccess` to `oidc.ErrNoAccess` (404).
    1. `decide.ErrAccountRefused` and `decide.ErrNoAccount` to `oidc.ErrRefused` (403).
    1. Any other `authn.ErrUnauthenticated`, which here means a revoked subject, to `oidc.ErrInvalid` (400).
       `decide.ErrAccountRefused` wraps it too, so it has to come first.
    1. Every other error stays as it is, because there is no decision (500).

The same callback completes the sign-in for a merge ([Spec 9](spec/09-auth.md#742-callback-of-a-sign-in-for-a-merge)).

- `HandlerConfig.Merges` turns this on.
  `serve` sets it only with `-browser-merge`.
- The callback calls `CheckAccess`, `Covers` and `Issue`, and then the account policy.
  `CheckAccess` is `BrowserAccess.CheckSignIn`, which makes the checks of `LatestWithdrawal` and reads no review index.
  `Covers` is `forgeclient.Clients.Covers`, and `Issue` is `token.IssueMergeConfirmation`.
- The code that sets `Merges` has to run `CheckAccess` in `checkBrowserAccess`, as `main` does for an approval.
  It limits the check to 30 seconds, refuses a later answer and translates the errors with `approvalError`.
- The deadline is checked when the login state is opened, before the `ReviewGrant` event and before the cookie is set.
  The log line comes before the last check, because a log write can block.
- The callback doesn't compare the person with the request digest.
  `Merger.MergePage` does that, because the digest needs the registration.

`Merger.MergePage` in `internal/usecases/decide/mergepage.go` collects what the page for a merge will show and decides whether it may have a form ([Spec 9](spec/09-auth.md#810-data-of-the-merge-page)).

- `BrowserMerge` holds the principal and the ticket of the opened confirmation, and `Covers`, which is `forgeclient.Clients.Covers`.
- It checks the forge client, `BrowserAccess.Check` and the deadline, in that order, before it reads the manifest that it answers from and again after Git and the index have answered.
  `BrowserAccess.Lifetime` is that of an approval, so only the ticket's deadline limits a merge.
- It builds the binding from the registration, the manifest's marker, the ticket and the checked person, and `CheckBinding` compares its digest with the ticket's.
- It then checks the review marker and that the index is complete, and reads the receipt with `ReviewReads.MergeReceipt`, which gives an error for one that it can't decode.
  Without a receipt, it applies `Merger.checkRules`, which `Merge` uses too, and calls `wal.CheckMergeable`, which the writer calls before a commit.
- `Decider.approvalPatch` reads the patch, with the limits of the approval page.
- A merge that may not go on still gives its data, with the reason in `Refusal`.
  `ErrOtherMerge` there means that the ticket has another digest.
  `ErrMergeEnded` means a receipt with the same digest, and `wal.ErrOperationReused` one with another digest.
- It writes nothing and doesn't check the manifest size cap.

`Merger.ConfirmMerge` in `internal/usecases/decide/confirmmerge.go` commits the merge that a person confirmed on that page ([Spec 9](spec/09-auth.md#813-committing-a-confirmed-merge)).

- It makes attempts as `Merger.Merge` does, with the same limits.
  Each one runs `BrowserMerge.authorize` before it reads the manifest and again before it calls the writer.
- Each attempt builds the binding from the registration again and runs `Merger.checkMerge`, so the page and the commit apply the same rules in the same code.
  `checkMerge` reports a receipt in a result of its own, and `ConfirmMerge` then goes on to the writer, which answers from the receipt.
  An error always stops the merge, also one from admission or the ref policy that matches `ErrMergeEnded`.
- It copies the ticket and the principal before the first check.
  A change of the caller's request during a check or between attempts therefore can't change the operation or extend the deadline.
- For a new merge, `Decider.approvalPatch` then has to be able to show the patch.
  `Decider.RequirePatch` has no effect here, because the browser always requires it.
- One `wal.ReviewReads` serves the registration, the checks, the writer and every retry.
- It gets no value of the form.
  The route compares the form with the confirmation first, as described below.
- The caller has to look at the outcome in the receipt, which can be that of a cancellation.

`reviewpage.WriteMerge` renders that data as the page of [Spec 9](spec/09-auth.md#811-the-merge-page), with the template, the escapes and the headers of `Write`.

- `action` holds the words and the form's path, which are all that differ between the two pages apart from three fields of the form.
- It takes the opened `MergeConfirmation` too, and gives an error if the IDs, the forge client, the digest or the person differ from the data.
- Before it renders a form, `decide.CheckBinding` compares the digest with the values on the page once more.

`GET /-/review/merge/confirm` serves that page, and `Config.Merge` turns it on together with the sign-in ([Spec 9](spec/09-auth.md#812-route-of-the-merge-page)).

- `confirmMerge` opens the cookie with `MergeConfig.OpenConfirmation`, which is `token.OpenMergeConfirmation`, and calls `MergePage` and `WriteMerge`.
- `Config.Access` and `Config.Decider` serve both pages, so the merge page takes the same read slots.
  `MergeConfig.Merger` adds admission, the ref policy and the count of approvals, and `MergeConfig.Covers` the forge clients.
  The code that sets them has to use the parts that the Storage API's merge route uses.
- It checks the method itself, as the route that starts the sign-in does.
- `refuse` answers for both pages, and the route decides which action the message names.

`POST /-/review/merge/confirm` takes the form of that page, in `submitMerge` in `internal/transport/reviewpage/submitmerge.go` ([Spec 9](spec/09-auth.md#8121-submitting-the-merge-form)).

- It checks the origin, the cookie and the form, in that order, with `sameOrigin` and `readForm` of the approval form, and then calls `ConfirmMerge`.
- `matches` compares the form token, the IDs, the forge client and the digest with the confirmation.
  `decide.CheckBinding` then computes the digest from the values in the form and the subject of the confirmation.
  `ConfirmMerge` compares the registration and the checked account with the same digest, so they equal what the form holds.
- Unlike `submit`, it makes no access check of its own, because the digest already covers the account.
  The first check is part of the first attempt and of its 60 seconds.
- `writeMerged` has one page for a committed merge and one for a cancelled one, and any other outcome is an error.
- `refuseMerge` tests for `wal.ErrUnknownOutcome` first, and its page says that the merge is still pending.
  Every other message speaks only of this request, because another send of the form can have committed.
- `admission.ErrNoAccess` gets the 404 page of `decide.ErrNoAccess`, because its text names the repository.
  Every other refusal shows its reason, with the escapes and the `<mark>` of the merge page.

`internal/usecases/decide` also merges a version and cancels a merge ([Spec 5](spec/05-wal.md#371-who-may-merge)).
The Storage API has a route for each, `merge` and `cancelMerge` in `internal/transport/storageapi/merge.go`.
The routes for a cancellation, for merge receipts, for merge tickets, for moved versions and for automatic versions are the only ones whose entries in the route table take no principal.
`admitForge` checks the forge credential there instead, and refuses any `Authorization` header.
A cancellation keeps the Bearer challenge in its 401.

- `Merger.Merge` needs a person with `Write` and a forge client that may act on the repository.
  `Decider.CancelMerge` needs only the forge client, and its errors hold no client ID and no value of the binding.
- Both make attempts as above, with the same limits.
  Each attempt checks every credential twice, before it reads the manifest and before it calls the writer.
- Both check the binding and its digest once, before they copy the binding or check a credential.
- An attempt of a merge checks the marker and the index, and then looks for the receipt.
  A merge with a receipt gets it from the writer, whatever admission, the policy or the approvals say by now.
- For a new merge, it runs push admission, compares both branch tips and calls `CheckMerge` of the [ref checker](#ref-policy), all on the snapshot that the CAS replaces.
  Admission and the ref checker each get their own copy of the ref update, so neither can change what the other judges or what commits.
- Git takes a slot, once for the ancestry and once for the proposed commits.
  A merge into a branch without a rule runs no git.
- The caller has to look at the outcome in the receipt, which can be that of a cancellation.

`POST /-/api/v1/accounts/suspend` and `POST /-/api/v1/accounts/reactivate` let a signed-in host admin change the state of one account ([ADR 0083](adr/0083-account-suspension.md)).

- The request names the exact subject of the person's access tokens, and a reactivation also the event ID of the suspension it lifts.
- A change that doesn't apply, or that another change superseded, is 409 with the confirmed current state of the account.
  The request may have changed the account before the other change did.
- A change whose outcome the server can't establish is 503, even if no write was sent.
- Every other error means that the request changed nothing.
- At most 2 changes run at once per pod, because each attempt can read the whole directory.
  They have slots of their own, so caller lookups can't hold up a suspension.
  A request that gets no slot within 30 seconds is 429.
- With accounts on, `serve` gives the routes an `accounts.Administrator` over the pod's one repository, in every provisioning mode.
  With accounts off, both routes answer 501.

| Client | Credential |
|---|---|
| Human, web UI | OIDC authorization code flow through the forge, which ends in a session cookie. The forge exchanges it for a short-lived read token for each page |
| Human, storage login page | OIDC authorization code flow, which ends in a margit access token |
| Human, CLI | OIDC device flow through `margit auth login`, exchanged for a margit access token |
| git over HTTP | margit access token, as the Basic password or a Bearer header |
| Flux, Tekton, automation | margit access token for a service account |

- Access tokens are self-contained and MACed, so pods verify them without a session store.
- The browser session record and its logout marker share a ULID, with a distinct key for each.
  An exchange checks the record MAC and secret digest, normal revocations and an uncached marker GET before issuing a read token ([ADR 0075](adr/0075-browser-sessions.md)).
  An audit event precedes each grant and each attempt to create a marker.
  Exchanges leave no audit event.
- A session carries the user's repository scopes reduced to `read`, without groups or `host:admin`.
  They are fixed at sign-in, so a group change at the identity provider takes effect at the next one.
  If the forge sends `write: true` when it creates the session, the record also says which of those scopes had `write` or `admin` ([ADR 0090](adr/0090-browser-review-actions.md)).
  The session's tokens stay read-only either way, and `margit-forge` sends the field only when its pull request forms are on.
- `POST /-/sessions/write-access` answers whether a session's person may write to a repository, and returns only the repository ID.
  `token.Sessions.Principal` makes every check of an exchange, and `serve` then requires a human account and asks `Authorizer.Check` for `Write`.
  A refusal of either is 403 with the code `write_denied`.
  With accounts off, or when a check can't decide, the answer is 503.
  A missing repository is 404 with the message `repository not found`.
  `pkg/client` takes any other 404 from this route for a pod of an older version, which the forge reports as 503 ([Spec 13](spec/13-storage-api.md#141-write-access)).
- `POST /-/sessions/active-accounts` tells which of up to 100 account IDs are active, for a session whose person may write to the repository ([ADR 0095](adr/0095-browser-reviewer-assignment.md)).
  It needs the reviewer secret besides the session secret, and checks both before it reads the body.
  It then makes every check of the write access route, and asks the pod's one `accounts.CredentialChecker`.
  Without a decision about the accounts the answer is 503, and never a shorter list ([Spec 13](spec/13-storage-api.md#142-active-accounts)).
  `pkg/client` calls it with `Sessions.ActiveAccounts`, and tells a pod of an older version from a missing repository as above.
  `margit-forge` calls it for the [reviewers page](#web-ui).
- An exchange that starts after a confirmed logout fails on every pod.
  A read token issued before the logout works until it expires, at most 5 minutes later.
  Its ID is the session's, so revoking the ID or the subject ends the session and its tokens.
- Human tokens from the CLI and storage login live 8 hours.
  A browser session lasts 8 hours and its read tokens last at most 5 minutes.
  Service-account tokens live up to 366 days, because Flux and Tekton read them from Secrets and can't refresh them.
- Revocations live in one object, `auth/revocations`, which pods revalidate once their copy is 10 seconds old.
  A pod that can't read it refuses every token, so a revoked token never outlives a store outage.
- After the revocations, `token.Authenticator` and the session exchange can ask a `token.AccountChecker` about a human credential, by its exact subject and issue time ([ADR 0083](adr/0083-account-suspension.md)).
  A refusal is handled like a revoked credential, and an error is a failure that never lets the credential through.
  Service accounts, anonymous requests and logout never use the check.
- `accounts.CredentialChecker` makes that decision from the account directory.
  It refuses a suspended account, a credential issued before the account's cutoff and a human of another issuer.
  A human without an account passes, and the check never creates one.
- With its decision the check returns the account ID from the same copy of the directory, and `token.Authenticator` returns it next to the principal ([ADR 0088](adr/0088-checked-account.md)).
  The ID is empty for a human without an account, for service accounts and anonymous clients, and while the check is off.
  Smart HTTP and the Storage API pass it in `wal.Actor` to the WAL writer, which signs it as `actor_account_id` and uses the same value for every CAS retry.
  Nothing fills it in later from the subject, because a binding made after the request says nothing about who the request came from ([ADR 0086](adr/0086-approval-attestations.md)).
- All checks on a pod share one verified and archive-confirmed copy of the directory.
  They never use it once 10 seconds have passed since its read began, on the monotonic or the wall clock.
  A read found too old stays too old, even while it still runs and even if the wall clock steps back.
  So a confirmed suspension reaches every pod within 10 seconds of its commit, and a request that passed the check before that can finish.
- Without a recent copy the check fails, and an older copy never stands in for a failed read.
  It also fails on a version 1 directory, which can't record a suspension.
- The process shares one `accounts.Repository`, which keeps the highest generation that any read or write confirmed or found in the archive, and the archive's permanent refusal.
  A load refuses an older live directory, and a write never extends one.
  The check rereads when its copy is older than that generation.
  A new check fails immediately after a permanent refusal, even with a recent copy.
  A check already waiting for a read can wait until its timer fires, but cannot use the result after refusal.
- The reads for the check run on a context that lives as long as the process, so a request that gives up doesn't stop a long replay.
  Every store request in them has its own time limit, so a hung one can't block the check for good.
- With a version 2 repository, a cold pod finds a later generation in the archive and refuses a live directory that was restored to an older state.
  A pod that already confirmed the restored generation looks again only before a write, so the operator restarts every pod after a restore.
- `accounts.Resolver.Confirm` is the last step of a sign-in, between creating the credential and returning it ([Spec 9](spec/09-auth.md#65-confirming-a-sign-in)).
  It reads the directory again without the shared copy, and never binds a subject in any mode.
  It refuses a subject without an account, a suspended account, and an ID token or credential issued before the account's cutoff.
  Any failure to decide is an error of its own, and the caller returns no credential after either.
- `serve` runs the check and the confirmation only with `-account-pin-file`.
  A pod without it accepts a suspended person, so every pod needs the same account flags.

[Spec 9](spec/09-auth.md) defines tokens, revocation and OIDC.

### Signer keys

`auth/signer-keys` says which SSH key belongs to which account, so that the Storage API can say who signed a commit or a tag ([ADR 0104](adr/0104-ssh-commit-signatures.md)).
The [web UI](#web-ui) shows it as a label.

- `internal/sshsig` parses public keys and verifies the signatures that `ssh-keygen -Y sign` writes, for a fixed list of key types.
- `internal/signerkeys` reads and changes the one signed object that holds every key.
  A pod refuses an object that is missing, isn't signed by a trusted key, names another account directory or is older than one it has seen.
- `GET`, `POST` and `DELETE` on `/-/api/v1/signer-keys` let people list, add and remove their own keys, and let a host admin remove anyone's.
  Each request checks the caller's account against the live directory.
- Adding a key needs a signature by it over the server's public URL and the account ID, so nobody can register a public key that isn't theirs.
- A fingerprint belongs to one account for good.
  A removed key stays in the object, and only its own account can add it again.
- A retried change never writes over a change that somebody else made to the same key in the meantime.
- At most 4 of these requests run at once per pod, because each can read 16 MiB.
- Only `margit-store signer-keys init` creates the object.
  `sign` signs it again after a key rotation, and `restore` replaces it by a copy from a backup.
- `signatures=true` on the history, commit and compare routes, and the tags route, check signatures on request.
  Storage reads the objects with `git cat-file --batch`, at most 8 MiB for each request, and checks them after it has given the read slot back.
- Results use a copy of the keys that a pod revalidates after 10 seconds.
  When the keys can't be read, signatures are `unavailable` and the rest of the answer is the same.

### SSH login key proofs

`internal/sshlogin.VerifyProof` checks an SSHSIG proof against the submitted key using `internal/sshsig`.
The namespace is `margit-ssh-login` and the signed lines are `margit-ssh-login-v1`, the storage HTTPS origin and the account ID, each ending in LF ([ADR 0135](adr/0135-ssh-login-grants.md)).
A signer key proof cannot serve as a login key proof.
The key type must be enabled for login, with either RSA SHA-2 proof accepted for an enabled 3072-bit or 4096-bit RSA key ([ADR 0136](adr/0136-ssh-git-sessions.md)).
No route calls the verifier yet.

`internal/sshlogin.Validate` checks the [login registry format](spec/04-formats.md#513-ssh-login-keys) against the configured account directory ID.
Revocation frees an active slot and keeps the fingerprint and its owner in a tombstone.
The tombstone counts toward the registry's 8,192 keys and, unless exempt, the owner's 50.
Even without a grant, an active key reserves 4 KiB for renewal.
At the limit, 512 active entries and 7,680 tombstones of at most 192 bytes each leave 608 KiB of the 4 MiB budget for the header, framing and signatures.

`internal/sshlogin.Encode` signs the validated payload and checks its own signatures.
`Decode` limits the envelope to 4 MiB and checks both signatures with `signing.Verifier.VerifyTrusted` before decoding the payload one key at a time ([Spec 7](spec/07-signatures.md#33-ssh-login-keys)).
Storage does not yet read or write this registry in the bucket.

### Signing keys

NSA's December 2026 advisory lists EdDSA and every elliptic curve except P-384 and P-521 as dependencies to inventory and replace.
The reason hasn't been published, and experts disagree on whether these curves are weakened.
Where margit chooses a signature or MAC algorithm, it doesn't rely on Ed25519 or P-256.

| Data | Verified by | Algorithm |
|---|---|---|
| Access tokens | margit only | HMAC-SHA-384 |
| WAL entries, audit events, endorsements | Anyone, for as long as the data exists | ML-DSA-87 and ECDSA P-384 (hybrid), both must verify |

- Tokens stay inside one trust domain, so they need no public-key signature.
  An ML-DSA signature would also make each token several kilobytes, which breaks proxies with 8 KB header limits.
- WAL signatures have to hold for years and be checked by third parties, so they use public keys.
  The hybrid survives a break in either algorithm, including a bug in the much younger ML-DSA code.
- Private keys come from a Kubernetes Secret and never go in the bucket, because bucket read access would then be enough to forge entries.
- Public keys are in the bucket, but a verifier trusts only the key IDs an operator configured.
  Bucket write access is therefore not enough to add a trusted key.
- A retired key stays trusted for verification.
  A compromised key is revoked, and its older signatures count only where an endorsement by another key lists them ([ADR 0031](adr/0031-signing-key-revocation.md)).
- OIDC ID tokens are signed by the issuer.
  margit accepts a configured list of algorithms, which leaves out ES256 and EdDSA by default.

[Spec 7](spec/07-signatures.md) defines signatures, rotation and revocation, and [cryptography.md](cryptography.md) inventories every algorithm and key.

## Policy

Policy runs in the storage process, because admission will need the pushed objects while they are in git's quarantine.
Storage defines the interfaces, separate packages implement them, and `main` wires them together ([principles](principles.md#abstractions-at-known-seams)).
Storage calls policy at three points:

- **Authorization** on every Smart HTTP and Storage API request.
- **Admission** once per push, from `pre-receive`, and in each attempt of a merge, with the principal, the ref updates and the visibility.
- **The ref policy check** once per push, after git's object checks, and in each attempt of a merge, with the policy and the ref updates.

The built-in authorizer allows reads of public repositories and checks the principal and its scopes for other actions.
A scope grants `read`, `write`, `admin` or `check` on one repository or on all repositories of one organization.
`check` lets a service account report status checks and grants nothing else, and no other scope includes it ([ADR 0098](adr/0098-required-status-checks.md#reporter-and-report)).
The authorizer refuses the action to every other caller, the scope map of the identity provider's groups can't grant it, and a browser session can't have it.
Only the route that [reports a check](#check-reports) asks for it.
The separate scope `<org>/<repo>:status` grants a service account only `ReportStatus` for display-only Gitea commit statuses ([ADR 0131](adr/0131-gitea-commit-statuses.md)).
It requires a named repository and cannot come from an OIDC group or browser session.
Only the [Gitea status POST](#gitea-commit-status-format) asks for it.
The separate scope `host:admin` covers host actions, such as creating an organization or issuing a token.
Every signed-in caller may read its own identity, whatever its scopes, through the action `ReadSelf`.
Only the caller route and the Gitea version probe use it alone.
The access check of an approval in the browser asks for it together with `Read` and `Write`.
The host action `ManageSSHKeys` is for a person's own SSH login keys ([ADR 0135](adr/0135-ssh-login-grants.md)).
The authorizer allows it only for humans, even without scopes, so losing repository access cannot prevent revocation.
The action alone checks neither account state nor key ownership, and no route uses it yet.

- Admission has one step today, which checks write access again on the visibility of the snapshot the push commits on.
  The steps planned after it are in [planned-design.md](planned-design.md#policy).
- Every check fails closed.
  An error is never an allow.
- A repository that is missing or can't be read is authorized as private.
  Only a principal who is allowed the requested action learns that it is missing or broken, so a refused client can't tell which repositories exist.

[Spec 9](spec/09-auth.md#8-authorization) defines scopes, the authorizer and admission.

### Ref policy

A ref policy is a list of rules that protect branches of one repository ([ADR 0093](adr/0093-ref-policy.md)).
An admin sets a policy through the Storage API, and pushes and merges enforce it.
A branch whose rule requires approvals or checks moves only through a merge, which needs review enabled in the repository, and no release can enable it yet.

- Each rule names one exact branch and the number of approvals it requires, from 0 to 100.
- A rule can also require up to 20 checks, each a name and the service account that reports it, and a policy at most 100 distinct pairs ([ADR 0098](adr/0098-required-status-checks.md#rule)).
- A policy has at most 100 rules, one per branch and sorted by name, and a revision that is new on every write.
- The rules take at most 60 KiB as JSON, so an admin can send every policy back in one Storage API request ([ADR 0098](adr/0098-required-status-checks.md)).
- One invalid rule or unknown field refuses the whole policy, because skipping a rule would unprotect its branch.
- The hash is a SHA-384 of the revision and the rules, with their checks, in a fixed byte form.
  A policy without checks has the same hash as before rules could have them.
  An invalid policy has no hash.
- Every WAL entry signs the hash of the policy in the manifest it commits, and pods and `verify` compare them, also when there is no policy.
- A `SetRefPolicy` entry records the old and the new policy, and `verify` replays these entries.
  Readers refuse an entry with an invalid policy, or one that doesn't sign the policy it sets.
- A manifest with a policy has schema version 4, with or without review state, or version 5, which always has review state.
  Every pod reads both versions and enforces its policy on pushes.

`admission.RefChecker` is the interface of the check, and `policy.RefChecker` implements it.

- A branch whose rule requires neither approvals nor checks can be created and fast-forwarded by a push, but not force-pushed or deleted.
  A branch whose rule requires approvals or checks refuses every push, also one that creates it.
- One refused update refuses the whole push, and no role bypasses a rule.
- `git merge-base --is-ancestor` decides whether an update is a fast-forward, so a push runs one more git process per existing branch with a rule that it updates.
- An error, an invalid policy or a missing checker refuses the push.
- After a lost CAS, a push commits again only if the newer manifest has the same policy revision.
  It doesn't repeat the check, because every policy write changes the revision.
- `CheckMerge` decides about a merge, and every attempt calls it again.
  It accepts only a fast-forward, and requires as many valid approvals as the rule says.
  Each required check needs a current `success` from its reporter for the exact source commit, which `internal/usecases/decide` looks up in the review index of the manifest that the merge replaces.
  An unknown number of approvals or an unreadable result refuses the merge too.

`GET` and `PUT` `/-/api/v1/repos/{org}/{repo}/ref-policy` read and replace the policy (`internal/transport/storageapi`), and `wal.Writer.SetRefPolicy` commits it.
`PUT` doesn't look at review state, so an admin can set rules with approvals or checks also where review is unavailable, and such a branch is frozen until an admin removes both.

- Reading needs `Read`, so anyone can read the policy of a public repository, and replacing needs `Admin` on the repository.
- A `PUT` replaces all rules and names the revision it expects, which is empty if no policy was ever set.
  With the current revision it writes the rules under a new revision, also equal ones, unless the manifest has no room.
  With another revision it succeeds without a write if the stored rules are equal, and is 409 if they aren't.
- After a lost reply the client sends the same `PUT` again.
- A `PUT` that loses its CAS is 409 and isn't retried.
- A `PUT` that would grow the manifest past 2 MiB gives `ErrManifestTooLarge` before any upload, which is 409 with the code `manifest_too_large` ([ADR 0119](adr/0119-check-and-policy-manifest-cap.md)).
  This includes one with equal rules, and one that renews the policy after a restore.
  Above the cap, a `PUT` that doesn't make the manifest larger still commits.
- The pod authorizes a `PUT` again and reads the manifest again once the body has arrived, because a client can take minutes to send it.
- The first policy raises the manifest to version 4, and an emptied policy stays, so older pods refuse the repository from then on.
- A restored manifest can make the revision of a delayed `PUT` current again, so an admin renews the revision after a [restore](recovery.md#renew-the-ref-policy).

[Spec 4](spec/04-formats.md#36-ref-policy) defines the format, [Spec 9](spec/09-auth.md#91-ref-policy-on-a-push) the checks, and [Spec 13](spec/13-storage-api.md#63-ref-policy) the routes.

The protobuf defines [required SSH signers](adr/0134-required-ssh-signatures.md).
Storage still refuses every policy with pins, even on a branch the write leaves alone.

- Before decoding, manifest and WAL readers count at most 2,000 pins per policy, separately for the old and new policies in a WAL entry.
- `manifest.CheckRefPolicy` checks up to 100 pins per rule and 100 distinct pins per policy, ordered by account ID then raw fingerprint.
  One fingerprint can name only one account.
  The 60 KiB JSON limit includes the pins with `SHA256:` and unpadded standard base64 fingerprints.
  Even well-formed pins refuse the whole policy before it can be stored, signed or served.

Neither pushes nor merges call `push.CommitSignatures` or `policy.SignerChecker` yet.

- `push.CommitSignatures` verifies each commit newly reachable on each selected branch, including side histories and commits already on another branch.
  It limits the whole batch to 1,000 pairs of branch and commit and 8 MiB of `git cat-file` output.
- `policy.SignerChecker` checks the actual signature format and the branch's pins of account ID and key fingerprint.
  It reads the verified [signer keys](#signer-keys) afresh and requires their version to stay the same across a fresh read of the confirmed account directory.
  Every signing key must still belong to its pinned, active account.
  Four slots bound concurrent trust reads per checker, with waiting and reads under the same deadline as verification.

### Gitea commit status format

A Gitea status has no run ID or previous sequence, so a delayed success can arrive after a failure.
Storage keeps these reports out of the manifest, WAL and review index, and admission never reads them ([ADR 0131](adr/0131-gitea-commit-statuses.md)).

`internal/status` reads `compat/statuses/<repo-id>/<sha>` with one GET.
The [record](spec/04-formats.md#512-gitea-commit-statuses) holds up to 30 rows in reverse write order across all contexts and reporters.
Each row keeps the request ID, service account subject and token ID.
The reader distinguishes absence from corruption and refuses the whole record if a row is invalid or the object exceeds 64 KiB.
The codec preserves unknown fields on the list and each retained row.

`Publish` prepends one row with a conditional write and requires the caller to confirm access and identity before each PUT.
If the reply is ambiguous, [read-back](spec/04-formats.md#5121-publishing-a-report) can find that row even after other writers have prepended theirs.
The writer retries on a new version only when it can rule out eviction of its row.

`margit-store serve -gitea-status` opens the [version, report and list routes](spec/13-storage-api.md#410-gitea-commit-statuses) in `internal/transport/storageapi`.
All three require a signed-in caller.
Only these routes accept `token` as an alias for `Bearer`.
`listStatuses` checks `Read` again after the object read and omits the stored reporter subject, token ID and request ID.
It never consults Git, so a status can outlive its commit.

`createStatus` requires a service account token before it reads the body and checks the commit in Git with a read slot.
It passes `Publish` the server's request ID and rechecks access and identity before each PUT.
A repeated POST gets a new ID and can evict another reporter's only row.
The signed [native checks](#check-reports) and their quotas are independent.

### Check result format

A check result records what a service account reported about one commit ([ADR 0098](adr/0098-required-status-checks.md)).
The record format in the [review index](adr/0089-review-index.md) and the WAL entry that records a report exist with their validation (`internal/reviewindex`, `internal/wal`), and a merge looks up the results that its target branch requires.
[Check reports](#check-reports) has the code that commits a report.

- The index holds one result for each commit, check name and reporter, so two reporters that use one name can't replace each other's result.
- The key holds the commit and a digest of the name and the reporter, and the value holds both in full.
  Readers refuse a value that doesn't match its key, because one result could otherwise pass for another.
- The value also holds the state, the ID of the report, the `seq` of the result it replaced, the token ID, and an optional description and link.
  Neither the `seq` of a result nor that of the one it replaced is ever 1, which is the creation of the repository.
  Readers and writers refuse a link with userinfo or with a query or fragment parameter that is named like a credential, such as `access_token`.
  They can't recognize a secret elsewhere in the link, the name or the description, so the reporter has to leave it out.
- Readers refuse the whole record if a value is invalid, a field is unknown or the stored state doesn't fit in 32 bits.
  A cut-down state could read as a success.
- A `ReportCheck` entry holds the commit and the same value.
  Readers refuse one whose reporter or token isn't the entry's actor and token, or that names a human account.
- WAL read shows such an entry without the commit and the result, and `verify` replays it as no change.
- Only a manifest with review state, in schema version 3, 4 or 5, can name an index.
  Pods read a valid manifest of each version and maintain its index.

[Spec 4](spec/04-formats.md#3512-check-result-records) defines the record and [the entry](spec/04-formats.md#412-reportcheck).

### Check reports

`(decide.Decider).ReportCheck` in `internal/usecases/decide` makes a report the current result of its check, and `(decide.Decider).Checks` reads the current results of a commit ([Spec 5](spec/05-wal.md#39-check-reports), [ADR 0098](adr/0098-required-status-checks.md#order-and-replay)).
The Storage API has a route for each, `reportCheck` and `listChecks` in `internal/transport/storageapi/checks.go` ([Spec 13](spec/13-storage-api.md#49-check-results)).

- A report needs a service account that the action `Check` allows.
  Each attempt asks for it before it reads the manifest and again before the commit, as for an approval.
- `(*wal.Writer).RecordedCheck` looks for the current result first.
  The same report gets it back without git and without a write, also with a renewed token, and any other report under its ID gives `ErrReportConflict`.
  So does an `after` that isn't the `seq` of the current result, which keeps an old run's late success out.
- `push.HasCommit` then asks git in the cache whether the repository has the commit, also one that no ref reaches.
  It checks the packs first, because git calls a commit in a damaged pack missing.
- `(*wal.Writer).ReportCheck` makes one attempt on the snapshot it gets, and repeats all checks except the one for the commit.
  One CAS writes the entry and the record.
- A commit takes 100 results that the policy in that snapshot doesn't require (`wal.MaxOptionalChecks`), and then new ones give `ErrTooManyChecks`.
  Required ones neither count nor are refused.
- A report that would grow the manifest past 2 MiB gives `ErrManifestTooLarge` before any upload, also a required one ([ADR 0119](adr/0119-check-and-policy-manifest-cap.md)).
- After a lost CAS, `decide` starts again with the newer manifest.
  After `ErrUnknownOutcome` it stops, and the client can send the same report again.
    - If the first CAS landed, the report gets its recorded result, or `ErrReportConflict` once another report has replaced it.
    - If it didn't land, the report is judged as a new one.
      It can commit, or be refused for any reason above, such as `ErrManifestTooLarge` if another write filled the manifest.
- `Checks` takes the manifest that the caller's `Read` was checked against, and returns its marker also without results.
  It fails if the markers differ or the index has a gap.
- A commit can have any number of results, because each policy change can require new ones and the old ones stay.
  `Checks` therefore returns `wal.CheckPages`, which reads up to 100 results at a time, all from that one manifest.
  A caller has every result only once `Next` says that no more follow.
  A damaged node or record fails its page, which is never skipped.
- `listChecks` answers one page per request, and `Resume` starts it behind the last key of the page before.
  Its cursor holds that key and the manifest's `seq`, and another `seq` gives a 409, so all pages come from one manifest.
- The count of optional results stops at the 100th.
  A policy requires at most 100 checks, so a report reads at most 200 results, however many the commit has.

`ReportCheck` and `ListChecks` in `pkg/client/checks.go` call the two routes with the client's token.
`margit status` calls `ListChecks`.
No command calls `ReportCheck` yet.

- `ReportCheck` sends the caller's report once and never fills in or changes a value.
  A report without `after` is refused before anything is sent, because it would state that there is no result to replace.
  So is one with an `after` of `1`, because that commit creates the repository and records no result ([Spec 4](spec/04-formats.md#3512-check-result-records)).
  Storage answers that one with `check_conflict`.
  The client also refuses every other value, name or token that storage would refuse for its form.
  `pkg/client` repeats storage's checks for that, and `TestClientCheckForms` in `internal/transport/storageapi` compares the two.
- It returns a result only if that has every value of the report.
  Only a 409 with a code of the route proves that this request recorded nothing.
  Every other answer, a lost reply and a result with other values are `ErrOutcomeUnknown`.
  The caller then calls it again with the same report, except after a 409.
  A 409 without a known code makes it stop, and the outcome stays unknown ([Spec 13](spec/13-storage-api.md#491-reporting)).
- A 409 doesn't settle an earlier request with the same report.
  After `manifest_too_large` the caller can send the report again, and after `check_conflict` or `check_refused` it stops.
  If other writes won every attempt, storage returns 409 `check_busy`.
  Only the caller decides whether to resend the identical report, at most twice for that code ([ADR 0137](adr/0137-check-report-contention.md)).
- The errors of both hold no text from the answer, the transport or the token source, because a proxy or a transport can echo a token.
  Those of `ReportCheck` hold no value of the report either, because a link can hold a secret.
  They have no request ID, because a proxy can put the ID of the report there.
- `ListChecks` reads one page of up to 100 results and at most 1 MiB, and takes only a 200.
  It refuses the page if any value is missing or is one that storage never records.
  It takes only the cursor from the `Link` header, and only if the rest of the link repeats the request.
  A `Link` header without a next link is an error, because the list would otherwise look complete.
  After `list_changed` the caller starts again without a cursor, and it has every result only after a page without `Next`.

### Automatic version format

An automatic version is one that the forge registers by itself after a source branch moved ([ADR 0112](adr/0112-automatic-pull-request-versions.md)).
The formats of its two review index records, of its WAL entry and of manifest version 5 exist, with their validation and the decoding of index nodes that hold the records (`internal/reviewindex`, `internal/wal`, `internal/manifest`).

- One record holds the forge client, the previous version, the `seq` of the source move, both tips and the merge base.
  The other holds the last source move of a pull request that has an automatic version.
- A source move is always from an earlier commit than its version, and never from `seq` 1, which is the creation of the repository.
- Only the index of a version 5 manifest can hold them, because releases that don't know them accept every lower version.
  `DecodeRootFor` takes the version of the manifest that names the root, and the nodes below that root follow it.
- `Walk` and `WalkParallel` take that version with the tree, and GC and `verify` pass the one in the manifest they read.
  An observation doesn't hold the version of its manifest, so GC reads the observed tree by the version of the current one, which never goes back from 5.
  A tree that the version doesn't allow stops the deletes in its batch and ends the pass, and is a problem in the report of `verify`.
- `Lookup` takes the tree with its version too, and refuses a key that the version doesn't allow before it sends a request.
- `LookupVersion` finds a version of either kind in one tree.
  In version 5 it looks for both, and refuses an ID that has both records or a path it can't read.
  In versions 3 and 4 it looks only for the one that a person registered, so it reads no more than before.
- Withdrawals and registrations find a version with `LookupVersion`, through `(*ReviewReads).LookupVersion` in `internal/wal`.
- The route that reads a registration returns an automatic version with `automatic` set and an empty author, and never the forge client.
  A person can't register an ID that an automatic version has, even with the same commits.
- The pages for browser approvals and merges take the commits of either kind from `Registration.Comparison` in `internal/usecases/register`.
  A merge binding names the forge client in the ticket, never the one that registered the version.
- An index that holds a version of either kind without its pull request is damaged, and `internal/usecases/register` fails instead of reporting the version as not registered.
- `pkg/client` reads an automatic version only with an empty author, and compares `automatic` with the value that its caller expects.
  It refuses an answer in which an author field is missing or null, or `automatic` is null, and doesn't read it as an empty author or as false.
  A merge of a version that a person registered therefore gets 409, and not 503, if storage has an automatic one under its ID.
  The client never sends an automatic version as a registration.
- `CheckEligible`, `CheckMergeVersion` and `EvaluateMerge` take the tree with its version too, and follow the same rules for the two kinds.
  They read both keys in the descent that reads the pull request and its two branches, which in version 5 adds at most one path.
  An automatic version that the pull request names as its first gives `ErrRecord`, as for a withdrawal, because the index is damaged.
  Independence, attribution, staleness and the limits are the same for both kinds, and the forge client excludes nobody.
- `CountIntroducers` takes the tree with its version, and an automatic version in it changes no count.
- `ForgeOperations` and `RecordedCommits` take the tree with its version as well.
  `internal/wal` gets it from the manifest that a page of receipts or a push reads, so both can read an index with either record in version 5 and still refuse one in versions 3 and 4.
- Compare looks up only the records of refs, which are the same for both kinds, so it never looks for a version.
- `Update` takes the tree with its version too, and `internal/wal` passes the one of the manifest that the commit replaces.
  In version 5 it keeps both records in the nodes it builds, also when a node splits or the tree gets a new root.
  In versions 3 and 4 it refuses a node that has one, and in every version it refuses to add or replace one.
  The exported `Pack` refuses both records in every node.
- `AddAutomaticVersion` prepares a new root and nodes for version 5 without uploading them.
  It reads each old node under the old manifest's rules, even when the new records split the root.
  It adds an immutable automatic version and advances the source move of the same pull request in one update.
  The caller must first check the registration against that snapshot, including whether a person already used the version ID.
- `(*Writer).RegisterAutomaticVersion` in `internal/wal` makes one attempt against the snapshot that the caller checked.
  The caller must pass the authenticated forge client and the request ID.
  The writer uses `AddAutomaticVersion`, raises the manifest to version 5 and signs the entry with the version 5 review hash.
  It keeps any ref policy and changes no ref.
  If the manifest would grow past 2 MiB, the attempt ends before the first upload.
  After a conflict the caller must check the request again against the new snapshot.
- `wal.ReviewHash` gives a version 5 manifest a hash with a prefix of its own ([ADR 0114](adr/0114-version-five-review-hash.md)).
  A version 5 manifest that a bucket writer stores as version 3 or 4 then doesn't match its head entry, and the guard refuses it.
  `CheckReviewHash` accepts a manifest without review state only in versions 1, 2 and 4.
- Pods on `v0.1.0-rc.2` can read, update and compact an existing version 5 manifest during a rolling upgrade.
  Once a manifest reaches version 5, every commit keeps it and signs the hash of that version, also when it retries after the upgrade.
- A `RegisterAutomaticVersion` entry holds both IDs and the value of the first record.
  Its actor is the forge client, and it names no token or account.
- `wal.Encode` and `wal.Decode` check that the actor matches the forge client in the version.
  `wal.Decode` refuses one with another wire type or a second body, because decoding would hide it.
- Such an entry in the log of a manifest below version 5 is damage.
  `wal.CheckAutomaticVersion` finds it, and every reader that finds entries through a manifest calls it.
  The guard refuses the manifest if it is the head entry, WAL read answers 500, the event bridge sends nothing past it and starts no webhook on it, and `key revoke` stops.
  `verify` reports it anywhere in the log and replays it as no change, but doesn't read the review index if it is the head entry.
- WAL read shows the entry with the actor `forge` and no body in the log of a version 5 manifest.

[Spec 4](spec/04-formats.md#3515-automatic-version-and-source-move-records) defines the records and [the entry](spec/04-formats.md#413-registerautomaticversion).

## Audit

- A change to a repository is a WAL entry that names its actor, the actor's token ID and the request ID.
  If authentication found a human account, the entry names that too.
  An entry without an account ID, such as one from before the field existed, has an unknown account.
  It commits with the change, so the record can't diverge from it.
- The entry that cancels a merge names the forge client, as `forge:<client-id>`, and no token or account ([ADR 0101](adr/0101-forge-cancellation-actor.md)).
  WAL read shows only `forge`, because any signed-in reader of the repository can read the log.
  `Decider.CancelMerge` in `internal/usecases/decide` writes it.
- WAL read gives each entry an `entry_id`, a hash of its stored signatures, and the signed `repository_id` ([ADR 0115](adr/0115-wal-entry-id.md)).
  They let a consumer notice after a restore that another entry has the `seq` of its cursor.
  The ID stays the same across compaction, key rotation and endorsements, and `entryID` in `internal/transport/storageapi` computes it on each read.
- [Gitea commit statuses](#gitea-commit-status-format) are unsigned display rows.
  They produce neither a WAL entry nor a host audit event, and eviction removes the reporter's attribution.
- A host action, such as issuing a token or creating an organization, is a signed event under `audit/`.
  The event is written before the action, and a failed write stops the action.
  Publishing a pod's new signing key is the exception, because its event is signed with that key.
  The audit writer refuses an actor that starts with `forge:`, which only a merge cancellation and the registration of an automatic version in the WAL may have.
- An account directory intent identifies the proposed generation and writer token.
  A bind intent also names the issuer, subject and proposed account ID.
  An intent to suspend or reactivate an account names that account, and is refused without the administrator's token ID.
  The event alone cannot establish that the binding took effect.
- A `ReviewGrant` event names the token ID, subject, scope, expiry and purpose of a sign-in to confirm one approval or merge ([ADR 0109](adr/0109-review-grant-event.md)).
  The Storage API can return it.
  `token.IssueConfirmation` writes it for an approval, only on a pod with `-review-forge-url`.
  `token.IssueMergeConfirmation` writes it for a merge with `-browser-merge`.
- A bucket attacker can't forge an event, but can delete one undetected.
  A deployment that needs more stores `audit/` with versioning or S3 Object Lock.
  Object Lock needs a retention on each object, not a default one on the bucket ([recovery.md](recovery.md#versioning)).

[Spec 11](spec/11-audit-log.md) defines the log.

## APIs

| API | Covers |
|---|---|
| Smart HTTP | Clone, fetch, push |
| Storage API | Caller identity, active accounts, account suspension, organizations, repositories, refs, browse, compare, registrations, approvals and withdrawals, check results, merges, their cancellations, receipts and tickets, WAL read, audit log, tokens, verify, usage |
| Session routes, `/-/sessions` | Creating, exchanging and ending browser sessions, checking their write access and finding active accounts for them, for the forge only and off by default |
| Approval page, `/-/review/` | Signing in to approve one version, showing it and taking the approval, for people in a browser and off by default |

All run on the same listener.
The optional forge serves an API of its own for [pull requests](#forge-pull-requests).
Smart HTTP and the Storage API use the same access tokens and the same authorizer.
The session routes accept only the forge's client secret, which gives no access to repositories, and the one for active accounts also needs the reviewer secret.
Browse and compare need git objects, so they run git against the local cache as a fetch does.
Compare returns the two commits it resolved from one manifest, so a client can pin a later request to them ([Spec 13](spec/13-storage-api.md#86-compare)).
With `review=true` it also returns the review marker in that manifest to a signed-in caller, or null where review is off or has ended after a restore.
It adds the `seq` of the last update of each compared ref, from the review index of that manifest, because equal tips don't show that a branch never moved ([ADR 0112](adr/0112-automatic-pull-request-versions.md)).
Either `seq` is null when it is unknown, also when the index can't be read, which is logged and doesn't refuse the comparison.
A pod with a missing or wrong `initial-` marker still returns the manifest's, so that a mistake in its marker file doesn't look like the end of review.
Only a client that registers a pull request or matches its [branch moves](#forge-pull-requests) asks for it, and it refuses an answer without a well-formed one.
It also refuses a malformed `seq`, but takes a missing one as unknown, because an older server sends none.
The marker counts toward the client's 16 MiB limit, so a comparison near the limit can be refused for registration and still fit without it.
Every patch comes with the commits it starts and ends at in the headers `Margit-Merge-Base` and `Margit-Head-Oid`, because the patch doesn't name them.
A client can also get the patch of one changed file, at most 1 MiB, between two commit IDs.
Storage first checks that the path names that one change, so a directory never returns the files under it.
It checks a rename against the whole change too, because git can pair two files differently when it sees only those two.
Verify can check a repository with git too ([ADR 0073](adr/0073-git-check-in-verify.md)).
It downloads the packs to a directory of its own, because a compromised `git` can write to the cache.
An OpenAPI document describes the Storage API, and its Go types are generated from it ([ADR 0038](adr/0038-storage-api-openapi.md)).
The CLI uses only the public APIs.
The [web UI](#web-ui) reads repository content through the public Storage API.
Repository pages use only the public APIs except for storage's session routes, verified signers' handles, the [reviewer listing page](adr/0095-browser-reviewer-assignment.md) and the [pull requests waiting on the front page](adr/0120-pull-requests-waiting.md).
Those two views call `internal/forge/reviewers` in the same process.
The forge can show signed-in visitors the handles of verified signers from [forge profiles](#forge-profiles) ([ADR 0104](adr/0104-ssh-commit-signatures.md#web-ui)).
Pull request pages run the Forge API's code in the same process and offer only its operations and collaboration data.

## Forge database migrations

`internal/forge/collabdb` manages the [collaboration schema](adr/0078-forge-persistence.md) in PostgreSQL.
Only explicit bootstrap creates `margit_collaboration` and its `schema_migrations` table.
The migrator takes a transaction-scoped advisory lock before reading the ledger for each step.
It commits the SQL and its version, name and checksum together.
The schema check requires the exact ordered history for this build.
A missing schema, a pending upgrade and an incompatible history are distinct failures.
The check never creates a replacement database.
The ledger covers migration history, not manual changes to tables.

Version 2 adds the `profiles` table ([ADR 0082](adr/0082-forge-profiles.md)).

| Column | Constraint |
|---|---|
| `account_id` | Primary key, a [storage account ID](adr/0077-storage-accounts.md) in canonical ULID form |
| `handle` | Unique, in one of the two forms below |
| `created_at` | Set by the database |

- A handle made from a claim is 1 to 64 characters of `a-z`, `0-9` and single underscores between them.
- A default handle is `user-` and 16 lowercase base32 characters.
  Claim handles have no hyphen, so no claim can take a default handle.
- Both text columns use the `C` collation, so PostgreSQL compares them byte by byte whatever the database's locale.
- The table doesn't know the reserved handles or whether a default handle belongs to its account.
  The code that assigns handles must check both.

Version 3 adds the `pull_requests` and `pull_request_versions` tables ([ADR 0076](adr/0076-pull-request-versions.md), [ADR 0078](adr/0078-forge-persistence.md)).
Version 4 adds `pull_request_comments` and `idempotency_keys`, and moves the idempotency keys and request digests of existing versions to the latter.
Version 5 adds the closer's account ID and subject to `pull_requests` ([ADR 0077](adr/0077-storage-accounts.md)).
Version 6 adds `parent_id` to `pull_request_comments` ([ADR 0076](adr/0076-pull-request-versions.md#state-and-api)).
Version 7 adds `reviewer_listings` and `reviewer_assignments` ([ADR 0084](adr/0084-reviewer-search-and-assignment.md#data)).
Version 8 adds `listing_operation`, `listing_expires_at` and `listing_subject` to `idempotency_keys`, for [reviewer listings](#forge-reviewer-listings).
Version 9 adds `assignment_operation`, `assignment_account_id` and `assignment_subject` to `idempotency_keys`, for [reviewer assignments](#forge-reviewer-assignments).
Version 10 adds `description`, `description_revision` and `description_edited_at` to `pull_requests` ([ADR 0105](adr/0105-pull-request-description.md)).
Version 11 adds `pull_request_registrations`, and `registration_pull_request_id` and `registration_version_id` to `idempotency_keys`, for [registration in storage](adr/0090-browser-review-actions.md#registration-and-retries).
Version 12 adds `merge_operations`, `merge_operation_id` to `idempotency_keys`, and the states `merging` and `merged` to `pull_requests`, for [merge reservations](adr/0092-browser-merge.md#reservation).
`pulls.ReserveMerge` and `pulls.SettleMerge` write them.
`serve -api-merges` reaches both.
The browser form under `-browser-merge` calls `ReserveMerge` and leaves settlement to recovery.
With `-recover-merges` alone the forge calls only `SettleMerge`.
Version 13 adds `automatic_version_requests`, `org` and `repo` to `pull_requests`, and `automatic_source_seq` to `pull_request_versions`, for [automatic versions](adr/0112-automatic-pull-request-versions.md#forge).
It also lets the author of an automatic version be null.
Publishing a registration writes `org` and `repo`.
`pulls.ReserveAutomaticVersion` reads them and writes `automatic_version_requests`, and `pulls.ClaimAutomaticSend` updates that table.
`pulls.PublishAutomaticVersion` updates it too, and writes `automatic_source_seq`, which reading a version uses.
`pulls.EndAutomaticRequest` updates only the state of a request, and `pulls.PendingAutomaticRequests` and `pulls.OpenVersions` only read.
`(pulls.SourcePoll).Page` calls `pulls.OpenVersions` and `pulls.ReserveAutomaticVersion`.
`(pulls.SourcePoll).Continue` ends, claims and publishes one pending request with the functions above.
With `-automatic-versions`, every forge pod calls both through `(pulls.SourcePoll).Round`.
Version 14 adds the partial index `automatic_version_requests_pending_idx` on `forge_client_id`, `repository_id`, `pull_request_id` and `version_id` of the pending requests, for `pulls.PendingAutomaticRequests`.
It also adds the partial index `pull_requests_open_idx` on `repository_id` and `id` of the open pull requests that have a repository name, so that a page of them doesn't have to read the closed and merged ones.
`pulls.OpenVersions` reads its pages in the order of that index.
The partial index `pull_request_registrations_opening_idx` on `repository_id` and `pull_request_id` holds only the published registrations without an `expected_version_id`.
Through it, a query finds the opening of a pull request and its marker without reading the registrations of all refreshes.
It isn't unique, so the table still accepts two published openings of one pull request.
The partial index `merge_operations_canceled_idx` on `repository_id`, `pull_request_id` and `version_id` holds only the cancelled merge operations.
Through it, a query counts the cancelled merges of one version without reading the other merges of the repository.
`pulls.ClaimAutomaticSend` counts them, and `pulls.PublishAutomaticVersion` counts them again to find a merge that was cancelled in between, without a lock during the request to storage.
Version 15 adds an optional position in the version's diff to `pull_request_comments` ([ADR 0076](adr/0076-pull-request-versions.md#state-and-api)).
Version 16 adds four columns to `idempotency_keys` to reserve an [approval operation ID](adr/0076-pull-request-versions.md#approval-and-merge).
[Forge pull requests](#forge-pull-requests) describes the code that uses the pull request tables.

| Table | Primary key | Other columns |
|---|---|---|
| `pull_requests` | `repository_id`, `id` | Opener's account ID and subject, `title`, `state`, `current_version_id`, `created_at`, closer's account ID and subject, `description`, `description_revision`, `description_edited_at`, `org`, `repo` |
| `pull_request_versions` | `repository_id`, `pull_request_id`, `id` | Author's account ID and subject, source and target refs, both tip OIDs, `merge_base_oid`, `created_at`, `automatic_source_seq` |
| `pull_request_comments` | `repository_id`, `pull_request_id`, `version_id`, `id` | Author's account ID and subject, `body`, `created_at`, `parent_id`, `position_path`, `position_side`, `position_line` |
| `idempotency_keys` | `repository_id`, `account_id`, `idempotency_key` | `request_digest`, `pull_request_id`, `version_id`, `comment_id`, `listing_operation`, `listing_expires_at`, `listing_subject`, `assignment_operation`, `assignment_account_id`, `assignment_subject`, `registration_pull_request_id`, `registration_version_id`, `merge_operation_id`, `approval_operation_id`, `approval_subject`, `approval_marker`, `approval_withdrawal_seq` |
| `reviewer_listings` | `repository_id`, `account_id` | `acting_subject`, `expires_at` |
| `reviewer_assignments` | `repository_id`, `pull_request_id`, `account_id` | Assigner's account ID and subject, `created_at` |
| `pull_request_registrations` | `repository_id`, `pull_request_id`, `version_id` | `expected_version_id`, `marker`, author's account ID and subject, source and target refs, both tip OIDs, `merge_base_oid`, `state`, `unresolved_sends`, `created_at` |
| `merge_operations` | `repository_id`, `operation_id` | `org`, `repo`, `request_digest`, `marker`, `forge_client_id`, `pull_request_id`, `version_id`, source and target refs, both tip OIDs, `merge_base_oid`, actor's account ID and subject, `deadline`, `state`, `created_at` |
| `automatic_version_requests` | `repository_id`, `pull_request_id`, `version_id` | `previous_version_id`, `source_seq`, `org`, `repo`, `marker`, `forge_client_id`, `state`, `retry_wait_seconds`, `next_send_at`, `created_at` |

- Foreign keys include the repository ID and the pull request ID, so a version can't belong to a pull request of another repository, and the current version can't be one of another pull request.
  A comment belongs to one version in the same way.
- `parent_id` names the comment that a reply answers, and is null on every other comment.
  Its foreign key includes the repository, pull request and version of the reply, so the parent is a comment on the same version.
  A comment can't be its own parent.
- The three position columns are all null or all set, and always null on a reply.
  The path holds 1 to 4096 raw bytes without NUL, the side is `old` (merge base) or `new` (source), and the line is a positive integer in the file on that side.
- Every pull request has a current version.
  That foreign key is checked at commit, so one transaction inserts the pull request and its first version.
- `state` of a pull request is `open`, `closed`, `merging` or `merged`.
  A pull request is `merging` while a merge operation is pending, and `merged` once storage's receipt shows that the merge committed.
- `description` can be empty.
  `description_revision` starts at 1, and `description_edited_at` is null exactly at revision 1.
- `closer_account_id` and `closer_subject` are both set or both null, and only a closed pull request can have them.
  They are null on a closed pull request if an operator closed it by hand, because nothing recorded who did.
  Never fill them in later from other data.
  Code must set both in the statement that changes `state`, because the table accepts a close without them.
- Subjects have the issuer-qualified form of a human, because a service account has no account ID.
  They are stored as bytes, because an OIDC `sub` can hold NUL, which PostgreSQL's `text` can't.
  Code must pass them as `[]byte`, because PostgreSQL reads a backslash in the text form of `bytea` as an escape.
- Refs are stored as bytes, because Git's names need not be UTF-8.
  The table requires two different names under `refs/heads/`, and the code that writes a version must refuse NUL in them.
  Git's other rules aren't checked again, because storage must have found both branches in the comparison.
- The refs of a pull request are those of its current version, and `pull_requests` has no copy.
  The code that adds a version must copy them from the current one, because a pull request can't be retargeted.
- A registration also holds both refs, but they are only what the forge sends to storage, and say nothing about the pull request until publication.
  When opening, publication copies them to the first version.
  For a refresh, code must copy them from the expected version when it inserts the registration.
  The statement that publishes a refresh must also require that they equal those of the expected version, because no constraint compares them.
- OIDs are non-zero SHA-1 in lowercase hex, as in the manifest.
- One table holds the idempotency keys of all operations, because a key is unique per repository and account, whichever operation used it.
  A key is 1 to 255 visible ASCII characters.
  Its row holds the SHA-384 digest of the request and, except for a registration, a merge or an approval, its result.
  If `listing_operation`, `assignment_operation`, the registration columns, `merge_operation_id` and `approval_operation_id` are null, the row names a comment if `comment_id` is set, and otherwise the version that was opened, added or closed, or that was current when the description was edited.
- A key with `listing_operation` belongs to a reviewer listing and names no pull request, version or comment.
  The operation is `list`, with the finite expiry it gave in `listing_expires_at`, or `withdraw`, without one.
  `listing_subject` is the login that acted ([ADR 0077](adr/0077-storage-accounts.md#account-and-subject)), and both operations require it.
- A key with `assignment_operation` belongs to a reviewer assignment.
  It names the pull request but no version, because an assignment belongs to none.
  A foreign key requires that pull request to be in the same repository.
    - The operation is `assign`, `remove`, or `keep` for a request to assign someone who was already assigned.
      `keep` changes nothing, so the key doesn't say that this caller made the assignment.
    - `assignment_account_id` is the reviewer, with a foreign key to `profiles`.
    - `assignment_subject` is the login that acted, and `account_id` is its account.
      The key keeps both after a removal, which deletes the row in `reviewer_assignments`.
- A registration holds the values that every send to storage repeats, and is a table of its own so that a pending pull request or version isn't in the tables that the API reads.
  `expected_version_id` is the version that a refresh replaces, and null when opening.
  The table holds no title or description, because storage doesn't get them.
  The digest in the key covers both, and the request that publishes brings them.
- `state` of a registration is `pending`, `published`, `superseded` or `refused`.
  A `superseded` one is in storage, but a close, a merge or another refresh came before its publication.
  Only a version with a `published` registration is registered, so every version from before version 11 is unregistered.
- `unresolved_sends` counts the sends not proven to have registered nothing ([ADR 0102](adr/0102-registration-manifest-cap.md#refusal-and-unknown-outcome)).
  A check requires 0 for `refused`, so a refusal can't end an attempt while a send is unresolved, and no send can start after it.
  Code must add a send only while the state is `pending`, and record each result once, because the count can't tell two sends apart.
- A key with the registration columns belongs to a registration by the same account, and a registration has at most one key.
  The key never changes, and its `pull_request_id` and `version_id` stay null.
  Its result is the registered pull request and version once the state is `published`, and until then it has none.
  A check refuses any value in those two columns, even the registered IDs, because a copy could disagree with the registration.
  Code must insert the registration and its key in one transaction, because the table accepts a registration without a key.
  The key of a description edit has no registration columns, also when the version that it names is registered.
- A merge operation holds the whole binding that storage compares ([ADR 0087](adr/0087-review-storage.md#formats)), the organization and repository names, and a finite deadline, because recovery works from the row alone.
    - `org` and `repo` follow the [name rules of storage](spec/06-names.md#2-name-rules), so the table refuses the organization `api` and a repository name that ends in `.git`.
    - `state` is `pending`, or the outcome in storage's receipt, `committed` or `cancelled`.
    - A partial unique index allows one pending operation for each pull request.
    - A foreign key requires the version to belong to the pull request, but no constraint compares the refs, OIDs and marker with those of the version and its registration.
      Code must copy them, and check that the version is current and registered.
    - No constraint ties the state of the operation to that of the pull request.
      Code must change both in one transaction, when it reserves and when it settles.
    - The table accepts any finite deadline and any request digest, and lets a settled operation become pending again if no other one is.
      Code must set the deadline to 15 minutes ahead, compute the digest and settle only a pending operation.
- A key with `merge_operation_id` belongs to a merge operation by the same account, and an operation has at most one key.
  As for a registration, the key never changes and has no result of its own, and code must insert both in one transaction.
- A key with `approval_operation_id` names a pull request and version in the same repository and no comment.
  The operation ID is a ULID unique within the repository and account.
  All four approval columns are set together.
  `approval_subject` identifies the [login](adr/0077-storage-accounts.md#account-and-subject) that requested the approval and `approval_marker` is `initial-` followed by a ULID.
  `approval_withdrawal_seq` is the sequence number of the latest withdrawal named by the reviewer, or 0 for none.
  It uses `numeric` to hold integers through 2^64 - 1 and excludes 1, the sequence of repository creation.
- `org` and `repo` of a pull request are the repository's name when a version that a person registered was last published, for a forge that polls storage without a person.
  They follow the [name rules of storage](spec/06-names.md#2-name-rules), and are both set or both null.
  Null means that the name is unknown.
  A pull request that an earlier build opened with registration gets its name at its next refresh with registration.
  One that was opened without registration never gets a name, because storage refuses to register a later version of it.
  The API still refreshes such a pull request without registration, and the browser forms refuse to.
  Never fill them in from other data.
  The name can lead to another repository later, so code must check that it still leads to `repository_id`, which alone says where the pull request belongs.
- An automatic version has `automatic_source_seq`, the `seq` of the source move that it was made for, and no author.
  Every other version has an author and a null `automatic_source_seq`.
    - It has no row in `pull_request_registrations`.
      No constraint says so, and code that reads a version refuses one with both.
    - A foreign key requires a request for the same pull request, version and move.
      PostgreSQL checks it without the privileges of the role that inserts, so it doesn't stop a role that can't use the requests.
      Only a role that may add automatic versions can have `INSERT` on `automatic_source_seq`.
    - A check refuses a decimal point, because the foreign key takes `2.0` for `2` and code parses the text as an unsigned integer.
    - Code must copy the refs from the previous version, as for a refresh.
- An automatic version request holds what every send to storage repeats, so all pods send the same request.
  That includes `org`, `repo` and `forge_client_id`, because storage returns the first answer again only to the same client.
  It names no person and has no idempotency key.
    - A pull request has at most one request for each `source_seq`, whatever its state, and `version_id` is unique in the pull request.
    - `previous_version_id` is a version of the same pull request.
    - `source_seq` is a whole number from 2 to 2^64 - 1, stored as `numeric` because `bigint` ends at 2^63 - 1.
      Code must pass and read it as decimal text.
    - `state` is `pending`, `published` once the version is in `pull_request_versions`, or `ended` if the request ended without one.
      No constraint ties `published` to the version, so code must change both in one transaction.
    - `next_send_at` is when the request is due, and `retry_wait_seconds` is the wait after the next send that doesn't end it.
      The wait starts at 10 and is at most 900.
      Code must double it, and must not send a request that isn't `pending`.
    - The table accepts a change to any column, so a role that writes it must get `UPDATE` of only `state`, `retry_wait_seconds` and `next_send_at`.
- A check refuses a key that mixes the columns of two kinds of operation, and requires a pull request and a version on every key of neither a listing, an assignment, a registration nor a merge.
- The tables don't stop an `UPDATE` of a version, a comment or a key.
  The role that writes them must get only `SELECT` and `INSERT` on those tables, on `pull_request_versions` `INSERT` of every column except `automatic_source_seq`, and on `idempotency_keys` `SELECT` of only the columns that the code reads.
  On `pull_requests` it needs `UPDATE` of `state`, `current_version_id`, the closer columns and the description columns, and of no other column.
  It can't read the closer columns or insert into them or `state`.
  On `pull_request_registrations` it needs only `SELECT` of `repository_id`, `pull_request_id`, `version_id`, `expected_version_id` and `state`.
  Every read of a pull request uses them, to tell whether a person registered its version or, for an automatic one, the opening.
  The columns that it reads in `idempotency_keys` include the two registration columns, because a retry finds a registration only through them, also in a forge without the credential to register.
  Together they are enough to answer a retry with the published version, or with a 409 if the registration was refused or superseded.
  Of the four approval columns, reserving an approval needs `SELECT` only on `approval_operation_id`.
- The role needs no privilege on `merge_operations` unless `serve` has `-recover-merges` or `-automatic-versions`.
  [Recovery](deployment.md#recover-merges) needs `SELECT` of every column except `created_at` and `UPDATE` of only `state`, so it can't reserve a merge.
  A forge that merges needs [grants of its own](deployment.md#grants-to-merge) besides those to register.
  On `merge_operations` they are `SELECT` of every column except `created_at`, `INSERT` of the same columns except `state`, and `UPDATE` of only `state`, so the role can't change a binding or a deadline.
  On `idempotency_keys` they add `SELECT` of `merge_operation_id`, through which a retry finds its operation.
  The operator [takes them back](deployment.md#take-back-the-grants-to-merge) before the grants to register and the forge's credential, and `INSERT` first.
  To stop merging but not recovery, the operator takes back [only `INSERT` and `SELECT` of `merge_operation_id`](deployment.md#keep-only-the-grants-to-recover-merges).
  Without `INSERT` the role can reserve nothing, but still settles what is pending.
  Its `UPDATE` of `state` on `pull_requests` also covers `merging` and `merged`.
- Only a forge with `-automatic-versions` needs privileges on `automatic_version_requests`.
  Reading or merging an automatic version doesn't use that table either, so a role that only does this never sees the forge client in it.
  Without `INSERT` on `automatic_source_seq` it can't add an automatic version, even for a pending request, and the grants to register don't include it.
  A role from before version 13 has `INSERT` on the whole table, which the operator [takes back](deployment.md#take-back-insert-on-whole-versions).
- `pulls.ReserveAutomaticVersion` needs `SELECT` and `INSERT` on `automatic_version_requests` and `SELECT` of `org` and `repo` on `pull_requests`, besides the grants to register.
  `pulls.ClaimAutomaticSend` also needs `UPDATE` of only `retry_wait_seconds` and `next_send_at` on `automatic_version_requests`, and `SELECT` of only `repository_id`, `pull_request_id`, `version_id` and `state` on `merge_operations`.
  `pulls.PublishAutomaticVersion` needs `UPDATE` of only `state` on `automatic_version_requests`, `INSERT` on `automatic_source_seq` of `pull_request_versions`, and `SELECT` of the same four columns on `merge_operations`, besides those to reserve.
  Neither needs `INSERT` or `UPDATE` on `merge_operations`.
  `pulls.EndAutomaticRequest` needs only `SELECT` and `UPDATE` of `state` on `automatic_version_requests`, besides the grants to register.
  `pulls.PendingAutomaticRequests` needs only `SELECT` on `automatic_version_requests`, besides the grants to read pull requests.
  `pulls.OpenVersions` needs nothing on `automatic_version_requests`, only `SELECT` of `org` and `repo` on `pull_requests` and of `marker` on `pull_request_registrations`, besides the grants to read pull requests.
  `(pulls.SourcePoll).Page` needs the grants of `pulls.OpenVersions` and `pulls.ReserveAutomaticVersion`.
  `(pulls.SourcePoll).Continue` needs those of `pulls.EndAutomaticRequest`, `pulls.ClaimAutomaticSend` and `pulls.PublishAutomaticVersion`.
  Only the role that polls gets [the additional grants](deployment.md#automatic-pull-request-versions).
- Registering needs more privileges, which come with the flag for the forge's credential.
  They include `INSERT` and `UPDATE` of `org` and `repo`, but only the poll needs `SELECT` on those columns.
  `UPDATE` on `idempotency_keys` must not be one of them.
  Publication doesn't need it, and with it the role could make a retry return another pull request.
- A listing and an assignment name the reviewer by account ID, with a foreign key to `profiles`, so a listed or assigned person always has a handle and a changed handle changes neither.
  An assigner may have no profile.
- An assignment belongs to a pull request of the same repository, and to none of its versions, so a refresh keeps it.
  It has no foreign key to a listing, so it stays when the person withdraws the listing.
- `expires_at` is finite, but the table accepts any time and keeps expired listings.
  Code must set it to 30 days ahead and check it on every lookup.
- The tables accept the opener of a pull request as its reviewer, a new assignment on a closed one and an assignment without a listing.
  Code must refuse all three in the transaction that inserts the assignment.

Code that uses collaboration tables runs in a `collabdb.Read` or `collabdb.Write` transaction.

- Each transaction shares the migrator's advisory lock and then makes the schema check.
  Reads and writes run concurrently, and a migration waits until they end.
- The transaction is READ COMMITTED, so the check sees a migration that committed while it waited for the lock.
  If the schema doesn't match this build, the transaction fails before it reads or changes a collaboration record.
- A write sets `synchronous_commit` to `on` for its transaction, whatever the server, database or role default is.

- `collabdb.WithObserver` puts a function in the context that gets the operation, the result and the duration of each transaction, for the [forge's metrics](#forge-metrics).

The browser and Git paths do not call the migrator.
With [profiles](#forge-profiles) on, a sign-in and the profile page open PostgreSQL connections, and so do the [pull request API](#forge-pull-requests), its [reviewer routes](#forge-reviewer-listings) and the web UI's pull request pages when that API is on.
Both `-recover-merges` and `-automatic-versions` open connections in the background, even without visitors.
A page with signed commits or tags opens one too, for the handles of the signers, when the visitor is signed in.
Apart from them, only the [forge database commands](deployment.md#forge-database) do.

## Forge profiles

`internal/forge/profiles` gives each storage account one profile with a permanent handle ([ADR 0082](adr/0082-forge-profiles.md)).
Profiles are off unless `margit-forge serve` has a database.

- One transaction inserts the profile and reads it back by account ID.
  If another account holds the handle made from the claim, it inserts the default handle, and fails if that is taken too.
- The unique constraints on account ID and handle decide between concurrent sign-ins.
  The losing transaction waits for the winner to commit and then reads what it wrote.
- An existing profile is returned as it is, so changed claims or settings never rename it.
  Repeating the call after a lost commit reply returns the committed handle.
- An account without a profile, a schema that doesn't match this build and an unavailable database are distinct errors.

The sign-in callback assigns the profile after storage has created the session and before the browser gets its cookie ([Spec 9](spec/09-auth.md#766-profiles)).

1. The web UI exchanges the session for a read token and asks the caller route whose token it is.
1. It compares the answer's subject with the issuer-qualified `sub` of the ID token.
   A mismatch or a refusal by storage ends the sign-in without a cookie.
1. It passes the account ID and the configured claims, but no token, to the function that assigns the profile.

- The three steps share a limit of two seconds.
  When storage or PostgreSQL is unavailable, the user is signed in without a profile, and the next sign-in tries again.
- The log says which step failed, but holds no subject, account ID, claim, handle or database error text.
- While storage has accounts off, it names no account and the forge creates no profile.

`GET /-/profile` shows a signed-in user their own handle ([Spec 9](spec/09-auth.md#767-profile-page)).

- Every request exchanges the session and asks the caller route for the account.
  Nothing else in the request selects an account.
- A revoked caller can still get their handle until the storage pods see the revocation, which takes up to 10 seconds plus one bucket GET ([Spec 9](spec/09-auth.md#62-pod-cache-and-revalidation)).
  A suspension takes effect within 10 seconds of its commit ([ADR 0083](adr/0083-account-suspension.md)).
  A request that storage authenticated before then can finish.
- The page looks up the profile in a read-only transaction and never creates one.
- The steps share the same limit of two seconds.
- An invalid session is a 401 page, a denial by storage 403, a caller without an account or a profile 404, and an unavailable storage or database 503.
- There is no page for another person's profile and no list of profiles.
  Signed-in visitors see the handle of a person beside the commits and tags signed with that person's [signer keys](#signer-keys).
- Without a database the route doesn't exist and the header has no link to it.

`cmd/margit-forge` reads the profile settings, opens the connection pool and passes the functions that assign and look up a profile to the web UI, which knows nothing of PostgreSQL.

- Opening the pool reads the DSN file and makes no connection, so startup doesn't wait for PostgreSQL.
  It never creates or migrates the schema.
- Assigning new handles is a separate setting that is off by default.
  While it is off, existing profiles can still be read.
  An operator keeps it off after a restore until the [lost handles are back](recovery.md#restore-missing-handles).

## Forge pull requests

`internal/forge/pulls` opens a pull request with its first version, lists those of a repository, reads, refreshes and closes one by repository ID and pull request ID, lists the versions of one, shows the diff of a version, and adds and lists comments on a version ([ADR 0076](adr/0076-pull-request-versions.md)).
It serves them as JSON under `/-/forge/v1/` in `margit-forge` ([Spec 14](spec/14-forge-api.md)).
The API is off unless the forge has a database and the reviewer secret that storage's active accounts route accepts.

To open a pull request, the handler makes these calls to storage with the caller's own bearer token:

1. The caller route names the person, who needs an account.
1. The repository route checks read access and gives the repository ID.
1. The active accounts route, with an empty list and the reviewer secret, checks write access and returns the repository ID again.
1. After a lookup of the idempotency key finds nothing, one comparison gives both tips and the merge base.
1. The active accounts route checks write access and the repository ID once more, because a comparison names no repository.
1. After the commit, the repository route checks read access and the repository ID before the handler answers.

- Between the third call and the lookup, the handler checks the intent value of the request, as described below.
- A retry makes the first three calls and the last one, and returns the recorded result without a comparison, so it works after a branch was deleted.
- If the branches can't be compared, the handler still checks write access again and then looks the key up again, because another attempt can have committed in the meantime.
- Reading a pull request makes the first two calls and then asks for one page of up to 100 branches, which storage answers from the manifest without git.
  The version is outdated if either tip in the page differs from the recorded one, or if a branch is missing and either there are no more pages or its name sorts before the last one in the page.
  If the page doesn't decide it, the handler compares the branches and uses only the tips of that comparison, so both always come from one manifest.
  The version is then also outdated if storage finds no branch or no merge base, or if the comparison is too large.
- The API's answer also says which branch has moved and whether the target can fast-forward to the source ([ADR 0112](adr/0112-automatic-pull-request-versions.md), [Spec 14](spec/14-forge-api.md#62-reading)).
  A tip that differs from the recorded one, or is gone, means moved, and an equal one alone means unknown, because a branch can move away and back.
  For an outdated version whose branches both exist, the handler therefore compares the branches even if the page decides the rest, and then uses only the comparison.
  If that comparison gives no answer, the rest comes from the page, `fast_forward` is null and `fast_forward_reason` says why.
  A comparison that failed also puts a warning in the log.
  That comparison ends at least 10 seconds before the request does, so that the last access check has time to run.
- With `-automatic-versions`, the API's GET and the web UI's page of an open, registered pull request also use storage's record of branch moves ([ADR 0132](adr/0132-matched-branch-movement.md)).
  `call.matchMoves` in `internal/forge/pulls/matched.go` asks for it with the forge credential, unless both branches are already known to have moved or can't be compared.
  If the record adds a move, it compares the branches with `review=true` and the caller's token.
  It uses the pair only if the marker and both `seq` match, and asks for both once more if a `seq` differs.
  Otherwise the answer of the tips stays, and a failed call puts a warning in the log.
  These calls share the time limit of the comparison above.
  The marker comes from the registration in the database, which needs only the grants to register.
- The web UI's page of an open pull request uses the same code, with at most 10 seconds for that comparison and the calls for storage's record.
  That time ends at least 30 seconds before the page's time does, which leaves 20 for the recorded diff and 10 for the access checks around it.
  For any other pull request the page reads only whether the version is outdated, because nobody can refresh it.
  If the pull request is open once its comments are read, because a merge was cancelled meanwhile, `pulls.ReadPull` reads the branches and the comments again.
- Listing pull requests makes the first two calls and one database query.
  A page is a range of the primary key, newest first, and its cursor is the last pull request ID.
  It compares no branches, so it holds only the recorded state and doesn't say whether a version is outdated.
  The query leaves out the descriptions, because 100 of them can be 1.6 MB.
- Adding a comment on a whole version or replying makes the first three calls, also for a retry, then one database write, and then the last call.
  It needs no comparison, because the comment names a recorded version.
- A line comment makes the first three calls and checks the intent and key before reading the version's diff.
  A retry returns the recorded comment without fetching the diff, even when storage no longer has the commits.
  For a new key, the comparison and file patch have at most 20 seconds together and leave 5 seconds for the write and access checks.
  The handler checks write access to the same repository again before storing the comment or refusing the position because of the diff.
  Before that refusal it also repeats the key lookup in case another attempt committed.
  The last call checks read access after the last query for both a comment and a refusal about the diff.
- Closing a pull request also makes the first three calls, for a retry too, then one database write, and then the last call.
  It compares no branches and moves no ref.
- Editing a description makes the same calls as closing.
- Refreshing a pull request makes the same six calls as opening one, and the same four for a retry.
  The lookup of the key also reads the version that the caller expects to be current, and the comparison is of that version's branches.
  If the pull request isn't open or has another current version by then, the handler answers 409 without a comparison.
- Listing the comments of a version makes the first two calls and one database read.
- Listing the versions of a pull request does too.
  A page is a range of the primary key, newest first, and holds only published versions.
  The same statement reads the ID of the current version, because the clocks of two pods can differ and the highest ID need not be the current one.
  It returns that ID for an empty page too, so a refresh that commits during the read can't make the ID and the page disagree.
- Before it answers with a pull request, a comment, a list of either or of versions, a conflict because a pull request isn't open or has another current version, or a refusal because its branches can't be compared, the handler calls the repository route again, because the repository can turn private while the database or storage answers.
  For a POST that succeeded the record is already committed then, so a refusal withholds only the response, and a retry returns the record once the caller has access again.
- A diff makes the first two calls and then compares the target and source commits that the version records.
  The answer is refused if its tips or merge base differ from the recorded ones, and it says whether storage truncated it.
- With `Accept: text/plain` a diff is storage's patch from the recorded merge base to the recorded source commit, whole or refused with 422 over 1 MiB.
  Two tips can have several merge bases, so the handler sends the recorded one as `base`.
  Storage names the commits that the patch starts and ends at in `Margit-Merge-Base` and `Margit-Head-Oid`, and the handler answers 503 if they aren't the recorded ones.
  This needs no second comparison.
- The patch of one changed file has a route of its own, which passes the file's raw path, and the raw old path of a rename, to storage with the same two commits.
  If storage has no such change, the answer is 422, and the handler never sends the whole patch instead.
- Every successful diff, a patch included, names the recorded branches, tips and merge base in `Margit-*` headers, in the form that an approval request takes ([ADR 0086](adr/0086-approval-attestations.md#approval)).
  The branch names come from the database, so the handler asks for the repository again after the comparison and before it sends them.
- `pulls.ReadChanges` and `pulls.ReadFilePatch` are the same two reads for a caller in the forge's own process.
  They check the commits and ask for the repository again in the same way.
- A repository ID that changes between the calls before the write ends the request before anything is stored.
- Opening, refreshing, commenting, closing and editing a description need an intent value in the header `Margit-Write-Intent`, so that a request from before a restore can be refused ([ADR 0099](adr/0099-forge-writes-after-restore.md)).
  The value is HMAC-SHA-384 under the forge's CSRF key, in unpadded base64url, over `margit-write-intent-v1`, the account ID and the repository ID, separated by NUL.
  The forge doesn't store it, and it changes only when the operator replaces the CSRF key.
- `GET {repo}/write-intent` returns the value after the first three calls and uses no database.
- `GET {repo}/write-intent/checked` makes the same calls before checking `Margit-Expected-Account-ID` and `Margit-Expected-Repository-ID` ([ADR 0127](adr/0127-cli-write-destinations.md)).
  It checks each header for one ULID, then compares both IDs with storage's answers.
  A missing, repeated or malformed header is 400 and either mismatch is 409 with `write identity mismatch`.
  On a match it returns the same value as `checked_intent` without either ID or a database lookup.
  `Forge.CheckedWriteIntent` in `pkg/client` requires this answer and never falls back to the unchecked GET.
  The caller supplies the IDs it got from storage.
  On refusal the client reports the HTTP status and discards the response text and request ID, which could repeat either ID.
- The value is checked in constant time after the first three calls, before the database is used and before a comparison.
  A missing, repeated or malformed value is 400.
  One made with another key, or for another account or repository, is 409, even if the idempotency key is recorded.
- The request digest doesn't cover the value, so a retry with a new value and the recorded key returns the first result, except for the description fields and, after an edit, the state, which are as they are now.
- Cookies are never read, so a browser session can't use the API.
  The [web UI](#web-ui) has pages of its own.
- `pulls.PostComment`, `pulls.PostClose` and `pulls.PostDescription` are the routes to comment, to close and to edit a description for a caller in the forge's own process.
  They make the same checks, except that storage confirms write access through a session route and not through the active accounts route, and that the web UI checks its form token in place of an intent value.
  `pulls.PostDescription` also reports whether a failed edit can have been stored.
  It says no only if the edit failed before the commit or the error proves that the commit was never sent.
- `pulls.PostOpen` and `pulls.PostRefresh` are the routes to open and to refresh, in the same way.
  The forms of the [web UI](#web-ui) call them.
  They share the steps after the first write check with the API, and differ from it in [how they register](#forge-pull-requests) and in refusing a refresh that would record the same commits.
- Responses hold no account ID or subject, so a comment doesn't say who wrote it.
- An automatic version has an empty author in `pulls.Version`, and no response or page says that it is automatic.
  A version that has a registration by a person too, or an author that doesn't fit its kind, is a 503 on every route that returns a pull request with it, the list of pull requests included.
  The list of versions doesn't check this, because it reads neither authors nor registrations.
- Every response with a pull request says in `independent_review_eligible` whether its version has a `published` registration or is an [automatic version](#automatic-version-format) of a pull request that was opened with one.
  An automatic version is in the table only once storage has registered it, and storage does that only for such a pull request.
  If the registration of the opening is missing or not `published`, the field is false, and [no merge is reserved](#forge-pull-requests) either.
  The registration of the opening is the one with a null `expected_version_id`, for this field and for the merge.
  If several `published` ones have it, nothing tells which of them opened the pull request, so the field is false and no merge is reserved.
  `created_at` can't identify it, because a later version can have the same time.
  The same statement reads the version and its registration, so the answer belongs to that version.
  It never changes for a version, so a retry returns the first answer.
- The log names the failed step and a status, without text from storage or the database.

The database code keeps these rules:

- One statement inserts the idempotency key, the pull request and its version, or nothing if the opener's account already used the key in that repository.
  A concurrent request with the same key waits for the first one to end.
- The digest covers the operation, the title, both refs and a description that isn't empty.
  It leaves out the OIDs, because a branch can move between a request and its retry.
- A retry with the same digest returns the pull request as it was opened, with the OIDs recorded then but the current description.
  A different digest under the same key is a conflict and changes nothing.
- A pull request that is opened this way, without the registration described below, never qualifies for independent review.

Closing has rules of its own:

- One statement closes the pull request, records the closer's account ID and subject, and inserts the key, but only if the pull request is open and its current version is the one the caller named.
  Of two concurrent closes, the second waits for the first and then finds the pull request closed.
- A close or a refresh of a pull request that is `merging` or `merged` changes nothing, leaves its key free and gets a conflict that names the state.
  The [reservation of a merge](#forge-pull-requests) locks the same row and requires `open` too, so a merge and a close can't both win.
- A cancelled merge opens the pull request again.
  If that commits after a close or a refresh was refused and before the transaction reads why, it finds an open pull request at the right version, and still reports the pending merge.
  It looks the key up once more after that, because the same request can have succeeded on another pod in the meantime, and then returns that result.
- If the key was used for another request, the transaction rolls back.
- The digest covers the operation, the pull request ID and the version ID.
- A retry never changes the recorded closer, even from another login of the account.
  The time of the close isn't stored.

Editing the description has rules of its own ([ADR 0105](adr/0105-pull-request-description.md)):

- One statement replaces the text, raises the revision and inserts the key, but only if the account opened the pull request and the revision is the one the caller named.
  The state doesn't matter.
  Of two concurrent edits, the second waits for the first and then finds another revision.
- If the key was used for another request, the transaction rolls back.
- The digest covers the operation, the pull request ID, the revision and the text.
- A retry returns the version that was current at the first attempt, but the description and the state as they are now, because the key records neither.

Refreshing adds a version, with these rules:

- One statement makes the new version the current one, inserts it and inserts the key, but only if the pull request is open and its current version is the one the caller named.
  Refreshes and closes of one pull request wait for each other, so only one of them succeeds at a version.
- The statement copies the refs from the version the caller named and changes neither the opener nor an earlier version.
  The new version records its own author's account ID and subject.
- The digest covers the operation, the pull request ID and the version the caller named, and leaves out the OIDs.
  The key's row names the new version, so a retry returns that one, as open, whatever happened since.
- If the key was used for another request, the transaction rolls back.
- The lookup before the comparison reads the state of the pull request first and the key second.
  In the other order, a retry could miss the key of an attempt that commits in between and report its version as a conflict.
- The commits can be the same as before.
  Without the registration described below, the new version isn't registered in storage.

The [Forge API approval route](spec/14-forge-api.md#625-approving-a-version) uses the caller's bearer token on every attempt.
It makes the first three calls above and checks the repository ID before `pulls.reserveApproval` reserves an operation ID.
Storage checks the review marker before the receipt, so this route needs no intent value.

- The forge chooses a fresh ULID.
  One statement inserts the key only if the reviewer's full refs, both tip OIDs and the merge base match the immutable version in that repository and pull request.
  The key and version together keep the values of the request.
- A second statement reads the operation ID and digest under the key, even if a concurrent attempt inserted it.
  The forge computes a [separate key digest](adr/0100-review-request-digest.md#consequences) as SHA-384 over `approval`, a NUL and the raw bytes of `reviewdigest.Approve` for that ID and the caller's values, including the account and subject.
  Another login of the same account therefore gets a conflict.
- The function returns the operation ID only after PostgreSQL confirms the commit.
  The reviewer must supply the comparison on every attempt ([ADR 0086](adr/0086-approval-attestations.md#approval)).
  The forge never sends an approval from the row or stores its outcome.
  Only storage's receipt says that it recorded the approval.
- The forge sends the request once to [storage](spec/13-storage-api.md#46-approvals-and-withdrawals), even if the pull request has closed or another version is current.
  Checking either in the forge could hide an earlier success.
  Storage decides whether the version can still be approved.
- The forge checks read access to the same repository again before returning the IDs and sequence number, a comparison mismatch or a refusal from storage.
  If that check fails, the forge withholds the answer even when storage has committed the approval.
  A refusal from storage settles only this send, and a lost reply can leave the outcome unknown even after a retry.
  A receipt after withdrawal leaves the approval withdrawn.

`pulls.ReserveMerge` reserves a merge ([ADR 0092](adr/0092-browser-merge.md#reservation)), with these rules:

- One transaction changes the pull request from `open` to `merging` and inserts the operation and its key, but only if the version that the caller named is current and has a published registration.
- For an automatic version, the marker is that of the published registration that opened the pull request.
  A repository never gets another marker that storage takes ([ADR 0087](adr/0087-review-storage.md#marker)), so both have the same one.
  Without that registration the records contradict each other, and nothing is reserved.
- It locks the row of the pull request before it reads the key.
  A cancelled merge opens the pull request again at the same version, so without the lock a retry could miss its key and reserve a second operation.
  If there was no row to lock, it reserves nothing, even if the first publication commits right after.
  It still returns the recorded operation or the conflict if the key was used.
- The refs, the commits and the marker of the binding come from the version and its registration, the deadline is 15 minutes ahead by the database's clock, and the forge computes the request digest itself.
- A binding of more than 3,584 encoded bytes is refused before anything is written, because storage would refuse its cancellation too.
- The digest of the key covers the kind of request, the pull request ID and the version ID.
  The kind is `merge` for the API and `browser-merge` for the web UI, so a key that one of them used is a conflict on the other ([ADR 0113](adr/0113-browser-merge-handoff.md#merges-that-the-forge-api-reserved)).
  A retry returns the recorded operation as it is now, pending or settled, and never reserves again or changes the binding, even from another login of the account.
- If the key was used for another request, or doesn't name the new operation after the insert, the transaction rolls back.
- It doesn't check the intent value and sends nothing to storage.
  Its caller has to check that value, and has to get the registration from storage again unless the key already has a reservation, as described below.

`pulls.SettleMerge` ends an operation with the receipt that storage returned for it ([ADR 0092](adr/0092-browser-merge.md#recovery)), with these rules:

- One transaction changes the operation from `pending` to the outcome in the receipt, and the pull request from `merging` to `merged`, or to `open` if storage cancelled the merge.
  If the pull request isn't `merging` at the version of the operation, the transaction rolls back.
- Every value of the receipt's binding, with the request digest and the marker, must equal the recorded one.
  Any difference, or an outcome other than the two, changes nothing.
- It locks the row of the pull request before it reads the operation, in the same order as a reservation.
  Two pods can therefore settle one operation, and the second finds the outcome that the first recorded.
- The same receipt again changes nothing and succeeds, also after another merge of the pull request was reserved.
  A receipt with the other outcome is refused, because storage records only one.
- Only a receipt settles an operation.
  It never reads the deadline, and a missing receipt, a refusal or a timeout has no way in, so the operation stays pending.
- It needs no person, idempotency key or intent value, and sends nothing to storage.
  Its caller gets the receipt with `GetMergeReceipt` or `CancelMerge`, which also check its form.

`pulls.ReserveAutomaticVersion` records the request for an automatic version after storage reported that the source branch has moved ([ADR 0112](adr/0112-automatic-pull-request-versions.md#forge)), with these rules:

- One transaction locks the row of the pull request and inserts a pending request with a new version ID.
  It does so only if the pull request is open, the reported version is current and registered, the reported marker is that of the registration, and the repository's name is known.
  The current version can be a person's or an automatic one, whose marker is that of the opening, as for a merge.
- The name only finds the repository in storage's paths.
  The request also holds the repository ID, which alone says where the pull request belongs.
- All reservations for a pull request wait for the same lock, so pods that saw the same move get the same request.
- If the move has a request, it returns that one unchanged, even if the current version or the repository's name is another one by now.
  This happens when a person's version that storage registered before the move is published after the request.
- It returns no request that has ended or was published, and none with another marker or of another forge client.
  Storage gives its first answer again only to the client that sent the request, so another client could never finish it.
  Such a request stays as it is, and the next move of the source gets a new one.
- It never changes the pull request, so a close, a merge or a refresh only waits for the short transaction.
  While a merge is pending it returns nothing, and after a cancellation it returns the same request again.
- It sends nothing to storage and reads neither `next_send_at` nor a credential.
  Its caller gets the report from storage first, with the name and version that the pull request holds, and passes on only a move of the source.
  Before each send, the caller must claim it with `pulls.ClaimAutomaticSend`.

`pulls.ClaimAutomaticSend` allows one send of that request, with these rules:

- One transaction locks the row of the pull request and then changes the request, only if the pull request passes the checks of a reservation again and the request is `pending` and due.
  Of two pods that claim at once, the second waits for the lock and is then refused until the stored wait has passed.
- The marker and the forge client of the caller must equal the recorded ones.
- It sets `next_send_at` to the time of the claim plus `retry_wait_seconds`, and doubles that wait up to 900 seconds.
  The `UPDATE` reads the database's clock after the lock, both to check that the request is due and to set the next time, so a wait for the lock doesn't shorten the wait for the next send.
- It returns the recorded request unchanged, so every send repeats the same values.
- The same transaction counts the `cancelled` rows in `merge_operations` for the repository, the pull request and its current version.
  It returns that number, which the caller passes to `pulls.PublishAutomaticVersion` with the report that it asks for after the claim.
- It sends nothing to storage.
  Its caller sends the request only after the commit succeeded, so no transaction is open during the send.
  If the reply to the commit is lost, the caller sends nothing and claims again after the wait.
- A pending merge refuses the claim and leaves the wait as it is, so a cancelled merge resumes the request.
- A claim doesn't exclude another send, because its commit or its send can take longer than the wait.
  Another pod can then claim and send the same request.
  Storage has to answer a repeated request with the first registration if that succeeded.
  It doesn't repeat a refusal, so a later send can succeed, for example after compaction made room in the manifest.

`pulls.PublishAutomaticVersion` makes the version that storage registered for the request the current one, with these rules:

- Its caller passes the request that it sent, storage's answer with both tips and the merge base, and storage's report that the current version's source last moved at the `source_seq` of the request.
  The current version can be a person's version that was published after the request, and the report must then be about that one.
  A version that was registered after the move has no such report, so it isn't replaced.
- One transaction locks the row of the pull request, inserts the version, makes it the current one and changes the request from `pending` to `published`.
  It does so only if the recorded request equals the one that was sent, the report has the request's marker and forge client, and the pull request is open at the reported version, which is registered with that marker.
- The refs come from the version that the request names as the previous one, and `created_at` from the request, whose time is also in the version ID.
  The version has no author.
  The repository's name on the pull request stays, because the one in the request can be older.
- It reads the version back before the commit, and rolls back if the pull request has no published registration of its opening, because storage registers no automatic version then.
- It changes no earlier version and no comment.
  Approvals are in storage and name their version, so they stay with it too.
- If the request is already published, it changes nothing and succeeds, whatever became of the pull request since.
  Pods that publish at once, and a retry after a lost reply to the commit, therefore get the same result.
  An answer with other commits than the published version is refused.
- A pending merge refuses the publication and leaves the request pending.
  After a cancellation, the caller must get a new report from storage before it publishes, even though the current version is the same, because the source can have moved during the merge.
  If the report names a later move, the caller reserves a request for that one and doesn't publish the earlier request.
- The caller also passes how many merges of the current version were cancelled at a time before it asked for the report.
  The transaction counts them again under the lock, and refuses the publication if the number differs, because the report can then be from before a cancellation.
  A cancellation takes the same lock, and a `cancelled` operation is never changed or deleted, so the same number shows that no merge of that version was cancelled in between.
  This compares no times and no order of IDs.
- A close, a finished merge or another current version refuses it too, and the request also stays `pending`.
  Only `pulls.EndAutomaticRequest` ends it.
- A person's refresh that is still being registered gets a conflict once the automatic version is current, as after another refresh.

`pulls.EndAutomaticRequest` changes a request from `pending` to `ended`, so that no later call claims a send of it or publishes it, with these rules:

- It is a transaction of its own, which no close, merge or refresh by a person calls.
  It locks the row of the pull request like the functions above, and changes only the state of the request.
- Its caller passes the whole request, which must equal the recorded one.
- A closed or merged pull request ends the request without evidence from storage.
- While a merge is pending it changes nothing, whatever the evidence, because the merge can be cancelled.
- For an open pull request, one of three things ends the request.
  The caller passes what storage said for the first and the last:
    - Storage refused exactly this request with the code `superseded`.
      Every other code leaves it `pending`, `manifest_too_large` included, because compaction can make room.
      So does an unknown outcome.
    - An automatic version of the pull request was published for a later move, so storage registered it after the move in the request.
      The recorded `automatic_source_seq` shows this without a report, also after the source branch was deleted or a person's refresh replaced the version.
      It must equal the `source_seq` of that version's own request, which must be `published`.
      That request and the published registration of the opening must both have the request's marker.
      If several published registrations claim to have opened the pull request, the version shows nothing, even if all have the same marker.
      A version that also has a row in `pull_request_registrations`, in any state, shows nothing, because the two records contradict each other.
      The search reads the later requests of the pull request in the order of their `source_seq` from the unique index on it, and stops at the first match.
      Without a match it reads all of them.
    - Storage reports that the source hasn't moved since it registered the current version, and that the last move before that is the one in the request or a later one.
      The report must have the request's marker and forge client, and that version must be published with a registration under that marker.
- A person's version ends the request only through that report, because it records no move.
  The times and IDs of versions don't show when storage registered them.
- A report that the source has moved since then ends nothing by itself, even if it names a later move, because it doesn't say on which side of the registration the move in the request was.
  A report with an earlier `seq` ends nothing either, because storage made it before the move.
- A report that the version in `previous_version_id` already had the move is an error, because the request exists only because storage reported the opposite.
- It never changes a published request, and succeeds without a change if the request has already ended.
  A retry after a lost reply to the commit is therefore safe.
- It can't stop a send that was claimed before.
  A pod can claim a send and pause while another pod ends the request, and storage can still register the version when the first pod sends it.
  `pulls.PublishAutomaticVersion` then refuses to publish that version.

`pulls.PendingAutomaticRequests` lists the pending requests that a forge has to continue, for example after a restart, with these rules:

- It returns a page of at most the given number of requests of one forge client, from every repository.
  A poll therefore needs no list of repositories, and finds the requests of a repository without an open pull request too.
- The repository ID in a request says which repository it belongs to.
  The recorded name selects nothing, because it can lead to another repository by now.
  Another client's requests are left out, because that client alone can get storage's first answer again.
- The pages are in descending order of repository ID, pull request ID and version ID.
  Within one client, `automatic_version_requests_pending_idx` has these columns in ascending order, so PostgreSQL can scan it backward from the cursor and read a page without a sort.
  In a round, the cursor strictly decreases, so every round ends, and a request that stays pending delays none after it.
  A page that isn't full ends the round with an empty cursor, and the next call starts a new one.
  If the last page is full, its cursor isn't empty, and one more call that returns no requests ends the round.
  If the read fails, the cursor stays where it was.
- The query also limits the repository ID and ID of the pull requests by the cursor, so PostgreSQL can start an index scan of the pull requests at the cursor, in a merge join too.
  The planner can still choose another plan, such as a hash join or a sequential scan, which can read the rows before the cursor again.
- `automatic_version_requests_pending_idx` covers only pending requests, so a page doesn't have to read the whole history of published and ended ones, which are never deleted.
  The index entry of a request that was published or ended can remain until a vacuum.
  A poll can visit such an entry, which takes time but doesn't change the result.
  The planner can still choose another plan, such as a scan of the table when it is small.
- Each item has the whole recorded request, the current version, the state of the pull request and whether the stored wait has passed, all from one statement.
  For an open pull request, the caller asks storage about the current version, which can be another one than the request names.
  If an automatic version for a later move was published under the marker of the request, no report is needed, because `pulls.EndAutomaticRequest` finds that version itself.
  The list doesn't tell which requests are covered.
- It includes requests of closed and merged pull requests, whatever their wait, because only `pulls.EndAutomaticRequest` ends them, and that needs nothing from storage.
  It also includes those that wait for a pending merge or for the next send, so the caller can skip them without a call to storage.
- It takes no row locks and claims no request, so two pods can get the same one, and the functions above check everything again.
  Like every transaction here, it shares the migrator's advisory lock, so a migration waits for it.

`pulls.OpenVersions` lists the versions that a forge can ask storage about to find moves of their source branches, with these rules:

- It returns a page of at most the given number of versions, of every repository, in descending order of repository ID and then pull request ID.
  These two IDs are also the cursor, which works like that of `pulls.PendingAutomaticRequests` and names no version.
- It returns the current version of each open pull request that has the repository's name, if that version was published with its registration.
  These are the versions for which `pulls.ReserveAutomaticVersion` can record a move.
  A pull request with a pending merge is left out until the merge is cancelled.
- The marker is that of the version's own registration or, for an automatic version, of the registration that opened the pull request.
- Each item has the repository ID, the pull request ID, the version ID, the repository's name and the marker, and no ref, commit or person.
  The caller has to check that the name still leads to the repository ID.
  Two pull requests of one repository can hold different names.
- It leaves out a pull request whose records contradict each other, so that one such pull request doesn't stop the poll of the others.
  Examples are an automatic version that also has a registration by a person, and one whose pull request has several published registrations of its opening.
- One statement reads the page.
  For each pull request that it reads, it looks up the version and a person's registration by their whole keys, and the opening in the partial index `pull_request_registrations_opening_idx`.
  The length of a pull request's history of refreshes and automatic versions therefore doesn't matter.
- The pages have the order of the partial index `pull_requests_open_idx`, so PostgreSQL can read one without a sort.
  That index holds only the open pull requests that have a name, so a page doesn't have to read the closed and merged ones.
  The planner can still choose another plan, such as a scan of the table when it is small.
- It locks nothing, and `pulls.ReserveAutomaticVersion` checks everything again.

`(pulls.SourcePoll).Page` connects that list to `pulls.ReserveAutomaticVersion`, with these rules:

- It reads one page of `pulls.OpenVersions` and asks storage once for each repository ID, name and marker in it.
  The name is part of the group, because it is the path of the question, and two pull requests of one repository can hold different names.
- The question goes through a function that the caller supplies, which authenticates as the one forge client whose ID the poll puts in every request.
  The poll holds no person's credentials.
  `pulls.AskMoved` makes that function from a storage client and the forge credential, and sends one `GetMovedVersions` for each question.
  It fills the report from storage's answer and not from the question, and returns the client's errors unchanged.
  The caller must give `AskMoved` the credential of the poll's client, because a question carries no client ID to check it against.
- It uses a report only if the report has the marker of the question and exactly its versions, each with its repository ID, in the same order, and both `seq` values of every version are at least 2.
  It checks the whole report before the first reservation, so one wrong version discards the report for its group.
- It reserves a request for each version whose source moved, with the `seq` of the last move, also if the branch is back at the same commit.
  A move of only the target reserves nothing.
- No transaction is open during a question, so a close, a merge or a refresh doesn't wait for storage.
  If one of them commits before the reservation, or the request for the move has ended or was published, the poll skips that version, which isn't a failure.
- A failed question, a wrong report or a failed reservation skips only its versions, and the cursor still advances, so one repository can't stop the poll of the others.
  The next round asks again about the version that is current then.
  If its source has moved since its registration, storage names only the last move, which can be later than the one that the failed poll missed.
- If the page can't be read or the caller cancels, the cursor stays where it was.
  Requests that were recorded before that stay, and repeating the page returns them unchanged.
- Its error counts the failures and has a fixed text for the first one, without an ID or a text from storage or the database.
- The list, each question and each reservation have their own time limit.
  The questions run one after the other.

`(pulls.SourcePoll).Continue` takes one request from `pulls.PendingAutomaticRequests` as far as it can go, with these rules:

- It first calls `pulls.EndAutomaticRequest` without evidence, which ends the request of a closed or merged pull request and one that a published automatic version for a later move covers.
  This also reads the state of the pull request again.
  While a merge is pending, or if the request isn't due, it does nothing more and asks storage nothing.
- Otherwise it asks storage about the current version, with the checks of `Page` on the report.
  This report is from after the cancellation of a merge that was pending before.
  A report whose last move is earlier than the one in the request is refused, because `seq` only grows.
- If the source hasn't moved since storage registered the current version, the report ends the request.
- If it has moved, `Continue` claims a send of this request, and sends what the claim returned only after its commit succeeded.
  `pulls.RegisterAutomatic` checks that the credential names the client of the claim before it calls `RegisterAutomaticVersion`.
  It returns the three commits from storage, or the client's error unchanged.
  If the report names a later move, it still claims the request that it was given and not the one for that move.
  Storage then refuses the request as `superseded`, or repeats its first answer if an earlier send registered it.
- Only a 409 with the code `superseded` and a known outcome ends the request.
  After every other refusal, `manifest_too_large` included, and after an unknown outcome, the request waits for its next send.
- After an answer it asks storage about the same version again, because the source can move, and a merge can start and be cancelled, during the send.
  It publishes the answer only if the last move in this second report is the one in the request.
  Otherwise the request stays `pending` until the version for the later move, a person's refresh, a close or a merge ends it.
- The second report is refused if it contradicts the first one, for either branch.
  That is an earlier last move, the same last move with another answer to whether the branch moved, or a later one of a branch that hasn't moved.
- It passes the number of cancelled merges from the claim to the publication.
  A merge that starts and is cancelled during the send or the second report therefore stops the publication, even if the source didn't move.
  The request stays `pending`, and the next call that finds it due sends it again and gets new reports.
- A refresh by a person during the send stops the publication, because the version that both reports are about isn't current anymore.
  The next call asks about the new one, and storage either shows that it covers the move or repeats its first answer for the publication.
- The questions and the send go through functions that the caller supplies, which authenticate as the poll's forge client.
  It refuses a request that another client recorded, and holds no person's credentials.
- No transaction is open while it waits for storage, and each step has its own time limit.
- Its errors have fixed texts without an ID or a text from storage or the database.
  A change of the pull request or of the request by someone else isn't an error.

`(pulls.SourcePoll).Round` polls every repository once, with these rules:

- It calls `Page` for all pages of the open versions, and then `Continue` for every request in all pages of `pulls.PendingAutomaticRequests`.
  A move that it finds can therefore be published in the same round.
- The caller gives the page size of both lists, which has to be positive and at most the number of versions that storage takes in one question, which is 100.
  The forge uses 100 for both lists to keep the number of storage reads down ([measurements](performance.md#round-results)).
- A failure skips only the versions or the request that it concerns.
  If a page of a list can't be read, that list ends for this round, and the pending requests are still continued after the list of open versions failed.
  Both cursors strictly decrease otherwise, so every round ends.
- Its error counts the failed pages and requests, and keeps only the first failure, with the fixed text that `Page` or `Continue` gave it.
- If the caller cancels, it starts nothing more and returns the cancellation.
  All progress is in the database, so the next round starts from the beginning in any pod and repeats no publication.
- It does one step at a time and doesn't wait between rounds, so the caller has to wait, also after an error.

Each `margit-forge serve -automatic-versions` starts one poll after setup.
It needs `-forge-credential-file` and uses the storage client without a token source.
The first round starts immediately.
The pod waits 30 seconds from the end of each round, including a failed one, so even a slow round never overlaps the next on that pod.
Shutdown cancels the poll and waits for it before closing the database.

`pulls.PendingMerges` lists the pending operations that recovery has to finish, with these rules:

- It returns a page of at most the given number of operations, from every repository and forge client, in descending order of repository ID and then pull request ID.
  A pull request has at most one pending operation, so these two IDs are also the cursor.
- In a round, the cursor strictly decreases in a finite ordered key space, so every round ends.
- The index `merge_operations_pending_key` has the order of the pages, so PostgreSQL can read a page backward from the cursor without reading and sorting every pending operation.
  The planner can still choose another plan, such as a scan of all of them when there are few.
- The next cursor is the last operation of the page, whatever became of it.
  An operation that can't be settled therefore delays none after it, and it comes again in the next round.
- After the last page the cursor is empty and the next call starts a new round.
  If the read fails, the cursor stays where it was.
- It returns operations before and after their deadline.
  It locks nothing, so two pods can get the same operation.

`pulls.ReplayMerge` returns the operation that an idempotency key names, pending or settled, and changes nothing.

`internal/forge/pulls/preflight.go` has the steps that a merge request takes before anything is sent to storage to merge ([ADR 0099](adr/0099-forge-writes-after-restore.md#merge)):

1. `(*handler).reserveMerge` reads the body, checks the person, read access and write access, and then the intent value, also for a retry.
   Until then it uses no database.
1. `call.merge` reads the version with its registration, and then calls `ReplayMerge`.
   If the key has an operation, that is the result, and storage isn't asked for the registration.
   If the key was used for another request, or the pull request isn't open at a registered version, the request ends here.
1. It gets the registration from storage with the recorded marker, and goes on only if every value matches the recorded one.
   After a restore storage refuses this, so nothing is reserved, the key stays free and the pull request stays open.
   For an automatic version it expects `automatic`, no author, and the opener and first version of the pull request.
   A registration by a person under the same ID therefore doesn't match, and neither does the reverse.
1. It checks write access again, because the person can lose it while storage answers.
1. It calls `ReserveMerge`, which decides alone if another request changed the pull request or used the key in the meantime.
1. It checks read access again before it returns the operation or a conflict about the pull request.

- It holds no transaction while it waits for storage.
- The client ID in the binding comes from the credential that asked for the registration.
- `call.merge` leaves the first step to its caller, because `PostMerge` checks a form token in place of the intent value.
- It tells its caller whether this request made the reservation, which is true for one request of each operation.

`(*handler).mergePull` in `internal/forge/pulls/submit.go` is the merge route of the API ([Spec 14](spec/14-forge-api.md#623-merging)), with these rules:

- Only the request that made the reservation sends the merge, once, after the reservation is committed.
  A retry sends nothing, also if the first request stopped before its send, because no row says whether it did.
  Such a merge stays pending until recovery cancels it after the deadline.
- A receipt goes to `SettleMerge`, which records its outcome and not its `seq` or `entry_key`.
  If that fails, the answer is that the merge is pending.
- After a refusal and every other failure the operation stays pending until recovery has a receipt, and the answer is 503.
  A refusal proves only that the refused request committed nothing, and a merge that a proxy delivered twice can still commit ([ADR 0107](adr/0107-merge-manifest-cap.md#refusal-and-retries)).
  The log has the status and the known code of storage's answer, and no ID, value of a binding or text of an error.
- A committed operation is 200 with the merged pull request, a pending one 503 and a cancelled one 409, for the first request and for every retry.
- `NewHandler` registers the route only if its caller asks for it, and otherwise the path is an unknown one.
  `margit-forge serve` asks for it only with `-api-merges`, which is off by default and which no other flag implies.
  `serve` refuses to start with that flag but without `-recover-merges`, because nothing else ends a merge whose reply was lost.
- The forge can't tell which rules a storage pod enforces.
  The operator turns the flag on only once every storage pod enforces [required checks](adr/0098-required-status-checks.md) ([deployment.md](deployment.md#merge-through-the-api)).

`pulls.PostMerge` reserves a merge for the web UI ([Spec 14](spec/14-forge-api.md#624-reserving-a-merge-in-the-browser), [ADR 0113](adr/0113-browser-merge-handoff.md)), with these rules:

- It confirms write access with the visitor's session and lets its caller check the form token, and then takes the steps of `call.merge`.
- It sends no merge and asks for no ticket, whether or not this request made the reservation.
- It succeeds for a pending and a committed operation, and gives 409 for a cancelled one.
- For a key without an operation, it gives 422 if the recorded version isn't a fast-forward, before it asks storage for the registration.
  The check uses only the version's row, and storage still decides about every merge.
  The API's route doesn't make it.
- Recovery ends its operations like those of the API, and reads nothing about who reserved them.

`pulls.PendingBrowserMerge` returns the pending operation of a pull request that a visitor can still confirm, and changes nothing.
It compares the account ID, the subject and the deadline, by the database's clock after any wait for the migrator, and then the digest of the operation's key with that of the form for the recorded pull request and version.
A merge that the API reserved is therefore not found.
Its caller has to check write access, and must not show the operation ID.

`pulls.MergeTicket` asks storage for the ticket of that operation ([Spec 14](spec/14-forge-api.md#6242-continuing-to-storage)), with these rules:

- It confirms write access with the visitor's session, finds the operation with `PendingBrowserMerge` and compares the continuation in the link with the value for that operation.
  A wrong value gets the same 404 as no operation.
- The names, the binding and the deadline of the request come only from the row, and it writes nothing.
- A refusal of the forge's own credential is an outage and not a refusal of the visitor.
- Its errors hold neither the ticket nor the operation ID.

`pulls.MergeLink` returns the continuation for the link on the page of the pull request.
It shares the checks and the lookup with `pulls.MergeTicket`, so the page has a link only for a merge that the visitor can confirm, and it asks for no ticket.
It refuses a merge of another version than the page shows, because recovery can cancel one merge and the visitor can reserve another while the page loads.
Its caller has to check read access again after it, whatever it returned.

`pulls.RecoverMerge` makes one attempt to end one pending operation ([ADR 0092](adr/0092-browser-merge.md#recovery)), with these rules:

- It takes only the repository ID and the operation ID from its caller and reads the binding, the names and the deadline from the row.
  An operation that is already settled succeeds without a request to storage.
- It asks for the receipt first, before and after the deadline, and passes a matching one to `SettleMerge`.
- It sends a cancellation only if storage answers 404 with the code `receipt_not_found`, and the deadline had passed before it asked.
  The database's clock decides that, because it also set the deadline.
  The answer to the cancellation can be the receipt of the merge, and `SettleMerge` takes the result from its outcome.
- After every other answer the operation stays pending, also if the cancellation was refused or its reply was lost.
  Storage refuses every cancellation after a restore, so an operation without a receipt then stays pending until an operator reconciles it.
  At the manifest cap it stays pending until an operator [makes room](recovery.md#finish-a-merge-at-the-manifest-cap).
- `pkg/client` compares every value of the binding before it returns a receipt, and `SettleMerge` compares them again with the row that it locked.
- It holds no transaction while it waits for storage.
  Several pods can recover one operation, because storage records one outcome and the second settlement finds the first one's.
- Each step has its own time limit, so a slow lookup takes no time from the cancellation after it.
  The read of the row and the settlement have 30 seconds each, and the lookup has 90 seconds.
  The cancellation has 4 minutes, because one attempt in storage can take three times 60 seconds ([Spec 5](spec/05-wal.md), section 4).
- It uses only the forge credential and doesn't retry, so its caller has to.

`pulls.MergeRecovery` runs `PendingMerges` and `RecoverMerge` in the background, with these rules:

- Every pod runs its own loop over all pending operations.
  The pods don't coordinate, because several can recover one operation.
- A round goes through every page, and the next one starts 5 to 10 seconds after it.
  If the read of a page fails, the round goes on at the same page after the same wait.
- An operation that stays pending is tried again after a backoff that doubles from 10 seconds to 2 minutes.
  Every wait is shortened by up to half at random and the first round starts at a random time, so pods don't stay in step after a rollout or an outage.
- At most 8 attempts run at once, and with the read of a page they use at most 9 connections to the database.
  A concurrent source poll can use the tenth, leaving requests waiting for a connection.
  Each takes at most 6 minutes and 30 seconds, the sum of the limits of `RecoverMerge`, and the read of a page takes at most 30 seconds.
  An attempt that hangs holds only its own worker, and the round goes on with the others.
  If all 8 hang, the round waits for one of them.
- A pod remembers the backoff of at most 10,000 operations, in memory only, and forgets those that a round no longer lists.
  An operation that finds the memory full is tried in every round, still at most 8 at once, and never replaces a remembered one.
  A restart forgets every backoff.
- The end of the loop's context cancels the running attempts, and `Run` returns after the last one.
  The operations stay pending, and another pod or the next start continues from their rows.
- A panic in an attempt is logged with its stack, without the panic value, and counts as a failure.
- A failed attempt is logged with a fixed text for its cause, the status and known code of storage's answer, and the wait before the next one.
  A missing receipt before the deadline isn't, because it is normal until somebody confirms the merge.
- The log holds no ID, no value of a binding and no text of an error from the database or storage ([ADR 0101](adr/0101-forge-cancellation-actor.md#wal-read), [ADR 0108](adr/0108-merge-receipt-credentials.md#decision)).
  An operator finds the pending operations in `merge_operations`.

`margit-forge serve` starts `MergeRecovery` with `-recover-merges`, with these rules:

- The flag is off by default, because an existing forge that registers has no privilege on `merge_operations`.
  It needs `-forge-credential-file`, and `serve` refuses to start without it.
- It doesn't depend on a flag that lets people merge.
  A flag that turns on a route that reserves merges must require `-recover-merges`, as `-api-merges` does, because otherwise nothing ends an abandoned merge.
- Recovery starts after the listener is open, with the pod's database pool of 10 connections and a storage client that has no token.
- SIGTERM ends the loop and its running attempts at once, while the server finishes its requests.
  `serve` waits for both before it closes the database, also when serving fails.

The API and the browser can reserve merges independently.
Recovery continues for both kinds of reservation even after both entry points are turned off.

The routes to open and refresh register in storage only if the handler has the forge's own credential ([Spec 14](spec/14-forge-api.md#52-registering-in-storage)).
`margit-forge` passes the one in `-forge-credential-file`, and none without that flag.
It refuses to start if the file is malformed, if its secret equals another secret of the forge or if the OIDC client secret file or the database password contains it, and never runs without registration in that case.
It reads each secret file once and compares the values that it then uses, so a Secret that changes during startup can't bypass the comparison.
Registering needs [grants of its own](deployment.md#register-pull-requests-in-storage) for the database role.
With the credential, the routes differ in these ways:

- The comparison asks for the review marker with `CompareForRegistration`.
  A null marker leads to the rules above, without registration.
  An answer without a well-formed marker is 503 and stores nothing, because it can come from a storage pod that predates the marker.
- A refresh first reads whether the pull request was opened with a registration.
  If it wasn't, the comparison doesn't ask for the marker and the version isn't registered.
  If several published registrations claim to have opened it, the answer is 503 before the comparison, and nothing is stored.
- With a marker, the handler starts a registration, looks the key up again and hands the request to `Dispatcher`.
- Every lookup and write that finds an unpublished registration under the key goes to `Dispatcher` too, before any comparison, so no such request opens or refreshes without registration.
- A handler without the credential also hands such a request to `Dispatcher`, which then only reads the outcome and changes nothing.
  It answers 409 if the attempt was refused or superseded, and also if it is pending but a close, a merge or another refresh came first, because it can then never be published.
  While a merge is only pending, the attempt can still be published, so it counts as pending here.
  Any other pending attempt is 503, also for another login of the account.
  One statement reads the state and the pull request, with only the columns that the role of a forge without the credential may read.
- A first request makes eight calls to storage in place of six, because it also registers the version and then checks write access again.
  It makes nine if another request with the same key has counted a send by then, because it looks the registration up before it sends.
- An attempt that stays pending is 503, whatever status storage sent, and the log has that status and code.
  A refresh is 409 instead if a close, a merge or another refresh committed before the send or lookup failed.
  `Dispatcher` reads that after it has recorded what the failure proves, so an unresolved send stays counted and the attempt stays pending.
- With the credential, a refused attempt is 409, and so is one that only another login can send.
  Every 409 comes after the last check of read access.
- A registered pull request can still get a version without registration, if review has ended in the repository or the handler has no credential.
  `independent_review_eligible` is then false for that version.
  A retry that returns an earlier version has the value of that version.

`pulls.PostOpen` and `pulls.PostRefresh` register for a browser session ([ADR 0090](adr/0090-browser-review-actions.md#registration-and-retries)):

- They run the web UI's check of the form token and the handle before they look the key up, on a retry too.
- Every check of write access asks the session route, and `Dispatcher` sends the registration through `Sessions` with the same session.
  The session's read token only looks a registration up.
- They never open or refresh without registration.
  If the forge has no credential, storage names no marker or the pull request was opened without registration, the answer is `ErrUnregistrable` with status 422, and nothing is stored.
  A key that already has a result still returns it.
  A key whose registration isn't published gets the answers above, also without the credential.
- `PostRefresh` refuses with status 422, and stores nothing, if the comparison has both tips of the current version (`ErrUnchanged`), if the branches have diverged and the source hasn't moved (`ErrRebaseNeeded`), or if the target contains the source (`ErrIntegrated`).
  `Movement.checkRefresh` holds this rule, and `ReadPull` uses it too, so the page offers a refresh only where the form would be accepted.
  `PostRefresh` checks the comparison that the registration would record, and looks the key up again before it refuses.
  With `-automatic-versions`, `call.matchRefresh` first asks for storage's record of branch moves after `ErrUnchanged` or `ErrRebaseNeeded`, and applies the rule again if the record matches that comparison ([ADR 0132](adr/0132-matched-branch-movement.md)).
  It doesn't ask if the target contains the source, because no move can then allow a refresh.
  If a `seq` differs, it asks for both once more, and the new comparison then names the commits.
  These calls get at most 20 seconds, and none of the last 40 of the deadline below.
  If they fail, the first refusal stays and its log line has the cause.
  The API still adds such a version.
- A refusal with status 409 also wraps `ErrNotPending` if the form needs a new key, and `ErrOtherLogin` if the first login can still finish with the same key.
  For a refresh it wraps `ErrMerging` while a merge is pending, because the same key can succeed if the merge is cancelled.
- A retry can come from any session of the recorded login, because the registration doesn't name the session.
- Their work has a deadline of 90 seconds, like a request of the API.
  The transaction that subtracts a send that registered nothing has a separate deadline, 10 seconds from its own start, and runs even if the first deadline has passed or the caller has gone.
  A request makes at most one such transaction, so it can take about 100 seconds.
  A shorter deadline of the caller can cut a registration off, which leaves it pending.

Registering keeps these rules ([ADR 0102](adr/0102-registration-manifest-cap.md#refusal-and-unknown-outcome)):

- One statement inserts the pending registration and its idempotency key, or nothing if the account already used the key in that repository.
  The digest is that of the same request without registration.
  A retry returns the recorded IDs, commits and marker, even if a branch has moved or the request came from another login of the account.
- For a refresh, the refs come from the version the caller named, which has to be the current one of an open pull request.
  That check holds no lock, because a pending refresh blocks neither a close, a merge nor another refresh, so publication has to check again.
- Opening or refreshing without registration under a key whose registration isn't published fails, changes nothing and returns none of its IDs.
  Under a key that already has a result, no registration starts.
- The code counts a send in a transaction of its own that commits before the send, and only while the registration is pending.
  If that commit fails or its reply is lost, the send must not be made, and it can stay counted.
- Only the recorded login can send, because storage registers the subject too.
  The statement that counts a send compares the account and subject with those in the registration's row.
- One statement subtracts a send that provably registered nothing, and ends the attempt as `refused` if storage's answer is final, no other send is counted and the registration is still pending.
  An unknown outcome and a success are never subtracted, so a refusal can't end an attempt whose version another send registered or can still register.
- The count and the refusal change the same row, so they have an order.
  Either the refusal sees the new send and leaves the registration pending, or the attempt has ended and the send isn't made.
- A result is recorded once and never tried again, not even after a lost reply, because it could then subtract another send.
  At worst a send stays counted, and the registration pending.

`Dispatcher` in `internal/forge/pulls` sends a pending registration to storage and publishes it, for one request with that person's token or browser session:

- It never starts a registration, and never opens or refreshes without one.
- It counts its own send first, and the same statement returns whether another send was unresolved by then.
  If none was, nothing can have registered the version, and it sends at once.
  Otherwise it first asks storage for the registration by its exact IDs, outside any transaction.
- If the lookup finds the registration or fails, it subtracts its own send, which it never made.
  If the pod dies before that, the send stays counted, and a refusal can't end the attempt.
- For a refresh whose pull request is closed, merged or has another current version, the statement counts nothing, and the request is a conflict.
  If an earlier send is unresolved, `Dispatcher` still looks it up, and the state becomes `superseded` only if storage has the registration.
  Otherwise the registration stays pending, and every retry gets the same conflict, also when the lookup fails.
- While a merge of the pull request is pending, the statement counts nothing either, and the request is a conflict without a request to storage.
  The registration stays pending with its unresolved sends, and a retry goes on from there if the merge is cancelled.
  A merge that is reserved after the count changes nothing in the table below, and only stops the publication.
- It checks the pull request and the state again after a lookup that found nothing, also for a login that can't send.
  That login is told to leave the attempt to the recorded one only if the attempt can still be published.
  No check locks the pull request, so a close can still commit right before the send, and publication then finds it.
- A lookup that finds every recorded value leads to publication without a send, for any login of the account.
  Only a complete `not_registered` leads to another send, with the recorded IDs and values.
  Any other answer to the lookup sends nothing and leaves the registration pending.
- It sends at most once per request.

| Result of a send | Send | Attempt |
|---|---|---|
| Every recorded value | Stays counted | Is published |
| `registration_refused`, `manifest_too_large` | Subtracted | Ends if no other send is counted |
| `registration_conflict`, `registration_mismatch`, and `not_registered` for a later version | Subtracted | Stays pending |
| The client refused the request and sent nothing | Subtracted | Stays pending |
| Anything else, or no answer | Stays counted | Stays pending |

- A refusal is recorded even if the caller has gone, within 10 seconds, because an unrecorded one would keep the attempt from ending.
- The statement that subtracts a refused send also returns the state it left.
  A request reports storage's refusal as the end of the attempt only if its own send ended it.
  If another pod has published the registration by then, the request returns that result.
- It checks write access and the repository ID again after storage's answer and before publication.
  If that check fails, the registration stays pending, and a later request finds it in storage.
- Its caller has to set a deadline, because storage can take minutes to register.

One transaction publishes a registration, once storage has answered with it ([ADR 0090](adr/0090-browser-review-actions.md#registration-and-retries)):

- The account and the idempotency key of the request choose the registration, and never the IDs in storage's answer.
  Any login of the account can publish, and the recorded login stays the opener or author.
- Every value of the answer must equal the recorded one, except the readable text of the refs, because the raw names are compared.
  For a later version, the opener and the first version come from the published pull request, so one that was opened without registration never matches.
  If several published registrations claim to have opened it, the records contradict each other.
  Nothing is then sent or published, and the [check before a merge](#forge-pull-requests) of a later version fails too, before it asks storage.
  A pending refresh is then 503 without a request to storage, or 409 if a close, a merge or another refresh came first, because it can never be published.
  A difference changes nothing, and the registration stays pending.
- The transaction inserts the pull request, or makes the version the current one, and then inserts the version and sets the state to `published`, which gives the key its result.
  No other transaction sees any of it before the commit.
- The statement that inserts or changes the pull request also stores the `org` and `repo` of the request, which the write check has resolved to the repository ID right before.
  A retry of a published request, a refusal, a superseded refresh and a pull request or version without registration leave the stored name as it is.
- The pull request and the version take `created_at` from the registration, because their IDs are from its start too.
  A publication that was delayed therefore doesn't contradict the order of the list, which is by ID.
- For a refresh, the statement that changes the current version requires an open pull request at the expected version.
  If a close, a merge or another refresh committed first, the transaction only sets the state to `superseded`, and every retry gets the same conflict.
  While a merge is pending, the transaction rolls back and the registration stays pending, because the pull request opens again if the merge is cancelled.
- It locks the registration, then the pull request, and neither locks nor changes the key.
  Refreshing without registration, closing and editing a description never lock a registration, so they can't deadlock with it.
- A retry returns the published version as open, with the description that is stored now.

Comments belong to one version.

- A comment names its repository, pull request and version, and an unknown combination is refused.
  The version need not be the current one, and the pull request can be closed.
- One statement inserts the key and the comment.
  The digest covers the operation, the pull request ID, the version ID and the body, so a key used to open a pull request is a conflict for a comment, and the other way round.
  A used key is a conflict even if the version doesn't exist.
- A retry returns the comment as it was first recorded.
- A reply names its parent, which must be a comment on the same version and can be a reply itself.
  An unknown parent is refused like an unknown version.
  The digest of a reply has its own operation name and covers the parent's ID too.
  The digest of a comment on the whole version is the same as before schema version 6, so its retries still match.
  The API takes and returns the parent as `parent_id`, and the [pull request pages](#web-ui) show it.
- A line comment keeps its position in that version's diff after a push or refresh.
  Its digest uses `line-comment` and includes the raw path, side and decimal line number between the version ID and the body.
  The [API](spec/14-forge-api.md#66-comments) accepts a position only on a new thread, and the pages show it.
  The raw path must match one listed change on the chosen side.
  The forge reads the patch of that change with both paths for a rename, since a path alone can show the entire file as added or deleted.
  It checks the file line number against the hunks on that side, including context.
- Comments of a version are read in pages, oldest first, and the cursor is the last comment ID.
  A comment gets its ID before its commit, so a reader who is paging can miss one that commits meanwhile.
  A reply can come before its parent, because the clocks of two pods can differ.
- The database code bounds neither the length of a comment nor their number.
  The route limits the request to 16 KiB, and nothing limits the number.

## Forge reviewer listings

`internal/forge/reviewers` lists a person as a reviewer in a repository, renews the listing, withdraws it, searches the listings and [assigns, lists and removes reviewers](#forge-reviewer-assignments) ([ADR 0084](adr/0084-reviewer-search-and-assignment.md)).
`reviewers.NewHandler` serves search, the consent value, listing, withdrawing, and assigning, reading and removing the reviewers of a pull request as JSON ([Spec 14](spec/14-forge-api.md#611-listing-oneself-as-a-reviewer)).
`margit-forge` serves it next to the [pull request API](#forge-pull-requests), on the same condition and with the same reviewer secret and CSRF key.
It picks the handler by the path, with the same matching of escaped characters as the handlers' own routes, and each handler answers a path that it doesn't know with 404.
The two handlers bound their requests separately, at 16 each.
The [documented database role](deployment.md#pull-request-api) can insert, renew and delete a listing, but can't change whom it names.

The handler first refuses a request without a bearer token, a POST or DELETE with a malformed body or idempotency key, or a search or a list of assigned reviewers with an invalid query.
For every other request, retries included, it makes these calls to storage with the caller's own token:

1. The caller route names the person, who needs an account.
1. The repository route checks read access and gives the repository ID.
1. The active accounts route, with an empty list and the reviewer secret, checks write access and must return the same repository ID.

Only then does it compare the consent value of a listing or a withdrawal, or the intent value of an [assignment or a removal](#forge-reviewer-assignments), and after that it uses the database.
Getting the consent value uses no database.

- Listing, renewing and withdrawing need a consent value, so that a request from before a restore can be refused ([ADR 0097](adr/0097-reviewer-consent-after-restore.md)).
  The value is HMAC-SHA-384 under the forge's CSRF key, in unpadded base64url, over `margit-reviewer-consent-v1`, the account ID and the repository ID, separated by NUL.
  The forge doesn't store it, and it changes only when the operator replaces the CSRF key.
- The value is checked in constant time before the database is used.
  A missing or malformed value is an invalid request.
  One made with another key, or for another account or repository, is stale, even if the idempotency key is recorded.
- One statement inserts the idempotency key and changes the listing, or does neither if the account already used the key in that repository.
  A concurrent request with the same key waits for the first one to end.
- Listing needs a profile.
  Without one, the request is refused and the key stays free.
- A listing expires 720 hours after the transaction starts, by the database's clock.
  Renewing it replaces the expiry and the acting subject.
- Withdrawing deletes the row, also an expired one, and succeeds if there is none.
- The digest covers the operation and the consent value, and leaves out the repository and the account, because they are part of the key.
  The same key with a new consent value, for the other operation or for a pull request is a conflict and changes nothing.
- The key records the acting subject of each request to list, renew or withdraw.
  It is the only record of who withdrew a listing, because the row in `reviewer_listings` is gone.
- A retry with the same consent value returns the first result and doesn't touch the listing or the recorded subject, even through another login of the account.
  A late retry therefore can't undo a withdrawal, remove a newer listing or bring back one that an operator deleted after a restore.

Search returns the handles of listed people whose handle starts with a given text, in byte order.

- It asks storage for the caller, who must be a person with an account, and for the repository ID.
  It then calls the active accounts route with an empty list, which checks write access before the first database read.
- Each step reads up to 100 unexpired listings of that repository ID and sends their account IDs to the active accounts route.
  It repeats until the page is full and one more active person is found, or no listings are left.
  If a step finds no listing, it sends the caller's account ID, so storage always checks write access after the last read.
  Storage must then read account states for every search, so an outage of them fails a search for a suspended person and one for an unknown handle alike.
- Every answer must name the same repository ID, or the search fails.
- No database transaction is open while storage answers.
- The prefix is matched literally, so `_` is no wildcard.
- The cursor is the last handle returned.
  A page that leaves out suspended people is filled from later listings, so neither the page nor the cursor shows that they exist.
- The database's clock decides whether a listing has expired.
- If storage or the database fails at any step, the search returns an error and no handles.
- The `Link` header of a page repeats the prefix and the limit and carries the cursor.
- The log of a failed search names the route and the step, and never the prefix, the cursor or a handle.

The [CLI](#cli) uses `Forge` in `pkg/client` to read pull requests ([ADR 0126](adr/0126-cli-pull-request-reads.md)) and manage the caller's reviewer listing ([ADR 0124](adr/0124-cli-forge-destination.md)).

- `NewForge` takes the forge's origin, which must be `https`, also on a loopback address, and a token that it sends unchanged.
  `Forge` has no storage routes and `Client` has none of the forge's, so neither can call the other host's routes.
- It follows no redirect and sends no cookie.
- `ListPullRequests` checks each page and its next link before returning any items.
  A link must keep the same path and limit and give a new cursor.
  The pull request IDs must descend strictly across pages, all for the same repository ID.
  The client reads at most 100 pages of 2 MiB each.
- `GetPullRequest` requires the requested ID in the answer and reads at most 256 KiB.
  Both methods check the response against [Spec 14](spec/14-forge-api.md#62-reading), including IDs, commits and timestamps.
- `ReviewerConsent` gets the consent value.
  `AddReviewerSelf` and `RemoveReviewerSelf` take that value and an idempotency key from the caller, and never get or make one themselves.
- Each change to a reviewer listing is sent once, with the body `{}`.
  Go's HTTP transport sends a request with an `Idempotency-Key` again by itself if it has no body, and the caller would then see only the last answer.
- A request changed nothing only if the answer has the status and the exact message of a refusal that the forge sends for that method.
  Any other failure after sending is `ErrOutcomeUnknown`, also a 409 or a 422 with another message, because a proxy can answer after it passed the request on.
  A stale consent value is `ErrConsentStale`, which says nothing about an earlier request with the same key.
- No error has text from the transport, or a message that holds the token or a control character.
- The caller asks the person, stores the value and the key, and decides whether to send them again.

`Forge.AddComment` posts a [comment or reply](spec/14-forge-api.md#66-comments) once with the caller's intent and idempotency key.
`CheckComment` validates the inputs and returns the exact JSON body, at most 16 KiB.
The client limits responses to 256 KiB and accepts only a 201 with a valid comment matching the text and optional parent.
It recognizes only the [two 409 messages](spec/14-forge-api.md#511-recognizing-a-refusal) for stale intent and key reuse as refusals of this attempt.
Other failures after sending give `ErrOutcomeUnknown`.

`Forge.AssignReviewer` accepts a 201 for a new [assignment](spec/14-forge-api.md#614-assigning-and-removing-reviewers) or a 200 for an existing one, both with the requested handle.
`Forge.RemoveReviewer` sends DELETE with `{}` to prevent transport retries and accepts only an empty 204.

`Forge.OpenPullRequest` requires a 201 with the requested title and branch refs, and at revision 1 the submitted description.
`Forge.RefreshPullRequest` requires a 201 with a new version ID even if the commits are unchanged.
Both check for state `open` because a replay returns the original version and state.
`Forge.ClosePullRequest` checks that the response shows the requested version [closed](spec/14-forge-api.md#67-closing).
`Forge.EditDescription` checks for a higher [description revision](spec/14-forge-api.md#618-editing-the-description).
The next revision must hold the submitted text, but a replay can return a later edit.
`Forge.MergePullRequest` accepts only a 200 showing the requested version [merged](spec/14-forge-api.md#623-merging), with registration and a fast-forward from the recorded target.
The [CLI](#cli) saves each request before sending.

## Forge reviewer assignments

`internal/forge/reviewers` also assigns a listed person to a pull request as a reviewer, removes an assignment and lists who is assigned ([ADR 0084](adr/0084-reviewer-search-and-assignment.md#assignment)).
`reviewers.NewHandler` has a route for each (Spec 14, [reading](spec/14-forge-api.md#613-reading-assigned-reviewers) and [assigning and removing](spec/14-forge-api.md#614-assigning-and-removing-reviewers)), and the documented database role can insert and delete an assignment, but can't change one or read the assigner in `reviewer_assignments`.
It can't read the subject in `assignment_subject` either, but it can read the assigner's account ID in `idempotency_keys`, which a retry needs.
For an assignment and a removal, the handler checks the intent value with `pulls.RequireIntent`, the check that the pull request routes use.
The code that assigns must do these steps on every request, retries included:

1. Authenticate the assigner and check write access.
1. Check the [intent value](adr/0099-forge-writes-after-restore.md#api) of an API request, or the [form token](adr/0095-browser-reviewer-assignment.md#restore) of a browser form, and refuse a stale one even if the key is recorded.
   Otherwise a delayed request from before a restore could assign a reviewer who was removed.
1. Call `StartAssignment`, which returns the recorded result of a retry, or the account ID of the person with the handle.
1. For a new request, ask storage whether that account is active, which also checks write access and the repository ID again.
   If the person can't be assigned, ask about the assigner's account instead, because storage can fail to read account states and still check write access, and that failure must not show who is listed.
   For an inactive account or a person who can't be assigned, call `StartAssignment` again, because another attempt with the key can have committed, and without a recorded result refuse it in the same way as an unknown handle.
1. Call `Assign` with the account ID of an active one.
1. Check write access and the repository ID again before answering, also with a refusal, because only writers may learn who is assigned.
   A change that was made stays, and a retry reports it once the caller has access again.
   The same goes for another repository ID, which refuses a change only in the checks before the commit.

No database transaction is open while storage answers, so `Assign` checks everything again in one transaction:

- It locks the pull request, inserts the idempotency key and locks the listing, in this order.
  A close, a renewal or a withdrawal waits for the assignment, or the assignment waits and then sees the change.
  Other operations take their locks in the same order, so they can't deadlock with it.
- If there is no listing to lock, the assignment is refused, even if the person lists themselves again before the next check.
  That newer listing isn't locked, so it could be withdrawn before the assignment commits.
- The pull request must be open, and the handle and the account ID must belong to one person with an unexpired listing in the same repository.
  The database's clock decides that after the locks are held.
- The refusal says whether the pull request is closed or merged or has a pending merge.
  The reservation of a merge and its end change the locked row, so the state can't change between the refusal and its reason.
- The opener is refused by account ID, so another login of the same account doesn't help.
- An unknown handle, a prefix, a missing or expired listing and the opener all get the same error.
  If the opener had an error of their own, a caller could tell a suspended opener's listing from no listing.
- A refusal rolls back and doesn't record the key.
  A key that an earlier request used stays used, so a conflict doesn't free it.

An assignment and its key record who made it:

- The assignment holds the assigner's account ID and acting subject, and the key holds the acting subject of its own request.
- If the person is already assigned, the key records `keep` and the assignment keeps its first assigner.
  This needs an unexpired listing and an open pull request too.
- Code that adds or removes an assignment must lock the pull request first, because the choice between `assign` and `keep` depends on it.
- The digest covers the operation, the pull request ID and the handle.
  The same key for another pull request, another handle or another operation is a conflict and changes nothing.
- A malformed pull request ID or handle is refused before the key is looked up, so it gets the error of an unknown one even if the key was used.
  A handle is malformed if it isn't 1 to 64 characters from `a-z`, `0-9`, `_` and `-`, so `Bob` is malformed.
- A retry returns the first result and changes nothing, also after a close, a merge, a withdrawal, a removal or a changed handle, or through another login of the assigner's account.

The code that removes an assignment must do these steps on every request, retries included:

1. Authenticate the person and check write access.
1. Check the intent value or the form token, as for an assignment.
   Otherwise a delayed request from before a restore could remove an assignment that was made after it.
1. Call `Remove`.
1. Check write access and the repository ID again before answering, as for an assignment.

Any writer can remove any assignment, whoever made it.

- `Remove` doesn't look at the listing, and the caller doesn't ask storage whether the reviewer is active.
  An assignment can therefore be removed after the reviewer withdrew or was suspended.
- It locks the pull request like `Assign`.
  One statement then inserts the key and deletes the assignment, or does neither.
- The pull request must be open, as for an assignment, so a closed or merged one keeps its reviewers.
  The refusals are those of an assignment.
- If nobody with the handle is assigned, the request is refused with the same error whether or not somebody has the handle.
  It isn't a success that changed nothing, because the key would then record a removal that never happened.
- A refusal doesn't record the key, and a key that an earlier request used stays used.
- The key records `remove`, the reviewer and the acting subject.
  It is the only record of who removed the assignment.
- The digest covers the operation, the pull request ID and the handle.
  The rules for conflicts and malformed requests are those of an assignment.
  A retry succeeds and changes nothing, also after a close, a merge or a changed handle, and it leaves an assignment that was made after the removal.

`Assigned` returns the handles of a pull request's reviewers to a writer, in byte order ([ADR 0095](adr/0095-browser-reviewer-assignment.md#reading-assignments), [Spec 14](spec/14-forge-api.md#613-reading-assigned-reviewers)).

- It makes the three storage calls of a search before it reads the database.
  After the read it calls the active accounts route again, which checks write access and the repository ID, also if there is no such pull request.
- One query finds the pull request, open or closed, by repository ID and pull request ID, and reads one page.
  The cursor is the last handle returned.
- It sends storage no account IDs and doesn't look at the listing, so a reviewer who withdrew or was suspended stays in the list like anyone else.
- The log of a failure names the route and the step, and never the cursor or a handle.

## Forge projection cursor

`internal/forge/projector` checks the cursor of a [projector that isn't built yet](planned-design.md#forge) against storage's log ([ADR 0115](adr/0115-wal-entry-id.md)).
Nothing calls it, stores a cursor or applies an entry.

A cursor is the repository ID, sequence number and entry ID of the last entry that was applied.
`CheckCursor` reads the entry at that sequence number, and the newest entry only after a 404.

| Answer | Result |
|---|---|
| Same repository ID and entry ID | `Continue` |
| Same repository ID, different `v1` entry ID | `Mismatch` |
| 404, then a newest entry with the same repository ID and a lower sequence number | `Rewind` |
| Anything else | `Undecided`, with an error |

- `Undecided` is the zero value, so a caller that drops the error can't take it for `Continue`.
- A cursor that is incomplete or has an unknown ID version gives an error without a request, because comparing it could look like a mismatch.
- `GetWALPosition` and `GetWALHead` in `pkg/client` read the entries with the token of a signed-in caller who may read the repository.
  They accept only a 200 with all three values in their known form, the requested sequence number, and exactly one entry in a list.
- The client accepts an entry or list answer of at most 40 MiB, and reads one more byte to detect a longer one.
  A push can have 8 MiB of ref update lines, and JSON makes them up to 3.9 times as long.
  The decoder skips the ref updates, so they don't stay in memory.
- The check sets no time limit and doesn't retry.
  A restore can happen right after it, so `Continue` says nothing about the entries that are read next.

## Web UI

`margit-forge` is a separate, optional process that renders repository pages on the server ([ADR 0074](adr/0074-web-ui-architecture.md)).
It runs on its own origin and calls the Storage API through `pkg/client`.
It keeps no state of its own besides the optional [profiles](#forge-profiles) and [pull requests](#forge-pull-requests) in PostgreSQL, and links no code that reads the bucket or holds storage's keys.

- A visitor without a session sees public repositories, through anonymous calls to storage.
  A signed-in visitor also sees the private repositories that storage lets them read.
- Sign-in is off unless it is configured ([ADR 0075](adr/0075-browser-sessions.md)).
  The forge is an OIDC client of its own and uses state, a nonce and PKCE, which it keeps in an encrypted cookie for 10 minutes.
  All forge pods share the keys, so any of them can finish a login or serve a session.
- The session cookie holds the session ID and a random secret.
  Storage gets only the secret's SHA-256 digest, and no other request header of the browser reaches storage.
- Each repository page exchanges the session once and uses the read token for that page only.
  Storage authorizes each call.
- A malformed, expired or refused session gives an error page and never falls back to anonymous access.
  When storage can't answer, the page is a 503 and the cookie stays.
- Logout is a POST that needs a form token and a same-origin request.
  The forge clears the cookie only after storage confirms the logout, and leaves the identity provider's own session alone.
- A private repository the visitor can't read and a missing one give the same page.
- The front page lists the repositories of all organizations that the visitor may read ([ADR 0118](adr/0118-repository-list.md)).
  It waits up to 10 seconds for storage's list.
  At most 4 front pages hold one of the 16 turns for pages.
  Without a turn, without an answer or with an incomplete list, it asks for the name of an organization, and is still a 200.
  That includes a session that storage can't check, so the 503 above is only for the other pages.
- With `-browser-pull-requests`, the front page of a signed-in person also shows the pull requests that wait for them ([ADR 0120](adr/0120-pull-requests-waiting.md)).
  `reviewers.Waiting` asks storage who the visitor is and reads the oldest 101 from the database, within 2 of the 10 seconds.
  It covers all repositories and checks no access.
  The page then reads storage's list of repositories, and shows only pull requests whose repository ID is in it.
  So a repository that turned private during the query, or that another one replaced, shows nothing.
  If the first part fails, the page has a message in place of the section and still lists the repositories, unless storage refused the session.
- One small script filters the lists of repositories and the names in the menu of branches and tags, finds files, copies the clone URL, commands, commit IDs, files and links to them, marks lines, opens the [approval page](adr/0091-browser-approval.md) in a small window, and switches the theme without a new page.
  It builds no HTML of its own, and takes the files from the page that the search form opens without it ([ADR 0117](adr/0117-page-updates.md)).
  Only copying, the filter of the menu, marking lines and the small window need it.
  A content security policy on every response blocks inline scripts, inline styles and other origins.
- `POST /-/theme` keeps the choice of light or dark in the cookie `__Host-margit-forge-theme`, and the page follows the browser without one.
  It refuses requests that the browser marks as coming from another site, and leads back only to a path on the forge.
  The server puts the theme on the page and rewrites the `media` conditions of its images, which would otherwise follow the browser's own setting.
- Repository text is escaped by `html/template`, except the text that is formatted, and links are built from the raw bytes of names.
- Markdown and code are formatted on the server ([ADR 0103](adr/0103-rendered-repository-text.md)).
  `internal/markup` starts the forge's own binary with the subcommand `render`, because neither goldmark nor chroma can be stopped inside a process.
  The child gets no environment, no secret and no network address, and returns one result for each text.
- The parent allows 2 children at a time, 300 ms for a text, 1 second and 8 MiB of HTML for a page, and kills the child after that.
  A child exits at 128 MiB of memory, and on Linux the kernel ends it after 2 seconds of CPU time or at 256 MiB.
  Text without a result is shown escaped, with a notice.
- The HTML of Markdown is parsed as a browser would and written again with only the allowed tags and attributes, until reading it changes nothing.
  So no text can close an element of margit's page.
- Formatted text sits in an element with the class `md`.
  Its IDs start with `md-`, and no rule for margit's own elements in the style sheet matches in it, which `TestStyleKeepsOutOfFormattedText` checks.
- A Markdown file shows images from its own repository ([ADR 0111](adr/0111-repository-images.md)).
  The filter writes `img`, `picture` and `source` only with paths of the route `/{org}/{repo}/image/{path...}`, at most 50 in a text.
  The route serves PNG, JPEG, GIF, WebP and SVG files of at most 5 MiB with the visitor's own access.
  Its answers have a policy of their own with `sandbox`, and `Content-Disposition: attachment`, so an SVG file can't run as a page of the forge.
  A pod serves 8 images and raw files at once, apart from the pages, and a request waits up to 5 seconds for its turn.
- The route `/{org}/{repo}/raw/{path...}` serves the bytes of a file of at most 5 MiB with the visitor's own access ([ADR 0116](adr/0116-raw-files.md)).
  UTF-8 text is `text/plain`, and any other file is an attachment.
  A request from another site is redirected to the file page or refused before the forge looks at the repository, so that site can't learn what the visitor can read.
  The page of an image file shows it through the image route.
- A file page redirects to the directory page if the path is a directory, because a link in Markdown doesn't say what it leads to.
- A directory page shows at most 1,000 entries, because names and paths are the pusher's choice.
  A directory with a README also shows it ([ADR 0122](adr/0122-directory-readmes.md)), with the limits of a file page, so the largest page is about 13 MiB of HTML, or 8 MiB more if its text is formatted.
  If the README can't be read within 5 seconds, the page says so and still lists the files.
- A directory page shows the last commit that changed each entry.
  Storage finds them with `git last-modified` on each request, and `git log` where that fails, without an index ([Spec 13](spec/13-storage-api.md#831-last-commits)).
  If they can't be read within 3 seconds, or a push changed the directory in between, the page lists the files without them.
- A file page shows an image of at most 5 MiB, UTF-8 text of at most 1 MiB with line numbers, and only the size of any other file.
  The preview replaces bidirectional control characters with U+FFFD and warns the reader.
  The forge reads nothing of a file whose declared length is over the limit, and never more than the limit plus one byte.
- The line numbers are one block of text beside the file, not markup for each line, so the page of a file is at most about 8 MiB of HTML without colors.
  With long lines wrapped, each line has an element of its own, which makes that at most about 14 MiB.
  Characters other than LF that can break a line in a browser are shown as symbols, so the numbers match git's.
- A history page shows 30 commits of a ref, or of those that change one literal path.
  The link to older commits carries only storage's opaque cursor, which holds the commit the history starts at, so a push doesn't move commits between pages.
  `pkg/client` refuses a next link from storage that isn't the next page of the same history.
- Directory, file and history pages name the ref as a branch, a tag or a commit.
  They link to a page of branches and a page of tags, with their number from the menu's lists, up to "100+".
  Each ref there opens the same path and kind of page, and its root directory, because the path may not exist on that ref.
- Directory and file pages and the first page of a history have a menu that opens the same page at another ref.
  It holds the first 100 branches, the first 100 tags, the default branch and the current ref, within 256 KiB of names and links.
  Its search opens the page of branches or tags with the names that start with a text, which finds the others.
  If the refs can't be read within 3 seconds, the page has no menu and no numbers.
- Directory and file pages have a search for files by a part of their path, in any case.
  It opens the page `/{org}/{repo}/find`, which reads the paths of all files at the ref from storage for each search and shows at most 100 matches within 256 KiB of paths and links.
  The script asks for that page once the visitor has stopped typing for 200 ms, or at once for Enter.
- Directory and file pages show the last commit that changed them, which is one more call for a history of one commit.
  If it can't be read within 3 seconds, the page leaves it out.
- A ref page shows at most 100 refs, marks the default branch and the selected ref, and follows storage's cursor with the same check as a history.
  Its links use the raw bytes of ref names, and it shows a name as a quoted string too when replaced or invisible characters could hide a difference.
  On the page of branches, each has the subject and age of its last commit, unless the commit is past storage's bound, or storage answers with an error or not within 5 seconds.
- An annotated tag opens the commit it tags, which storage resolves.
- History, commit, compare and pull request pages and the page of tags have a label on each signed commit or tag ([ADR 0104](adr/0104-ssh-commit-signatures.md#web-ui)).
    - "Verified" comes with the signer's handle, because anyone can write any author name in a commit.
      Without a handle, a valid signature by a registered key is only "Signed".
      Every other signature that storage could check is "Unverified".
    - The label opens a popover with the result, the key and its type, without a script.
    - The forge looks up the handles of a page in one query of at most a second.
      Without an answer the page has the labels without handles.
    - If storage doesn't answer with the signatures of the tags within 5 seconds, or answers with an error, the page lists the tags as plain refs.
- Bidirectional control characters in ref names are replaced on every page that shows them.
- History, commit and compare pages replace bidirectional control characters as a file page does.
  They cut long names and subjects, list at most 100 parents and show at most 1 MiB of a message.
  The forge accepts up to 16 MiB of JSON per commit response and reads one extra byte to detect overflow.
  JSON escaping can push a valid storage page over that limit, in which case the visitor must use Git to continue.
- A commit page shows git's patch from the commit's first parent to the commit, and says so when the commit is a merge.
  A commit without a parent has no diff, and the page links to its files.
  If storage can't return the patch, the page shows the commit with a notice.
  The former address of the diff, `/commit/<id>/diff`, redirects to the commit page.
- The compare page takes two names from its query and looks each up as a branch, then as a tag, because storage takes only full names and commit IDs.
  It reads the comparison first, and then the patch between the two commits that the comparison names, so a push in between can't mix two states.
- The forge splits the patch into files and lines, and shows them unified or side by side with line numbers.
  The old and the new side of each hunk are colored as separate texts, so a hunk that starts inside a comment can have wrong colors.
  The view and line wrapping are query parameters, so the page needs no script and the forge stores no preference.
  When the patch has several files, lock files, generated files and files with more than 500 changed lines start closed.
- A patch with more than 20,000 lines or 1,000 files, or one that the forge can't parse, is shown as one text.
- The forge shows the whole patch returned by storage or none of it.
  Storage can report a large text file as binary and omit its changed lines.
  The page has only a notice when the patch is over 1 MiB, holds a NUL byte or isn't valid UTF-8.
  The forge reads at most the limit plus one byte of it.
- A diff replaces the same characters as a file page, but shows the CR of CRLF too, so a change of line endings is visible.
- In a patch shown as one text, adjacent lines of one kind share one element, and one with more than 10,000 such groups is shown without colors.
  This keeps a patch of very short lines from growing many times larger as HTML.
- With the [pull request API](#forge-pull-requests) on, a signed-in visitor can list a repository's pull requests and open one.
  A page shows the title, the state, the description, both branches, the recorded commits, whether the version is outdated, and the comments on the current version.
  While the pull request is open, it also says which branch has moved, and whether the source needs a rebase or is already in the target ([Spec 14](spec/14-forge-api.md#621-the-refresh-form)).
  The pages show nobody's name, and change nothing unless the pull request forms are on.
- With `-storage-public-url` set, the page of an open pull request links its current version to storage's approval page, if that version is registered and not outdated ([ADR 0091](adr/0091-browser-approval.md), [Spec 14](spec/14-forge-api.md#622-the-approval-link)).
  The flag sets only the target of the link.
  `parseOrigin` in `cmd/margit-forge/origin.go` reads it and `-public-url` as a browser does, and the forge refuses to start if they have the same host.
  Storage applies the same rules to `-review-forge-url` with its own code in `internal/origin`, which the forge [cannot import](principles.md#loose-coupling).
  The forge's own requests still go to `-storage-url`, and it gains no right to approve.
- With `-browser-pull-requests` on, the page of a pull request has a comment form, and each comment has a form to reply to it ([ADR 0090](adr/0090-browser-review-actions.md), [Spec 14](spec/14-forge-api.md#69-the-comment-form)).
  An open pull request also has a [close form](spec/14-forge-api.md#610-the-close-form).
  Its opener gets a [form for the description](spec/14-forge-api.md#619-the-description-form), which is the only place where a page holds raw bidirectional control characters.
  A sign-in then asks storage for a session that can prove write access.
  The session's tokens still only read, so the forge asks storage's write access route with the session itself.
- Each form needs the origin check of a logout, the form token, and every access check of the API.
  It also has a retry handle, whose checksum binds it to the account, the repository, the action, the version and, for a reply, the parent.
  All of this is checked before the forge looks up the idempotency key.
- A page after a failed form has an empty form with the same handle, and nothing else from the request.
  It has no form after a conflict that is final, because the handle can't succeed anymore, and never one for a description, because an empty one would erase the text.
  After a reply, the form asks for the parent's ID again.
  The page names the version from the handle and the API path that lists its comments, because the parent leaves the pull request page after a refresh.
  A page for a request from another site has no form.
- The list of pull requests has a [form to open one](spec/14-forge-api.md#620-the-form-to-open-a-pull-request), and the page of an open one has a [form to refresh it](spec/14-forge-api.md#621-the-refresh-form) when its branches allow that, if `Auth.OpenPull` and `Auth.RefreshPull` are set.
  `margit-forge` sets them only with both `-browser-pull-requests` and `-forge-credential-file`, and otherwise neither the forms nor their routes exist.
  They never fall back to a pull request without registration.
  `margit-forge` also translates the refusals that the pages have to explain into errors of the web UI, because the two packages don't import each other.
- These two forms have a deadline of 95 seconds in place of a page's 40, because storage can take a minute to register.
  `pulls.PostOpen` limits its own work to 90 seconds within that, which leaves 5 for the session's exchange.
  With 10 seconds to read the request and 10 to record a refusal, a form takes at most about 115 seconds, and the answer still fits the server's write timeout of 2 minutes.
  A form holds one of the 16 page slots all that time, so at most 4 of them run at once and any other gets 503 with its handle.
- A page after a 409 keeps the handle if another login of the account sent the form first, or if the key of a form to open was used with other values.
  The registration can still be pending then, and a form with a new key could open a second pull request.
- A page after a 409 for a close, a refresh or a change of the reviewers also keeps the handle while a merge is pending, because the same key can succeed if the merge is cancelled.
  `internal/forge/pulls` reports this as `ErrMerging`, and `margit-forge` turns it into `webui.ErrMerging`, because the import rules keep the two packages apart.
  `internal/forge/reviewers` reports the same error, and `ErrMerged` for a merged pull request, which `margit-forge` turns into `webui.ErrMerged`.
- `postMerge` in `internal/transport/webui/merge.go` handles the [merge form](spec/14-forge-api.md#6241-the-merge-form), and has a route only if `Auth.MergePull` is set ([ADR 0113](adr/0113-browser-merge-handoff.md)).
  With `-browser-merge`, `margit-forge` connects `Auth.MergePull` to `pulls.PostMerge`.
  It requires `-browser-pull-requests`, `-storage-public-url` and `-recover-merges`, because recovery ends reservations that nobody confirms.
  Unlike the other forms, this one is refused without `Sec-Fetch-Site`, also with the forge's own `Origin`.
  It reserves the merge and redirects to the pull request, never to storage.
- `continueMerge` there handles the GET of the [link to storage](spec/14-forge-api.md#6242-continuing-to-storage), and has a route only if `Auth.MergePull`, `Auth.MergeTicket` and `Auth.StorageOrigin` are set.
  The same flag connects `Auth.MergeTicket` to `pulls.MergeTicket`.
  It needs one `Sec-Fetch-Site` header with `same-origin` or `none`, and refuses a query.
  The ticket goes only into the `Location` header of an answer without a body, so it doesn't use `http.Redirect`, which writes the target into the body.
- `offerForms` adds the merge form to the page of an open pull request whose current version is registered, a fast-forward and not outdated.
  While a merge is pending, `offerMerge` in `merge.go` adds the "Confirm merge" link if `Auth.MergeLink` finds a merge that the visitor can confirm.
  Both need `Auth.MergePull`, `Auth.MergeTicket`, `Auth.MergeLink` and `Auth.StorageOrigin`, because a form without the rest would only block the pull request until recovery cancels the merge.
  With `-browser-merge`, `Auth.MergeLink` calls `pulls.MergeLink`, which asks storage for the caller, the repository and write access again, so the page of a pending merge costs a few more requests.
  An outage there, or in the check of write access before it, costs only the link and the forms, and the page has a note in their place.
  `offerMerge` gives the lookup at most 10 seconds and ends it at least 10 seconds before the page's time does.
  If no time is left for it, there is no lookup, and the page has the same note as after an outage.
  In every case, `offerMerge` then asks storage again whether the visitor can read the repository.
  If that check fails, there is no page.
  The page of a version has neither the form nor the link.
- `-browser-pull-requests` also turns on a page per repository on which a writer lists themselves as a reviewer, renews or withdraws ([ADR 0095](adr/0095-browser-reviewer-assignment.md), [Spec 14](spec/14-forge-api.md#615-the-forms-of-the-listing-page)).
  Its forms call `reviewers.PostListing` and `reviewers.PostWithdrawal` in the same process, which make the checks of the API routes with the session's write access route.
  The form token takes the place of the consent value, because both depend on the CSRF key.
  The digest of a form has an empty consent value, so a withdrawal can be retried after a new CSRF key and still gets the first result.
- The form token of a form to list oneself is checked before storage is asked anything.
  If it is stale, the answer has neither the handle nor any form, not even the one to sign out, so an old decision never gets a new token.
- A retry of a listing form that already worked changes nothing, even after the opposite decision.
  The page that offers the retry says so, and links to the listing page for a new decision.
- `-browser-pull-requests` also turns on a page per pull request on which a writer sees the assigned reviewers and searches the listed people ([ADR 0095](adr/0095-browser-reviewer-assignment.md), [Spec 14](spec/14-forge-api.md#616-the-reviewers-page)).
  `reviewers.ReadSessionPage` runs the code of the API routes in the same process, and asks a session route in place of the active accounts route for tokens.
  A search asks the active accounts route of the sessions, and the assigned reviewers need only the write access route.
  It checks write access before the first lookup and after the last one, so a visitor who loses access meanwhile sees no handle.
  A search also looks up the pull request, so a URL with another repository's pull request is a 404.
  A repository that the visitor can't read is a 404 too, where the API passes on storage's 403.
- Each person on that page has a form to assign or remove them ([Spec 14](spec/14-forge-api.md#617-the-forms-of-the-reviewers-page)).
  The forms call `reviewers.PostAssignment` and `reviewers.PostRemoval` in the same process, which run the code of the API routes with the session routes.
  The form token takes the place of the intent value, because both depend on the CSRF key.
  The checksum of the retry handle covers the person's handle, so a retry with another handle is a 403.
  The page that offers a retry says that it changes nothing only while the database has the first result, because a restore can lose it.
  The digest is that of the API, so a form and an API request with the same key are one request.
- The page of a pull request links to the reviewers page only for a writer, and shows no handle.
- The page of a pull request lists the commits of its current version and shows the diff of all of them, or of one that the visitor selects, as a commit page does.
  `pulls.ReadReview` reads the comparison and one patch within 20 seconds, and then asks for the repository again.
  Both end at least 5 seconds before the page's time does, so that a slow diff leaves time for that check.
  If the changes can't be read, the page shows the pull request and its comments with a notice in place of the diff.
  A selected commit must be in the comparison's list, which has at most 250, and otherwise the visitor gets a 404 page that links to the pull request.
- The page of a pull request links to the list of its versions, and each version has a page with its commits, its diff and the comments on it ([Spec 14](spec/14-forge-api.md#682-the-version-pages)).
    - `pulls.ReadVersions` and `pulls.ReadVersion` make the checks of the API's lists of versions and comments, and ask for the repository again after the last query.
      `cmd/margit-forge` passes them on without the authors.
    - The page of a version never has a form or a link to approve, even if the version is the current one, because a refresh can replace it while the page is open.
      The handler of that page doesn't call the code that makes the forms.
    - The cursor of the list holds the ID of the current version, and the next page is a 409 if that has changed.
      The page of a version needs no such check, because its comments stay with it.
- If the diff can't be shown but the files are known, the page links to the list of changed files in the version, where each one can be read by itself.
  The URL of a changes page holds the version ID, so the page keeps showing that version after a refresh.
  It lists the changed files with their line counts, and says so when files or commits are missing.
- Each text file links to a page that reads the patch of that file and not the summary.
  The link holds the raw bytes of the path, and of the old path for a rename.
  A file has no link if it is binary, if either path is over 4,096 decoded bytes or if the link would be over 8 KiB.
- The changes page reads a patch by itself only when a complete summary lists a single file, which is text and has at most 500 changed lines.
  It reads none if the old or new name marks a lock file or generated file.
  The size of a patch is known only after reading it, and one over 100 KiB is shown only on the file's own page.
  With more than one file, each patch is read only when the visitor opens the file's page.
- The page of a file shows its patch as a commit page does, with the same limits.
- An anonymous visitor gets the same sign-in page for every pull request URL, before the forge asks storage or the database anything.
- The pull request pages use the session's read token and share the API's code for access checks and queries.
  `pulls.ReadPull` reads the pull request and its comments under one set of checks, and asks for the repository again after the last query.
- `cmd/margit-forge` passes the functions that read pull requests to the web UI, as it does for profiles, and leaves out account IDs and subjects.
- A page shows 30 pull requests, newest first, or 30 comments, oldest first.
  The cursor in the link to more comments is opaque to the web UI and bound to the version whose comments the page shows.
  If the pull request is refreshed between two pages or while `pulls.ReadPull` reads any page, including the first, the visitor gets a 409 page that says so and links to the current version without a cursor.
  A refresh after that, while the diff is read, isn't noticed, and the page shows the version that was current before.
  A URL with more than one cursor is refused.
- Each comment shows its ID, and a reply names its parent's ID.
  The parent's ID is a link if the parent is on the same page, and otherwise the page says that it is on another one.
- Titles are escaped as plain text, and descriptions and comments are formatted as Markdown in which HTML is text.
  All have the same characters replaced as on a file page.

### Forge metrics

With `-admin-listen`, `serve` opens a second listener that serves only `/metrics` ([ADR 0129](adr/0129-forge-metrics-listener.md), [Spec 12](spec/12-operations.md#517-forge-metrics)).
`cmd/margit-forge/metrics.go` holds the listener and creates every metric.

- Only `cmd/margit-forge` on the forge's side may import `internal/metrics` and `internal/tracing`.
  The depguard rules `forge`, `forge-shared` and `webui` enforce this, and `metrics` limits `internal/metrics` to the standard library.
- `internal/forge` therefore reports to functions in the context, which `collabdb.WithObserver` and `pulls.WithMergeObserver` put there.
  `serve` gives that context to the public listener and to merge recovery.
  Code that runs without them records nothing.
- `(*handler).mergePull` reports each merge request once its answer is ready, and `SettleMerge` reports a merge after the transaction that recorded its outcome.
  The settlement finds the merge pending under the lock of the pull request, so only one pod reports it.
- A function given to `collabdb.Read` or `collabdb.Write` wraps `collabdb.ErrInconsistent` for records that contradict each other or storage.
  The observer then gets `error`, and `rolled_back` for every other refusal by the function.
- `Registry.Collect` reads `sql.DB.Stats` once at each scrape for all pool metrics, which takes a lock in memory and no connection.
- `serve` opens the metrics listener before the public one, and closes it after the public listener and merge recovery have stopped.
  A failure in between is logged and ends only the metrics.

## CLI

`margit` is one Go binary modeled on `gh`.
It calls the Storage API and the Forge API through `pkg/client` and links no server code.

- `margit auth login` stores a token for Storage API calls and git's credential helper.
- Tokens go in `hosts.json` in the user's config directory, with mode 0600, or in a Docker credential helper that the user names ([ADR 0041](adr/0041-cli-login-and-git-credentials.md)).
- `margit org`, `margit repo`, `margit signer-key` and `margit admin` map to the Storage API.
- `margit status <org>/<repo> <commit>` lists the current CI check results for a full commit ID through the Storage API.
  It requires login, looks up the repository ID once and reads up to 100 pages before printing anything.
  If a write invalidates the cursor, it starts over, with three attempts in all.
  The table shows each check, reporter and state.
  `--json` returns the review marker and all results.
  Exit 0 means the list was read, even for failed checks or an empty list, which can also mean the commit is unknown.
  The command doesn't decide whether a merge is allowed.
- `margit approve <org>/<repo> <pull-request-id> <version-id>` sends an approval directly to storage ([ADR 0125](adr/0125-cli-approval-retry.md)).
  Use the repository ID of the pull request and the full refs in standard base64, tip OIDs and merge base from the [reviewed diff](spec/14-forge-api.md#65-diff).
  If you lack the review marker, `margit status <org>/<repo> <source-oid> --json` returns it.
  Give the latest withdrawal receipt's sequence, or zero only if there was no withdrawal.
  If the sequence is unknown, withdraw again through the [Storage API](spec/13-storage-api.md#46-approvals-and-withdrawals) or use [browser approval](adr/0091-browser-approval.md).
    - The command verifies the human account with the same token it will send.
      It shows the host, login and comparison on stderr and asks for a fresh code on every attempt, including with `--json`.
    - Before the POST it saves the destination, account, subject and exact request without the token in `margit/approvals/<operation-id>.json` under the user's configuration directory.
      The CLI requires real directories for both `margit` and `approvals` and refuses symlinks.
      Only the owner may write to `margit`, and `approvals` must have permissions 0700.
      When saving a new approval, it syncs the file and directories up to the home directory.
      A configuration directory outside the home directory must already exist, and syncing stops there.
      It prints the retry command, sends once and waits up to four minutes for response headers.
    - `margit approve --retry <operation-id>` requires the same storage origin, account and subject.
      It takes no new request values.
      A retry can be the first send that reaches storage.
      Only one attempt can hold the file lock, which covers confirmation on retry, the send, output and cleanup.
    - A matching receipt gives the sequence of the approval, even if it no longer counts.
      The command prints that sequence or, with `--json`, the full receipt.
      It removes the file after successful output or a coded refusal of the first send.
      After a lost reply the file stays available for retry.
      The earlier outcome remains unknown even if the retry stops before sending or storage refuses it.
      Deleting the file abandons recovery and cancels nothing.
    - A crash while saving can leave a private `.approval-*` file in `approvals` with the reviewer's identity and comparison but no credentials.
      It can be a hard link to `<operation-id>.json`.
      Once all `margit approve` processes have stopped, unlink only the `.approval-*` names and keep every `<operation-id>.json` file.
- `margit signer-key add` runs `ssh-keygen` to prove that the user holds the key, over the URL that it connects to.
  It reads the `.pub` file and never the private key.
- `margit admin account suspend` and `reactivate` send their request once, also when an HTTP/2 server refuses the stream.
  A token that is over 4096 bytes or holds a control character is refused before that, so the outcome is known.
  They wait up to 2 minutes for the response headers, because storage can take 30 seconds to find a slot and 30 more for the change.
  The client checks the status and body together ([Spec 13](spec/13-storage-api.md#43-account-suspension)).
  A 429 from storage means the request changed nothing.
  A 409 confirms the current state, even if another change superseded this one.
  The CLI prints that state and exits 1.
  A lost reply, redirect, malformed answer or 503 leaves the outcome unknown.
  So does every 500, because a proxy can turn a 503 into one.
  If the 503 message survives a change of status, the client still reports an unknown outcome with the status and request ID it received.
- `margit pr list`, `view` and `reviewer` call only the forge over HTTPS, using `MARGIT_FORGE_HOST` and `MARGIT_FORGE_TOKEN` ([ADR 0124](adr/0124-cli-forge-destination.md)).
  They require both, refuse `--host` and never read `MARGIT_HOST`, `MARGIT_TOKEN` or `hosts.json`.
  The CLI neither stores nor refreshes the forge token.
- `margit pr list <org>/<repo> [--limit N]` shows the newest N pull requests across all states, with ID, state and quoted title ([ADR 0126](adr/0126-cli-pull-request-reads.md)).
  It checks no branches and returns no descriptions.
  Each page can reflect changes since the previous one.
  A failed read or validation leaves stdout empty.
- `margit pr view <org>/<repo> <pull-request-id>` also shows the description and its revision, the recorded comparison and what the forge knows about the branches now.
  It shows missing or null movement and fast-forward results as unknown.
  Neither command decides whether a merge is allowed.
- `margit pr open` opens a pull request between two branches of one repository ([ADR 0128](adr/0128-cli-write-retries.md)).
  `margit pr refresh` adds a version if the named version is still current.
  `margit pr comment` posts a comment on a version or replies to another comment on it.
  `margit pr assign` and `unassign` change the reviewers of a pull request by exact handle.
  `margit pr close` ends a pull request at the named version without merging it.
  `margit pr edit` replaces its description.
  `margit pr merge` asks the forge to merge the named version through the [optional API route](deployment.md#merge-through-the-api).
  `margit pr retry <key>` takes the same inputs from the saved request.
    - Before any send, the CLI checks both HTTPS origins, then checks the account and repository IDs with storage and the forge ([ADR 0127](adr/0127-cli-write-destinations.md)).
      For an edit, only then does it read and show the current description and revision.
      It asks for a replacement file on a new edit and uses the saved text and revision on retry.
      It shows both origins and the exact inputs, quotes text as ASCII and requires a fresh confirmation code.
    - It saves the normalized origins, IDs, path arguments, exact JSON body, intent and key without credentials in `margit/pr-writes/<key>.json` in the user's configuration directory.
      The CLI locks the 0700 directory through output and cleanup, because a state change replaces the 0600 file.
      It syncs the record and directories, prints the retry command on stderr and sends once.
    - A retry of a pending request sends the saved key, body and intent even if the checked GET returned a different intent.
      Only a [stale refusal on retry](recovery.md#retry-a-pull-request-change) allows a later confirmation to replace the intent.
      A stale edit always stops because a restore can put different text under the same revision.
      A lost reply, failure to print a success, 404 or 422 comparing branches leaves the request pending.
      So does a 409 when a merge blocks a refresh, close or reviewer change, or registration needs the original login.
      For a merge, 503 leaves the request pending but a [recognized 409](spec/14-forge-api.md#511-recognizing-a-refusal) other than a stale intent stops retries, even when another merge is pending.
      The CLI removes the record after printing a success or reporting a terminal refusal of the first send.
      On retry it removes the record after reporting a cancelled merge, [registration refusal or superseded refresh](spec/14-forge-api.md#52-registering-in-storage), because these settle the key.
- `margit pr reviewer opt-in` and `opt-out` list the user as a reviewer in a repository and withdraw the listing, through the [Forge API](#forge-reviewer-listings).
    - Each gets the consent value, waits for it, and only then asks the user to confirm.
      No flag skips the question.
    - The question shows a random code of 6 characters on stderr, made after the consent value arrived, and only the same code on stdin sends the change.
      Input from before the question, such as a piped `yes`, therefore can't confirm it.
      This doesn't prove that a person answers, because a program can read the code from stderr.
    - The command reads at most 64 bytes of the answer, and sends nothing if a read fails or the first line isn't exactly the code.
    - Each confirmed change gets a new idempotency key.
      After a lost reply, a 429 or a 5xx, the command sends the same value and key again, up to three sends in all with 10 seconds between them.
    - If the forge refuses the first send, the command reports that nothing changed.
      If it refuses a later one, or if the last answer settles nothing, the command reports that the user may be listed or not.
    - The command never replaces the consent value of a confirmed change.
      The user runs it again to decide on a new value.
    - The value and the key are only in memory, so a new run can't repeat a change that an earlier one sent.

## Prior art

See [prior-art.md](prior-art.md) for the walgit and objgit comparison and the lessons taken from them.
Other relevant projects:

| Project | Relevance |
|---|---|
| Gitaly (GitLab) | Git storage as a separate service. Needs local disk |
| Gerrit | ACLs stored in the repository (`refs/meta/config`) |
| gittuf | In-repo policy and a signed reference state log (RSL). Alpha, recent CVEs |
