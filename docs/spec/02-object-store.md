# 2. The object store contract

- Status: draft
- Updated: 2026-12-23

## Abstract

This specification defines the operations, consistency guarantees, write outcome classifications, and client rules that margit requires from an object store.
It also defines the startup probe that every pod runs before accepting traffic, the conformance tests that validate a backend, and the protocol mapping for Google Cloud Storage.
An operator can use this document to judge whether an object store is safe under margit, and an implementer can use it to build a new backend.

## 1. Introduction

margit uses six object-store operations and depends on a small set of exact semantics.
Most S3-compatible stores implement them, and Google Cloud Storage provides the same guarantees through generation preconditions.
Some stores do not.

When a store misimplements conditional writes, it rarely announces the defect cleanly.
One S3-compatible store compares entity tags strictly and rejects every compare-and-swap when quotation marks do not match.
Alibaba OSS rejects conditional `PutObject` outright.
A worse store accepts `If-Match` or `If-None-Match` headers and ignores them, letting concurrent pushes overwrite each other without an error.
That failure is silent data loss.

This specification states the exact contract between margit and its object store, using the vocabulary and BCP 14 keywords defined in [Spec 1, Overview and terminology](01-overview.md).
The startup probe in Section 6 verifies conditional writes every time a pod starts, with a small race between concurrent writers, and the conformance suite in Section 7 verifies the whole contract before a backend is considered supported.
Design history for this contract is recorded in [ADR 0004](../adr/0004-object-store.md), [ADR 0006](../adr/0006-backend-matrix.md), [ADR 0007](../adr/0007-cas-probe.md), [ADR 0011](../adr/0011-gcs-store.md), and [ADR 0062](../adr/0062-probe-concurrent-writers.md).

## 2. Operations

Every durable read and write in margit passes through six operations.
Unconditional PUT is absent from this contract.
Making every write conditional catches accidental key reuse on write-once objects and guarantees that contended updates check the version they read.

| Operation | S3 HTTP mapping | Primary uses in margit |
| --- | --- | --- |
| GET | `GET /<key>` | Reading manifests, name claims, organizations, signing keys, revocations, leases, cursors, WAL entries, packs, and indexes |
| Conditional GET | `GET /<key>` with `If-None-Match` | Re-reading `auth/signing-keys` and revalidating `auth/revocations` |
| PUT create-only | `PUT /<key>` with `If-None-Match: *` | Writing packs, indexes, WAL entries, name claims, organizations, and the first revision of manifests, leases, and cursors |
| PUT compare-and-swap | `PUT /<key>` with `If-Match` | Advancing `repos/<id>/manifest`, updating `auth/signing-keys`, `auth/accounts` and `auth/revocations`, and rewriting `events/lease` and `events/cursors/<repo-id>` |
| LIST | `GET /?list-type=2` (`ListObjectsV2`) | Enumerating repositories through `names/`, scanning prefixes during GC, and paging through `audit/` |
| DELETE | `DELETE /<key>` | Removing unreferenced objects and old probe objects during GC |

### 2.1. GET

GET reads the object stored at a key and returns its bytes, its exact byte size, and its store-assigned version.
margit uses unconditional GET to load `repos/<id>/manifest`, `names/<org>/<repo>`, `orgs/<org>/org`, `auth/signing-keys`, `auth/accounts`, `auth/revocations`, `events/lease`, `events/cursors/<repo-id>`, signed WAL entries, packs, and pack indexes.

A store MUST return the exact bytes of the latest committed PUT together with that revision's version.
If no object exists at the key, the store MUST return not found.

On GET, a client MUST fail when the reply has no version or no size, and reading the body MUST fail when it ends before or after that size.
A body that ends with its connection looks complete when it is cut short, and a cut protobuf message can still decode.

### 2.2. Conditional GET

Conditional GET reads an object only when its current version differs from a version supplied by the caller, sent on S3 in the `If-None-Match` header.
Today, pods use conditional GET to re-read `auth/signing-keys` when an entry names a trusted key ID the reader has not loaded ([Spec 7, Signatures](07-signatures.md)).
They also use it to revalidate their cached `auth/revocations` when that copy is at least 10 seconds old ([Spec 9, Authentication and authorization](09-auth.md)).
The webhook sweep reads each manifest with a plain GET ([Spec 10, Webhooks](10-webhooks.md)), because a 304 saves only the bytes of a small object and still costs a request.

If the object's current version matches the supplied version, the store MUST return not modified (HTTP 304) with no body.
If the object's current version differs from the supplied version, the store MUST return the current object body, its byte size, and its current version.
If no object exists at the key, the store MUST return not found.

A client MUST NOT return not modified for a GET that it sent without a condition.
The caller would take that answer to mean that its copy is current, and it has none.

### 2.3. PUT create-only

PUT create-only writes an object only when no object exists at the target key, sent on S3 with `If-None-Match: *`.
margit uses create-only writes for every write-once object (packs, pack indexes, and signed WAL entries), for `names/<org>/<repo>` and `orgs/<org>/org`, for the first revision of `repos/<id>/manifest`, `auth/signing-keys`, `auth/accounts`, `auth/revocations`, `events/lease`, and `events/cursors/<repo-id>`, and during the startup probe.
Write-once objects already carry fresh ULIDs in their keys, and we still upload them create-only because the precondition costs no extra round trip and turns accidental key reuse into an immediate failure.

If no object exists at the key, the store MUST store the body and return the new version.
If an object already exists at the key, the store MUST leave the existing object untouched and reject the write with precondition failed.

### 2.4. PUT compare-and-swap

PUT compare-and-swap replaces an object only when its current version equals the version supplied by the writer, sent on S3 in the `If-Match` header.
margit uses compare-and-swap to commit every state transition on `repos/<id>/manifest` ([Spec 5, The write-ahead log and commit protocol](05-wal.md)), to register public keys in `auth/signing-keys` ([Spec 7, Signatures](07-signatures.md)), to replace `auth/accounts` ([Spec 3](03-bucket-layout.md#44-account-directory)), to update `auth/revocations` ([Spec 9, Authentication and authorization](09-auth.md)), and during the startup probe.

If an object exists at the key and its version matches the supplied version, the store MUST replace the object atomically and return the new version.
If the version does not match, or if no object exists at the key, the store MUST leave the bucket unchanged and reject the write with precondition failed.
An `If-Match` write MUST NOT create an object when the target key is absent.

### 2.5. LIST

LIST enumerates objects whose keys start with a given prefix, optionally grouping keys after the prefix up to a delimiter such as `/`, using `ListObjectsV2` on S3.
The webhook sweep lists `names/` to enumerate repositories ([Spec 10, Webhooks](10-webhooks.md)).
Garbage collection also lists prefixes to find unreferenced objects ([Spec 3, Bucket layout](03-bucket-layout.md)).
Organizations are not enumerated by listing.
Readers MUST NOT use LIST to discover packs, WAL entries, or checkpoints ([Spec 1, Overview and terminology](01-overview.md)).

A store MUST return entries in lexicographic key order.
Each object entry MUST carry the key, byte size, version, and `LastModified` timestamp from the store's own clock.
When a delimiter is supplied, keys sharing a substring ending in that delimiter MUST be grouped into a single common-prefix entry, so listing `names/<org>/` with delimiter `/` returns entries under that organization and groups any deeper keys by prefix.
When a listing spans multiple pages, the client MUST follow continuation tokens transparently until all matching entries have been yielded.
Garbage collection deletes a repository that no listed claim names, so a listing that ends early is worse than one that fails.
A client MUST fail a listing when a reply says that more entries follow but carries no continuation token, when it repeats the token of the request, when an S3 reply has no `IsTruncated`, when a GCS reply's `kind` isn't `storage#objects`, or when an object entry has no `LastModified`.
On S3, an empty or HTML body with status 200 decodes as a reply without `IsTruncated`, and on GCS, `{}` decodes as a reply without a `kind`.
Without the time, garbage collection would take an object that a writer is about to commit for an old one.

A listing without a delimiter MAY start after a given key, so a reader that pages through a long prefix, such as the audit log, doesn't list what it has already seen ([Spec 11, Audit log](11-audit-log.md)).
It then MUST return only keys that sort after that key, whether or not the key exists, on every page.
On S3 the start key is `StartAfter`.

### 2.6. DELETE

DELETE unconditionally removes the object at a given key.
Only garbage collection calls DELETE, after objects become unreferenced and pass the retention window ([Spec 3, Bucket layout](03-bucket-layout.md)).
Contended objects are never deleted, apart from the manifest of an unnamed repository ([Spec 1, Overview and terminology](01-overview.md)).

Deleting a key that does not exist MUST succeed, so a retried delete after a network drop is safe.
margit does not require conditional deletes (`If-Match` on `DeleteObject`), because not every S3-compatible store implements them and contended objects are mutated in place rather than deleted.

## 3. Required semantics

Accepting the six operations above is not enough on its own.
A store MUST also satisfy five behavioral guarantees, because margit's commit protocol and cache reconciliation break silently if any of them is weakened.

### 3.1. Strong read-after-write consistency

Once a conditional PUT returns success with version `v`, any subsequent GET or conditional GET for that key from any pod MUST observe version `v` or a later write.
It MUST NOT observe an older version or not found.

Two paths fail without strong read-after-write consistency.
First, a fetch that arrives right after a push commits reads `repos/<id>/manifest` and immediately downloads the packs referenced by it, so a stale manifest or a missing pack breaks the fetch or hides committed refs.
Second, a writer resolving an unknown outcome reads `repos/<id>/manifest` back immediately after its compare-and-swap ([Spec 5, The write-ahead log and commit protocol](05-wal.md)), and a stale read would cause it to misclassify a landed commit.

### 3.2. Strong list-after-write consistency

Once a PUT creates a key, any subsequent LIST covering that prefix MUST include the key.
Once a DELETE removes a key, any subsequent LIST MUST omit it.

The webhook sweep depends on observing newly created `names/<org>/<repo>` objects without delay, or a new repository's first pushes wait for a later sweep.
Garbage collection relies on accurate prefix listings when it compares bucket keys with live manifests, and judges object age from the store's `LastModified` because pod clocks drift.

### 3.3. Atomic conditional writes

A store MUST evaluate a PUT precondition and apply the write as one atomic step.
When `N` concurrent writers send `If-Match` writes against the same key and the same version `v`, at most one writer MUST succeed, and every other writer whose request the store evaluates MUST receive precondition failed.
When `N` concurrent writers send create-only writes against the same absent key, at most one writer MUST succeed, and every other writer whose request the store evaluates MUST receive precondition failed.

A store MAY refuse a write without evaluating its precondition because the key is written too often.
Google Cloud Storage does this with HTTP 429 ([Appendix A.4](#a4-write-rate-per-object)).
The writer then has an unknown outcome and reads the object back, as after any other failure.

Manifest compare-and-swap is the single serialization point for a repository, and create-only name claims are the serialization point for repository creation ([Spec 6, Names and repository creation](06-names.md)).
If two concurrent `If-Match` writers both succeed on the same manifest version, the second silently overwrites the first's ref updates, pack references, and WAL entry reference while both clients receive a success reply.

### 3.4. Opaque versions

A store MUST assign a non-empty version string to every stored object and MUST assign a different version when an object is replaced by different bytes of the same length.
Clients MUST treat versions as opaque strings and pass them back verbatim in `If-Match` and `If-None-Match`.
A client MUST NOT parse a version, strip quotation marks from an S3 ETag, or invent versions, except for the synthetic version sent in step 1 of the startup probe and the GCS generation that Appendix A.2 parses.

Some S3-compatible stores compare entity tags strictly, including surrounding quotes, so altering a returned ETag causes every compare-and-swap to fail.
On S3, ETags are derived from object content and repeat when the same bytes are written again.
This contract does not require a store to generate unique versions for repeated content.
Instead, margit writes a fresh 16-byte random `writer_token` into every `Manifest`, `NameClaim`, `Organization`, `KeySet`, and `Revocations` ([Spec 4, Data formats](04-formats.md)), so even a logical transition from state A to state B and back to state A produces distinct bytes and distinct versions.

### 3.5. Conditional GET on a stale version

When a client sends GET with `If-None-Match` carrying a version older than the object's current version, the store MUST return the current object body, size, and version.
It MUST NOT return not modified or an error.

Pods rely on this behavior to re-read `auth/signing-keys` when an entry arrives signed by a trusted key ID the reader has not loaded ([Spec 7, Signatures](07-signatures.md)).
They also rely on it to revalidate `auth/revocations` ([Spec 9, Authentication and authorization](09-auth.md)).

## 4. Outcomes of a write

Every conditional PUT that passes client-side validation ends in one of three outcomes.
Treating all write errors as equivalent causes data loss, because a dropped reply and a rejected precondition mean different things, and a rejected precondition does not by itself prove that the write failed.

The three write outcomes are:

- Success with a new version, meaning the store committed the write and returned the new version.
- Precondition failed, meaning the store rejected the `If-None-Match: *` or `If-Match` condition.
- Unknown outcome, meaning the request may have reached the store and the client cannot determine whether the write took effect.

An invalid key or a missing or invalid condition is caught before anything leaves the client, and is a definite local failure rather than a write outcome.
A body whose length does not match the declared size is also caught before sending any request, but is reported as unknown outcome.

| Store response or transport condition (S3) | Classified outcome |
| --- | --- |
| HTTP 200 with the returned ETag | Success with new version |
| HTTP 200 without an ETag | Unknown outcome |
| HTTP 412 (`PreconditionFailed`) | Precondition failed |
| HTTP 409 (`ConditionalRequestConflict`) | Precondition failed |
| S3 error code `NoSuchKey` on an `If-Match` PUT | Precondition failed |
| HTTP 404 with `NoSuchBucket` or any other 4xx response | Unknown outcome |
| Any HTTP 5xx response | Unknown outcome |
| Timeout, dropped connection, or canceled request after send | Unknown outcome |
| Body size mismatch (caught before send) | Unknown outcome |
| Invalid key or invalid condition | Refused locally before send |

S3 returns HTTP 409 (`ConditionalRequestConflict`) when concurrent conditional writes collide on one key, so clients classify 409 alongside 412.
On an `If-Match` PUT against an absent key, S3 returns `NoSuchKey`, which is also precondition failed.
Every other error after the request may have been sent, including 5xx responses, timeouts, dropped connections, and other 4xx responses, MUST be classified as unknown outcome.

### 4.1. Why a 412 does not mean you lost

A precondition failure looks definitive, and it is not.
Suppose a writer sends a manifest compare-and-swap that succeeds at the store, and the HTTP 200 response drops on the wire.
If an SDK, proxy, or gateway retries that PUT automatically, the second attempt arrives against the object that the first attempt already updated.
The store compares the writer's old `If-Match` version against the writer's own committed revision and answers with HTTP 412.

If the caller treats that 412 as proof that another writer won, it reports a failed push to a client whose commits are already live in the bucket.
Worse, if the caller deletes the pack and signed entry it uploaded, it destroys bytes referenced by the live manifest and corrupts the repository for every later reader.
This bug occurred in a prior WAL-on-S3 Git server.

Two rules eliminate the failure.
First, clients MUST NOT retry conditional writes automatically, so the client itself never turns a lost reply into a 412.
Second, because an intervening proxy or load balancer can still replay a request, callers MUST resolve both precondition failed and unknown outcome on contended objects by reading the object back and checking for their own write ([Spec 5, The write-ahead log and commit protocol](05-wal.md), [Spec 6, Names and repository creation](06-names.md)).

### 4.2. Handling unknown outcome

When a conditional PUT returns unknown outcome, the caller MUST NOT assume the write failed and MUST NOT assume it succeeded.
On a contended object, the caller reads the object back from the store and looks for its own unique identifier, such as its entry key in `Manifest.entries` or its immutable ULID in `NameClaim` or `Organization`.
If read-back cannot settle the outcome before the operation's deadline, the caller MUST propagate unknown outcome to its caller rather than guessing.

A caller MUST NOT delete any uploaded pack, pack index, or signed WAL entry after either precondition failed or unknown outcome ([Spec 1, Overview and terminology](01-overview.md)).
Orphaned uploads from a lost race sit harmlessly in the bucket until garbage collection removes them, whereas deleting an upload after a write that actually won destroys live repository data.

## 5. Client requirements

A conformant object store can still lose data if the client talking to it retries behind the caller's back, misreads HTTP status codes, or sends incompatible upload headers.
Every object-store client implementation MUST satisfy the five rules below.

### 5.1. No automatic retries on PUT

A client MUST disable SDK and transport retries for every PUT request.
Each PUT operation MUST transmit at most one request on the wire.
Retrying a PUT automatically hides lost replies behind 412 responses and bypasses the caller's commit timeout and read-back logic.
A caller MAY resend the identical conditional write only after a read-back shows the object is still at the old version or still absent.
That is a decision, not an automatic retry.

GET, conditional GET, LIST, and DELETE are reads or idempotent deletes, so a client MAY retry them on transient failures such as HTTP 429, HTTP 5xx, or connection errors.

A client MUST NOT turn a redirected PUT into a GET, because the reply to the GET would look like a finished write.

### 5.2. Classify S3 errors by error code

On S3, a client MUST classify errors by the S3 error code rather than by a bare HTTP 404 status.
Both a missing object (`NoSuchKey`) and a missing bucket (`NoSuchBucket`) return HTTP 404.
Treating a bare 404 on an `If-Match` PUT as precondition failed disguises a missing bucket as a write conflict, and treating a bare 404 on GET as not found disguises it as a missing object.

An S3 client MUST map HTTP 412, HTTP 409, and S3 error code `NoSuchKey` on an `If-Match` PUT to precondition failed.
On GET and conditional GET, it MUST map `NoSuchKey` to not found, and on conditional GET, it MUST map HTTP 304 to not modified.

### 5.3. Request checksums only when required

An S3 client MUST send request checksums only when an operation requires them.
Newer SDK defaults send `aws-chunked` uploads with trailing checksums, which break some S3-compatible stores.
Every referenced pack, pack index, and signed WAL entry is already verified end to end by its byte size and SHA-384 digest in `ObjectRef` ([Spec 4, Data formats](04-formats.md)).

### 5.4. Key validation

A client MUST validate every key before sending a request.
A key MUST be non-empty, MUST be valid UTF-8, and MUST be at most 1024 bytes long.
A GCS client MUST also reject `.` and `..`, which Google Cloud Storage forbids as object names.
A key that fails validation MUST be rejected locally without sending a request.

### 5.5. Known body length and mandatory conditions

A client MUST require the exact byte length of every PUT body to be known in advance, MUST NOT send the request if the body length does not match the declared size, and MUST report that mismatch as unknown outcome.
Knowing the length up front lets the client set an exact `Content-Length` without chunked upload framing and aligns the uploaded bytes with the size stored in `ObjectRef` ([Spec 4, Data formats](04-formats.md)).

Every PUT MUST specify either create-only or `If-Match` with a non-empty version.
A client MUST reject a missing condition or an `If-Match` condition with an empty version before sending any request.

## 6. The startup probe

The conformance suite tests backends known at build time, while an operator can point a pod at any S3 endpoint, proxy, or gateway.
If that store silently ignores conditional headers or rejects the client's ETag quoting, the pod would accept traffic and corrupt repositories on the first concurrent push.
Every pod MUST therefore run the startup probe against its configured bucket before accepting connections or reporting ready, and MUST refuse to start (exiting non-zero) if the probe fails ([Spec 1, Overview and terminology](01-overview.md)).

### 6.1. Key, payloads, and limits

On every start, the pod MUST generate a fresh key `probe/<hex>`, where `<hex>` is 32 lowercase hexadecimal characters encoding 128 random bits ([Spec 3, Bucket layout](03-bucket-layout.md)).
A fresh key per start prevents pods starting together from colliding on one key and avoids reusing keys across restarts.
Nothing sorts probe keys, so the suffix is random hex rather than a ULID.

Steps 1 to 8 use four payloads, bodies A, B, C, and D, that MUST have equal byte length and different content.
Equal-length bodies expose a store that derives object versions from size alone.

The probe MUST enforce an overall deadline of 30 seconds across all eleven steps.
The probe MUST NOT retry a write, including one that returns unknown outcome.
A `GET` changes nothing in the store, so a client's ordinary read retries MAY repeat one.
Clients classify permanent 4xx rejections as unknown outcome alongside transient faults, so retrying cannot separate a brief outage from an unsupported store.
When a transient store outage fails the probe, the pod exits, the orchestrator restarts it with backoff, and the next start probes fresh keys.

The probe MUST NOT delete a `probe/<hex>` object.
Step 4 overwrites the object of steps 1 to 8, and each race in step 9 overwrites its own.
No other object outside the contended ones ([Spec 3, Bucket layout](03-bucket-layout.md)) is ever overwritten.
Garbage collection deletes old `probe/` objects after the retention window using the store's `LastModified` timestamp.

### 6.2. Probe steps

The pod MUST run the eleven steps below strictly in order and stop at the first failure.
In every step but 9, any result other than the expected outcome, including an unexpected unknown outcome, fails the probe.

| Step | Request | Expected result | Failure caught |
| --- | --- | --- | --- |
| 1 | PUT `If-Match` with a made-up version, body A | Precondition failed | Store ignores `If-Match` on a missing key or creates the object |
| 2 | PUT create-only, body A | Success, non-empty version `vA` | Step 1 created the key anyway, or store rejects create-only PUT |
| 3 | PUT create-only, body B | Precondition failed | Store ignores `If-None-Match: *` and overwrites existing objects |
| 4 | PUT `If-Match` with `vA`, body C | Success, non-empty version `vC` different from `vA` | Strict ETag quoting mismatch, broken `If-Match`, or version derived from size |
| 5 | PUT `If-Match` with `vA`, body D | Precondition failed | Store ignores `If-Match` on existing objects or accepts stale versions |
| 6 | GET (unconditional) | Body C and version `vC` | Read-after-write lag, or rejected writes in step 3 or step 5 modified the object |
| 7 | GET `If-None-Match` with `vC` | Not modified | Store ignores `If-None-Match` on GET |
| 8 | GET `If-None-Match` with `vA` | Body C and version `vC` | Conditional GET on a stale version fails to return the current object |
| 9 | Three races of four concurrent `If-Match` PUTs (Section 6.3) | One winner in each race, whose write is read back | Store checks the condition and writes in separate steps, or drops a write it acknowledged |
| 10 | PUT `If-Match` with `vC` on a fresh key, body A | Precondition failed | As step 1, on a store whose client sends no request in step 1 |
| 11 | GET of the key of step 10 | Not found | Store refuses the write of step 10 and creates the object |

Step 4 MUST send `vA` verbatim as returned by step 2, which catches stores that compare entity tags strictly when a client alters quoting.
Step 10 MUST use a fresh key and send `vC` as step 4 returned it, so that a client which refuses a malformed version locally still sends the request.
The GCS client refuses the made-up version of step 1 locally, because it isn't a generation ([ADR 0063](../adr/0063-missing-buckets-and-probe-gaps.md)).

Because bodies A and C have identical byte length, step 4 also catches stores whose version changes only when the object length changes.

```mermaid
sequenceDiagram
    participant Pod
    participant Store
    Pod->>Store: 1. PUT If-Match fake, body A
    Store-->>Pod: precondition failed
    Pod->>Store: 2. PUT create-only, body A
    Store-->>Pod: ok, version vA
    Pod->>Store: 3. PUT create-only, body B
    Store-->>Pod: precondition failed
    Pod->>Store: 4. PUT If-Match vA, body C
    Store-->>Pod: ok, version vC
    Pod->>Store: 5. PUT If-Match vA, body D
    Store-->>Pod: precondition failed
    Pod->>Store: 6. GET
    Store-->>Pod: body C, version vC
    Pod->>Store: 7. GET If-None-Match vC
    Store-->>Pod: not modified
    Pod->>Store: 8. GET If-None-Match vA
    Store-->>Pod: body C, version vC
    Pod->>Store: 9. Three races of four PUT If-Match
    Store-->>Pod: one winner in each race
    Pod->>Store: 10. PUT If-Match vC on a fresh key, body A
    Store-->>Pod: precondition failed
    Pod->>Store: 11. GET the key of step 10
    Store-->>Pod: not found
```

### 6.3. Concurrent writers

Steps 1 to 8 send one request at a time, and a store can pass them all and still let concurrent writers overwrite each other.
Ceph RGW does that on a bucket with versioning ([#543](https://github.com/KimNorgaard/margit/issues/543)).
Step 9 therefore lets writers race.

The pod MUST run three races in parallel after step 8, each on a fresh `probe/<hex>` key of its own.
In each race it creates the object with a create-only PUT, and then sends four concurrent `If-Match` PUTs with the version that the create returned.
The five bodies of a race MUST have equal byte length and different content.
If a writer repeated the created body on a store that derives versions from content, the created version would come back, and a second writer would rightly succeed.

When a race has one winner, the pod MUST then read the object and fail the race unless it holds the winner's body and version.
Otherwise a store that acknowledges a write and drops it would pass.

| Result of a race | Probe |
| --- | --- |
| One PUT succeeds, at least one returns precondition failed, and the object is the winner's | Passes |
| Two or more PUTs succeed | Fails, because the store would lose pushes |
| Anything else, including a failed create | Fails |

The pod MUST fail the probe unless every race passes.
The two remaining writers of a race that passes may get any result but success.
Google Cloud Storage answers some of them with HTTP 429, which a client classifies as unknown outcome.
A pod MUST also fail the probe when its deadline passes during step 9, because a writer that the deadline cut off doesn't show that the store refused it.

The race is small because some stores run writers to one key one after the other.
SeaweedFS takes about a second for each on a bucket with versioning, so 32 writers would use up the 30 seconds.
A store that isn't atomic can still pass by chance, so the conformance suite races 32 writers before a backend is considered supported.
The probe also says nothing about a bucket whose versioning is turned on after the pod started.
[ADR 0062](../adr/0062-probe-concurrent-writers.md) records the measurements.

## 7. Conformance testing

Passing the startup probe is required at boot, and it is not sufficient to declare an object store conformant.
A store and its client implementation are conformant with this contract only when they pass the startup probe, the shared conformance test suite, and the client's fault-injection tests.
A backend that fails these tests is not supported by margit.

### 7.1. Required conformance checks

A conformance suite for this contract MUST verify every operation, validation rule, and concurrency guarantee below:

- Create-only PUT succeeds on an absent key and returns precondition failed on an existing key.
- `If-Match` PUT succeeds with the current version and returns a new version, returns precondition failed with a stale version, and returns precondition failed on a missing key without creating it.
- Client-side validation rejects a missing condition, an `If-Match` with an empty version, and an invalid key locally before sending a request, and reports a body shorter than the declared size as unknown outcome without sending a request.
- Read-after-write GET returns the newly written body and version immediately, and GET on a missing key returns not found.
- Conditional GET returns not modified when given the current version and returns the full object and current version when given a stale version.
- Concurrent `If-Match` atomicity launches 32 writers racing against one key and one initial version, and verifies that exactly one writer succeeds and the other 31 fail with precondition failed.
- Concurrent create-only atomicity launches 32 writers racing to create one absent key, and verifies that exactly one writer succeeds and the other 31 fail with precondition failed.
- LIST returns keys in lexicographic order, applies prefix filtering and delimiter grouping into common prefixes, pages across multi-page results, and starts after a given key.
- DELETE removes an existing key and succeeds without error on a missing key.
- PUT and GET transfer empty bodies and multi-megabyte bodies accurately.

In addition to the shared conformance suite, each client implementation MUST pass its own fault-injection tests confirming that a PUT sends a single request without retrying, classifies an injected HTTP 412 as precondition failed, and classifies a lost reply or HTTP 5xx after the store applied the write as unknown outcome.

### 7.2. Tested backends

The conformance suite is currently tested against four servers:

- `versitygw`, an S3 gateway over a local filesystem used for routine end-to-end runs.
- `SeaweedFS`, a distributed S3-compatible store tested on storage changes.
- `RustFS`, a distributed S3-compatible store tested on storage changes.
- `fake-gcs-server`, an in-memory emulator of the Google Cloud Storage JSON API that checks `ifGenerationMatch` under the same lock as the upload.

Testing distributed stores alongside `versitygw` catches protocol differences that a single-node gateway never triggers.
In particular, `versitygw` never emits S3's HTTP 409 status on concurrent conditional writes.

`versitygw`'s posix backend replaces an object by renaming a temporary file over it, and it answers LIST by reading the directory.
POSIX leaves it unspecified whether `readdir` returns a name that a rename replaces while the directory is being read.
On btrfs a LIST can therefore miss a key while it is being overwritten, which breaks Section 3.2.
We measured this on Linux 6.8 with one key overwritten 20,000 times and two threads reading the directory.
On btrfs, 18% of the reads missed the key, and none did on overlayfs over ext4 or on tmpfs.
XFS is untested.
In that setup the conformance test `ConcurrentReaders` fails intermittently on btrfs, so run `versitygw` with its directory on ext4 or tmpfs.

The suite also runs on a bucket with versioning, where versitygw, SeaweedFS and RustFS pass.
fake-gcs-server runs only without it.

Ceph RGW is not part of automated runs.
We ran the suite by hand against version 20.2.5 on one node with an in-memory OSD on 2026-12-17.
It passed on a bucket without versioning.
With versioning or object lock it failed every test with concurrent conditional writes, and up to 32 of 32 writers succeeded where one may ([#543](https://github.com/KimNorgaard/margit/issues/543)).
A versioned bucket on Ceph RGW therefore doesn't satisfy this contract.
Step 9 of the startup probe failed there in 20 of 20 runs with versioning and 5 of 5 with object lock.

A bucket with a default object lock retention can require a checksum on every PUT, which Section 5.3 doesn't send.
versitygw does, so no PUT succeeds there ([#544](https://github.com/KimNorgaard/margit/issues/544)).
We don't support such a bucket, with or without a checksum.
Its retention would keep every version of each lease and manifest, and every object that garbage collection deletes, until the retention ends.

Real AWS S3 is the reference for S3 conditional-write semantics and is not yet included in automated conformance runs.
Real Google Cloud Storage is not part of automated runs either.
We ran the suite, the startup probe and a lost-reply test by hand against a bucket in `us-central1` on 2026-12-15.
The probe and the lost-reply test passed, and so did every conformance test except two that write one key faster than Google Cloud Storage allows.
Those two passed when the test client sent each throttled write again.

## Appendix A. Google Cloud Storage mapping

Google Cloud Storage satisfies this contract through its JSON API (`https://storage.googleapis.com` in production), using object generations as versions.
Speaking the JSON API with OAuth 2.0 credentials (scope `https://www.googleapis.com/auth/devstorage.read_write`, covering Application Default Credentials and Workload Identity on GKE) avoids S3 HMAC keys and sends `ifGenerationMatch` preconditions directly.

### A.1. Request mapping

| Operation | GCS JSON API request | Result mapping |
| --- | --- | --- |
| GET | `GET /storage/v1/b/<bucket>/o/<name>?alt=media` | Version from `x-goog-generation`, HTTP 404 is not found, except for a missing bucket |
| Conditional GET | `GET /storage/v1/b/<bucket>/o/<name>?alt=media&ifGenerationNotMatch=<v>` | Version from `x-goog-generation`, HTTP 304 is not modified, HTTP 404 is not found, except for a missing bucket |
| PUT create-only | `POST /upload/storage/v1/b/<bucket>/o?uploadType=media&name=<name>&ifGenerationMatch=0` | New version from JSON `generation` field |
| PUT compare-and-swap | `POST /upload/storage/v1/b/<bucket>/o?uploadType=media&name=<name>&ifGenerationMatch=<v>` | New version from JSON `generation` field |
| LIST | `GET /storage/v1/b/<bucket>/o?prefix=<p>&delimiter=<d>&startOffset=<k>&pageToken=<t>` | `LastModified` from `updated`, common prefixes from `prefixes`. `startOffset` includes the key itself, so the client skips a key equal to the start key |
| DELETE | `DELETE /storage/v1/b/<bucket>/o/<name>` | HTTP 404 is success, except for a missing bucket |

Object names in URL path segments MUST be percent-escaped so `/` and other reserved characters remain part of the `<name>` segment.
Every query parameter value, including `name`, `prefix`, `delimiter`, and `pageToken`, MUST be query-encoded so characters such as `+`, `&`, and `=` in a key cannot change the request.
GCS rejects `.` and `..` as object names, so a GCS client MUST reject both locally before sending a request.

### A.2. Generation preconditions

GCS object generations are positive 64-bit integers in canonical decimal form (no sign, no leading zeros) and never repeat for a key, which is stricter than S3 ETags.
Because `ifGenerationMatch=0` means create-only on GCS, forwarding an unvalidated version in `If-Match` can turn a compare-and-swap into a create-only write.

A GCS client MUST check that any version passed to `If-Match` is a positive 64-bit integer in canonical decimal form (no sign, no leading zeros).
When it is not (for example, `"0"` or the made-up string in step 1 of the startup probe), the client MUST return precondition failed without sending a request, because no stored object can hold that generation.
On conditional GET, if the supplied version is not a positive 64-bit integer in canonical decimal form, the client MUST omit `ifGenerationNotMatch` and fetch the object, because the object's generation cannot equal it.

On conditional GET, a GCS client SHOULD also compare the response's `x-goog-generation` header against the requested version and return not modified when they are equal.
That check protects against test emulators that ignore `ifGenerationNotMatch` on reads and remains correct against real GCS.

### A.3. Uploads, errors, and retries

PUT operations use single-request media uploads (`uploadType=media`) with `Content-Length` set to the declared body size.
Single-request uploads are not resumable, so a failed pack upload starts over from the beginning.

On GET and DELETE, HTTP 404 with the message `The specified bucket does not exist.` MUST be classified as an error other than not found, because GCS sends the same error reason for a missing bucket and a missing object.

A GCS client MUST NOT retry any PUT request.
On PUT, HTTP 412 MUST be classified as precondition failed.
An HTTP 200 reply whose body lacks a parseable generation, and every other failure (including other 4xx responses, 5xx responses, timeouts, and dropped connections), MUST be classified as unknown outcome.
GET, LIST, and DELETE MAY retry HTTP 429, HTTP 5xx, and connection errors (for example, three retries with exponential backoff starting at 100 ms).

As stated in Section 7.2, this mapping is tested against `fake-gcs-server` on every run and was verified once by hand against real Google Cloud Storage.

### A.4. Write rate per object

Google Cloud Storage documents a limit of [one write per second to the same object name](https://cloud.google.com/storage/quotas), and answers HTTP 429 when a key is written faster.
Every push to a repository replaces the same manifest, so this limit is also a limit on pushes per repository.
Other repositories have their own manifests and are not affected.

The limit is not strict.
We measured one writer that sent compare-and-swap writes to one key for 30 to 45 seconds, and that read the key back and sent the write again after each HTTP 429.

| Offered writes per second | Accepted per second | HTTP 429 replies | Writes |
| --- | --- | --- | --- |
| 1 | 0.99 | 0 | 30 |
| 2 | 1.75 | 7 | 60 |
| 4 | 2.64 | 32 | 120 |

A client classifies HTTP 429 on a PUT as unknown outcome, like every other 4xx response.
`fake-gcs-server` does not throttle, so automated runs never exercise this case.

## References

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- [Spec 1, Overview and terminology](01-overview.md).
- [Spec 3, Bucket layout](03-bucket-layout.md).
- [Spec 4, Data formats](04-formats.md).
- [Spec 5, The write-ahead log and commit protocol](05-wal.md).
- [Spec 6, Names and repository creation](06-names.md).
- [Spec 7, Signatures](07-signatures.md).
- [Spec 9, Authentication and authorization](09-auth.md).
- [ADR 0004, Object store seam](../adr/0004-object-store.md).
- [ADR 0006, Backend matrix on storage pull requests](../adr/0006-backend-matrix.md).
- [ADR 0007, Store CAS probe at startup](../adr/0007-cas-probe.md).
- [ADR 0011, GCS object store](../adr/0011-gcs-store.md).
