# Bucket objects

The bucket holds every durable byte margit writes.
This page shows the objects the current code writes, the protobuf message each one holds, and how they reference each other.
The messages are defined in `pkg/api/margit/v1/*.proto`.

## References

A name claim leads to a repository ID, the ID leads to the manifest, and the manifest names the WAL entries and packs by key.

```mermaid
flowchart LR
  org["orgs/#lt;org#gt;/org<br/>Organization"]
  claim["names/#lt;org#gt;/#lt;repo#gt;<br/>NameClaim"]
  manifest["repos/#lt;id#gt;/manifest<br/>Manifest"]
  entry["repos/#lt;id#gt;/wal/#lt;seq#gt;-#lt;ulid#gt;<br/>SignedEntry"]
  pack["repos/#lt;id#gt;/packs/#lt;ulid#gt;.pack"]
  idx["repos/#lt;id#gt;/packs/#lt;ulid#gt;.idx"]
  keyset["auth/signing-keys<br/>KeySet"]
  probe["probe/#lt;hex#gt;"]
  org -.->|"org name in key"| claim
  claim -->|repo_id| manifest
  manifest -->|"entries[]"| entry
  manifest -->|"packs[].data"| pack
  manifest -->|"packs[].index"| idx
  entry -->|"Push.pack.data"| pack
  entry -->|"Push.pack.index"| idx
  entry -->|"Signature.key_id"| keyset
```

- `<id>` is the repository's ULID, set once in `NameClaim.repo_id`.
  `names.Decode` and `cache` refuse an ID that isn't a ULID, because it becomes part of keys and paths.
- `<seq>` is zero-padded to 20 digits, so the lexical order of WAL keys is the numeric order.
- A pack's data and index share one ULID.
  `cache` refuses a manifest whose pack keys aren't `repos/<id>/packs/<ulid>.pack` and the same key with `.idx`.
- `Signature.key_id` is the hex SHA-384 of a PKIX DER key in `KeySet.keys`.
  `KeySet` stores only the DER bytes, so the arrow is a lookup by hash.
- The organization and the claim share the organization name in their keys and nothing else.
  `createrepo` reads `orgs/<org>/org` before it claims a name.
- `probe/<hex>` holds plain text from `objectstore.Probe`, one object per server start.
  Nothing references it and nothing deletes it.

## Messages

```mermaid
classDiagram
  class Manifest {
    uint32 schema_version
    bytes writer_token
    uint64 seq
    bytes default_branch
  }
  class Ref {
    bytes name
    string oid
  }
  class Pack
  class ObjectRef {
    string key
    uint64 size
    bytes sha384
  }
  class SignedEntry {
    bytes entry
  }
  class Signature {
    string algorithm
    string key_id
    bytes value
  }
  class Entry {
    uint64 seq
    Timestamp time
    string repo_id
  }
  class Push
  class RefUpdate {
    bytes ref
    string old_oid
    string new_oid
  }
  Manifest --> Ref : refs
  Manifest --> Pack : packs
  Manifest --> ObjectRef : entries
  Pack --> ObjectRef : data, index
  SignedEntry --> Signature : signatures
  SignedEntry ..> Entry : entry bytes
  Entry --> Push : body
  Push --> RefUpdate : updates
  Push --> Pack : pack
```

- `Entry.body` is a oneof of `Push`, `CreateRepository` and `SetDefaultBranch`.
  The diagram shows only `Push`.
  A reader that doesn't know the body type gets no body and skips the entry.
- `SignedEntry.entry` holds the encoded `Entry`, and the signatures cover those exact bytes.
- `ObjectRef` carries the size and SHA-384 of the object it names.
  `wal.Read` and `cache` check both before they use the bytes.
- The manifest isn't signed.
  `wal.Read` checks that the entry's `repo_id` and `seq` match the key the manifest named.

## Versions and writer tokens

| Object | Message | Written by | Condition |
|---|---|---|---|
| `orgs/<org>/org` | `Organization` | `createorg` | `CreateOnly` |
| `names/<org>/<repo>` | `NameClaim` | `createrepo` | `CreateOnly` |
| `repos/<id>/manifest` | `Manifest` | `wal.Writer` | `CreateOnly` at seq 1, then `IfMatch` |
| `repos/<id>/wal/<seq>-<ulid>` | `SignedEntry` | `wal.Writer` | `CreateOnly` |
| `repos/<id>/packs/<ulid>.pack`, `.idx` | none, git pack files | `wal.Writer.Push` | `CreateOnly` |
| `auth/signing-keys` | `KeySet` | `signing.Publish` | `CreateOnly`, then `IfMatch` |
| `probe/<hex>` | none, plain text | `objectstore.Probe` | `CreateOnly`, then `IfMatch` |

- `Manifest`, `NameClaim`, `Organization` and `KeySet` carry `schema_version` 1 and a 16-byte `writer_token` that is new on every write.
  The token keeps versions unique when content repeats.
- Each decoder refuses a `schema_version` other than 1, with `manifest.ErrSchemaVersion`, `names.ErrSchemaVersion`, `org.ErrSchemaVersion` or `signing.ErrSchemaVersion`.
- No current code rewrites an organization or a name claim.
- The current default branch is `Manifest.default_branch`, and `cache` writes `HEAD` from it.
  `CreateRepository` and `SetDefaultBranch` entries record each change.

## Not implemented yet

Checkpoints, leases, audit events, event cursors, tokens, revocations and SSH keys have no objects in the code yet.
The manifest field `entries` is documented as "above the latest checkpoint", but no code writes a checkpoint.
GC isn't implemented, so objects that no manifest or claim references stay in the bucket.

## Related

- [architecture.md, bucket layout](../architecture.md#bucket-layout) and [storage invariants](../architecture.md#storage-invariants).
- [ADR 0008](../adr/0008-protobuf-formats.md), [ADR 0010](../adr/0010-wal-write-path.md), [ADR 0012](../adr/0012-signing.md) and [ADR 0013](../adr/0013-orgs-and-repositories.md).
