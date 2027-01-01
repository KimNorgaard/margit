# 3. Bucket layout

- Status: draft
- Updated: 2027-01-01

## Abstract

This document specifies every object key that margit writes to its bucket, the write precondition each key requires, and whether an object can change after creation.
All durable state for a deployment lives in one bucket under a small set of top-level prefixes.
Every repository upload receives a fresh key and is never overwritten, while every contended object changes only through conditional writes and is never deleted, apart from the manifest of an unnamed repository (Section 7).
Readers locate repository objects by following references from a name claim to a manifest, never by listing keys under a repository prefix.

## 1. Introduction

A margit deployment keeps all of its durable state in a single object-store bucket.
Using one bucket per deployment avoids cloud bucket quotas and keeps client authentication separate from object-store credentials.
Server pods hold no durable state of their own, so every key in this layout defines the shared contract between all pods running against the bucket.

Object stores provide a flat key namespace with no directory primitive.
Forward slashes in margit keys are ordinary bytes that group related objects under fixed top-level prefixes.
The prefix structure separates mutable pointers from write-once uploads, keeps per-repository data under an immutable identifier, and keeps repository names under their own prefix so `LIST` can enumerate repositories without scanning packfiles or log entries.

Every key in the bucket MUST be a non-empty valid UTF-8 string of at most 1024 bytes, as required by [Spec 2, The object store contract](02-object-store.md).
margit never generates `.` or `..` as keys, which GCS rejects.

## 2. Key namespace

Each prefix in the bucket serves one role and has a fixed write discipline.
At startup, before opening its listener, every pod creates four fresh `probe/<hex>` objects to test conditional writes, adds its public signing keys to `auth/signing-keys` only if they are missing, and then creates `auth/revocations` with a create-only write if it is missing.
Organization creation writes `orgs/<org>/org`.
Repository creation writes the first WAL entry under `repos/<id>/wal/`, the first `repos/<id>/manifest`, and then `names/<org>/<repo>`.
A Git push uploads a pack pair under `repos/<id>/packs/` (pack data, then its index) only when it adds objects, uploads a WAL entry under `repos/<id>/wal/`, and then compare-and-swaps `repos/<id>/manifest`.
Repository metadata updates (such as changing the default branch or visibility) upload only a WAL entry under `repos/<id>/wal/` and then compare-and-swap `repos/<id>/manifest`.
Revoking an access token rewrites `auth/revocations` with `If-Match`, or creates it with a create-only write if it is missing.
Revoking a signing key writes endorsements under `auth/endorsements/`, each once.
Starting a browser session writes an audit event and then `sessions/<id>/record`, and logout writes an audit event and then `sessions/<id>/ended`.

In the table below, "Create-only" means `If-None-Match: *` on S3 and `ifGenerationMatch=0` on GCS, and "`If-Match`" means `If-Match` on S3 and `ifGenerationMatch=<generation>` on GCS ([Spec 2, The object store contract](02-object-store.md)).
All protobuf messages belong to package `margit.v1` and are defined in [Spec 4, Data formats](04-formats.md), except `Revocations` and `SignedToken`, which are defined in [Spec 9, Authentication and authorization](09-auth.md).

| Key pattern | Contents | Write condition | Mutability | Specification |
| --- | --- | --- | --- | --- |
| `orgs/<org>/org` | `Organization` protobuf | Create-only | Contended (immutable today, never deleted) | [Spec 6, Names and repository creation](06-names.md) |
| `names/<org>/<repo>` | `NameClaim` protobuf | Create-only | Contended (immutable today, never deleted) | [Spec 6, Names and repository creation](06-names.md) |
| `repos/<id>/manifest` | `Manifest` protobuf | Create-only, then `If-Match` | Mutable, contended (deleted only with an unnamed repository) | [Spec 5, The write-ahead log and commit protocol](05-wal.md) |
| `repos/<id>/wal/<seq>-<ulid>` | `SignedEntry` protobuf | Create-only | Immutable | [Spec 5, The write-ahead log and commit protocol](05-wal.md) |
| `repos/<id>/packs/<ulid>.pack` | Git packfile data | Create-only | Immutable | [Spec 5, The write-ahead log and commit protocol](05-wal.md) |
| `repos/<id>/packs/<ulid>.idx` | Git packfile index | Create-only | Immutable | [Spec 5, The write-ahead log and commit protocol](05-wal.md) |
| `repos/<id>/checkpoints/<ulid>` | `Checkpoint` protobuf | Create-only | Immutable | [Spec 4, Data formats](04-formats.md) |
| `repos/<id>/review/<ulid>` | `ReviewNode` protobuf | Create-only | Immutable | [Spec 4, Data formats](04-formats.md) |
| `repos/<id>/review-observations/<ulid>` | `SignedToken` with a `ReviewObservation` | Create-only | Immutable | [Section 7.1](#71-observations-of-review-state) |
| `auth/accounts` | `SignedAccountDirectory` protobuf | Create-only, then `If-Match` | Mutable, contended (never deleted) | [Section 4.4](#44-account-directory) |
| `auth/signing-keys` | `KeySet` protobuf | Create-only, then `If-Match` | Mutable, contended (grows only, never deleted) | [Spec 7, Signatures](07-signatures.md) |
| `auth/signer-keys` | `SignedSignerKeys` protobuf | Create-only, then `If-Match` | Mutable, contended (never deleted) | [Section 4.10](#410-signer-keys) |
| `auth/ssh-login-keys` | `SignedSSHLoginKeys` protobuf | Create-only, then `If-Match` | Mutable, contended (never deleted) | [Section 4.11](#411-ssh-login-keys) |
| `auth/revocations` | `Revocations` protobuf | Create-only, then `If-Match` | Mutable, contended (grows apart from pruning, never deleted) | [Spec 9, Authentication and authorization](09-auth.md) |
| `auth/endorsements/<key-id>/<scope>` | `SignedEndorsement` protobuf | Create-only | Immutable (fixed key, see section 4.1) | [Spec 7, Signatures](07-signatures.md) |
| `events/lease` | `Lease` protobuf | Create-only, then `If-Match` | Mutable, contended (never deleted) | [Spec 4, Data formats](04-formats.md) |
| `maintenance/lease` | `Lease` protobuf | Create-only, then `If-Match` | Mutable, contended (never deleted) | [Spec 5, The write-ahead log and commit protocol](05-wal.md) |
| `compat/statuses/<repo-id>/<sha>` | `CommitStatuses` protobuf | Create-only, then `If-Match` | Mutable, contended (never deleted) | [Spec 4, Data formats](04-formats.md) |
| `events/cursors/<repo-id>` | `Cursor` protobuf | Create-only, then `If-Match` | Mutable, contended (values only rise, never deleted) | [Spec 4, Data formats](04-formats.md) |
| `sessions/<id>/record` | `SignedToken` with a `BrowserSession` | Create-only | Immutable | [Spec 4, Data formats](04-formats.md) |
| `sessions/<id>/ended` | Empty | Create-only | Immutable | [Spec 9, Authentication and authorization](09-auth.md) |
| `audit/<ulid>` | `SignedAuditEvent` protobuf | Create-only | Immutable (never deleted) | [Spec 11, Audit log](11-audit-log.md) |
| `probe/<hex>` | Probe test bytes | Create-only, then `If-Match` | Overwritten once at startup | [Spec 2, The object store contract](02-object-store.md) |

### 2.1. Reserved keys

Implementations MUST NOT use the reserved keys in the table above for unrelated data.

## 3. Identifiers

Object keys are built from five kinds of identifiers, ULIDs, zero-padded sequence numbers, human-chosen names, random startup probe identifiers and Git commit IDs.
Every identifier that enters a key has a strict syntax because keys double as storage paths and some identifiers also become local cache filenames.

### 3.1. ULIDs

Repository IDs (`<id>` under `repos/` and `<repo-id>` in other keys), browser session IDs (`<id>` under `sessions/`), organization IDs (`Organization.id`), and upload IDs (`<ulid>` in WAL entries and pack pairs) are ULIDs.
A ULID encodes 48 bits of millisecond timestamp followed by 80 bits of cryptographic randomness in Crockford base32.
Nothing in margit relies on ULIDs generated within the same millisecond sorting in creation order.

We use ULIDs for three reasons.
First, 80 bits of randomness per millisecond let stateless pods mint unique identifiers without coordinating with each other or with a central allocator.
Second, the leading millisecond timestamp orders keys by creation time, which helps operators inspect a prefix.
Third, Crockford base32 contains only ASCII digits and letters, so a valid ULID never carries path separators, dots, whitespace, or invalid UTF-8 and is safe inside both object keys and local filesystem paths.

A pack's data object (`repos/<id>/packs/<ulid>.pack`) and its index object (`repos/<id>/packs/<ulid>.idx`) MUST share one ULID.
Each signed WAL entry (`repos/<id>/wal/<seq>-<ulid>`) MUST carry a fresh ULID, which also lets a writer recognize its own commit during manifest read-back after an ambiguous compare-and-swap ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).
Readers MUST validate every decoded repository ID and organization ID as a well-formed ULID and MUST refuse any object whose ID is not a valid ULID ([ADR 0013](../adr/0013-orgs-and-repositories.md)).
An unvalidated ID read from a name claim or manifest could otherwise escape its intended prefix in the bucket or its cache directory on local disk.

### 3.2. Sequence numbers

Every WAL entry key has the form `repos/<id>/wal/<seq>-<ulid>`.
Writers MUST format `<seq>` as an unsigned decimal integer zero-padded to 20 digits, starting at `00000000000000000001` for the `CreateRepository` entry written at repository creation.

Fixed-width padding makes lexical order match numeric order.
Without padding, a prefix listing would place sequence 10 before sequence 2, which breaks chronological order during inspection and garbage collection ([ADR 0010](../adr/0010-wal-write-path.md)).
The sequence number in the key is not trusted on its own, because `repos/<id>/manifest` is unsigned.
A reader of a `SignedEntry` MUST verify that the decoded `Entry`'s `repo_id` and `seq` match the key the manifest supplied ([Spec 7, Signatures](07-signatures.md)).

### 3.3. Organization and repository names

Repositories live in a flat two-level namespace addressed as `<org>/<repo>`, with no nested groups or personal user namespaces.
Those names appear verbatim in `orgs/<org>/org` and `names/<org>/<repo>`.

Names are lowercase ASCII only, so the bucket key is the name itself and two names cannot differ only by case.
An organization name is 1 to 39 bytes matching `^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$`.
A repository name is 1 to 100 bytes matching `^[a-z0-9][a-z0-9._-]{0,99}$` and MUST NOT end in `.git`, because Git clients may append `.git` when addressing a repository.
Requiring every name to start with a lowercase letter or digit prevents `.` and `..` from ever appearing as names, and forbidding `/` keeps every organization and repository name within a single key segment.
Full name validation rules and creation procedures are specified in [Spec 6, Names and repository creation](06-names.md).

### 3.4. Startup probe identifiers

At startup, a pod writes its conditional-write probe to four keys `probe/<hex>`, where `<hex>` is 32 lowercase hexadecimal characters encoding 128 random bits.
It also sends one write to a fifth such key, which the store must refuse.
Each pod start MUST generate fresh `<hex>` values so concurrent pod starts never write to the same probe key ([Spec 2, The object store contract](02-object-store.md)).

### 3.5. Git commit IDs

The `<sha>` in a Gitea commit status key is the full commit ID, 40 lowercase hexadecimal digits, never all zeros.
An abbreviation could name two commits after a push.

## 4. Immutable and contended objects

Every object in a margit bucket is either immutable or contended, with the startup probe objects as the single exception.
Separating write-once payloads from small conditional pointers is what lets margit build atomic multi-object commits on top of single-object conditional writes ([Spec 1, Overview and terminology](01-overview.md)).

### 4.1. Immutable objects

Packs (`repos/<id>/packs/<ulid>.pack`), pack indexes (`repos/<id>/packs/<ulid>.idx`), signed WAL entries (`repos/<id>/wal/<seq>-<ulid>`), checkpoints (`repos/<id>/checkpoints/<ulid>`), review index nodes (`repos/<id>/review/<ulid>`), observations (`repos/<id>/review-observations/<ulid>`), audit events (`audit/<ulid>`), endorsements (`auth/endorsements/<key-id>/<scope>`), session records (`sessions/<id>/record`), and logout markers (`sessions/<id>/ended`) are immutable.
Except for endorsements and logout markers, a writer MUST assign a fresh ULID to every new upload, MUST upload it with a create-only write, and MUST NOT overwrite or reuse an existing key.

Reusing a key breaks integrity in two ways.
First, an overwritten key lets a reader or a local cache read bytes that do not match the byte size and SHA-384 digest promised by the manifest's `ObjectRef`, or observe two different payloads under one key.
Second, a prior object-store Git server assigned one fixed key per log sequence number.
After a committed segment was deleted, a stale writer could reuse its key to upload an uncommitted entry, and a later replay applied it as if it had committed.
Content-addressed keys do not avoid this hazard either, because retrying a failed push of the same pack would reuse an unreferenced object's key that garbage collection might delete after the retry commits.

Using a fresh ULID per upload removes both failures.
Two concurrent pushes never write to the same pack or entry key, and a pod's local cache can store a pack under its ULID without re-checking whether the object's bytes changed in the bucket.

Endorsements (`auth/endorsements/<key-id>/<scope>`) are immutable but carry no ULID.
A reader has to find the one endorsement for a revoked key and a scope with a single `GET`, so its key is fixed ([Spec 7, Signatures](07-signatures.md)).
Neither failure above applies.
An endorsement is written once, with a create-only write, and nothing deletes it in normal operation, so no stale writer can reuse its key.
Its signed bytes name the key ID and the scope, so a reader detects an endorsement moved to another key.
A writer MUST NOT overwrite an endorsement.

A writer MUST create a logout marker at `sessions/<id>/ended` with the ULID of the session, using a create-only write.
The record and the marker have different keys.
The marker reuses the session's ULID so that every pod can find it with one `GET`.
It is empty, so every writer of the key writes the same bytes, and its presence only ever denies access.
An uncertain creation of a session record fails the login without a second attempt.
The next login gets a new ID and secret, so nobody holds the secret of a record that landed anyway.
On conflict or uncertainty writing the marker, the writer checks that key by GET before it reports success.

### 4.2. Contended objects

Contended objects are keys that multiple pods may attempt to create or update at the same time.
In this specification series, the contended objects are `repos/<id>/manifest`, `names/<org>/<repo>`, `orgs/<org>/org`, `auth/signing-keys`, `auth/accounts`, `auth/signer-keys`, `auth/ssh-login-keys`, `auth/revocations`, `events/lease`, `maintenance/lease`, `events/cursors/<repo-id>`, and `compat/statuses/<repo-id>/<sha>`.

Writers MUST obey four rules for every contended object:

1. Create the object with a create-only write (`If-None-Match: *` on S3, `ifGenerationMatch=0` on GCS).
1. Update an existing object only with a compare-and-swap (`If-Match` on S3, `ifGenerationMatch=<generation>` on GCS) against the version returned when the object was read.
   A writer MUST NOT inspect an object's version in one request and issue an unconditional write in another, and MUST disable SDK retries on every PUT ([Spec 2, The object store contract](02-object-store.md)).
1. Never delete a contended object.
   Deleting a manifest, name claim, organization, signing key set, or revocations object allows a concurrent create-only write to recreate the key from scratch, which resets sequence numbers, hands a claimed name to another repository, or destroys version history.
   Deleting `auth/revocations` makes every revoked token valid again, because the next pod start recreates it empty.
   A lease is released by a conditional write that marks it free, so no store needs a conditional delete.
   The one exception is the manifest of an unnamed repository, which garbage collection deletes with the rest of the repository (Section 7).
1. Write a fresh 16-byte random `writer_token` on every write to `Manifest`, `NameClaim`, `Organization`, `KeySet`, `AccountDirectory`, `SignerKeys`, `SSHLoginKeys`, `Revocations`, `Lease`, `Cursor`, and `CommitStatuses` ([Spec 4, Data formats](04-formats.md)).
   On S3, identical object bytes produce identical ETags, so without a fresh `writer_token` a later write that restores earlier content could repeat an old ETag and allow a delayed `If-Match` write to succeed.

In schema version 1, `orgs/<org>/org` and `names/<org>/<repo>` are written once with a create-only write and never updated, while `repos/<id>/manifest`, `auth/signing-keys`, `auth/accounts`, `auth/signer-keys`, `auth/ssh-login-keys`, `auth/revocations`, `events/lease`, `maintenance/lease`, `events/cursors/<repo-id>`, and `compat/statuses/<repo-id>/<sha>` are updated with `If-Match`.
`orgs/<org>/org` and `names/<org>/<repo>` still carry a `writer_token` so future features such as repository rename and transfer can rewrite them with compare-and-swap without losing version uniqueness.
`auth/signing-keys` grows monotonically, because pods only append missing public keys at startup and never remove keys ([Spec 7, Signatures](07-signatures.md)).
`auth/revocations` grows too, except that a subject's `before` time can move forward and every write drops token IDs and subject entries whose ULID time or `before` time is more than 367 days before the writer's clock ([Spec 9, Authentication and authorization](09-auth.md)).

### 4.3. The startup probe exception

The probe objects at `probe/<hex>` are the only ones in the bucket that are neither contended nor immutable.
During startup, a pod creates four of them with create-only writes and then overwrites each once with `If-Match` to verify that the object store enforces both preconditions ([Spec 2, The object store contract](02-object-store.md), [ADR 0007](../adr/0007-cas-probe.md), [ADR 0062](../adr/0062-probe-concurrent-writers.md)).
On three of the keys, four writers in the same pod race to do the overwrite.
No other pod writes to these keys because each `<hex>` contains 128 fresh random bits.
The probe MUST NOT delete its `probe/<hex>` objects after it finishes.

### 4.4. Account directory

Only explicit initialization creates `auth/accounts`.
Initialization MUST write a version 2 directory, because version 1 cannot record a suspension.
It enables nothing, and the operator pins the result before any pod uses it.
Older builds initialized version 1 directories.
Such a directory needs a recovery (Section 4.9) before normal operation.

An initialization can stop after its live write and before its export.
The operator then confirms it, with every writer fenced.
The confirmation follows the rules of a read below, accepts only the first generation, and never writes to the live bucket.
The operator states the version with the pin, so an interrupted version 1 initialization can still be confirmed.

If the archive has no record of the first generation, the confirmation writes one.
An absent record may never have been exported, or it may have been exported and lost, and the archive looks the same in both cases.
The operator therefore confirms such an initialization only with independently retained evidence that positively shows that the record was never written.
The evidence has to cover every attempt that could have exported the record until the operator last found it absent, including earlier confirmations.
A confirmation can export the record and lose the reply, so evidence that covers only the time before it does not permit another one.
A log without an entry for the record is no such evidence.

A missing directory blocks reads and routine writes.
A reader verifies the [signed directory](04-formats.md#59-account-directory) against its configured pin and OIDC clients.
It verifies the corresponding [audit intent](11-audit-log.md#33-bodies) and confirms an exact match in the independent archive.
A pod exports the committed generation only if its record is absent and the pod has no evidence that the record ever existed.
Before exporting a later generation, establish a continuous chain from the pinned epoch start through the preceding envelope digest.
If this process has already confirmed an earlier generation and checked its preceding records, it may extend the chain from there, because replaying a long epoch may not fit in a request deadline.
It first reads that generation's record again and requires an exact match.
It verifies the directory and intent with the archive's trusted keys and the client set in effect at that generation, because a matching record alone doesn't show that a full replay would accept it.
It then checks every later record in order.
Otherwise check the preceding records in order from the pinned start, even when the new archive key is empty.
During an archive outage, a process may reuse its confirmation for the same signed bytes.
A delayed confirmation cannot evict a newer generation.

Each process remembers the highest generation it has confirmed, whether a read or a write confirmed it, and every use of the directory in the process shares that value.
Finding the record of a later generation in the archive raises the value too, as soon as a read, an export or a failed create-only write shows that the record exists.
A reply that returns the record is enough.
The value rises before the lookup of its retention starts, because that lookup can hang or fail.
Offline reconciliation (Section 4.7) raises the value of the repository it reads the live directory through in the same way.
The value stays raised if the rest of the operation fails.
A proposed generation, or a live one whose record was not found or written, does not raise it.
A live directory below the value at the start of a read shows that someone restored an older copy, so the read fails.
A read that a newer write overtakes is no rollback, so the value is taken before the read and not after it.
A write fails before it is sent if its generation is not above the value.
The conditional write alone does not catch that case, because on S3 a restored copy with the same bytes has the same ETag.
The value is kept in memory only, so a restarted process no longer has it.
In version 1 that process accepts any older directory that the archive confirms, and in version 2 only one without a record at the two generations after it.

What a process knows about the archive also limits what it may export or accept.
A record is written once and never replaced, so one that is gone or has other bytes shows that the evidence changed.

- A process MUST NOT export a generation whose record it already confirmed or found.
  It reads the record instead, because a second export would hide that the first one was lost.
- If the store says that a record does not exist, and the process confirmed or found that record or a later one before it sent the request, the process MUST refuse every generation permanently.
  The records of an epoch have no gaps, so the missing record existed and was lost.
  Only what the process knew before the request counts, because another write can create the record while the request is in flight.
- A process MUST refuse a directory that has the generation it confirmed last but another envelope, even if the archive now holds a record of that envelope.
  This refusal is permanent, like the ones for a missing or different record below.
  It also covers a directory one generation before or after the confirmed one if the later of the two is not a valid successor of the earlier.
  Once the signatures and the directory itself verify under a known version, the directory ID and epoch tell the process which envelopes to compare.
  It compares them before checking the configured version, starting generation, issuer and clients, and before reading the audit intent or the archive.
  A mismatch or a failed read would otherwise hide the conflict.
- A process MUST refuse a directory with the envelope it confirmed last but another signed audit intent, even if the archive now holds a record of both.
  This refusal is permanent too.
  The envelope names only the event ID of its intent, so an intent that names another administrator can fit the same envelope.
  The process compares the intents once it has both, and an intent it has not read yet is no conflict.
  A writer compares the intent of the generation it is about to replace before it writes anything.
- When replay reaches the record immediately before the verified live generation, the process MUST refuse every generation permanently if the record's envelope digest differs from the live directory's `previous_sha384`.
  The reader hashes a snapshot directly and takes the digest of a delta from its `sha384` field.
  It compares the digest before looking up a verification key, because an outage could hide the conflict.
  A match still requires the full replay checks of [Spec 4, section 5.10](04-formats.md#510-account-archive-records).

Every request for the live directory, its audit intent, an archive record or a verification key has a time limit of its own.
A replay of a long epoch therefore has no fixed limit, but no single request can hang it.

If a record disappears after a successful read, the process can still use the exact generation it confirmed until the next archive check.
A missing record on read-back or a mismatch blocks further use of that repository instance, including cached reads.
After repairing the archive, restart affected pods to verify the evidence again.

Before replacing a generation, a writer MUST read its recovery record again and verify an exact match.
The cached confirmation does not suffice.
It also verifies that generation with the archive's trusted keys and client set, because a write after one that a replay rejects leaves a directory no process can load.
The writer records a signed intent before attempting a conditional write.
A failed audit write stops the attempt.
For a replacement it verifies that the proposal is a valid successor, then uses the version from the original read.

After a conflict or lost reply the writer rereads the live key.
The exact proposed envelope proves the write landed.
A different verified envelope at the proposed generation or later prevents the outstanding write from landing.
It cannot tell the caller whether an earlier write already succeeded.
Resolve the binding from a fresh confirmed read before retrying.
A failed reread or an older generation leaves the outcome uncertain.
Never export an unconfirmed candidate or return an account on an uncertain outcome.

A lookup takes an issuer and a verified `sub`, and reads the live directory every time.
Both MUST match the directory byte for byte.
The issuer is the configured one, even when verification accepted another spelling of `iss`.

Two pods can try to bind the same subject at once, and each proposes its own account ID.
Only one of the IDs becomes permanent, so a writer MUST take the account ID it returns from a confirmed generation, whichever writer published it.
After a conflict or an uncertain outcome the writer looks the subject up again.
If the subject is still unbound and a later generation is live, the failed write can no longer land, and the writer tries again from that generation until its deadline.
If the generation it tried to replace is still live, the write may yet land, and the writer refuses the request.
A directory without room for another binding refuses new subjects and still resolves the ones it has.

An operator command can bind a subject before its first sign-in, in a version 2 directory ([ADR 0080](../adr/0080-account-provisioning.md)).
It returns the existing account ID if the subject already has an account, and it follows the same rules as any other writer.
It has no input for an account ID, a username or an email address.
With the ID it prints the epoch, the number and the SHA-384 of the live generation, read after the binding was confirmed and only if that generation still binds the `sub` to the ID.
The output counts only if the command exits with status 0, because it can still fail to write its confirmation after the output.

- The operator MUST check the `sub` at the provider, in the namespace that all clients of the deployment share.
  A binding is permanent, so a wrong `sub` gives the account to another person.
- The command MUST refuse to run unless the operator confirms the shared namespace and the check of the `sub`.
- The command MUST refuse an issuer that differs from the one in the pin of the epoch.
- The command MUST NOT bind a subject if the operator states that provisioning is disabled.
  It can still return the ID of an existing account.
- The audit intent of such a binding MUST name `operator` as its actor.
- The command MUST leave the `sub` out of its output and its errors.
- The command MUST take the `sub` as one JSON string and refuse any other input, including invalid UTF-8.
  The quotes separate a space that belongs to the `sub` from a newline that an editor added to the file.
- The command MUST accept every `sub` that a directory can hold, and MUST NOT trim or change the decoded string.
  An issuer can use spaces in a `sub`, or even the form `oidc-<32 hex digits>:<text>` of an issuer-qualified subject.
  The operator takes the `sub` from the provider's records, because the command cannot tell such a `sub` from an issuer-qualified subject copied by mistake.
- Before every run of the command, the operator MUST compare both buckets with independently retained evidence.
  If both buckets went back to the same point, the command accepts them, and the evidence it prints then names a generation of the older history.
- After any failed attempt that sent a request for the live directory, the operator MUST compare both buckets with independently retained evidence before running the command again.
  The reported cause does not matter, because a timeout can hide what the attempt had already found.
  A 412 can prove that a record exists before the read-back times out, and a record of a later generation can prove a rollback before the second read of the live directory times out.
  Only the failed process knew about that record, so another run could export it again and hide that it was lost, or accept the older directory.
  An attempt that could not print its result also failed.

A failed attempt can leave its generation live and archived, one past the operator's evidence.
The operator can extend the evidence to that generation if independent records show that this attempt was the only possible writer since the evidence.
An attempt writes at most one generation while no other writer runs, so a later one cannot have existed.
The records up to the evidence have to match independently retained checksums, and the record of the new generation has to exist already.
If that record is missing, the rule for an unconfirmed initialization above applies to it.
The command can then run with provisioning stated as disabled.
It binds nothing in that case, replays the epoch, verifies that the new generation is a valid successor with a matching record, and prints its digest.
Neither the digest of the live object alone nor a log without later entries extends the evidence.

An epoch of [version 2](04-formats.md#595-version-2) directories follows all of these rules, and adds a check for a live directory that was restored from an old copy.
Such a copy verifies and matches its own record, but it can lack a later binding or suspension.
The archive gets a record only after its generation was live, so a record right after the live generation shows that the live directory went back.

- A process MUST take the version of the epoch from its configuration, and MUST refuse a live directory of another version.
- Before a version 2 reader uses a generation that its process has not confirmed, it MUST look in the archive for a record of the next generation.
- If that record exists, the reader MUST read the live directory again and refuse it unless its generation has advanced.
  A write can land between the two reads.
  The later generation then gets the same check.
- Before a version 2 writer replaces a generation, it MUST look for a record of the next one, and MUST NOT write if that record exists.
  On S3 a restored copy with the same bytes has the same ETag, so the conditional write alone would extend it.
- A version 2 writer MUST NOT initialize a directory if the archive holds a record of its first generation.
  The live directory was then lost, and an empty one would drop every binding and suspension.
  A process that found that record keeps refusing if the record disappears.
- If one of these lookups finds no record, the process MUST also look for a record one generation further on before it uses, replaces or initializes a directory.
  The archive can lose generation 6 and keep generation 7, which suspends an account.
  If generation 5 is then restored, a writer that looked only for generation 6 would write a new one without the suspension.
- If only the record further on exists, the process MUST look for the missing one again, and MUST refuse every generation permanently if it is still absent.
  Other writers can commit both generations between the first two lookups.
  The repeated lookup then finds the record, and the rules above apply to it.
  A generation is archived before it is replaced, so a record that is still absent was lost.
- A failed lookup says nothing about the record, so a version 2 process MUST NOT treat it as an absence.
- Before a version 2 process exports a generation, it MUST read the key of its record, and MUST NOT write the record unless the store says that the key does not exist.
  On S3 a create-only write succeeds on top of a delete marker, and the new record would hide that the first one was deleted.
  This applies to every export, including the one right after a live write.
- If that read finds a record, the process MUST compare the bytes it returned with the record it expects, and MUST refuse every generation permanently if they differ.
  A second read can fail or return other bytes, and either would hide the conflict.
  Equal bytes confirm this one record, so the process does not write it, and an ordinary load or write does not read it again.
  A recovery still reads it again, because it has to replay the new epoch independently (Section 4.9).
- If the store reports that a delete marker hides the record, the process MUST refuse every generation permanently.
  The record existed, so its loss needs an investigation.

The read and the export are two requests, so a delete marker that appears between them goes unnoticed.
A store that leaves out the delete marker header hides the deletion too (Section 4.6).

A process that confirmed a generation keeps using it without another lookup, so the operator restarts every pod after a restore of the live bucket.
Once any archive operation finds a later record, the process drops its confirmation and refuses every generation before that record, even if the operation then fails.
The lookups cover two generations, so a record further on goes unnoticed if the archive lost both.
If both buckets went back to the same point, the archive has no later record to find.
Only a process that confirmed or found a later generation before the restore still refuses the old directory.
Section 4.6 covers the evidence that this case needs.

A version 2 writer can also suspend or reactivate one account, which it selects by account ID.
The write follows the protocol above, and the directory it produces follows [Spec 4, section 5.9.4](04-formats.md#594-account-state-records).
A reader can check that such a change is well formed.
It cannot see which suspension the administrator meant to lift, or whether the new `not_before` was late enough, so the writer has rules of its own.

- A version 2 writer MUST NOT suspend an account that is already suspended, or reactivate one that is active.
  The existing record already names the event that put the account in that state.
- A reactivation MUST name the event ID of the suspension it lifts, and the writer MUST refuse it if the account's state record has another event ID.
  Otherwise a request that arrives late or twice could lift a newer suspension.
- A reactivation MUST set `not_before` to the later of the stored value and one minute after the time on the writer's clock, rounded up to a whole second.
  The clocks of two pods can differ by a minute, and a credential issued before the suspension must stay refused.
- A writer MUST check the account's state in the same generation that its conditional write replaces, and MUST NOT record an audit intent if the check fails.

A suspension or a reactivation comes from an administrator who already holds `host:admin` ([Spec 9, Authentication and authorization](09-auth.md)).
That check can rest on a copy of the directory that is 10 seconds old, and the administrator may have been suspended since.
The writer therefore checks the administrator again, and because every write replaces one known generation, a suspension that commits first always stops the other change.

- On every attempt, the writer MUST check the administrator's credential against the same generation that its conditional write replaces.
- It MUST refuse a human of another issuer, a suspended administrator, and a credential issued before the `not_before` of the administrator's account.
- It MUST refuse an administrator whose subject names neither a human nor a service account.
  A service account and a human of the directory's issuer without a binding have no account that could be suspended, so the writer accepts them.
- It MUST refuse a reactivation of the administrator's own account.

An administrator names the account by the exact subject of its access tokens, issuer key included.
A suspension of an account that is already suspended succeeds without a write and returns the event ID of the existing suspension.
A reactivation that names any other suspension than the current one fails, and the failure carries the confirmed current state and its event ID.
That state doesn't show whether an earlier request took effect, because a reactivation whose reply was lost can be followed by another suspension.

A write can also fail without showing whether it landed.
The writer then reads the directory again and compares the event ID of the account's state record with the one it saw before the write.
Every change sets a new event ID, so an unchanged one in a later generation shows that the write did not land and never will.

- After a failed write, the writer MUST NOT write again until it has confirmed a later generation in which the account's state record has the same event ID as before the write.
  Otherwise it could suspend an account that another administrator has reactivated in the meantime.
- If that event ID changed, the writer MUST NOT report the change as its own unless the new event ID is that of the signed intent it recorded for that write.
  That intent names its administrator, token and request, and a later change to another account keeps the event ID in the state record.
  The writer does not read an intent again to decide this.
  The audit log or a recovery record can return another signed intent with the same event ID, and the writer would then claim a change that another administrator made.
- If the new event ID is another one, a reactivation fails with the confirmed current state, because the suspension it names is no longer in effect.
  A suspension fails the same way if the account is active, and succeeds with the existing event ID if it is suspended.
  If the administrator's credential is no longer accepted either, the outcome is unknown.
- If the writer can't read and confirm the directory after a failed write, it MUST report the outcome as unknown.
  An attempt that stopped before its conditional write, for example because the archive record had changed, is not a failed write, even if it recorded an intent.
  It changed nothing, so if the next read of the directory fails too, the writer reports the error that stopped the attempt.

[Spec 13, Storage API](13-storage-api.md), section 4.3, defines the requests that carry a suspension or a reactivation and their answers.
[Spec 9, section 6.4](09-auth.md#64-deciding-from-the-account-directory) covers how pods refuse the credentials of a suspended account.

### 4.5. Account recovery bucket

The operator supplies a separately administered bucket with independent credentials and retention.
It holds one [recovery record](04-formats.md#510-account-archive-records) per committed generation under `accounts/<directory-id>/<epoch>/<generation>`.
Use the uppercase ULIDs and a 20-digit zero-padded decimal generation.
Read the known keys in generation order without listing the bucket.

An exporter MUST use a create-only write and require identical record bytes after a conflict or uncertain outcome.
Read the record back from the backup bucket to confirm it.
A failed create-only precondition (HTTP 412) proves that a record existed.
If it disappears before read-back, stop and report lost evidence.
A concurrent write (HTTP 409) or an uncertain write followed by absence remains unconfirmed.
A different record is a conflict, even if its generation and directory ID agree.
A missing record on confirmation or corrupt evidence blocks use.
A transient failure cannot establish a new confirmation.

A pod can run for months, and someone can change the bucket meanwhile.
A record that arrives without retention is refused on read-back, when its generation is already live.
The default retention applies only to new versions.
Before the first lock expires, the operator extends the locks of the current epoch's records or publishes a new epoch under Section 4.9.

- A pod MUST refuse an archive record unless the version it reads has unexpired COMPLIANCE retention.
- Before a pod replaces a generation, or exports one without a record, it MUST check that the recovery bucket puts a default COMPLIANCE retention on new objects and holds no `auth/signing-keys`, which only a live bucket has.
- A failure of that check MUST stop the operation before it writes anything, and is a transient failure, because the operator can repair the bucket while the pod runs.
  Generations that already have a record stay usable meanwhile.
- After the bucket check succeeds, a pod about to export a generation MUST read its record key again and apply the rules of Section 4.4.
  Another request on the same pod can confirm the record during the check.
  If the record has since disappeared, a new export would hide the loss.
- A pod that finds the record of a generation MUST compare its bytes and MUST NOT write it again, because the record can be lost right after the read and the write would hide that.
- When the live bucket is on S3, a pod MUST NOT send it an account request signed with the access key of the recovery bucket, also after its live credentials are renewed.

To check a gap, replay from the pinned epoch start, or from the generation this process confirmed under Section 4.4, with the operator-confirmed client sets in effect at each generation.
A client change right after the generation this process confirmed can supply its own client set, but only if the operator's list has no change at that generation or later.
Otherwise the change must match the list.
Check that the verified live directory is the immediate successor of the last reconstructed envelope.
Online replay requires trusted signatures throughout.
It cannot authorize a retired key for recovery.

### 4.6. Offline replay of an epoch

A recovery starts from what the archive can prove, because the live directory may be lost or restored from an old copy.
Offline replay reads one epoch from the recovery bucket and writes nothing.
The operator first fences every writer of the live directory and the recovery bucket, including requests still in flight.
Without the fence, a record can land after the reader has decided where the epoch ends.

The reader starts at the pinned generation and replays each record under [Spec 4, section 5.10](04-formats.md#510-account-archive-records), with the client set in effect at that generation.
The last record before the first confirmed absence is the result.

Every directory and record of an epoch has one [schema version](04-formats.md#595-version-2).
The operator states it together with the pin.
A reader that took the version from the first record would let whoever wrote that record choose the rules it is checked by.

- An offline reader MUST take the version of the epoch from its configuration, and MUST NOT infer it from a record or from the live directory.
- An offline reader MUST accept only signatures by keys it trusts now, on the directory and on the intent.
  An endorsement of a revoked key does not count.
  Accepting history signed by a retired key outside that trust set needs independent evidence, and is not specified yet.
- It MUST refuse a record without an unexpired COMPLIANCE retention.
  Someone could have deleted such a record and written another in its place.
- It MUST treat a generation as absent only when the store says that the key does not exist.
  A timeout, a denied request or a missing bucket says nothing about the record.
- It MUST refuse a generation whose key the store reports as hidden behind a delete marker.
  S3 answers with `NoSuchKey` and the header `x-amz-delete-marker: true`.
  The record existed, and a create-only write would succeed on top of the marker.
- It MUST refuse an epoch without its first record, one with a record right after the first absent generation, and one that ends before a client change the operator listed.
  Each of these shows that a record is missing.
- It MUST NOT return a partial history after a failure.

A successful replay does not show that the history is complete.
Object Lock protects a version of an object, but a delete can still hide it behind a delete marker.
A store that leaves out the delete marker header answers as if the record had never existed.
If the last records are hidden that way or lost, the replay ends early and nothing in its replies shows it.
A live generation may also have been committed without its export.
An operator MUST reconcile the result with the live directory and independently retained evidence before restoring a directory or allowing new bindings.
Section 4.7 specifies the comparison with the live directory.
Section 4.8 specifies the check of a recovered epoch against its parent, and Section 4.9 its publication.
Section 4.9 also says what the evidence has to name.
Evidence of one generation says nothing about the ones after it, so the operator records new evidence after every change of the directory.
A pod that binds people at sign-in changes the directory without telling the operator.
Evidence recorded on a schedule can then miss the last generations, and an operator who can't rule that out has no complete evidence.

### 4.7. Reconciliation with the live directory

A pod can stop after its live write and before the export, so a sound live directory can be one generation ahead of the archive.
Reconciliation finds that generation and exports it.
That one record is the most it ever writes.

The fence of Section 4.6 stays in place until reconciliation ends.
The recovery bucket needs a default COMPLIANCE retention, because the exported record must pass the same checks as the others.
The reader verifies the live directory and its audit intent, replays the epoch, and compares the two.

| Live directory | Result |
| --- | --- |
| Same generation as the last record, and its record would have the same bytes | Agreement, and nothing is written |
| Valid successor of the last record, one generation later, with no record at the two generations after it | Export it, then replay again |
| Valid successor of the last record, with a record at either of the two generations after it | Refuse |
| Same generation as the last record, with other bytes | Refuse |
| Older than the last record, or more than one generation later | Refuse |
| One generation later, but not a valid successor | Refuse |
| Missing, unverified or without its audit intent | Refuse |

- Before it replays the epoch, the reader MUST check that the live directory was verified against the same directory ID, epoch and starting generation that the replay uses.
  With another starting generation, the two sides would disagree on where the history begins.
- The reader MUST refuse a live directory whose version is not the version of the epoch.
  Only a recovery changes the version, and it starts a new epoch.
- The reader MUST refuse every live directory other than the two that the table accepts, and MUST NOT write anything when it refuses one.
  An old live directory may come from a restore that dropped bindings, and one that is further ahead shows that records are missing.
- Before an export, it MUST check that the new record passes the replay rules of Section 4.6 as the next one of the epoch.
  A pod accepts an intent signed by a revoked key if an endorsement lists it, and a replay does not.
  Once such a record is written, its retention keeps it there.
- Before an export, it MUST check that the archive has no record at the two generations after the new one.
  If the archive holds generations 1 to 4 and 7, and generation 5 is live, the first replay finds 5 and 6 absent and ends at 4.
  Exporting 5 would leave an epoch that every later replay refuses, because 7 comes right after the first absent generation.
- Before an export and before it reports success, it MUST refuse if its process confirmed or found a generation later than the live one, or one that the archive no longer holds.
  An earlier attempt can find a record at generation 7 and fail.
  If that record is gone at the next attempt, generations 1 to 4 in the archive and a live generation 5 look sound, and they are not.
- It MUST refuse if the archive holds another record than the one its process confirmed last, even if the live directory matches the new record.
- After it verified the live directory and its intent, the reader MUST treat missing, invalid or conflicting evidence as permanent for its process, including cached confirmations.
  An outage is not permanent, and neither is a live directory that is only older than the archive.
  The reader reads the record its process confirmed last before it replays the epoch.
  It compares each record with the live directory and with the generation its process confirmed last before it reads the next one.
  It compares the bytes of a record for one of these generations before it verifies the signatures in it, because reading a verification key can fail too.
  For the record right before one of them, it compares the envelope digest in the same way.
  At the first absent generation it checks what the replay already proves, and only then looks for a later record.
  A listed client change at that generation or later proves the record was lost, even if a key outage prevents verification of the proposed export.
  If one of those reads timed out first, a lost or conflicting record would look like an outage.
  A later record proves the gap as soon as the store returns it, even if the lookup of its retention then fails.
  The fence rules out that both records landed between the two reads.
- It MUST export under the rules of Section 4.5, then replay the epoch again and require that the last record matches the live directory and its intent.
- It MUST NOT write to the live bucket or start an epoch, even when the live directory is missing or old.
  Section 4.9 starts an epoch as a separate step.
  Restoring a missing or an old directory is not specified yet.

A successful reconciliation confirms the live generation for its process, as a read does under Section 4.4.
The process then refuses another envelope of that generation, even if both buckets hold it.

The unexported generation can be a client change.
The operator then confirms its client set through the configuration for the live directory, and leaves the change out of the list for the replay, because Section 4.6 refuses an epoch that ends before a listed change.
Once the record is exported, the list needs the change.

Neither agreement nor a successful export shows that the history is complete.
The reader looks for records only at the two generations after the one it accepts, and never lists the bucket.
A record further on goes unnoticed, so with generations 1 to 4 and 8 in the archive and generation 5 live, it exports 5 and reports success.
When the live directory is one generation ahead, a lost last record looks the same as one that was never exported, and the export writes it again from the live directory.
If the archive lost its last records and the live directory was restored from an equally old copy, the two agree on a history without the later bindings.
Only evidence retained outside both buckets, such as an independent record of the last generation and its digest, can rule out these cases.
New bindings stay disabled until the operator has compared that evidence with the result.

### 4.8. The first generation of a recovered epoch

A recovery continues the directory in a new epoch.
Its first generation is a full snapshot, so a replay of the new epoch never reads the old one.
If the recovery dropped a binding or a suspension, nothing in the new epoch would show it.
The same person could then get a second account ID, or a suspended one could sign in again.
The check in this section compares the new generation with its parent, the generation it continues, before anyone publishes it.

The parent is the generation that a successful reconciliation returned, after the operator has compared it with independently retained evidence.
The fence of Section 4.6 stays in place.
The parent has version 1 or 2, and the new generation has version 2.
This is the only way a version 1 directory moves to version 2.
The check reads the two signed directories and their configurations, and writes nothing.

- The reader MUST take the version of the parent from the configuration of its epoch, and MUST refuse a new generation that does not have version 2.
- It MUST verify each signed directory against the configuration of its own epoch, and MUST accept only signatures by keys it trusts now.
  Accepting a parent signed by a retired or compromised key needs independent evidence, and is not specified yet.
- It MUST refuse a new generation unless it is a recovery that names the epoch, the generation and the SHA-384 digest of the parent.
  The digest covers the whole signed envelope, so the link fits only one signed copy of the parent.
- It MUST refuse a new generation whose directory ID, initialization event ID, issuer or client set differs from the parent's.
  A client change has its own mutation and its own audit intent, so it needs a separate generation.
- It MUST refuse a new generation unless its bindings and state records are exactly those of the parent.
  A version 1 parent has no state records, so the new generation has none either.
- It MUST refuse a parent whose bindings do not fit within the [version 2 limit](04-formats.md#595-version-2).
  A recovery that dropped bindings to make room would release their account IDs.
- It MUST refuse a new generation that reuses the writer token or the latest event ID of the parent.
- It MUST refuse a new generation whose epoch is that of the parent, or the one the parent itself names as its parent epoch.
  The recovery bucket already holds records of those epochs.

The check knows only one earlier generation.
It cannot find a writer token, an event ID or an epoch reused from further back, so a writer generates a fresh one of each.
It does not read the audit intent of the new generation, which a replay of the new epoch verifies with its first record.

### 4.9. Publication of a recovered epoch

A routine recovery replaces a sound live directory with the first generation of a new epoch.
There are two buckets and no transaction across them, so a crash can leave the new directory live without its record.
The old epoch cannot take that record, and the new one is unusable until it has it.
The writer therefore checks everything it can before the live write, and a second attempt completes what the first one left.

The operator picks a fresh epoch ULID and pins it with the generation after the parent.
If that pin is lost after an uncertain write, nobody can tell a sound new directory from a foreign one.
The operator also supplies the evidence for the parent, which is its epoch, its generation and the SHA-384 digest of its signed envelope.
That evidence comes from outside both buckets, because two buckets restored to the same old point agree with each other.
The writer can compare the evidence, but it cannot tell where it came from.

- The operator MUST keep the fence of Section 4.6 until the publication has succeeded and every pod has the new pin.
- The operator MUST retain the pin of the new epoch outside both buckets before the first attempt, and use the same pin for every later one.
- The writer MUST take the pins of both epochs and the evidence from the operator, and MUST NOT fill in a missing part from either bucket.
  A value read from a bucket would always agree with that bucket.
- In an attempt that can write, the writer MUST read the pin of the new epoch from the copy that the operator saved, and MUST NOT generate one.
  A separate step that contacts neither bucket can generate it.
- On every attempt, the writer MUST refuse to publish unless it verifies the live directory and replays the parent epoch with the same epoch and starting generation for the parent.
  Reconciliation checks this too, but an attempt that finds the new epoch live does not reconcile.
- The writer MUST refuse to publish unless the live directory has the digest in the evidence, and the parent that reconciliation returns has its epoch, generation and digest.
  It checks the epoch, generation and digest of the live directory first, because reconciliation can export it.
- The writer MUST reconcile the live directory it read first, and MUST NOT read the live directory again before the live write.
  An earlier write can land between two reads, and the second would then fail on a directory of another version or epoch.
  With one read, the conditional write finds the change and the attempt ends in a conflict.
- If the recovery bucket holds a record of the parent and the operator's list of client changes ends before it, the writer MUST replay that record with the client set the operator confirmed for the live parent, and MUST NOT take the set from the record.
  Section 4.7 keeps an unexported client change out of the list, so the list is one change short once an attempt has exported the parent.
  The next attempt accepts the same list, or one that has the change by then.
  The export of an earlier attempt can land while the next one replays the epoch, so a separate read before the replay cannot tell whether the record will be there.
  The confirmed set therefore applies to the parent's generation in every replay, and does not count as a sign that the record exists.
  A missing change at any earlier generation still fails the replay.
- The writer MUST refuse a new epoch that already has a record at its starting generation or at either of the two generations after it.
  Such an epoch was used before, and a create-only export into it could fail after the live write.
- The writer MUST record the signed intent and read it back before the live write.
- Before the live write, the writer MUST check the new generation under Section 4.8, and its record under the replay rules of Section 4.6 with the keys the archive trusts.
- Before the live write, the writer MUST check that the recovery bucket puts a default COMPLIANCE retention on new objects.
  Without one, the record of a live generation would have no retention, and the replay after the export would refuse it.
- The writer MUST replace the live directory only with a compare-and-swap against the version it read together with the parent's bytes.
  It never creates a missing directory.
- After a conflict or an uncertain outcome, the writer MUST NOT export the new generation unless a reread returns exactly the envelope it proposed.
- The writer MUST NOT report a conflict unless the reread returns a verified directory other than the parent and the one it proposed.
  If the reread fails or the directory does not verify, the writer reports an uncertain outcome together with that failure, so a corrupt directory does not pass for the result of another attempt.
  Trusted signatures are not enough, because the directory also needs a known version and has to pass every check of [Spec 4, section 5.9](04-formats.md#59-account-directory) for that version, including those on its own issuer and client IDs.
  If it names the parent epoch or the new one, it also needs the version of that epoch and has to fit its starting generation.
  It can belong to another epoch or have another valid issuer or client set, because any replacement of the parent stops the write.
- Before the export, the writer MUST check again that the new epoch has no record at the two generations after its start.
- Before the export, the writer MUST read the key of the first generation under Section 4.6, and MUST NOT write the record unless the store says that the key does not exist.
  An earlier attempt may have exported it, and someone may have hidden it behind a delete marker since.
  A create-only write would succeed on top of the marker, and the next replay would find nothing wrong.
- The writer MUST export the new generation under Section 4.5, then replay the new epoch under Section 4.6 and require that its only record matches the live directory and its intent.
  The replay reads the first record again, even if the read before the export already returned equal bytes.
  Equal bytes confirm that one record and say nothing about the chain.
  The replay starts from the pin alone, verifies the signatures, the intent and the retention of each record, and checks that the epoch ends after the first one.
  A later recovery has only that chain to start from.
- If a record of the new epoch is lost, invalid, without retention, different from the expected one or hidden behind a delete marker, or exists where the epoch must have none, the writer MUST refuse every later attempt in the same process, even after a repair.
  This applies before and after the live write.
  If the next attempt found the expected record again, it would report success and hide that someone had changed the archive.
  The refusal does not change the highest generation that the process knows in the parent epoch, because the record belongs to another epoch.
  The replay compares the bytes of the first record before it verifies the signatures in it, so an outage of the verification keys cannot hide a different record.
- Once the recovery bucket has accepted the first record or returned the expected bytes, the writer MUST refuse every later attempt in the same process if it finds another envelope or another signed audit intent for that generation in the live bucket, even if the recovery bucket holds a record of both.
  This refusal is permanent, as in Section 4.4, and applies even if the attempt that confirmed the record failed later.
  Another recovery of the same parent has the same generation and passes every other check, so the generation number alone does not reveal the replacement.
  In either epoch the writer compares the verified envelope with the one it confirmed before checking the epoch settings or the independent evidence.
  For example, a version 1 directory or a `RESIGN` at the start of the new epoch proves a replacement even though neither can start that epoch.
  The comparison also precedes replay of the parent epoch, which can fail.
  The writer compares the signed intent as soon as it verifies the event, even if the writer token differs from the one in the directory.

A failed attempt ends in one of these states.
Before another attempt, the operator compares the live directory and the records of the parent and of the new generation with records kept outside both buckets.
An error can hide that a record existed, for example when the store refuses an export with a 412 and the read after it times out.
If that record is lost, another attempt in a new process can write it again and hide the loss.

| Live directory | What the next attempt does |
| --- | --- |
| The parent | Reconcile again and propose a new generation with a new intent |
| The first generation of the new epoch | Verify it and complete its export |
| Anything else | Refuse |

An uncertain write may still land after the next attempt has started.
Both writes name the version of the parent, so the store accepts at most one of them.
If the older one wins, the attempt that lost reports a conflict, and the one after it completes the winner.

- When the live directory already belongs to the new epoch, the writer MUST NOT propose or write another generation.
- Before it exports that directory, the writer MUST replay the parent epoch, compare its last generation with the evidence, and check the live directory under Section 4.8.
  Any holder of a trusted key could have signed it, and an export is permanent.

A record that differs, has no retention, is hidden behind a delete marker or follows the first generation needs an investigation, and another attempt does not repair it.
After the investigation, the operator runs the recovery in a new process.

After a successful publication, the writer reports the epoch, the generation and the SHA-384 digest of the new signed envelope.
The operator retains them outside both buckets, because a later recovery needs them as evidence if no other generation follows.

Starting a new epoch when the live directory is missing, old or signed by a compromised key is not specified yet.
A successful publication does not reopen anything.
A pod reads its pin only when it starts, so the operator restarts every pod that has accounts on with the new pin ([Spec 9, section 7.8](09-auth.md#78-turning-accounts-on)).
A pod with the old pin refuses the new directory, and with it every human.

### 4.10. Signer keys

People sign commits and tags with their own SSH keys.
`auth/signer-keys` says which key belongs to which account, in one signed object for the whole deployment ([ADR 0104](../adr/0104-ssh-commit-signatures.md)).
Its format is `SignedSignerKeys` ([Spec 4, Data formats](04-formats.md#511-signer-keys)).
A signer key never gives access to anything.

An operator creates the object once, with a command, and confirms that the deployment never had one.
A missing object is an error everywhere else.
If a pod created it on demand, a lost object would come back empty, and then anyone could register a key that its owner had removed.

- A pod MUST NOT create `auth/signer-keys` on its own.
- A reader MUST treat the object as unavailable if it is missing, is over 8 MiB, fails verification under [Spec 7, section 3.2](07-signatures.md#32-signer-keys), breaks a rule of [Spec 4, section 5.11](04-formats.md#511-signer-keys), or has a lower `generation` than the highest one the process knew before it sent the read.
  Someone who can write to the bucket could otherwise put an older signed object back.
  A process that has just started knows no generation, so it can't notice.

A writer changes the object in this order.

1. Read the object, and stop if it is unavailable.
1. Check the change against what the object holds now.
   Stop without a write if the object already says what the change wants.
1. Raise `generation` by one and choose a new `writer_token`.
1. Write the audit event of the change ([Spec 11, Audit log](11-audit-log.md)), and put its ID in the `event_id` of the key that changes.
1. Sign the result and write it with `If-Match` on the version from the first step.

If another write won or the reply was lost, the writer starts over with a new event.
The object it reads then tells whether its own write landed, because the object holds the `writer_token` of that write, or the key names the event of that write.
If neither is there and the key names an event that the writer didn't see before its first attempt, somebody else has changed the key since.

- A writer MUST NOT change a key again when a later change to that key may have followed its own.
  A repeated add would otherwise bring back a key that an administrator removed a moment after the first add.
- A writer that stops without knowing whether its write landed MUST say that the outcome is unknown.
- A writer MUST NOT leave an account with more than 50 keys that aren't removed, or with more than 200 keys in all, when it adds a key.
  Keys with `removed_by_admin` don't count toward the 200.
  A thief with a stolen token can fill the account by adding and removing keys, and an administrator then frees it by removing those keys again.
- A writer MUST NOT add a key if the payload would then be over 4 MiB.
  The limit is below what readers accept, because removing a key makes the object grow too, and a removal has to work on a full object.

An operator replaces an object that was lost or that they don't trust by a copy from a backup.
They stop every storage pod first, because a running one refuses the lower generation of the copy.

- A restore MUST refuse a copy whose SHA-256 digest isn't the one the operator recorded outside the bucket.
  The signature on the copy isn't enough, because a stolen signing key could have made it.
- A restore MUST mark every key that the operator names as removed since the copy as removed.
  The audit log has their fingerprints.

The restore raises the copy's generation by one, signs it with the current keys, and writes it with a create-only write, or with `If-Match` over the object that is there.

### 4.11. SSH login keys

`auth/ssh-login-keys` holds one signed registry of SSH login keys and expiring grants for the deployment ([ADR 0135](../adr/0135-ssh-login-grants.md)).
[Spec 4, Data formats](04-formats.md#513-ssh-login-keys) defines its contents and [Spec 7, Signatures](07-signatures.md#33-ssh-login-keys) defines verification.
The probes before initialization and offline restore are exceptions to the following read rules.

- Each read MUST fetch the registry and its version by direct `GET` and verify the signed registry against the configured account directory.
  Reusing a cached grant could hide a revocation.
- The pod MUST pin the first verified epoch and remember the highest verified generation.
  A reply can arrive after a newer one, so the generation to check against is the highest known immediately before sending the `GET`.
  A fresh pod cannot detect the replay of an older signed registry.
- A missing or invalid registry, a changed epoch or a generation below that floor MUST disable all registry reads and withhold the epoch until restart after repair.
  This includes reads already in progress.
- If a read of the registry or signing keys fails transiently, the pod MUST refuse only the current request.
- A pod MUST reserve one read slot each for SSH authentication, authenticated commands, authenticated browser requests and authenticated revocation.
  A rush of logins would otherwise delay revocation.
- The reader MUST refuse the request after 30 seconds including the wait for a slot, the read and verification, and keep the slot until the work ends.
  Only a successful read within its deadline makes the epoch available to start a sign-in.

A missing object can mean that the deployment lost its record of revoked keys.
Each attempt records a new proposal in the audit log before the conditional write under Section 4.2 ([Spec 11, Audit log](11-audit-log.md#6-recorded-host-actions)).
The following rules apply to initialization and re-signing.

- Initialization MUST require confirmation that the deployment never had a registry and a direct `GET` that reports the object missing.
  The operator runs `margit-store ssh-login-keys init` with `-confirm-fresh-install` and the current account directory pin.
  This creates an empty registry at generation 1 with a fresh random epoch ULID.
- To sign the registry again, the writer MUST verify a fresh read, raise the generation by one and preserve the epoch and every key, grant and tombstone.
  It uses the version from that read for `If-Match` and refuses generation overflow.
- After a precondition failure or a lost reply, the writer MUST report an unknown outcome unless a fresh verified read matches the entire proposal, including its writer token, or a later attempt succeeds.
  A second delivery of a successful write can fail its precondition.
  Initialization makes only one create-only attempt.
- When re-signing, the writer MUST base each retry on the fresh verified registry and its version, with a new writer token and audit event.
  If the proposal is already there, the writer stops.
  Otherwise it signs the current contents again so a concurrent revocation survives.
  The writer backs off before reading again and limits the whole operation to 30 seconds.

The writer remembers each confirmed generation for later reads.

An owner change starts with a verified sign-in and a confirmation bound to the registry epoch and key.
For an addition the caller checks the proof of possession in [ADR 0135](../adr/0135-ssh-login-grants.md#storage-page).
[Spec 9, Authentication and authorization](09-auth.md#814-ssh-login-key-page) defines the browser page and its confirmation checks.

- On each attempt the writer MUST read the registry afresh in the browser slot for addition or renewal and the revocation slot for revocation.
- The writer MUST require the confirmed epoch and either an absent fingerprint for addition or the owner's active key with the confirmed event ID for renewal or revocation.
  A tombstone counts as present.
- Addition and renewal MUST install the sign-in's unexpired grant for the same subject and token ID within the [registry limits](04-formats.md#513-ssh-login-keys).
  Revocation needs no Git scopes.
- To replace an existing grant, the new `signed_in_at` MUST be strictly later.
  A restored active key can have no grant.
- Before recording the attempt and again before each conditional write, the writer MUST recheck the epoch and any new grant's expiry and obtain fresh authorization from the caller.
  The caller checks sign-in expiry, `ManageSSHKeys`, revocations and the same active account.

Owner changes use the same event, generation, writer token and `If-Match` rules as operator changes.
An unrelated change can replace the writer token, and an earlier attempt can land after the writer starts a retry.

- After a lost reply or failed precondition, the writer MUST recognize success if a fresh verified read matches the complete key entry from any attempt, including its event ID.
- Otherwise the writer can retry within 30 seconds if the confirmation still applies.
  If the writer cannot confirm or complete the change, it MUST report an unknown outcome even if the confirmation is now stale.

An operator can revoke a key even when its owner is suspended.
A revocation frees an active slot but still counts toward the owner's limit of 50 keys.
An exemption frees that place without changing the limit of 8,192 keys in the registry.

- Revocation MUST clear the grant and keep the fingerprint, type and permanent owner in a tombstone.
- Exemption MUST set `exempt` only on a tombstone and leave it revoked.
- Each change MUST set the key's `event_id` to the new audit event ID, raise the generation by one and write with a fresh writer token and `If-Match` on the verified version.
  A missing fingerprint is an error.
  Repeating a change already in effect writes nothing.

For operator revocation and exemption, the writer backs off after a failed precondition or lost reply and reads the registry again within the same 30 seconds as re-signing.
A concurrent write to another key can replace the writer token while leaving this change intact.

- If the key is already revoked for a revocation or exempt for an exemption, the writer reports success without another write, whoever made the change.
- If the key is unchanged from the first read, the writer can repeat the change against the latest registry with a fresh event.
- If the key changed and the requested state is absent, the writer MUST stop and report an unknown outcome.

#### 4.11.1. Planning a restore

A restore starts with a verified backup and independently retained, verified audit events ([Spec 11, Audit log](11-audit-log.md)).
Only the operator can attest that the events cover all attempts from backup through shutdown, including those in flight at backup ([ADR 0135](../adr/0135-ssh-login-grants.md)).
A proposed generation cannot tell which attempt won.

- The planner MUST refuse a failed evidence read or a stream without an `SSHLoginKeysChanged` event.
  If there were no later writes, the operator can include the proposal for the backed-up generation.
- The planner MUST refuse a different directory or epoch, an unknown operation, conflicting key types or a new fingerprint without an attempted add by its recorded owner.
- Owners named in the backup, renewals, revocations and exemptions for a fingerprint MUST agree.
  Adds can race, and a losing add can still be in flight at backup.
  If only adds name the fingerprint, the planner labels the exempt tombstone with the lexicographically smallest proposed account ID.
  The label gives no rights, consumes no owner quota and does not identify a winner.
- If an exemption names a fingerprint without a tombstone in the backup, the planner MUST require evidence of a revocation for that fingerprint.
  An exemption can only follow revocation.
- The plan MUST preserve the backup's owners, tombstones and exemptions, clear every grant and apply every attempted revocation.
  Neither renewal nor exemption attempts confer rights.
- The planner MUST tombstone every attempted addition absent from the backup and exempt every tombstone it creates from the owner's limit.
  This includes tombstones created by revocation.
- The planner MUST refuse more than 8,192 distinct fingerprints or an overflow when incrementing the backup generation.

The draft cannot be signed until the registry has a fresh epoch and writer token and each changed key has a new event ID.

#### 4.11.2. Publishing a restore

An offline restore replaces an absent or damaged registry.
A damaged object supplies only a write precondition.
A verified live registry can expose gaps in the evidence, but replay means it cannot establish completeness.

- The command MUST require confirmation that all storage pods have stopped, the backup is from the last epoch that went live and the independent audit evidence covers Section 4.11.1.
- The backup MUST match the SHA-256 digest recorded outside the bucket and pass the envelope, canonical payload and directory checks.
  The digest authenticates this copy even after key retirement ([Spec 7, Signatures](07-signatures.md#33-ssh-login-keys)).
- The command MUST verify every file in the audit directory as a signed audit event with its filename as the event ID.
  It accepts regular files only and never falls back to the live audit log.
- If the planner needs a second pass, both passes MUST yield the same sequence of signed event bodies.
- If both registry signatures verify, the writer MUST refuse unknown envelope or signature fields and any payload it cannot decode and validate.
  Replacing a newer schema could erase revocations.
  An envelope without a verifiable payload and signature pair supplies only a write precondition.
  A read error still stops the restore.
- The writer MUST refuse a different verified live epoch unless the operator confirms independent proof of rollback to that exact earlier epoch.
  Refuse a stale epoch confirmation if it does not name a verified live epoch distinct from the backup's.
- The writer MUST refuse a plan missing a fingerprint or revocation from the verified live registry, even after confirmed rollback.
- The writer MUST use a fresh epoch and writer token, increment the backup generation and put the restore event ID on each changed or added key.
- The writer MUST attempt one conditional write, create-only on confirmed absence or `If-Match` on the version read before planning.
- A lost reply or failed precondition MUST leave the outcome unknown unless a fresh verified read matches the entire proposal.

## 5. Discovery

A reader finds every byte of a repository by following a chain of direct `GET` requests from the repository's name to its manifest and then to the exact keys the manifest lists.
No repository read ever scans the bucket.
Gitea commit statuses live outside the manifest and take one direct `GET` by repository ID and commit.

```mermaid
flowchart LR
    addr["#lt;org#gt;/#lt;repo#gt;"]
    claim["names/#lt;org#gt;/#lt;repo#gt; (NameClaim)"]
    manifest["repos/#lt;id#gt;/manifest (Manifest)"]
    pack["repos/#lt;id#gt;/packs/#lt;ulid#gt;.pack and .idx"]
    wal["repos/#lt;id#gt;/wal/#lt;seq#gt;-#lt;ulid#gt; (SignedEntry)"]
    orphan["Unreferenced uploads (ignored)"]

    addr -->|"GET"| claim
    claim -->|"GET via repo_id"| manifest
    manifest -->|"GET via ObjectRef"| pack
    manifest -->|"GET via ObjectRef"| wal
    manifest -.->|"not referenced"| orphan
```

To read a repository addressed as `<org>/<repo>`, a pod follows four steps:

1. Issue a `GET` for `names/<org>/<repo>`, decode the `NameClaim`, and verify that its `repo_id` is a valid ULID.
   If the object is absent, the repository does not exist.
   A pod MAY reuse a `repo_id` it read earlier instead, under the rules in Section 5 of [Spec 6, Names and repository creation](06-names.md).
1. Issue a `GET` for `repos/<id>/manifest` and decode the `Manifest`.
1. Download any live pack (`repos/<id>/packs/<ulid>.pack`) and pack index (`repos/<id>/packs/<ulid>.idx`) listed in the manifest that the pod's local cache lacks, checking each object's byte size and SHA-384 digest against its `ObjectRef` before using the bytes ([Spec 4, Data formats](04-formats.md), [Spec 8, Git over HTTP](08-git-http.md)).
1. When reading WAL history, issue a `GET` for each `repos/<id>/wal/<seq>-<ulid>` listed in the manifest's `entries`, check its size and SHA-384 digest against its `ObjectRef`, and verify its signatures and key binding before trusting the decoded `Entry` ([Spec 7, Signatures](07-signatures.md)).

Direct `GET` requests also resolve `orgs/<org>/org` when checking whether an organization exists, `auth/signing-keys` when loading or refreshing public signing keys, `auth/signer-keys` when listing or changing the SSH keys that people sign commits with, `auth/ssh-login-keys` when reading the login registry, `auth/endorsements/<key-id>/<scope>` when verifying a signature by a revoked key, `auth/revocations` when reading token revocations, and `sessions/<id>/record` and `sessions/<id>/ended` when a browser session is used or ended ([Spec 9, Authentication and authorization](09-auth.md)).

Readers MUST NOT use `LIST` to discover packs, pack indexes, WAL entries, or checkpoints.
Listing a repository prefix fails in two ways.
First, some S3-compatible object stores offer eventually consistent `LIST` results, so a reader that lists `repos/<id>/packs/` after a push can miss a newly committed pack or see pack data before its index.
Second, `repos/<id>/packs/` and `repos/<id>/wal/` hold unreferenced objects uploaded by in-flight pushes and failed commits.
Listing those prefixes exposes partial or uncommitted writes instead of the atomic point-in-time state recorded in `repos/<id>/manifest`.

No reader discovers packs, WAL entries or checkpoints by listing the bucket.
`LIST` is permitted only for these purposes:

- Enumerating repositories by listing `names/` for the whole deployment, or `names/<org>/` for a single organization.
  The webhook sweep ([Spec 10, Webhooks](10-webhooks.md)) and compaction ([Spec 5, The write-ahead log and commit protocol](05-wal.md)) enumerate repositories this way.
  A repository exists only while a `NameClaim` points to it, so code that enumerates repositories MUST list `names/` and MUST NOT list `repos/`.
- Garbage collection, which lists `names/`, `repos/`, `probe/` and `sessions/` to find unreferenced objects older than the retention window, `repos/<id>/review-observations/` to find observations, and `repos/<id>/review/` to find review nodes named by neither the current tree nor the tree of the one observation that Section 7.2 selects, or left by an abandoned enable (Section 7).
- Reading the audit log, which lists `audit/` because nothing else names an event ([Spec 11, Audit log](11-audit-log.md)).
  Garbage collection MUST NOT delete under `audit/`.
- Revoking a signing key, which lists `names/` to enumerate repositories, lists `repos/<id>/wal/` only to read the `LastModified` of entries it found through the manifest and its checkpoints, lists `audit/` to find audit events and read their `LastModified`, and lists `auth/endorsements/<key-id>/` to find earlier endorsements ([Spec 7, Signatures](07-signatures.md)).

## 6. Unreferenced objects

Because margit never deletes objects inline when a write fails or a pod crashes, a healthy bucket normally contains objects that no live `NameClaim` or `Manifest` points to.
Leaving those objects behind is a deliberate safety trade.
Deleting an uploaded pack or WAL entry after a failed or timed-out compare-and-swap risks destroying bytes that a winning manifest now references, because a lost reply or a 412 does not prove the write failed ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).

Four kinds of unreferenced objects can exist in the bucket:

- Uploads from an incomplete or losing commit.
  A push or metadata update that fails after uploading `repos/<id>/packs/<ulid>.pack`, `repos/<id>/packs/<ulid>.idx`, or `repos/<id>/wal/<seq>-<ulid>`, or that loses the `repos/<id>/manifest` compare-and-swap, leaves those objects in place without removing them.
- Unnamed repositories from a crashed creation.
  Repository creation writes the first WAL entry and the first manifest under `repos/<id>/` before claiming `names/<org>/<repo>` ([Spec 6, Names and repository creation](06-names.md)).
  If creation fails or crashes before the `NameClaim` lands, the `repos/<id>/` prefix stays in the bucket with no name pointing to it, and the requested name remains free.
- Old startup probe objects.
  Every pod start creates four new `probe/<hex>` keys and leaves them behind after the startup probe completes ([Spec 2, The object store contract](02-object-store.md)).
- Packs that compaction replaced.
  Compaction writes a new pack and a checkpoint without deleting the packs it replaces ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).
  WAL entries it folds stay, because the checkpoint chain names them.

Browser session objects belong to no repository, and nothing names them either.
They matter until the session expires, so Section 7 has rules of their own for them.

These unreferenced objects are harmless to correctness.
Readers resolve repositories exclusively through `names/` and resolve packs and WAL entries exclusively through `repos/<id>/manifest`, so an unreferenced upload or unnamed repository is never served, replayed, or enumerated.
Every repository upload uses a fresh ULID and every probe uses a fresh 128-bit random suffix, so unreferenced objects never collide with future writes.
Their only cost is storage space until removal.

Garbage collection removes them once they are older than the retention window (Section 7).

## 7. Garbage collection

Garbage collection deletes an object only when no current state references it and it is older than the retention window, 7 days.
Inside the window, nothing that a manifest or the checkpoint chain ever named goes away, so a repository can be read back at any `seq` of the last week, less the delays described below.
The window also has to outlast every writer that might still commit an object it uploaded.
No writer sends a commit point later than 1 day after its first upload ([Spec 5, The write-ahead log and commit protocol](05-wal.md)), so an object 7 days old that nothing references never becomes live again.

That conclusion assumes something about the network, because a writer controls when it sends a manifest compare-and-swap and not when the store applies it.
If the store applied one 6 days after it was sent, the manifest could name a pack that garbage collection had already deleted.
The time a request spends on its way to the store and the clock difference described below must therefore add up to less than 6 days.
Each request times out after 10 seconds at the writer, but a proxy between the writer and the store could hold it for longer.

Age comes from the store's `LastModified` in LIST results, compared with the pod's clock.
A pod clock that runs ahead by minutes shortens the window by minutes, which the 6-day margin absorbs.
One pod runs garbage collection once an hour, under the maintenance lease and beside its compactions ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).
Correctness does not depend on the lease, because two runs at once delete only what each would delete alone.

| Key | Deleted when |
| --- | --- |
| `repos/<id>/packs/<ulid>.pack` or `.idx`, not in `Manifest.packs`, named in the `replaced` packs of a checkpoint on the chain | That checkpoint and the object are both older than the window |
| The same keys, not in `Manifest.packs` and named by no checkpoint on the chain | The object is older than the window |
| `repos/<id>/wal/<seq>-<ulid>`, not in the manifest and not on the chain | The object is older than the window, and either `<seq>` is above `Manifest.seq`, or the listing holds another entry at `<seq>` and the manifest or the chain names one there |
| `repos/<id>/checkpoints/<ulid>`, not on the chain | The object is older than the window |
| `repos/<id>/manifest` and every key above under `repos/<id>/`, when no `NameClaim` names `<id>` | Every object under the prefix, of any form, is older than the window |
| `probe/<hex>` | The object is older than the window |
| `repos/<id>/review/<ulid>`, in a named repository whose manifest has `review` | An observation older than the window shows it as unreferenced, and the current tree doesn't name it either (Section 7.2) |
| `repos/<id>/review/<ulid>`, in a named repository without review state | The object is older than the window, and the pod holds an `initial-` marker for the repository (Section 7.4) |
| `repos/<id>/review-observations/<ulid>`, in a named repository | A pass over the review nodes that judged by this observation or one with a higher ULID ended without an error, and the object is older than the window (Section 7.3) |
| `sessions/<id>/ended` | The session has expired and the object is older than the window |
| `sessions/<id>/record` | The session has expired, the object is older than the window, and `sessions/<id>/ended` is gone |

A replaced pack counts its age from the checkpoint that replaced it, because that is when it stopped being live.
Its own age counts too, because an operator may have just restored it from a backup, and a restore is a promise to keep it ([ADR 0066](../adr/0066-compaction-failures-and-gc-timing.md)).
A pack is always uploaded before the checkpoint that replaces it, so its own age matters only after a restore.
A pod that read the previous manifest just before the compaction may still download it.
The checkpoint is uploaded up to 60 seconds before the compare-and-swap that retires the pack is sent, and the store may apply that write later still.
A replaced pack therefore stays readable for 7 days less those 60 seconds, the delivery delay and the clock difference.

Nodes of a review index have further rules in Sections 7.2 and 7.4.
No checkpoint names a node, but the rule below that skips a repository covers nodes too.
In a repository whose manifest or checkpoint chain it can't read, garbage collection deletes nothing ([ADR 0072](../adr/0072-gc-memory.md)).

Garbage collection MUST follow these rules:

1. It MUST read the clock it judges ages by once, before it reads any claim or manifest.
   The 1-day bound on writers protects only an object compared with a time taken before the run saw the state that omits it.
   A clock read later, after a slow listing or a paused pod, could make an object that a writer committed during the run look old.
1. It MUST list `names/` and read every claim before it treats any repository as unnamed.
   If the listing or any claim fails to read, or a claim has a `schema_version` it does not know, it MUST NOT delete any unnamed repository in that run.
1. It MUST list `repos/` to the end after it read the claims, and before it deletes any unnamed repository.
   A claim has no checksum, so a flipped bit can leave it naming another valid ID, and the repository it named before then looks unnamed.
   If the listing fails partway, a claimed ID is missing from it, or two claims name one ID, it MUST NOT delete any unnamed repository in that run.
   Creation writes the manifest before the claim, so an intact claim always names a listed repository.
1. For a named repository, it MUST read the manifest before it lists `repos/<id>/`, and it MUST have read every checkpoint on that manifest's chain, in this run or an earlier one by the same pod, before it deletes anything there.
   Checkpoints are immutable, so it makes no difference whether the walk comes before the listing or after it.
   An object that a newer manifest references was then either live in the manifest it read or created after it, and so is younger than the window.
   If the manifest or any checkpoint fails to read or has an unknown `schema_version`, it MUST skip the repository.
   It MUST also skip a repository whose manifest has `schema_version` `1`, which has no checksum ([Spec 4, Data formats](04-formats.md), section 3.4), because a flipped bit may have removed a pack from it.
   The next write to the repository adds the checksum.
1. It MUST keep an entry at or below the manifest's `seq` unless the manifest or the chain names another entry at the same `seq`.
   Every `seq` up to the manifest's has exactly one committed entry, so an entry that is alone at its `seq` needs no lookup in the chain, and garbage collection doesn't have to hold the whole history in memory ([ADR 0072](../adr/0072-gc-memory.md)).
   When the committed entry is lost, an orphan at its `seq` stays.
1. It MUST list an object of a named repository again after the walk, and keep it if it is no longer older than the window.
   The walk can take hours on a long history, and an operator may have copied the object back in the meantime.
1. A checkpoint on the chain that is missing from the listing counts as younger than the window, so the packs it replaced stay.
1. It MUST NOT delete a key that does not match a form in this specification.
   It judges a `.pack` and its `.idx` each on its own, so one whose other half is gone is still found, and a failed delete is retried on the next run.
1. It MUST NOT delete under `audit/`, `names/`, `orgs/`, `auth/`, `events/`, `maintenance/` or `compat/`.
1. It MUST NOT read the manifest of an unnamed repository, which a crashed creation may never have written.
1. It MUST NOT delete an object of a browser session until 8 hours after the time in `<id>` and the expiry its record names have both passed.
   Without a record no pod accepts the session, so the time in `<id>` alone decides for a marker whose record is gone.
1. It MUST keep both objects of a session whose record it can't read, or whose record fails the checks of [Spec 4, Data formats](04-formats.md), section 5.8.
   The exception is a record of a known `schema_version` that names `<id>` and the fixed expiry, because its token key may have been removed since, and no pod accepts the session after that expiry whatever the MAC says.
1. It MUST list `sessions/<id>/` again after it read the record, and keep an object that is no longer older than the window.
1. It MUST delete the marker of a session before the record, and MUST NOT delete the record until a GET finds no marker.
   A listing can miss a marker, and a run can stop between the two deletes.
   In either case the record that says when the session expires is still there.

The manifest of an unnamed repository is the one contended object garbage collection deletes.
That is safe because no writer reaches a repository except through a `NameClaim`, and creation sends its claim within 1 day of its first upload ([Spec 6, Names and repository creation](06-names.md)).
A future rename or transfer MUST keep every repository named by a claim or a redirect at every step.

Unreachable objects inside a live pack are not garbage.
They stay until a purge, which is not specified yet.

### 7.1. Observations of review state

Nothing in the bucket says when a node of a review index stopped being referenced, and a backup can need the node for days after that.
Once a day, garbage collection therefore records the `review` of each named repository in an observation ([Spec 4, Data formats](04-formats.md), section 3.5.7).
A later run can then tell which nodes were already unreferenced at that time ([ADR 0094](../adr/0094-review-node-retention.md)).

- Garbage collection MUST take the time in the ULID of an observation before it reads the manifest that the observation records.
  A later time would claim that a tree was still current after a commit had replaced it.
- It MUST NOT write an observation unless the checksum of the manifest is valid, the signed entry at the manifest's `seq` matches its `review`, `marker` equals the marker it holds for the repository, and `through_seq` equals `seq`.
  A forged or rolled-back `review` would otherwise become evidence that the live nodes are garbage.
- It MUST NOT write an observation while a valid one is younger than 1 day.
  The age comes from the store's `LastModified`, like every age in this section.
- It MUST ignore an observation that Spec 4 refuses.
  An object that anyone with write access to the bucket can store would otherwise stop new observations.
- If it can't list the observations or read a recent one, it writes none in that run.
  A recent one that the listing names and a GET doesn't find counts as unread.
  The next run tries again.

Two runs at once can each write an observation, which is harmless.
A write with an unknown outcome isn't sent again, because the next run finds the observation or writes a new one.
Only a repository with review enabled gets observations ([Spec 4, Data formats](04-formats.md), section 4.7).

### 7.2. Unreferenced review nodes

A node that a commit replaced may still be needed by a backup that copied the manifest before that commit.
Its own age says nothing about that, because a node can be live for months and be replaced a minute ago.
Garbage collection therefore judges nodes by an observation that is itself older than the retention window.
A node that the observed tree doesn't name was unreferenced when the observation was made, or a commit had not named it yet.
The second case is ruled out by age, because a commit names only nodes of the tree it replaces and nodes it uploaded itself.
It sends its compare-and-swap at most 1 day after its first upload ([Spec 5, section 4](05-wal.md#4-time-bounds)), but the store can apply it later, and nothing in the protocol bounds that delivery delay.
The age also compares the store's clock with the clock of the pod that made the observation.
If the delivery delay and the clock difference together stay below the other 6 days of the window, a node uploaded by a commit that lands after the observation was less than 7 days old at the time of the observation, or not uploaded yet.
So a node that is old enough, and that neither the observed tree nor the current one names, never becomes live again.

The rules below are for a repository whose manifest has `review`.
Section 7.4 has those for a repository without it.

- Garbage collection MUST judge nodes by the newest valid observation whose `LastModified` is older than the window, and MUST NOT judge any without one.
  The newest is the one with the highest ULID.
  Two runs at once can read their manifests in the other order, and ULIDs from the same millisecond have no order in time, so its tree isn't always the one that was read last.
  That is harmless, because each tree was read after the time in the ULID of its own observation, and the ages below count from that time.
- It opens each observation as the listing names it, and MUST NOT collect the names of all observations first.
  Anyone with write access to the bucket can store any number of invalid ones, and their names could take all of its memory.
- A candidate is a node whose `LastModified` is more than 7 days before the time in the ULID of that observation.
  Garbage collection MUST NOT treat any other node as unreferenced.
- It lists `repos/<id>/review/` once and splits the candidates into batches at every millionth key.
  The key ranges stay fixed for the pass, so nodes that disappear don't move a later batch past nodes that it never judged.
- It MUST start a pass at a random batch and wrap around after the last one.
  A restart loses the pass, so with a fixed start, frequent restarts would keep the later batches from ever being judged.
- For each batch, it MUST read the manifest before it lists the nodes again.
  It MUST end the pass if the manifest fails a condition of Section 7.1 for writing an observation, or if its `through_seq` is below that of the observation.
- It MUST NOT treat a node as unreferenced if the current tree or the observed tree names it.
  It reads and checks every node of both trees, because a damaged branch hides the nodes below it.
  It reads one tree after the other and sends at most 32 requests at a time.
- It MUST check the nodes of both trees by the rules for the `schema_version` of the manifest it read for the batch ([Spec 4, Data formats](04-formats.md), section 3.5.15).
  The observation doesn't say which version its manifest had.
  A record that this version doesn't allow makes its node a damaged one.
- It MUST list `repos/<id>/review/` again after it read both trees, and MUST NOT delete a node unless that listing ends without an error and still shows the node as a candidate.
  Reading the trees can take long, and an operator may have restored a node in the meantime.
  It lists them also when the two trees name every candidate of the batch, so a listing that fails always ends the pass.
  Entries that arrive before a listing fails don't count, so no delete starts before the listing has ended.
- It MUST treat a listing of observations or nodes as failed if an object in it has no `LastModified`.
  Such an object would otherwise look older than every limit.
- If a listing or a read fails, or a node of either tree is damaged, it MUST end the pass and MUST NOT delete a node of that batch.
  Deletes from earlier batches stand, because each batch was checked on its own.
- A failed delete doesn't stop the others in its batch, but the pass ends after them.
  The next run judges a node that is still there again.
- It MUST NOT delete a node in a run that skips the repository under the rules of Section 7, or whose listing of `repos/<id>/` fails.
  This holds also when nothing else in the repository is up for deletion.
  The reverse doesn't hold, so a pass that fails or has no valid observation doesn't stop the deletes of other objects.
- It MUST NOT delete a node or an observation of an unnamed repository.

The second listing doesn't protect a node that is restored after it, because a `DELETE` has no condition.
An operator therefore restores a node only while no pod runs and no earlier request can still land ([ADR 0094](../adr/0094-review-node-retention.md#repairs-and-backups)).

Two runs at once can judge by different observations.
The one with the newer observation can delete nodes that only the older one names, and the other run then fails to read its observed tree and ends its pass.

### 7.3. Used observations

Once a pass has judged every node by an observation, that observation has nothing left to say.
Older ones say even less, because a newer one was already old enough to use.
Garbage collection then deletes them, so that a repository keeps about as many observations as the window has days.

- Garbage collection MUST NOT delete an observation unless a pass under Section 7.2 has ended without an error in the same run.
  A pass that found no candidate counts, because there was nothing to judge.
  After a failed pass, the next run needs the same observation again.
- After such a pass, it deletes the observation that the pass judged by and every one with a lower ULID, valid or not.
  An invalid one never becomes useful, and nothing else would remove it.
- It MUST NOT delete an observation that is not older than the window, or one with a higher ULID than the observation that the pass judged by.
  A write that the store applied late can have a low ULID and a recent `LastModified`.
  It stays until a later pass finds it older than the window.
- It MUST list the observations again after the pass, and MUST NOT delete any before that listing has ended without an error.
  A listing with an object that has no `LastModified` counts as failed, as in Section 7.2.
- It deletes them in the order of their ULIDs and MUST NOT delete another one after a delete that failed or whose outcome is unknown.
  The observation that the pass judged by therefore goes last.
  If an older valid one outlived it, the next run would judge by that one, and could fail to read its tree because this pass deleted some of the nodes.
- It holds at most a million names at a time and lists again for the next ones.
  It stops once it has deleted the observation that the pass judged by, because no later name is up for deletion.

A valid observation that the store applied late can outlive a newer one, because its own `LastModified` still keeps it.
The pass that judged by the newer one may have deleted nodes that only the tree of the late one names.
Once the late one is older than the window, it can be the newest that is, and garbage collection then fails to read its tree.
Each pass that has a candidate to judge ends with that error and deletes no node and no observation.
Garbage collection does not skip the late observation, because a tree it can't read may also mean that the bucket lost a live node.
This lasts until a valid observation with a higher ULID is older than the window.
The next pass judges by that one, and if it ends without an error, deletes the late one too.

A run that stops partway leaves the observation it judged by, so the next run repeats the pass and deletes the rest.
Two runs at once can delete the same observations, which is harmless, because a `DELETE` of a missing key succeeds and no ULID is used twice.
A run can also find an observation in a listing that another run deletes before the GET.
It then counts as unread, and the next run tries again.

### 7.4. Nodes of an abandoned enable

The commit that adds `review` to a manifest uploads its nodes first, like every commit.
If it then fails, the nodes stay and no manifest ever named them.
No backup can need them either, so their own age is enough to judge them by, and garbage collection needs no observation and no token key ([ADR 0094](../adr/0094-review-node-retention.md#deletion)).
The danger is a repository that only looks as if review was never enabled, because someone restored or changed its manifest.

- Garbage collection MUST NOT delete a node under this section unless the checksum of the manifest is valid, neither the manifest nor the signed entry at its `seq` has review state, and the marker it holds for the repository is `initial-<ulid>` with a valid ULID.
  A manifest that lost its `review` still has an entry that signs `review_sha384`, and that mismatch keeps the nodes.
  An older manifest from before review was enabled passes that check, so after a restore only the `restored-` marker keeps the nodes.
  A repository without a marker keeps them too, because the marker may be missing by mistake, and an enable needs one anyway.
- It MUST NOT delete such a node unless the node's `LastModified` is older than the window, measured from the clock reading that the run took before it read the manifest.
  An enable sends its compare-and-swap at most 1 day after its first upload ([Spec 5, section 4](05-wal.md#4-time-bounds)), but the store can apply it later.
  If that delivery delay and the clock difference together stay below the other 6 days of the window, the nodes of an enable that commits after the read are younger than the window, however long the run takes.
  Nothing in the protocol enforces that margin ([ADR 0094](../adr/0094-review-node-retention.md#deletion)).
- It splits the nodes into batches, starts at a random one, lists the nodes again before the deletes of each batch, and handles a failed listing or delete as Section 7.2 says.
  It reads the manifest once for all batches, because, within the same margin, no later commit can name a node that was older than the window when the run started.
- The rules of Section 7.2 for a skipped and for an unnamed repository apply here too.

Two runs at once can delete the same nodes, which is harmless.
A run that stops partway leaves the rest to the next one.

## References

This document uses the terminology and invariants of [Spec 1, Overview and terminology](01-overview.md) and references the companion specifications and architecture decision records below.

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- [Spec 1, Overview and terminology](01-overview.md).
- [Spec 2, The object store contract](02-object-store.md).
- [Spec 4, Data formats](04-formats.md).
- [Spec 5, The write-ahead log and commit protocol](05-wal.md).
- [Spec 6, Names and repository creation](06-names.md).
- [Spec 7, Signatures](07-signatures.md).
- [Spec 8, Git over HTTP](08-git-http.md).
- [Spec 9, Authentication and authorization](09-auth.md).
- [Spec 11, Audit log](11-audit-log.md).
- [Spec 13, Storage API](13-storage-api.md).
- [ADR 0007](../adr/0007-cas-probe.md).
- [ADR 0010](../adr/0010-wal-write-path.md).
- [ADR 0013](../adr/0013-orgs-and-repositories.md).
- [ADR 0075](../adr/0075-browser-sessions.md).
- [ADR 0080](../adr/0080-account-provisioning.md).
- [ADR 0094](../adr/0094-review-node-retention.md).
