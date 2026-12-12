# Signing

Every WAL entry carries two signatures, one ML-DSA-87 and one ECDSA P-384, made by the pod's key pair.
The private keys come from files, the public keys live in the bucket at `auth/signing-keys`, and the trusted key IDs come from configuration.

## Signer, verifier and key set

```mermaid
flowchart LR
  files["ml-dsa-87.pem<br/>ecdsa-p384.pem"] --> load["signing.LoadSigner"]
  load --> signer["signing.Signer"]
  signer -->|"PublicKeys()"| publish["signing.Publish"]
  publish -->|"CreateOnly or IfMatch"| keyset["auth/signing-keys<br/>KeySet"]
  signer -->|"as wal.Signer"| encode["wal.Encode"]
  encode --> entry["repos/#lt;id#gt;/wal/...<br/>SignedEntry"]
  trusted["-trusted-key-ids"] --> verifier["signing.Verifier"]
  verifier -->|"reads on a cache miss"| keyset
  read["wal.Read"] -->|"Verify()"| verifier
  read --> entry
```

- `LoadSigner(dir)` reads two PKCS#8 PEM files and refuses any other algorithm, curve or parameter set.
- A key ID is `KeyID(der)`, the lowercase hex SHA-384 of the PKIX DER public key.
  `serve` refuses to start unless both of its own key IDs are in `-trusted-key-ids`.
- `Sign` returns two `Signature` values, with the algorithms `ML-DSA-87` and `ECDSA-P384-SHA384`.
- The signed message is `margit.v1.Entry`, a zero byte, and the encoded `Entry` bytes from `SignedEntry.entry`.
- `wal.Writer` signs in `commitEntry` with `wal.Encode`, before it uploads the entry.
  `Push`, `Create` and `SetDefaultBranch` all go through it.
- `wal.Read` checks the size and SHA-384, decodes the `SignedEntry`, calls `Verify`, decodes the `Entry`, and then checks its `repo_id` and `seq` against the key.
- `serve` builds no `Verifier` and no server path calls `wal.Read` yet.
  Only tests verify entries today.

## Publish

- `Publish` reads the key set and returns at once if every key is already in it.
- A missing set is created with `CreateOnly`.
  Otherwise `Publish` appends the missing keys to a clone of the set, sets a new `writer_token`, and writes it with `IfMatch`.
- The clone keeps unknown fields and keys that don't parse, and no code removes a key.
- On any error other than `signing.ErrSchemaVersion` and `objectstore.ErrInvalidKey`, `Publish` starts over from the read with backoff until its context ends.
  A write whose reply was lost shows up in the next read, and adding a key that is present writes nothing.
- `serve` gives `Publish` 30 seconds.

## Verify and new keys

A `Verifier` caches parsed public keys by key ID.
It reads the key set again only when a trusted key ID is missing from the cache.

```mermaid
sequenceDiagram
  participant read as wal.Read
  participant v as Verifier
  participant bucket as Bucket
  read->>v: Verify(msg, sigs)
  loop each signature
    v->>v: skip unknown algorithm or untrusted key ID
    alt key ID cached
      v->>v: use cached key
    else not cached
      v->>bucket: Get auth/signing-keys, If-None-Match cached version
      alt ErrNotModified or ErrNotFound
        bucket-->>v: no new keys
        v-->>read: ErrSignature
      else other error
        v-->>read: the error
      else new key set
        bucket-->>v: KeySet
        v->>v: parse and cache keys that parse
      end
    end
    v->>v: verify, or ErrSignature
  end
  v-->>read: nil if both algorithms are covered
```

- The trusted IDs are fixed when `NewVerifier` runs.
  A key published later is used only if its ID was already trusted, and a key in the set with an untrusted ID is never used.
- `Verify` needs a valid signature from a trusted key for both algorithms.
  Every signature with a known algorithm and a trusted key ID must verify.
- The cache holds every key it has parsed and never drops one.
  One mutex guards it, including the key set read on a miss.

## Related

- [ADR 0012](../adr/0012-signing.md) and [ADR 0014](../adr/0014-server-startup.md).
- [architecture.md, signing keys](../architecture.md#signing-keys).
