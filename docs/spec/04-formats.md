# 4. Data formats

- Status: draft
- Updated: 2027-01-02

## Abstract

This document specifies the byte format of every object margit writes to a bucket and the rules for evolving those formats over time.
All structured objects are encoded as Protocol Buffers (`proto3`) in package `margit.v1`, while Git packfiles and pack indexes are stored as raw Git bytes.
Contended objects carry a schema version and a random writer token, object references pin target bytes with a size and a SHA-384 digest, and write-ahead log entries keep signatures outside the signed payload so verifiers never re-encode a message.

## 1. Introduction

Every structured object in a margit bucket is a Protocol Buffers (`proto3`) message in package `margit.v1` ([ADR 0008](../adr/0008-protobuf-formats.md)).
We chose one binary encoding for all metadata objects so implementations carry one parser and so unknown fields survive a rewrite.
A pod that decodes a manifest, updates its refs, and re-encodes it keeps fields added by a newer release, whereas a text format such as JSON typically drops fields a decoder does not know.

Git packfiles and pack indexes are not wrapped in protobuf.
margit stores `.pack` and `.idx` objects in Git's own binary formats, unchanged, so a pod downloads them straight into its local bare repository after checking their digests.
The startup probe object at `probe/<hex>` holds fixed-length opaque test payloads and carries no schema ([Spec 2, The object store contract](02-object-store.md)).

The table below maps every bucket object defined in [Spec 3, Bucket layout](03-bucket-layout.md) to its byte format.

| Bucket key | Byte format | Write mode |
| --- | --- | --- |
| `repos/<id>/manifest` | `margit.v1.Manifest` | Create-only, then CAS |
| `repos/<id>/wal/<seq>-<ulid>` | `margit.v1.SignedEntry` | Create-only |
| `repos/<id>/packs/<ulid>.pack` | Git packfile (raw bytes) | Create-only |
| `repos/<id>/packs/<ulid>.idx` | Git pack index (raw bytes) | Create-only |
| `compat/statuses/<repo-id>/<sha>` | `margit.v1.CommitStatuses` | Create-only, then CAS |
| `names/<org>/<repo>` | `margit.v1.NameClaim` | Create-only |
| `orgs/<org>/org` | `margit.v1.Organization` | Create-only |
| `auth/accounts` | `margit.v1.SignedAccountDirectory` | Create-only, then CAS |
| `auth/signing-keys` | `margit.v1.KeySet` | Create-only, then CAS |
| `auth/signer-keys` | `margit.v1.SignedSignerKeys` | Create-only, then CAS |
| `auth/ssh-login-keys` | `margit.v1.SignedSSHLoginKeys` | Create-only, then CAS |
| `auth/revocations` | `margit.v1.Revocations` | Create-only, then CAS |
| `auth/endorsements/<key-id>/<scope>` | `margit.v1.SignedEndorsement` | Create-only |

Every Git object ID in these formats is a 40-character lowercase hexadecimal SHA-1 string, not all zeros.
SHA-256 Git repositories are not specified yet.
Appendix A holds the normative `.proto` definitions for every message in this document except `Revocations`.
`Revocations`, `SubjectRevocation`, and the non-bucket wire formats `AccessToken`, `SignedToken`, `LoginState`, `ReviewConfirmation`, `MergeTicket`, `MergeConfirmation`, `SSHLoginConfirmation`, `RefPolicyConfirmation`, `AdmissionRequest`, and `Principal` are defined in [Spec 9, Authentication and authorization](09-auth.md).

## 2. Common fields

Three patterns repeat across the `margit.v1` messages because every contended object and every bucket pointer faces the same object-store failures.
Contended objects share `schema_version` and `writer_token`, and every pointer to a write-once object uses `ObjectRef`.

### 2.1. Schema version

`Manifest`, `NameClaim`, `Organization`, `KeySet`, and `Revocations` each carry `uint32 schema_version` as field `1`.
`CommitStatuses` and `SSHLoginKeys` carry `uint64 schema_version` as field `1` so that a version above 32 bits cannot narrow to `1`.
The non-bucket wire messages `AccessToken`, `LoginState`, `ReviewConfirmation`, `MergeTicket`, `MergeConfirmation`, `SSHLoginConfirmation`, `RefPolicyConfirmation`, and `AdmissionRequest` also carry `uint32 schema_version` as field `1` ([Spec 9, Authentication and authorization](09-auth.md)).
In this specification, `schema_version` is `2`, `3`, `4` or `5` for `Manifest` (Sections 3.4 to 3.7), `1`, `2`, `3`, `4` or `5` for `LoginState`, and `1` for every other message.
Version `2` of `LoginState` is for a sign-in that ends in an approval ([Spec 9, Authentication and authorization](09-auth.md), section 7.4).
The routes that write and accept it are off by default.
Version `3` is for a sign-in that ends in a merge.
The routes that write and accept it require browser merges on storage ([Spec 9](09-auth.md), Section 8.9).
Version `4` carries the SSH login registry epoch for a sign-in to manage login keys.
Version `5` names the repository for a branch protection edit.
Only the reader is available in this release (Section 6.2).

A writer MUST set `schema_version` to `5` when registering an automatic version or replacing a `Manifest` of version `5` (Section 3.7), to `4` when encoding any other `Manifest` with `ref_policy` or the `LoginState` of a sign-in for SSH login keys, to `3` when encoding any other one with only `review` or the `LoginState` of a sign-in that ends in a merge, to `2` when encoding any other `Manifest` or the `LoginState` of a sign-in that ends in an approval, and to `1` when encoding any other of these messages.
A reader MUST refuse a message whose `schema_version` is `0` or any value it does not recognize.
When a pod refuses a repository's manifest for an unknown schema version, it MUST refuse to serve that repository.

Refusing unknown versions fails closed on incompatible changes.
A future release that changes the meaning of an object, such as adding a redirect to `NameClaim`, raises `schema_version` so an older pod stops rather than acting on stale logic.
Write-once WAL entries do not carry `schema_version`, because they are typed through a `oneof` body that lets older readers skip entry types they do not recognize.

### 2.2. Writer token

`Manifest`, `NameClaim`, `Organization`, `KeySet`, `Revocations`, `SSHLoginKeys`, and `CommitStatuses` each carry `bytes writer_token` as field `2`.
A writer MUST fill `writer_token` with 16 fresh random bytes on every write.

Object-store versions are opaque strings, and on S3 and S3-compatible stores the version is the ETag ([Spec 2, The object store contract](02-object-store.md)).
ETags are derived from object content, so two writes that carry identical bytes can receive the same ETag.
If a repository moves from state A to state B and later returns to state A, a stalled writer holding state A's ETag could pass an `If-Match` check against the newer state and overwrite concurrent commits.
Putting 16 fresh random bytes into every write keeps each serialized payload distinct, so versions do not repeat when logical fields revert.

`NameClaim` and `Organization` carry `writer_token` even though current writes are create-only, because later features will rewrite them with compare-and-swap.
WAL entry references in `Manifest.entries` carry no separate writer token.
Each WAL object key (`repos/<id>/wal/<seq>-<ulid>`) already includes a fresh ULID per write attempt, so the key identifies the writer's commit during read-back ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).

### 2.3. ObjectRef

`ObjectRef` names a write-once object in the bucket and pins its exact bytes.
`Manifest` and `Push` use `ObjectRef` for every pack, pack index, and WAL entry.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `key` | `string` | Bucket key of the referenced object. |
| 2 | `size` | `uint64` | Exact length of the object in bytes. |
| 3 | `sha384` | `bytes` | Raw 48-byte SHA-384 digest of the object's bytes. |

Before using the bytes of any object fetched through an `ObjectRef`, a reader MUST verify that the byte count equals `size` and that the SHA-384 digest of the fetched bytes equals `sha384`.
If either check fails, the reader MUST reject the object as corrupt and MUST NOT install it in the local cache or decode it.
Checking both size and hash catches truncated downloads, bit errors, and unexpected substitutions before they reach Git or a WAL consumer.
We use SHA-384 across object hashes, key IDs, and ECDSA signatures to align with CNSA 2.0 ([ADR 0008](../adr/0008-protobuf-formats.md)).

## 3. Manifest

`Manifest` lives at `repos/<id>/manifest` and is the only mutable object inside a repository's key prefix.
Every repository change becomes visible at the single compare-and-swap that replaces this object ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).

Because every commit reads and rewrites the manifest, we keep it small and leave out data that belongs elsewhere.
`Manifest` holds no WAL entry bodies, only `ObjectRef` pointers to the write-once `SignedEntry` objects above the latest checkpoint.
`Manifest` is not signed.
Readers verify the signed WAL entries instead, and check each entry's `repo_id` and `seq` against the key the manifest named ([Spec 7, Signatures](07-signatures.md)).
`Manifest` also carries no separate `HEAD` field and, in this specification, no repository name.
`HEAD` is derived from `default_branch` when a pod reconciles its local cache ([Spec 8, Git over HTTP](08-git-http.md)), and repository names live in `NameClaim` objects under `names/`.
Repository rename and transfer are not specified yet (the planned design records a pending name in the manifest).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `schema_version` | `uint32` | Format version, `5` once the repository has had an automatic version (Section 3.7), and otherwise `4` with `ref_policy`, `3` with only `review` and `2` without either. |
| 2 | `writer_token` | `bytes` | 16 random bytes, new on every write. |
| 3 | `seq` | `uint64` | Sequence number of the newest committed WAL entry. |
| 4 | `refs` | `repeated Ref` | Live Git refs, sorted in ascending byte order by `name`, with no duplicates. |
| 5 | `packs` | `repeated Pack` | Live Git packs that hold the repository's objects. |
| 6 | `entries` | `repeated ObjectRef` | WAL entries above the latest checkpoint, ordered oldest first. |
| 7 | `default_branch` | `bytes` | Full branch ref name under `refs/heads/`, such as `refs/heads/main`. |
| 8 | `visibility` | `Visibility` | Repository visibility, unset for a new repository, which is private. |
| 9 | `checkpoint` | `ObjectRef` | The latest checkpoint (Section 3.3), unset before the first. |
| 10 | `sha384` | `bytes` | Checksum of the stored bytes before this field (Section 3.4). |
| 11 | `review` | `ReviewState` | Review state (Section 3.5), required in versions `3` and `5`, optional in version `4` and refused in versions `1` and `2`. |
| 12 | `ref_policy` | `RefPolicy` | Ref policy (Section 3.6), required in version `4`, optional in version `5` and refused in every other version. |

A reader MUST enforce these validation rules when decoding a `Manifest`:

- It MUST refuse a `schema_version` of `0` or any value it does not recognize.
- It MUST refuse a stored `schema_version` that is too large for a `uint32`, as a version it does not recognize.
  Protobuf decoders cut such a varint down to its low 32 bits, so version 4,294,967,298 would read as `2`.
- It MUST check the checksum as Section 3.4 describes, before it applies the rules below.
- It MUST refuse a manifest with `schema_version` `1` or `2` that has `review`, even an empty one.
- It MUST refuse a manifest with `schema_version` `3` whose `review` is missing or breaks a rule of Section 3.5.
- It MUST refuse a manifest with `schema_version` `1`, `2` or `3` that has `ref_policy`, even an empty one.
- It MUST refuse a manifest with `schema_version` `4` whose `ref_policy` is missing or breaks a rule of Section 3.6.
- It MUST refuse a manifest with `schema_version` `4` that has a `review` that breaks a rule of Section 3.5.
- It MUST refuse a manifest with `schema_version` `5` whose `review` is missing or breaks a rule of Section 3.5.
- It MUST refuse a manifest with `schema_version` `5` that has a `ref_policy` that breaks a rule of Section 3.6, even an empty one.
- It MUST refuse a manifest where a field in the table above has a wire type other than that of its type.
  Protobuf decoders treat such a field as an unknown one, so the other rules would miss it.
- It MUST refuse `refs` that are not sorted in ascending byte order by `name` or that contain duplicate `name` values.
- It MUST refuse any ref whose `name` fails Git's ref-name rules.
- It MUST refuse `refs` where one ref `name` is a directory prefix of another, such as `refs/heads/a` and `refs/heads/a/b`.
- It MUST refuse any ref whose `oid` is not exactly 40 lowercase hexadecimal characters or is all zeros.
- It MUST refuse a `default_branch` that is not of the form `refs/heads/<name>`, where `<name>` passes Git's branch name rules (`git check-ref-format --branch`).

A writer keeps the unknown fields of the manifest it read (Section 6), but the fields in the table above are known.
Among the unknown fields they would pass the writer's checks.
Protobuf encoders can write unknown fields after the known ones, and decoders use the last value of a field, so a reader would get a value that nobody checked.
A second `schema_version` could turn a version `4` manifest into version `2`.

- A writer MUST NOT write a manifest that has a field in the table above among its unknown fields.

`default_branch` does not have to appear in `refs`.
A newly created repository has an empty `refs` list and a valid `default_branch`, and a push may delete the default branch, leaving `HEAD` pointing at an unborn branch ([Spec 6, Names and repository creation](06-names.md), [Spec 8, Git over HTTP](08-git-http.md)).

Readers MUST NOT refuse a `Manifest` for any `visibility` value.
Every value other than `VISIBILITY_PUBLIC` (`2`), including `VISIBILITY_UNSPECIFIED` (`0`) and unknown values, MUST be treated as private, so unrecognized values fail closed instead of exposing a repository.
When changing visibility, writers MUST store only `VISIBILITY_PRIVATE` (`1`) or `VISIBILITY_PUBLIC` (`2`).
Encoding a `Manifest` does not reject unknown `visibility` values, so a value written by a newer release survives a compare-and-swap rewrite by an older pod.
Authorization rules for private and public repositories are specified in [Spec 9, Authentication and authorization](09-auth.md).

### 3.1. Ref

`Ref` pairs a Git reference name with the object ID it points to.
Git permits ref names that are not valid UTF-8, while protobuf `string` fields require UTF-8 and `proto3` forbids `bytes` as a map key.
Storing refs as a sorted repeated message with `bytes name` represents every valid Git ref name without loss ([ADR 0008](../adr/0008-protobuf-formats.md)).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `name` | `bytes` | Full Git ref name, such as `refs/heads/main`. |
| 2 | `oid` | `string` | 40-character lowercase hexadecimal SHA-1 object ID, not all zeros. |

Writers MUST sort `Manifest.refs` by `name` in ascending byte order and MUST NOT include duplicate names.

### 3.2. Pack

`Pack` groups the two write-once objects that make up one Git packfile.
Both objects share one ULID in their keys, `repos/<id>/packs/<ulid>.pack` and `repos/<id>/packs/<ulid>.idx`, and each carries its own `ObjectRef` so a pod verifies the size and SHA-384 digest of both files before adding them to its local cache.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `data` | `ObjectRef` | Reference to the `.pack` object. |
| 2 | `index` | `ObjectRef` | Reference to the `.idx` object. |

### 3.3. Checkpoint

A manifest that listed every WAL entry since the repository was created would grow with every push, and every commit rewrites it.
So compaction moves the descriptors of older entries out of `Manifest.entries` into a `Checkpoint`, a write-once object at `repos/<id>/checkpoints/<ulid>`.
Each checkpoint names the one before it, and the manifest names the latest, so a reader that starts at the manifest and follows `previous` reaches every committed entry.
Compaction is specified in [Spec 5, The write-ahead log and commit protocol](05-wal.md), and garbage collection in [Spec 3, Bucket layout](03-bucket-layout.md).

A checkpoint also records the packs that the same compaction took out of the live set.
Those packs are no longer needed for reads, but a pod that read the previous manifest may still be downloading them.
The checkpoint's upload time is when they went out of use, which a pack's own upload time can't tell.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `schema_version` | `uint32` | Format version, `1` in this specification. |
| 2 | `repo_id` | `string` | The ULID of the repository the checkpoint belongs to. |
| 3 | `entries` | `repeated ObjectRef` | WAL entries folded out of the manifest, ordered oldest first. |
| 4 | `replaced` | `repeated Pack` | Packs taken out of the live set by the compaction that wrote this checkpoint. |
| 5 | `previous` | `ObjectRef` | The previous checkpoint, unset for the first. |

`Checkpoint` carries no writer token, because it is written once with a create-only write and never rewritten.
Like the manifest, it is not signed.
The entries it names are, and a reader checks each one against its key as for entries the manifest names ([Spec 7, Signatures](07-signatures.md)).

A reader MUST enforce these rules before it trusts a `Checkpoint`:

- It MUST refuse a key that is not `repos/<id>/checkpoints/<ulid>`, where `<id>` is the repository being read and `<ulid>` is a valid ULID, before it sends any request.
  The key comes from an unsigned manifest or checkpoint, and this check stops one from naming an object of another repository.
- It MUST refuse bytes whose length or SHA-384 digest differs from the `ObjectRef` that named them.
- It MUST refuse a `schema_version` of `0` or any value it does not recognize.
- It MUST refuse a `repo_id` that is not a valid ULID or that differs from the repository being read.

### 3.4. Checksum

Every other object that a manifest leads to has its SHA-384 recorded where it is named.
Nothing names the manifest by hash, so it carries its own.
Without one, a single flipped bit can turn the tag of a `packs` or `entries` field into that of an unknown field, and the manifest still decodes, short of one pack.
Garbage collection would then delete that pack ([Spec 3, Bucket layout](03-bucket-layout.md), section 7).

A writer encodes the manifest without `sha384`, and appends the field as the last 50 bytes of the object.
Those bytes are the tag `0x52`, the length `0x30`, and the 48-byte SHA-384 of every byte before the tag.
A reader checks the bytes it fetched, because encoding the decoded message again can produce other bytes (Section 4.1).

| `schema_version` | Reader |
| --- | --- |
| `2`, `3`, `4` or `5` | Refuses the manifest as corrupt unless its last 50 bytes are the field described above and the digest matches. |
| `1` | Accepts a manifest without `sha384`, and refuses one with it as corrupt, even if the field is empty. |

Version `1` is the format from before the checksum.
The next write to the repository stores version `2`.
A version `1` manifest with a checksum is a damaged version `2` manifest, because one flipped bit can turn the tag of `seq` into a second `schema_version`.

The checksum finds damage, not forgery.
A bucket writer can compute it, and the signed state hash covers that case ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 2.1).

- A writer MUST store `sha384` as the last 50 bytes of every `Manifest`, computed over all the bytes before it.
- A reader MUST refuse a version `2`, `3`, `4` or `5` manifest whose last 50 bytes are not a `sha384` field that matches the bytes before it.
- A reader MUST refuse a version `1` manifest that has a `sha384` field, even an empty one.
- A writer MUST NOT carry the `sha384` of a manifest it read into the one it writes.

### 3.5. Review state

A repository with review enabled records who introduced each commit in an index beside its manifest ([ADR 0087](../adr/0087-review-storage.md)).
`ReviewState` names that index.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `marker` | `string` | The marker set when review was enabled, always `initial-<ulid>`. A `restored-<ulid>` marker exists only in the operator's marker file, never in a manifest. |
| 2 | `through_seq` | `uint64` | The last `seq` up to which the index is complete. |
| 3 | `root` | `ObjectRef` | Reference to the root node of the index. |

A version `3` manifest always has `review`.
A version `4` manifest, for a repository with a ref policy (Section 3.6), has it only if review is enabled.
A version `5` manifest (Section 3.7) always has it.
A pod from before version `3` keeps unknown fields but would push without updating the index, so it has to refuse the whole manifest.
A version `1` or `2` manifest with `review` is therefore corrupt.

- A writer MUST NOT write a version `1` or `2` manifest with `review`, and MUST NOT drop `review` to write one.
- A writer that replaces a version `3` manifest MUST keep `review` and write version `3`, except when setting a ref policy (Section 3.6) or registering an automatic version (Section 3.7).

Enabling review turns a version `2` manifest into version `3` (Section 4.7).

An entry signs a hash of the review state (Section 4.2), and only valid review state has one.

- It has no unknown field, including in `root`.
  The hash doesn't cover such a field, so a reader that ignored it would trust unsigned bytes.
- `marker` is `initial-` followed by a ULID as Section 3.5.1 spells it.
- `through_seq` is at least `1` and at most the manifest's `seq`.
  A lower value than `seq` is valid, because commits after a restore leave `review` as it is.
  Such an index is incomplete, and the hash check says nothing about that.
- `root` has the `key` `repos/<id>/review/<ulid>` in the repository being read, a `size` of 1 to 16,384 and a `sha384` of 48 bytes.

A reader MUST treat a `ReviewState` that breaks any of these rules as one without a hash, and a writer MUST NOT sign a hash for it.

Sections 3.5.8, 3.5.9, 3.5.11 and 3.5.12 define the values of the records that have one.
Section 3.5.15 defines two more kinds of record, which only the index of a version `5` manifest can hold.

#### 3.5.1. Index keys

The index is a sorted set of records, and every record has a binary key ([ADR 0089](../adr/0089-review-index.md)).
The first byte of a key is the kind of record, and the values that identify the record follow it.
Keys sort in ascending byte order, so all records of one kind are adjacent.
Within one kind of version record, those of one pull request are adjacent too.
Automatic versions (Section 3.5.15) are a kind of their own, and records of other kinds can sort between them and the versions in the table below.
A reader that needs every version of a pull request therefore has to read both kinds.

| First byte | Kind | Bytes after the first | Key size |
| --- | --- | --- | --- |
| `0x01` | Introducer | Commit OID, then account ID or `unattributed` | 67 or 53 |
| `0x02` | Ref | Raw SHA-384 digest of the full ref name | 49 |
| `0x03` | Pull request | Pull request ID | 27 |
| `0x04` | Version | Pull request ID, version ID | 53 |
| `0x05` | Approval | Pull request ID, version ID, account ID of the reviewer | 79 |
| `0x06` | Withdrawal | Pull request ID, version ID, account ID of the reviewer | 79 |
| `0x07` | Account operation | Account ID of the caller, operation ID | 53 |
| `0x08` | Forge operation | Forge client ID, one zero byte, operation ID | 29 to 92 |
| `0x09` | Check result | Commit OID, then raw SHA-384 digest of the context, one zero byte and the reporter's subject | 89 |

An OID is its 40 ASCII characters (Section 1), and every ID except the forge client ID is a ULID as 26 ASCII characters.
A ULID here is uppercase Crockford base32 with a first character from `0` to `7`, so each ID has one spelling.
A forge client ID is 1 to 64 characters from `a-z`, `0-9` and `-`.
It is the only value of variable length with another value after it in the key, and it can't hold the zero byte that ends it.

The first bytes `0x0a` and `0x0b` belong to the records of Section 3.5.15.
They are unknown first bytes in the index of a version `3` or `4` manifest.
In the index of a version `5` manifest they are known, and the rules for keys and nodes apply to them as to every other kind.

The context of a check result is the name of the check, 1 to 255 bytes of UTF-8 without control characters (U+0000 to U+001F and U+007F to U+009F).
Names are compared byte for byte.
The reporter is the subject of a service account, `serviceaccount:<name>` ([Spec 9, Authentication and authorization](09-auth.md), section 3).
Neither can hold a zero byte, so two different pairs never give the same input to the digest.

The literal `unattributed` is 12 lowercase ASCII characters, and no account ID can equal it.
It records that an introducer of the commit is unknown, which rules out independent review of that commit.
A push records it for a commit it introduces in either of these cases.

- The push has no human account, as with a service account or workload.
- The repository already has the commit, but no introducer record for it.
  This holds even when the account of the push is known, because someone else can have introduced the commit earlier, such as before review was enabled.
  A record of that account alone would hide the earlier introducer.

An empty account ID is an error, so a lost value never turns into that statement or into a shorter key.

Two values of the wrong length can add up to a key of the right length that names another record.
A writer therefore checks each value before it joins them.

- A writer MUST refuse to build a key from a value that breaks the rules above, or from a ref name that a manifest can't hold (Section 3).
- A reader MUST refuse a key with an unknown first byte, a value that breaks the rules above, or bytes missing or left over.

A reader can't tell which ref name a digest came from, so it accepts any 48 bytes after `0x02`.
It also accepts any 48 bytes after the OID of a check result key, and compares them once it has decoded the value (Section 3.5.12).

#### 3.5.2. Index nodes

The index is a B-tree, and each of its nodes is one `ReviewNode` in a write-once object at `repos/<id>/review/<ulid>`.
A commit that changes a record writes new copies of the nodes from that leaf up to the root, and every other node stays as it is.
Leaves hold the records and have level `0`.
A branch holds references to nodes one level below it.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `schema_version` | `uint64` | Format version, `1` in this specification. |
| 2 | `repo_id` | `string` | The ULID of the repository the node belongs to. |
| 3 | `level` | `uint64` | Distance from the leaves, `0` to `8`. |
| 4 | `records` | `repeated ReviewRecord` | The records of a leaf, in ascending order of `key`. |
| 5 | `children` | `repeated ReviewChild` | The children of a branch, in ascending order of `first_key`. |

Protobuf decoders cut a varint that is too large for a `uint32` down to its low 32 bits.
Version 4,294,967,297 would then read as `1`, so `schema_version` and `level` are `uint64`.

`ReviewRecord` is one record.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `key` | `bytes` | The key (Section 3.5.1). |
| 2 | `seq` | `uint64` | The WAL sequence number of the record. |
| 3 | `value` | `bytes` | An encoded message with the rest of the record (Sections 3.5.8, 3.5.9, 3.5.11 and 3.5.12). |

The kind of record decides which of these fields it has.
An introducer or a ref is only a sequence number, so it has no `value`.
A pull request has no `seq`, because its first version carries one.
Every other kind has both.

`ReviewChild` names one child.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `first_key` | `bytes` | The first key in the child. |
| 2 | `node` | `ObjectRef` | Reference to the child. |

A lookup reads one path from the root to a leaf and never sees the rest of the tree.
A record in the wrong node would look like a missing one, so the reader checks on the way down that each node covers the keys its parent says it does.
The range of a child starts at its `first_key` and ends before the `first_key` of the next child.
The last child ends where its parent ends, and the range of the root has no end.

The root can have any level, because nothing names its level.
Only the root can be a leaf without records, which is the index of a repository without any.

A reader MUST enforce these rules before it uses a `ReviewNode`:

- It MUST refuse a node of more than 16,384 bytes before it decodes it.
  This bounds the memory that decoding takes.
- It MUST refuse a `schema_version` of `0` or any value it does not recognize.
- It MUST refuse a node with an unknown field, including one in a record, a child or an `ObjectRef`.
  A field that a reader ignores could change what the record means.
- It MUST refuse a `repo_id` that is not a valid ULID or that differs from the repository being read.
- It MUST refuse a `level` above `8`, and a node other than the root whose `level` is not one below that of its parent.
- It MUST refuse a leaf with `children`, and a branch with `records` or without `children`.
- It MUST refuse a branch other than the root with fewer than 30 `children`.
  Splitting a full node leaves at least 30 in each part.
- It MUST refuse a record of more than 4,096 encoded bytes, and one whose decoded form has a field its kind lacks or lacks a field its kind has.
  The size is the length of the record as it is stored in the node.
  If a field occurs twice, decoding keeps only the last value, so encoding the decoded record again can give a smaller size.
  A decoded `seq` of `0` or an empty decoded `value` counts as an absent field, even if the stored bytes hold it, because `proto3` decodes both forms to the same value.
  A pull request with an encoded `seq` of `0` and a ref with an encoded empty `value` are therefore valid.
- It MUST refuse a `key` or `first_key` that breaks the rules of Section 3.5.1, or that is not greater than the one before it in the node.
- It MUST refuse a node with a key outside its range, and a node other than the root whose first key is not the `first_key` in its parent.
- It MUST refuse a child whose `node` has a `key` other than `repos/<id>/review/<ulid>` in the repository being read, a `size` of `0` or more than 16,384, or a `sha384` that is not 48 bytes.

These rules leave `value` unchecked.

- A reader MUST NOT act on a `value` that it has not decoded and checked for the kind of its record.

#### 3.5.3. Lookups

A lookup finds the record with one exact key.
It starts from `root` and `through_seq` in a `ReviewState` that the reader has already authenticated, because nothing in the index itself is signed.
At each branch, the reader follows the last child whose `first_key` is not greater than the key, until it reaches a leaf.
It requests only the nodes on that path, at most nine, and checks the bytes of each against its `ObjectRef` before it decodes them (Section 2.3).

- A reader MUST refuse a `root` that has an unknown field or breaks the rules for a child's `node` (Section 3.5.2), and a `through_seq` of `0`, before it sends any request.
  Every other reference comes from a node that has passed these rules.
- A reader MUST refuse a leaf on the path that holds a record with a `seq` greater than `through_seq`.
  The index is complete up to `through_seq` and holds nothing later, so such a record does not belong to this index.

A record can be absent for two reasons.
The leaf that covers the key does not hold it, or the key sorts before the first `first_key` in the root, which no node covers.
In the second case the root alone proves it, and the reader requests nothing more.

An unreadable node proves nothing.
If a reader took it for an absent record, a damaged object could hide a withdrawal.

- A reader MUST NOT report a record as absent when a node on the path is missing, cannot be read or is refused.

The result describes the index at `through_seq`.
It does not show that the index is current, which takes a comparison with the `seq` of the manifest, and an approval record alone does not show that the approval counts.
A lookup also leaves the rest of the tree unchecked.

A push has to know which of its commits already have an introducer record, whoever the introducer is (Section 3.5.1).
The keys of these records start with `0x01` and the OID of the commit, and the account ID that follows is unknown to the reader.
The reader therefore looks for any key with that prefix, and one such record is enough.

The records of one commit can span several leaves, but the reader still needs only one path.
At each branch, it follows the first child whose `first_key` has the prefix.
If there is none, it follows the last child whose `first_key` sorts before the prefix, because only that child can hold such a record.
If no `first_key` sorts before the prefix either, the commit has no record.

A push can ask for 1,000 commits, and their paths share nodes.
The reader takes all of them down from the root together, reads each node once, and sends at most 32 requests at a time.
The rules above apply to every node it reads, and one refused node means no answer for any of the commits.

- A reader MUST NOT report that a commit has an introducer record unless it has found one in a leaf.
  A `first_key` with the prefix is not enough, because nothing has checked it against the child yet.
  A record reported in error would let a push name only its own account and hide an earlier introducer.

A commit without a record can be new, or the repository can have had it before review was enabled.
The index can't tell which.

A reader can also count the introducer records that a set of commits has together, up to a limit.
One record for each commit is not enough here, so the reader follows every child whose range can hold a key with one of the prefixes.
It reads each node once, sends at most 32 requests at a time, and counts a commit that it was given twice only once.
Once the count is over the limit, the reader stops and knows only that there are more records than the limit.
A refused node on the way to a count within the limit means no count, because a record in it would be missing from the number.
A registration counts the records of its proposed commits in this way ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.1).

A reader can also list the operation records of one forge client, a page at a time.
Their keys start with `0x08`, the client ID and the zero byte that ends it, so no other client's records are among them, and they follow in the byte order of the operation IDs.
The reader goes down to the first key behind the last operation ID of the page before, or to the client's first key, and reads on from leaf to leaf.
It stops at the first record that the page has no room for, which shows that more follow, or at the first key of someone else.
The number of nodes it reads therefore depends on the size of the page and not on the size of the index.
[Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.8, says what the reader does with these records.

#### 3.5.4. Splitting a node

A node outgrows its size limit when a commit adds records or children to it.
The writer then cuts it in two between records or children, near the middle of its encoded bytes, and cuts each part again until every part fits.
It cuts by size because records range from about 50 to 4,096 bytes, so half of the records can be nearly all of the bytes.
The parts have the level of the node they replace.
Splitting the root puts a new root one level above the parts.

No child takes more than 221 bytes, so a branch over 16,384 bytes has at least 74 of them.
A cut near the middle leaves at least 30 on each side, which is where the lower limit of Section 3.5.2 comes from.

A new record goes into the leaf that a lookup of its key reaches.
If the key sorts before every key in the index, it goes into the first leaf, and the first `first_key` in every branch on the path to that leaf becomes the new key.
In any other node, a key before the `first_key` belongs to the node before it.
Lowering the `first_key` there would send lookups for later keys of the node before it to the wrong leaf, which would report existing records as absent.

- A writer MUST refuse to build a node that breaks the rules of Section 3.5.2.
  They also hold across a cut, so a key repeated on both sides of it is refused.
- A writer MUST refuse a key that sorts before the `first_key` its parent had for the node, unless every node on the path from the root is the first child of its parent.
- A writer MUST refuse a change that needs a node above level `8`.

#### 3.5.5. Checking the whole index

A lookup can succeed while a node elsewhere in the tree is missing or damaged.
A check of the whole index finds such a node, and it also yields the object key of every node the tree names.
It starts from the same authenticated `root` and `through_seq` as a lookup (Section 3.5.3), and follows every child of every branch.

The rules for keys and levels also mean that the check ends and meets each object once.
Each step down lowers the level by one, and two children of one level never have the same first key, so they can't name the same valid node.

- A reader that checks the whole index MUST refuse it if any node that `root` leads to is missing, cannot be read or breaks a rule for the nodes of a lookup (Sections 3.5.2 and 3.5.3).
- A reader MUST NOT take the nodes it found before such a refusal for all nodes of the index.
  Garbage collection that did so could delete live nodes, because the nodes below an unreadable branch would look unreferenced.

The result describes the tree under `root`.
It does not show that `root` is still the current one, and it leaves every `value` unchecked.
[Spec 3, Bucket layout](03-bucket-layout.md), section 7.2, says which nodes garbage collection deletes.

#### 3.5.6. Changing records

A commit adds records to the index and replaces those whose key it already holds, except introducers, pull requests and versions.
It never removes one.
A push can introduce 1,000 commits, and their records often share leaves and always share the root.
The writer therefore applies all records of a commit together.
It takes them down from the root, reads each node on their paths once, and sends at most 32 requests at a time.

It then builds the changed leaves, the branches above them, and last the root.
Each new node has a key with a fresh ULID, and a branch keeps its reference to every child that did not change.
The old nodes stay as they are, so a reader that started from the old root still finds the old index.
The writer builds every node before the first upload, the pack of a push included, so a change that it refuses while it prepares the index leaves nothing in the bucket.
A retry builds its nodes after the uploads of the earlier attempts.
A commit without records keeps the root it has.

A push that loses its compare-and-swap prepares the index again from the newer manifest ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 6.1).
Most of the tree is usually the same, so the writer MAY use the bytes of a node that an earlier attempt of the same push read.
Node keys are never reused, so these bytes can't be out of date, but the newer tree can name the same key with another digest or range.
The writer keeps at most 16 MiB of nodes for later attempts, because a large push can read many.
Once the limit is reached, each attempt reads the nodes that were not kept from the store again.

A push first looks up which of its commits have an introducer record, and then changes the index on many of the same paths.
An attempt reads such a shared node once, even if the 16 MiB are full.
It holds the nodes of the lookup that found no room until the change is prepared, and no later attempt gets them.
The 16 MiB don't include these nodes.
The limit of 1,000 commits bounds them, because the lookup reads one path for each commit.
With at most 9 levels and 16 KiB for each node, they take at most 125 MiB, and less in an index with fewer levels.

Every push that changes the index needs the root, whatever commits it introduces.
The writer MAY therefore read the root while it finds those commits, but no node below it.
The root then counts as a node of the lookup, so the attempt reads it once and holds it in the same way.
A push that fails before it needs the root has then sent at most one extra request, because a kept copy or a cancellation can avoid it.
If the writer can't find the commits, it cancels the read and reports why the search failed.
If only the root can't be read, the writer refuses the change as below.

A registration MAY keep the nodes of its own lookups for its commit in the same way and under the same limit.
Past the 16 MiB, it holds at most 1 MiB more, the nodes that its lookups read first, until its commit has prepared the change.
The commit changes at most two of these paths, and 1 MiB has room for at least seven.
An approval, a withdrawal, a merge and a merge cancellation keep the nodes of their lookups in the same way, from the first lookup of the receipt to the last attempt.
A check report does so from the first lookup of the current result.
An approval can read 1,000 paths to introducer records, so the writer first looks up the operation record and the approval record.
Their paths are the ones that the commit changes, so an attempt reads each node on them once, even if the 16 MiB are full.
Nodes past both limits aren't kept, and the commit reads those it needs from the store again.
A lookup that fails drops every node that was kept, so the next one reads its whole path from the store.

- A writer MUST refuse a change if a node on the path to one of its records is missing, cannot be read or breaks a rule of Section 3.5.2 or 3.5.3.
  Building on a damaged node would give its contents a new and valid digest.
- A writer that uses the bytes of a node again MUST check them against the reference and the parent that name the node in the current attempt, as if it had read them from the store.
- A writer MUST NOT keep the bytes of a node for a later read unless their size and digest match the reference that led to the node.
  A node can be damaged on its way from an intact object, and an attempt that used those bytes again would fail although the store is healthy.
  The writer can't rely on an error to tell it, because a count that has passed its limit ends without one.
- A writer MUST refuse a change that has two records with the same key.
  Only one of them could stay, and nothing says which.
- A writer MUST give each record it adds or replaces the `seq` of its own commit, except a pull request, which has none.
  That number is the new `through_seq`, so readers would refuse a later one, and an earlier one would name a commit that did not write the record.
- A writer MUST keep the `seq` of an introducer record that the index already holds.
  An account can introduce the same commit twice, if every branch that reaches it is deleted in between.
  The record names the first push that recorded the account as an introducer, so a later push doesn't change it ([ADR 0087](../adr/0087-review-storage.md#index)).
- A writer MUST refuse a change that would replace a pull request or version record, even with the same values.
  An approval counts for the registered commits and excludes the registered opener, so neither can change afterwards.
- A writer MUST refuse a change with records if the current `through_seq` is `18446744073709551615`, the largest `uint64`.
  No later `seq` exists for the commit, and a pull request record has no `seq` of its own that would show it.

To change the index, the writer reads only the nodes on the paths to its records.
A push also reads the paths that show which of its commits already have an introducer record (Section 3.5.3), and these can end in leaves that it doesn't change.
A damaged node on any of these paths makes the commit fail, but damage elsewhere in the index does not.

An index is useful only while it is complete, so a commit can extend it only if no earlier commit is missing from it ([ADR 0087](../adr/0087-review-storage.md)).

- A writer MUST NOT change `review` if its `through_seq` differs from the `seq` of the manifest that the commit replaces, or if the writer holds a `restored-` marker for the repository.
  The first case means that an earlier commit left its records out, and a higher `through_seq` would hide that.
  In the second case, a restore can have dropped records.
- If `through_seq` equals the `seq` of the manifest that a commit replaces and the writer holds no `restored-` marker for the repository, the writer MUST refuse the commit unless the marker it holds equals `marker` in `review`.
  This includes a writer that holds no marker or a malformed one.
  It can't tell whether a restore dropped records, and a commit that left `review` as it is would end review in the repository for good.
  The rule covers `SetDefaultBranch`, `SetVisibility`, `SetRefPolicy`, `RegisterPullRequest`, `RegisterVersion`, `RegisterAutomaticVersion`, `Approve`, `Withdraw`, `CancelMerge` and `ReportCheck` entries as well as pushes.
- A writer that changes `review` MUST set `through_seq` to the `seq` of its own commit, which MUST be one more than the `seq` of the manifest that the commit replaces.
  If a number were skipped, `through_seq` would vouch for a commit whose records nobody checked.
- A writer that raises `through_seq` for a push MUST write a ref record for every ref in `Push.updates`, deleted ones included, and MUST refuse a push without updates.
  A version is stale once either of its refs has moved, and a movement without a record would hide that.
- A writer that raises `through_seq` for a `SetDefaultBranch`, `SetVisibility` or `SetRefPolicy` entry MUST keep `root` as it is.
  These entries move no ref and introduce no commit, so they have no records.
  They still raise `through_seq`, because the next commit would otherwise find a gap.
  The writer needs no node for this, so a missing or damaged node doesn't stop such a commit.
  After a gap or under a `restored-` marker, these entries still commit and leave `review` as it is, as a push does.
  An admin can therefore set a lost rule again after a restore ([ADR 0093](../adr/0093-ref-policy.md#restore)).
- A writer that raises `through_seq` for a `RegisterPullRequest` entry MUST write the pull request record and the record of the first version in the same commit, for a `RegisterVersion` entry MUST write the version record, and for a `RegisterAutomaticVersion` entry MUST write both records of Section 3.5.15.
  These entries move no ref and introduce no commit, so they have no other records.
- A writer MUST refuse to commit any of these three registrations if it may not raise `through_seq` under the rules above.
  A push commits without its records in such a repository, because Git access goes on after a restore.
  A registration without its records would be in the log and in no index, and nobody could approve it.
- A writer that raises `through_seq` for an `Approve` or a `Withdraw` entry MUST write the approval or withdrawal record and the operation record in the same commit.
  The operation record is the receipt (Section 3.5.11), and a decision without one would run again when its client retries.
  These entries move no ref and introduce no commit, so they have no other records.
- A writer MUST refuse to commit an `Approve` or a `Withdraw` entry if it may not raise `through_seq` under the rules above.
  A withdrawal in the log and in no index would leave the approval counting.
- A writer that raises `through_seq` for a `CancelMerge` entry MUST write an operation record with the outcome `REVIEW_OUTCOME_CANCELLED` in the same commit.
  The operation record is the receipt (Section 3.5.11), and without it the merge could still commit when it arrives later.
  The entry moves no ref, introduces no commit and changes no approval, so it has no other records.
- A writer MUST refuse to commit a `CancelMerge` entry if it may not raise `through_seq` under the rules above.
  A cancellation in the log and in no index would not stop the merge.
- A writer that raises `through_seq` for a merge (Section 4.11) MUST write the ref record of the target branch and an operation record with the outcome `REVIEW_OUTCOME_COMMITTED` in the same commit.
  The operation record is the receipt (Section 3.5.11), and without it the forge could not tell that this merge moved the branch.
  A merge introduces no commit, so it has no other records.
- A writer MUST refuse to commit a merge if it may not raise `through_seq` under the rules above.
  Another push commits without its records in such a repository, but nobody could find out whether such a merge committed.
- A writer that raises `through_seq` for a `ReportCheck` entry MUST write the check result record of its commit, check name and reporter (Section 3.5.12), with the values of the entry, in the same commit.
  A merge reads only the record, so a report without one would leave the earlier result in force.
  The entry moves no ref and introduces no commit, so it has no other records.
- A writer MUST refuse to commit a `ReportCheck` entry if it may not raise `through_seq` under the rules above.
  A failure in the log and in no index would not stop a merge that an earlier success allows.
- A writer MUST NOT raise `through_seq` for an entry whose `body` it has no rule for here.

A push introduces every commit that its new ref targets reach and that no ref in the manifest it replaces reached ([ADR 0086](../adr/0086-approval-attestations.md#who-introduced-a-commit)).
The refs that the push itself moves or deletes count with their old targets.
A tag counts for the commit it leads to, and a ref to a tree or a blob reaches no commit.
A push that only deletes introduces nothing.
A merge introduces nothing either, because its source branch is in the manifest it replaces and reaches every commit ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.7).
The rules below for the commits of a push therefore don't apply to a merge, and the writer runs no Git command for one.

The writer first asks `git rev-list --stdin`, with the new OIDs and with every OID in the manifest's refs as an exclusion.
That answer never lacks a commit that the push introduces, but it can hold too many.
Git ends such a walk early when commit dates run backwards, and then also lists a commit that an old ref reaches only through commits with much older dates.
Anyone who can push chooses those dates, and a commit listed in error would rule out a reviewer or refuse a push.

The writer therefore takes at most 1,001 commits of that answer, with `--max-count`, and checks them.
It first asks `git cat-file --batch-check` which of them the local copy has, without the quarantine.
They all stand if it has none of them, because the local copy has every commit that an old ref reaches.
Otherwise the writer runs `git rev-list --stdin` with only the OIDs in the manifest's refs, and drops every commit that this walk lists too.
Without exclusions, Git reads the whole history and no date matters.

If more than 1,000 commits are left, the writer refuses the push.
If the answer had fewer than 1,001 commits, it was complete, and the push introduces the commits that are left.
Otherwise wrongly listed commits filled the answer and can hide others.
The writer then adds the commits it dropped to the exclusions and asks the first question again from the start.
Git now skips those commits and the history it finds behind them, so one more round is usually enough.
Each round starts a new list and excludes at least one more commit that an old ref reaches, so the rounds end.

The writer keeps the answer of `git cat-file` for each commit that the push introduces.
A commit that the local copy has was in the repository before the push, and no ref reached it, for example because its branch was deleted.
An earlier push can have introduced it without a record, which Section 3.5.1 answers with `unattributed`.
A commit that only the quarantine has is new to the repository, so it has no earlier introducer.
A push can bring a commit that the repository already has, so finding it in the quarantine doesn't make it new.

Git reads the quarantine and the local copy of the repository, as in the checks of [Spec 8, Git over HTTP](08-git-http.md).

- A writer that raises `through_seq` for a push MUST find the commits it introduces again for each compare-and-swap, from the refs in the manifest that this compare-and-swap replaces, and MUST NOT use the refs of its local copy.
  Another push can delete the branch that reached a commit, and a push that retries then introduces that commit.
  The local copy still has the deleted branch and would hide this.
- A writer that raises `through_seq` for a push MUST refuse the attempt if its local copy lacks a pack of that manifest, or if Git can't read a commit it needs for the answer.
  The local copy has a pack only if the pack and its index are regular files of the sizes in the manifest.
  A push that retries downloads the packs it lacks before this check ([Spec 8, Git over HTTP](08-git-http.md), section 4.3), and the check doesn't rely on that download.
  This holds for a push that only deletes too.
  Git reports a missing ref target, but it ignores a missing ancestor of an excluded one.
  It would then list commits that an old ref reaches.
- A writer that raises `through_seq` for a push MUST compare the SHA-384 of every local pack index with the manifest before Git reads the index for this answer, and MUST refuse the attempt if one differs.
  Git doesn't check an index against its checksum when it looks up an object.
  If an object ID in the index is damaged, Git reports that object as missing, writes nothing to standard error and exits 0.
  The writer doesn't hash the pack data, which can be far larger.
- A writer MUST refuse the attempt if a Git command that it runs to find these commits writes to standard error, even if the command exits 0.
  Git skips a pack whose index it can't read, reports the objects in it as missing and exits 0.
  A commit that an old ref reaches would then look new if the push brings it again.
- A writer MUST NOT count a commit as introduced if a ref in that manifest reaches it, whatever the commit dates are.
- A writer that raises `through_seq` for a push MUST find out in each attempt which of the commits it introduces the repository already has, from its local copy without the quarantine.
  Another push can bring one of these commits and delete its branch between two attempts.
  An answer from before that would call the commit new and hide who introduced it first.
  The checks of the packs and their indexes above come before this question, because a local copy that lacks a pack would give the same wrong answer.
- A writer MUST refuse the attempt if Git's answer to this question isn't exactly one line for each commit it asked about, in the order it asked, with that commit's OID and either `commit` or `missing`.
  If a line were missing or out of order, the writer would take the answer for one commit as the answer for another.
- A writer that raises `through_seq` for a push MUST refuse the push before it sends the compare-and-swap if the push introduces more than 1,000 commits.
  The count includes commits that already have an introducer record.
  A push that leaves `review` as it is, such as one under a `restored-` marker, records no introducers and has no such limit.

The writer then turns these commits into introducer records (Section 3.5.1).

- A writer that raises `through_seq` for a push MUST write an introducer record for every commit the push introduces, under the `actor_account_id` of the entry, or under `unattributed` if that field is empty.
  The entry signs that account, and it is the one that authentication returned (Section 4.2).
- If the repository already had such a commit and the index of the manifest that the commit replaces has no introducer record for it, the writer MUST also write a record under `unattributed`.
  Each attempt looks again, because another push can have recorded an introducer in the meantime.
  Records that the index already holds stay, so a commit with an unknown introducer keeps it whoever pushes it later.
- A writer MUST refuse to raise `through_seq` for a push if the `actor_account_id` of the entry is neither empty nor a ULID.
  The literal `unattributed` in that field is refused too, because no account check returns it.

The writer then uploads the new nodes, at most 32 at a time, and each request has a timeout of 10 seconds.
The nodes need no order among themselves, because no reader can find one before a manifest names the new root.
What does matter is that all of them are stored before the commit goes on.
A root that names a missing node would make every later change on that path fail.

- In the first attempt of a push that raises `through_seq`, the writer MUST find the introduced commits and build every new node before it uploads the pack.
  A push that can't advance the index then leaves no pack behind.
- A writer MUST upload each new node with a create-only PUT.
- A writer MUST stop the commit attempt if the upload of any node fails, including with precondition failed or an unknown outcome, and MUST NOT send that upload again.
  A second PUT after a lost reply would fail on the writer's own node, and a new attempt has fresh keys anyway.

The nodes that were stored before such a failure stay in the bucket, and no committed manifest reaches them.
Once every node is stored, the commit uploads its signed entry and then sends the manifest compare-and-swap ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.2).
Enabling review creates the index, with a ref record for every ref in the manifest (Section 4.7).
After that, only pushes, registrations, approvals, withdrawals, merges, merge cancellations and check reports can add or replace records so far, and only in a repository whose manifest already has `review`.

#### 3.5.7. Observations

A backup copies the manifests first and the nodes they name later, so a node has to stay for a while after the last manifest that names it is replaced.
Nothing in a manifest or a node says when that happened.
An observation is a dated record of the `review` that garbage collection read from a manifest, and it shows later which nodes were already unreferenced at that time ([ADR 0094](../adr/0094-review-node-retention.md)).

An observation is a `SignedToken` ([Spec 9, Authentication and authorization](09-auth.md)) in a write-once object at `repos/<id>/review-observations/<ulid>`.
Its `token` field holds the exact encoded `ReviewObservation` bytes.
The MAC covers the ASCII string `margit.v1.ReviewObservation`, one zero byte and those bytes, in that order.
It uses HMAC-SHA-384 with the token key named by the MAC.
Without the MAC, a bucket writer could store an older `review` under a newer key, and garbage collection would delete nodes that a backup still needs.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `schema_version` | `uint64` | Format version, `1` in this specification. |
| 2 | `repo_id` | `string` | The repository ID in the object key. |
| 3 | `id` | `string` | The ULID in the object key. Its time is from before the manifest was read. |
| 4 | `review` | `ReviewState` | A copy of `Manifest.review`. |

- A reader MUST refuse a record of more than 1,024 bytes before it decodes it.
  This bounds the memory that decoding takes, and every valid record is well below the limit.
- It MUST refuse a record whose `mac` doesn't verify under a token key it has.
- It MUST refuse a `schema_version` of `0` or any other value it does not recognize.
- It MUST refuse an unknown field, including one in the `SignedToken`, its `mac`, `review` or `root`.
  The MAC doesn't cover a field outside `token`, and a field inside it that a reader ignores could change what the record means.
- It MUST refuse a `repo_id` or `id` that is not a valid ULID or that differs from the one in the object key.
  A bucket writer could otherwise copy a record to a newer key or to another repository.
- It MUST refuse a `marker` in `review` that differs from the marker it holds for the repository.
  A `restored-` marker therefore refuses every observation, because `review` never holds one.
- It MUST refuse a `review` that breaks the rules of Section 3.5, except that nothing here bounds `through_seq` from above.
  The record doesn't hold the `seq` of the manifest.
- A writer MUST NOT store an observation that these rules refuse.

A valid observation says what `review` was.
It doesn't show that the root is still the current one or that the nodes under it are intact, and these rules compare the time in `id` with no clock.
[Spec 3, Bucket layout](03-bucket-layout.md), section 7.1, says when garbage collection writes one, section 7.2 which nodes it deletes with one, and section 7.3 when it deletes the observation.

#### 3.5.8. Pull request and version records

Independent review excludes whoever opened a pull request, and an approval counts only for the commits that the reviewer saw ([ADR 0086](../adr/0086-approval-attestations.md)).
Storage can't take either fact from the forge's database, so the index keeps its own copy from the registration.
A pull request record says who opened it and which two branches it is about.
A version record says who registered the version and which commits it compares.

`ReviewPullRequest` is the `value` of a pull request record.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `opener_account_id` | `string` | Account ID of the person who registered the pull request. |
| 2 | `opener_subject` | `string` | The subject that person acted as. |
| 3 | `source_ref` | `bytes` | Full name of the branch with the change. |
| 4 | `target_ref` | `bytes` | Full name of the branch to merge into. |
| 5 | `first_version_id` | `string` | ID of the version registered together with the pull request. |

`ReviewVersion` is the `value` of a version record.
The `seq` of that record is the commit that registered the version.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `author_account_id` | `string` | Account ID of the person who registered the version. |
| 2 | `author_subject` | `string` | The subject that person acted as. |
| 3 | `source_oid` | `string` | Commit OID of the source branch. |
| 4 | `target_oid` | `string` | Commit OID of the target branch. |
| 5 | `merge_base` | `string` | Commit OID of the merge base of the two. |

The IDs in the key are not repeated in the value.
Every field is required, and these rules apply to them.

- An account ID or version ID is a ULID as Section 3.5.1 spells it.
  The literal `unattributed` is not allowed, because only a person with an account can register anything.
- A subject is that of a human, `oidc-<issuer-key>:<sub>` ([Spec 9, Authentication and authorization](09-auth.md), section 3), with a `<sub>` of 1 to 255 bytes.
  The account directory holds no longer one (Section 5.9).
- A ref is a valid ref name under `refs/heads/` of at most 1,000 bytes, the longest that a push can create ([Spec 8, Git over HTTP](08-git-http.md)).
  It need not be UTF-8.
- The two refs differ.
- An OID follows Section 1.

A writer that encodes each field once, with the shortest varint for every tag and length, produces at most 2,358 bytes for a pull request value and 450 for a version value, so both fit in a record of 4,096 bytes.
These two sizes are not limits for a reader.
Protobuf also accepts longer encodings of the same message, such as one that repeats a field or pads a varint, so a valid stored value can be larger.
Besides the limits on the decoded fields above, a reader limits only the size of the encoded record.

- A writer MUST refuse to build a pull request or version record that breaks these rules or has an unknown field.
- A reader MUST refuse a pull request or version record of more than 4,096 encoded bytes, and one whose `value` does not decode, has an unknown field or breaks these rules.
  An empty account ID that a reader let through would match nobody, and the opener could then approve their own change.
- A reader MUST refuse to decode the `value` of a record whose key is of another kind.

A valid record shows only that its fields are well formed.
Whether the commits exist, were the tips of the two branches and have that merge base is for the registration to check ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.1).
A registration commits these records with its entry ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4).
[Spec 13, Storage API](13-storage-api.md) describes registration with an access token (section 4.5.1) or a browser session (section 14.3).

#### 3.5.9. Approval and withdrawal records

An approval record says that one reviewer approved one version, and which login and credential they used.
A withdrawal record says who last withdrew that approval, which can be the reviewer or a repository admin.
The keys of both name the pull request, the version and the reviewer's account (Section 3.5.1), and the values don't repeat them.
The commits and refs that the approval covers are in the records of Section 3.5.8.

`ReviewApproval` is the `value` of an approval record.
The `seq` of that record is the commit that recorded the approval.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `reviewer_subject` | `string` | The subject that the reviewer acted as. |
| 2 | `token_id` | `string` | ID of the credential that authenticated the approval. |
| 3 | `credential_issued_at` | `Timestamp` | When that credential was issued. |

`ReviewWithdrawal` is the `value` of a withdrawal record.
The `seq` of that record is the commit of the latest withdrawal.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `withdrawer_account_id` | `string` | Account ID of the person who withdrew the approval. |
| 2 | `withdrawer_subject` | `string` | The subject that person acted as. |

Every field is required, and these rules apply to them.

- An account ID and a subject follow the rules of Section 3.5.8, so only a human can approve or withdraw.
- `token_id` is a ULID as Section 3.5.1 spells it.
- `credential_issued_at` is a valid `Timestamp` and equals the millisecond time in `token_id`, which is the issue time of a credential ([Spec 9, Authentication and authorization](09-auth.md), section 4).
  An approval stops counting if that time is before the `not_before` of the reviewer's account ([ADR 0086](../adr/0086-approval-attestations.md#what-counts-at-merge)).
  A record with two different issue times could let such an approval count.

A writer that encodes each field once produces at most 339 bytes for an approval value and 324 for a withdrawal value.
As in Section 3.5.8, these sizes are not limits for a reader.

- A writer MUST refuse to build an approval or withdrawal record that breaks these rules or has an unknown field, including one in the `Timestamp`.
- A reader MUST refuse an approval or withdrawal record of more than 4,096 encoded bytes, and one whose `value` does not decode, has an unknown field, including one in the `Timestamp`, or breaks these rules.
  A refused withdrawal record is not an absent one.
  A reader that took it for absent would let the withdrawn approval count again.
- A reader MUST refuse an approval record whose encoded `nanos` in `credential_issued_at` is outside the range of an `int32`, even if the field occurs again with a valid value.
  Decoders cut such a value down to its low 32 bits (Section 3.5.2), which can be the right ones, so the check needs the encoded value.

The rule of Section 3.5.8 for a key of another kind applies here too.
An approval and a withdrawal have keys of the same form, so without that rule one could pass for the other.

A valid approval record does not show that the approval counts.
That also takes the version, the introducers, any withdrawal and the state of the reviewer's account.
Section 3.5.13 has the rules that the index decides when a reviewer approves, and Section 3.5.14 those for a merge.
[Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.5, specifies the commit that writes either record.
[Spec 13, Storage API](13-storage-api.md), section 4.6, describes both routes, which require the caller's own access token.

#### 3.5.10. Merge bindings

A forge that loses the reply to a merge has to find out later whether that exact merge committed.
A pull request ID can't answer that, because the pull request can have another version or another merge by then.
A merge therefore carries a binding, which names everything the forge asked for, and storage will commit the binding with the merge ([ADR 0087](../adr/0087-review-storage.md#formats)).
The forge then compares every value with the operation it recorded.

`MergeBinding` holds these values.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `operation_id` | `string` | ULID that the forge assigned to this merge. |
| 2 | `request_digest` | `bytes` | Digest of the merge request, 48 bytes ([Spec 13, Storage API](13-storage-api.md), section 17). |
| 3 | `marker` | `string` | The `marker` of the repository's `review` (Section 3.5). |
| 4 | `forge_client_id` | `string` | ID of the forge client that asked for the merge. |
| 5 | `repo_id` | `string` | ULID of the repository. |
| 6 | `pull_request_id` | `string` | ID of the pull request. |
| 7 | `version_id` | `string` | ID of the version to merge. |
| 8 | `source_ref` | `bytes` | Full name of the branch with the change. |
| 9 | `target_ref` | `bytes` | Full name of the branch to merge into. |
| 10 | `source_oid` | `string` | Commit OID that the merge expects at the source branch. |
| 11 | `target_oid` | `string` | Commit OID that the merge expects at the target branch. |
| 12 | `merge_base` | `string` | Commit OID of the merge base of the two. |
| 13 | `actor_account_id` | `string` | Account ID of the person who merges. |
| 14 | `actor_subject` | `string` | The subject that person acts as. |

Every field is required, and these rules apply to them.

- The account ID, version ID, subject, refs and OIDs follow the rules of Section 3.5.8.
- Every other ID except the forge client ID is a ULID as Section 3.5.1 spells it.
  That section also gives the form of a forge client ID.
- `request_digest` is 48 bytes.
- `marker` is `initial-` followed by a ULID.
  A merge commits only under the marker in the manifest, and that is never a `restored-` marker.

A merge can also be cancelled, and the cancellation names the same binding.
If the binding could be too large to store, the forge could neither finish nor cancel the merge, and the pull request would stay blocked.
The size of a binding therefore has its own limit of 3,584 bytes, which leaves 512 bytes of a 4,096-byte record for the largest key and the outcome.
A writer that encodes each field once, with the shortest varint for every tag and length, produces at most 2,720 bytes.
As with the records of Section 3.5.8, a longer encoding of the same message is valid up to the limit.

- A writer MUST refuse to encode a binding that breaks these rules or has an unknown field.
- A reader MUST refuse a binding of more than 3,584 encoded bytes before it decodes it.
- A reader MUST refuse a binding that does not decode, has an unknown field or breaks these rules.
  A field that a reader ignored could make two different merges look like the same one.

A valid binding shows only that its fields are well formed.
It doesn't show that the version is registered, that the branches are at these commits, that the digest matches the request or that the person may merge.
`request_digest` covers every other value of the binding, for every merge and its cancellation.
[Spec 13, Storage API](13-storage-api.md), section 17, defines the bytes it is computed over.
An operation record (Section 3.5.11), `Push.merge` and `CancelMerge` (Section 4.11) hold a binding.

#### 3.5.11. Operation records

A client that loses the reply to an approval, a withdrawal, a merge or a cancellation sends the same operation again.
Storage has to answer with what happened the first time, even if the approval was withdrawn or the branch moved since then.
An operation record is the receipt that makes this possible ([ADR 0087](../adr/0087-review-storage.md#operations)).
The `seq` of the record is the commit that recorded the outcome.

`ReviewOperation` is the `value` of an operation record.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `merge` | `MergeBinding` | The binding of a merge or of the merge that was cancelled (Section 3.5.10). |
| 2 | `approve` | `ApproveOperation` | The values of an approval. |
| 3 | `withdraw` | `WithdrawOperation` | The values of a withdrawal. |
| 4 | `outcome` | `ReviewOutcome` | What the operation did. |
| 5 | `entry_key` | `string` | Key of the WAL entry that committed the outcome. |

Which of the first three fields is set says the kind of operation, `merge`, `approve` or `withdraw`.
A cancellation has the kind `merge` and the key of the merge it cancels, so a merge that arrives later finds it.
The three fields are not a protobuf `oneof`, because a decoder keeps only the last member of a `oneof` and says nothing about the others.

| Value | Name | Meaning |
| --- | --- | --- |
| 0 | `REVIEW_OUTCOME_UNSPECIFIED` | Never stored. |
| 1 | `REVIEW_OUTCOME_COMMITTED` | The approval, withdrawal or merge took effect. |
| 2 | `REVIEW_OUTCOME_CANCELLED` | The merge was cancelled and can't commit any more. |

A refused operation leaves no record, so there is no value for it.

`ApproveOperation` holds the values of an approval.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `request_digest` | `bytes` | Digest of the approval request, 48 bytes. |
| 2 | `pull_request_id` | `string` | ID of the pull request. |
| 3 | `version_id` | `string` | ID of the approved version. |
| 4 | `approval` | `ReviewApproval` | The value of the approval record (Section 3.5.9). |

`WithdrawOperation` holds the values of a withdrawal.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `request_digest` | `bytes` | Digest of the withdrawal request, 48 bytes. |
| 2 | `pull_request_id` | `string` | ID of the pull request. |
| 3 | `version_id` | `string` | ID of the version whose approval was withdrawn. |
| 4 | `reviewer_account_id` | `string` | Account ID of the person whose approval was withdrawn. |
| 5 | `withdrawal` | `ReviewWithdrawal` | The value of the withdrawal record (Section 3.5.9). |

These rules apply to a record and its value.

- Exactly one of `merge`, `approve` and `withdraw` is set.
- `merge` follows the rules of Section 3.5.10, and its `repo_id` is the repository of the index.
- In `approve` and `withdraw` every field is required, a digest is 48 bytes, and the IDs are ULIDs as Section 3.5.1 spells them.
  `approval` and `withdrawal` follow the rules of Section 3.5.9.
- `outcome` is `1` or `2`, and it is `2` only with `merge`.
- The `seq` of the record is at least `2`, because `seq` `1` is always `CreateRepository` (Section 4.4) and records no operation.
- `entry_key` is `repos/<id>/wal/<seq>-<ulid>`, with the ID of the repository of the index and the `seq` of the record in 20 decimal digits ([Spec 3, Bucket layout](03-bucket-layout.md)).
- A record with `merge` has a forge operation key with the `forge_client_id` and `operation_id` of the binding.
- A record with `approve` or `withdraw` has an account operation key.
  With `withdraw`, the account in the key is the `withdrawer_account_id`.

The largest stored binding still fits.
With 3,584 bytes for the binding, the largest key, a `seq` of 10 bytes and the entry key, the record takes 3,783 of its 4,096 bytes.
A writer that encodes each field once produces at most 2,811 bytes for a value with `merge`, 539 with `approve` and 552 with `withdraw`.
As in Section 3.5.8, these three sizes are not limits for a reader.

- A writer MUST refuse to build an operation record that breaks these rules or has an unknown field in any message of the value.
- A reader MUST refuse an operation record of more than 4,096 encoded bytes, and one whose `value` does not decode, has an unknown field in any of its messages or breaks these rules.
  A receipt under the wrong key would answer one client with the result of another operation.
- A reader MUST refuse an operation record whose `merge` takes more than 3,584 encoded bytes, before it decodes the `value`.
  If the field occurs more than once, the sizes add up, because a decoder merges the occurrences.
- A reader MUST refuse an operation record whose encoded `outcome`, or `nanos` in the `approval`, is outside the range of an `int32`, even if the field occurs again with a valid value.
  Otherwise an `outcome` of 4,294,967,297 would read as `1`, a committed merge.

The rule of Section 3.5.8 for a key of another kind applies here too.

A valid record shows only that its fields are well formed and agree with each other.
It doesn't show that the digest is that of the request or that the entry exists.
A refused record is not an absent one, because treating it as absent would run the operation again.
[Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.5, specifies how a writer records an approval or a withdrawal and answers its retry, and [Spec 13, Storage API](13-storage-api.md), section 4.6, has the routes.
Sections 3.6 and 3.7 of Spec 5 and section 4.7 of Spec 13 do the same for a merge cancellation and a merge.
Section 3.8 of Spec 5 describes how a forge's receipts are read.

#### 3.5.12. Check result records

A check result says what a CI system found for one commit.
A branch that requires a check will move only if the named service account reported success for the commit ([ADR 0098](../adr/0098-required-status-checks.md)).
The index holds one record for each commit, check name and reporter, and a newer report replaces the older one.
Two reporters that use the same name for a check therefore have separate records, and neither can replace the result of the other.

`ReviewCheckResult` is the `value` of a check result record.
The `seq` of that record is the commit that recorded the report.
The entry of that commit holds the same message (Section 4.12).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `context` | `string` | Name of the check, such as `ci/build`. |
| 2 | `state` | `CheckState` | What the reporter said about the check. |
| 3 | `id` | `string` | ID that the client chose for this report. |
| 4 | `after` | `uint64` | The `seq` of the result that this one replaced, or `0` if there was none. |
| 5 | `description` | `string` | Optional text about the result. |
| 6 | `target_url` | `string` | Optional link to the CI run. |
| 7 | `reporter_subject` | `string` | The service account that reported the result. |
| 8 | `token_id` | `string` | ID of the token that authenticated the report. |

| Value | Name | Meaning |
| --- | --- | --- |
| 0 | `CHECK_STATE_UNSPECIFIED` | Never stored. |
| 1 | `CHECK_STATE_PENDING` | The check has not finished. |
| 2 | `CHECK_STATE_SUCCESS` | The check passed. |
| 3 | `CHECK_STATE_FAILURE` | The check failed. |
| 4 | `CHECK_STATE_ERROR` | The check could not finish. |
| 5 | `CHECK_STATE_SKIPPED` | The check did not run. |

The commit is in the key, and the value doesn't repeat it.
The key holds only a digest of `context` and `reporter_subject`, so the value has both in full.

These rules apply to a record and its value.
Every field is required except `description` and `target_url`, and an `after` of `0` counts as present.

- `context` and `reporter_subject` follow the rules of Section 3.5.1, and the digest in the key is the one of these two values.
- `state` is `1` to `5`.
- `id` and `token_id` are ULIDs as Section 3.5.1 spells them.
- The `seq` of the record is at least `2`, because `seq` `1` is always `CreateRepository` (Section 4.4) and records no result.
- `after` is less than the `seq` of the record, because the result it names was recorded by an earlier commit.
  It is never `1`, for the same reason that the `seq` is not.
- `description` is at most 255 bytes.
- `target_url` is at most 1,024 bytes, and it is an absolute URL with a host and the scheme `http` or `https`.
  It has no raw control characters, as defined for the context in Section 3.5.1, in any part, including the fragment.
  Another scheme, such as `javascript`, could run code in the browser of whoever follows the link.
  It also has no userinfo, not even an empty one.
  A URL such as `https://ci:password@ci.example/run/42` would put a password in a signed entry that is never rewritten (Section 4.2).
  For the same reason, its query and fragment have no parameter with a name from the list below, not even with an empty value.

These parameter names are refused in `target_url`:

- `access_token`, `refresh_token`, `id_token`, `private_token`, `job_token` and `token`
- `client_secret`, `password`, `api_key` and `apikey`
- `x-amz-signature` and `x-goog-signature`, which make a presigned link work for anyone who has it

A parameter is a name followed by `=`.
Parameters start after the first `?` or `#` of the URL, and each later `?`, `#`, `&` or `;` starts another one.
The name is percent-decoded once, with `+` as a space, and compared without regard to case.
Other parameters are allowed, so links such as `https://ci.example/run?id=1#log` stay valid.

A writer that encodes each field once, with the shortest varint for every tag and length, produces at most 1,668 bytes for a value.
As in Section 3.5.8, this size is not a limit for a reader.

- A writer MUST refuse to build a check result record that breaks these rules or has an unknown field.
- A reader MUST refuse a check result record of more than 4,096 encoded bytes, and one whose `value` does not decode, has an unknown field or breaks these rules.
  A value under the key of another check or reporter would let one result pass for another.
- A reader MUST refuse a check result record whose encoded `state` is outside the range of an `int32`, even if the field occurs again with a valid value.
  Decoders cut such a value down to its low 32 bits (Section 3.5.2), so a `state` of 4,294,967,298 would read as `2`, a success.

The rule of Section 3.5.8 for a key of another kind applies here too.

A valid record shows only that its fields are well formed and agree with the key.
It doesn't show that the repository has the commit, that the reporter was allowed to report or that `after` names the result that was replaced.
It also doesn't show that the text is free of secrets.
A secret in the path of the link, in the value of an allowed parameter, under a name that isn't listed, or in `context` or `description` passes these rules.

- A reporter MUST NOT put a credential in `context`, `description` or `target_url`, because storage can't recognize every credential in text that the caller chose.

A refused record is not an absent one.
A rule names the checks it requires as Section 3.6 describes.
[Spec 9, Authentication and authorization](09-auth.md), section 9.2, defines how a merge uses the required results.
[Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.9, specifies how a writer orders and limits reports and commits these records.

#### 3.5.13. Checking an approval

An approval record says what a reviewer did, and it has to be right when it is written.
The writer therefore decides from the index alone whether a reviewer may approve a version ([ADR 0086](../adr/0086-approval-attestations.md)).
An `Approve` entry (Section 4.9) holds what the reviewer saw, and its actor is the reviewer.

The proposed commits are those that the source commit reaches and the target commit doesn't, as for a registration ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.1).
Git lists them, and the index says who introduced them.
The reader takes the paths to their introducer records, and to every other record that the rules below need, down from the root together (Section 3.5.3).

- A writer MUST refuse an approval if the index lacks the pull request or the version, or if a ref, a tip or the merge base in the approval is missing or differs from the registered one.
  Otherwise a client that shows another comparison could collect approvals for this one.
- A writer MUST refuse an approval if the ref record of the source or the target is missing or has a later `seq` than the version record.
  The version is then stale, even if both branches are back at the registered commits.
- A writer MUST refuse an approval by the account that opened the pull request, and by any account with an introducer record for a proposed commit.
  This compares account IDs, because one person can have several logins.
- A writer MUST refuse every approval of a version if a proposed commit has an introducer record under `unattributed` or has none.
  The reviewer could be the person who introduced it.
- A writer MUST refuse an approval if its `latest_withdrawal_seq` isn't the `seq` of the withdrawal record for the same version and reviewer, or `0` if the index has none.
  A delayed approval would otherwise undo a withdrawal that the reviewer made after it.
- A writer MUST refuse an approval if the version has more than 1,000 proposed commits, if these have more than 2,000 introducer records together, or if the index already holds approval records of 100 other reviewers for the version.
  A push after the registration can add introducers, so the first check at registration isn't enough.
  A withdrawn approval still has its record and counts towards the 100.
- A writer MUST NOT accept an approval if a node or record that these rules need can't be read or is refused.
  The unread part could hold an introducer, a movement or a withdrawal.

The person who registered a later version may approve it if they neither opened the pull request nor introduced a proposed commit.
A reviewer may approve the same version again, and the new record replaces the old one.

These rules don't cover the caller's account and access, the marker, whether the index is current, or a retry of an earlier request.
[Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.5, says when the writer checks the marker, the index and a retry.
Section 3.5.1 there says who may send an approval or a withdrawal.
Section 3.5.14 has the rules for a merge.

#### 3.5.14. Counting approvals for a merge

A merge into a branch that requires approvals has to know which ones still count.
An approval that was right when it was written can stop counting later, because the reviewer pushed a proposed commit, someone withdrew the approval, or a branch moved.
The writer therefore decides again from the index that the merge replaces ([ADR 0086](../adr/0086-approval-attestations.md#what-counts-at-merge)).
The binding (Section 3.5.10) names the version and the commits, and the proposed commits are those of Section 3.5.13.

- A writer MUST refuse the merge if its binding is invalid or names another repository.
- A writer MUST refuse the merge if the index lacks the pull request or the version, or if a ref, a tip or the merge base in the binding differs from the registered one.
  Approvals of one comparison would otherwise count for another.
- A writer MUST refuse the merge if the ref record of the source or the target is missing or has a later `seq` than the version record.
- A writer MUST refuse the merge if a proposed commit has an introducer record under `unattributed` or has none.
  One of the reviewers could be the person who introduced it.
- A writer MUST refuse the merge if the version has more than 1,000 proposed commits, if these have more than 2,000 introducer records together, or if the index holds more than 100 approval records for the version.
  A withdrawn approval still has its record and counts towards the 100.
- A writer MUST NOT count an approval by the account that opened the pull request, or by any account with an introducer record for a proposed commit.
  A push after the approval can add such a record.
- A writer MUST NOT count an approval unless its `seq` is later than that of the withdrawal record for the same version and reviewer, if the index has one.
- A writer MUST NOT count any approval if a node or record that these rules need can't be read or is refused.

A reviewer has one approval record for a version, so each account counts at most once.
Who merges makes no difference to the count.
A version can have any number of withdrawal records, because a withdrawal needs no approval and is never refused for a limit.
The reader therefore looks up only the withdrawals of reviewers whose approval could still count.

The index doesn't know whether an account is suspended.
Its answer therefore has two parts for a check against the account directory (Section 5.9.5), the accounts that opened the pull request or introduced a proposed commit, and the reviewers left with the `credential_issued_at` of their approvals.
The writer checks both parts in one copy of the directory, and checks them again for every attempt to commit the merge.

- A writer MUST refuse the merge if the directory has no binding for the account that opened the pull request, or for an account with an introducer record for a proposed commit.
  A suspended one stays excluded and doesn't block the merge.
- A writer MUST NOT count an approval if the directory has no binding for the reviewer's account or the account is suspended.
- A writer MUST NOT count an approval whose `credential_issued_at` is before the `not_before` of the reviewer's account.
  A reactivation sets that time, so it doesn't bring back an approval from before the suspension.
- A writer MUST NOT commit the merge if it can't decide from the directory.
  [Spec 9, Authentication and authorization](09-auth.md), section 6.4, says which copy a pod may use, and the same rules apply here.

A copy must be less than 10 seconds old.
A merge can still count an approval if the reviewer was suspended after the copy was fetched.
A reviewer who lost write access still counts, because storage can't look up another person's access.
[Spec 9, Authentication and authorization](09-auth.md), section 9.2, compares the number with the ref policy.
The commit of a merge is in [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.7, and it applies the first three rules of this section to every merge.

#### 3.5.15. Automatic version and source move records

A forge can register a version by itself after the source branch of a pull request moved ([ADR 0112](../adr/0112-automatic-pull-request-versions.md)).
No person asks for such a version, so a version record (Section 3.5.8), whose author must be a person, can't hold it.
It gets a kind of its own, the automatic version.
The source move record remembers the last move that has an automatic version, so that a second request for the same move adds nothing, even if the forge lost its own record of the first.

Only the index of a version `5` manifest can hold either record.
A pod that knows only version records would take the ID of an automatic version for an unused one and could register it again.
Only a manifest version that such a pod refuses may therefore name an index with these records.
Section 4.2 defines the hash of its review state.
Section 3.7 defines the rest of version `5`.
This section defines the two records and the nodes that hold them, so that a release can read them before any release writes them (Section 6.2).

A node doesn't say which manifest version its index belongs to.
The `schema_version` of a node stays `1` in all of them, and only the manifest that names the root tells the reader which kinds to expect.
The reader therefore takes the version from that manifest and keeps it on the way down, because a leaf can hold these records even if no `first_key` above it shows them.

| First byte | Kind | Bytes after the first | Key size |
| --- | --- | --- | --- |
| `0x0a` | Automatic version | Pull request ID, version ID | 53 |
| `0x0b` | Source move | Pull request ID | 27 |

`ReviewAutomaticVersion` is the `value` of an automatic version record.
The `seq` of that record is the commit that registered the version.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `forge_client_id` | `string` | ID of the forge client that registered the version. |
| 2 | `previous_version_id` | `string` | ID of the version that the forge named as the one before. |
| 3 | `source_seq` | `uint64` | The `seq` of the last move of the source branch that the forge observed. |
| 4 | `source_oid` | `string` | Commit OID of the source branch. |
| 5 | `target_oid` | `string` | Commit OID of the target branch. |
| 6 | `merge_base` | `string` | Commit OID of the merge base of the two. |

The client, the two version IDs and `source_seq` are what a retry has to repeat to get the first answer again.
The pull request ID and the version ID are in the key, and the repository ID and the marker are those of the index, so the value repeats none of them.

`ReviewSourceMove` is the `value` of a source move record.
A pull request has at most one, and its `seq` is the commit that registered the automatic version for that move.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `source_seq` | `uint64` | The `seq` of the move. |

Every field is required, and these rules apply to them.

- A pull request ID or version ID is a ULID, and a forge client ID has the form that Section 3.5.1 gives.
- `previous_version_id` differs from the version ID in the key.
- An OID follows Section 1.
- `source_seq` is at least `2`, because `seq` `1` is always `CreateRepository` (Section 4.4) and moves no branch.
  It is less than the `seq` of the record, because an earlier commit moved the branch.

A writer encodes each field once, in ascending order of field number and with the shortest varint for every tag, length and number.
Equal values therefore give equal bytes, at most 231 for an automatic version value and 11 for a source move value.
As in Section 3.5.8, these sizes are not limits for a reader.

- A writer MUST refuse to build an automatic version or source move record that breaks these rules or has an unknown field.
- A reader MUST refuse an automatic version or source move record of more than 4,096 encoded bytes, and one whose `value` does not decode, has an unknown field or breaks these rules.
- A reader MUST refuse an automatic version or source move record in the index of a version `3` or `4` manifest, and a writer MUST NOT add one to it.
- A reader MUST accept a first byte of `0x0a` or `0x0b` in a node only if the root came from a version `5` manifest, and it MUST apply this to every node below that root.

An observation (Section 3.5.7) copies `review` without the `schema_version` beside it.
For the two rules above, its tree therefore counts as the index of the manifest that garbage collection reads together with it ([Spec 3, Bucket layout](03-bucket-layout.md), section 7.2).
The first automatic version raises a manifest to version `5` for good, so that manifest allows every record that the older tree can have.

The rule of Section 3.5.8 for a key of another kind applies here too.

Most commits have nothing to do with automatic versions, but their records can share a leaf or a branch with these.
Such a commit builds new copies of the nodes on its paths (Section 3.5.6), and the copies hold the old records too.
If a copy lost an automatic version, its ID would look unused again.

- A writer that changes the index of a version `5` manifest MUST keep each automatic version and each source move with its original `key`, `seq` and `value`, except for the source move that a new automatic version advances.
  This also holds when a leaf, a branch or the root is split.
- A writer MUST refuse to add an automatic version or to add or replace a source move except in the commit of a `RegisterAutomaticVersion` for that pull request.

Preparing an automatic registration builds a separate tree for a version `5` manifest.
The old manifest still governs every read of the old tree, including every child on the paths to the new records.
Otherwise a registration could make a misplaced record in an older tree look valid.

- The new tree MUST add the automatic version and set the source move of the same pull request together, with the same `seq` and `source_seq`.
- Preparation MUST refuse to replace an automatic version or to repeat or lower an existing source move's `source_seq`.
- Preparation MUST keep every other record with its original `key`, `seq` and `value`, even when a node splits.

Preparation uploads nothing.
[Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.5, describes the commit.

A valid record shows only that its fields are well formed.
It doesn't show that the previous version is registered, that the branch moved at `source_seq` or that the commits exist.
Section 4.13 defines the entry that registers an automatic version.

A version ID alone doesn't say who registered the version, and the two kinds have different keys.
A reader that looked only for a version record would report an automatic version as unregistered.
If it took the two answers from different manifests, a commit between them could make its result wrong for both.

- A reader that looks for a version in the index of a version `5` manifest MUST look up its ID as both an automatic version and a version record, in the index that this one manifest names.
- It MUST refuse the operation if a node on either path is missing, cannot be read or is refused, if a record it finds is invalid, or if the index holds the ID as both kinds.
  One record that was found doesn't make up for a path that can't be read, because that path could hold the second record.
  No commit registers an ID as both kinds, so an index that has both is corrupt, and nothing says which one is right.

A person registers the first version of a pull request, in one commit with the pull request, and an automatic version always follows another one.
An index in which `first_version_id` (Section 3.5.8) names an automatic version is therefore corrupt, even if each record is valid by itself.

- A reader that checks an automatic version for a registration, an approval, a withdrawal or a merge MUST fail if the pull request record names it as the first version.
  It treats this like an invalid record, because an answer that the version is stale, differs or isn't registered would hide the damage.

The index of a version `3` or `4` manifest can't hold an automatic version, so there a reader looks up only the version record.

Sections 3.5.13 and 3.5.14 apply to an automatic version too, and what they say about the version record then holds for the automatic version record.
Its `seq` decides whether the version is stale, and `source_seq` doesn't, because storage takes both tips from the manifest that the registration replaces.
The reader takes both paths down from the root together with the others that those sections need.
The forge client is no account, so it excludes nobody, and the opener and the introducers stay excluded.

### 3.6. Ref policy

A ref policy protects branches of one repository ([ADR 0093](../adr/0093-ref-policy.md)).
Each rule names one branch, the signing keys it trusts for newly reachable commits, and any approvals and checks it requires for a merge.
An admin sets it through the Storage API ([Spec 13, Storage API](13-storage-api.md), section 6.3).

`Manifest.ref_policy` holds the policy, and only a version `4` or `5` manifest can have it.
An older pod keeps the field as an unknown one but would push without checking the rules, so it has to refuse the whole manifest.
A manifest of any earlier version with `ref_policy` is therefore corrupt.

- A writer MUST NOT write a version `1`, `2` or `3` manifest with `ref_policy`, and MUST NOT drop `ref_policy` to write one.

A version `4` manifest follows these rules.

- It has a valid `ref_policy`, which can be one without rules.
- It has `review` only if review is enabled in the repository, and that `review` follows the rules of Section 3.5.
- It ends with the checksum of Section 3.4, and its other fields follow the rules of Section 3.

Only a commit of a `SetRefPolicy` entry (Section 4.10) changes the policy.
It gives a manifest of version `1`, `2` or `3` version `4`, and one of version `5` stays at `5`.
An admin can empty a policy but not remove it, so the version never goes back.
Every other commit and a compaction keep the policy as it is.

- A writer that replaces a version `4` manifest MUST keep `ref_policy`, even an empty one, and write version `4` except when registering an automatic version (Section 3.7).
- A writer that replaces a version `4` manifest with `review` MUST write `review` too.

`RefPolicy` is the whole policy.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `revision` | `string` | A ULID, new on every policy write. |
| 2 | `rules` | `repeated RefPolicyRule` | The rules, in ascending byte order of `ref`. |

`RefPolicyRule` is one rule.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `ref` | `bytes` | Full ref name under `refs/heads/`, matched byte for byte. |
| 2 | `required_approvals` | `uint64` | Number of approvals that a merge needs, `0` to `100`. |
| 3 | `required_checks` | `repeated RequiredCheck` | Checks that must succeed before a merge, in ascending order. |
| 4 | `required_ssh_signers` | `repeated RequiredSSHSigner` | SSH signer pins for this branch, in ascending order. |

`RequiredCheck` is one check that a rule requires ([ADR 0098](../adr/0098-required-status-checks.md#rule)).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `context` | `string` | Name of the check, as in a check result (Section 3.5.12). |
| 2 | `reporter` | `string` | The only service account whose result counts. |

The rule names the reporter because a check name doesn't show who reported it.
A branch with a required check moves only through a merge, also if `required_approvals` is `0`.

`RequiredSSHSigner` pairs a human account with a signing key ([ADR 0134](../adr/0134-required-ssh-signatures.md)).
Release N reads and enforces existing pins.
The [Storage API](13-storage-api.md#63-ref-policy) allows renewal and removal in N, but adding a pair to a branch needs N+1 or later (Section 6.2).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `account_id` | `string` | Account ULID. |
| 2 | `fingerprint` | `bytes` | The 32 bytes of the SHA-256 digest of the SSH public key in SSH wire format. |

`required_approvals` is a `uint64` because protobuf decoders cut a varint that is too large for a `uint32` down to its low 32 bits.
The value 4,294,967,296 would then read as `0` and leave the branch open to direct pushes.
An absent `required_approvals` is `0`, because `proto3` decodes both to the same value.

A policy is valid if it follows these rules.

- It has no unknown field, including in a rule, a required check or a signer pin.
  A newer release can add a condition in such a field, and a reader that ignored it would allow an update that the policy forbids.
- `revision` is a ULID as Section 3.5.1 spells it.
- `rules` has at most 100 rules.
  A policy without rules is valid, and it differs from no policy because it has a `revision`.
- Each `ref` starts with `refs/heads/` and passes Git's ref-name rules (`git check-ref-format` without `--branch`).
  Those rules exclude `*`, `?` and `[`, so no `ref` can look like a pattern.
  Names that `--branch` refuses, such as `refs/heads/-x`, are valid, because a push can create them.
- Each `ref` is greater than the one before it, so no branch has two rules and equal lists of rules have one form.
- Each `required_approvals` is at most `100`.
- Each `context` and `reporter` follows the rules of Section 3.5.1.
  A `reporter` is a full subject, so it can't be a pattern.
- A rule has at most 20 `required_checks`.
  Each is greater than the one before it, first by the bytes of `context` and then by those of `reporter`, so no rule names a pair twice.
  Two checks with the same `context` and different reporters are both required.
- The rules of a policy name at most 100 distinct pairs of `context` and `reporter` together.
- A rule has at most 100 `required_ssh_signers`.
  Each pin has a ULID as in Section 3.5.1 and a 32-byte fingerprint.
  Each is greater than the one before it, first by account ID and then by raw fingerprint bytes.
- A policy has at most 100 distinct pins and names at most one owner per fingerprint across all rules.
- `rules` takes at most 61,440 bytes (60 KiB) in the JSON form below.

A request to the Storage API holds at most 64 KiB ([Spec 13, Storage API](13-storage-api.md), section 3.1).
The size limit leaves 4 KiB of that for the rest of a request, so an admin can send every stored policy back, as [restoring a repository](../adr/0093-ref-policy.md#restore) requires ([ADR 0098](../adr/0098-required-status-checks.md)).
A reader applies the limit too, so a policy that no request could send back is never in force.

The JSON form exists only to measure the size, and nothing stores it.
It is an array with one object per rule, in order and without whitespace, such as `[{"ref":"refs/heads/main","ref_raw":"cmVmcy9oZWFkcy9tYWlu","required_approvals":1}]`.

- `ref` is the name with each run of bytes that aren't valid UTF-8 replaced by one U+FFFD, and `ref_raw` is the exact name in standard base64 with padding.
- In `ref`, `"` is written as `\"`, U+2028 as `\u2028` and U+2029 as `\u2029`.
  Every other character is written as its UTF-8 bytes.
- `required_approvals` is a decimal number and is present when it is `0`.
- `required_checks` follows it as an array with one object per check, such as `[{"context":"ci/build","reporter":"serviceaccount:ci"}]`.
  It is absent when the rule has no checks, so the size of such a rule is the same as before the field existed.
  `context` is written like `ref`, and `\` as `\\`.
- `required_ssh_signers` comes last and is absent for an unpinned rule.
  Each element of the array has `account_id` followed by `fingerprint`, written as `SHA256:` and the raw fingerprint bytes in standard base64 without padding.
  The size limit covers the rules array alone, so it excludes `ssh_signers_version`.

Skipping one invalid rule would unprotect its branch without a sign that anything is wrong.

- A reader MUST refuse a `RefPolicy` that breaks any of these rules as a whole, and MUST NOT apply the rules in it that are valid.
- A reader MUST refuse a manifest whose stored bytes hold more than 100 `rules` in `ref_policy`, before it decodes the policy.
  An empty rule takes two stored bytes and far more memory once decoded.
  If `ref_policy` occurs more than once, the limit applies to all occurrences together, because decoders join them.
- A reader MUST refuse a manifest whose stored bytes hold more than 2,000 `required_checks` in `ref_policy`, before it decodes the policy.
  An empty check takes two stored bytes too, and 100 rules with 20 checks each have 2,000.
  The limit applies to all rules and all occurrences of `ref_policy` together.
- A reader MUST refuse a manifest whose stored bytes hold more than 2,000 `required_ssh_signers` in `ref_policy`, before it decodes the policy.
  An empty pin takes only two bytes before decoding, so the byte limit alone would allow over 30,000 allocations.
  The count covers all rules in all occurrences of `ref_policy`.
- A reader MUST refuse a manifest whose stored `ref_policy` takes more than 61,440 bytes, before it decodes the policy.
  Decoders copy every name, even one that is far too long to be valid.
  The size is that of the encoded `RefPolicy` without the tag and length of `ref_policy`, and all occurrences count together here too.
  An encoder writes a valid policy with rules in fewer bytes than its JSON form takes, and one without rules in 28 bytes, so this refuses no policy that a writer stores.
- A writer MUST NOT store a `RefPolicy` that a reader refuses, and MUST NOT sign a hash for it.

The hash of a policy is SHA-384 over these bytes, in order:

1. The 19 ASCII bytes `margit.v1.RefPolicy`.
1. One zero byte (`0x00`).
1. `revision`, as a 4-byte big-endian length followed by its bytes.
1. Each rule in order, as the 4-byte big-endian length of `ref`, its bytes, and `required_approvals` as 8 big-endian bytes.
   A rule with `required_checks` continues with four zero bytes, the number of checks as 4 big-endian bytes, and each check in order.
   A check is the 4-byte big-endian length of `context`, its bytes, the 4-byte big-endian length of `reporter` and its bytes.
   The encoding for a rule with pins appends four `0xff` bytes and the number of pins as 4 big-endian bytes after the checks, or directly after `required_approvals` if there are no checks.
   Each pin follows as the 26 ASCII bytes of `account_id` immediately followed by the 32 raw bytes of `fingerprint`, in ascending order by account ID then fingerprint bytes.

An empty list of checks or pins adds no bytes, so existing hashes stay the same.
Neither marker can start another rule because the length of a `ref` is positive and the whole policy fits in 60 KiB.
Two different policies therefore never give the same bytes.

The hash covers the decoded fields and not the stored bytes, because protobuf can encode one policy in several ways.

Each entry signs this hash in `ref_policy_sha384` (Section 4.2).
A `SetRefPolicy` entry records each change of the policy (Section 4.10).
[Spec 9, Authentication and authorization](09-auth.md), section 9.1, defines the check on a push, and section 9.2 the one on a merge.

### 3.7. Version 5

The first automatic version raises the manifest to version `5` for good ([ADR 0112](../adr/0112-automatic-pull-request-versions.md#formats)).
A pod that doesn't know automatic versions refuses that version, so it can't miss one and register its ID again.

A version `5` manifest follows these rules.

- It has valid `review` (Section 3.5), whose index can hold the records of Section 3.5.15.
- It has a valid `ref_policy` (Section 3.6) or none.
- It ends with the checksum of Section 3.4, and its other fields follow the rules of Section 3.

Every commit and every compaction keeps the version, whatever it changes.
The entry of a commit signs the review hash of version `5` (Section 4.2), also when the commit leaves the index unchanged.
If a writer lowered the version, older pods would accept the manifest again.

- A writer that replaces a version `5` manifest MUST write version `5` with `review`, and with `ref_policy` if the manifest has one.
- A writer MUST introduce version `5` only in the commit of the first automatic version, over a manifest of version `3` or `4`.

Release N reads and preserves version `5`.
Only N+1 or later may introduce it (Section 6.2).

## 4. Entries

Every committed repository change writes one `SignedEntry` object at `repos/<id>/wal/<seq>-<ulid>`.
Because `Manifest` is unsigned, the write-ahead log is the signed history of a repository.

```mermaid
flowchart LR
    se["SignedEntry"]
    raw["entry (encoded Entry bytes)"]
    sigs["signatures (ML-DSA-87, ECDSA-P384-SHA384)"]
    entry["Entry (seq, time, repo_id, actor)"]
    push["Push"]
    create["CreateRepository"]
    defbr["SetDefaultBranch"]
    vis["SetVisibility"]
    review["EnableReview"]
    regpr["RegisterPullRequest"]
    regver["RegisterVersion"]
    approve["Approve"]
    withdraw["Withdraw"]
    cancel["CancelMerge"]
    pol["SetRefPolicy"]
    check["ReportCheck"]
    auto["RegisterAutomaticVersion"]

    se --> raw
    se --> sigs
    sigs -.->|"covers prefix + exact bytes"| raw
    raw -->|"decode after verify"| entry
    entry --> push
    entry --> create
    entry --> defbr
    entry --> vis
    entry --> review
    entry --> regpr
    entry --> regver
    entry --> approve
    entry --> withdraw
    entry --> cancel
    entry --> pol
    entry --> check
    entry --> auto
```

### 4.1. SignedEntry and Signature

`SignedEntry` stores the encoded `Entry` bytes in a `bytes` field and places the signatures beside them rather than inside `Entry`.
Protobuf serialization is not canonical, so decoding a message and re-encoding it can produce different bytes depending on field ordering, unknown fields, or encoder behavior.
Signing the raw `SignedEntry.entry` bytes means a verifier never re-encodes a decoded `Entry` ([ADR 0008](../adr/0008-protobuf-formats.md)).

The signed message is the ASCII bytes `margit.v1.Entry`, followed by one zero byte (`0x00`), followed by the exact bytes of `SignedEntry.entry` ([Spec 7, Signatures](07-signatures.md)).
After checking the `ObjectRef` size and SHA-384 digest, a reader MUST verify the signatures over `SignedEntry.entry` before decoding the `Entry` inside it.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `entry` | `bytes` | Protobuf-encoded `Entry` message. |
| 2 | `signatures` | `repeated Signature` | Signatures covering the prefix and exact `entry` bytes. |

Each `Signature` names its algorithm, identifies the key by hash, and carries the raw signature or MAC bytes.
Every WAL entry carries two signatures today, one `ML-DSA-87` and one `ECDSA-P384-SHA384`, which together add about 5 KB per entry ([ADR 0012](../adr/0012-signing.md)).
`Signature` is also reused as `SignedToken.mac` with `"HMAC-SHA-384"` for access tokens, OIDC login state, session records (Section 5.8) and observations (Section 3.5.7) ([Spec 9, Authentication and authorization](09-auth.md)).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `algorithm` | `string` | Algorithm name, `"ML-DSA-87"` or `"ECDSA-P384-SHA384"` for WAL entries, or `"HMAC-SHA-384"` in `SignedToken.mac`. |
| 2 | `key_id` | `string` | Lowercase hexadecimal SHA-384 digest of the signing key's PKIX DER bytes for WAL entries, or of the ASCII bytes `margit.v1.TokenKeyID` followed by `0x00` and the key bytes in `SignedToken.mac`. |
| 3 | `value` | `bytes` | Raw signature or MAC bytes (FIPS 204 with empty context for `ML-DSA-87`, ASN.1 DER over SHA-384 for `ECDSA-P384-SHA384`, or HMAC-SHA-384 for `SignedToken.mac`). |

Key trust, verification rules, and rotation for WAL signatures are specified in [Spec 7, Signatures](07-signatures.md), and access-token MACs are specified in [Spec 9, Authentication and authorization](09-auth.md).

### 4.2. Entry

`Entry` is the signed message encoded inside `SignedEntry.entry`.
It carries ten header fields (`seq`, `time`, `repo_id`, `actor`, `actor_token_id`, `request_id`, `state_sha384`, `review_sha384`, `actor_account_id`, and `ref_policy_sha384`) and a `oneof body` whose cases begin at field `16`, leaving fields `1` through `15` for future header fields that fit in a one-byte protobuf tag.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `seq` | `uint64` | Sequence number of this entry in the repository's WAL. |
| 2 | `time` | `google.protobuf.Timestamp` | Timestamp from the writing pod's clock. |
| 3 | `repo_id` | `string` | ULID of the repository that owns this entry. |
| 4 | `actor` | `string` | Subject of the principal that caused the entry, or `forge:<client-id>` in a merge cancellation (Section 4.11) or the registration of an automatic version (Section 4.13), empty when neither did. |
| 5 | `actor_token_id` | `string` | ID of the access token the actor authenticated with, empty when none was used. |
| 6 | `request_id` | `string` | ULID of the HTTP request that caused the entry, empty when the entry did not come from a request. |
| 7 | `state_sha384` | `bytes` | SHA-384 digest of the repository state the entry produces, empty in entries written before the field existed. |
| 8 | `review_sha384` | `bytes` | SHA-384 digest of `Manifest.review`, empty when the manifest has none. |
| 9 | `actor_account_id` | `string` | ULID of the actor's human account, empty when authentication found none. |
| 10 | `ref_policy_sha384` | `bytes` | SHA-384 digest of `Manifest.ref_policy`, empty when the manifest has none. |
| 16 | `push` | `Push` | `oneof body` case for a Git push or the merge of a pull request. |
| 17 | `create_repository` | `CreateRepository` | `oneof body` case for repository creation at sequence `1`. |
| 18 | `set_default_branch` | `SetDefaultBranch` | `oneof body` case for a default-branch change. |
| 19 | `set_visibility` | `SetVisibility` | `oneof body` case for a visibility change. |
| 20 | `enable_review` | `EnableReview` | `oneof body` case for turning on review storage. |
| 21 | `register_pull_request` | `RegisterPullRequest` | `oneof body` case for registering a pull request with its first version. |
| 22 | `register_version` | `RegisterVersion` | `oneof body` case for registering a later version of a pull request. |
| 23 | `approve` | `Approve` | `oneof body` case for approving a registered version. |
| 24 | `withdraw` | `Withdraw` | `oneof body` case for withdrawing an approval. |
| 25 | `cancel_merge` | `CancelMerge` | `oneof body` case for cancelling a merge that didn't commit. |
| 26 | `set_ref_policy` | `SetRefPolicy` | `oneof body` case for a change of the ref policy. |
| 27 | `report_check` | `ReportCheck` | `oneof body` case for the reported result of a check. |
| 28 | `register_automatic_version` | `RegisterAutomaticVersion` | `oneof body` case for registering a version that a forge asked for by itself (Section 4.13). |

`Entry` carries both `repo_id` and `seq` inside the signed bytes because `Manifest` is unsigned.
Without those two fields, a corrupted or tampered manifest could point `Manifest.entries` at a validly signed entry copied from another repository or from a different position in the same repository.
After decoding `Entry`, a reader MUST verify that `Entry.repo_id` equals the repository ID being read and that the entry key supplied by the manifest begins with `repos/<repo_id>/wal/<seq>-`, where `<seq>` is `Entry.seq` formatted as a 20-digit zero-padded decimal number ([Spec 3, Bucket layout](03-bucket-layout.md), [Spec 7, Signatures](07-signatures.md)).
If either check fails, the reader MUST reject the entry as corrupt.

`Entry.time` records the writing pod's local clock when the entry was assembled and is informational only.
Pods do not share a synchronized clock, so log order comes from `seq`, never from `time`.

The WAL is the repository's audit log, so every entry says who caused it ([ADR 0026](../adr/0026-audit-log.md)).
`actor` is a subject in the forms of [Spec 9, Authentication and authorization](09-auth.md), such as `serviceaccount:ci` or `oidc-<issuer-key>:<sub>`.
The exceptions are a merge cancellation (Section 4.11) and the registration of an automatic version (Section 4.13), which a forge requests without a principal.
Readers accept both, but writers sign only the cancellation so far.
`actor_token_id` lets an operator who revokes a leaked token find every entry that token caused.
`request_id` is the value of the `X-Request-Id` response header, which the server generates per request and also logs, so an entry can be matched to its log lines.
The three fields are signed with the rest of `Entry` and committed with the change they describe, so the record and the change cannot disagree.
Entries written before these fields existed leave them empty, and a reader MUST NOT treat an empty `actor` as an error.
An entry MUST NOT hold a token, a secret, or any other credential.
For text that a caller chose, storage can refuse only the forms it recognizes (Section 3.5.12).

A subject names a login, and `actor_account_id` names the person's account behind it ([ADR 0086](../adr/0086-approval-attestations.md)).
The account check that accepts the credential finds the account ([Spec 9, Authentication and authorization](09-auth.md), section 6.3), and the pod signs that ID into the entry of the push, repository creation or settings change that the request makes.
A subject can get an account after the request, so a later lookup could name an account that nobody checked.

- A writer MUST set `actor_account_id` to the account ID that the account check of the same request returned, and MUST leave it empty when the check returned none or did not run.
- A writer that retries on a newer manifest MUST sign the same `actor_account_id` again, without another lookup.
- A reader MUST take an empty `actor_account_id` as an unknown account and MUST NOT infer one from `actor`.

The field is empty for service accounts, anonymous callers, operator commands, merge cancellations (Section 4.11), registrations of automatic versions (Section 4.13), people without an account and pods with accounts off.
It is also empty in entries written before the field existed, and those entries stay valid.
A pod that doesn't know the field skips it when it reads an entry and leaves it out of the entries it writes, so an entry from such a pod also has an unknown account.

The manifest is unsigned, so on its own it proves nothing about the refs it lists.
`state_sha384` ties it to the signed log.
The state of a manifest is its refs, its default branch, and its visibility.
Each entry signs a hash of the state its manifest holds after the entry commits, so a reader can check a manifest against the one signed entry at its `seq` ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).
The hash is SHA-384 over these bytes, in order:

1. The 15 ASCII bytes `margit.v1.State`.
1. One zero byte (`0x00`).
1. One byte for visibility, `0x02` for `VISIBILITY_PUBLIC` and `0x01` for every other value, unset included.
1. The default branch, as a 4-byte big-endian length followed by its bytes.
1. Each ref in ascending byte order of its name, as a 4-byte big-endian length, the name, and the 40 ASCII bytes of its hexadecimal OID.

A length that doesn't fit in four bytes is never truncated, because two states could then share a hash.
A state with such a name has no hash, so a writer can't commit it, and it differs from every state an entry signs.
The prefix keeps a state hash from matching any other SHA-384 digest margit computes.
Visibility hashes the way readers treat it, so an unset value and `VISIBILITY_PRIVATE` give the same state.
Packs, entries, the checkpoint, `seq`, and `writer_token` stay out of the hash.
Compaction rewrites all of them except `seq` without changing what a client sees, and the entry signs its own `seq`.

- A writer MUST set `state_sha384` to the hash of the manifest that the entry's compare-and-swap writes, including when it retries on a newer manifest.

Entries written before this field existed leave it empty.

`review_sha384` ties `Manifest.review` to the signed log in the same way ([ADR 0089](../adr/0089-review-index.md)).
It is SHA-384 over these bytes, in order:

1. The ASCII bytes of the prefix for the manifest's `schema_version`, from the table below.
1. One zero byte (`0x00`).
1. `marker`, as a 4-byte big-endian length followed by its bytes.
1. `through_seq`, as 8 big-endian bytes.
1. The `key` of `root`, as a 4-byte big-endian length followed by its bytes.
1. The `size` of `root`, as 8 big-endian bytes.
1. The 48 raw bytes of the `sha384` of `root`.

| `schema_version` | Prefix |
| --- | --- |
| `3`, and `4` with `review` | `margit.v1.Review` (16 bytes) |
| `5` | `margit.v1.ReviewV5` (18 bytes) |

The root's digest covers the digests of its children, so one hash covers the whole index.

Nothing signs `schema_version` itself.
A bucket writer could store a version `5` manifest as version `3` or `4` with a new checksum, and a pod that reads it as such could register the ID of an automatic version again (Section 3.5.15).
The prefix of version `5` makes the hashes differ, so the entry doesn't match the copy ([ADR 0114](../adr/0114-version-five-review-hash.md)).
Other versions can't have `review`, so they have no hash.

- A reader MUST compare `review_sha384` only with the hash that uses the prefix for the manifest's own `schema_version`, and MUST NOT accept a hash that uses another prefix.
- A writer MUST set `review_sha384` to the hash of `review` in the manifest that the entry's compare-and-swap writes, including when it retries on a newer manifest, and MUST leave it empty when that manifest has no `review`.

A hash left over from an earlier attempt would make every pod refuse the manifest that the retry commits.
A writer that finds invalid `review` stops before it uploads the entry or any review node.

`ref_policy_sha384` does the same for `Manifest.ref_policy` ([ADR 0093](../adr/0093-ref-policy.md)).
Without it, a bucket writer could lift the protection of a branch by editing the unsigned manifest.
It is the hash of Section 3.6, and every entry signs it whatever its body, also when the entry signs `review_sha384`.

- A writer MUST set `ref_policy_sha384` to the hash of `ref_policy` in the manifest that the entry's compare-and-swap writes, including when it retries on a newer manifest, and MUST leave it empty when that manifest has no `ref_policy`.

A policy without rules still has a hash, so an empty `ref_policy_sha384` always means no policy.
A writer that finds an invalid `ref_policy` stops before it uploads the entry.

A manifest's `review` matches the entry at its `seq` in two cases.
It has no `review` and the entry has an empty `review_sha384`, or it has valid `review` (Section 3.5) whose hash equals `review_sha384`.
The entry of a version `3` or `5` manifest therefore has a `review_sha384`, and that of a version `1` or `2` manifest has none.
The same two cases apply to `ref_policy` and `ref_policy_sha384`, with the rules of Section 3.6.
The entry of a version `4` manifest therefore has a `ref_policy_sha384`, and that of a version `1`, `2` or `3` manifest has none.
The entry of a version `4` manifest with `review`, or of a version `5` manifest with `ref_policy`, has both hashes.
A pod refuses a manifest unless both match ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 2.1), and verify reports each mismatch ([Spec 13, Storage API](13-storage-api.md), section 12).

When a reader decodes an `Entry` whose `body` carries a field number it does not recognize, the message decodes with no body set.
Consumers MUST skip entries whose body type they do not recognize rather than failing to read the log.
The one exception is an entry with the `actor` of a merge cancellation, which a reader rejects (Section 4.11).
Additional entry body types are not specified yet.

An entry, or a message in it, can hold unknown fields from a newer release, and a writer that encodes it again keeps them (Section 6.1).
As in a manifest (Section 3), a field that this specification defines could replace a value that the writer checked if it were among them.
The signatures would then cover a value that nobody checked, also when that value is valid.

- A writer MUST NOT sign an entry if the unknown fields of the entry, or of a message in it, hold a field that this specification defines for that message.

### 4.3. Push and RefUpdate

`Push` records a Git push that updates one or more refs and optionally adds one pack.
When a push deletes refs or moves refs to commits already in the bucket, `pack` is left unset.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `updates` | `repeated RefUpdate` | Ref creations, updates, and deletions in the push. |
| 2 | `pack` | `Pack` | Pack uploaded by the push, unset when the push adds no objects. |
| 3 | `merge` | `MergeBinding` | The merge that this entry commits, unset for every other push (Section 4.11). |
| 4 | `certificate` | `PushCertificate` | Storage's verdict on a signed push, absent for unsigned pushes and merges. |

Each element of `Push.updates` is a `RefUpdate`.
Like `Ref.name`, `RefUpdate.ref` is `bytes` because Git allows non-UTF-8 ref names.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `ref` | `bytes` | Full Git ref name being changed. |
| 2 | `old_oid` | `string` | Hexadecimal OID before the push, empty for a new ref. |
| 3 | `new_oid` | `string` | Hexadecimal OID after the push, empty for a deleted ref. |

A `PushCertificate` records the signing key and the format of its signature ([ADR 0139](../adr/0139-ssh-push-certificates.md)).
The entry contains no certificate bytes, so a reader can verify storage's verdict but cannot verify the client's signature again.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `fingerprint` | `bytes` | 32-byte SHA-256 digest of the SSH wire key. |
| 2 | `signature_format` | `string` | One of the [SSH signature formats](../adr/0104-ssh-commit-signatures.md#algorithms), for example `rsa-sha2-512` for an `ssh-rsa` key. |

A reader MUST reject an entry as corrupt if `Push.certificate` has a wire type other than length-delimited.
A reader MUST reject an entry with `certificate` as corrupt unless it meets all the following conditions.

- `seq` is at least 2, `updates` is nonempty and `merge` is absent.
- `actor_account_id` is a ULID.
- The fingerprint length and signature format match the table above.

For a signed push the writer MUST set `Push.certificate` to the verified key fingerprint and signature format, and for unsigned pushes and merges it MUST leave the field unset.
Every pod needs the reader in release N before a writer in N+1 can use the field (Section 6.2).

### 4.4. CreateRepository

`CreateRepository` is always the first entry of a repository, written at `seq` `1` so the signed log starts with creation ([Spec 6, Names and repository creation](06-names.md)).
It records the organization name, the repository name at creation, and the initial default branch.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `org` | `string` | Organization name at creation. |
| 2 | `name` | `string` | Repository name at creation. |
| 3 | `default_branch` | `bytes` | Initial default branch ref name under `refs/heads/`. |

### 4.5. SetDefaultBranch

`SetDefaultBranch` records a change to `Manifest.default_branch` ([Spec 6, Names and repository creation](06-names.md)).
Both fields hold full ref names under `refs/heads/`.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `old` | `bytes` | Previous default branch ref name. |
| 2 | `new` | `bytes` | New default branch ref name. |

### 4.6. SetVisibility

`SetVisibility` records a change to `Manifest.visibility`.
When the previous visibility was unset in the manifest, the writer records `old` as `VISIBILITY_PRIVATE`.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `old` | `Visibility` | Previous repository visibility, with an unset visibility recorded as `VISIBILITY_PRIVATE`. |
| 2 | `new` | `Visibility` | New repository visibility. |

### 4.7. EnableReview

`EnableReview` records that review storage was turned on for a repository ([ADR 0087](../adr/0087-review-storage.md)).
Only an entry can say who did that and when, because `Manifest.review` names neither.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `marker` | `string` | The marker that the entry puts in `Manifest.review`, `initial-` followed by a ULID. |

The entry repeats the marker because `review_sha384` covers it only as part of a hash, and later entries change that hash.
It holds nothing else about the index.
`through_seq` is the entry's own `seq`, and the ref records follow from the refs in the manifest.
Refs, default branch and visibility stay as they are, so `state_sha384` equals that of the preceding entry when that entry carries a state hash.

- A writer MUST NOT sign an `EnableReview` whose `marker` isn't `initial-` followed by a ULID.
  A `restored-` marker says that a restore can have dropped review records, and no manifest may hold one (Section 3.5).
- A reader MUST reject an entry with such an `EnableReview` as corrupt, a missing `marker` included.
- A writer MUST NOT sign an `EnableReview` in an entry whose `seq` is below `2`.
  `seq` `1` is always `CreateRepository` (Section 4.4), so a log that starts with another entry has lost its creation.
- A reader MUST reject an entry with an `EnableReview` and a `seq` below `2` as corrupt.

An operator enables review with a command ([Spec 12, Operations](12-operations.md), section 6.1), and no route of a pod does it.
The writer builds a new index from the refs in the manifest, uploads its nodes and the entry, and replaces the manifest with one compare-and-swap ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.2).
Nobody therefore sees review state without the index that belongs to it.

- A writer MUST NOT commit an `EnableReview` unless the marker it holds for the repository is `initial-` followed by a ULID.
- A writer MUST NOT commit an `EnableReview` on a manifest that has `review`.
  A new index would drop every introducer and withdrawal that the old one holds.
- A writer that commits an `EnableReview` MUST set `review` in the same manifest, with the marker of the entry, the `seq` of the entry as `through_seq`, and the root of an index that has a ref record with that `seq` for every ref in the manifest and no other record.
- A writer that commits an `EnableReview` MUST write version `4` if the manifest it replaces has version `4`, and version `3` otherwise.
  Version `4` belongs to the ref policy, which stays in force (Section 3.6).

The index has no introducers, because nothing recorded who pushed the commits that the repository already has.
A later push that introduces such a commit again records `unattributed` for it (Section 3.5.6).

A writer that loses the compare-and-swap doesn't try again by itself.
Its ref records describe a manifest that is no longer current, so the operator runs the command again.
The nodes it leaves in the bucket are garbage ([Spec 3, Bucket layout](03-bucket-layout.md), section 7.4).

### 4.8. RegisterPullRequest and RegisterVersion

A registration tells storage which commits a pull request compares and who asked for it, so that a later approval can be checked without trusting the forge's database ([ADR 0087](../adr/0087-review-storage.md)).
`RegisterPullRequest` registers a pull request together with its first version, because a pull request without a version has nothing to review.
`RegisterVersion` registers each later version.
Both hold the values that the commit writes to the review index, in the messages of Section 3.5.8, so the signed log shows a registration even after the index has changed.

`RegisterPullRequest` has these fields.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `pull_request_id` | `string` | ID of the pull request, a ULID. |
| 2 | `pull_request` | `ReviewPullRequest` | The value of the pull request record. Its `first_version_id` is the ID of the first version. |
| 3 | `first_version` | `ReviewVersion` | The value of the first version's record. |

`RegisterVersion` has these fields.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `pull_request_id` | `string` | ID of the pull request, a ULID. |
| 2 | `version_id` | `string` | ID of the version, a ULID. |
| 3 | `version` | `ReviewVersion` | The value of the version's record. |

A registration is valid when all of these hold.

- Every field is set, and the IDs are ULIDs as Section 3.5.1 spells them.
- `pull_request`, `first_version` and `version` follow the rules of Section 3.5.8, which allow no unknown field.
  The commit copies them into the index, whose readers refuse one.
- The entry's `seq` is at least `2`, because `seq` `1` is always `CreateRepository` (Section 4.4).
- The opener and the author are the entry's actor.
  `opener_account_id` and `author_account_id` equal `actor_account_id`, and `opener_subject` and `author_subject` equal `actor`.
  Storage takes the opener and the author from the caller, so an entry that names someone else would exclude the wrong person from approving.

Refs, default branch and visibility stay as they are, so `state_sha384` equals that of the entry below.

- A writer MUST NOT sign an entry with an invalid registration.
- A reader MUST reject an entry with an invalid registration as corrupt.

These rules look at one entry.
They don't show that the pull request of a `RegisterVersion` was registered, or that the commits exist.
[Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4, describes what a writer checks first and the commit.
[Spec 13, Storage API](13-storage-api.md) describes registration with an access token (section 4.5.1) or a browser session (section 14.3).
A server commits one only in a repository with review enabled (Section 4.7).

### 4.9. Approve and Withdraw

An approval counts only for the exact version that the reviewer saw, and only until it is withdrawn ([ADR 0086](../adr/0086-approval-attestations.md)).
`Approve` records one approval and `Withdraw` one withdrawal.
Both hold the value that the commit writes to the review index, in the messages of Section 3.5.9, so the signed log keeps every approval even after a later one replaced its record.

`Approve` has these fields.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `operation_id` | `string` | ULID of this approval operation, assigned by the API client or by storage. |
| 2 | `request_digest` | `bytes` | Digest of the approval request, 48 bytes. |
| 3 | `pull_request_id` | `string` | ID of the pull request, a ULID. |
| 4 | `version_id` | `string` | ID of the approved version, a ULID. |
| 5 | `source_ref` | `bytes` | Full name of the branch with the change. |
| 6 | `target_ref` | `bytes` | Full name of the branch to merge into. |
| 7 | `source_oid` | `string` | Commit OID of the source branch. |
| 8 | `target_oid` | `string` | Commit OID of the target branch. |
| 9 | `merge_base` | `string` | Commit OID of the merge base of the two. |
| 10 | `latest_withdrawal_seq` | `uint64` | `seq` of the latest withdrawal of this reviewer's approval of this version, `0` if there is none. |
| 11 | `approval` | `ReviewApproval` | The value of the approval record. |

For an approval through the API, the client assigns `operation_id` before it sends the request.
For an approval on the confirmation page that storage serves, storage assigns it and keeps it in the authenticated confirmation cookie, so submitting the page again names the same operation ([ADR 0091](../adr/0091-browser-approval.md)).

The entry repeats the refs and commits of the registration, so it says on its own what the reviewer approved.
`latest_withdrawal_seq` shows that the approval was made knowing about that withdrawal and isn't an older one that arrived late.

`Withdraw` has these fields.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `operation_id` | `string` | ULID that the client assigned to this withdrawal. |
| 2 | `request_digest` | `bytes` | Digest of the withdrawal request, 48 bytes. |
| 3 | `pull_request_id` | `string` | ID of the pull request, a ULID. |
| 4 | `version_id` | `string` | ID of the version, a ULID. |
| 5 | `reviewer_account_id` | `string` | Account ID of the person whose approval is withdrawn, a ULID. |
| 6 | `withdrawal` | `ReviewWithdrawal` | The value of the withdrawal record. |

An approval or a withdrawal is valid when all of these hold.

- Every field except `latest_withdrawal_seq` is set, the IDs are ULIDs as Section 3.5.1 spells them, and `request_digest` is 48 bytes.
- `approval` and `withdrawal` follow the rules of Section 3.5.9, which allow no unknown field.
- The refs and OIDs follow the rules of Section 3.5.8, and the two refs differ.
- The entry's `seq` is at least `2`, because `seq` `1` is always `CreateRepository` (Section 4.4).
- `latest_withdrawal_seq` is `0`, or at least `2` and below the entry's `seq`.
- The reviewer of an approval is the entry's actor.
  `actor_account_id` is a ULID and names the reviewer, `reviewer_subject` equals `actor`, and `token_id` equals `actor_token_id`.
- The person who withdraws is the entry's actor.
  `withdrawer_account_id` equals `actor_account_id`, and `withdrawer_subject` equals `actor`.
  `reviewer_account_id` can name someone else, because a repository admin can withdraw anyone's approval.

Refs, default branch and visibility stay as they are, so `state_sha384` equals that of the entry below.

- A writer MUST NOT sign an entry with an invalid approval or withdrawal.
- A reader MUST reject an entry with an invalid approval or withdrawal as corrupt.
  A withdrawal that a reader skipped would let the approval count again.
- A reader MUST reject an entry as corrupt if any `nanos` in the `credential_issued_at` of its stored `approve` fields is outside the range of an `int32`, even if a later field replaces it.
  The reason is that of Section 3.5.9.
  The reader also rejects the entry if `approve` or `approval` has another wire type than in the tables.

These rules look at one entry.
They don't show that the version is registered with these refs and commits, that `latest_withdrawal_seq` names a withdrawal, that the digest is that of the request, or that the person may approve or withdraw.
[Spec 13, Storage API](13-storage-api.md), section 17, defines how the digest is computed.
Section 4.6 of that spec describes both routes, which require the caller's own access token.
[Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.5, specifies the commit.
A server commits either only in a repository with review enabled (Section 4.7).

### 4.10. SetRefPolicy

`SetRefPolicy` records a change to `Manifest.ref_policy` ([ADR 0093](../adr/0093-ref-policy.md)).
It holds both policies in full, so the log shows which rules applied before and after each change.
The manifest that results has version `4` (Section 3.6), or still `5` if it replaces one of that version.
In a repository with review enabled, Section 3.5.6 says when the commit raises `through_seq`, when it leaves `review` as it is and when the writer refuses it.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `old` | `RefPolicy` | Policy that the entry replaces, unset if the repository had none. |
| 2 | `new` | `RefPolicy` | Policy that the entry sets, never unset. |

A `SetRefPolicy` is valid if it follows these rules.

- It has no unknown field.
  An `old` with the wrong wire type is one, and would otherwise read as no policy.
- `new`, and `old` if it is set, are valid under the rules of Section 3.6.
  Both can have no rules.
- The `revision` of `new` differs from that of `old`, also when their rules are equal.
- `ref_policy_sha384` of the entry is the hash of `new`.
- The entry's `seq` is at least `2`, because `seq` `1` is always `CreateRepository` (Section 4.4).

An entry that breaks a rule can't say which policy applied, so nothing may use the rest of it.

- A reader MUST reject an entry with an invalid `SetRefPolicy` as corrupt.
- A reader MUST reject an entry as corrupt if its stored bytes hold more than 100 `rules` in `old` or more than 100 in `new`, before it decodes the entry.
  The reason is that of Section 3.6, and the limit applies to all occurrences of `set_ref_policy`, `old` and `new` together.
  The reader also rejects the entry if any of these fields has another wire type than in the tables.
- A reader MUST reject an entry as corrupt if its stored bytes hold more than 2,000 `required_checks` in `old` or more than 2,000 in `new`, before it decodes the entry.
  The checks are counted as in Section 3.6, for `old` and `new` separately, and another wire type is refused here too.
- A reader MUST reject an entry as corrupt if its stored bytes hold more than 2,000 `required_ssh_signers` in `old` or more than 2,000 in `new`, before it decodes the entry.
  Count all occurrences as in Section 3.6, separately for `old` and `new`, and reject any other wire type.
- A reader MUST reject an entry as corrupt if `old` or `new` takes more than 61,440 stored bytes, before it decodes the entry.
  The size is counted as in Section 3.6, for `old` and `new` separately, and all occurrences of each count together here too.
- A writer MUST NOT sign an entry that a reader rejects under these rules.

### 4.11. Merges and CancelMerge

A merge moves the target branch of a pull request to the commit that was reviewed ([ADR 0076](../adr/0076-pull-request-versions.md)).
It is a `Push` with `merge` set, so a reader that knows nothing about merges still sees which ref moved ([ADR 0087](../adr/0087-review-storage.md#formats)).
`merge` is the binding of Section 3.5.10, and it lets the forge find out later that this exact merge committed.

A forge can also give up on a merge, for example because storage refused it.
A merge request that is still on its way could then commit after the forge reopened the pull request, so the forge cancels the merge first.
`CancelMerge` records the cancellation.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `merge` | `MergeBinding` | The binding of the cancelled merge. |

A merge or a cancellation is valid when these hold for both.

- `merge` follows the rules of Section 3.5.10, which allow no unknown field.
  Its limit of 3,584 bytes is on the bytes as stored, and all occurrences in an entry count together, because decoders join them.
  That includes an occurrence in a body that a later one in the same entry replaces.
- `Entry.cancel_merge`, `Push.merge` and `CancelMerge.merge` never occur with a wire type other than length-delimited.
  A decoder takes such a field for an unknown one, so a merge would look like an ordinary push.
- The `repo_id` of the binding equals that of the entry.
- The entry's `seq` is at least `2`, because `seq` `1` is always `CreateRepository` (Section 4.4).

These hold for a merge too.

- The person who merges is the entry's actor.
  The binding's `actor_account_id` equals the entry's, and its `actor_subject` equals `actor`.
- `updates` has one element, with `target_ref` as `ref`, `target_oid` as `old_oid` and `source_oid` as `new_oid`.
- The merge is a fast-forward, so `merge_base` equals `target_oid`, and `source_oid` differs from it.
- `pack` is unset, because the source branch already holds every commit.

A forge sends a cancellation with only its own credential, so the entry names the forge and no person ([ADR 0101](../adr/0101-forge-cancellation-actor.md)).
These hold for a cancellation too.

- `actor` is `forge:` followed by the `forge_client_id` of the binding.
  Of the other bodies, only `RegisterAutomaticVersion` takes an `actor` of this form (Section 4.13).
- `actor_token_id` and `actor_account_id` are empty.
- `request_id` is a ULID as Section 3.5.1 spells it.

The merge in a cancellation need not be a fast-forward.
Storage refuses to commit such a merge, and the forge must still be able to cancel it.
The binding names the person who, according to the forge, asked for the merge.
Storage may never have received that request, so the entry doesn't prove that the person made it.

`state_sha384` of a merge covers the moved ref, as for any push.
A cancellation changes no ref, default branch or visibility, so its `state_sha384` equals that of the entry below.

- A writer MUST NOT sign an entry with an invalid merge or cancellation.
- A reader MUST reject an entry with an invalid merge or cancellation as corrupt.
  A reader that took an invalid merge for an ordinary push would hide that the log no longer says which merge moved the branch.
- A writer MUST NOT sign an entry whose `actor` starts with `forge:` unless its body is `CancelMerge` or `RegisterAutomaticVersion`.
- A reader MUST reject an entry as corrupt if its `actor` starts with `forge:` and its body is neither `CancelMerge` nor `RegisterAutomaticVersion`, also when it doesn't recognize the body type.
  WAL read hides the client ID only in a cancellation and an automatic version ([Spec 13, Storage API](13-storage-api.md), section 9), so it would show the ID in any other entry.

These rules look at one entry.
They don't show that the version is registered or approved, that the marker is the repository's, that the digest is that of the request, that `merge_base` is what git computes, which request a `request_id` belongs to, or that the merge wasn't cancelled before.
A `Push` without `merge` follows none of them, except that its `actor` can't start with `forge:`.
[Spec 5, The write-ahead log and commit protocol](05-wal.md), sections 3.6 and 3.7, specifies the commit of a cancellation and of a merge, and [Spec 13, Storage API](13-storage-api.md), section 4.7, has the routes.

### 4.12. ReportCheck

`ReportCheck` records the result that a service account reported for one commit ([ADR 0098](../adr/0098-required-status-checks.md)).
The review index holds only the current result of each check, so the log is the only place that shows the earlier ones.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `commit` | `string` | OID of the commit that was checked. |
| 2 | `result` | `ReviewCheckResult` | The value of the check result record. |

A `ReportCheck` is valid if it follows these rules.

- `commit` is an OID (Section 1), and `result` follows the rules of Section 3.5.12, which allow no unknown field.
  The `seq` of the record is that of the entry, so `after` is below it and is not `1`.
- `reporter_subject` equals the entry's `actor`, and `token_id` equals its `actor_token_id`.
  A rule trusts one reporter, so an entry that names another one could pass a check for it.
- The entry's `actor_account_id` is empty, because a service account has no human account (Section 4.2).
- The entry's `seq` is at least `2`, because `seq` `1` is always `CreateRepository` (Section 4.4).

Refs, default branch, visibility and ref policy stay as they are.
`state_sha384` therefore equals that of the entry below if that entry has one, and `ref_policy_sha384` always equals that of the entry below.

- A reader MUST reject an entry with an invalid `ReportCheck` as corrupt.
- A reader MUST reject an entry as corrupt if any `state` in its stored `report_check` fields is outside the range of an `int32`, even if a later field replaces it.
  The reason is that of Section 3.5.12.
  The reader also rejects the entry if `report_check` or `result` has another wire type than in the tables.
- A writer MUST NOT sign an entry with a `ReportCheck` that a reader rejects.

These rules look at one entry.
They don't show that the repository has the commit, that the reporter was allowed to report or that `after` names the result that was replaced.
The writer checks all three before it commits the entry ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.9).

### 4.13. RegisterAutomaticVersion

`RegisterAutomaticVersion` records that a forge registered a version by itself after the source branch of a pull request moved ([ADR 0112](../adr/0112-automatic-pull-request-versions.md)).
It is a body of its own, because the author in a `RegisterVersion` must be a person (Section 4.8).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `pull_request_id` | `string` | ID of the pull request, a ULID. |
| 2 | `version_id` | `string` | ID of the new version, a ULID. |
| 3 | `version` | `ReviewAutomaticVersion` | The value of the automatic version record. |

The source move record needs no field here, because it holds only the pull request ID and the `source_seq` of `version`.
The repository is that of the entry, and `review_sha384` covers the marker.

A `RegisterAutomaticVersion` is valid if it follows these rules.

- The IDs and `version` follow the rules of Section 3.5.15, which allow no unknown field in `version`.
  The `seq` of the record is that of the entry, so `source_seq` is below it and at least `2`.
- `actor` is `forge:` followed by the `forge_client_id` of `version`.
- `actor_token_id` and `actor_account_id` are empty, because no token or person made the request.
- `request_id` is a ULID as Section 3.5.1 spells it.

The last three rules are those of a cancellation (Section 4.11), for the same reason.

- A writer MUST NOT sign an entry with an invalid `RegisterAutomaticVersion`.
- A reader MUST reject an entry as corrupt if it holds a `RegisterAutomaticVersion` that breaks these rules, or if its stored bytes hold a `register_automatic_version` field of another wire type or next to a second `body` field.

A decoder keeps only the last of several bodies and takes a field of another wire type for an unknown one.
The entry could then pass for another one and hide a version ID that is in use.

The entry commits records that no index can hold before manifest version `5` (Section 3.5.15), and the first one raises the manifest to that version for good.
Such an entry in the log of an earlier version is therefore damage.
An entry doesn't say which manifest version it belongs to, so a reader of the entry alone can't tell.
Every reader that finds the entry through a manifest therefore compares it with that manifest's `schema_version`.

- A pod refuses a manifest with such an entry at its `seq` ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 2.1).
- WAL read fails, and verify reports a problem ([Spec 13, Storage API](13-storage-api.md), sections 9 and 12).
- Webhook delivery stops below the entry ([Spec 10, Webhooks](10-webhooks.md), section 5.1).
- The tool that revokes a key pair stops ([Spec 7, Signatures](07-signatures.md), section 9).

## 5. NameClaim, Organization, KeySet, Revocations, Lease, Cursor, and Endorsement

Seven structured objects live outside `repos/<id>/` and hold namespace bindings, public signing keys, token revocations, leases, webhook progress, and endorsements.
The first six are contended objects, so each carries `schema_version` (`1`) and a 16-byte random `writer_token`, and none of them is ever deleted ([Spec 1, Overview and terminology](01-overview.md)).
An endorsement is written once and carries `schema_version` but no `writer_token` (section 5.7).

### 5.1. NameClaim

`NameClaim` lives at `names/<org>/<repo>` and maps a repository's name to its immutable repository ULID ([Spec 6, Names and repository creation](06-names.md)).
Writing the claim create-only is the commit point of repository creation.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `schema_version` | `uint32` | Format version, `1` in this specification. |
| 2 | `writer_token` | `bytes` | 16 random bytes, new on every write. |
| 3 | `repo_id` | `string` | Immutable repository ULID, set at creation and never changed. |

A reader MUST refuse a `NameClaim` whose `schema_version` is `0` or unknown.
A reader MUST refuse a `NameClaim` whose `repo_id` is empty or is not a valid ULID, because `repo_id` becomes part of bucket keys and local cache paths ([Spec 3, Bucket layout](03-bucket-layout.md)).
During create-only read-back after an ambiguous write, a writer recognizes its own claim by comparing `repo_id` against the ULID it generated ([Spec 6, Names and repository creation](06-names.md)).

Repository rename and transfer are not specified yet.
When redirects are added to `NameClaim`, they will raise `schema_version` so older pods refuse claims they cannot interpret ([ADR 0013](../adr/0013-orgs-and-repositories.md)).

### 5.2. Organization

`Organization` lives at `orgs/<org>/org` and records a top-level namespace that owns repositories ([Spec 6, Names and repository creation](06-names.md)).
Like a name claim, it is written create-only and carries an immutable ULID that lets a writer recognize its own creation during read-back.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `schema_version` | `uint32` | Format version, `1` in this specification. |
| 2 | `writer_token` | `bytes` | 16 random bytes, new on every write. |
| 3 | `id` | `string` | Immutable organization ULID, set at creation and never changed. |

A reader MUST refuse an `Organization` whose `schema_version` is `0` or unknown.
A reader MUST refuse an `Organization` whose `id` is empty or is not a valid ULID.

### 5.3. KeySet

`KeySet` lives at `auth/signing-keys` and publishes the public signing keys used to verify WAL entry signatures ([Spec 7, Signatures](07-signatures.md)).
Keeping the public keys in the bucket lets third parties fetch them directly, while trust comes from configured key IDs rather than membership in `KeySet`.
Pods append their public keys at startup with a compare-and-swap loop, and keys are never removed so older entries stay verifiable.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `schema_version` | `uint32` | Format version, `1` in this specification. |
| 2 | `writer_token` | `bytes` | 16 random bytes, new on every write. |
| 3 | `keys` | `repeated bytes` | Public keys encoded as DER `SubjectPublicKeyInfo` (PKIX). |

Each key is stored as PKIX DER so its ASN.1 algorithm OID travels with the key and its SHA-384 digest yields `Signature.key_id` without a custom encoding ([ADR 0012](../adr/0012-signing.md)).
A reader MUST refuse a `KeySet` whose `schema_version` is `0` or unknown.
A reader MUST keep entries in `keys` that it cannot parse or whose algorithm it does not recognize, and a writer MUST preserve those entries when rewriting `KeySet` during a compare-and-swap.
Only signature verification skips keys of unknown algorithms.

### 5.4. Revocations

`Revocations` lives at `auth/revocations` and records revoked access tokens, rewritten by compare-and-swap.
Like the other contended objects in this section, it carries `uint32 schema_version` (`1`) as field `1` and a 16-byte random `bytes writer_token` as field `2`, and a reader MUST refuse a `Revocations` message whose `schema_version` is `0` or unknown.
Its remaining fields, revocation semantics, and verification rules are specified in [Spec 9, Authentication and authorization](09-auth.md).

### 5.5. Lease

A `Lease` gives one process at a time the right to do some piece of work, such as sweeping repositories for webhooks or compacting them.
It is a hint that stops pods from doing the same work twice.
Every write that work makes is still a conditional write that stays safe without the lease, because a lease can't stop a paused process from sending one more request.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `schema_version` | `uint32` | Format version, `1` in this specification. |
| 2 | `writer_token` | `bytes` | 16 random bytes, new on every write. |
| 3 | `holder` | `bytes` | 16 random bytes chosen once per process, empty when the lease is free. |

A lease is created with `If-None-Match: *` and rewritten with `If-Match`, and it is never deleted.
Releasing a lease rewrites it with an empty `holder`, so no store needs a conditional delete.

Pod clocks disagree, so a lease carries no expiry time.
A process instead watches the lease's version.
A process MUST NOT take over a lease with a non-empty `holder` until it has seen the same version of the lease for 30 seconds, measured on its own monotonic clock from its first read of that version.
It MAY take a free lease at once.
The holder renews at least every 10 seconds by rewriting the lease, which gives the lease a new version and restarts every observer's wait.
Pods start a renew 5 to 7.5 seconds after the last one and give it up, with its read-back, after 10 seconds.
A request that hangs then leaves time for another renew before the deadline below.

The holder records its monotonic time before it sends each write.
It MUST stop the work the lease covers 20 seconds after the send of its last write that landed, whether or not it has learned that the lease was taken.
An observer can't read a version before it is written, so it can't take over before 30 seconds after that send, and the holder stops 10 seconds earlier.
If the holder loses touch with the store, it stops at that deadline without being told.

A writer that gets `412 Precondition Failed` or an unknown outcome MUST read the lease back and compare `writer_token` with the token it sent.
A match means the write landed, and the deadline counts from that write's send.
A read-back that names another holder, or a free lease, means the lease is lost.
A read-back that still shows the holder's own earlier token means the renew did not land, and the holder MAY renew again before its deadline.
A lease whose `schema_version` is `0` or unknown MUST NOT be taken over.

### 5.6. Cursor

`Cursor` lives at `events/cursors/<repo-id>` and records, for each webhook, how far through one repository's write-ahead log delivery has got ([Spec 10, Webhooks](10-webhooks.md)).
One object per repository keeps a write small, because a delivery rewrites only the cursor of the repository it belongs to.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `schema_version` | `uint32` | Format version, `1` in this specification. |
| 2 | `writer_token` | `bytes` | 16 random bytes, new on every write. |
| 3 | `delivered` | `map<string, uint64>` | Webhook name to the highest sequence number delivered to it, or to its start value before its first delivery. |

Values only rise.
A writer reads the cursor, raises the values it has progress for, keeps every other value, and writes with `If-Match`, or with `If-None-Match: *` when the cursor is missing.
Two pods that deliver for one repository at once both keep their progress, because each write starts from what the other wrote.
A writer that gets `412 Precondition Failed` or an unknown outcome MUST read the cursor again and repeat the raise, which also finds a write whose reply was lost.
A key that is present with the value `0` means delivery starts at the first entry, which differs from a missing key.
A reader MUST refuse a `Cursor` whose `schema_version` is `0` or unknown, and delivery for that repository stops.

### 5.7. Endorsement

`SignedEndorsement` lives at `auth/endorsements/<key-id>/<scope>` and lists the messages a revoked signing key signed that still count ([Spec 7, Signatures](07-signatures.md)).
It is written once and never rewritten, so it has no `writer_token`.
It has a `schema_version` all the same, inside the signed bytes, because a reader that misreads a list of trusted digests would accept forgeries.

`SignedEndorsement` has the same shape as `SignedEntry`.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `endorsement` | `bytes` | An encoded `Endorsement`. Signatures cover these exact bytes. |
| 2 | `signatures` | `repeated Signature` | Signatures by trusted, unrevoked keys. |

`Endorsement` is the signed content.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `schema_version` | `uint32` | Format version, `1` in this specification. |
| 2 | `key_id` | `string` | The revoked key ID, equal to `<key-id>` in the object key. |
| 3 | `scope` | `string` | A repository ID, `audit` or `endorsements`, equal to `<scope>` in the object key. |
| 4 | `digests` | `repeated bytes` | The SHA-384 of each endorsed signed message, domain prefix included, sorted in ascending byte order. |

A writer MUST sort `digests`.
A reader MUST refuse an `Endorsement` whose `schema_version` is `0` or unknown, and MUST treat the refusal as a failed verification.

### 5.8. BrowserSession

A session record is a `SignedToken` ([Spec 9, Authentication and authorization](09-auth.md)) of at most 4096 bytes.
Its `token` field holds the exact encoded `BrowserSession` bytes.
The MAC covers the ASCII string `margit.v1.BrowserSession`, one zero byte and those bytes, in that order.
It uses HMAC-SHA-384 with the token key named by the MAC.
The distinct prefix prevents a record from serving as an access token.
A reader MUST verify the record MAC, schema version, session ID against the key, SHA-256 digest length, subject, reduced scopes and fixed expiry before accepting a session.

The scopes say only what the session can read.
`writable` records which of them the person could also write at sign-in, so that storage can decide on a write without giving the forge a write token ([ADR 0090](../adr/0090-browser-review-actions.md)).
It holds ascending zero-based positions in the final, sorted and deduplicated `scopes`.
A position is listed when the scope map gave `write` or `admin` on exactly that target.
A wildcard and a repository it covers are different targets, so `write` on `acme/*` doesn't list `acme/app:read`.
A writer fills `writable` only for a session created with write, and leaves it empty for every other one.
The write access route reads the positions, and nothing else allows a write because of them ([Spec 13, Storage API](13-storage-api.md), section 14.1).
A reader MUST refuse a record in which `writable` repeats a position, isn't in ascending order or names a position outside `scopes`.
Such a list has no single meaning, and guessing one could grant a write nobody gave.
An older reader ignores the field and treats the session as one that only reads, so `schema_version` stays `1`.

The logout marker is an empty object.

### 5.9. Account directory

[ADR 0079](../adr/0079-storage-account-directory.md) defines a signed directory of permanent bindings between human accounts and external subjects.
This section defines the encoding and how to check consecutive generations.
Publication, recovery and login are outside this section.

`SignedAccountDirectory` carries the encoded directory and its two signatures.
A reader MUST reject an envelope larger than 8 MiB before decoding it.
The encoded bindings, including each field tag and length, occupy at most 7 MiB.
The remaining fields, including the envelope framing and signatures but excluding version 2 state records, occupy at most 1 MiB.
Version 2 reserves the space for state records within the 7 MiB binding limit (section 5.9.5).
The separate limits leave room for rotation and recovery even when the binding set is full.

#### 5.9.1. Canonical encoding

A recovery record can omit unchanged bindings.
Reconstruction must reproduce the signed bytes exactly.

- Emit fields in ascending field number order, with the wire types in Appendix A.
  Use the shortest varint for every tag, length and integer.
- Omit default scalar values.
  Emit each singular field at most once.
  Keep repeated elements in their specified order.
- Use the exact UTF-8 bytes of each string without case folding or Unicode normalization.
  Reject unknown fields at every level.
  Adding a field to this closed format requires a new schema version.

A reader MUST reject any noncanonical encoding, including unknown fields in nested messages.
The envelope contains the payload followed by one ML-DSA-87 signature and one ECDSA-P384-SHA384 signature in that order.
Each encoded Signature is at most 5 KiB, excluding the envelope tag and length.
[Spec 7](07-signatures.md#31-account-directory) defines the signed message.

#### 5.9.2. Version 1

Directory, epoch, account and audit event IDs are uppercase ULIDs.
The writer token is 16 fresh random bytes.
The directory retains the initialization event ID and records the latest mutation's event ID.
Only initialization uses the same ID for both.

A reader MUST reject an unknown version or mutation and any header inconsistent with the mutation.

- Initialization starts generation 1 with no bindings, preceding digest or parent.
- Binding, changing clients and re-signing use a generation above 1 and carry the 48-byte SHA-384 digest of the previous signed envelope.
  They omit the parent.
- Recovery starts a different epoch at the parent generation plus one.
  It omits the preceding digest and records the parent epoch, positive generation and SHA-384 digest of the parent signed envelope.

A reader MUST check the directory ID, epoch, starting generation, issuer and complete client set against external configuration.
The generation cannot precede the pinned starting generation.
Only initialization and recovery occur at that starting generation.
The issuer is an HTTPS URL of at most 2048 bytes with a hostname and no userinfo.
The browser and CLI client IDs are required.
The forge client ID is empty when browser sessions are disabled.
Configured client IDs are distinct and at most 1024 bytes each.
Compare each value byte for byte in its role.

A reader MUST check the binding size limit, subject order, account IDs and binding events.
Subjects are 1 to 255 bytes and strictly increasing in byte order.
Each account ID and each binding event occurs once in the binding list.
No binding uses the initialization event.
Exactly one binding uses the latest event for a bind mutation.
No binding uses the latest event for any other mutation.

#### 5.9.3. Consecutive generations within an epoch

A valid signature on each directory alone cannot establish that the second preserves the first.
A reader checking a transition MUST verify both signed envelopes against their respective configurations and check the following rules.

- The schema version, directory ID, epoch, pinned starting generation, initialization event ID and issuer stay the same.
  Only a recovery can change the version, because it starts an epoch.
- The generation advances by one without wrapping.
  The preceding digest covers the entire previous signed envelope, including its signatures.
  The writer token and latest event ID each differ from the previous generation's.
- A bind inserts exactly one binding with the latest event ID and preserves the client set.
  A client update can change the client set.
  Re-signing preserves it.
  All three operations preserve every existing subject, account ID and binding event ID.
  Only a bind can add a binding.

Initialization and recovery start epochs, so neither can follow another generation within the same epoch.
[Spec 3, section 4.8](03-bucket-layout.md#48-the-first-generation-of-a-recovered-epoch) specifies how a recovery follows the last generation of its parent epoch.
Checking a pair of envelopes cannot establish that either generation was published or archived.

#### 5.9.4. Account state records

[ADR 0083](../adr/0083-account-suspension.md) adds suspension to the directory.
An `AccountState` record says whether one account is suspended and which of its credentials stay refused after it is reactivated.
An account without a record is active.

Version 2 holds these records in the `states` field (section 5.9.5).
Version 1 does not have that field, although both versions share one protobuf message.
A reader MUST reject a version 1 directory that has any element in `states`, even an empty one.
Otherwise a pod that does not enforce suspension could accept a directory that suspends someone.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `account_id` | `string` | ULID of an account in the binding list. |
| 2 | `suspended` | `bool` | Whether the account is suspended. |
| 3 | `not_before` | `Timestamp` | Credentials issued before this time are refused. Unset until the first reactivation. |
| 4 | `event_id` | `string` | ULID of the audit event of the record's last change. |

A reader MUST reject a list of state records that breaks any of the following rules.

- Account IDs are strictly increasing in byte order, and each one occurs in the binding list.
- Each event ID occurs once among the state records and the bindings.
- `not_before`, when set, is a whole number of seconds from 1 to 2^35 - 1 after the Unix epoch.
  Zero is rejected because it would be a second encoding of an unset time.
- A record with `suspended` false has `not_before` set, because only a reactivation produces one.

The upper bound on `not_before` falls in the year 3058 and limits its varint to 5 bytes.
The largest record then takes 68 bytes as an element of a repeated field numbered 15 or lower, including the field tag and length.
Version 2 counts those 68 bytes for every binding toward the 7 MiB binding limit, whether or not the account has a record.
Without that reservation, a full directory could not suspend anyone.

A suspension or a reactivation changes the record of one account.
A reader checking such a change MUST reject it unless all of the following rules hold.

- Exactly one record is added or changed, and its event ID is that of the write.
  Every other record stays the same, and none is removed.
- A suspension applies to an active account and leaves `not_before` as it was.
- A reactivation applies to a suspended account and sets `not_before` no earlier than the stored value.
  An earlier value would make refused credentials valid again.

#### 5.9.5. Version 2

Version 2 is version 1 with the state records of section 5.9.4 after the bindings.
The records sit inside the signed payload, so nobody can remove a suspension without breaking both signatures.
The envelope, the signed message, the canonical encoding and every rule of section 5.9.2 stay the same.

`schema_version` is `2`, and the payload gains one field.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 14 | `states` | `repeated AccountState` | State records sorted by account ID, at most one per account. |

A directory without state records omits it, and every account in it is active.

Version 2 holds fewer accounts than version 1, because it reserves room for a record of each one.
A version 1 directory near its limit therefore may not fit in version 2.

Version 2 also adds two mutations.
`ACCOUNT_MUTATION_SUSPEND` suspends one account, and `ACCOUNT_MUTATION_REACTIVATE` lifts the suspension of one.
The account is the one whose state record has the latest event ID, so the signed directory names exactly what the write changed.
The header follows the rules for re-signing in section 5.9.2.

- A reader MUST reject a version 1 directory whose mutation is a suspension or a reactivation.
  Version 1 has no state record that such a write could change.
- A reader MUST reject a version 2 directory whose encoded bindings, plus 68 bytes for each binding, exceed 7 MiB.
- A reader MUST reject a version 2 directory in which a state record has the initialization event ID.
  Initialization creates no accounts, so it cannot have changed one.
- A reader MUST reject a version 2 directory written by a suspension or a reactivation unless exactly one state record has the latest event ID.
- A reader MUST reject that record unless `suspended` is true after a suspension and false after a reactivation.
- A reader MUST reject a version 2 directory written by any other mutation in which a state record has the latest event ID.
  Such a record names a write that did not produce it.
- A reader MUST reject a version 2 directory written by a bind in which the account of the inserted binding has a state record.
  That account did not exist before the bind, so no earlier write can have suspended it.

The rules of section 5.9.3 also hold between two version 2 generations.
Without a rule for the state records, a re-signing could lift a suspension that nobody asked to lift.
A reader checking a transition between version 2 generations MUST also reject it unless all of the following rules hold.

- Both directories have version 2.
- A suspension or a reactivation changes the state records as section 5.9.4 allows, and preserves every binding and the client set.
- Every other mutation preserves every state record.

These checks compare `not_before` with the stored value only.
They use no clock, so they cannot tell whether a reactivation chose a time late enough to refuse the credentials issued before it.
[Spec 3, section 4.4](03-bucket-layout.md#44-account-directory) says which time the writer chooses.

A new directory starts in version 2 ([Spec 3, section 4.4](03-bucket-layout.md#44-account-directory)).
Pods with accounts enabled use only version 2 ([Spec 9, section 7.8](09-auth.md#78-turning-accounts-on)).
Only the fenced recovery of [Spec 3, section 4.9](03-bucket-layout.md#49-publication-of-a-recovered-epoch) can upgrade a version 1 directory to version 2, because it verifies the version 1 history that holds the bindings.
A process configured for version 1 MUST refuse a version 2 directory at `auth/accounts` and MUST NOT write one.
The offline replay and the reconciliation of [Spec 3](03-bucket-layout.md#46-offline-replay-of-an-epoch) can read a version 2 epoch when the operator states that version, because they never write to the live bucket.

[Spec 3, section 4.4](03-bucket-layout.md#44-account-directory) specifies how a process configured for version 2 reads, initializes and replaces a directory, and how it suspends or reactivates an account.

### 5.10. Account archive records

An `AccountArchiveRecord` holds one generation's recovery data and its signed audit intent.
The record, delta and signed wrappers use the canonical encoding in section 5.9.1.
Keep the signed audit payload verbatim.
The whole record fits in 8 MiB plus 65 KiB, including up to 64 KiB for the signed intent.
Exactly one of the following fields is present.

- `snapshot` holds the entire signed directory at the pinned start of an epoch.
  Its mutation is initialization or recovery.
- `delta` holds an encoded `AccountArchiveDelta` of at most 32 KiB.
  It contains a header with every directory field except the bindings and state records, the original signatures and the SHA-384 digest of the resulting signed envelope.
  The header carries the preceding digest.
  A bind adds the inserted binding, and a suspension or a reactivation adds the state record it changed in `changed`.

The record's `schema_version` is that of the directory it describes, so version 2 records hold version 2 directories.
Version 1 has no `changed` field, although both versions share one protobuf message.
A record is never rewritten, so one with the wrong version would stay in the archive for as long as the epoch does.

- A writer MUST NOT put a directory in a record of another version.
- A replay reader MUST reject a record unless the record and its directory both have the version of the epoch.
- A reader MUST reject a delta with bindings or `states` in its header.
  Replay fills in both from the previous generation and would not notice them.
- A reader MUST reject a version 1 delta that has `changed`.
- A reader MUST reject a version 2 delta unless `changed` is present exactly when the mutation is a suspension or a reactivation.
  A re-signing that repeated an unchanged state record would rebuild the same directory, and one generation would then have two valid records.
- A reader MUST reject a delta in which the event ID of `changed` is not the latest event ID in the header.

An epoch that an older build initialized has version 1 records, and every newer epoch has version 2 records.

A replay reader MUST start at the pinned snapshot, or at a generation the same process already verified back to that snapshot, and verify each consecutive signed directory and its corresponding signed intent before advancing.
A process that resumes this way holds the generation in memory, and first confirms its record in the archive and verifies it as a replay would ([Spec 3, Bucket layout](03-bucket-layout.md#44-account-directory)).
For each delta, verify the previous envelope digest and retain every previous binding and state record.
Insert the new binding, if present, in subject order.
Put the changed state record, if present, in place of the account's previous one, or insert it in account ID order if there is none.
Encode the directory and its original signatures and compare the resulting envelope digest.
Check the transition under section 5.9.3, and for version 2 also under section 5.9.5, with the confirmed client configuration for each generation.
Verify the intent under [Spec 11](11-audit-log.md#33-bodies).
For a suspension or a reactivation, that ties the changed account to the administrator and the token in the intent.
A failed step leaves replay at the last verified generation.

### 5.11. Signer keys

`auth/signer-keys` holds a `SignedSignerKeys`, which has the encoded `SignerKeys` and the two signatures over those bytes ([Spec 7, section 3.2](07-signatures.md#32-signer-keys)).
[Spec 3, section 4.10](03-bucket-layout.md#410-signer-keys) says who writes it and when.

`SignerKeys` has these fields.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `schema_version` | `uint32` | `1`. |
| 2 | `writer_token` | `bytes` | 16 random bytes, new on every write. |
| 3 | `directory_id` | `string` | The ID of the [account directory](#59-account-directory) that the account IDs come from. |
| 4 | `generation` | `uint64` | `1` in the first object, and one higher on every write. |
| 5 | `keys` | `repeated SignerKey` | The keys, removed ones included. |

Each `SignerKey` is one public key.
The object holds its fingerprint and never the key itself, because a signature carries the public key along.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `fingerprint` | `bytes` | The 32-byte SHA-256 digest of the public key in the SSH wire format. |
| 2 | `algorithm` | `string` | The SSH key type, such as `ssh-ed25519`. |
| 3 | `account_id` | `string` | The owner's account ID. |
| 4 | `title` | `string` | What the owner calls the key, up to 100 characters. |
| 5 | `added_at` | `google.protobuf.Timestamp` | When the key was added, or last added again. |
| 6 | `removed_at` | `google.protobuf.Timestamp` | When the key was removed, and absent while it counts. |
| 7 | `event_id` | `string` | The ULID of the audit event of the last change to the key. |
| 8 | `removed_by_admin` | `bool` | Whether a host administrator removed the key, also after its owner had, or a restore marked it as removed. |

A fingerprint belongs to one account for good.
A removed key stays in the list, so nobody else can register it, and only its own account can add it again.

- A reader MUST refuse a `SignerKeys` that names another directory than the one the reader is configured with, or that has a `writer_token` of another length than 16 bytes or a `generation` of 0.
- A reader MUST refuse a `SignerKeys` in which a fingerprint isn't 32 bytes or appears twice, or in which a key has no algorithm, or an `account_id` or `event_id` that isn't a ULID.
  With two owners for one key, the answer to who signed a commit would depend on the order of the list.

### 5.12. Gitea commit statuses

`CommitStatuses` at `compat/statuses/<repo-id>/<sha>` holds reports for display in reverse write order.
The order says nothing about when the jobs ran.
These reports are unsigned and never satisfy a required check.
All contexts and reporters share one list, so no reader needs to scan a prefix to find the newest reports.

- A reader MUST distinguish a missing object from an empty or damaged one and refuse the whole list on any error.
- The encoded object MUST fit in 64 KiB, including unknown fields, and carry a 16-byte `writer_token`.
- `repo_id` and `commit` MUST match the repository ULID and full commit ID in the key.
- `rows` MUST contain 1 to 30 reports with distinct `request_id` values.
- Each report MUST carry the request ULID in `request_id`, the service account subject in `reporter_subject` and a ULID in `token_id`, all as in Section 3.5.1.
- `state` MUST be `pending`, `success`, `error`, `failure` or `warning`.
- The required `context` and optional `description` and `target_url` MUST follow Section 3.5.12, including its limits and credential rules.
- Readers and writers MUST refuse an unknown field that uses a known field number.

An empty optional string and an absent one mean the same thing.
Section 6.1 preserves unknown fields on the list and on every retained row.
An unknown field with a known number could overwrite a checked value when the object is encoded again.

#### 5.12.1. Publishing a report

A writer reads the list and stops on any error except absence.
It refuses a request ID already present, since it needs that ID to recognize its own write.
The writer MUST prepend the same row on every attempt, dropping only the oldest row when the list is full.
It uses a fresh `writer_token` to create a missing list or replace the version it read ([Spec 3, Bucket layout](03-bucket-layout.md#42-contended-objects)).
Before every PUT, including a resend, the writer MUST require confirmation of access, repository ID, subject and token.

The writer MUST limit publication to 60 seconds from the initial read, including read-back, and each store request to ten seconds or the remaining time, whichever is shorter.
An earlier caller deadline takes precedence.
A successful PUT settles the report.
On precondition failure or unknown outcome the writer MUST read the list back and apply the first matching rule below.
The writer retries failed read-back requests until the deadline, stopping on corruption.
Read retries, resends and retries on a new version use the jittered waits of [Spec 5, The write-ahead log and commit protocol](05-wal.md#5-resolving-a-failed-cas), capped at two seconds.
Two rows match only if all fields agree, including the exact bytes of unknown fields.

| Observation | Result |
| --- | --- |
| The exact row survives anywhere in the list | Success |
| The request ID matches a different row | Unknown outcome |
| The version is unchanged, including continued absence | Resend identical bytes with the same condition up to three times, then report unknown outcome |
| A new version lacks the request ID and retains the former first row, or a competing creation lacks the ID and has fewer than 30 rows | Retry with a fresh writer token on the new version, starting at most five retries in the first ten seconds of publication, then report contention |
| Anything else, including corruption, a failed resend or loss of access before a resend | Unknown outcome |

A later write would evict the former first row before it could evict the new one.
Without evidence that the writer lost the race, another attempt on a new version could publish the same report twice.

### 5.13. SSH login keys

`auth/ssh-login-keys` holds a `SignedSSHLoginKeys` wrapping an encoded `SSHLoginKeys` and its signatures (Appendix A.17).
[Spec 3, Bucket layout](03-bucket-layout.md#411-ssh-login-keys) covers reading, initialization, re-signing, addition, renewal, revocation, exemption and restore.
The 4 MiB limit covers the entire signed registry, including the envelope and signatures.
[Spec 7, Signatures](07-signatures.md#33-ssh-login-keys) defines the signed bytes, size checks and verification.

The registry has its own epoch ULID, new on initialization and restore.
Each fingerprint belongs to one account for good, even after revocation.
A revoked key stays as a tombstone so nobody can add it again.
An active key can lack a grant after a restore.

- The registry MUST name the configured account directory ULID and carry an epoch ULID, a positive generation and a 16-byte writer token.
- A reader MUST reject unknown fields anywhere in the version 1 payload, including in timestamps.
- Each key MUST have a distinct 32-byte SHA-256 fingerprint of the SSH wire key, an algorithm of `ssh-ed25519`, `ssh-rsa` or `ssh-mldsa44-ed25519`, and ULIDs for the owner and last audit event.
- A reader MUST apply the following limits and reject a grant on a tombstone or an exemption on an active key.

| Keys | Registry | Per owner |
| --- | --- | --- |
| Active, with or without a grant | 512 | 5 |
| Total | 8,192 | 50, excluding exempt tombstones |

Including each entry's tag and length, 4 KiB per active key and 192 bytes per tombstone leave room for every active key to hold a full grant.
Adding a field to this closed format takes a new schema version.

An `SSHGrant` names a human subject as in [Spec 9, Authentication and authorization](09-auth.md#3-principals), with a `sub` of 1 to 255 bytes.
`signed_in_at` is the earlier of the identity provider's `auth_time` and the callback time.
The ULID in `token_id` gives the credential's issue time for revocation.

- A reader MUST reject a grant unless the subject and token ID have these forms, the two timestamps are valid, expiry is exactly eight hours after sign-in and the issue time falls between the sign-in millisecond inclusive and expiry exclusive.
- The grant MUST carry a nonempty, strictly increasing list of [repository scopes](09-auth.md#82-scopes) with action `read` or `write`, taking at most 2 KiB including field tags and lengths.

## 6. Evolution rules

During a rolling upgrade, pods running two releases read and write the same bucket at the same time.
If a newer release changed a wire type or an older pod stripped fields it did not recognize during a manifest compare-and-swap, concurrent pods would corrupt repository state.
The rules below separate wire-level evolution requirements from the release compatibility policy ([ADR 0003](../adr/0003-versioning.md), [ADR 0008](../adr/0008-protobuf-formats.md)).

### 6.1. Wire and schema rules

Every change to a `margit.v1` message MUST obey these rules:

1. Field numbers MUST NOT be reused, and the wire type of an existing field MUST NOT change.
   Reusing a field number or changing a type causes older objects in a bucket to decode with wrong values or fail decoding.
1. Writers MUST preserve unknown protobuf fields when decoding, modifying, and re-encoding any message.
   Preserving unknown fields stops an older pod performing a compare-and-swap on `Manifest` or `KeySet` from erasing fields written by a newer release.
1. New features MUST add new message types or new `Entry.body` `oneof` cases instead of redefining existing ones.
   Readers MUST skip an `Entry` whose `body` case they do not recognize rather than failing to read the log.
1. Readers MUST refuse any `Manifest`, `NameClaim`, `Organization`, `KeySet`, `SignerKeys`, `SSHLoginKeys`, `Revocations`, `Lease`, `Cursor`, `CommitStatuses`, or `Endorsement` whose `schema_version` is `0` or any value they do not support.
   Any format change that an older reader cannot handle safely by preserving unknown fields MUST raise `schema_version`, so older pods fail closed.

### 6.2. Release compatibility policy

margit follows [Semantic Versioning 2.0.0](https://semver.org/).
Until the bucket formats and storage API are declared stable at `v0.1.0`, every release is a pre-release, either of `0.0.0`, such as `v0.0.0-alpha.1`, or a release candidate for `0.1.0`, such as `v0.1.0-rc.1` ([ADR 0003](../adr/0003-versioning.md), [ADR 0070](../adr/0070-release-candidates-for-v0.1.0.md)).

Before `v0.1.0`, there is no compatibility between pre-releases.
Any pre-release may change bucket formats, rolling upgrades across pre-releases are not supported, and existing buckets may need to be recreated when upgrading.
Contended objects still carry `schema_version` and readers still refuse unknown versions during pre-release development, so a mismatched pod fails closed rather than writing corrupt state.

From `v0.1.0` onward, two adjacent minor releases MUST be able to operate against the same bucket concurrently.
Every new format, field, or entry body type MUST follow a two-release rollout.
Release N adds support for reading the new format, and release N+1 is the earliest release that MAY write it.
Because pods on release N already read the new format or preserve unknown fields through rewrites, release N and release N+1 can share a bucket during a rolling upgrade.

Two exceptions let release N preserve data that N+1 has already introduced.
The first is manifest version `5` ([ADR 0114](../adr/0114-version-five-review-hash.md#rolling-upgrade)).
After N+1 raises a repository to version `5`, a push to that repository can still reach a pod on N, and refusing it would stop pushes until the upgrade ends.
Release N therefore MAY commit to and compact a manifest that already has version `5`, but it never introduces that version (Section 3.7).
Release N can also preserve existing signer pins on a branch, or remove some or all of them ([ADR 0134](../adr/0134-required-ssh-signatures.md)).
Every pod has to run N before the first one runs N+1.

### 6.3. Formats not specified yet

Post-push events are not specified yet.
Audit events are specified in [Spec 11, Audit log](11-audit-log.md), and their protobuf definitions are in appendix A.8.
When defined, they will be added as new `margit.v1` messages following the evolution rules in this section.
Access tokens (`AccessToken`, `SignedToken`), OIDC login state (`LoginState`), approval confirmations (`ReviewConfirmation`), merge tickets (`MergeTicket`), merge confirmations (`MergeConfirmation`), SSH login confirmations (`SSHLoginConfirmation`), branch protection confirmations (`RefPolicyConfirmation`), admission requests (`AdmissionRequest`), and token revocations (`Revocations`) are specified in [Spec 9, Authentication and authorization](09-auth.md).

## References

This document relies on the BCP 14 requirement keywords and references the companion specifications and architecture decision records below.

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- T. Preston-Werner, [Semantic Versioning 2.0.0](https://semver.org/).
- [Spec 1, Overview and terminology](01-overview.md).
- [Spec 2, The object store contract](02-object-store.md).
- [Spec 3, Bucket layout](03-bucket-layout.md).
- [Spec 5, The write-ahead log and commit protocol](05-wal.md).
- [Spec 6, Names and repository creation](06-names.md).
- [Spec 7, Signatures](07-signatures.md).
- [Spec 8, Git over HTTP](08-git-http.md).
- [Spec 9, Authentication and authorization](09-auth.md).
- [ADR 0003, Versioning and compatibility](../adr/0003-versioning.md).
- [ADR 0008, Protobuf formats](../adr/0008-protobuf-formats.md).
- [ADR 0012, Signing keys and signed WAL entries](../adr/0012-signing.md).
- [ADR 0013, Organizations, repository create and default branch](../adr/0013-orgs-and-repositories.md).
- [ADR 0076, Pull request versions and fast-forward merges](../adr/0076-pull-request-versions.md).
- [ADR 0087, Review storage](../adr/0087-review-storage.md).
- [ADR 0089, Review index format](../adr/0089-review-index.md).
- [ADR 0092, Browser merge](../adr/0092-browser-merge.md).
- [ADR 0093, Ref policy](../adr/0093-ref-policy.md).
- [ADR 0094, Retention of review nodes](../adr/0094-review-node-retention.md).
- [ADR 0098, Required status checks](../adr/0098-required-status-checks.md).
- [ADR 0112, Automatic pull request versions](../adr/0112-automatic-pull-request-versions.md).
- [ADR 0114, Review hash of manifest version 5](../adr/0114-version-five-review-hash.md).
- [ADR 0131, Gitea commit statuses for display](../adr/0131-gitea-commit-statuses.md).
- [ADR 0134, Required SSH signatures on protected branches](../adr/0134-required-ssh-signatures.md).

## Appendix A. Protobuf definitions

The `.proto` files below define the normative wire schema for the messages detailed in this document.
The other four files (`token.proto`, `login.proto`, `revocations.proto`, and `admission.proto`) are specified in [Spec 9, Authentication and authorization](09-auth.md).

### A.1. manifest.proto

```proto
syntax = "proto3";

package margit.v1;

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// Manifest is the current state of one repository, rewritten by CAS.
message Manifest {
  // 2, 3 with review state, 4 with a ref policy, or 5 once the review index has
  // had an automatic version. A reader also accepts 1, which has no sha384, and
  // refuses versions it doesn't know.
  uint32 schema_version = 1;
  // 16 random bytes, new on every write, so manifest versions never repeat.
  bytes writer_token = 2;
  // Sequence of the newest WAL entry.
  uint64 seq = 3;
  // Sorted by name, no duplicates.
  repeated Ref refs = 4;
  // Live packs.
  repeated Pack packs = 5;
  // WAL entries above the latest checkpoint, oldest first.
  repeated ObjectRef entries = 6;
  // Full ref name under refs/heads/. HEAD is always a symbolic ref to it.
  bytes default_branch = 7;
  // Unset for a new repository, which is private.
  Visibility visibility = 8;
  // The latest checkpoint, unset before the first compaction.
  ObjectRef checkpoint = 9;
  // SHA-384 of every byte before this field, which is the last one in the
  // object. See docs/adr/0060-corrupt-metadata.md.
  bytes sha384 = 10;
  // Schema versions 3 and 5 require it, and version 4 can have it. Readers and
  // writers refuse it in versions 1 and 2. See docs/adr/0087-review-storage.md.
  ReviewState review = 11;
  // Schema version 4 requires it, and version 5 can have it. Readers and writers
  // refuse it in every other version. See docs/adr/0093-ref-policy.md.
  RefPolicy ref_policy = 12;
}

// ReviewState names the review index of one repository.
message ReviewState {
  // The marker set when review was enabled, always initial-<ulid>. A
  // restored-<ulid> marker exists only in the operator's marker file, never in
  // a manifest.
  string marker = 1;
  // Sequence of the last WAL entry up to which the index is complete.
  uint64 through_seq = 2;
  // The root node of the index.
  ObjectRef root = 3;
}

// RefPolicy is the ref policy of one repository. Readers refuse unknown fields
// anywhere in it. See docs/adr/0093-ref-policy.md.
message RefPolicy {
  // A ULID, new on every policy write.
  string revision = 1;
  // At most 100, sorted by ref, no duplicates. Empty in an emptied policy.
  repeated RefPolicyRule rules = 2;
}

// RefPolicyRule protects one branch.
message RefPolicyRule {
  // Full ref name under refs/heads/, matched byte for byte.
  bytes ref = 1;
  // 0 to 100. Above 0, only a merge with that many approvals moves the branch.
  // It is uint64 because decoders truncate a larger varint to fit a uint32,
  // which could turn it into 0.
  uint64 required_approvals = 2;
  // At most 20, sorted by context and then reporter, no duplicates. With any,
  // only a merge moves the branch, also at 0 approvals. A policy has at most 100
  // distinct pairs. See docs/adr/0098-required-status-checks.md.
  repeated RequiredCheck required_checks = 3;
  // Sorted by account ID, then fingerprint. Release N enforces existing
  // pins and permits their removal. Adding a pair to a branch needs N+1.
  // See docs/adr/0134-required-ssh-signatures.md.
  repeated RequiredSSHSigner required_ssh_signers = 4;
}

// RequiredCheck names a check that must succeed before a merge.
message RequiredCheck {
  // Check name, matched byte for byte.
  string context = 1;
  // The only service account whose result counts, as serviceaccount:<name>.
  string reporter = 2;
}

// Visibility decides who may read a repository. Readers treat every value
// other than VISIBILITY_PUBLIC as private, including values a later release
// adds. See docs/adr/0021-visibility-and-builtin-authorizer.md.
enum Visibility {
  VISIBILITY_UNSPECIFIED = 0;
  VISIBILITY_PRIVATE = 1;
  VISIBILITY_PUBLIC = 2;
}

message Ref {
  // Git allows ref names that aren't UTF-8.
  bytes name = 1;
  // Hex object ID.
  string oid = 2;
}

// ObjectRef describes an object in the bucket. Readers verify size and hash.
message ObjectRef {
  string key = 1;
  uint64 size = 2;
  bytes sha384 = 3;
}

message Pack {
  ObjectRef data = 1;
  ObjectRef index = 2;
}

// RequiredSSHSigner pins one signing key of a human account.
message RequiredSSHSigner {
  // Account ULID.
  string account_id = 1;
  // The 32 bytes of the SHA-256 digest of the SSH public key.
  bytes fingerprint = 2;
}
```

### A.2. wal.proto

```proto
syntax = "proto3";

package margit.v1;

import "google/protobuf/timestamp.proto";
import "margit/v1/manifest.proto";
import "margit/v1/review.proto";

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// SignedEntry is the content of one WAL object.
message SignedEntry {
  // An encoded Entry. Signatures cover these exact bytes.
  bytes entry = 1;
  repeated Signature signatures = 2;
}

message Signature {
  string algorithm = 1;
  string key_id = 2;
  bytes value = 3;
}

// Entry is one WAL entry. A reader that doesn't know the body type skips it.
message Entry {
  uint64 seq = 1;
  // Pod clock.
  google.protobuf.Timestamp time = 2;
  string repo_id = 3;
  // The subject of the principal that caused the entry, or forge:<client-id> in
  // a CancelMerge or RegisterAutomaticVersion. Empty in entries written before
  // margit recorded it.
  string actor = 4;
  // The ID of the token the actor authenticated with, or empty.
  string actor_token_id = 5;
  // The ULID of the HTTP request that caused the entry, or empty.
  string request_id = 6;
  // SHA-384 of the state the entry produces. See docs/adr/0052-signed-state-hash.md.
  // Empty in entries written before margit recorded it.
  bytes state_sha384 = 7;
  // SHA-384 of Manifest.review. Empty in every entry so far. See
  // docs/adr/0087-review-storage.md.
  bytes review_sha384 = 8;
  // The ID of the human account that authentication found for the actor. Empty
  // if it found none, and in entries written before margit recorded it. Never
  // infer it from actor. See docs/adr/0086-approval-attestations.md.
  string actor_account_id = 9;
  // SHA-384 of Manifest.ref_policy. Empty if the manifest has none. See
  // docs/adr/0093-ref-policy.md.
  bytes ref_policy_sha384 = 10;
  oneof body {
    Push push = 16;
    CreateRepository create_repository = 17;
    SetDefaultBranch set_default_branch = 18;
    SetVisibility set_visibility = 19;
    EnableReview enable_review = 20;
    RegisterPullRequest register_pull_request = 21;
    RegisterVersion register_version = 22;
    Approve approve = 23;
    Withdraw withdraw = 24;
    CancelMerge cancel_merge = 25;
    SetRefPolicy set_ref_policy = 26;
    ReportCheck report_check = 27;
    RegisterAutomaticVersion register_automatic_version = 28;
  }
}

message Push {
  repeated RefUpdate updates = 1;
  // Unset when the push adds no objects.
  Pack pack = 2;
  // Set only for the merge of a pull request, whose one update moves the target
  // branch from target_oid to source_oid. The entry's actor merges. No release
  // writes it yet. See docs/adr/0087-review-storage.md.
  MergeBinding merge = 3;
  // Only with an actor account and no merge. No writer in this release.
  // See docs/adr/0139-ssh-push-certificates.md.
  PushCertificate certificate = 4;
}

message RefUpdate {
  bytes ref = 1;
  // Empty for a new ref.
  string old_oid = 2;
  // Empty for a deleted ref.
  string new_oid = 3;
}

// CreateRepository is the first entry of every repository, at seq 1.
message CreateRepository {
  string org = 1;
  // The repository's name at creation.
  string name = 2;
  bytes default_branch = 3;
}

message SetDefaultBranch {
  bytes old = 1;
  bytes new = 2;
}

// SetVisibility changes who may read the repository. An unset visibility is
// recorded as VISIBILITY_PRIVATE.
message SetVisibility {
  Visibility old = 1;
  Visibility new = 2;
}

// EnableReview turns on review storage for the repository. No release writes it
// yet. See docs/adr/0087-review-storage.md.
message EnableReview {
  // The marker the entry puts in Manifest.review, initial-<ulid>.
  string marker = 1;
}

// RegisterPullRequest registers a pull request with its first version. The
// entry's actor is the opener and the version's author. No release writes it
// yet. See docs/adr/0087-review-storage.md.
message RegisterPullRequest {
  // The pull request's ID, a ULID. The ID of the first version is in
  // pull_request.
  string pull_request_id = 1;
  ReviewPullRequest pull_request = 2;
  ReviewVersion first_version = 3;
}

// RegisterVersion registers a later version of a pull request. The entry's
// actor is its author. No release writes it yet. See
// docs/adr/0087-review-storage.md.
message RegisterVersion {
  // The IDs of the pull request and the version, both ULIDs.
  string pull_request_id = 1;
  string version_id = 2;
  ReviewVersion version = 3;
}

// Approve records a reviewer's approval of one registered version. The entry's
// actor is the reviewer. Every field but latest_withdrawal_seq is required. No
// release writes it yet. See docs/adr/0086-approval-attestations.md.
message Approve {
  // A ULID. An API client makes it before it sends the approval. For an approval
  // on storage's confirmation page, storage makes it and keeps it in the
  // authenticated confirmation cookie. See docs/adr/0091-browser-approval.md.
  string operation_id = 1;
  // Digest of the approval request, 48 bytes.
  bytes request_digest = 2;
  // ULIDs.
  string pull_request_id = 3;
  string version_id = 4;
  // Full names of two different branches. Git allows names that aren't UTF-8.
  bytes source_ref = 5;
  bytes target_ref = 6;
  // Hex commit IDs of both branch tips and their merge base.
  string source_oid = 7;
  string target_oid = 8;
  string merge_base = 9;
  // The WAL sequence of the latest withdrawal of the reviewer's approval of this
  // version, or 0 if there is none.
  uint64 latest_withdrawal_seq = 10;
  ReviewApproval approval = 11;
}

// Withdraw records that a reviewer's approval of a version was withdrawn. The
// entry's actor withdrew it, and is the reviewer or an admin. Every field is
// required. No release writes it yet. See
// docs/adr/0086-approval-attestations.md.
message Withdraw {
  // Made by the client before it sends the withdrawal, a ULID.
  string operation_id = 1;
  // Digest of the withdrawal request, 48 bytes.
  bytes request_digest = 2;
  // ULIDs.
  string pull_request_id = 3;
  string version_id = 4;
  // The account whose approval is withdrawn, a ULID.
  string reviewer_account_id = 5;
  ReviewWithdrawal withdrawal = 6;
}

// CancelMerge records that a forge client cancelled its own merge before it
// committed. The entry's actor is forge:<client-id>, with the client in the
// binding. It has a request ID, but no token ID or account ID, because no person
// made the request. No release writes it yet. See
// docs/adr/0101-forge-cancellation-actor.md.
message CancelMerge {
  // The binding of the merge that is cancelled. Required.
  MergeBinding merge = 1;
}

// SetRefPolicy replaces the ref policy of the repository. Readers refuse unknown
// fields anywhere in it, and an entry whose ref_policy_sha384 isn't the hash of
// new. See docs/adr/0093-ref-policy.md.
message SetRefPolicy {
  // Unset if the repository had no policy.
  RefPolicy old = 1;
  // Never unset, and its revision differs from the one of old.
  RefPolicy new = 2;
}

// ReportCheck records the result of a check for one commit. The entry's actor
// is the reporter. No release writes it yet. Readers refuse an entry whose
// result breaks the rules of its record. See
// docs/adr/0098-required-status-checks.md.
message ReportCheck {
  // The full OID of the commit.
  string commit = 1;
  // The value of the check result record. Its reporter_subject and token_id are
  // the entry's actor and actor_token_id.
  ReviewCheckResult result = 2;
}

// RegisterAutomaticVersion registers a version of a pull request that a forge
// client asked for after the source branch moved. The entry's actor is
// forge:<client-id>, with the client in version. It has a request ID, but no
// token ID or account ID, because no person made the request.
// See docs/adr/0112-automatic-pull-request-versions.md.
message RegisterAutomaticVersion {
  // The IDs of the pull request and the new version, both ULIDs.
  string pull_request_id = 1;
  string version_id = 2;
  // The value of the automatic version record. Its source_seq is also the value
  // of the source move record.
  ReviewAutomaticVersion version = 3;
}

// PushCertificate records storage's verdict without the certificate itself.
message PushCertificate {
  // SHA-256 of the SSH wire key.
  bytes fingerprint = 1;
  // The actual SSH signature format, such as rsa-sha2-512.
  string signature_format = 2;
}
```

### A.3. names.proto

```proto
syntax = "proto3";

package margit.v1;

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// NameClaim is the object at names/<org>/<repo>, created once and never
// deleted. See docs/adr/0013-orgs-and-repositories.md.
message NameClaim {
  // 1 in this release. A reader refuses versions it doesn't know.
  uint32 schema_version = 1;
  // 16 random bytes, new on every write, so versions never repeat.
  bytes writer_token = 2;
  // The repository's ULID, set at create and never changed.
  string repo_id = 3;
}
```

### A.4. org.proto

```proto
syntax = "proto3";

package margit.v1;

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// Organization is the object at orgs/<org>/org, created once and never
// deleted. See docs/adr/0013-orgs-and-repositories.md.
message Organization {
  // 1 in this release. A reader refuses versions it doesn't know.
  uint32 schema_version = 1;
  // 16 random bytes, new on every write, so versions never repeat.
  bytes writer_token = 2;
  // ULID set at create and never changed. A create finds its own write by it.
  string id = 3;
}
```

### A.5. keyset.proto

```proto
syntax = "proto3";

package margit.v1;

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// KeySet holds the public signing keys at auth/signing-keys, rewritten by CAS.
// See docs/adr/0012-signing.md.
message KeySet {
  // 1 in this release. A reader refuses versions it doesn't know.
  uint32 schema_version = 1;
  // 16 random bytes, new on every write, so key set versions never repeat.
  bytes writer_token = 2;
  // DER SubjectPublicKeyInfo (PKIX). Keys are never removed, and a reader keeps
  // keys of algorithms it doesn't know.
  repeated bytes keys = 3;
}
```

### A.6. lease.proto

```proto
syntax = "proto3";

package margit.v1;

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// Lease is a lease object, such as events/lease. It is rewritten only by
// conditional writes and never deleted. See docs/adr/0024-webhooks.md.
message Lease {
  // 1 in this release. A reader refuses versions it doesn't know.
  uint32 schema_version = 1;
  // 16 random bytes, new on every write, so versions never repeat.
  bytes writer_token = 2;
  // 16 random bytes that name the holding process, empty when the lease is
  // free.
  bytes holder = 3;
}
```

### A.7. cursor.proto

```proto
syntax = "proto3";

package margit.v1;

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// Cursor records which events of one repository each webhook has received, at
// events/cursors/<repo-id>. It is rewritten only by conditional writes that
// raise values, and never deleted. See docs/adr/0024-webhooks.md.
message Cursor {
  // 1 in this release. A reader refuses versions it doesn't know.
  uint32 schema_version = 1;
  // 16 random bytes, new on every write, so versions never repeat.
  bytes writer_token = 2;
  // Webhook name to the highest WAL sequence number delivered to it, or to its
  // start value before its first delivery.
  map<string, uint64> delivered = 3;
}
```

### A.8. audit.proto

```proto
syntax = "proto3";

package margit.v1;

import "google/protobuf/timestamp.proto";
import "margit/v1/accounts.proto";
import "margit/v1/wal.proto";

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// SignedAuditEvent is the content of one audit/<ulid> object.
message SignedAuditEvent {
  // An encoded AuditEvent. Signatures cover these exact bytes.
  bytes event = 1;
  repeated Signature signatures = 2;
}

// AuditEvent records one host-level action. A reader that doesn't know the
// body type skips it.
message AuditEvent {
  // The ULID in the object key.
  string id = 1;
  // Pod clock.
  google.protobuf.Timestamp time = 2;
  // The subject of the principal that acted, "operator" for a margit-store
  // command, or "pod:<hostname>" for an action a pod takes on its own.
  string actor = 3;
  // The ID of the token the actor authenticated with, or empty.
  string actor_token_id = 4;
  // The ULID of the HTTP request, or empty.
  string request_id = 5;
  oneof body {
    TokenIssued token_issued = 16;
    TokenRevoked token_revoked = 17;
    SigningKeyAdded signing_key_added = 18;
    OrganizationCreated organization_created = 19;
    SigningKeyRevoked signing_key_revoked = 20;
    SessionGrant session_grant = 21;
    SessionEndRequested session_end_requested = 22;
    AccountDirectoryIntent account_directory_intent = 23;
    SignerKeyAdded signer_key_added = 24;
    SignerKeyRemoved signer_key_removed = 25;
    SignerKeysInitialized signer_keys_initialized = 26;
    SignerKeysSigned signer_keys_signed = 27;
    SignerKeysRestored signer_keys_restored = 28;
    ReviewGrant review_grant = 29;
    SSHLoginKeysChanged ssh_login_keys_changed = 30;
    SSHLoginIssued ssh_login_issued = 31;
    RefPolicyGrant ref_policy_grant = 32;
    RelationshipChangeAttempted relationship_change_attempted = 33;
  }
}

// AccountDirectoryIntent records a proposed write of the account directory,
// before the write. It never proves that the write succeeded. See
// docs/adr/0079-storage-account-directory.md.
message AccountDirectoryIntent {
  string directory_id = 1;
  string epoch = 2;
  // The proposed generation.
  uint64 generation = 3;
  // The writer token of the proposed directory.
  bytes writer_token = 4;
  AccountMutation mutation = 5;
  // The proposed binding. Set only for ACCOUNT_MUTATION_BIND.
  string issuer = 6;
  string subject = 7;
  // The account to bind, suspend or reactivate. Empty for other mutations.
  string account_id = 8;
}

// SessionGrant records the grant of a browser session, before the session is
// created. The access tokens of a session carry its ID and get no TokenIssued.
message SessionGrant {
  string session_id = 1;
  string subject = 2;
  repeated string scopes = 3;
  // When the session expires.
  google.protobuf.Timestamp expires = 4;
  // As in BrowserSession.
  repeated uint32 writable = 5;
}

// SessionEndRequested records a verified request to end a browser session,
// before the session is marked ended. Concurrent requests can repeat it.
message SessionEndRequested {
  string session_id = 1;
  string subject = 2;
}

// ReviewGrant records that storage authorized a sign-in to confirm one approval
// or merge, before it sets the confirmation cookie. It never proves that the
// person confirmed anything. See docs/adr/0109-review-grant-event.md.
message ReviewGrant {
  // The token ID in the cookie, which is the ID to revoke.
  string token_id = 1;
  string subject = 2;
  // Exactly one scope, <org>/<repo>:write.
  repeated string scopes = 3;
  // The time from which storage refuses the cookie.
  google.protobuf.Timestamp expires = 4;
  ReviewGrantPurpose purpose = 5;
}

// ReviewGrantPurpose is what the cookie of a ReviewGrant can confirm.
enum ReviewGrantPurpose {
  // Never written.
  REVIEW_GRANT_PURPOSE_UNSPECIFIED = 0;
  REVIEW_GRANT_PURPOSE_APPROVAL = 1;
  REVIEW_GRANT_PURPOSE_MERGE = 2;
}

// TokenIssued records a new access token. It never holds the token itself.
message TokenIssued {
  string token_id = 1;
  string subject = 2;
  repeated string scopes = 3;
  google.protobuf.Timestamp expires = 4;
}

// TokenRevoked records a revocation of one token, or of every token of a
// subject issued before a time.
message TokenRevoked {
  // Set for a single token.
  string token_id = 1;
  // Set, with before, for a subject.
  string subject = 2;
  google.protobuf.Timestamp before = 3;
}

// SigningKeyAdded records a public key added to auth/signing-keys.
message SigningKeyAdded {
  string key_id = 1;
  string algorithm = 2;
}

message OrganizationCreated {
  string org_id = 1;
  string name = 2;
}

// SigningKeyRevoked records that an operator endorsed the messages a revoked
// key pair signed before a cut-off. See docs/adr/0031-signing-key-revocation.md.
message SigningKeyRevoked {
  repeated string key_ids = 1;
  google.protobuf.Timestamp before = 2;
}

// SignerKeyAdded records a proposed write that adds a person's SSH signer key,
// before the write. It never proves that the write succeeded. See
// docs/adr/0104-ssh-commit-signatures.md.
message SignerKeyAdded {
  // As in SignerKey.
  bytes fingerprint = 1;
  string algorithm = 2;
  // The owner of the key.
  string account_id = 3;
  string directory_id = 4;
  // The proposed generation.
  uint64 generation = 5;
}

// SignerKeyRemoved is SignerKeyAdded for a write that removes a key.
message SignerKeyRemoved {
  bytes fingerprint = 1;
  string algorithm = 2;
  string account_id = 3;
  string directory_id = 4;
  uint64 generation = 5;
}

// SignerKeysInitialized records the proposed first write of auth/signer-keys.
message SignerKeysInitialized {
  string directory_id = 1;
}

// SignerKeysSigned records a proposed write that signs auth/signer-keys again
// with the current signing keys and changes no signer key.
message SignerKeysSigned {
  string directory_id = 1;
  uint64 generation = 2;
}

// SignerKeysRestored records a proposed write that replaces auth/signer-keys by
// a copy.
message SignerKeysRestored {
  string directory_id = 1;
  uint64 generation = 2;
  // The SHA-256 digest of the copy.
  bytes copy_sha256 = 3;
  // The keys that the operator marked as removed since the copy.
  repeated bytes removed_fingerprints = 4;
}

// SSHLoginKeysChanged records a proposed write of auth/ssh-login-keys.
// It does not prove that the write succeeded. See docs/adr/0135-ssh-login-grants.md.
message SSHLoginKeysChanged {
  SSHLoginOperation operation = 1;
  string directory_id = 2;
  string epoch = 3;
  // The proposed generation.
  uint64 generation = 4;
  // Only for a change to one key. The account owns the key.
  bytes fingerprint = 5;
  string algorithm = 6;
  string account_id = 7;
  // The proposed grant on add or renewal, or the grant being revoked, if any.
  string grant_token_id = 8;
  google.protobuf.Timestamp grant_expires = 9;
  // Exact reduced Git scopes on add or renewal.
  repeated string scopes = 10;
}

enum SSHLoginOperation {
  SSH_LOGIN_OPERATION_UNSPECIFIED = 0;
  SSH_LOGIN_OPERATION_INIT = 1;
  SSH_LOGIN_OPERATION_SIGN = 2;
  SSH_LOGIN_OPERATION_ADD = 3;
  SSH_LOGIN_OPERATION_RENEW = 4;
  SSH_LOGIN_OPERATION_REVOKE = 5;
  SSH_LOGIN_OPERATION_EXEMPT = 6;
  SSH_LOGIN_OPERATION_RESTORE = 7;
}

// SSHLoginIssued records a sign-in to manage SSH login keys, before setting
// the confirmation cookie. See docs/adr/0135-ssh-login-grants.md.
message SSHLoginIssued {
  // The token ID in the cookie, which is the ID to revoke.
  string token_id = 1;
  string subject = 2;
  // Exact reduced Git scopes in the cookie. May be empty.
  repeated string scopes = 3;
  // When the cookie expires, even if it never results in a grant.
  google.protobuf.Timestamp expires = 4;
}

// RefPolicyGrant records that storage authorized a sign-in to edit the ref
// policy of one repository, before the account confirmation and the cookie. It
// never proves that the policy changed. No release writes it yet. See
// docs/adr/0143-browser-ref-policy.md.
message RefPolicyGrant {
  string subject = 1;
  string account_id = 2;
  // The token ID in the cookie, which is the ID to revoke.
  string token_id = 3;
  // The repository's path at sign-in.
  string org = 4;
  string repo = 5;
  string repo_id = 6;
  google.protobuf.Timestamp issued_at = 7;
  // The time from which storage refuses the cookie.
  google.protobuf.Timestamp expires = 8;
}

// RelationshipChangeAttempted records one proposed OpenFGA transaction on the
// relationships of an organization, before the write. It never proves that the
// write succeeded. The ID of the event is the proposed revision. See
// docs/adr/0146-openfga-relationship-writes.md.
message RelationshipChangeAttempted {
  // The account of the actor, or empty if it has none.
  string acting_account_id = 1;
  string store_id = 2;
  string model_id = 3;
  string org_id = 4;
  // The revision that the transaction replaces. Empty only for the
  // initialization of an organization.
  string prior_revision = 5;
  // Every change in the transaction apart from the revision, including
  // those that follow from the requested one.
  repeated RelationshipChange changes = 6;
}

// RelationshipChange adds or removes one relationship. A new role for the same
// account is a removal and an addition. A change without a relationship is of a
// kind that the reader doesn't know.
message RelationshipChange {
  RelationshipOperation operation = 1;
  oneof relationship {
    OrganizationInitialization organization_initialization = 2;
    OrganizationMember organization_member = 3;
    Team team = 4;
    TeamMember team_member = 5;
    RepositoryGrant repository_grant = 6;
  }
}

enum RelationshipOperation {
  // Never written.
  RELATIONSHIP_OPERATION_UNSPECIFIED = 0;
  RELATIONSHIP_OPERATION_ADD = 1;
  RELATIONSHIP_OPERATION_REMOVE = 2;
}

// OrganizationInitialization is the permanent marker of an initialized
// organization. It is only added.
message OrganizationInitialization {}

// OrganizationMember is the explicit role of an account in the organization.
message OrganizationMember {
  string account_id = 1;
  OrganizationRole role = 2;
}

enum OrganizationRole {
  // Never written.
  ORGANIZATION_ROLE_UNSPECIFIED = 0;
  ORGANIZATION_ROLE_MEMBER = 1;
  ORGANIZATION_ROLE_OWNER = 2;
}

// Team is a team of the organization. Adding it reserves the name, binds the
// team to the organization and marks it active. Removing it removes only the
// active marker.
message Team {
  string team_id = 1;
  string name = 2;
}

// TeamMember is the membership of an account in a team.
message TeamMember {
  string team_id = 1;
  string account_id = 2;
}

// RepositoryGrant is one role on a repository of the organization.
message RepositoryGrant {
  string repo_id = 1;
  oneof grantee {
    string account_id = 2;
    string team_id = 3;
  }
  RepositoryRole role = 4;
}

enum RepositoryRole {
  // Never written.
  REPOSITORY_ROLE_UNSPECIFIED = 0;
  REPOSITORY_ROLE_READER = 1;
  REPOSITORY_ROLE_WRITER = 2;
  REPOSITORY_ROLE_ADMIN = 3;
}
```

### A.9. checkpoint.proto

```proto
syntax = "proto3";

package margit.v1;

import "margit/v1/manifest.proto";

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// Checkpoint is the immutable object at repos/<id>/checkpoints/<ulid>, written
// by compaction. Walking previous from the manifest reaches every committed
// WAL entry. See docs/adr/0029-compaction-and-gc.md.
message Checkpoint {
  // 1 in this release. A reader refuses versions it doesn't know.
  uint32 schema_version = 1;
  // The repository's ULID. A reader refuses a checkpoint of another repository.
  string repo_id = 2;
  // WAL entries this compaction folded out of the manifest, oldest first.
  repeated ObjectRef entries = 3;
  // Packs this compaction took out of the live set. GC counts their age from
  // this checkpoint.
  repeated Pack replaced = 4;
  // The previous checkpoint, unset for the first.
  ObjectRef previous = 5;
}
```

### A.10. endorsement.proto

```proto
syntax = "proto3";

package margit.v1;

import "margit/v1/wal.proto";

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// SignedEndorsement is the content of one auth/endorsements/<key-id>/<scope>
// object, written once. See docs/adr/0031-signing-key-revocation.md.
message SignedEndorsement {
  // An encoded Endorsement. Signatures cover these exact bytes.
  bytes endorsement = 1;
  repeated Signature signatures = 2;
}

// Endorsement lists the messages a revoked key signed that still count.
message Endorsement {
  // 1 in this release. A reader refuses versions it doesn't know.
  uint32 schema_version = 1;
  // The revoked key.
  string key_id = 2;
  // A repository ID, "audit" or "endorsements".
  string scope = 3;
  // SHA-384 of each endorsed signed message, domain prefix included, sorted.
  repeated bytes digests = 4;
}
```

### A.11. session.proto

```proto
syntax = "proto3";

package margit.v1;

import "google/protobuf/timestamp.proto";

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// BrowserSession is a web UI session. The object at sessions/<id>/record holds
// it in a SignedToken, is written once and never changes. See
// docs/adr/0075-browser-sessions.md.
message BrowserSession {
  // 1 in this release. A reader refuses versions it doesn't know.
  uint32 schema_version = 1;
  // The ULID in the object key. Its time is the issue time.
  string id = 2;
  // SHA-256 of the session secret, which only the browser holds.
  bytes digest = 3;
  string subject = 4;
  // Read scopes on repositories only.
  repeated string scopes = 5;
  // The issue time plus 8 hours.
  google.protobuf.Timestamp expires_at = 6;
  // Ascending zero-based positions in scopes whose exact target had write or
  // admin at sign-in. Empty unless the session was created with write. The
  // session's access tokens never carry it. See
  // docs/adr/0090-browser-review-actions.md.
  repeated uint32 writable = 7;
}
```

### A.12. accounts.proto

```proto
syntax = "proto3";

package margit.v1;

import "google/protobuf/timestamp.proto";
import "margit/v1/wal.proto";

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// SignedAccountDirectory is the object at auth/accounts, rewritten by CAS and
// never deleted. See docs/adr/0079-storage-account-directory.md.
message SignedAccountDirectory {
  // An encoded AccountDirectory. Signatures cover these exact bytes.
  bytes directory = 1;
  // One ML-DSA-87 signature, then one ECDSA-P384-SHA384 signature.
  repeated Signature signatures = 2;
}

// AccountDirectory binds external subjects to storage accounts. Its encoding
// is canonical, and a reader refuses unknown fields.
message AccountDirectory {
  // New directories and serving pods use version 2. Version 1 has no states.
  // A reader refuses versions it doesn't know.
  uint32 schema_version = 1;
  // 16 random bytes, new on every write, so versions never repeat.
  bytes writer_token = 2;
  // ULID set at initialization and never changed.
  string directory_id = 3;
  // ULID of the archive epoch. Initialization and each recovery start one.
  string epoch = 4;
  // 1 at initialization, and one higher on every write.
  uint64 generation = 5;
  // The audit intent of the initialization.
  string init_event_id = 6;
  // The audit intent of the write that produced this generation.
  string event_id = 7;
  // The exact configured issuer.
  string issuer = 8;
  AccountClients clients = 9;
  // What the write that produced this generation did.
  AccountMutation mutation = 10;
  // SHA-384 of the whole previous SignedAccountDirectory object. Empty in the
  // first generation of an epoch.
  bytes previous_sha384 = 11;
  // Set only in a generation that a recovery wrote.
  AccountEpochParent parent = 12;
  // Sorted by subject bytes, no duplicates.
  repeated AccountBinding bindings = 13;
  // Sorted by account_id, at most one per account. Version 1 doesn't have this
  // field, so a reader refuses a version 1 directory that sets it.
  repeated AccountState states = 14;
}

enum AccountMutation {
  ACCOUNT_MUTATION_UNSPECIFIED = 0;
  ACCOUNT_MUTATION_INITIALIZE = 1;
  // Adds the one binding whose event_id is the directory's.
  ACCOUNT_MUTATION_BIND = 2;
  ACCOUNT_MUTATION_SET_CLIENTS = 3;
  ACCOUNT_MUTATION_RESIGN = 4;
  // Starts a new epoch from the last proven generation of the parent epoch.
  ACCOUNT_MUTATION_RECOVER = 5;
  // Suspends the one account whose state has the directory's event_id. Version 1
  // has neither this mutation nor the next.
  ACCOUNT_MUTATION_SUSPEND = 6;
  // Reactivates the one account whose state has the directory's event_id.
  ACCOUNT_MUTATION_REACTIVATE = 7;
}

// AccountClients is the complete set of OIDC clients that an operator
// confirmed to share one subject namespace.
message AccountClients {
  string browser = 1;
  string cli = 2;
  // Empty when browser sessions are off.
  string forge = 3;
}

// AccountEpochParent is the last proven generation of the epoch a recovery
// continued from.
message AccountEpochParent {
  string epoch = 1;
  uint64 generation = 2;
  // SHA-384 of the whole SignedAccountDirectory object of that generation.
  bytes sha384 = 3;
}

// AccountBinding binds one subject of the directory's issuer to one account.
message AccountBinding {
  // The verified sub claim, verbatim.
  string subject = 1;
  // ULID, never changed or reused.
  string account_id = 2;
  // The audit intent of the write that added the binding.
  string event_id = 3;
}

// AccountState is the suspension state of one account. An account without one
// is active. No version 1 directory holds it. See
// docs/adr/0083-account-suspension.md.
message AccountState {
  // The account_id of a binding.
  string account_id = 1;
  bool suspended = 2;
  // Credentials issued before this time stay refused after a reactivation.
  // Whole seconds from 1 to 2^35-1, which keeps the encoded size bounded. Unset
  // until the first reactivation, and never moved back.
  google.protobuf.Timestamp not_before = 3;
  // The audit intent of the write that last changed this record.
  string event_id = 4;
}
```

### A.13. account_archive.proto

```proto
syntax = "proto3";

package margit.v1;

import "margit/v1/accounts.proto";
import "margit/v1/wal.proto";

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// AccountArchiveRecord is the recovery copy of one committed generation of the
// account directory, written once. Its encoding is canonical at every level,
// and a reader refuses unknown fields. Exactly one of snapshot and delta is
// set. See docs/adr/0079-storage-account-directory.md.
message AccountArchiveRecord {
  // The schema version of the directory in this record. Every record of
  // an epoch has the same one. A reader refuses versions it doesn't know.
  uint32 schema_version = 1;
  // The exact SignedAccountDirectory object. Set for an initialization or a
  // recovery, which start an epoch.
  bytes snapshot = 2;
  // An encoded AccountArchiveDelta. Set for every other mutation.
  bytes delta = 3;
  // An encoded SignedAuditEvent, the intent of the write that produced this
  // generation. It holds the exact signed event bytes.
  bytes intent = 4;
}

// AccountArchiveDelta rebuilds a SignedAccountDirectory object from the one of
// the previous generation.
message AccountArchiveDelta {
  // Every field of the directory except bindings and states, which are empty
  // here. previous_sha384 is the digest of the previous object.
  AccountDirectory header = 1;
  // The binding this generation added. Set only for ACCOUNT_MUTATION_BIND.
  AccountBinding inserted = 2;
  // The signatures of the rebuilt object, in its order.
  repeated Signature signatures = 3;
  // SHA-384 of the whole rebuilt SignedAccountDirectory object.
  bytes sha384 = 4;
  // The state record this generation added or replaced. Set only for
  // ACCOUNT_MUTATION_SUSPEND and ACCOUNT_MUTATION_REACTIVATE. Version 1 doesn't
  // have this field, so a reader refuses a version 1 record that sets it.
  AccountState changed = 5;
}
```

### A.14. review.proto

```proto
syntax = "proto3";

package margit.v1;

import "google/protobuf/timestamp.proto";
import "margit/v1/manifest.proto";

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// ReviewNode is one node of a repository's review index, at most 16 KiB
// encoded. Nodes are written once and never change. Readers refuse unknown
// fields anywhere in a node. See docs/adr/0089-review-index.md.
message ReviewNode {
  // 1 in this release. Readers refuse versions they don't know. It and level
  // are uint64 because decoders truncate a larger varint to fit a uint32.
  uint64 schema_version = 1;
  // The repository's ID, a ULID.
  string repo_id = 2;
  // Distance from the leaves, 0 for a leaf and at most 8.
  uint64 level = 3;
  // Sorted by key, no duplicates. Only in a leaf.
  repeated ReviewRecord records = 4;
  // Sorted by first key, no duplicates. Only in a branch, and at least 30
  // unless it is the root.
  repeated ReviewChild children = 5;
}

// ReviewRecord is one record of the review index, at most 4 KiB encoded.
message ReviewRecord {
  // The first byte is the kind of record.
  bytes key = 1;
  // The WAL sequence that the kind of record defines. Unset for a pull
  // request, which has none.
  uint64 seq = 2;
  // The encoded message for the kind of record, such as a ReviewVersion for a
  // version. Empty for an introducer and a ref, which have only a sequence.
  bytes value = 3;
}

// ReviewPullRequest is the value of a pull request record. Readers refuse
// unknown fields. See docs/adr/0087-review-storage.md.
message ReviewPullRequest {
  // The human account that registered the pull request, a ULID.
  string opener_account_id = 1;
  // The subject that account acted as.
  string opener_subject = 2;
  // Full names of two different branches. Git allows names that aren't UTF-8.
  bytes source_ref = 3;
  bytes target_ref = 4;
  // The version registered with the pull request, a ULID.
  string first_version_id = 5;
}

// ReviewVersion is the value of a version record. Readers refuse unknown
// fields. See docs/adr/0087-review-storage.md.
message ReviewVersion {
  // The human account that registered the version, a ULID.
  string author_account_id = 1;
  // The subject that account acted as.
  string author_subject = 2;
  // Hex commit IDs of both branch tips and their merge base.
  string source_oid = 3;
  string target_oid = 4;
  string merge_base = 5;
}

// ReviewApproval is the value of an approval record, whose key names the
// reviewer's account. Readers refuse unknown fields. See
// docs/adr/0087-review-storage.md.
message ReviewApproval {
  // The subject that the reviewer acted as.
  string reviewer_subject = 1;
  // The ID of the credential that authenticated the approval, a ULID.
  string token_id = 2;
  // When that credential was issued, equal to the time in token_id. A later
  // suspension compares it with AccountState.not_before.
  google.protobuf.Timestamp credential_issued_at = 3;
}

// ReviewWithdrawal is the value of a withdrawal record, whose key names the
// reviewer whose approval was withdrawn. Readers refuse unknown fields. See
// docs/adr/0087-review-storage.md.
message ReviewWithdrawal {
  // The human account that withdrew it, the reviewer or an admin, a ULID.
  string withdrawer_account_id = 1;
  // The subject that account acted as.
  string withdrawer_subject = 2;
}

// MergeBinding says which merge a forge client asked for, at most 3,584 bytes
// encoded. Every field is required, and readers refuse unknown fields. See
// docs/adr/0087-review-storage.md and docs/adr/0089-review-index.md.
message MergeBinding {
  // Made by the forge before it sends the merge, a ULID.
  string operation_id = 1;
  // Digest of the merge request, 48 bytes.
  bytes request_digest = 2;
  // The marker in Manifest.review, initial-<ulid>.
  string marker = 3;
  // 1 to 64 bytes of a-z, 0-9 and -.
  string forge_client_id = 4;
  // ULIDs.
  string repo_id = 5;
  string pull_request_id = 6;
  string version_id = 7;
  // Full names of two different branches. Git allows names that aren't UTF-8.
  bytes source_ref = 8;
  bytes target_ref = 9;
  // Hex commit IDs of the tips that the merge expects and their merge base.
  string source_oid = 10;
  string target_oid = 11;
  string merge_base = 12;
  // The human account that merges, a ULID.
  string actor_account_id = 13;
  // The subject that account acts as.
  string actor_subject = 14;
}

// ReviewOperation is the value of an operation record, the receipt that a retry
// of the operation gets back. Exactly one of merge, approve and withdraw is set
// and says the kind of operation. They aren't a oneof, because a decoder would
// then drop all but the last one unnoticed. Readers refuse unknown fields. See
// docs/adr/0087-review-storage.md and docs/adr/0089-review-index.md.
message ReviewOperation {
  // A merge or its cancellation, whose key names the forge client.
  MergeBinding merge = 1;
  // The key of the other two names the account of the caller.
  ApproveOperation approve = 2;
  WithdrawOperation withdraw = 3;
  ReviewOutcome outcome = 4;
  // Key of the WAL entry that committed the outcome. Its sequence is the one of
  // the record.
  string entry_key = 5;
}

// ReviewOutcome says what a recorded operation did. A refused operation leaves
// no record.
enum ReviewOutcome {
  REVIEW_OUTCOME_UNSPECIFIED = 0;
  // The merge, approval or withdrawal took effect.
  REVIEW_OUTCOME_COMMITTED = 1;
  // The merge was cancelled and can't commit any more. Only for a merge.
  REVIEW_OUTCOME_CANCELLED = 2;
}

// ApproveOperation holds the values of an approval in a ReviewOperation. Every
// field is required.
message ApproveOperation {
  // Digest of the approval request, 48 bytes.
  bytes request_digest = 1;
  // ULIDs.
  string pull_request_id = 2;
  string version_id = 3;
  // As in the approval record.
  ReviewApproval approval = 4;
}

// WithdrawOperation holds the values of a withdrawal in a ReviewOperation.
// Every field is required.
message WithdrawOperation {
  // Digest of the withdrawal request, 48 bytes.
  bytes request_digest = 1;
  // ULIDs.
  string pull_request_id = 2;
  string version_id = 3;
  // The account whose approval was withdrawn, a ULID.
  string reviewer_account_id = 4;
  // As in the withdrawal record. Its account is the one in the key.
  ReviewWithdrawal withdrawal = 5;
}

// ReviewCheckResult is the value of a check result record, whose key names the
// commit and holds a digest of the context and the reporter. Readers refuse
// unknown fields. See docs/adr/0098-required-status-checks.md.
message ReviewCheckResult {
  // The name of the check, 1 to 255 bytes without control characters.
  string context = 1;
  CheckState state = 2;
  // Made by the client for this report, a ULID.
  string id = 3;
  // The sequence of the result that this one replaced, or 0 for none.
  uint64 after = 4;
  // Optional, at most 255 bytes.
  string description = 5;
  // Optional, an http or https URL of at most 1,024 bytes without userinfo.
  string target_url = 6;
  // The service account that reported it, serviceaccount:<name>.
  string reporter_subject = 7;
  // The ID of the token that authenticated the report, a ULID.
  string token_id = 8;
}

// CheckState is what a reporter said about a check. Only success passes a
// required check.
enum CheckState {
  CHECK_STATE_UNSPECIFIED = 0;
  CHECK_STATE_PENDING = 1;
  CHECK_STATE_SUCCESS = 2;
  CHECK_STATE_FAILURE = 3;
  CHECK_STATE_ERROR = 4;
  CHECK_STATE_SKIPPED = 5;
}

// ReviewAutomaticVersion is the value of an automatic version record, a version
// that a forge client registered without a person after the source branch moved.
// Every field is required, and readers refuse unknown
// fields. See docs/adr/0112-automatic-pull-request-versions.md.
message ReviewAutomaticVersion {
  // 1 to 64 bytes of a-z, 0-9 and -.
  string forge_client_id = 1;
  // The version that the forge asked to follow, a ULID.
  string previous_version_id = 2;
  // The sequence of the source branch's last move that the forge observed.
  uint64 source_seq = 3;
  // Hex commit IDs of both branch tips and their merge base.
  string source_oid = 4;
  string target_oid = 5;
  string merge_base = 6;
}

// ReviewSourceMove is the value of a source move record, which holds the last
// move of a pull request's source branch that has an automatic version.
// Readers refuse unknown fields. See
// docs/adr/0112-automatic-pull-request-versions.md.
message ReviewSourceMove {
  // The sequence of the move.
  uint64 source_seq = 1;
}

// ReviewChild names a node one level below the branch that holds it.
message ReviewChild {
  // The first key in the child.
  bytes first_key = 1;
  ObjectRef node = 2;
}

// ReviewObservation records the review state that GC read from a manifest. The
// object at repos/<id>/review-observations/<ulid> holds it in a SignedToken, is
// written once and never changes. Readers refuse unknown fields anywhere in it.
// See docs/adr/0094-review-node-retention.md.
message ReviewObservation {
  // 1 in this release. Readers refuse versions they don't know. It is uint64
  // for the reason ReviewNode gives.
  uint64 schema_version = 1;
  // The repository ID in the object key.
  string repo_id = 2;
  // The ULID in the object key. Its time is from just before GC read the
  // manifest.
  string id = 3;
  // A copy of Manifest.review.
  ReviewState review = 4;
}
```

### A.15. signerkeys.proto

```proto
syntax = "proto3";

package margit.v1;

import "google/protobuf/timestamp.proto";
import "margit/v1/wal.proto";

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// SignedSignerKeys is the object at auth/signer-keys, rewritten by CAS and
// never deleted. See docs/adr/0104-ssh-commit-signatures.md.
message SignedSignerKeys {
  // An encoded SignerKeys. Signatures cover these exact bytes.
  bytes signer_keys = 1;
  // One ML-DSA-87 signature and one ECDSA-P384-SHA384 signature.
  repeated Signature signatures = 2;
}

// SignerKeys holds the SSH keys that people sign commits and tags with. They
// never give access.
message SignerKeys {
  // 1 in this release. A reader refuses versions it doesn't know.
  uint32 schema_version = 1;
  // 16 random bytes, new on every write, so versions never repeat.
  bytes writer_token = 2;
  // The directory_id of the account directory that the account IDs are from.
  string directory_id = 3;
  // 1 at initialization, and one higher on every write.
  uint64 generation = 4;
  // At most one per fingerprint. A removed key stays, so that nobody else can
  // register it.
  repeated SignerKey keys = 5;
}

// SignerKey is the public SSH key of one account.
message SignerKey {
  // The 32 bytes of the SHA-256 digest of the public key in the SSH wire
  // format.
  bytes fingerprint = 1;
  // The type of the key, such as ssh-ed25519.
  string algorithm = 2;
  string account_id = 3;
  // What the owner calls the key.
  string title = 4;
  // When the key was added, or added again.
  google.protobuf.Timestamp added_at = 5;
  // Set while the key is removed.
  google.protobuf.Timestamp removed_at = 6;
  // The audit event of the last change.
  string event_id = 7;
  // Set while the key is removed and somebody other than its owner removed it.
  // It then doesn't count toward the owner's limit.
  bool removed_by_admin = 8;
}
```

### A.16. status.proto

```proto
syntax = "proto3";

package margit.v1;

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// CommitStatuses holds reports for display at compat/statuses/<repo-id>/<commit>.
// These reports never count towards a required check. See docs/adr/0131-gitea-commit-statuses.md.
message CommitStatuses {
  // 1 in this release. A uint64 keeps an oversized version from reading as 1.
  uint64 schema_version = 1;
  // 16 random bytes, new on each write.
  bytes writer_token = 2;
  string repo_id = 3;
  string commit = 4;
  // One to 30 rows, newest write first across all reporters and contexts.
  repeated CommitStatus rows = 5;
}

// CommitStatus identifies one request, including its retries by storage.
message CommitStatus {
  string request_id = 1;
  string reporter_subject = 2;
  string token_id = 3;
  string context = 4;
  // pending, success, error, failure or warning.
  string state = 5;
  string description = 6;
  string target_url = 7;
}
```

### A.17. sshlogin.proto

```proto
syntax = "proto3";

package margit.v1;

import "google/protobuf/timestamp.proto";
import "margit/v1/wal.proto";

option go_package = "github.com/KimNorgaard/margit/pkg/api/margit/v1;margitv1";

// SignedSSHLoginKeys holds the login registry, separate from commit signer
// keys. See docs/adr/0135-ssh-login-grants.md.
message SignedSSHLoginKeys {
  // An encoded SSHLoginKeys. Signatures cover these exact bytes.
  bytes ssh_login_keys = 1;
  repeated Signature signatures = 2;
}

message SSHLoginKeys {
  // 1 in this release.
  uint64 schema_version = 1;
  // 16 random bytes, new on every write.
  bytes writer_token = 2;
  // The account directory's ULID.
  string directory_id = 3;
  // A fresh ULID on initialization and restore.
  string epoch = 4;
  uint64 generation = 5;
  repeated SSHLoginKey keys = 6;
}

message SSHLoginKey {
  // SHA-256 of the public key in SSH wire format.
  bytes fingerprint = 1;
  string algorithm = 2;
  // The permanent owner.
  string account_id = 3;
  // The audit event of the last change.
  string event_id = 4;
  bool revoked = 5;
  // Exclude this tombstone from its owner's total.
  bool exempt = 6;
  // Absent after revocation or restore.
  SSHGrant grant = 7;
}

message SSHGrant {
  string subject = 1;
  string token_id = 2;
  // The earlier of auth_time and the callback.
  google.protobuf.Timestamp signed_in_at = 3;
  google.protobuf.Timestamp expires_at = 4;
  repeated string scopes = 5;
}
```
