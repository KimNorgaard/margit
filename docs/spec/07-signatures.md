# 7. Signatures

- Status: draft
- Updated: 2027-01-01

## Abstract

Every write-ahead log entry in margit is signed by the pod that writes it with both `ML-DSA-87` and `ECDSA-P384-SHA384`.
Public signing keys live in the bucket at `auth/signing-keys` so any reader can verify repository history years later, while private keys stay outside the bucket and trust comes only from operator configuration.
This specification defines the signature algorithms, the signed message format, key identification, key-set publication, verification rules, key rotation, and key revocation.

## 1. Introduction

Every write-ahead log entry is signed by the pod that writes it before the entry is uploaded to the bucket.
The repository manifest at `repos/<id>/manifest` is unsigned, because it is rewritten on every commit and only points to immutable objects.
The size and SHA-384 checks on each `ObjectRef` in the manifest catch corrupted transfers or storage faults.
They do not stop an attacker who alters a manifest or replaces a log object in the bucket.
Each entry therefore signs a hash of the refs, default branch, and visibility its manifest holds after the entry commits ([Spec 4, Data formats](04-formats.md)).
A reader checks a manifest's state against the signed entry at the manifest's `seq`, and so needs no signature on the manifest itself.

In margit, the write-ahead log is also the repository's audit trail.
It records every push, repository creation, and administrative action such as a default-branch change ([Spec 4, Data formats](04-formats.md)).
Those entries must remain verifiable long after the pod that wrote them has stopped, by any reader holding the bucket and the trusted public key IDs.
Because third parties need to check entries without holding a key that can mint new ones, WAL entries use public-key signatures rather than a symmetric MAC.
Access tokens use HMAC-SHA-384 instead, because margit issues and verifies them inside one trust domain and HTTP headers cannot carry multi-kilobyte post-quantum signatures ([Spec 9, Authentication and authorization](09-auth.md)).

This document builds on the vocabulary and storage invariants in [Spec 1, Overview and terminology](01-overview.md) and the protobuf messages in [Spec 4, Data formats](04-formats.md).

## 2. Algorithms

A single signature algorithm is a single point of failure for data that needs to stay verifiable for years.
Every `SignedEntry` carries two signatures, one made with `ML-DSA-87` and one made with `ECDSA-P384-SHA384`, and both MUST verify.

`ML-DSA-87` is the post-quantum signature algorithm defined in FIPS 204 and selected by CNSA 2.0.
ECDSA over NIST P-384 with SHA-384 is a classical algorithm with decades of deployment behind it.
Requiring both means a signed entry survives a break in either algorithm family.
It also survives an implementation bug in the much younger ML-DSA code.

WAL signatures do not use Ed25519 or P-256 alone.
NSA's December 2026 advisory lists EdDSA and every elliptic curve other than P-384 and P-521 as dependencies to inventory and replace.
The reason has not been published and experts disagree on whether those curves are weakened, so margit avoids relying on Ed25519 or P-256 wherever it chooses the algorithm.
P-384 is the classical curve the advisory leaves out.
OIDC ID tokens are signed by the identity provider.
For those tokens, margit excludes `ES256` and `EdDSA` from its default accepted list unless an operator enables them ([Spec 9, Authentication and authorization](09-auth.md)).

The two signatures are stored as two separate `Signature` messages in `SignedEntry.signatures` rather than one composite signature.
The IETF composite ML-DSA format is not final, and storing each signature separately lets standard tools verify either half on its own ([ADR 0012](../adr/0012-signing.md)).
Together the two signatures add about 5 KB per WAL entry, which stays out of `repos/<id>/manifest` because the manifest stores only `ObjectRef` descriptors ([Spec 4, Data formats](04-formats.md)).

| `algorithm` | Private key | Public key | `value` encoding |
| --- | --- | --- | --- |
| `ML-DSA-87` | 32-byte seed (FIPS 204) | DER `SubjectPublicKeyInfo` (PKIX) | FIPS 204 signature, empty context string, randomized |
| `ECDSA-P384-SHA384` | P-384 scalar | DER `SubjectPublicKeyInfo` (PKIX) | ASN.1 DER signature over the SHA-384 digest of the signed message |

The required algorithm pair is fixed for this specification.
Because every `Signature` records its `algorithm` string and `key_id`, adding another algorithm in a later release requires no change to the protobuf format.

- A signer MUST produce one `Signature` with `algorithm` set to `ML-DSA-87`, using FIPS 204 with an empty context string and randomized signing.
- A signer MUST produce one `Signature` with `algorithm` set to `ECDSA-P384-SHA384`, encoding the signature as ASN.1 DER over the SHA-384 digest of the signed message.
- A signer MUST include both `Signature` messages in `SignedEntry.signatures`.

## 3. The signed message

A `SignedEntry` protobuf message wraps the encoded `Entry` bytes in `SignedEntry.entry` and attaches `SignedEntry.signatures` beside them ([Spec 4, Data formats](04-formats.md)).
The two signing algorithms do not sign `SignedEntry.entry` directly.
They sign a domain-prefixed byte sequence formed by concatenating three parts in order:

1. The 15 ASCII bytes `margit.v1.Entry`.
1. One zero byte (`0x00`).
1. The exact bytes of `SignedEntry.entry`.

The domain prefix separates WAL entry signatures from other messages signed with the same keys, such as host-level audit events, which use `margit.v1.AuditEvent` ([Spec 11, Audit log](11-audit-log.md)).
Each signed or MAC-authenticated message type uses its own prefix, so a valid signature or MAC for one type cannot verify as another.
Endorsements of messages signed by a revoked key use `margit.v1.Endorsement` (section 9).
The MACs and key IDs in [Spec 9, Authentication and authorization](09-auth.md) follow the same convention, using `margit.v1.AccessToken`, `margit.v1.LoginState`, and the key ID prefix `margit.v1.TokenKeyID`, each followed by `0x00`.
So do the MACs of session records, with `margit.v1.BrowserSession`, and of review observations, with `margit.v1.ReviewObservation` ([Spec 4, Data formats](04-formats.md), sections 5.8 and 3.5.7).
The MAC of an approval confirmation uses `margit.v1.ReviewConfirmation` ([Spec 9, Authentication and authorization](09-auth.md), appendix A).
The MAC of a merge ticket uses `margit.v1.MergeTicket` (appendix B there), and that of a merge confirmation `margit.v1.MergeConfirmation` (appendix C there).
The MAC of an SSH login confirmation uses `margit.v1.SSHLoginConfirmation` and that of its form token `margit.v1.SSHLoginForm` (appendix D there).
We place the prefix in the signed message rather than in the ML-DSA context string because ECDSA has no context-string parameter, so one rule covers both algorithms ([ADR 0012](../adr/0012-signing.md)).

Protobuf serialization is not canonical.
Field order, omitted defaults, and preserved unknown fields can encode to different byte sequences when a message is decoded and serialized again.
For that reason, signatures cover the raw bytes stored in `SignedEntry.entry`.

- A signer MUST encode `Entry` once, store those exact bytes in `SignedEntry.entry`, and sign the domain-prefixed bytes.
- A verifier MUST compute the signed message from the domain prefix, the zero byte, and the raw bytes of `SignedEntry.entry` before decoding `Entry`.
- A verifier MUST NOT decode `Entry` and re-encode it to reconstruct the signed message.

A valid signature proves that a trusted pod wrote those `Entry` bytes, yet on its own it does not prove where in the bucket those bytes belong.
Because `repos/<id>/manifest` is unsigned, someone who can modify a manifest could point repository A at a valid `SignedEntry` copied from repository B, or point sequence 10 at the entry from sequence 4.
Every `Entry` therefore carries `repo_id` and `seq` inside the signed bytes.

- After the signatures verify and `SignedEntry.entry` is decoded, the reader MUST check that `Entry.repo_id` matches the repository ID being read.
- The reader MUST check that the entry's object key starts with `repos/<repo_id>/wal/<seq>-`, where `<seq>` is `Entry.seq` formatted as a 20-digit zero-padded decimal integer ([Spec 3, Bucket layout](03-bucket-layout.md)).
- If either check fails, the reader MUST reject the entry as corrupt.

### 3.1. Account directory

The signed message is the ASCII string `margit.v1.AccountDirectory`, one zero byte and the exact encoded payload in [Spec 4, Data formats](04-formats.md#59-account-directory).
A live directory verifier MUST verify both signatures over those bytes before decoding the payload.
A live directory verifier MUST reject a revoked key even if an endorsement exists.
The endorsement scopes in section 9 do not cover the account directory.
Checking the canonical form after verification detects encodings that a recovery tool could not reproduce.

### 3.2. Signer keys

The signed message is the ASCII string `margit.v1.SignerKeys`, one zero byte and the exact bytes of `SignedSignerKeys.signer_keys` ([Spec 4, Data formats](04-formats.md#511-signer-keys)).
These are margit's own signatures over the list of people's SSH keys.
Section 10 has the signatures that people make with those keys.

- A verifier of signer keys MUST verify both signatures over those bytes before it decodes them.
- A verifier of signer keys MUST reject a revoked key even if an endorsement exists.
  The object has one current version, so the operator signs it again instead of endorsing it (section 8).

### 3.3. SSH login keys

The signed message is the ASCII string `margit.v1.SSHLoginKeys`, one zero byte and the exact bytes of `SignedSSHLoginKeys.ssh_login_keys` ([Spec 4, Data formats](04-formats.md#513-ssh-login-keys)).
A signature over the registry of commit signers cannot authenticate the login registry.
These rules apply to the live registry, including a replacement written by restore.
Only for the operator's backup, [offline restore](03-bucket-layout.md#4112-publishing-a-restore) authenticates the exact envelope by its externally recorded SHA-256 digest instead of verifying the old signatures.
Those keys may have been compromised ([ADR 0104](../adr/0104-ssh-commit-signatures.md#rotation-and-recovery)).
The envelope, payload and account directory checks still apply.
Audit events still require signature verification.

- Writers and readers MUST refuse an envelope over 4 MiB or an encoded `Signature` over 5 KiB excluding its tag and length.
- A writer MUST validate the registry, sign its canonical encoding and verify both signatures before returning the envelope.
- A reader MUST require one payload and exactly one signature of each algorithm in Section 2, reject unknown envelope and signature fields and verify both signatures before decoding the payload.
- Both keys MUST be trusted and neither may be revoked, even with an endorsement.
- After verification a reader MUST reject a noncanonical payload or one that fails the checks in Spec 4, Section 5.13.

Only the payload uses the [canonical encoding rules](04-formats.md#591-canonical-encoding) of the account directory.
The two signatures can occur in either order.
An empty signature takes only two bytes on the wire, so a reader can bound allocations by reserving space for exactly two signatures and rejecting a third.

## 4. Keys and key IDs

Every public key is represented as a DER-encoded `SubjectPublicKeyInfo` (PKIX) structure.
PKIX identifies the key's algorithm by OID inside the encoding, so margit needs no custom wrapper format and standard cryptographic tools can inspect keys directly.

A key ID is the lowercase hexadecimal SHA-384 digest of the public key's DER `SubjectPublicKeyInfo` bytes.
Key IDs are always computed from the public key bytes and never assigned by an operator.
An assigned label can be pointed at a different key by mistake or by tampering, whereas a digest binds the identifier to one exact public key.
Because any reader can recompute the ID from the DER bytes, `KeySet` does not store key IDs next to keys.

Private keys come from files mounted into the pod, such as a Kubernetes Secret, encoded as two PKCS#8 PEM files (`ml-dsa-87.pem` and `ecdsa-p384.pem`).
The `ML-DSA-87` private key MUST be PKCS#8 in seed-only form.
Private keys MUST NOT be stored in the bucket.
If private keys lived in the bucket, any credential with read access to the bucket or its backups could forge WAL entries.

- A pod MUST refuse to start if either private key file is missing, unreadable, or holds a key for a different algorithm or parameter set.

All pods in a deployment share one key pair per algorithm.
Giving each pod its own key pair registered at startup would make `auth/signing-keys` grow on every pod restart, require pruning old pod keys, and let a pod register its own trust without operator review ([ADR 0012](../adr/0012-signing.md)).

## 5. The key set

Public signing keys are stored in the bucket at `auth/signing-keys` ([Spec 3, Bucket layout](03-bucket-layout.md)).
Putting the public keys in the bucket lets any pod or third-party verifier check historical WAL entries with read access to the bucket alone.
The object holds a `margit.v1.KeySet` protobuf message ([Spec 4, Data formats](04-formats.md)).

| Field | Number | Type | Description |
| --- | --- | --- | --- |
| `schema_version` | 1 | `uint32` | Format version, set to `1` in this specification. |
| `writer_token` | 2 | `bytes` | 16 random bytes generated fresh on every write. |
| `keys` | 3 | `repeated bytes` | Public keys encoded as DER `SubjectPublicKeyInfo`. |

`auth/signing-keys` is a contended object, so every write to it MUST be a conditional write ([Spec 2, The object store contract](02-object-store.md)).
A fresh `writer_token` on every write prevents an object store that computes ETags from content hashes from repeating a version string.

At startup, before signing any WAL entry or serving requests, a pod MUST publish its public keys to `auth/signing-keys`.
If publication fails, the pod MUST refuse to start.
Publication runs in a loop until it succeeds or its 30-second startup deadline expires:

1. Read `auth/signing-keys` with GET.
1. If the object exists, decode `KeySet`.
   If `schema_version` is `0` or greater than `1`, fail immediately without writing.
   If every public key loaded by the pod is already present in `keys`, publication succeeds and the loop ends.
1. Build the replacement `KeySet` with `schema_version` set to `1` and a new 16-byte random `writer_token`.
   If `auth/signing-keys` did not exist, populate `keys` with the pod's public keys and issue a create-only PUT.
   If `auth/signing-keys` existed, clone the decoded `KeySet`, append the missing public keys, and issue a compare-and-swap (`If-Match` on S3, `ifGenerationMatch` on GCS) against the version returned in step 1.
1. If the conditional write succeeds, publication is complete.

Any failure during the loop (a failed read, a decode error, or a failed write, including precondition failed or unknown outcome) restarts from step 1 with backoff until the 30-second deadline expires.
Only an unknown `schema_version` or an invalid key stops publication at once.

Restarting from step 1 resolves both races and dropped replies because adding a key to a set is idempotent.
If another pod won the race, step 1 reads its update and step 3 appends to it.
If this pod's own write landed before the connection dropped, step 1 reads the key set back, finds the pod's keys already present, and finishes without writing again.

The key set only grows.
Older pods and newer pods can share a bucket during an upgrade, so writers MUST leave data they do not recognize intact.

- Writers MUST NOT remove any entry from `KeySet.keys`, and `auth/signing-keys` MUST NOT be deleted ([Spec 1, Overview and terminology](01-overview.md)).
- When rewriting `KeySet`, a writer MUST preserve unknown protobuf fields and every entry in `KeySet.keys`, including keys whose DER bytes it cannot parse or whose algorithm it does not recognize.
- Readers MUST refuse a `KeySet` whose `schema_version` is `0` or greater than `1`, and a pod that reads an unknown `schema_version` at startup MUST refuse to start.
- Decoding `KeySet` MUST keep keys of unknown or unparseable algorithms without failing, leaving the verifier to ignore them.

## 6. Trust

Presence in `auth/signing-keys` makes a public key available to readers.
It does not make that key trusted.

Trust comes strictly from configuration, supplied to every pod and verifier as an explicit list of trusted key IDs.
Because `auth/signing-keys` lives in the bucket, anyone with bucket write access can append a new public key to it.
If verifiers trusted every key found in `auth/signing-keys`, bucket write access would let an attacker add a key pair, forge signed WAL entries, and point a repository manifest at them.
Keeping the trusted list in operator configuration outside the bucket blocks that attack.

- A verifier MUST NOT verify a signature with any key whose computed key ID is absent from its configured trusted list, except a key in its configured revoked list, under the rules of section 9.
- A pod MUST validate its configured trusted list at startup and MUST refuse to start if any configured key ID is not 96 lowercase hexadecimal characters.
- A pod MUST check at startup that both of its own signing key IDs appear in its configured trusted list, and MUST refuse to start if either is missing.

Checking the format at startup catches typos, wrong lengths, and uppercase hex that would never match a computed key ID.
Checking the pod's own key IDs at startup stops a misconfigured pod from signing WAL entries that it and its peers would then reject.
Pods do not implicitly trust their loaded private keys without configuration, because after a rotation the retired keys are no longer mounted on any pod.
Listing every accepted key ID, active and retired alike, in one configured set keeps verification behavior explicit across rotations ([ADR 0012](../adr/0012-signing.md)).

A second configured list names revoked key IDs.
A signature by a revoked key counts only for a message that an endorsement lists (section 9).
A key ID belongs in one list or the other, never both.

- A pod MUST validate its configured revoked list at startup with the same format rule as the trusted list.
- A pod MUST refuse to start if a key ID appears in both lists.
  Because a pod's own key IDs must be trusted, a pod with a revoked own key also refuses to start.

## 7. Verification

Reading a WAL entry checks storage integrity first, cryptographic authenticity second, and key binding third.
Before invoking the verifier, the reader downloads the `SignedEntry` object named by `repos/<id>/manifest`, checks its byte size and SHA-384 digest against the `ObjectRef` ([Spec 4, Data formats](04-formats.md)), and decodes the `SignedEntry` envelope.
The reader then builds the signed message (`margit.v1.Entry`, `0x00`, `SignedEntry.entry`) and passes the message and `SignedEntry.signatures` to the verifier.

The verifier applies these rules to `SignedEntry.signatures`:

1. Skip any `Signature` whose `algorithm` is neither `ML-DSA-87` nor `ECDSA-P384-SHA384`.
   Skipping unrecognized algorithms allows a future release to add a new algorithm beside the current pair without breaking older readers.
1. Skip any `Signature` whose `key_id` is in neither the configured trusted list nor the configured revoked list.
1. For every remaining `Signature`, the verifier MUST confirm all conditions below, and MUST fail verification if any one of them does not hold:
   - A public key whose computed key ID equals `Signature.key_id` exists in `auth/signing-keys`.
   - That public key's algorithm matches `Signature.algorithm`.
   - `Signature.value` verifies over the signed message under that public key.
   - If `Signature.key_id` is revoked, the endorsement for that key ID and the reader's scope lists the SHA-384 of the signed message (section 9).
1. The verified signatures MUST cover both `ML-DSA-87` and `ECDSA-P384-SHA384` with at least one valid signature each.
   If either algorithm is missing, verification MUST fail.

Rule 3 requires every remaining signature to pass.
If an entry carries one valid trusted `ML-DSA-87` signature and one invalid trusted `ML-DSA-87` signature, verification fails rather than ignoring the broken one.

Verifiers cache the decoded `KeySet` and its object-store version to avoid fetching `auth/signing-keys` on every WAL read.
During a key rotation, another pod can publish a newly trusted key to `auth/signing-keys` after a verifier has already populated its cache.
If rule 3 encounters a trusted or revoked `key_id` that is not in the cached `KeySet`, the verifier MUST refresh `auth/signing-keys` before failing verification.
If the verifier holds a cached version, it issues a conditional GET with `If-None-Match` set to that version ([Spec 2, The object store contract](02-object-store.md)).
If the cache is empty, it issues an unconditional GET.
If the store returns a new body and version, the verifier decodes `KeySet` (failing on an unknown `schema_version`), updates its cache, and checks `key_id` again.
If the store returns not modified (HTTP 304) or not found, or if the refreshed set still lacks `key_id`, verification MUST fail.
Because key IDs that are neither trusted nor revoked are skipped in rule 2, a forged entry naming an unknown key ID never triggers a bucket request.

```mermaid
sequenceDiagram
    participant R as Reader
    participant V as Verifier
    participant S as Object Store

    R->>S: GET WAL entry
    S-->>R: SignedEntry bytes
    R->>R: Check size and SHA-384
    R->>V: Verify(signed message, signatures)
    V->>V: Skip unknown algorithms and untrusted key IDs
    alt Trusted key ID missing from cache
        V->>S: GET auth/signing-keys (If-None-Match cached version)
        alt New version returned
            S-->>V: 200 KeySet, new version
            V->>V: Decode KeySet and update cache
        else Not modified or not found
            S-->>V: 304 Not Modified or Not Found
        end
    end
    V->>V: Verify remaining signatures and check both algorithms
    V-->>R: Verified or failed
    R->>R: Decode Entry and check repo_id and seq
```

Only after the verifier returns success may the reader decode `SignedEntry.entry` into an `Entry` and perform the `repo_id` and `seq` key-binding checks specified in Section 3.
A reader MUST NOT act on any field of `Entry` before all checks in this section pass.

## 8. Rotation

Rotating signing keys replaces the active private keys without downtime and without invalidating older WAL entries.
Rotation takes two rollouts so every pod trusts the new key IDs before any pod starts signing with them.

1. Generate a new `ML-DSA-87` private key (32-byte FIPS 204 seed) and a new `ECDSA-P384-SHA384` private key.
   Compute the key ID (lowercase hex SHA-384 of the DER `SubjectPublicKeyInfo`) for each new public key.
1. Add both new key IDs to the configured trusted list alongside the current key IDs, and roll out every pod and any external verifier.
   Leave the mounted private keys unchanged during this rollout.
1. Replace the private keys in the mounted Secret with the new keys, and roll out every pod.
   At startup, each pod checks that its new key IDs are in its trusted list and publishes the new public keys to `auth/signing-keys` before signing any entry.
   A pod that adds a key then records it in a `SigningKeyAdded` audit event ([Spec 11, Audit log](11-audit-log.md)).
   Running peers that have not cached the updated key set refresh `auth/signing-keys` via conditional GET the first time they verify an entry signed with the new keys.
1. If the bucket has `auth/signer-keys`, sign that object again with the new keys, using the operator tool.
   The tool verifies the object with the trusted list first.
1. If the bucket has `auth/ssh-login-keys`, verify the registry and sign it again with the new trusted keys ([Spec 3, Bucket layout](03-bucket-layout.md#411-ssh-login-keys)).
   Run `margit-store ssh-login-keys sign` while the old and new key IDs are trusted.
1. Keep the old key IDs in the configured trusted list for as long as WAL entries signed by those keys remain in the bucket.
   Because no pod holds the old private keys anymore, the old keys remain verify-only while their public keys stay in `auth/signing-keys`.

Combining steps 2 and 3 into one rollout creates a window where a newly restarted pod signs entries with the new keys while older pods do not yet trust the new key IDs.
Those older pods reject the new entries until their rollout completes.

## 9. Revocation

Rotation retires a key that is still safe.
Revocation handles a key that isn't.
Whoever holds a compromised private key can sign any entry, with any time and any `seq`, so nothing inside a signed message can say whether it was signed before the compromise.
The manifest is unsigned, and an object's store timestamp can be set by some S3-compatible stores and is reset by copies and bucket migrations ([ADR 0031](../adr/0031-signing-key-revocation.md)).
Removing the key ID from the trusted list stops forgeries, and also fails every entry the key ever signed.

margit keeps the older messages by having a key that wasn't compromised vouch for them, once, after the fact.
An endorsement lists the SHA-384 digests of messages that a revoked key signed and that still count, for one revoked key ID and one scope.
Its object key is `auth/endorsements/<key-id>/<scope>`, and its format is `SignedEndorsement` ([Spec 4, Data formats](04-formats.md)).
The scope is the repository ID for WAL entries, `audit` for host-level audit events, and `endorsements` for endorsements signed by a key that was revoked later.

| Message | Scope |
| --- | --- |
| WAL entry of repository `<id>` | `<id>` |
| Audit event | `audit` |
| Endorsement | `endorsements` |

An endorsement is signed like any other message.
Its signed message is the 21 ASCII bytes `margit.v1.Endorsement`, one zero byte, and the exact bytes of `SignedEndorsement.endorsement`.

- A writer MUST write an endorsement with a create-only write, and MUST NOT overwrite it.
- A writer MUST sign an endorsement with trusted keys that are not revoked.
- An endorsement's digests MUST be the SHA-384 of the full signed message, domain prefix and zero byte included.
  The prefix makes the digest of an entry differ from the digest of an audit event with the same bytes.

A verifier that meets a signature by a revoked key reads the endorsement for that key ID and the scope of the message with a `GET`.
It verifies the endorsement by the rules of section 7, in the scope `endorsements`, before it trusts any digest in it.
A key that was revoked after it signed an endorsement therefore needs an endorsement of that endorsement, written by a key that is still trusted.

- A verifier MUST fail verification if the endorsement is missing, fails verification, has an unknown `schema_version`, or names a key ID or scope other than those in its object key.
- A verifier MUST fail verification if any signature on an endorsement is by the key ID the endorsement is for.
- A verifier MUST NOT follow a chain of endorsements, each needed to verify the one before it, longer than the number of key IDs in its revoked list, and MUST fail verification when it would.
- A verifier MAY cache an endorsement it has verified, because endorsements are immutable.
  It MUST NOT cache a missing endorsement, so that one written after the verifier started is found.

An operator revokes a compromised key pair in three steps.

1. Rotate the keys as section 8 describes, so no pod signs with the compromised keys.
   If the holder of the compromised keys could write to the bucket, don't sign `auth/signer-keys` again.
   Restore it from a copy whose digest you trust ([Spec 3, section 4.10](03-bucket-layout.md#410-signer-keys)).
   In that case, don't re-sign `auth/ssh-login-keys` either, even if its signatures verify.
   Keep SSH off pending recovery under [ADR 0135](../adr/0135-ssh-login-grants.md#persistence).
1. Run the operator tool against the bucket, with the pods' trusted and revoked lists, the compromised key IDs, and a cut-off time.
   The tool finds every message the pair signed: the WAL entries of every named repository, through the manifest and its checkpoints, the audit events, and the endorsements of earlier revocations.
   It reads each message's store `LastModified` with a LIST before it reads the message, and endorses the messages stored before the cut-off.
   It stops if a read returns another version than the LIST did, because the `LastModified` it would judge belongs to other bytes.
   It endorses exactly the bytes it verified.
   It verifies only the messages the pair signed, so messages an earlier revocation left unendorsed don't stop it.
   A message counts as the pair's only through a signature by the pair with an algorithm of section 2, because a verifier checks those and skips every other signature.
   It MUST stop at a `RegisterAutomaticVersion` in the log of a manifest whose `schema_version` is below `5`, whichever pair signed it, because that log is damaged ([Spec 4, Data formats](04-formats.md), section 4.13).
   It first reports what it would endorse and every later message, and writes only when the operator asks it to.
1. Move the compromised key IDs from the trusted list to the revoked list on every pod and verifier.
   Only then, if the holder could write to the bucket, stop all storage pods and [restore the SSH login registry](03-bucket-layout.md#4112-publishing-a-restore) with the updated lists.
   The restore verifies the independently retained signed audit events against these lists and the endorsements from step 2.

The tool judges every object already under `auth/endorsements/<key-id>/` for a compromised key ID as a reader will after step 3.
It reads each object as a reader does, with the pair revoked.
It keeps an object that verifies and lists exactly the digests it computed, so a run that stopped partway can run again.
A failed read stops the run.
It refuses to write while any other object is there, and the operator deletes that object by hand.
That is safe before step 3, because no verifier reads the endorsements of a key it still trusts.

A message that an honest pod signed with the compromised key after the cut-off gets no endorsement.
Its repository fails verification after step 3, and so does such an audit event.
The report lists these messages, so the operator can choose a later cut-off before writing.

Revocation protects every message written after its endorsements exist.
A message that the attacker wrote before then, and that the endorsements list, verifies.
This is the window between the compromise and the revocation, and no rule inside the bucket can close it.

## 10. Commits and tags

People sign commits and tags with their own SSH keys, on their own machines.
margit checks such a signature when a client asks and never stores the result ([ADR 0104](../adr/0104-ssh-commit-signatures.md)).
A result therefore changes when somebody registers or removes a key.
On a branch with signer pins, storage checks commit signatures again at admission, independently of these display results ([Spec 9, Authentication and authorization](09-auth.md), section 9.1).

### 10.1. States

| State | Meaning |
| --- | --- |
| `verified` | The signature is valid, and its key is registered to an account. |
| `unknown_key` | The signature is valid, but its key isn't registered or was removed. |
| `invalid` | The signature is malformed or doesn't match the object, or a signed tag names another tag than its ref. |
| `unsupported` | It isn't an SSH signature, or it has a form or an algorithm that margit doesn't check. |
| `unavailable` | The server couldn't read the registered keys or the whole object. |
| `none` | The object has no signature. |

`verified` says who holds the key.
It says nothing about the author, committer and tagger in the object, which anyone can set to any name.

- A server MUST NOT report `verified` on the ground of a name or an email address in the object.
- A server MUST report `unavailable` for a signed object when it can't read or trust the signer keys.

A suspended account keeps `verified`, because the answer would otherwise show who is suspended.

### 10.2. The signature

The signature is in OpenSSH's SSHSIG format, in the namespace `git`, with the hash `sha256` or `sha512`.
The accepted key types are those of [Spec 13, Storage API](13-storage-api.md#48-signer-keys), section 4.8.
An RSA key signs with `rsa-sha2-256` or `rsa-sha2-512`.
A signature by a hardware key without the touch flag is `invalid`.

- A verifier MUST refuse an envelope with another version than 1, another namespace, a `reserved` field that isn't empty, bytes after the last field, or more than 16 KiB.
- A verifier MUST accept a composite key's signature only if both halves verify.

### 10.3. What is signed

A verifier works on the exact bytes of the object.
git shows no error for some objects that somebody changed after they were signed, so margit is stricter than git.

For a commit, the signature is the value of the `gpgsig` header, and the signed text is the object without that header.

- A commit with more than one `gpgsig` header MUST be `invalid`.
- A commit with another header whose name starts with `gpgsig` MUST be `unsupported`.
  git leaves every such header out of the signed text, so anyone can add one to a signed commit.
  If the commit also has more than one `gpgsig` header, it is `invalid`.

For an annotated tag, the signature starts at the last line that begins an SSH, OpenPGP or X.509 signature, and the signed text is everything before it.
A lightweight tag is `none`, even if the commit that it names is signed.

- A tag object with a header whose name starts with `gpgsig` MUST be `unsupported`.
- A signed tag MUST be `invalid` unless the name in the object is the name of the ref after `refs/tags/`.
  git accepts a signed `v1` under the name `v2`.
- An object with anything after the end line of its signature MUST be `invalid`.

## 11. Not specified yet

- Signatures on attestations are not specified yet.
  They will use the same hybrid algorithm pair with their own domain prefix.
  Host-level audit events use the prefix `margit.v1.AuditEvent` ([Spec 11, Audit log](11-audit-log.md)).

## References

This specification relies on the BCP 14 requirement keywords, the FIPS 204 standard, the companion specifications in this series, and the signing architecture decision record.

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- National Institute of Standards and Technology, "Module-Lattice-Based Digital Signature Standard", FIPS 204.
- [Spec 1, Overview and terminology](01-overview.md).
- [Spec 2, The object store contract](02-object-store.md).
- [Spec 3, Bucket layout](03-bucket-layout.md).
- [Spec 4, Data formats](04-formats.md).
- [Spec 5, The write-ahead log and commit protocol](05-wal.md).
- [Spec 9, Authentication and authorization](09-auth.md).
- [Spec 11, Audit log](11-audit-log.md).
- [ADR 0012, Signing keys and signed WAL entries](../adr/0012-signing.md).
- [ADR 0031, Signing key revocation](../adr/0031-signing-key-revocation.md).
