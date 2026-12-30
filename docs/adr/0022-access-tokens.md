# 0022. Access tokens and revocation

- Status: accepted, the rejection of the `token` scheme in "Verifying", only for the three Gitea compatibility routes, superseded by [0131](0131-gitea-commit-statuses.md)
- Date: 2026-12-12
- Feature: OIDC login and access tokens (phase 1), [#15](https://github.com/KimNorgaard/margit/issues/15)

## Context

git and automation send a margit-issued access token as the Basic password or a Bearer header ([authentication](../architecture.md#authentication)).
Tokens are MACed with HMAC-SHA-384, record the algorithm and key ID, and are verified locally by every pod ([signing keys](../architecture.md#signing-keys)).
Every token has an ID, and revocation by ID or by subject before a time lives in `auth/revocations`.
[ADR 0021](0021-visibility-and-builtin-authorizer.md) fixed the scope syntax, and `margit-store serve` still passes `authn.Anonymous`.
This ADR covers the token format, keys, revocation and service-account tokens.
OIDC login, which issues tokens to humans, is the next ADR.

## Decision

### Format

```proto
// token.proto
message AccessToken {
  uint32 schema_version = 1;                // 1
  string id = 2;                            // ULID, whose time is the issue time
  string subject = 3;
  repeated string groups = 4;
  repeated string scopes = 5;
  google.protobuf.Timestamp expires_at = 6;
}

message SignedToken {
  bytes token = 1;     // encoded AccessToken
  Signature mac = 2;   // the Signature from wal.proto
}
```

- A token is `mgt_` followed by the unpadded base64url encoding of a `SignedToken`.
  The prefix lets secret scanners find leaked tokens.
- The MAC is HMAC-SHA-384 over the bytes `margit.v1.AccessToken`, a zero byte, and `token`, as ADR 0012 prefixes signed data.
  `algorithm` is `HMAC-SHA-384`.
- The ULID's time is the token's issue time, so the token holds no second copy of it.
  `expires_at` is that millisecond time plus the lifetime, so a 366-day token is exactly 366 days long.
- Every token expires, at most 366 days after it was issued.
- Issuing refuses a token whose encoding is over 4 KiB, and verifying refuses a longer string before decoding it.
  That keeps a token, in a Basic header, inside the 8 KB header limit of common proxies.

### Keys

- `-token-key-dir` names a directory, a mounted Kubernetes Secret.
  Each entry whose name doesn't start with `.` is one HMAC key, used as raw bytes.
  Symbolic links are followed, because kubelet mounts each Secret key as a link into a `..data` directory.
- A key is 32 to 128 bytes.
  `head -c 48 /dev/urandom` makes one.
- A key ID is the lowercase hex SHA-384 of the bytes `margit.v1.TokenKeyID`, a zero byte, and the key, so it is computed, as in ADR 0012.
  HMAC hashes a key longer than its 128-byte block with SHA-384 and uses the hash as the key.
  Without the prefix, the key ID of such a key would be the MAC key itself.
- Every key in the directory verifies tokens.
  The Secret is the trust list, because only an operator can change it.
- The issuing command names its key with `-key-id`.
- Rotation:
  1. Add the new key to the Secret and roll out.
  1. Issue new tokens with it.
  1. Remove the old key once every token it signed has expired or been reissued, at most 366 days later.
- `serve` refuses to start when the directory holds no key, a key outside 32 to 128 bytes, or an entry that doesn't resolve to a regular file.

### Verifying

New package `internal/authn/token`, an `authn.Authenticator`:

| Request | Result |
|---|---|
| No `Authorization` header | Anonymous principal |
| `Bearer <token>`, or `Basic` with the token as the password | Principal from the token, if every check passes |
| Anything else, or any failed check | `authn.ErrUnauthenticated` |

- A request with more than one `Authorization` header, an empty one, or one over 8 KiB fails before any decoding.
- Checks, in order:
  the prefix and length, the encoding, the algorithm, a key ID from the directory, the MAC with `hmac.Equal`, `schema_version` 1, an `id` in canonical ULID form, a non-empty `subject`, `expires_at` after now, an issue time no later than one minute from now, a lifetime of at most 366 days, and no revocation.
- The Basic user name is ignored.
The principal gets the token's subject, groups, scopes and ID.

### Revocation

```proto
// revocations.proto
message Revocations {
  uint32 schema_version = 1;              // 1
  bytes writer_token = 2;                 // 16 random bytes, new on every write
  repeated string token_ids = 3;
  repeated SubjectRevocation subjects = 4;
}

message SubjectRevocation {
  string subject = 1;
  google.protobuf.Timestamp before = 2;   // tokens issued before this are revoked
}
```

- `auth/revocations` is a contended object.
  It is created create-only and changed by CAS with read-back, as `signing.Publish` changes the key set, and never deleted.
- A writer only adds.
  A token ID goes in once.
  A subject revocation's `before` only moves forward, to the later of the stored and the new time.
  A read-back finds the work done when the stored `before` is at least the new one.
- `serve` creates it at startup if it is missing, before it opens the listener.
- Each pod caches it.
  A request that needs it after the copy is 10 seconds old revalidates it with a conditional GET first.
  If the GET fails, or the object is missing, the request fails with 500.
- A writer drops a token ID whose ULID time is more than 367 days ago, and a subject revocation whose `before` is.
  Every token they cover has expired by then.
- `Decode` refuses a `schema_version` of 0 or above 1, so a pod refuses every token rather than ignore revocations it can't read.

### Commands

| Command | Does |
|---|---|
| `margit-store token issue -token-key-dir D -key-id K -name N -scope S... -ttl T` | Prints a service-account token to stdout and its ID to stderr |
| `margit-store token revoke <store flags> -id ID` | Revokes one token |
| `margit-store token revoke <store flags> -subject S` | Revokes every token of `S` issued before one minute from now |

- A service account's subject is `serviceaccount:<name>`, where the name follows the organization name rule.
  Human subjects from #15's OIDC ADR use another prefix, so the two never collide.
- `revoke -subject` sets `before` one minute ahead, because verifying accepts an issue time up to one minute in the future.
  A token from a host whose clock runs ahead is revoked too.
  So is a replacement issued within that minute, and `revoke` prints the time after which new tokens for the subject are valid.
- `revoke -id` refuses an ID that isn't a canonical ULID, so a lowercase copy never misses the token.
  An ID more than 367 days old belongs to an expired token, so `revoke` writes nothing for it, and a read-back counts such an ID as done.
- `issue` refuses a scope that doesn't parse under ADR 0021, and a `-ttl` over 366 days.
  It doesn't touch the store.
- `revoke` takes the store flags from ADR 0014.

`serve` passes the token authenticator in place of `authn.Anonymous`.

## Alternatives

- **JWT with HS384.**
  JWT libraries have had algorithm-confusion bugs, and the header names the algorithm before the MAC is checked.
  The format here has one algorithm and no header to trust.
- **Key IDs from file names.**
  A name can be attached to a different key.
- **Tokens that never expire.**
  Their revocations could never be pruned, and a leaked one stays valid until someone notices.
- **Revalidate on every request.**
  One more bucket request per authenticated git request.
- **Trust the cached copy when the store is unreachable.**
  A revoked token would keep working for as long as the store is down.
- **Issue service-account tokens through an HTTP endpoint.**
  It needs authorization for an admin action, which the Storage API (#29) defines.
  The command runs where the Secret is mounted.
- **Record each token's expiry next to its revoked ID.**
  The ULID already gives the issue time, and the lifetime is capped.
- **An `issued_at` field next to the ULID.**
  Two copies of the issue time can disagree, and pruning by the ULID would drop a revocation that verifying still needs.

## Consequences

- New formats: `AccessToken`, `SignedToken` and `Revocations`, each schema version 1, and the object `auth/revocations`.
  Nothing breaks, because no tokens exist yet.
- `serve` gets the required flag `-token-key-dir`, and a deployment must mount a token key Secret.
- A deployed server accepts service-account tokens, so automation can clone, fetch and push with scopes.
- Host audit events for issuing and revoking come with the audit log (#23).
- `docs/architecture.md` changes in the implementation:
  the token format and keys under authentication, `auth/revocations` in the bucket layout, and among the contended objects and the formats with a schema version.
- Tests:
    - Each verification check fails on a token built to break it: a flipped MAC byte, an unknown key ID, a wrong algorithm, schema version 2, an expired token, a lifetime over 366 days, an issue time over a minute ahead, a lowercase ID, a revoked ID, a revoked subject, a string over 4 KiB, and a missing prefix.
    - Two `Authorization` headers, an empty one and a Basic header over 8 KiB fail.
    - A key over 128 bytes is refused, and a key ID differs from the key's plain SHA-384.
    - Keys load from a directory laid out as kubelet mounts a Secret, with `..data` and links.
    - A subject revocation never moves `before` back when two writers race.
    - A token issued with `-ttl 8784h` verifies, and `revoke -id` of an ID older than 367 days writes nothing and succeeds.
    - A token that passes gives the principal its subject, scopes and ID, through Bearer and through Basic.
    - A token signed with a key that later moves to verify-only still verifies, and fails once its key is removed.
    - A revocation reaches a pod within 10 seconds, read with a conditional GET, and an unreachable store gives 500.
    - `revoke` against the fake with dropped replies and 412s ends with the revocation once, keeps unknown fields, and prunes old entries.
    - `serve` exits 2 without `-token-key-dir` and 1 for a key under 32 bytes.
    - Under `e2e`, a token with `acme/*:write` clones and pushes a private repository, and the same token after `revoke` gets 401.
    - Fuzz tests for the token decoder and `Revocations` `Decode`.
