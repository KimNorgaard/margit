# 8. Git over HTTP

- Status: draft
- Updated: 2027-01-01

## Abstract

This document specifies how margit serves clone, fetch, and push over Git's Smart HTTP protocol.
A pod delegates pack negotiation and object validation to the upstream `git` binary running against a disposable local bare repository reconciled from the bucket's manifest, and runs its own connectivity check before committing a push.
Every push commits inside the `pre-receive` hook through the write-ahead log protocol of [Spec 5, The write-ahead log and commit protocol](05-wal.md) while pushed objects remain in quarantine.
Stock Git clients work without client-side extensions, custom protocols, or sticky pod routing.

## 1. Introduction

margit speaks Git's Smart HTTP protocol and delegates all pack work to upstream `git upload-pack` and `git receive-pack` invoked with `--stateless-rpc`.
The server owns HTTP framing, authorization, repository name resolution, local cache reconciliation, pre-commit object and connectivity checks, and the bucket commit protocol.
Git owns pack negotiation, delta compression, protocol v2, `index-pack`, and object validation.
[Spec 15, Git over SSH](15-git-ssh.md) uses the same push checks and slots with a private cache and one stateful Git process per command.

We run the `git` binary instead of reimplementing pack handling because pack handling is where earlier object-store Git servers broke.
Custom `receive-pack` implementations skipped connectivity checks on pushes carrying no objects, letting clients point refs at missing commits.
Custom pack parsers exhausted more than 21 GiB of memory on large repositories, failed to read back 50-link delta chains that Git writes by default, and required forked negotiation code for shallow fetches.
Delegating pack work to Git avoids that class of bugs at the cost of one child process per HTTP request and a `git` dependency on each pod.

Pods need Git 2.18 or later so protocol v2 is available, though the server does not check the version.
With Git older than 2.54, the last commits of a directory take one git process per entry, and large directories get only some of them ([Spec 13, Storage API](13-storage-api.md), section 8.3.1).
Clients need nothing beyond a stock Git binary capable of Smart HTTP.
This specification builds on the storage model and invariants in [Spec 1, Overview and terminology](01-overview.md) and connects HTTP push requests to the commit protocol in [Spec 5, The write-ahead log and commit protocol](05-wal.md).

## 2. Endpoints

Clients address every repository at `/<org>/<repo>`.
A trailing `.git` suffix on `<repo>` is accepted and stripped before name validation and lookup.
Smart HTTP splits both fetch and push into two stateless requests, a `GET` that advertises refs and a `POST` that exchanges pack data.

The Git router exposes four endpoints and MUST return HTTP 404 for any other path it receives, for invalid organization or repository names, and for `GET /<org>/<repo>/info/refs` without a supported `service` query parameter.
When OIDC login is configured, four additional endpoints under `/-/auth/` are routed by path prefix before Git routing ([Spec 9, Authentication and authorization](09-auth.md)).
Without OIDC login configured, requests under `/-/auth/` reach the Git router and receive HTTP 404.
Requests under `/-/api/`, at `/api/v1/version` or under `/api/v1/repos/` go to the Storage API before Git routing ([Spec 13, Storage API](13-storage-api.md), section 4.10).
The dumb HTTP protocol is not supported.

| Method and path | Git command | Request `Content-Type` | Response `Content-Type` | Body limit |
| --- | --- | --- | --- | --- |
| `GET /<org>/<repo>/info/refs?service=git-upload-pack` | `git upload-pack --stateless-rpc --advertise-refs` | none | `application/x-git-upload-pack-advertisement` | none |
| `POST /<org>/<repo>/git-upload-pack` | `git upload-pack --stateless-rpc` | `application/x-git-upload-pack-request` | `application/x-git-upload-pack-result` | 10 MiB raw and decompressed |
| `GET /<org>/<repo>/info/refs?service=git-receive-pack` | `git receive-pack --stateless-rpc --advertise-refs` | none | `application/x-git-receive-pack-advertisement` | none |
| `POST /<org>/<repo>/git-receive-pack` | `git receive-pack --stateless-rpc` | `application/x-git-receive-pack-request` | `application/x-git-receive-pack-result` | 2 GiB uncompressed |

Every response that serves repository data MUST carry `Cache-Control: no-cache`, because a cached ref advertisement or negotiation response would serve stale state to clients.
Error responses from routing, authentication, authorization, the name lookup, and the visibility recheck do not carry `Cache-Control: no-cache`.
Request bodies follow distinct rules for fetch and push:

- A `POST /<org>/<repo>/git-upload-pack` request MUST carry `Content-Type: application/x-git-upload-pack-request` and MAY carry `Content-Encoding: gzip`, because Git compresses large negotiation requests.
  Any other content type or encoding MUST receive HTTP 415, and an invalid gzip stream MUST receive HTTP 400.
  The body MUST NOT exceed 10 MiB as transmitted or 10 MiB after decompression, and exceeding either limit MUST receive HTTP 413.
  A fetch body carries only wants and haves, so capping both sizes stops a compressed payload from expanding without bound while also bounding empty gzip blocks that decompress to nothing.
- A `POST /<org>/<repo>/git-receive-pack` request MUST carry `Content-Type: application/x-git-receive-pack-request` and MUST NOT carry a `Content-Encoding` header, because stock Git does not compress push bodies.
  Any other content type or any `Content-Encoding` header MUST receive HTTP 415.
  A push body larger than 2 GiB MUST receive HTTP 413.
  Before sending a large push, Git first posts a 4-byte probe body (`0000`), which passes through this same endpoint and validation path.

## 3. Authorization

The server evaluates requests in a strict order so an unauthorized client cannot learn whether a repository exists.
If the server returned HTTP 404 for unknown names before authorizing the caller, an unauthorized client could tell missing repositories apart from private ones.

Every request MUST pass these checks in order:

1. Match the route and validate the `<org>` and `<repo>` syntax after stripping an optional trailing `.git`.
   Unmatched routes and invalid names receive HTTP 404.
1. Authenticate the request ([Spec 9, Authentication and authorization](09-auth.md)), which may read `auth/revocations` from the bucket when a token is presented.
   Credentials that fail verification MUST receive HTTP 401 with `WWW-Authenticate: Basic realm="margit"`, regardless of the repository.
   A non-credential authentication error, such as an unreadable revocations object, MUST receive HTTP 500.
1. Read `names/<org>/<repo>` to resolve the repository ID, or reuse a repository ID read earlier as Section 5 of [Spec 6, Names and repository creation](06-names.md) allows, then read `repos/<id>/manifest` and check it against the signed log ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 2.1) to learn the repository's visibility.
   Any failure at this step, including a missing name claim or a manifest that can't be read or that the check refuses, MUST be treated as private during authorization and MUST NOT be returned until step 5.
1. Authorize the principal ([Spec 9, Authentication and authorization](09-auth.md)).
   Both `git-upload-pack` routes MUST ask for read access, and both `git-receive-pack` routes MUST ask for write access.
   An authorizer error MUST receive HTTP 500.
   A denied anonymous principal MUST receive HTTP 401 with `WWW-Authenticate: Basic realm="margit"`, and a denied named principal MUST receive HTTP 403.
   A denied request fails at this step even if the repository does not exist, the name claim or manifest could not be read, or the request body is invalid or oversized.
1. Only if authorization allows the request, check the lookup result from step 3.
   If no name claim exists, the server MUST return HTTP 404, and any other lookup failure MUST return HTTP 500.
   A push MUST NOT create a repository, so a typo in a remote URL never creates state in the bucket.
1. Validate the request headers (Section 2).
   A `POST /<org>/<repo>/git-receive-pack` then waits for a push slot (Section 8.1).
1. Read and validate the request body (Section 2) and invoke Git.
   For both `git-upload-pack` routes and the `git-receive-pack` advertisement, if the manifest snapshot that Git will serve is not public and step 3 read the repository as public, the server MUST authorize the principal again with the repository as private before Git starts.
   A denial or an authorizer error answers as in step 4.
   A push gets the same check from push admission, which reads the visibility of the snapshot it commits on.

The repository can turn private after step 3.
A request without a body serves the manifest snapshot from step 3 or a newer one, so the gap is short.
An upload-pack `POST` widens it, because the client decides when to send its body.
For that route the server MUST read and check `repos/<id>/manifest` again after it has read the body, and serve that snapshot or a newer one (Section 4.3).
Without the second read, a client that stalls its body would be served the public state long after the repository turned private.
Without the second check, a client authorized on the public state would be served refs and objects pushed after the repository turned private.

Credentials, principal resolution, token scopes, revocations, and access policy are specified in [Spec 9, Authentication and authorization](09-auth.md).
Anonymous clients can clone and fetch public repositories, and clients presenting access tokens with matching scopes can read and write.

## 4. The local cache

Each pod keeps a bare Git repository on local disk for each repository ID it has served, stored at `<id>.git` inside its cache directory.
That directory is derived state built from `repos/<id>/manifest` and the pack objects it names, never by listing the bucket (Invariant 5 of [Spec 1, Overview and terminology](01-overview.md)).
Because all durable state lives in the bucket, a pod can lose its local disk at any time without losing any committed push.
When a pod starts, it MUST start with an empty cache by deleting any leftover `<ulid>.git` directories from its cache directory before serving requests, because a crash can leave partial packs, lock files, or temporary files on disk.

Before touching its lock table or the filesystem, a pod MUST reject any repository ID that is not a valid ULID ([Spec 3, Bucket layout](03-bucket-layout.md)), because the ID becomes a directory name on local disk.

### 4.1. Repository layout

The server writes every file of the bare repository itself instead of invoking `git init` or `git update-ref`, so host Git configuration cannot alter the directory.
Git's own automatic housekeeping is disabled in `config` so Git never repacks or prunes packfiles out from under the manifest.

| Path | Content |
| --- | --- |
| `config` | `core.repositoryformatversion=0`, `core.bare=true`, `gc.auto=0`, `maintenance.auto=false` |
| `HEAD` | `ref: <default_branch>` taken from the manifest's `default_branch` field |
| `packed-refs` | Sorted `packed-refs` header, then `<oid> <name>` for each manifest ref in manifest order |
| `refs/` | Empty directory, because loose refs override `packed-refs` |
| `objects/pack/pack-<ulid>.pack`, `objects/pack/pack-<ulid>.idx` | One pair per live pack in the manifest, named after the ULID in its bucket key |

Naming each local pack after the ULID in its bucket key lets the pod map local files to manifest entries without reading pack index trailers.
Nothing outside this layout remains on disk after reconciliation finishes ([ADR 0016](../adr/0016-local-cache.md)).

### 4.2. Reconciliation

Before a Git process runs against a repository whose cached snapshot does not match the current manifest, the pod reconciles the local bare repository while holding an exclusive lock on that repository ID.
Reconciliation always reads `repos/<id>/manifest` itself under the exclusive lock, so a request that read an older manifest before locking can never move the cache backward.

Under the exclusive lock, reconciliation executes these steps in order:

1. Read `repos/<id>/manifest` and check it ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 2.1).
   If the cache already holds a snapshot with the same object-store version, stop without modifying disk.
1. Forget the cached snapshot before changing any file.
   If a later step fails mid-reconcile, the cache stays unmarked so the next request reconciles rather than reading a half-built directory.
1. Validate every pack key in the manifest.
   Each data key MUST match `repos/<id>/packs/<ulid>.pack` with a valid ULID, and its index key MUST match `repos/<id>/packs/<ulid>.idx` with the same ULID.
   The pod MUST refuse the manifest if any key fails this check, so a manifest cannot direct local writes outside `objects/pack/`.
   The pod MUST refuse the manifest if the sizes of its packs and indexes add up to more than 1 PiB (2^50 bytes), so that they can't overflow the cache's size accounting.
1. Download every pack missing from disk.
   A pack counts as present only when both `.pack` and `.idx` exist.
   Each file MUST stream to a temporary file in `objects/pack/`, MUST be verified against the byte size and SHA-384 digest in the manifest's `ObjectRef` ([Spec 4, Data formats](04-formats.md), Invariant 8 of [Spec 1, Overview and terminology](01-overview.md)), and MUST be renamed into place only after both checks pass.
   The `.pack` file MUST be renamed into place before `.idx`, because Git ignores a pack that lacks an index.
   A pod MAY download the two files of one pack at the same time, because only the renames need an order.
1. Delete every file and directory outside the layout.
   This removes packs the manifest no longer names, loose refs written by `git receive-pack`, lock files such as `packed-refs.lock`, and quarantine directories left behind by a killed `git receive-pack`.
1. Write `config`, `packed-refs`, and `HEAD` to temporary files and rename each into place.
1. Record the snapshot that the cache now matches.

### 4.3. Locking and process isolation

Each pod keeps one reader-writer lock per repository ID so refs, `HEAD`, and pack files remain stable for the lifetime of every Git process.
Fetches (`git upload-pack`) and `git-receive-pack` ref advertisements hold the lock shared.
Reconciliation and pushes (`POST /<org>/<repo>/git-receive-pack`) hold the lock exclusive.

For a read, the pod starts from a target snapshot, then acquires the lock shared.
The target of an advertisement is the manifest the pod read in step 3 of Section 3, and the target of an upload-pack `POST` is the manifest it read after the body.
Reusing the step 3 read saves a store request on every advertisement, and serves the same freshness, because both reads happen after the request arrived.
If the cache holds a snapshot with the target's version or a higher `seq`, and that snapshot's `seq` is at or above the pod's high-water `seq` ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 2.1), the pod runs Git directly.
A cached snapshot below the high-water `seq` is older than a manifest this pod has already committed or accepted.
Otherwise it releases the shared lock, acquires the exclusive lock, and makes the same check again with the high-water `seq` of that moment.
If the check still fails, it reconciles and adopts the reconciled snapshot as the new target.
In both cases it then releases the exclusive lock and starts over under the shared lock.
Requests that queue behind a push all find the snapshot forgotten, and the second check lets one reconciliation serve every request whose target it satisfies.
A different version at the same `seq` still triggers reconciliation, because compaction rewrites the live pack set without advancing `seq` ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).

For a push, the pod acquires the exclusive lock, reconciles, runs `git receive-pack` until it exits, forgets the cached snapshot, deletes everything in `objects/` except `objects/pack/`, and releases the lock.
That removes the quarantine directory of a killed `git receive-pack`, which can be as large as the push.
Forgetting the snapshot after every push forces the next request to reconcile away the loose refs and migrated objects that `git receive-pack` wrote into the cache.

A push that has to advance the review index and lost its compare-and-swap needs the packs of the newer manifest to find the commits it introduces ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 6.1).
The pod downloads the packs that the newer manifest adds under the exclusive lock that the push already holds, with the key, size and digest checks and the order of renames of Section 4.2.
It doesn't reconcile, because `git receive-pack` is still running and waits for the hook.

- While it adds packs for a retry, the pod MUST NOT change the refs, `HEAD` or `config` of the cached repository, or delete a pack that was there before.
- The pod MUST NOT add packs for a retry if the newer manifest lacks a pack that the cached repository holds, or records other values for it.
  This happens when compaction replaced the pack, which can also be one that an earlier retry of the same push added.
  A manifest that lists the pack twice, once with other values, is refused too.
  The old packs must stay while `git receive-pack` runs, and the cache never holds them next to their replacement ([ADR 0037](../adr/0037-cache-eviction.md)).
- The pod MUST NOT add packs for a retry if the missing packs and indexes add up to more than 64 MiB.
  The push holds the lock during the download, and a cache without a budget has no other limit.
- The pod MUST NOT add packs for a retry if they would exceed the cache's size budget, and MUST NOT evict a repository to make room for them.
  It checks the budget and reserves the space in one step, so two pushes can't take the same room.
- After it adds packs for a retry, the pod MUST include them in the checks of Section 4.4.

If the pod can't add every missing pack, it removes the ones it added in this retry and the push reports conflict.
The next request reconciles, which can replace packs and evict.

A waiting exclusive lock holds back later shared ones, as it must, or a steady stream of fetches would keep a push out forever.
The cost is that one slow reader can stall every request for the repository on that pod after a push, and a client that has gone away should not keep anyone waiting ([ADR 0065](../adr/0065-cache-lock-waits.md)).

- A pod MUST stop waiting for a repository lock when the request's context ends, and then holds no part of the lock.
- While a request waits for the exclusive lock, the pod MUST fail every response written under the shared lock whose write is blocked for longer than it takes to send a third of the socket's send buffer plus 64 KiB at 256 KiB per second, and at least 250 milliseconds.

Linux wakes a blocked write only after about a third of the send buffer has drained, and it grows the buffer up to 4 MiB by default, so a fixed time per chunk would fail fast clients ([ADR 0067](../adr/0067-tight-deadline-and-send-buffer.md)).
The pod reads the buffer size before each write, and never allows more than the 60-second stall deadline.
A client that reads at 256 KiB per second or faster keeps its response, and one below about 128 to 245 KiB per second, depending on the buffer, loses it.
Only time that a write is blocked counts, so time Git spends before it writes, or a wait for a read slot, does not.
With no request waiting, only the 60-second stall deadline applies, and a clone over a link above about 25 KiB per second may take hours (Section 8.2).
A buffered advertisement holds no lock while it reaches the client, so the rule does not apply to it.

Every Git child process MUST run in its own process group and with an environment built from scratch that holds only these variables:

- `PATH`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null` and `GIT_NO_REPLACE_OBJECTS=1`.
- `GIT_CONFIG_COUNT=3` with the `GIT_CONFIG_KEY_n` and `GIT_CONFIG_VALUE_n` pairs that set `core.bigFileThreshold=50m`, `pack.windowMemory=100m` and `pack.threads=4`.
  They bound the memory of Git's delta search, which otherwise grows with the number of cores on the node.
- `GIT_PROTOCOL`, when the client's value is validated.
- For `git receive-pack`, `MARGIT_HOOK_SOCKET` with the hook socket path and `MARGIT_PUSH_ID` with the push ID.
- For the pre-commit object checks of a push with a quarantine, `GIT_OBJECT_DIRECTORY` naming the quarantine and `GIT_ALTERNATE_OBJECT_DIRECTORIES` naming the repository's `objects/` directory.
- For Storage API reads, compaction and the git check of verify ([Spec 13, Storage API](13-storage-api.md), section 12.1), `GIT_DIR` naming the repository.
  Storage API reads also set `GIT_LITERAL_PATHSPECS=1`, so a path is never a pattern.

Building the environment from scratch keeps object-store credentials away from Git and hooks, and disabling system and global configuration prevents host settings from changing Git's behavior.
When an HTTP client disconnects, the pod MUST kill the entire Git process group before releasing the repository lock, because `git upload-pack` spawns `git pack-objects` and killing only the parent would leave a child reading the repository after the lock is released ([ADR 0017](../adr/0017-clone-and-fetch.md)).
The pod MUST also kill the group after the Git process exits on its own, before releasing the lock.
The pod MUST prevent Git and every process it starts from leaving that process group, because a process that left it would outlive the kill and keep its access to the repository after the lock is released ([ADR 0071](../adr/0071-git-read-paths-and-process-groups.md)).
margit's sandbox fails `setsid` and `setpgid` with `EPERM`.
If the OOM killer takes `git upload-pack`, `git pack-objects` keeps running, and the next reconciliation would delete packs it is still reading.

Git runs a `pre-receive` hook named in the repository's own `config` as well as the one in `core.hooksPath`, and both see the push ID.
A Git process that can write the cached repository can therefore plant a hook that takes over the next push on the pod, with that pusher's rights.
Every Git process except the `git receive-pack` of a push MUST run without write access to the cached repository and without access to the hooks directory ([ADR 0071](../adr/0071-git-read-paths-and-process-groups.md)).
Fetches and ref advertisements write nothing, so read access is all they need.

### 4.4. Checking cached files

A file can change on the pod's disk after its download was verified.
Git does not hash objects when it reads them, so a changed pack index can make it return another object without an error.
Each pod therefore checks its cache in the background, starting a pass one hour after the last one ended ([ADR 0061](../adr/0061-cache-checks.md)).

- A pass MUST compare every cached pack and index with the size and SHA-384 in the manifest that the cache was last reconciled to or that a retry last added packs from.
- A pass MUST compare `config`, `packed-refs` and `HEAD` with what reconciliation writes for the cached snapshot, unless the snapshot was forgotten.
- A pod MUST NOT serve from a file that failed this check, so it deletes a pack that differs together with its index, and forgets the snapshot.

The next request then reconciles and downloads or writes the file again.
If the pod could not delete the pack, reconciliation tries again and fails the request when it still cannot.
Hashing holds no repository lock and is limited to 50 MiB per second.

An open or read error that reports exhausted file descriptors or memory says nothing about the file.

- A pass MUST NOT treat `EMFILE`, `ENFILE` or `ENOMEM` from opening or reading a cached file as a mismatch.

The pass ends there and deletes nothing, and the next pass starts over ([ADR 0065](../adr/0065-cache-lock-waits.md)).

## 5. Fetch

A clone or fetch uses two stateless HTTP requests, an advertisement `GET` followed by one or more negotiation `POST` requests that stream pack bytes back to the client.
Because pods hold no session state, the two requests MAY hit different pods or straddle a concurrent push.
Under protocol v0, `git upload-pack` refuses a `want` that no current ref reaches, so if a ref is rewound or deleted between the advertisement and the `POST`, the client fails and can retry.
Under protocol v2, `git upload-pack` serves any object that exists in the repository, including commits no ref reaches.
Objects from deleted or force-pushed refs stay fetchable by OID while their pack is live in the manifest.
The repository is the read boundary.
A reader who could read the repository while a ref pointed at the object gains nothing, but a reader granted access later, or the public after a repository becomes public, can fetch objects that were removed from every ref before.
Per-ref read restrictions are not specified yet.
A server that restricts some refs from some readers has to check that every want is reachable from refs the reader may read, and stock `git upload-pack` under protocol v2 doesn't.

```mermaid
sequenceDiagram
    participant C as Client
    participant P as Pod
    participant S as Store
    participant G as git upload-pack

    C->>P: GET /org/repo/info/refs?service=git-upload-pack
    opt Name not resolved before
        P->>S: GET names/org/repo
    end
    P->>S: GET repos/id/manifest (visibility and target snapshot)
    opt Missing packs in local cache
        P->>S: GET missing .pack and .idx objects
    end
    P->>G: upload-pack --stateless-rpc --advertise-refs
    G-->>P: advertisement (exit 0)
    P-->>C: 200 application/x-git-upload-pack-advertisement

    C->>P: POST /org/repo/git-upload-pack (wants, haves)
    opt Name not resolved before
        P->>S: GET names/org/repo
    end
    P->>S: GET repos/id/manifest (visibility)
    P->>P: read request body
    P->>S: GET repos/id/manifest (target snapshot)
    P->>G: upload-pack --stateless-rpc (stdin: request body)
    G-->>P: pack stream
    P-->>C: 200 application/x-git-upload-pack-result
```

The pod forwards the `Git-Protocol` request header to `git upload-pack` and `git receive-pack` as `GIT_PROTOCOL` only if the value matches `^[A-Za-z0-9=:._-]{1,256}$`.
Under protocol v2, `git upload-pack --advertise-refs` begins its stdout with the pkt-line `version 2`, and the server MUST NOT prepend a `# service=git-upload-pack` header line.
When stdout does not begin with `version 2` (protocol v0), the server MUST prepend the pkt-line `# service=git-upload-pack\n` followed by a flush packet (`0000`).
The server inspects `git upload-pack`'s output rather than the request header to decide the framing, because a `Git-Protocol` header that fails validation leaves Git on protocol v0.

For the advertisement `GET`, the pod MUST buffer all output from `git upload-pack` and write the HTTP response only after Git exits with status 0.
Under protocol v0, a `# service=git-upload-pack` header followed by nothing is a valid advertisement for an empty repository.
Writing the header before Git exits would make a failing `git upload-pack` look like an empty repository, which would cause `git fetch --prune` to delete every remote-tracking ref on the client.
If `git upload-pack` fails, the pod MUST return HTTP 500 with no advertisement.

For the negotiation `POST`, the pod MUST read and, when `Content-Encoding: gzip` is present, decompress the entire request body into memory within the 10 MiB limits before acquiring the repository lock.
Reading the body first keeps a slow client from holding the shared lock and allows the pod to return HTTP 400 or 413 before starting Git.
While it reads, the pod MUST fail the request with HTTP 408 and close the connection when 60 seconds pass without any body bytes arriving.
Fetches from public repositories need no credentials, so without this limit an anonymous client could send headers, stop, and hold a connection for as long as it stays open.
The limit counts bytes as transmitted, so a gzip stream that stalls before its header fails the same way.
A client that keeps sending a few bytes a minute still holds its connection, but it holds no read slot (Section 8.3) and no lock while it sends.
Limits per client address are left to the ingress in front of the pods, because behind it the pod sees only the ingress's address.
Once `git upload-pack` runs, the pod streams stdout directly to the HTTP response.
If `git upload-pack` fails after response bytes have already been written, the pod cannot change the status code and MUST abort the HTTP connection so the client observes an interrupted stream rather than a clean response.

## 6. Push

A push begins with `GET /<org>/<repo>/info/refs?service=git-receive-pack`, which runs `git receive-pack --stateless-rpc --advertise-refs` under the shared lock, buffers stdout until Git exits 0, and prepends the `# service=git-receive-pack` pkt-line and flush packet (`git receive-pack` speaks protocol v0 and v1).
As with `git upload-pack`, a validated `Git-Protocol` request header is passed to `git receive-pack` as `GIT_PROTOCOL`.
The mutation itself happens in `POST /<org>/<repo>/git-receive-pack`.
Git unpacks incoming objects into a temporary quarantine directory and invokes the `pre-receive` hook before moving any object or modifying any ref, which gives the pod a single point to validate the push and commit it to the bucket through [Spec 5, The write-ahead log and commit protocol](05-wal.md).

```mermaid
sequenceDiagram
    participant C as Client
    participant P as Pod
    participant G as git receive-pack
    participant H as pre-receive
    participant S as Store

    C->>P: POST /org/repo/git-receive-pack (ref updates, pack)
    P->>P: spool body to disk, take exclusive lock, reconcile
    P->>G: receive-pack --stateless-rpc (stdin: spool file)
    G->>G: write pack to quarantine, fsck
    G->>H: pre-receive (stdin: ref lines, GIT_QUARANTINE_PATH)
    H->>P: local socket callback (push ID, quarantine, ref lines)
    P->>P: check admission, ref names, commits, connectivity, ref policy, find pack
    P->>S: PUT .pack, PUT .idx, PUT SignedEntry (create-only)
    P->>S: CAS repos/id/manifest (If-Match)
    alt CAS succeeds
        P-->>H: exit 0
        H-->>G: exit 0
        G->>G: migrate objects, update local refs
        G-->>P: ok status report
        P-->>C: 200 application/x-git-receive-pack-result
    else Refused, conflict, or error
        P-->>H: exit 1 + message
        H-->>G: stderr message, exit 1
        G->>G: discard quarantine
        G-->>P: rejection status report
        P-->>C: 200 application/x-git-receive-pack-result
    end
    P->>P: forget cached snapshot, release exclusive lock
```

### 6.1. Spooling and receive-pack configuration

Before taking the exclusive repository lock on `POST /<org>/<repo>/git-receive-pack`, and after taking a push slot (Section 8.1), the pod MUST spool the complete Git input to local disk, rejecting request bodies over 2 GiB with HTTP 413.
Push bodies can reach gigabytes, so buffering them in memory is not viable, and streaming directly into `git receive-pack` under the exclusive lock would let a slow client block every fetch for that repository on the pod.
While it spools, the pod MUST fail the request with HTTP 408 and close the connection when 60 seconds pass without any body bytes arriving.
A client that stops sending would otherwise hold its push slot for as long as the connection stays open.
A client that keeps sending a few bytes a minute still holds its slot, and per-principal limits are not specified yet.
After spooling finishes, the pod acquires the exclusive lock, reconciles the cache to the current manifest, registers the push under a fresh random 128-bit push ID, and starts `git receive-pack --stateless-rpc` with the spool file as stdin and the hook socket path and push ID in its environment.

The pod MUST start `git receive-pack` with the following configuration:

- `core.hooksPath` set to an absolute path with all symlinks resolved, pointing at the directory holding the `pre-receive` hook.
  Git resolves a relative `core.hooksPath` from the repository directory and treats a missing hook as passing, which would accept pushes that never reach the WAL.
  Resolving symlinks also matches the resolved `GIT_QUARANTINE_PATH` value that Git passes to the hook.
- `receive.unpackLimit=1`, so every push carrying objects arrives as a single packfile and index in quarantine instead of loose objects.
  Git's default unpacks pushes below 100 objects into loose files, which the WAL commit protocol does not upload.
- `receive.fsckObjects=true`, so Git rejects malformed objects before `pre-receive` runs.
- `receive.denyDeleteCurrent=ignore`, so Git does not reject a delete of the default branch after `pre-receive` has already made it durable.
  Deleting the default branch leaves `HEAD` naming an unborn branch, and only a ref policy rule for that branch refuses it.
  Every other `receive.deny*` setting MUST remain off, and system and global Git configuration remain disabled.
- `receive.shallowUpdate=true`, so Git does not reject a ref update after `pre-receive` because the client named one of its new commits as a shallow root.
  A client whose own history is shallow sends such a root even when the commit's real parent is already in the repository.
  The connectivity check in Section 6.2 runs without Git's shallow roots, so it still refuses every push whose objects are incomplete.
  The `shallow` file Git then writes in the cache is outside the layout, so the next reconcile deletes it before any fetch reads the repository.

#### 6.1.1. Push certificates

A signed push authenticates the proposed ref changes in addition to the session.
It is optional on both transports ([ADR 0139](../adr/0139-ssh-push-certificates.md)).
The pod keeps the certificate in memory because the `pushee` URL can contain private information.

- To enable certificates the pod MUST require both a dedicated 48-byte random seed (`-push-cert-seed-file`) and a nonempty comma-separated list of distinct supported SSH signature formats (`-push-cert-signatures`).
- The pod MUST advertise `push-cert=<nonce>` only to a human with a checked account ID while it can verify the directory's signing key registry.
  Add the capability to the first advertised ref, including the empty repository's `capabilities^{}` sentinel, after any `version 1` packet.
  Clients using `push.gpgSign=if-asked` can push unsigned if this capability is absent.

The HTTP advertisement and push may reach different pods.
They share a seed which never reaches Git.
The nonce is unpadded base64url of an unsigned 64-bit big-endian Unix time in seconds followed by HMAC-SHA-384 with that seed.
The MAC input is `margit.v1.PushNonce`, one NUL byte, repository ID and account ID (26 ASCII bytes each), then the timestamp bytes.

- At the flush ending the certificate the pod MUST verify the HTTP nonce for this repository and account and accept timestamps only from five minutes ago through one minute ahead, inclusive.
  Client hooks, signing, buffered pack preparation and slot waits consume this interval.
  At the permitted clock skew a replay with matching old refs can arrive up to six minutes after issue.
  Pack upload and commit retries keep the original freshness decision.

After any shallow lines a signed request carries a `push-cert` pkt-line, a NUL and the ordinary capabilities in that packet.
The certificate follows, one LF-terminated line per packet.
Its headers in order are `certificate version 0.1`, `pusher`, optional `pushee` and `nonce`.
A blank line precedes one or more update lines as in Section 6.2, then one armored SSH signature, `push-cert-end` and flush.
Push options, extra headers, embedded NULs in the certificate and mixed signed and ordinary commands are invalid.

- The pod MUST return HTTP 400 for disabled or unsolicited certificates, invalid nonces or malformed command framing, including a misplaced `push-cert` anywhere before the command flush.
  Existing body size and stall errors still apply.
- The pod MUST limit a signed request through flush to 10 MiB and its update lines to 8 MiB.
- The pod MUST replace the envelope with ordinary command packets carrying the same capabilities on the first update, preserving shallow lines, flush and the pack.
  Ordinary pushes and bare flush probes pass through unchanged.

### 6.2. The pre-receive callback and pre-commit checks

The `pre-receive` hook holds no object-store credentials and no signing keys.
It dials a local Unix socket owned by the pod and sends the push ID, `GIT_QUARANTINE_PATH`, and the ref update lines from stdin.
If the hook cannot reach the pod or the ref update lines exceed 8 MiB, it writes `margit: push refused, pre-receive couldn't reach the server` to stderr and exits 1.
The quarantine path and ref update lines MUST be sent as raw bytes (for example, base64-encoded in JSON), because Git allows ref names that are not valid UTF-8 ([Spec 4, Data formats](04-formats.md)).
A push ID is valid for exactly one callback, so the pod MUST reject any callback with an unknown push ID or a second callback for the same push.
When `GIT_QUARANTINE_PATH` is set, the pod cleans the path lexically and MUST reject any path that is not a `tmp_objdir-incoming-*` directory directly inside the repository's `objects/` directory (symlinks are resolved once for the whole cache directory at startup, so paths compare equal).
Any of those callback validation failures replies with exit 1 and `margit: push refused`.
The hook sends its request as soon as it connects, so the pod MUST close a callback connection that hasn't delivered the whole request within 10 seconds.
Otherwise a process that connects and sends nothing holds a connection open for as long as it likes, and enough of them leave no file descriptors for real hooks.
For a push that only deletes refs, Git leaves `GIT_QUARANTINE_PATH` unset.

The commit runs under the HTTP request's context.
If the client disconnects while the commit is running, the pod MUST wait for the commit to return before closing the push registration and releasing the exclusive lock, so the quarantine directory stays intact while an upload reads it ([ADR 0019](../adr/0019-push.md)).

Once the manifest compare-and-swap lands, the push is durable and visible to every pod.
After `pre-receive` exits 0, `git receive-pack` still has to migrate quarantined objects and write loose refs to the local cache.
If Git rejected a ref update after `pre-receive`, the client would see a failed push even though the bucket had already committed it.
Therefore the pod MUST refuse, before running the commit protocol, everything that Git would refuse after `pre-receive`.

The pod MUST run these steps in order:

1. Parse each `<old> <new> <ref>` line and refuse any malformed line.
   Each OID MUST be exactly 40 lowercase hex characters (SHA-256 repositories are not specified yet), with the 40-zero OID turned into an empty old OID for creates and an empty new OID for deletes.
1. Run push admission on the parsed updates ([Spec 9, Authentication and authorization](09-auth.md)).
   Admission runs before ref-name checks so a refused client learns nothing about existing refs, and before dropping no-op deletes so a push containing only no-op deletes is still checked.
   A denied push exits 1 with the admission denial message, and an admission error without a decision exits 1 with `margit: the push failed` (Section 7).
   For a certified push the pod MUST match every signed update byte for byte with the complete hook input, including order and line feeds, and verify the signature before checking refs.
   The signed payload runs from the first byte of `certificate version` through the final update LF without packet headers.
   Neither `pusher` nor `pushee` supplies identity or destination.
   See [Spec 9, Authentication and authorization](09-auth.md#93-push-certificates) for signing key ownership and [Spec 4, Data formats](04-formats.md#43-push-and-refupdate) for the recorded verdict.
1. Check ref names on every line (including lines where both OIDs are zero).
   Every name MUST start with `refs/`, MUST contain a `/` after `refs/` (rejecting names such as `refs/foo`), and MUST pass Git's ref-format rules (`git check-ref-format` without `--branch`).
   A path component MUST NOT exceed 250 bytes and a full name MUST NOT exceed 1000 bytes, so Git's loose-ref lock file fits within macOS's 1024-byte `PATH_MAX`.
   A ref name MUST NOT appear on more than one line.
   An update MUST NOT create a directory/file conflict against the current ref set (such as `refs/heads/a` alongside `refs/heads/a/b`), checked in the order lines arrive because Git updates refs one by one in that order.
   A delete of a ref that does not exist MUST NOT conflict with an existing ref, because Git refuses that delete after `pre-receive` even though step 7 drops it.
   A push MUST NOT delete both a ref and a ref under it, because Git applies all deletes of a push as one transaction.
   A directory/file swap succeeds when the delete arrives before the create and is refused otherwise.
   An atomic push is different, because Git applies it as one ref transaction and refuses a transaction that names both a ref and a ref under it, whatever the operations.
   So when the request asks for the `atomic` capability, a push MUST NOT name both a ref and a ref under it, and a directory/file swap is refused in either order.
   The pod reads the capabilities from the command prefix as `git receive-pack` does, after the NUL of each command pkt-line before the first flush.
   A body it can't read that far, within 10 MiB, counts as atomic, which can only refuse more.
1. Check that every created or updated branch (`refs/heads/...`) points at a commit object, using `git cat-file --batch-check` with the quarantine directory as the object directory and the repository's `objects/` directory as the alternate.
   This refuses annotated tags, trees, and blobs pushed to branches.
1. Run the pod's own connectivity check on the new objects, using `git rev-list --objects --stdin --not --all` with the new tips on stdin (excluding everything already reachable), the same object directory and alternate, and `GIT_NO_REPLACE_OBJECTS=1`.
   Every reachable object MUST be present, which refuses pushes from shallow clones that lack parent commits and prevents `refs/replace/` entries from masking missing parents or non-commit objects.
1. Check every update against the ref policy of the snapshot ([Spec 9, Authentication and authorization](09-auth.md), section 9.1).
   The ancestry check (`git merge-base --is-ancestor`) and any required SSH signature checks use the same object directory and alternate, because the new commits can still be in quarantine.
   For signatures, only the old tip of the branch excludes commits.
   The connectivity check's exclusion of objects already on other refs would skip commits newly reaching a protected branch.
   It comes before the next step, because a rule also refuses to delete a branch that doesn't exist.
1. Drop any line whose old and new OIDs are both all zeros when the ref does not exist in the snapshot (a delete of a ref that does not exist).
   If the ref exists in the snapshot, the line stays and is refused as stale in step 9.
   If no updates remain, the push changes nothing, so the pod MUST write nothing to the bucket and reply with exit 0.
1. Find the single pack in the quarantine directory when `GIT_QUARANTINE_PATH` is set.
   Any entry at the top level of the quarantine directory other than `pack/` MUST refuse the push.
   Inside `pack/`, any `*.pack` file counts as the pack, and there MUST be at most one, paired with its matching `.idx` file.
   Any `.keep` and `.rev` files are ignored, and any other file or a second pack MUST refuse the push.
   A `.pack` file without its `.idx` file fails the push and is reported as `margit: the push failed`.
   A push carrying no objects (such as a delete or a ref pointed at an existing commit) has no pack.
1. Run the commit protocol of [Spec 5, The write-ahead log and commit protocol](05-wal.md) against the snapshot obtained during reconciliation.
   Before uploading any object, the commit protocol checks every ref's old OID against the snapshot and refuses a stale push without writing to the bucket.
   Otherwise, when the push has a pack, it uploads `.pack` and `.idx` create-only, then uploads the signed WAL entry create-only and issues the manifest compare-and-swap.
   When another write wins the compare-and-swap, the commit protocol may commit again on the newer manifest, after the pod checks the visibility, the ref policy revision, the ref names of step 3 and the deletes dropped in step 7 against it (Section 6.1 of Spec 5).
   A retry repeats any required SSH signature checks, even with an unchanged policy revision.

These checks run `git` on the pack the client sent, and they are only as honest as `git` is.
A pack that gives code execution in `git receive-pack` or `index-pack` can plant objects outside the quarantine, where the checks find them, or rewrite the pack and its index after the checks.
The commit then stores refs to objects that no pack in the bucket holds, or content under an object ID it doesn't hash to.
Clones and later pushes of that repository fail until an operator puts back the manifest from before the push.
That needs bucket versioning or a backup, and it works only until GC deletes the packs that compaction replaced ([Spec 3, section 7](03-bucket-layout.md#7-garbage-collection)).
The damage stays in the repositories the pusher may push to, and we accept it rather than parse packs a second time ([ADR 0068](../adr/0068-compromised-git-during-a-push.md)).

The pod MUST reply with exit 0 only after the manifest compare-and-swap succeeds, or after a read-back following an ambiguous result confirms that the manifest lists this writer's own entry key (Invariant 7 of [Spec 1, Overview and terminology](01-overview.md)).
On exit 0, `git receive-pack` moves the quarantined objects into the cache, updates local refs, and streams its status report to the client with `Content-Type: application/x-git-receive-pack-result`.
If `git receive-pack` fails after response bytes have started, the pod MUST abort the HTTP connection.
If `git receive-pack` fails after `pre-receive` has exited 0, the push is already durable in the bucket and the next fetch shows it.

Git treats a hook it can't execute as missing.
If the `pre-receive` hook disappears or loses its execute permission after the pod starts, `git receive-pack` updates the cache's refs, exits 0 and reports success for a push that never reached the bucket.
`git receive-pack` also skips the hook when it refuses every command before running it, as on an unpack error, and then reports the refusal to the client itself.
So when `git receive-pack` exits 0 for a request with at least one command and the hook never called back, the pod MUST compare the cache's refs with the snapshot and treat any difference as a failure of `git receive-pack`.
A request whose body starts with a flush packet has no commands, as in the probe Git sends before a large push.
Because all ref updates in a push form one WAL entry and one manifest compare-and-swap, a multi-ref push commits or fails as a whole whether or not the client passed `--atomic`.

### 6.3. Why one hook, not two

An earlier design used by prior object-store Git servers uploaded the pack in `pre-receive` and ran the manifest compare-and-swap in Git's `reference-transaction` hook.
That two-hook split fails in three ways:

- Git moves quarantined objects into the local repository right after `pre-receive` exits 0, before any `reference-transaction` runs.
  A push whose manifest CAS then loses leaves its objects inside the pod's cache even though they never entered the bucket, and a later push on that pod can pass Git's connectivity check against objects missing from the bucket.
- Without `--atomic`, Git opens one reference transaction per ref, so `reference-transaction` runs once per ref and turns one push into multiple manifest CAS writes.
- Without `receive.unpackLimit=1`, pushes with fewer than 100 objects arrive as loose objects rather than one packfile.

Running the entire commit inside `pre-receive` prevents all three bugs.
Objects stay isolated in quarantine until the manifest CAS lands, every ref update commits atomically in one WAL entry, and a rejected push leaves none of its objects in the local cache.

## 7. Outcomes a client sees

When the pod rejects a push, the `pre-receive` hook writes the returned message to stderr and exits 1.
Git forwards stderr to the client as `remote:` lines and discards the quarantine directory without changing local refs.

Unknown outcome is reported only after a manifest compare-and-swap was actually sent and read-back could not determine whether it landed ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).
Every error before the compare-and-swap means the push definitely did not commit.
A losing writer retries a push on top of a newer manifest only when the push means the same thing there (Section 6.1 of [Spec 5, The write-ahead log and commit protocol](05-wal.md)).
Otherwise the client must inspect the new remote state and push again.

| Commit outcome | Hook exit | Message sent to client | Bucket state |
| --- | --- | --- | --- |
| Committed (CAS won, or read-back found this writer's entry key) | `0` | none | Manifest advanced, refs and pack visible |
| No-op push (only deletes of non-existent refs) | `0` | none | Unchanged, nothing written |
| Admission denied | `1` | `margit: push: admission: denied: no write access to <org>/<repo>` | Unchanged, nothing written |
| Admission error without a decision | `1` | `margit: the push failed` | Unchanged, nothing written (underlying error logged on the pod, not sent to the client) |
| Push certificate check failed in the hook on the first attempt | `1` | `margit: push certificate refused` | Unchanged, nothing written |
| Required SSH signature check failed before upload | `1` | `margit: push: admission: denied: could not verify required SSH signatures` | Unchanged, nothing written |
| Other refusal by the ref policy | `1` | `margit: push: admission: denied: the ref policy refuses the push, because "<ref>" <reason>` | Unchanged, nothing written |
| Ref policy check without a decision | `1` | `margit: the push failed` | Unchanged, nothing written (underlying error logged on the pod, not sent to the client) |
| Refused by pre-commit checks | `1` | `margit: push refused: <reason>` | Unchanged, nothing written |
| Invalid hook callback (unknown push ID, second callback for the same push, or bad quarantine path) | `1` | `margit: push refused` | Unchanged, nothing written |
| Hook cannot reach the pod, or ref update lines exceed 8 MiB | `1` | `margit: push refused, pre-receive couldn't reach the server` | Unchanged, nothing written |
| Stale old OID, or CAS conflict without a retry that commits | `1` | `margit: the repository changed, so fetch and push again` | Unchanged by this writer (any uploaded pack or entry stays unreferenced) |
| Push would grow the manifest past 2 MiB (Section 3.3 of Spec 5) | `1` | `margit: the push would grow the repository's manifest past 2 MiB` | Unchanged by this writer (any uploaded pack stays unreferenced) |
| Unknown outcome after CAS | `1` | `margit: the push may have succeeded, so fetch to check` | Uncertain until the client fetches |
| Other failure | `1` | `margit: the push failed` | Unchanged if failure preceded CAS (underlying error logged on the pod, not sent to the client) |

## 8. Concurrency

Concurrent pushes behave differently depending on whether they land on separate pods or on the same pod, and both paths preserve a linear manifest history.

When two pods push to the same repository at the same time, each reconciles its own cache to the current manifest, validates its push independently, uploads its pack and signed entry under fresh ULID keys, and races at the `If-Match` compare-and-swap on `repos/<id>/manifest`.
The object store allows at most one compare-and-swap to succeed.
The winning pod advances the manifest to `seq + 1`, exits 0 from `pre-receive`, and reports success to its client.
The losing pod receives precondition failed, reads the manifest back ([Spec 5, The write-ahead log and commit protocol](05-wal.md)), and finds the winner's entry at `seq + 1`.
If the two pushes touched different refs and the loser's push passes the rechecks of Section 6.1 of Spec 5 on the winner's manifest, the loser commits again on top of it, within that section's bounds.
Otherwise it fails its hook with `margit: the repository changed, so fetch and push again`.
The loser deletes nothing from the bucket (Invariant 4 of [Spec 1, Overview and terminology](01-overview.md)), and its unreferenced pack and entry stay invisible to readers until garbage collection removes them after the retention window ([Spec 3, Bucket layout](03-bucket-layout.md)).

On a single pod, the per-repository reader-writer lock serializes pushes and reconciles while letting fetches run in parallel under the shared lock.
Two pushes arriving at the same pod spool their request bodies concurrently before touching the lock.
The first acquires the exclusive lock, reconciles, runs `git receive-pack` through commit, forgets its cached snapshot, and releases the lock.
The second then acquires the exclusive lock, reconciles to the manifest the first push committed, and checks its old OIDs against that newer snapshot.
Because fetches hold the shared lock for the duration of `git upload-pack`, a long-running clone delays pushes to the same repository on that pod until the clone finishes.

### 8.1. Push slots

A push costs a pod disk for the spooled body, then CPU and memory for `git index-pack`, the object checks, and the bucket uploads.
Each pod therefore runs at most a configured number of pushes at once, and holds the rest in a short queue.
The limit is per pod.
Pods share nothing, and a deployment that needs more pushes adds pods.

Every `POST /<org>/<repo>/git-receive-pack` that passes authorization and the header checks (Section 3) MUST take a push slot before it reads its body, and MUST hold the slot until `git receive-pack` has exited.
The slot covers spooling, reconciliation, `git receive-pack`, and the commit.
The 4-byte probe that Git posts before a large push takes a slot like any other request, so a refused probe means the large body is never sent.
Advertisement requests and fetches take no push slot, and neither does a request refused before this step, so an anonymous client cannot use up the slots.
Fetches take read slots instead (Section 8.3).

Before it waits for a slot, a push MUST first wait for its repository's turn on the pod, and at most one push per repository holds or waits for a slot.
Pushes to one repository on one pod already run one at a time under the exclusive lock.
Without turns, several pushes to one busy repository would hold every slot while all but one of them waited for that lock.
The cost is that a slow upload to a repository delays the next push to the same repository on that pod.

A push MUST wait no longer than 30 seconds in total for its turn and its slot.
After that the pod MUST answer HTTP 429 with `Retry-After: 10` and close the connection without reading the body.
If the pod kept the connection open, it would first have to read the unread body, and a client that had stopped sending would hold the connection.
An HTTP/1.1 pod does not notice a client that disconnects while it waits, because it reads nothing from the connection until the slot is taken, so such a request keeps its place until the wait ends or its body read fails.

Git 2.54 reports a refused push as `error: RPC failed; HTTP 429` followed by `fatal: the remote end hung up unexpectedly`, and exits 1.
It shows neither the response body nor `Retry-After`, and it does not retry the `POST`.
Git's `http.maxRetries` and `http.retryAfter` settings apply only to `GET` requests, which take no slot.
An HTTP 503 would look the same to Git, but a proxy in front of the pods may retry a 503 on another pod.

### 8.2. Stalled clients

A response holds resources while the pod writes it.
A fetch holds a `git upload-pack` process and the repository's shared lock, and the lock keeps pushes to that repository on the pod waiting.
A client that stops reading would hold all of it for as long as its connection stays open.

The pod MUST fail a response on the Git and Storage API listener when one write of up to 64 KiB, or one flush, doesn't complete within 60 seconds.
The pod restarts this deadline before each write, before each 64 KiB of a larger write, and before each flush, so time that git spends building a pack without output doesn't count.
A client that stops reading fails within 60 seconds.
A client that reads slowly can fail too, once the response is larger than the kernel's buffers hold, because on Linux a write blocked on a full send buffer is woken only when about a third of the buffer is free.
Measured on Linux 6.8, a reader must drain 37% of the send buffer within the 60 seconds, which is about 16 KiB per second with the 2.5 MiB buffer a slow reader reached, and about 25 KiB per second with the 4 MiB `tcp_wmem` maximum ([ADR 0069](../adr/0069-slow-readers-under-the-stall-deadline.md)).
When the handler finishes, the pod restarts the deadline once more, so the bytes written after it are bounded too, and the deadline is cleared before the next request on the connection.

When a write of `git upload-pack` or `git receive-pack` output fails, the pod MUST stop the git process at once.
git would notice the closed pipe only at its next write, and `pack-objects` can go a long time without one, holding the repository's lock.
An advertisement is buffered until git exits (Section 5), so its git process is gone before the pod writes anything.

When the pod answers a request without reading its whole body, such as a refused request or a `GET` that carries a body, it MUST NOT wait for more of the body, and closes the connection after the response unless the rest had already arrived.
Reading the rest to reuse the connection would hold it, with no deadline, for a client that stopped sending, and the response would wait behind that read.

The pod MUST close a keep-alive connection that sends no new request for 120 seconds.
It sets no bound on a whole request, because a clone of a large repository over a link above about 25 KiB per second may take hours and still keep moving.

### 8.3. Read slots

A fetch costs a pod CPU and memory for `git upload-pack` and the `git pack-objects` it starts.
Fetches from public repositories need no credentials, so without a bound any client could start as many of those processes as the pod will run.
Each pod therefore runs at most a configured number of read git processes at once, 16 by default, and holds the rest in a short queue.
The Storage API's browse routes ([Spec 13, Storage API](13-storage-api.md), section 8), the routes that register a pull request version (sections 4.5.1 and 14.3 there), the approval route (section 4.6) and the merge route (section 4.7) share the same slots, because they run git against the same cache.

A request MUST take a read slot while it runs `git upload-pack` for `GET /<org>/<repo>/info/refs?service=git-upload-pack` or `POST /<org>/<repo>/git-upload-pack`, and MUST release it when git exits.
A request takes the slot after it holds the repository's shared lock and its copy is reconciled, and it holds no slot while it waits for the lock, reconciles or reads its body.
Requests queued behind one repository's push or cold download would otherwise hold slots that fetches of other repositories could use.
`GET /<org>/<repo>/info/refs?service=git-receive-pack` and `POST /<org>/<repo>/git-receive-pack` MUST NOT take a read slot.
The first is the start of every push, and pushes have their own slots (Section 8.1).

A request MUST wait no longer than 30 seconds for a read slot.
After that the pod MUST answer HTTP 429 with `Retry-After: 10` and close the connection.
While a request waits, it holds the repository's shared lock, so a push to the same repository on the pod waits too.
Git retries a refused `GET` when `http.maxRetries` is set, and fails a refused `POST` with exit 1.

The slots are per pod and shared by every principal.
One principal can fill them, so a busy client can delay other clients' fetches on the same pod by up to the wait.
Per-principal limits are not specified yet (Section 9).

## 9. Not specified yet

The capabilities below sit adjacent to Smart HTTP and are left for later specifications in this series:

- Per-principal limits on fetches and pushes are not specified yet.
  They will be part of quotas.
- Git LFS is not specified yet.
  It will define large-object storage and transfer outside Git packfiles.

## References

This document relies on the BCP 14 requirement keywords, companion specifications in this series, and architecture decision records documenting the local cache and Smart HTTP design.

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- [Spec 1, Overview and terminology](01-overview.md).
- [Spec 3, Bucket layout](03-bucket-layout.md).
- [Spec 4, Data formats](04-formats.md).
- [Spec 5, The write-ahead log and commit protocol](05-wal.md).
- [Spec 6, Names and repository creation](06-names.md).
- [Spec 9, Authentication and authorization](09-auth.md).
- [ADR 0016, Local cache and reconcile](../adr/0016-local-cache.md).
- [ADR 0017, Clone and fetch over Smart HTTP](../adr/0017-clone-and-fetch.md).
- [ADR 0019, Push over Smart HTTP](../adr/0019-push.md).
- [ADR 0030, Push concurrency limit](../adr/0030-push-concurrency-limit.md).
