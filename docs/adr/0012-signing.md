# 0012. Signing keys and signed WAL entries

- Status: accepted
- Date: 2026-12-10
- Feature: Signing key set and rotation (phase 1), [#16](https://github.com/KimNorgaard/margit/issues/16), and Signed WAL entries (phase 1), [#17](https://github.com/KimNorgaard/margit/issues/17)

## Context

Every WAL entry is signed by the pod with ML-DSA-87 and ECDSA P-384, and both signatures must verify ([signing keys](../architecture.md#signing-keys)).
Every signature records its algorithm and key ID, and retired keys stay verify-only while data signed with them exists.
ADR 0008 put the signatures next to the encoded entry in `SignedEntry`, and left the algorithm names and the signed bytes to this ADR.
Private keys in the bucket would let anyone with bucket read access forge entries.
Go 1.27 has `crypto/mldsa`, and `crypto/x509` parses ML-DSA and ECDSA keys in PKCS#8.

## Decision

### Keys

| Algorithm name | Private key | Signature |
|---|---|---|
| `ML-DSA-87` | 32-byte seed (FIPS 204) | FIPS 204, empty context, randomized |
| `ECDSA-P384-SHA384` | P-384 scalar | ASN.1 DER over the SHA-384 of the message |

- All pods share one key pair per algorithm.
  The private keys come from a mounted Kubernetes Secret, as two PKCS#8 PEM files, `ml-dsa-87.pem` and `ecdsa-p384.pem`.
  The pod refuses to start if either is missing or holds another algorithm.
- Operators generate the keys with OpenSSL 3.5 or later, using
  `openssl genpkey -algorithm ML-DSA-87 -provparam ml-dsa.output_formats=seed-only` and `openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-384`.
  Go only parses seed-only ML-DSA keys.
- Public keys are stored as DER `SubjectPublicKeyInfo` (PKIX), which names the algorithm by its OID.
- A key ID is the lowercase hex SHA-384 of that DER.
  It is computed, never assigned, so it doesn't need to be stored.
  `openssl pkey -pubout -outform DER | openssl dgst -sha384` gives the same value (checked with OpenSSL 4.1.1).
- HMAC keys for access tokens are left to #15.

### Key set

The public keys live in `auth/signing-keys`, so third parties can fetch them from the bucket.

```proto
// keyset.proto
message KeySet {
  uint32 schema_version = 1;   // 1
  bytes writer_token = 2;      // 16 random bytes, new on every write
  repeated bytes keys = 3;     // PKIX DER, never removed
}
```

- `signing.Publish` adds the pod's public keys to the set at startup, before the pod signs anything.
  It reads the set and returns if both keys are in it.
  Otherwise it creates the set with `CreateOnly()`, or appends to a clone of the set it read and writes that with `IfMatch`.
  The clone keeps unknown fields and keys with unknown algorithms.
  On a 412 or an unknown outcome it starts over from the read, until the caller's context ends.
  Adding a key is idempotent, so the read finds a write whose reply was lost.
- The pod refuses to start if `Publish` fails.
- `Decode` refuses a `schema_version` of 0 or above 1.
  It keeps keys it can't parse or whose algorithm it doesn't know, and only the verifier skips them.

### Trust

A verifier accepts a signature only from a trusted key ID.
The trusted set is configuration and lists every accepted key ID, the pod's own included.
The pod refuses to start if its own key IDs aren't in the set, so it never signs entries it can't verify.
Anyone with bucket write access can add a key to `auth/signing-keys`, but it isn't trusted until an operator configures its ID.

Rotation:

1. Generate new keys.
   Add their IDs to the trusted set on every pod, next to the current ones, and roll out.
1. Replace the private keys in the Secret and roll out.
   Each pod publishes its new public keys before it signs.
1. Keep the old IDs in the trusted set while entries signed with them exist.
   The old keys are then verify-only, because no pod holds them.

### Signing and verifying

```go
// internal/signing
func LoadSigner(dir string) (*Signer, error)
func (s *Signer) Sign(msg []byte) ([]*margitv1.Signature, error) // one per algorithm
func (s *Signer) PublicKeys() [][]byte // PKIX DER
func KeyID(pkix []byte) string
func Publish(ctx context.Context, s interface{ objectstore.Getter; objectstore.Putter }, keys [][]byte) error

func NewVerifier(g objectstore.Getter, trusted []string) *Verifier
func (v *Verifier) Verify(ctx context.Context, msg []byte, sigs []*margitv1.Signature) error
```

`Verify` skips a signature whose algorithm it doesn't know or whose key ID isn't trusted, so a later algorithm can be added next to these two.
It returns `ErrSignature` unless all of these hold:

- Every other signature names a key of the same algorithm in the key set, and verifies.
- Verified signatures cover both algorithms.

The verifier caches the key set.
On a trusted key ID it doesn't hold, it reads the set again with a conditional GET before it fails.

### WAL entries

- The signed message is the bytes `margit.v1.Entry`, a zero byte, and the `entry` bytes of the `SignedEntry`.
  Other signed data, such as audit events, gets its own prefix.
- `wal.NewWriter` takes a signer, and `Push` signs each entry before uploading it.
- `wal.Read` takes a verifier and the repository ID it reads.
  After the size and hash check, it verifies the signatures and only then decodes the `Entry`.
  It returns `ErrCorrupt` unless the entry's `repo_id` is that ID and the key starts with `repos/<id>/wal/<seq>-` for the entry's `seq`.
  The manifest isn't signed, so the key it names proves nothing on its own.
- `wal` defines its own one-method `Signer` and `Verifier` interfaces, at the signing seam ([principles](../principles.md#abstractions-at-known-seams)).

## Alternatives

- **Private keys in the bucket.**
  Bucket read access would be enough to forge entries.
- **A key per pod, registered at startup.**
  The set grows with every pod start and needs pruning, and a pod would register its own trust.
- **Trust every key in the bucket set.**
  Bucket write access would be enough to add a key and forge entries.
- **Trust the pod's own key IDs without configuring them.**
  After a rotation the old keys would no longer be the pod's own, and every entry they signed would fail verification.
- **Raw key encodings next to an algorithm name.**
  The key ID would need its own unambiguous encoding of the pair, and no stock tool computes it.
- **Assigned key IDs.**
  A name can be attached to a different key, and a computed ID can't.
- **One composite signature.**
  The IETF composite ML-DSA format isn't final.
  Two `Signature` values use the existing format, and stock tools can check each one.
- **The ML-DSA context string for domain separation.**
  ECDSA has none, so third parties would need two rules instead of one prefix.
- **Configurable required algorithms.**
  There is one algorithm pair, and [principles](../principles.md#simplicity) rule out configuration for values that never change.
  The format records the algorithm, so making it configurable later changes no format.
- **A separate `wal.Verify` function.**
  A caller could read an entry without verifying it.

## Consequences

- New format `KeySet` at `auth/signing-keys`, schema version 1.
  WAL entries now carry two signatures, about 5 KB per entry.
  No released bucket holds entries, so nothing breaks.
- `wal.NewWriter` and `wal.Read` change signature.
- `docs/architecture.md` says, in the implementation change, that private keys come from a Secret, that the bucket holds public keys, and that trusted key IDs are configuration.
  It also notes that the required algorithms are fixed in code for now.
  The storage invariants add `auth/signing-keys` to the contended objects and to the formats with a schema version.
- Removing a compromised key's ID makes every entry it signed fail verification.
  Revocation that keeps older entries valid is later work.
- The configuration keys for the key directory and the trusted IDs are added with the server's configuration.
- Tests:
    - `Verify` fails when one algorithm is missing, when a signature doesn't verify, when one algorithm's only signature comes from an untrusted key ID, and when the algorithm doesn't match the key.
    - `Verify` reads the set again for a trusted key published after the verifier started.
    - `Publish` against the fake with dropped replies and 412s ends with both keys in the set, once each.
      A key with an unknown algorithm and an unknown field survive it.
    - `wal.Read` fails on a flipped signature byte, on another repository's entry named by this repository's manifest, and on a wrong `seq`.
    - `LoadSigner` loads keys generated by OpenSSL, committed under `testdata/`, and refuses other curves and parameter sets.
    - A fuzz test for the key set `Decode`.
