# 1. Overview and terminology

- Status: draft
- Updated: 2026-12-31

## Abstract

This document introduces the storage model, shared vocabulary, and invariants of margit, a Git server that keeps all durable state in an object store.
Server pods hold no durable state and serve any repository from a local cache built from the bucket.
Every repository change becomes visible through a single conditional write to one manifest object, while packs and write-ahead log entries are written once.
The rules stated here are the assumptions that the remaining specifications in this series depend on.

## 1. Introduction

margit is a Git server whose durable state lives entirely in one object-store bucket, on S3, GCS, or an S3-compatible store that implements conditional writes.
The bucket holds Git packfiles and their indexes, repository manifests, signed write-ahead log entries, organization records, repository name claims, public signing keys, and token revocations.
No database server holds Git state, and no shared filesystem sits between server pods.

A pod keeps bare Git repositories on local disk as a cache.
That cache is derived from the bucket and discarded when the pod starts, because a crash can leave a local repository half written.
When a pod stops or fails, its replacement starts empty and rebuilds any repository it serves from that repository's manifest and packs in the bucket.
Because pods share nothing except the bucket, any pod can serve a fetch or a push for any repository without sticky routing or disk migration.

Object stores do not offer multi-object transactions.
They offer a weaker primitive that is enough to build on, a write that succeeds only if the target object still has the version the writer read.
margit routes every repository mutation through one conditional write to a single object, `repos/<id>/manifest`.
Every other object belonging to a repository is written once under a fresh key, so concurrent writers never collide on pack or log bytes.

## 2. Requirements language

This specification series uses standard normative keywords to separate mandatory rules from explanatory prose.
The key words "MUST", "MUST NOT", "REQUIRED", "SHALL", "SHALL NOT", "SHOULD", "SHOULD NOT", "RECOMMENDED", "NOT RECOMMENDED", "MAY", and "OPTIONAL" in this document are to be interpreted as described in BCP 14 (RFC 2119, RFC 8174) when, and only when, they appear in all capitals, as shown here.

## 3. Terminology

The terms below carry a fixed meaning across all documents in this series.
One term deserves care in a Git specification.
Unless qualified as a Git commit, "commit" in this series means the manifest compare-and-swap that makes a repository change visible.

| Term | Definition |
| --- | --- |
| bucket | An object-store container that holds all durable state for a margit deployment. |
| object | A named sequence of bytes stored in a bucket together with its store-assigned version. |
| key | A non-empty UTF-8 string of at most 1024 bytes that identifies an object within a bucket. |
| version | An opaque string assigned by the object store to a specific revision of an object, such as an ETag on S3 or an object generation on GCS. |
| conditional write | A PUT request that succeeds only if the target object satisfies a version precondition checked atomically by the object store. |
| create-only write | A conditional write that succeeds only if no object currently exists at the target key. |
| compare-and-swap (CAS) | A conditional write that succeeds only if the target object's current version matches the version supplied by the writer. |
| unknown outcome | The classification of a conditional write that may have reached the object store without returning a definitive success or precondition failure, such as on a timeout, a 5xx response, or a dropped connection. |
| repository | A Git repository stored under an immutable repository ID and addressed by clients through an organization and repository name. |
| repository ID (ULID) | An immutable ULID that identifies a repository in bucket keys and local cache paths across renames and transfers. |
| name claim | The `NameClaim` protobuf object at `names/<org>/<repo>` that maps a repository name to a repository ID. |
| organization | A top-level namespace recorded at `orgs/<org>/org` that owns repositories and carries an immutable ULID of its own. |
| manifest | The `Manifest` protobuf object at `repos/<id>/manifest` that holds a repository's current sequence number, refs, default branch, visibility, live pack references, and WAL entry references. |
| snapshot | A decoded manifest paired with the object-store version returned when it was read. |
| sequence number | A monotonically increasing integer in a repository's manifest that advances by one on each WAL commit. |
| entry (WAL entry) | A typed `Entry` protobuf message that records one repository state change, such as a push, repository creation, default-branch change, or visibility change. |
| signed entry | The `SignedEntry` protobuf object at `repos/<id>/wal/<seq>-<ulid>` that wraps the encoded bytes of an entry together with its signatures. |
| writer token | A 16-byte random value generated fresh on every write to a contended protobuf object so repeated content produces a distinct object-store version. |
| pack | A pair of create-only objects sharing one ULID, `repos/<id>/packs/<ulid>.pack` for Git packfile data and `repos/<id>/packs/<ulid>.idx` for its index. |
| commit | The manifest compare-and-swap that atomically advances a repository's sequence number and makes newly uploaded packs, refs, and a signed entry visible. |
| pod | A stateless margit server process that serves Git requests and reconciles its local cache from the bucket. |
| cache | The disposable bare Git repositories that a pod maintains on local disk from the bucket's manifests and packs. |

## 4. The storage model

A repository name is an indirection.
Clients address a repository as `<org>/<repo>`, and the server resolves that name by reading `names/<org>/<repo>` to obtain a `NameClaim` containing an immutable ULID, the repository ID.
All repository data lives under `repos/<id>/`, so renaming a repository or transferring it between organizations changes small name objects and copies no packs or log entries.
The complete key hierarchy is defined in [Spec 3, Bucket layout](03-bucket-layout.md).

```mermaid
flowchart LR
    req["#lt;org#gt;/#lt;repo#gt;"]
    claim["names/#lt;org#gt;/#lt;repo#gt; (NameClaim)"]
    manifest["repos/#lt;id#gt;/manifest (Manifest)"]
    wal["repos/#lt;id#gt;/wal/#lt;seq#gt;-#lt;ulid#gt; (SignedEntry)"]
    pack["repos/#lt;id#gt;/packs/#lt;ulid#gt;.pack"]
    idx["repos/#lt;id#gt;/packs/#lt;ulid#gt;.idx"]

    req --> claim
    claim -->|"repo_id"| manifest
    manifest -->|"entry ref (size, SHA-384)"| wal
    manifest -->|"pack ref (size, SHA-384)"| pack
    manifest -->|"index ref (size, SHA-384)"| idx
```

Inside `repos/<id>/`, `repos/<id>/manifest` is the only mutable object.
Every pack, pack index, and signed WAL entry is written once with a create-only PUT under a key containing a fresh ULID.
We keep every other object write-once because an object store cannot update several keys together.
A writer uploads the new pack data, the new pack index, and the new signed entry first, while the existing manifest still ignores them.
Only after those uploads succeed does the writer issue a compare-and-swap on `repos/<id>/manifest`, advancing the sequence number, updating the refs, and appending references to the new pack and entry.

If the compare-and-swap succeeds, the entire change becomes visible at once.
If it fails because another writer moved the manifest first, the new uploads remain unreferenced and invisible to readers.
If the reply is lost to a timeout or a dropped connection, the writer cannot tell whether its compare-and-swap landed until it reads the manifest back and looks for its own entry key, as specified in [Spec 5, The write-ahead log and commit protocol](05-wal.md).
Because S3 ETags repeat when content repeats, `Manifest`, `NameClaim`, `Organization`, `KeySet`, `SignerKeys`, `SSHLoginKeys`, and `Revocations` each carry a fresh 16-byte random `writer_token` on every write.

A reader reverses the path.
It reads `repos/<id>/manifest`, downloads any referenced pack it lacks locally, checks the pack's byte size and SHA-384 digest, and rewrites `packed-refs` and `HEAD` in its local bare repository before running Git.

## 5. Invariants

The remaining specifications in this series assume the eleven storage invariants below.
Each rule prevents a specific data-loss, corruption, or lost-update failure on an object store that provides single-object conditional writes and nothing stronger.
An implementation MUST preserve all eleven invariants and MUST NOT weaken any of them to simplify error recovery or testing.

1. Keys for write-once objects MUST NOT be reused or overwritten.
   Every pack, pack index, and signed WAL entry receives a fresh ULID in its key and is uploaded with a create-only write, so a delayed request or a local cache can never observe two different payloads under one key.
   The startup probe objects at `probe/<hex>` are the only non-contended objects that are ever overwritten, and each pod start chooses new random 128-bit keys for them ([Spec 2, The object store contract](02-object-store.md)).

1. Every mutation of a contended object MUST be a conditional write.
   Writers MUST create `repos/<id>/manifest`, `names/<org>/<repo>`, `orgs/<org>/org`, `auth/signing-keys`, `auth/accounts`, `auth/signer-keys`, `auth/ssh-login-keys`, and `auth/revocations` with create-only writes, MUST update mutable contended objects with compare-and-swap (`If-Match` on S3, `ifGenerationMatch` on GCS), and MUST disable SDK retries on every PUT.
   Checking a version in one request and issuing an unconditional write in another lets a concurrent writer's update disappear without notice, and automatic PUT retries hide whether an ambiguous write landed ([Spec 2, The object store contract](02-object-store.md)).

1. Contended objects MUST NOT be deleted.
   Deleting a manifest, name claim, organization, signing key set, or revocations object allows a concurrent create-only write to recreate the key from scratch, which resets sequence numbers or breaks version history.
   Deleting `auth/revocations` makes every revoked token valid again.
   The one exception is the manifest of an unnamed repository, which garbage collection deletes after the retention window ([Spec 3, Bucket layout](03-bucket-layout.md)).

1. A failed commit MUST NOT delete any object it uploaded.
   When a manifest compare-and-swap returns precondition failed or unknown outcome, the writer leaves its pack, pack index, and signed entry in the bucket.
   Deleting after an unknown outcome can destroy bytes referenced by a manifest that actually won the race, while unreferenced uploads from lost races stay harmless until garbage collection removes them ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).

1. Readers MUST NOT discover packs, WAL entries, or checkpoints by listing the bucket.
   Readers reach every live pack and WAL entry of a repository through `repos/<id>/manifest`.
   Listing `repos/<id>/` would pick up unreferenced uploads from in-flight or failed commits instead of an atomic manifest snapshot.

1. A commit MUST upload objects in dependency order, with the manifest compare-and-swap last.
   A writer uploads the pack data, then the pack index if the push carries objects, then the signed WAL entry, and issues the manifest compare-and-swap only after all of them succeed.
   Because readers follow only keys named in the manifest, this order means every referenced object already exists when the new manifest becomes visible ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).

1. A push MUST NOT be acknowledged to the client before its commit succeeds.
   The server permits a push to succeed only after the manifest compare-and-swap returns success, or after a read-back following an ambiguous result confirms that the manifest lists this writer's own entry key.
   Acknowledging earlier would report Git commits as durable while they still exist only in a disposable pod or as unreferenced objects ([Spec 8, Git over HTTP](08-git-http.md)).

1. Every object reference MUST carry the target object's byte size and SHA-384 digest, and readers MUST verify both before using the bytes.
   Each `ObjectRef` in a manifest records the expected size and SHA-384 hash of its pack, pack index, or signed entry.
   Verifying both stops truncated transfers or corrupted objects from entering a pod's local cache or a WAL consumer ([Spec 4, Data formats](04-formats.md)).

1. Readers MUST verify a signed entry's signatures and key binding before trusting its body.
   Because `repos/<id>/manifest` is unsigned, a reader of a `SignedEntry` MUST verify both required signatures (`ML-DSA-87` and `ECDSA-P384-SHA384`) against trusted key IDs and MUST check that the decoded entry's `repo_id` and `seq` match the key the manifest supplied.
   This check prevents an altered manifest from substituting a valid signed entry taken from another repository or another sequence number ([Spec 7, Signatures](07-signatures.md)).

1. Contended protobuf formats MUST carry a schema version, readers MUST refuse unknown schema versions, and new features MUST add types without modifying existing ones.
    `Manifest`, `NameClaim`, `Organization`, `KeySet`, and `Revocations` carry `schema_version` (5 for a `Manifest` of a repository that has had an automatic version, 4 for any other one with `ref_policy`, 3 for any other one with only `review`, 2 for any other `Manifest`, and 1 for the others), and writers MUST preserve unknown protobuf fields when rewriting a message so an older pod does not drop fields added by a newer release.
    Refusing an unknown schema version fails closed on incompatible layouts, while typed WAL `Entry` bodies allow consumers to skip entry types they do not recognize ([Spec 4, Data formats](04-formats.md)).

1. A pod MUST run the conditional-write startup probe and MUST refuse to start if the probe fails.
    Because some S3-compatible stores misimplement or ignore `If-Match` or create-only headers, each pod verifies conditional writes and reads, and a small race between concurrent writers, against fresh `probe/<hex>` keys before serving requests ([Spec 2, The object store contract](02-object-store.md)).

## 6. The series

This specification is divided into fourteen documents, ordered from the object-store primitive up to the Git HTTP protocol, the authentication and authorization that guard it, the webhooks that follow a push, the audit log, what a pod reports to its operator, the API that manages organizations and repositories, and the API of the optional forge.
The first thirteen build on the vocabulary and invariants defined here, and each specifies one layer of the storage protocol.
The last one is a client of storage and keeps its records in a database of its own.

| Document | Scope |
| --- | --- |
| [Spec 1, Overview and terminology](01-overview.md) | Storage model, shared vocabulary, and invariants that every other specification relies on. |
| [Spec 2, The object store contract](02-object-store.md) | Conditional-write semantics, outcome classification, S3 and GCS mappings, and the startup probe. |
| [Spec 3, Bucket layout](03-bucket-layout.md) | Object key hierarchy, ID validation rules, and write modes for every key in the bucket. |
| [Spec 4, Data formats](04-formats.md) | Protobuf schemas in `margit.v1`, schema versioning, unknown-field preservation, and reference integrity rules. |
| [Spec 5, The write-ahead log and commit protocol](05-wal.md) | Upload order, manifest CAS, timeout bounds, and read-back resolution for conflicts and unknown outcomes. |
| [Spec 6, Names and repository creation](06-names.md) | Organizations, repository creation, create-only name claims with read-back, and default-branch updates. |
| [Spec 7, Signatures](07-signatures.md) | Hybrid `ML-DSA-87` and `ECDSA-P384-SHA384` entry signatures, key IDs, `auth/signing-keys`, verification, and rotation. |
| [Spec 8, Git over HTTP](08-git-http.md) | Smart HTTP endpoints, stateless `git upload-pack` and `git receive-pack`, local cache reconciliation, and push hooks. |
| [Spec 9, Authentication and authorization](09-auth.md) | Access tokens, token revocations, OIDC login, principal resolution, repository read and write checks, and admission. |
| [Spec 10, Webhooks](10-webhooks.md) | Push events for Tekton and Flux receivers, event IDs, payload, signature headers, at-least-once delivery, cursors, and retries. |
| [Spec 11, Audit log](11-audit-log.md) | Actors in WAL entries, signed host-level audit events under `audit/<ulid>`, and what the log can and cannot prove. |
| [Spec 12, Operations](12-operations.md) | The admin listener, liveness and readiness probes, and the Prometheus metrics with their labels. |
| [Spec 13, Storage API](13-storage-api.md) | Paths, JSON encoding, errors, pagination, the per-route authorization check, and the organization and repository endpoints. |
| [Spec 14, Forge API](14-forge-api.md) | Opening, listing, reading, refreshing and closing pull requests on the forge, their diffs, comments on their versions, finding and assigning reviewers, the checks it makes through storage, and idempotent retries. |

## 7. Not specified yet

This series covers the core storage layer and Git over HTTP as they are settled today.
The capabilities below are planned parts of margit that do not yet have specifications in this series.

- Ref policy is not specified yet, except for the format of a repository's rules ([Spec 4, Data formats](04-formats.md), section 3.6), the routes that read and set them ([Spec 13, Storage API](13-storage-api.md), section 6.3), their check on a push and a merge ([Spec 9, Authentication and authorization](09-auth.md), sections 9.1 and 9.2), the commit of a status check's result ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.9), and the routes that report and list results ([Spec 13, Storage API](13-storage-api.md), section 4.9).
  The rest will define host baseline rules, signature checks, and admission webhooks.
- SSH transport is not specified yet.
  It will define serving `git upload-pack` and `git receive-pack` over SSH through the same push path and hooks as HTTP.
- Git LFS is not specified yet.

## References

This document relies on the BCP 14 requirement keywords and references the companion specifications in this series.

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- [Spec 2, The object store contract](02-object-store.md).
- [Spec 3, Bucket layout](03-bucket-layout.md).
- [Spec 4, Data formats](04-formats.md).
- [Spec 5, The write-ahead log and commit protocol](05-wal.md).
- [Spec 6, Names and repository creation](06-names.md).
- [Spec 7, Signatures](07-signatures.md).
- [Spec 8, Git over HTTP](08-git-http.md).
- [Spec 9, Authentication and authorization](09-auth.md).
- [Spec 10, Webhooks](10-webhooks.md).
- [Spec 11, Audit log](11-audit-log.md).
- [Spec 12, Operations](12-operations.md).
- [Spec 13, Storage API](13-storage-api.md).
- [Spec 14, Forge API](14-forge-api.md).
