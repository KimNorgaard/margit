# 6. Names and repository creation

- Status: draft
- Updated: 2026-12-30

## Abstract

This document specifies how organizations and repositories are named and created in margit, how contended create-only writes resolve lost replies, and how a repository's default branch and `HEAD` are managed.
Repository names resolve through create-only claim objects to immutable ULIDs, and a repository's first write-ahead log entry and manifest are written before its name is claimed.
That ordering guarantees that a crash at any point during creation leaves either no visible name or a complete repository.

## 1. Introduction

Repositories live inside organizations and are addressed by clients as `<org>/<repo>`.
The namespace has two levels and no nesting.
Users do not have personal namespaces, and only a host admin creates organizations ([Spec 13, Storage API](13-storage-api.md), section 5).

A repository name is a pointer to an immutable repository ID, a ULID stored in a `NameClaim` object at `names/<org>/<repo>`.
Every pack, manifest, and write-ahead log entry for that repository lives under `repos/<id>/`, as laid out in [Spec 3, Bucket layout](03-bucket-layout.md).
Because data lives under the ID rather than the name, renaming a repository or transferring it between organizations (Section 8) rewrites small name objects and copies no packs or log entries.

Repositories MUST be created explicitly before clients push to them.
A push to an unknown name is refused with HTTP 404 after authorization ([Spec 8, Git over HTTP](08-git-http.md)), so a typo in a remote URL never creates a repository by accident.
Creating a repository refuses a missing organization rather than creating one on the fly, for the same reason.

A repository exists only while a name claim points to it.
Any server operation that enumerates repositories, such as listing an organization's repositories, MUST list keys under `names/` (for example, prefix `names/<org>/`) and MUST NOT list `repos/`.
Listing `repos/` would expose unnamed prefixes left behind by failed or in-flight creations.
Garbage collection is not such an operation, and it lists `repos/` to find those prefixes ([Spec 3, Bucket layout](03-bucket-layout.md)).

## 2. Name rules

Organization and repository names become segments of bucket keys, so their syntax is checked before any request reaches the object store.
Every name is lowercase ASCII.
Using the lowercase name directly as the bucket key prevents two names from differing only by case and avoids storing a separate display name that would have to stay in step across renames.

A server MUST validate organization names, repository names, and branch names against the rules below before reading or writing the bucket, and MUST refuse any input that fails.

| Name | Pattern | Length | Additional rule |
| --- | --- | --- | --- |
| Organization | `^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$` | 1 to 39 bytes | Lowercase ASCII letters, digits, and hyphens only. Starts and ends with a letter or digit. |
| Repository | `^[a-z0-9][a-z0-9._-]{0,99}$` | 1 to 100 bytes | MUST NOT end in `.git`. |
| Default branch | `refs/heads/<name>` | Valid Git branch ref | `<name>` MUST pass `git check-ref-format --branch`. |

A repository name cannot start with `.`, which rules out `.` and `..` as names and keeps them out of key segments and local cache paths.
A repository name cannot end in `.git` because Git clients may append `.git` when addressing a repository over HTTP.
The organization name `api` is reserved, and a server MUST refuse it.
The Gitea routes of [Spec 13, Storage API](13-storage-api.md#410-gitea-commit-statuses) use `/api/v1/`, where Git over HTTP would serve an organization named `api`.
The other routes under `/-/` need no reserved name because no organization name starts with `-`.

Organization IDs (`Organization.id`) and repository IDs (`NameClaim.repo_id`) are server-generated ULIDs.
Because IDs become parts of bucket keys and local cache paths, readers MUST refuse any `Organization` or `NameClaim` whose ID is empty or is not a valid ULID ([Spec 3, Bucket layout](03-bucket-layout.md)).

## 3. Organizations

An organization is the top-level owner of repositories, stored as a single protobuf `margit.v1.Organization` object at `orgs/<org>/org`.
We store organizations in protobuf rather than JSON so future fields survive a rewrite as unknown fields ([Spec 4, Data formats](04-formats.md)).

| Field | Number | Type | Meaning |
| --- | --- | --- | --- |
| `schema_version` | 1 | `uint32` | Format version, `1` in this specification. Readers MUST refuse `0` or any unknown version. |
| `writer_token` | 2 | `bytes` | 16 random bytes, generated fresh on every write so object-store versions never repeat when future features rewrite the object. |
| `id` | 3 | `string` | Immutable ULID assigned at creation and never changed. Readers MUST refuse an empty string or an invalid ULID. |

An `Organization` object is a contended object and MUST NOT be deleted (Invariant 3 of [Spec 1, Overview and terminology](01-overview.md)).
Because an organization is never deleted, once a reader observes `orgs/<org>/org`, that organization stays present for the lifetime of the bucket.
Writers that decode, modify, and re-encode an `Organization` in future revisions MUST preserve unknown protobuf fields.

To create an organization, a server MUST execute the steps below:

1. Validate `<org>` against the organization name rules in Section 2.
1. Issue a GET for `orgs/<org>/org`.
   If it exists, report that the organization exists.
1. Generate a fresh ULID for `id` and a fresh 16-byte random `writer_token`, and encode `Organization` with `schema_version` set to `1`.
1. Write an `OrganizationCreated` audit event naming `id` and `<org>` ([Spec 11, Audit log](11-audit-log.md)).
   If the write fails, stop.
1. Write the encoded message to `orgs/<org>/org` using the create-only with read-back procedure in Section 4, matching on `id`.

The GET is not a guard, because a second writer can create the organization between it and the PUT, and the PUT still decides.
It keeps a request for a name that already exists from leaving an audit event behind.
The create-only PUT to `orgs/<org>/org` is the commit point of organization creation.
Any failure before that PUT is sent means no organization was created.

## 4. Create-only with read-back

Both `orgs/<org>/org` and `names/<org>/<repo>` are created with a create-only PUT (`If-None-Match: *` on S3, `ifGenerationMatch=0` on GCS) and SDK retries disabled ([Spec 2, The object store contract](02-object-store.md)).
If the store returns a timeout, a 5xx response, or a dropped connection, the outcome is unknown.
The write may have landed, it may have been dropped before reaching the store, or another writer may have claimed the key first.
A precondition failure can also follow a lost reply from an earlier attempt when a resend collides with the writer's own object.

To resolve both precondition failures and unknown outcomes without deleting a contended key, the writer reads the target key back and inspects its immutable ID (`Organization.id` or `NameClaim.repo_id`).
Recognizing the write by its immutable ID rather than its `writer_token` means a later rewrite of the object cannot hide the original creator's success.
When a read-back finds the object missing, the writer resends the exact same create-only PUT, keeping the same immutable ID so a delayed earlier attempt cannot appear as a different writer's claim.
It waits before each resend, 250 to 500 ms before the first and twice as long before each later one, because a store that throttles would refuse resends sent at once.

The create-only PUT and all subsequent read-backs and resends MUST run under an overall deadline of one minute, and each individual PUT or GET request MUST carry a 10-second timeout.
A writer MUST NOT send a PUT, first or resent, once the deadline has passed on its monotonic clock or on its wall clock, because the monotonic clock stops while a virtual machine is suspended.
A failed read-back GET MUST be retried with backoff until it returns the object or not found, or until the one-minute deadline expires.
A local failure before the first write is sent, such as an invalid key or an invalid write condition, means nothing reached the store and MUST be reported as a definite failure ([Spec 2, The object store contract](02-object-store.md)).
A request that is already cancelled before the first write is also a definite failure.
On a resend, a local failure before sending MUST be reported as unknown outcome, because an earlier write may still land.

When a create-only PUT returns precondition failed or unknown outcome, the writer reads the target key back and MUST act according to the table below.

| Read-back result | Writer action |
| --- | --- |
| Missing, fewer than 3 resends sent | Resend the same create-only PUT within the one-minute deadline |
| Missing, 3 resends already sent | Report unknown outcome |
| Present, decodes cleanly, ID matches ours | Report success |
| Present, decodes cleanly, ID differs from ours | Report already exists |
| Present, undecodable, unknown `schema_version`, or invalid ID | Report unknown outcome |
| Resend fails before sending | Report unknown outcome |
| One-minute deadline expires during PUT or GET | Report unknown outcome |

```mermaid
flowchart TD
    put["PUT create-only"]
    ok["Report success"]
    fail["Report definite failure"]
    get["GET key (retry with backoff, 1 min bound)"]
    exists["Report already exists"]
    unk["Report unknown outcome"]
    retry{"Resends #lt; 3"}

    put -->|"success"| ok
    put -->|"first write fails before sending"| fail
    put -->|"resend fails before sending"| unk
    put -->|"precondition failed or unknown"| get
    get -->|"deadline expired"| unk
    get -->|"present, undecodable"| unk
    get -->|"present, our ID"| ok
    get -->|"present, other ID"| exists
    get -->|"missing"| retry
    retry -->|"yes"| put
    retry -->|"no"| unk
```

## 5. Creating a repository

A repository name maps to a repository ID through a `margit.v1.NameClaim` object at `names/<org>/<repo>`.
Like `Organization`, a `NameClaim` is a contended object that MUST NOT be deleted, and writers that rewrite it in future revisions MUST preserve unknown protobuf fields.

| Field | Number | Type | Meaning |
| --- | --- | --- | --- |
| `schema_version` | 1 | `uint32` | Format version, `1` in this specification. Readers MUST refuse `0` or any unknown version. |
| `writer_token` | 2 | `bytes` | 16 random bytes, generated fresh on every write. |
| `repo_id` | 3 | `string` | Immutable repository ULID assigned at creation and never changed. Readers MUST refuse an empty string or an invalid ULID. |

A claim is written once and, in this specification, never changed or deleted.
A pod that serves requests MAY therefore keep the `repo_id` of every claim it has read and resolve the name from memory on later requests, which saves a store request on each one.
It MUST NOT remember that a claim was missing or unreadable, because a repository created on another pod has to resolve on the next request.
A future revision that renames, transfers or deletes repositories MUST first give a pod a way to detect a remembered claim that is no longer current from the repository's manifest, which every request reads anyway.
A pending name in the manifest is not enough, because a rename that has finished no longer shows one.

Repository creation records its own origin in the repository's write-ahead log as a `margit.v1.CreateRepository` entry body (field 17 of `Entry`, [Spec 4, Data formats](04-formats.md)) at sequence number 1.
Starting the log at sequence number 1 rather than an empty sequence 0 manifest puts creation inside the signed audit trail from the start.

| Field | Number | Type | Meaning |
| --- | --- | --- | --- |
| `org` | 1 | `string` | Organization name at creation. |
| `name` | 2 | `string` | Repository name at creation. |
| `default_branch` | 3 | `bytes` | Initial default branch ref name, such as `refs/heads/main`. |

A server MUST create a repository by executing the five steps below in order:

1. Validate `<org>`, `<repo>`, and the requested default branch against the rules in Section 2.
   If the caller does not specify a default branch, set it to `refs/heads/main`.
1. Read `orgs/<org>/org`.
   If the object is missing, refuse the request without writing anything.
   Because organizations are never deleted, an organization observed here remains present when the name is claimed in step 5.
1. Read `names/<org>/<repo>`.
   If a claim already exists, refuse the request early as already exists.
   This read avoids uploading orphaned objects in the common case, while step 5 resolves concurrent creations.
1. Generate a fresh ULID for the repository ID and commit sequence number 1 under `repos/<id>/`.
   Upload a signed `CreateRepository` entry at `repos/<id>/wal/00000000000000000001-<ulid>` with a create-only PUT ([Spec 7, Signatures](07-signatures.md)), then write the initial `Manifest` at `repos/<id>/manifest` with a create-only PUT.
   The initial manifest carries `schema_version` 2 and its checksum ([Spec 4, Data formats](04-formats.md), section 3.4), a fresh `writer_token`, sequence number 1, `default_branch`, no refs, no packs, and the `ObjectRef` (key, size, and SHA-384) of the sequence 1 signed entry.
   It leaves `visibility` unset, so a new repository is private ([Spec 9, Authentication and authorization](09-auth.md)).
   This commit runs under the WAL commit bound of one minute overall and 10 seconds per request ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).
   Because the repository ID is freshly generated, no other writer contends for `repos/<id>/manifest`, and a read-back that finds no manifest resends the create-only PUT up to 3 times.
   If step 4 fails for any reason, including an unknown outcome on the manifest write, the server MUST stop and report a failure rather than an unknown outcome for repository creation, because the name claim has not been sent.
1. Write `NameClaim` at `names/<org>/<repo>` with `repo_id` set to the new ULID, using the create-only with read-back procedure in Section 4.
   This write is the commit point of repository creation.
   The server MUST NOT send it, first or resent, once one day has passed on its monotonic clock or on its wall clock since step 4 began, and reports a failure instead.
   Both clocks count for the reason given in [Spec 5, The write-ahead log and commit protocol](05-wal.md).
   An unnamed `repos/<id>/` is an orphan to garbage collection once it is old enough, so a claim sent later could name a repository GC is deleting ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).
   Only an unresolved failure after this PUT is sent produces an unknown outcome for the caller, who can then look up `names/<org>/<repo>` to learn whether creation landed.

```mermaid
sequenceDiagram
    participant C as Caller
    participant S as Server
    participant B as Store

    C->>S: Create repository (org, repo, branch)
    S->>B: GET orgs/<org>/org
    B-->>S: Organization
    S->>B: GET names/<org>/<repo>
    B-->>S: Not found
    S->>B: PUT repos/<id>/wal/00000000000000000001-<ulid> (create-only)
    B-->>S: Created
    S->>B: PUT repos/<id>/manifest (create-only)
    B-->>S: Created
    S->>B: PUT names/<org>/<repo> (create-only)
    B-->>S: Created
    S-->>C: Repository ID
```

Writing the `NameClaim` last makes the claim the single commit point of creation.
Every reader that resolves `names/<org>/<repo>` immediately reaches an existing manifest and a verifiable sequence 1 WAL entry, with no special handling for half-created repositories.
Writing the claim first would create an unrecoverable failure mode.
Because name claims are contended objects and MUST NOT be deleted, a crash between claiming a name and writing its manifest would leave that name permanently blocked while pointing at nothing ([ADR 0013](../adr/0013-orgs-and-repositories.md)).

## 6. Crash outcomes

Because `repos/<id>/` is unreachable until `names/<org>/<repo>` points at it, a crash or dropped reply at any point during repository creation leaves the bucket in a consistent state.
A failed creation MUST NOT delete any entry or manifest it already uploaded (Invariant 4 of [Spec 1, Overview and terminology](01-overview.md)).
Deleting after a failure risks destroying objects referenced by a claim whose reply was lost, while unreferenced `repos/<id>/` prefixes stay invisible until garbage collection removes them after the retention window ([Spec 3, Bucket layout](03-bucket-layout.md)).

| Failure point | Objects left in bucket | Name state | Recovery |
| --- | --- | --- | --- |
| Before sequence 1 entry PUT (validation, `GET org`, or `GET claim`) | None | Free (or already claimed before this call) | Retry cleanly. Nothing for GC to remove. |
| After sequence 1 entry PUT, before manifest PUT | `repos/<id>/wal/00000000000000000001-<ulid>` | Free | Nothing resolves to `repos/<id>/`. A retry picks a new ULID and succeeds. GC removes the unnamed prefix after the retention window. |
| After manifest PUT, before `NameClaim` PUT | Sequence 1 entry and `repos/<id>/manifest` | Free | Nothing resolves to `repos/<id>/`, because enumeration lists `names/` only. A retry picks a new ULID and claims the name. GC removes the unnamed prefix after the retention window. |
| Dropped reply on `NameClaim` PUT, write did not land | Sequence 1 entry and `repos/<id>/manifest` | Free | A live server reads the claim back, sees it missing, and resends up to 3 times. After a pod crash, the name stays free and GC removes the unnamed prefix. |
| Dropped reply on `NameClaim` PUT, write landed | Sequence 1 entry, `repos/<id>/manifest`, and `NameClaim` | Claimed by this ID | The repository is complete and readable immediately. A live server reads back its own `repo_id` and reports success. After a pod crash or timeout, the caller looks up `names/<org>/<repo>` to learn the result. |
| Concurrent creation wins `names/<org>/<repo>` first | Winner's claim and repository, plus loser's unreferenced `repos/<id>/` | Claimed by winner | The loser's read-back sees a different `repo_id` and reports already exists without deleting its uploads. GC removes the loser's unnamed prefix. |

## 7. Default branch and HEAD

A repository's default branch is stored in `Manifest.default_branch` (field 7, `bytes`), as a full branch reference such as `refs/heads/main`.
No separate `HEAD` field exists anywhere in the bucket, so `HEAD` and `default_branch` cannot disagree.
A manifest decoder MUST refuse a manifest whose `default_branch` does not match `refs/heads/<name>` with `<name>` passing `git check-ref-format --branch`.
When a repository is created without an explicit branch, `default_branch` defaults to `refs/heads/main`.

`HEAD` in every pod's local cache is always a symbolic reference derived from the manifest.
Before starting a Git process for a repository, a pod reconciles its local bare repository to the manifest and writes `HEAD` as `ref: <default_branch>` ([Spec 8, Git over HTTP](08-git-http.md)).

Changing the default branch records a `margit.v1.SetDefaultBranch` entry body (field 18 of `Entry`, [Spec 4, Data formats](04-formats.md)) and commits it through the same WAL path as a push.

| Field | Number | Type | Meaning |
| --- | --- | --- | --- |
| `old` | 1 | `bytes` | Previous `default_branch` from the manifest snapshot. |
| `new` | 2 | `bytes` | Requested new `default_branch`. |

To change the default branch of `<org>/<repo>`, a server MUST execute the steps below in order:

1. Validate the requested branch name against the default-branch rule in Section 2.
1. Resolve `names/<org>/<repo>` to the repository ID and read the current manifest snapshot.
1. If `Manifest.default_branch` already equals the requested branch, return success without writing a WAL entry or updating the manifest.
1. Check that the requested branch exists in the snapshot's refs.
   If it is missing, refuse the request as stale without writing anything to the bucket.
1. Upload a signed `SetDefaultBranch` entry at seq + 1 with `old` set to the snapshot's `default_branch` and `new` set to the requested branch, then compare-and-swap `repos/<id>/manifest` to seq + 1 with the new `default_branch`, following the timeout bounds and read-back rules of [Spec 5, The write-ahead log and commit protocol](05-wal.md).

Step 3 runs before step 4 so setting the default branch to its current value writes nothing even when that branch has no commits yet.

A Git push MAY delete the branch currently named by `Manifest.default_branch`, unless a rule of the repository's ref policy names that branch ([Spec 9, Authentication and authorization](09-auth.md), section 9.1).
Being the default branch protects nothing by itself.
Because the server runs `git receive-pack` with `receive.denyDeleteCurrent=ignore` ([Spec 8, Git over HTTP](08-git-http.md)), deleting the default branch leaves `Manifest.default_branch` unchanged and causes `HEAD` in every cache to name an unborn branch, matching standard Git behavior.

## 8. Not specified yet

The naming and organization capabilities below are not part of this specification.

- Rename and transfer are not specified yet.
  They will serialize name changes through the repository manifest and add a redirect to `NameClaim` under a higher `schema_version`, so older pods refuse claims they do not understand.
- Repository deletion and archiving are not specified yet.
- Organization members and teams are not specified yet.
  They will define how principals, teams, and roles are associated with an organization for authorization ([Spec 9, Authentication and authorization](09-auth.md)).

## References

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- [Spec 1, Overview and terminology](01-overview.md).
- [Spec 2, The object store contract](02-object-store.md).
- [Spec 3, Bucket layout](03-bucket-layout.md).
- [Spec 4, Data formats](04-formats.md).
- [Spec 5, The write-ahead log and commit protocol](05-wal.md).
- [Spec 7, Signatures](07-signatures.md).
- [Spec 8, Git over HTTP](08-git-http.md).
- [Spec 9, Authentication and authorization](09-auth.md).
- [Spec 13, Storage API](13-storage-api.md).
- [ADR 0013, Organizations, repository create and default branch](../adr/0013-orgs-and-repositories.md).
