# 0030. Signing key revocation

- Status: proposed
- Date: 2026-12-12
- Feature: Signing key revocation (phase 1), [#101](https://github.com/KimNorgaard/margit/issues/101)
- Supersedes: the trust rule and the `Verifier` API in [0012](0012-signing.md)

## Context

Verifiers accept signatures only from key IDs in `-trusted-key-ids` ([ADR 0012](0012-signing.md)).
Removing a compromised key's ID fails every WAL entry and audit event it ever signed, and keeping it lets the key's holder forge them.
The cut-off between the two can't come from the entry's time or `seq`, which the stolen key signs, from the unsigned manifest, or from the store's `LastModified`, which can be set or reset (see Alternatives).
One attacker holds the key without bucket write access.
Another holds the key and bucket write access, and can overwrite any entry with bytes signed by the stolen key.

## Decision

After a revocation, a signature by a revoked key counts only for a message that an unrevoked trusted key has endorsed.
The operator endorses the messages signed before a cut-off once, at revocation time.

### Endorsements

```proto
// endorsement.proto
message SignedEndorsement {
  bytes endorsement = 1;              // an encoded Endorsement
  repeated Signature signatures = 2;
}

message Endorsement {
  uint32 schema_version = 1;          // 1
  string key_id = 2;                  // the revoked key
  string scope = 3;                   // a repository ID, "audit" or "endorsements"
  repeated bytes digests = 4;         // SHA-384 of each endorsed signed message, sorted
}
```

- An endorsement is written to `auth/endorsements/<key-id>/<scope>` with `CreateOnly()`.
  The key is fixed, so readers find it with a GET and never list.
- It is signed over `margit.v1.Endorsement`, `0x00` and the encoded bytes, by the hybrid signer of [Spec 7](../spec/07-signatures.md).
- A digest is the SHA-384 of the signed message, with its domain prefix, as `Verify` receives it.
- Readers verify an endorsement in the scope `endorsements`, so an endorsement signed by a key revoked later needs an endorsement of its own.
  They refuse an unknown schema version, and a `key_id` or `scope` that differs from the object key.

### Configuration and verification

- `serve` gains `-revoked-key-ids`, in the same format as `-trusted-key-ids`.
  A revoked ID is moved out of `-trusted-key-ids`.
  The pod refuses to start if an ID is in both lists, or if its own key ID is revoked.
- `signing.NewVerifier` takes the revoked IDs, and `Verify` takes the scope:

    ```go
    func NewVerifier(g objectstore.Getter, trusted, revoked []string) *Verifier
    func (v *Verifier) Verify(ctx context.Context, scope string, msg []byte, sigs []*margitv1.Signature) error
    ```

- A signature by a revoked key counts toward its algorithm only if it verifies and the SHA-384 of `msg` is in that key's endorsement for the scope.
  Otherwise `Verify` returns `ErrSignature`, as for any signature that doesn't verify.
- Verifying an endorsement can need another endorsement, after a second revocation.
  `Verify` refuses an endorsement signed by its own `key_id`, and follows at most as many endorsements as there are revoked IDs.
- The verifier caches each endorsement it has verified, because endorsements are immutable.
  It doesn't cache a missing one, so one written after the pod started is found.
- `wal.Read` passes the repository ID as the scope, and audit reads pass `audit`.
  A repository with an entry that fails verification fails closed, as it does today, and so does an audit event.

### `margit-store key revoke`

```text
margit-store key revoke -key-ids <ml-dsa-id>,<ecdsa-id> -before <RFC 3339 time> [-write]
    <store flags> -signing-key-dir <dir> -trusted-key-ids <ids> -revoked-key-ids <ids>
```

It revokes the pair in one run, and reads with `-key-ids` still trusted and every earlier revocation in `-revoked-key-ids`.

1. It refuses to run if a `-key-ids` ID belongs to the keys in `-signing-key-dir`, or isn't in `-trusted-key-ids`.
1. For each repository a name claim names, it walks the manifest and the checkpoint chain and reads every entry with `wal.Read`.
   It lists `repos/<id>/wal/` only to read each entry's `LastModified`.
   The chain decides which entries exist, so this LIST discovers nothing.
1. It does the same for `audit/`, and for the endorsements of earlier revocations, under `auth/endorsements/<id>/` for each ID in `-revoked-key-ids`, which it lists.
   It never endorses an object under a `-key-ids` prefix.
1. It reports, per scope, the messages signed by the pair before `-before` and every later one with its key and `LastModified`.
   Without `-write` it stops here.
1. With `-write`, it writes a `SigningKeyRevoked` audit event (key IDs, `before`) first, like other host actions ([ADR 0026](0026-audit-log.md)).
   Then it writes one endorsement per key ID and scope that has a digest, over the messages before `-before`.
1. Before it writes, it lists `auth/endorsements/<id>/` for each ID in `-key-ids`.
   Every object there must verify with the pair already counted as revoked, and match the scope and digests this run computed.
   It leaves a match, so a rerun after a crash continues.
   It stops on any other object, and the operator deletes it by hand, which is safe before step 3 below because no pod reads it yet.

A revocation runs in this order:

1. Rotate the keys with [Spec 7 §8](../spec/07-signatures.md), so no pod signs with the compromised keys.
1. Run `key revoke` without `-write`, choose `-before` from the report, and run it again with `-write`.
1. Move both IDs from `-trusted-key-ids` to `-revoked-key-ids` on every pod and verifier, and roll out.

### What this defends

| Attacker | Outcome |
|---|---|
| Key, no bucket write access | Forgeries can't reach readers before or after the revocation |
| Key and bucket write access, after step 2 | A new or replaced message by the revoked key has no endorsement and fails verification |
| Key and bucket write access, before step 2 | A forgery whose `LastModified` is before `-before` is endorsed. This is accepted |
| Key and bucket write access, plants an endorsement before step 2 | Step 2 stops on it, and never endorses it |
| Bucket write access, deletes an endorsement | Its scope fails closed, like a deleted entry today |

A message that an honest pod signed with the revoked key after `-before` gets no endorsement.
Its repository fails closed until the operator rewinds it with point-in-time restore (#34, phase 2), and an audit event stays unverifiable.

### Practice in other systems

- OpenPGP keeps old signatures valid when a key is superseded or retired, and treats every signature as suspect when the key is compromised ([RFC 9580 §5.2.3.31](https://www.rfc-editor.org/rfc/rfc9580.html#section-5.2.3.31)).
  margit does the same with no endorsement, and adds the endorsement to keep older messages.
- Sigstore proves when something was signed with a timestamp signed by its transparency log, not one the signer gives ([Sigstore security model](https://docs.sigstore.dev/about/security/)).
  The endorsement is margit's equivalent, signed after the fact by a key that wasn't compromised.
- TUF revokes a key by signing a new `root.json` that no longer lists it ([TUF §6.1](https://theupdateframework.github.io/specification/latest/#key-management-and-migration)).
  It doesn't keep metadata signed by the old key valid, so it has nothing to compare with endorsements.

## Alternatives

- **A configured cut-off time compared with each entry's `LastModified` on every read.**
  MinIO sets `LastModified` from an `X-Minio-Source-Mtime` header on a plain PutObject (read in MinIO's source at commit `7aac2a2`, unverified against a server).
  On versitygw, `LastModified` is the file's mtime.
  A copy, `rclone` and `aws s3 sync` give objects a new `LastModified`, so a bucket migration would fail every older entry (unverified for `aws s3 sync`).
- **The highest trusted `seq` per repository in configuration.**
  Entries aren't chained, so an attacker can still replace an entry below that `seq`.
- **Chain each WAL entry to the digest of the previous one, and endorse one digest per repository.**
  Every writer changes, audit events still need a list, and the chain is a separate integrity feature.
- **Re-sign every entry with the new keys.**
  Entries are immutable and checkpoints hold their SHA-384, so re-signing means new keys and new checkpoints for every repository.
- **Endorsements under a ULID key, replaceable by a newer one.**
  Readers would have to list to find the newest, and an attacker could restore an older one.
- **Remove the key ID and accept the loss.**
  Every repository the key wrote to stops serving.

## Consequences

- New format `Endorsement` with schema version 1, a new bucket key `auth/endorsements/<key-id>/<scope>`, and the audit body `SigningKeyRevoked`.
  All are additive, and nothing changes until an operator revokes a key.
- `signing.NewVerifier` and `Verify` change signature, and every caller passes a scope.
- Endorsements are the one immutable object with a key that holds no ULID.
  Only an operator deletes one, before it is in use, and GC never deletes under `auth/`.
- `docs/architecture.md` changes in the implementation: "Signing keys", the bucket layout, and the signature, LIST, immutability and schema version rules in "Storage invariants".
- The specs change in the implementation with the `spec` skill: Spec 3 for the key, Spec 4 for the format, Spec 7 §6 to §9, and Spec 11 for the body.
- No new dependencies.
- Tests:
    - `Verify` accepts an endorsed message from a revoked key, and refuses an unendorsed one, one endorsed for another scope or key, and one whose endorsement a revoked key signed without its own endorsement.
    - After a second revocation, a message endorsed by the second key still verifies through the second key's `endorsements` endorsement, and a self-endorsement fails.
    - `Verify` finds an endorsement written after its first miss.
    - Endorsement decoding refuses an unknown schema version and a mismatched key or scope, with a fuzz test.
    - `serve` refuses an ID in both lists and a revoked own key.
    - `key revoke` against the fake store with a fake clock writes nothing without `-write`, endorses entries, audit events and endorsements before `-before`, resumes after a crash, and stops on a planted endorsement, a mismatched one, and one left from an earlier run for a scope that now has no digests.
