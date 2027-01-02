# 9. Authentication and authorization

- Status: draft
- Updated: 2027-01-02

## Abstract

This document specifies how margit identifies callers, issues and verifies access tokens, revokes credentials, integrates with an OpenID Connect identity provider, keeps browser sessions for the web UI, authorizes Git over HTTP and SSH, and runs push admission.
Every caller resolves to an anonymous or named principal whose scopes control read and write access to repositories.
Access tokens are self-contained, HMAC-authenticated protobuf messages checked against one shared revocation object in the bucket, so stateless pods verify requests without a database.
Every failure path fails closed, and HTTP responses never reveal whether an unauthorized repository exists, with the one exception that [Spec 13, Storage API](13-storage-api.md), section 16, describes.

## 1. Introduction

A deployment serves repositories over HTTP ([Spec 8, Git over HTTP](08-git-http.md)) and optionally SSH ([Spec 15, Git over SSH](15-git-ssh.md)).
Authentication answers who is making a request, and authorization decides whether that caller may read or write a repository.
Pods check HTTP tokens with a shared symmetric key set and SSH grants against a signed registry.
Both use the same revocation and account checks for human credentials.

Five trust boundaries separate the participants in this protocol.

- The client is untrusted.
  It sends Git commands and calls authentication endpoints, and its tokens, headers, and cookies can be forged, stale, or stolen.
- A pod is a stateless server process that holds the token-key directory, the browser OIDC client secret when OIDC is enabled, the forge's session secrets when browser sessions are enabled, the forge's secrets for the active accounts routes when the operator opens them, and the group-to-scope map.
  Pods serving SSH also hold the shared SSH host key.
  Any pod can verify any access token, complete any browser login callback and serve any browser session without session affinity.
- The forge is a separate, stateless process that serves the web UI.
  It holds an OIDC client secret, a session secret for storage and two cookie keys of its own, and has no access to the bucket or the token keys.
- The bucket holds durable repository manifests (including repository visibility), the `auth/revocations` object, and browser session records and logout markers.
  Write access to the bucket is equivalent to administrative control over revocations and visibility, as detailed in Section 11.
- The identity provider (IdP) is an external OpenID Connect provider trusted to authenticate human users and sign ID tokens for configured client IDs and algorithms.
  Pods contact the IdP over HTTPS with a 10-second timeout and follow no redirects.

This document defines principals, access tokens, token keys, revocations, OIDC token exchange and browser login, browser sessions, visibility and scope-based authorization, push admission, and HTTP status behavior.
Capabilities not yet built, including organization membership and an OpenFGA authorizer, are listed in Section 12.

## 2. Requirements language

This specification series uses standard normative keywords to separate mandatory rules from explanatory prose.
The key words "MUST", "MUST NOT", "REQUIRED", "SHALL", "SHALL NOT", "SHOULD", "SHOULD NOT", "RECOMMENDED", "NOT RECOMMENDED", "MAY", and "OPTIONAL" in this document are to be interpreted as described in BCP 14 (RFC 2119, RFC 8174) when, and only when, they appear in all capitals, as shown here.

## 3. Principals

Every authenticated or unauthenticated request resolves to a principal, except on six routes of the Storage API.
The cancellation of a merge, the two reads of merge receipts, the request for a merge ticket, the question about moved versions and the registration of an automatic version take only the forge's own credential and refuse any `Authorization` header ([Spec 13, Storage API](13-storage-api.md), sections 4.5.2, 4.5.3, 4.7, 4.7.1 and 4.7.2).
A forge credential is not a principal and has no scopes.
Separating principal resolution from authorization lets the authorizer and push admission inspect one uniform structure regardless of whether a credential came from an offline service-account token or an OIDC login.

A principal has four fields, serialized inside push admission requests (Section 9) as the `Principal` protobuf message.

```protobuf
message Principal {
  string subject = 1;
  repeated string groups = 2;
  repeated string scopes = 3;
  string token_id = 4;
}
```

| Field | Meaning |
| --- | --- |
| `subject` | Caller identity string. An empty `subject` denotes the anonymous principal. |
| `groups` | Group names associated with the caller. |
| `scopes` | Permission scopes carried by the caller's token or SSH grant (Section 8.2). |
| `token_id` | Canonical ULID of the caller's access token or SSH grant, empty for anonymous. |

The following rules for missing or invalid credentials apply to HTTP.
A request that carries no credentials resolves to the anonymous principal.
A request that carries credentials that fail verification MUST NOT be downgraded to anonymous and MUST be rejected with HTTP 401.
Silent fallback to anonymous would let an expired or misconfigured token succeed on a public repository and hide broken automation from its operator.

When an access token passes verification, the pod populates the principal's `subject`, `groups`, `scopes`, and `token_id` directly from the token's `subject`, `groups`, `scopes`, and `id` fields.
Named subjects carry a namespace prefix so identities from distinct sources cannot collide.

- Service accounts use `serviceaccount:<name>`, where `<name>` MUST match the organization-name rule `^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$`.
  Service-account tokens carry no groups.
- Humans authenticated through OIDC use `oidc-<issuer-key>:<sub>`, where `<sub>` is the ID token's `sub` claim copied verbatim.
  `<issuer-key>` is the first 16 bytes of the SHA-256 digest of the configured issuer URL, exactly as configured, written as 32 lowercase hexadecimal characters.
  A `sub` is unique only within its issuer (OpenID Connect Core 1.0, Section 2), so without the issuer key a person at a new identity provider whose `sub` equals one at the old provider would inherit that subject's revocations.
  Changing the configured issuer URL, even by adding a trailing `/`, gives every human a new subject.

Earlier versions gave humans the subject `oidc:<sub>`, which does not name the issuer.
Pods no longer issue tokens with that prefix and refuse any token that carries it (Section 4.3).

The prefix `forge:` belongs to no principal.
It is reserved for the `actor` of a WAL entry that cancels a merge or registers an automatic version, which a forge requests with its own credential and no caller's token ([Spec 4, Data formats](04-formats.md), sections 4.11 and 4.13, and [Spec 11, Audit log](11-audit-log.md), section 2).
If a principal could have such a subject, its actions would look like those of a forge in the log ([ADR 0101](../adr/0101-forge-cancellation-actor.md), [ADR 0112](../adr/0112-automatic-pull-request-versions.md#formats)).
An issuer MUST NOT sign a token or create a browser session for a subject that starts with `forge:`.
A verifier MUST reject a token or a session whose subject starts with `forge:`.
The comparison is on exact bytes at the start of the subject, so `serviceaccount:forge` and a human whose `<sub>` starts with `forge:` are not affected.

Groups grant no permissions in the built-in authorizer.
They are carried on the principal and passed to admission for future authorization models.

The [account directory](03-bucket-layout.md#44-account-directory) stores permanent bindings independently of credentials.
The directory operations do not issue tokens or sessions.
A lookup by principal subject MUST match the issuer key against the directory's issuer before it looks for the `<sub>`, because two issuers can give the same `sub` to different people.
A human of any other issuer has no account.
The Storage API returns the caller's own account ID ([Spec 13, Storage API](13-storage-api.md), section 4.1).
Whether a sign-in binds a person without an account depends on the pod's settings (Section 7.8).

## 4. Access tokens

An access token is a bearer credential signed with a symmetric MAC from the deployment's token-key directory.
Using a self-contained protobuf message authenticated with HMAC-SHA-384 (RFC 2104) lets every pod verify requests in memory without a round trip per request to a central session store.

### 4.1. Wire format and encoding

A token consists of an `AccessToken` payload wrapped inside a `SignedToken` envelope.
The `Signature` message is the same message defined in [Spec 4, Data formats](04-formats.md) and [Spec 7, Signatures](07-signatures.md), carrying `algorithm` (field 1), `key_id` (field 2), and `value` (field 3).

```protobuf
message AccessToken {
  uint32 schema_version = 1;
  string id = 2;
  string subject = 3;
  repeated string groups = 4;
  repeated string scopes = 5;
  google.protobuf.Timestamp expires_at = 6;
}

message SignedToken {
  bytes token = 1;
  Signature mac = 2;
}
```

| Field | Rule |
| --- | --- |
| `AccessToken.schema_version` | MUST be `1`. |
| `AccessToken.id` | Canonical 26-character ULID using uppercase Crockford base32 (`0123456789ABCDEFGHJKMNPQRSTVWXYZ`), first character at most `7`, holding a 48-bit Unix millisecond timestamp followed by 80 random bits. Its millisecond timestamp is the token's issue time. A session token has its session's ID, so its issue time is the start of the session. |
| `AccessToken.subject` | Non-empty principal subject. Issuers MUST refuse an empty subject. |
| `AccessToken.groups` | Group names carried on the principal. |
| `AccessToken.scopes` | Permission scopes granted to the principal. |
| `AccessToken.expires_at` | Expiration time, set at issuance to the ULID millisecond issue time plus the token lifetime. For a session token it counts from the exchange, as described below. |
| `SignedToken.token` | Serialized `AccessToken` bytes. |
| `SignedToken.mac.algorithm` | MUST be `"HMAC-SHA-384"`. |
| `SignedToken.mac.key_id` | 96-character lowercase hexadecimal key ID of the issuing token key (Section 5). |
| `SignedToken.mac.value` | 48-byte HMAC-SHA-384 tag. |

The MAC is computed with the raw bytes of the issuing key over `"margit.v1.AccessToken" || 0x00 || SignedToken.token`.
Prefixing the MAC input with a domain label and a zero byte prevents a signed payload from another protocol using the same key set, such as a browser login cookie (Section 7.4) or a session record (Section 7.6), from verifying as an access token.
The verifier accepts only `HMAC-SHA-384`, and there is no unauthenticated header selecting an algorithm before the MAC is checked.

The wire representation of a token is the literal prefix `mgt_` followed by the unpadded base64url encoding (RFC 4648 Section 5) of the serialized `SignedToken`.
Decoders MUST enforce strict base64url decoding and refuse padding characters or non-zero trailing bits.
The complete token string, including `mgt_`, MUST NOT exceed 4096 bytes.
Issuers MUST refuse to produce a longer token, and verifiers MUST reject strings longer than 4096 bytes before decoding.

Token lifetimes MUST be strictly greater than zero and at most 366 days (8784 hours).
Service-account tokens are issued by an operator tool from a token-key directory and key ID.
The tool validates the service-account name, every scope string (Section 8.2), and the lifetime.
It then writes a `TokenIssued` audit event to the bucket, signed with the pods' signing keys, and prints the token and its token ID only after that write succeeds ([Spec 11, Audit log](11-audit-log.md)).
The tool therefore needs the bucket and the signing private keys, and an operator runs it in a storage pod, which holds both.
Human access tokens from the two flows in sections 7.3 and 7.4 live for 8 hours (28800 seconds).

A browser session (Section 7.6) lasts 8 hours from the time in its ULID, without refresh.
Each session token carries the same ID and subject and expires at the earlier of session expiry and five minutes from issuance, the latter rounded down to a whole second.
When it creates the session, the issuer maps each repository scope to `:read` on the same target, including wildcards, sorts and deduplicates the result and omits groups and `host:admin`.
An issuer MUST refuse to create a session from a scope with the action `check` or `status`, because only service accounts can report results.
A session created with write also records which of those targets had `write` or `admin` ([Spec 4, Data formats](04-formats.md), section 5.8), but its tokens stay read-only and don't carry that list.
Before issuing a session token a pod MUST verify the record and secret digest, check token and subject revocations and read the logout marker by an uncached GET.
The digest is SHA-256 of the 32 random bytes held in the session cookie.
When the account check of Section 6.3 is on, it runs after the revocations and before the marker.
Only a definitive missing marker permits issuance for a live session.
The marker stops exchanges begun after logout, including on pods with warm revocation caches.
An overlapping exchange can finish, and a token already issued still works until expiry or revocation.
The write access route makes the same checks before it decides whether the session's person may write to a repository ([Spec 13, Storage API](13-storage-api.md), section 14.1), and it issues no token.

### 4.2. HTTP credentials

Git clients carry access tokens in the HTTP `Authorization` header on Smart HTTP endpoints ([Spec 8, Git over HTTP](08-git-http.md)).
Supporting both Bearer and Basic allows standard Git credential helpers, which send a user name and password under HTTP Basic, to authenticate without custom plugins.

A pod parses `Authorization` as follows.

1. If no `Authorization` header is present, the caller is anonymous.
1. If more than one `Authorization` header is present, or if the header value exceeds 8192 bytes, the pod MUST reject the request with HTTP 401.
1. If the header begins with the `Bearer` scheme (RFC 6750), compared case-insensitively, the pod splits the header at the first space character and takes everything after that space as the token string.
   Extra spaces after the first become part of the token string and fail the `mgt_` prefix check.
1. On the three Gitea routes alone ([Spec 13, Storage API](13-storage-api.md#410-gitea-commit-statuses)), the pod treats the `token` scheme, compared case-insensitively, as `Bearer`.
1. Otherwise, if the header uses HTTP Basic authentication (RFC 7617), with the `Basic` scheme compared case-insensitively and standard padded base64 of `user:password` (the colon is required), the pod takes the password as the token string and ignores the user name.
1. Any other `Authorization` header value, including an empty header, MUST fail with HTTP 401.

### 4.3. Verification order and clock skew

A verifier MUST execute the checks below in order and MUST verify the MAC before decoding `AccessToken`.
Checking the MAC first stops untrusted or malformed protobuf bytes from reaching the payload parser.

1. Reject as invalid if the token string exceeds 4096 bytes, lacks the `mgt_` prefix, or contains CR or LF anywhere.
1. Decode the bytes after `mgt_` using strict unpadded base64url, and reject as invalid on error.
1. Decode `SignedToken`, and reject as invalid on error.
1. Reject as invalid if `mac.algorithm` is not `"HMAC-SHA-384"`.
1. Look up `mac.key_id` in the pod's loaded token keys, and reject as invalid if the key ID is not present.
1. Recompute HMAC-SHA-384 over `"margit.v1.AccessToken" || 0x00 || SignedToken.token`, compare against `mac.value` in constant time, and reject as invalid on mismatch.
1. Decode `SignedToken.token` as `AccessToken`, and reject as invalid on error.
1. Reject as invalid if `schema_version` is not `1`.
1. Reject as invalid if `id` is not a canonical ULID or `subject` is empty.
1. Reject as invalid if the current time is greater than or equal to `expires_at`.
   A missing `expires_at` decodes as the Unix epoch (1970-01-01T00:00:00Z) and is rejected as expired.
1. Reject as invalid if the token's ULID issue time is strictly greater than the current time plus 1 minute.
1. Reject as invalid if `expires_at` minus the token's ULID issue time exceeds 366 days (8784 hours).
1. Reject as invalid if `subject` starts with `forge:` (Section 3) or `oidc:`.
   A token with an `oidc:` subject came from a pod that did not put the issuer in human subjects, and its holder logs in again.
1. Check the token against the pod's revocation cache (Section 6).
   If the token is revoked, reject it as invalid.
   If the revocation list cannot be read or carries an unknown schema version, return an internal authentication error (HTTP 500) rather than HTTP 401.
1. If the account check is on and `subject` names a human, check the account (Section 6.3).
   If the check refuses the token, reject it as invalid.
   If the check can't decide, return an internal authentication error (HTTP 500).

Allowing up to 1 minute of forward skew on the ULID issue time tolerates minor clock differences between an issuing host and a verifying pod without rejecting newly minted tokens.
Expiration in step 10 has no skew leeway.

Every invalid outcome in steps 1 through 15 produces HTTP 401 on Smart HTTP endpoints without telling the caller which step failed.
The verifier does not validate scope syntax on the decoded `AccessToken`.
Scope syntax is validated when tokens are issued and when the OIDC scope map is loaded, and any unparseable scope string grants nothing during authorization.

## 5. Token keys

Token keys are raw symmetric secrets shared across all pods in a deployment.
Each pod loads its keys from a required token-key directory at startup, and that directory is the complete trust list for access tokens, browser session records and storage's browser login cookies.

Every entry in the token-key directory whose name does not start with `.` is read as one key.
Symlinks are followed, and every resolved target MUST be a regular file.
Each key MUST be between 32 and 128 bytes long inclusive.
The 128-byte upper bound keeps every key within one SHA-384 block, so HMAC-SHA-384 uses the raw key directly and never replaces it with its hash.

Each key's identifier is derived from its raw bytes as the lowercase hexadecimal SHA-384 digest of `"margit.v1.TokenKeyID" || 0x00 || key`, which is 96 hex characters long.
Deriving the key ID from the key material prevents two distinct keys from colliding under one identifier.

A pod MUST refuse to start if the token-key directory is unreadable, holds no keys, or contains any invalid key.
Every key in the directory verifies tokens, session records and login cookies.
Issuance uses one explicitly named key ID.
The offline token-issuing tool takes the target key ID from its configuration, and a pod with OIDC enabled MUST be configured with an issuing key ID that exists in its token-key directory to sign human access tokens, browser session records and browser login cookies.
A pod without OIDC MAY be configured with an issuing key ID too, so a host admin can issue service-account tokens through the Storage API ([Spec 13, Storage API](13-storage-api.md), section 11).
A pod MUST refuse to start if its issuing key ID isn't in its token-key directory.

Keys rotate without downtime by keeping verification keys separate from the active issuing key.
Operators first add the new key file to the directory and roll out the pods so every pod verifies it, then switch issuance to the new key ID, and finally remove the old key file once all tokens issued under it have expired (at most 366 days for service-account tokens, or 8 hours for human tokens and browser sessions).
This rotation order is operational procedure and is not enforced by pods.

## 6. Revocations

A pod verifies a self-contained token without reading any record of it, so there is nothing to delete that would invalidate one.
That includes the tokens of a browser session, which outlive its logout by up to five minutes.
Instead, margit stores revocations in a single contended bucket object at `auth/revocations` ([Spec 3, Bucket layout](03-bucket-layout.md)).

### 6.1. Format and writes

The `auth/revocations` object contains a serialized `Revocations` protobuf message.

```protobuf
message Revocations {
  uint32 schema_version = 1;
  bytes writer_token = 2;
  repeated string token_ids = 3;
  repeated SubjectRevocation subjects = 4;
}

message SubjectRevocation {
  string subject = 1;
  google.protobuf.Timestamp before = 2;
}
```

| Field | Rule |
| --- | --- |
| `schema_version` | MUST be `1`. Readers MUST refuse any other value. |
| `writer_token` | 16 random bytes regenerated on every write so repeated payloads yield a distinct object-store version ([Spec 1, Overview and terminology](01-overview.md)). |
| `token_ids` | List of revoked token ULIDs. |
| `subjects` | List of per-subject cutoffs revoking all tokens of `subject` issued strictly before `before`. |

`auth/revocations` is a contended object ([Spec 3, Bucket layout](03-bucket-layout.md), Section 4.2).
Writers MUST create it with a create-only write when missing, MUST update it with compare-and-swap against the version read, MUST preserve unknown protobuf fields across rewrites, and MUST NOT delete it.
Before opening its network listener, every pod checks that `auth/revocations` exists and creates an empty `Revocations` object with a create-only write if it is missing.
If the object already exists, startup performs no write.
If `auth/revocations` exists but carries an unknown `schema_version`, or cannot be read or created within the startup deadline, the pod MUST refuse to start.

To apply a revocation, a writer reads `auth/revocations`, applies an idempotent change, prunes expired entries, sets a fresh 16-byte `writer_token`, and writes with `If-Match` (or create-only if missing).
If the change produces no modification on an existing object, the writer skips the PUT.
If a read returns an unknown `schema_version`, the writer stops retrying immediately.
On any other error, including precondition failure (412) or an unknown outcome, the writer re-reads the object and retries with backoff until its deadline ends.
Re-reading after a 412 or unknown outcome discovers a write whose reply was lost, and because both revocation operations are idempotent, the subsequent check observes a no-op and succeeds.

Two revocation modes exist, and an operator invokes one or the other per run.
The revocation tool writes a `TokenRevoked` audit event before it changes `auth/revocations`, and revokes nothing if that write fails ([Spec 11, Audit log](11-audit-log.md)).
Like the issuing tool, it needs the signing private keys.

- Revoking by token ID requires a canonical ULID.
  If the ULID's timestamp is more than 367 days old, the token has already passed the maximum lifetime plus clock margin and nothing is written.
  Otherwise, the ID is appended to `token_ids` if not already present.
- Revoking by subject requires a non-empty subject string and a `before` timestamp.
  If `before` is more than 367 days ago, nothing is written.
  If one or more entries exist for the subject, the writer compares against and updates the first of them, and `before` moves only forward.
  When that entry's stored `before` is greater than or equal to the new `before`, no write occurs, and otherwise it is updated to the new timestamp.
  When the subject has no entry, a new `SubjectRevocation` is appended.

Both modes cover browser sessions.
A session and its tokens share an ID and an issue time, so a revocation of that ID, or of the subject, ends the session and refuses the tokens it has already issued.
Logout writes a marker instead (Section 7.6) and never touches `auth/revocations`, where each ID would stay for 367 days.

The revocation tool accepts a subject only in one of three shapes, and refuses anything else as a usage error.

- `serviceaccount:<name>`, where `<name>` matches the organization-name rule (Section 3).
- `oidc-<issuer-key>:<sub>`, where `<issuer-key>` is 32 lowercase hexadecimal characters and `<sub>` is non-empty.
- `oidc:<sub>`, where `<sub>` is non-empty.

The tool checks the shape only.
A wrong `sub`, or another deployment's issuer key, still writes a revocation, and that revocation matches nothing.
The tool accepts `oidc:<sub>` because, during a rollout or after a rollback, pods of an earlier version still issue tokens with that subject and check logins against it.
Revoking a human in that window means revoking both `oidc-<issuer-key>:<sub>` and `oidc:<sub>`.

When an operator revokes a subject through the revocation tool, the tool sets `before` to the current time plus 1 minute, rounded up to the next whole second, and reports the RFC 3339 UTC timestamp after which tokens of that subject remain valid.
Adding 1 minute covers tokens minted by an issuer whose clock runs up to 1 minute ahead of the revocation host, matching the forward clock skew permitted during verification, and rounding up to the next whole second avoids moving the cutoff earlier when formatted at whole-second precision.

On every write, the writer prunes `token_ids` entries whose canonical ULID timestamp is more than 367 days old and `subjects` entries whose `before` timestamp is more than 367 days ago.
Strings in `token_ids` that are not valid ULIDs are kept rather than dropped.
The 367-day window equals the 366-day maximum token lifetime plus 1 day of margin for clock differences between writers.

### 6.2. Pod cache and revalidation

Reading `auth/revocations` from the bucket on every request would add object-store latency to every Git fetch and push.
Each pod instead keeps one in-memory cache shared by access token authentication, OIDC ID token verification, session exchanges and SSH grant checks.

Anonymous requests never touch the revocation cache.
The pod consults the cache during OIDC ID token verification, after an access token or session record passes its MAC and claim checks, or after it verifies an SSH grant (Section 6.6).
On first use, the pod issues an unconditional GET of `auth/revocations`.
Once the cached copy's age reaches 10 seconds or more, the next request that needs it revalidates with a conditional GET carrying `If-None-Match` set to the cached object version.
A not-modified response retains the cached copy and resets its age.

Concurrent requests are serialized during revalidation, so a pod issues at most one GET per 10 seconds while reads succeed.
After a failed read, each subsequent request retries the GET.
If the GET fails, if `auth/revocations` is missing, or if its `schema_version` is not `1`, the pod refuses the request and does not reset the cache age, so the next request retries.
On HTTP it returns 500 (503 on the session routes).
A revocation written to the bucket therefore reaches every pod within 10 seconds plus one GET.

A token matches the cached revocation list if its `id` is present in `token_ids`, or if its `subject` has an entry in `subjects` and its ULID issue time is strictly less than `before`.
If `subjects` contains multiple entries for the same `subject`, the latest `before` applies.

### 6.3. Account check

A subject revocation is a cutoff in time, so a person whose tokens were revoked can sign in and get new ones.
Suspending a person needs a check that keeps refusing them, whatever credential they bring ([ADR 0083](../adr/0083-account-suspension.md)).
The account check is that step.
SSH grants require the account check (Section 6.6).
On HTTP it is optional, and off unless the pod has an account directory (Section 7.8).

When it is on, a pod runs the check for each access token and each session exchange that has passed the revocation check, if the subject names a human (Section 3).
The check gets the exact subject, issuer key included, and the credential's issue time.
A session and its tokens count from the start of the session, so an exchange never makes an old session look new.
The following rules apply to HTTP.

- When the check refuses a credential, a pod MUST answer as for a revoked one, with HTTP 401.
- When the check can't decide, a pod MUST fail the request with HTTP 500, or 503 on the session routes, and MUST NOT accept the credential.
  A 401 would make the forge drop a session that may still be good.
- A pod MUST NOT run the check for a service account or an anonymous request, so automation and public reads keep working when account state is unavailable.
- A pod MUST NOT run the check when it ends a session, so a suspended person can still log out.

### 6.4. Deciding from the account directory

The account directory says which account a person has and whether it is suspended ([Spec 4, Data formats](04-formats.md), section 5.9.5).
It can take 8 MiB, so a pod doesn't read it for every request.
It keeps one copy in memory, and all account checks on the pod share it.

| Credential | Decision |
| --- | --- |
| The issuer key is not that of the directory's issuer | Refused |
| The `<sub>` has no binding | Accepted, until the credential expires |
| The account is suspended | Refused |
| The credential was issued before the account's `not_before` | Refused |
| Any other credential of a bound account | Accepted |

Suspension belongs to an account, so a person without one can't be suspended.

A copy goes out of date the moment another pod changes the directory, and nothing tells the pod.
The age of the copy is therefore the only bound on how long a suspended person keeps access.
It counts from the start of the read, because a change can commit while the read runs.

- A pod MUST NOT decide from a copy once 10 seconds have passed since its read began, on its monotonic clock or on its wall clock.
  The monotonic clock on Linux stops while a virtual machine is suspended, and the wall clock can step back.
  Once a pod has found a copy or a running read too old on either clock, it stays too old, whatever the clocks say later.
- A pod MUST NOT decide from a directory that it could not verify and confirm in the recovery archive ([Spec 3, Bucket layout](03-bucket-layout.md), section 4.5).
  Once any operation on the pod finds a record missing or different, the check fails until the pod restarts, even if it holds a recent copy.
- A pod MUST NOT decide from a version 1 directory, because it can't record a suspension and would let everyone through.
- A pod MUST NOT decide from a generation below the highest one that any of its reads or writes has confirmed or found in the recovery archive, because the older one can lack a suspension.
  If its copy is older than that, it reads the directory again.
  [Spec 3, Bucket layout](03-bucket-layout.md), section 4.4, says when a pod looks in the archive for a later generation.
- The check MUST NOT create an account or a binding.

When any of these rules leaves no copy to use, the check can't decide (Section 6.3).
A suspension therefore takes effect on every pod within 10 seconds of its commit.
A request that passed the check before then can finish, a push included.

When the check accepts the credential of a bound person, it also returns the account ID from the copy it decided on.
The pod signs that ID into the WAL entries that the request causes ([Spec 4, Data formats](04-formats.md), section 4.2).
Authorization and admission don't get it.

When the copy is too old, the next check starts a read, and the checks that arrive meanwhile wait for the same one.
A check sets a monotonic timer for the remaining lifetime of the read and stops waiting when the timer fires or another check observes expiry.
If the pod sleeps, the timer can fire more than 10 wall-clock seconds after the read began.
Every check still tests both clocks before using the result.
It also stops when its client goes away.
The read itself goes on until it ends or the pod stops.
The first read on a pod replays the history of the directory, which can take longer than 10 seconds, and a replay that is cut off keeps nothing.
Each store request in a read has a time limit of its own ([Spec 3, Bucket layout](03-bucket-layout.md), section 4.4), so a hung one fails the read and the next check starts another.

### 6.5. Confirming a sign-in

An administrator can suspend a person while a pod is creating a credential for them.
The account check would refuse that credential within 10 seconds, but the person should not get it at all ([ADR 0083](../adr/0083-account-suspension.md)).
A sign-in therefore ends with a confirmation, which the pod runs once the credential exists and before it returns the credential.
It runs as the second check of Section 7.7 on a pod with an account directory (Section 7.8).

The confirmation gets the configured issuer, the `sub` claim verbatim, the ID token's `iat` and the credential's issue time.
It needs both times.
A credential created after a reactivation can come from an ID token issued before it.

| Sign-in | Decision |
| --- | --- |
| The `<sub>` has no binding | Refused |
| The account is suspended | Refused |
| The `iat` or the credential's issue time is before the account's `not_before` | Refused |
| Any other sign-in of a bound account | Confirmed |
| The issuer is not exactly the directory's issuer | No decision |
| The directory is missing, unverified, unconfirmed or of version 1 | No decision |

- A confirmation MUST read the directory from the bucket and MUST NOT decide from the copy that the account checks share, because that copy can be older than a suspension.
- A confirmation MUST refuse a `<sub>` without a binding and MUST NOT create one, because only the step before the credential may provision an account.
  The account check accepts such a subject (Section 6.4), so nothing later would stop the credential.
- A confirmation MUST refuse a suspended account, and a sign-in whose `iat` or credential issue time is before the account's `not_before`.
- A confirmation MUST NOT decide from a version 1 directory, or from one that the pod could not verify and confirm in the recovery archive.

A suspension that commits after the read began can be missed.
The account check then refuses the credential within 10 seconds.

### 6.6. SSH login grants

An SSH connection can outlive a login grant.
A renewal can also change the scopes of the next command on that connection.
The grant check takes the key whose session signature the SSH transport has already verified ([ADR 0136](../adr/0136-ssh-git-sessions.md)).
[Spec 3, Bucket layout](03-bucket-layout.md#411-ssh-login-keys) defines the signed registry reads and [Spec 4, Data formats](04-formats.md#513-ssh-login-keys) defines the keys and grants.

- The check MUST read the registry afresh in the authentication slot at login and in the command slot before each command.
- It MUST match both the canonical SSH key type and the full SHA-256 fingerprint of the wire key to an active key with a grant.
  The key type for both RSA SHA-2 signature formats is `ssh-rsa`.
- It MUST refuse a revoked grant token ID or a grant issued before its subject's cutoff (Section 6.2).
- It MUST require the account check (Section 6.4) to accept the grant's subject and return the key's permanent owner ID.
  Both cutoffs use the issue time in `token_id`.
  An unbound subject cannot pass.
- It MUST refuse the grant at or after `expires_at`, including when the grant expires during the checks.
- On success it MUST return the grant's subject, token ID and scopes without groups, and the checked account ID separately.

A failed or inconclusive check MUST return no principal or account ID, even for a public read.
The check has 30 seconds in all.
A command that already passed can finish ([ADR 0135](../adr/0135-ssh-login-grants.md#repository-access)).

## 7. OIDC

OpenID Connect Core 1.0 authentication lets human users obtain short-lived (8-hour) access tokens without sharing long-lived credentials.
Two flows issue them, a token exchange endpoint for CLI clients and a browser authorization-code flow that shows the token once.
A third flow signs a person in to the web UI and starts a browser session instead.
All three share one ID token verifier and one group-to-scope map.

### 7.1. Configuration and discovery

OIDC is disabled unless an issuer URL is configured.
When an issuer URL is absent, supplying any other OIDC setting or a session secret is a configuration error, and so is a public URL on a pod that sends no webhooks.

When an issuer URL is configured, a pod requires all of the following settings.

- Issuer URL using `https` with a non-empty host.
- Public URL of the form `https://host[:port]` with no user info, query string (including a bare `?`), fragment, or path other than an optional single trailing `/`, which is stripped.
- Browser client ID and a non-empty browser client secret (with trailing spaces, tabs, CR, and LF trimmed from the secret file).
- CLI client ID, which MUST differ from the browser client ID so browser and CLI ID tokens cannot be swapped between endpoints.
- Issuing key ID that matches a key loaded from the token-key directory.
- Group-to-scope map file.

Browser sessions are off unless both of these settings are present.

- Forge client ID, which MUST differ from the browser and CLI client IDs so only an ID token issued to the forge starts a session.
- Session secret, 32 random bytes in unpadded base64url, with which the forge authenticates to storage.
  A second secret MAY be set while it rotates ([Spec 13, Storage API](13-storage-api.md), section 14).

Three settings have defaults.

- Requested OIDC scopes default to `openid`, MUST contain `openid`, and MUST NOT contain empty or repeated entries.
- The groups claim name defaults to `groups`, MUST be non-empty, is read as a top-level claim without splitting on `.`, and MUST NOT be any of `iss`, `sub`, `aud`, `exp`, `nbf`, `iat`, `jti`, `auth_time`, `nonce`, `acr`, `amr`, or `azp`.
- Accepted ID token signature algorithms MUST be a non-empty subset of `RS256`, `RS384`, `RS512`, `PS256`, `PS384`, `PS512`, `ES256`, `ES384`, `ES512`, and `EdDSA`.
  The default set is `RS256`, `RS384`, `RS512`, `PS256`, `PS384`, `PS512`, `ES384`, and `ES512`.
  HMAC algorithms and `none` are never accepted.

The group-to-scope map is a JSON object mapping non-empty group names to arrays of scope strings, read once at startup so changes require a pod restart.
Empty arrays and an empty object `{}` are valid.
Startup MUST refuse duplicate keys, `null` values or array elements, non-string array elements, trailing data after the JSON object, and any scope string that fails the syntax in Section 8.2.
It MUST also refuse a scope with the action `check` or `status`, because a group holds people and only service accounts can report results.

At startup, a pod with OIDC enabled runs discovery against the configured issuer unless its account pin disagrees with the OIDC settings (Section 7.8).
The issuer, `authorization_endpoint`, `token_endpoint`, and `jwks_uri` MUST all use `https` with a non-empty host.
The discovery document's `issuer` MUST equal the configured issuer exactly, or the pod refuses to start.
When discovery is required, the pod MUST refuse to start if discovery fails or the issuer is unreachable.
Every HTTP request from a pod to the IdP uses a 10-second timeout and follows no redirects.

OIDC routes under `/-/auth/` are active only when OIDC is configured and ignore the `Authorization` header, so an invalid access token does not cause HTTP 401 on authentication endpoints.
After successful discovery, `GET /-/auth/config` returns HTTP 200 with `Content-Type: application/json`, `Cache-Control: no-store`, and a JSON object containing `client_id` (the CLI client ID), `issuer`, and `scopes` (the array of configured OIDC scopes).
If the account pin disagrees with the OIDC settings, `GET /-/auth/config` MUST return HTTP 500 with `Cache-Control: no-store` and only `{"error":"server_error"}` as JSON.
The CLI would otherwise contact an unverified issuer before the pod could refuse the token exchange.

### 7.2. ID token verification

Every OIDC flow verifies ID tokens using the same sequence of checks.
Each endpoint supplies its own expected client ID (`aud`), and only browser login and session creation supply an expected `nonce`.
Where a step returns HTTP 500, session creation returns 503.

1. Verify the JWS signature against the issuer's JWKS using one of the configured signature algorithms, verify that `iss` equals the configured issuer verbatim (except that, when the configured issuer is `https://accounts.google.com`, `iss` may also be `accounts.google.com`), verify that `aud` contains the expected client ID, and verify that `exp` has not passed.
   A pod MUST verify the signature only with a key whose `kid` equals the token's `kid` or the token has none, whose `use` is absent or `sig`, whose `key_ops` is absent or contains `verify`, and whose `alg` is absent or equals the token's.
   A pod MUST NOT use JWKS keys it fetched more than 15 minutes ago, so a key the IdP removes, for example after a compromise, stops verifying within 15 minutes.
   It fetches the JWKS on the first verification, when its keys are older than 15 minutes, and when no key verifies a token.
   A pod MUST NOT start a JWKS fetch within 1 minute of the previous one, whatever triggered it and whether it succeeded, because any client can send a token that no key verifies.
   Within that minute, a token that no key verifies fails the signature check.
   A pod skips a JWKS key whose `alg` isn't one of the algorithms in Section 7.1 or whose `kty` it doesn't support, so one unfamiliar key doesn't break every login.
   If the JWKS fetch fails for any reason (network error, any non-200 status, a redirect, an unreadable body, a body over 1 MiB, invalid JSON, no `keys` array, or no usable key), the pod keeps its current keys, classifies the IdP as unavailable, and returns HTTP 500.
   It also returns HTTP 500 when it has no keys, or only keys older than 15 minutes, and may not start a fetch.
1. Check the JOSE `typ` header.
   It MUST be absent, or equal to `JWT` or `application/jwt` compared case-insensitively, and any other value MUST be rejected.
1. Check token claims in order.
   A pod MUST take `sub` and `iat` only from the claims with exactly those names, because a claim such as `IAT` could otherwise replace the time that revocations compare.
   `iat` is a JSON number or a JSON string containing a valid number, in any notation.
   The OIDC library decodes the token first and can reject extreme numeric representations before the exact time check.
   The pod reads it exactly and drops any fraction of a second, because rounding up could carry the time past a revocation.
   Only the check for a time in the future keeps the fraction, because dropping it there would accept a token from up to a second past the limit.
    1. Reject if `sub`, `azp`, or `email` is present with a non-string value.
    1. Reject if the current time is greater than or equal to `exp` (strict, no leeway).
    1. Reject if `events`, `scope`, or `scp` is present, preventing logout tokens and OAuth access tokens from being accepted as ID tokens.
    1. Reject if `azp` is present and does not equal the expected client ID.
    1. Reject if `aud` has more than one entry and `azp` is absent.
    1. Reject if `sub` is empty.
    1. Reject if `iat` is absent, has any other form, or is strictly less than the current time minus 10 minutes.
    1. Reject if `iat`, including its fraction, is strictly greater than the current time plus 1 minute.
    1. If the endpoint supplied a nonce, reject if `nonce` does not equal it.
    1. If `nbf` is present, reject it unless it is a JSON number or a JSON string containing a valid number, and reject if the current time is strictly less than `nbf` (strict, no leeway).
1. Read the configured top-level groups claim.
   If absent, the caller has no groups.
   If present, it MUST be a JSON array (not `null`) of non-empty strings, and any `null` element, empty string, non-string element, or non-array value MUST be rejected.
1. Look up both `oidc-<issuer-key>:<sub>` (Section 3) and `oidc:<sub>` in the pod's revocation cache.
   If either lookup fails, return HTTP 500.
   If an entry for either subject exists and its `before` is strictly greater than `iat`, or strictly greater than the current time, reject the ID token as invalid.
   The `oidc:<sub>` lookup keeps a revocation written in the earlier subject format effective against the ID tokens it covers.
   Because `iat` is at most 10 minutes old, such an entry stops refusing logins 10 minutes after its `before` time.

A request aborted by the client or server before verification completes returns HTTP 500.
Every other failure in steps 1 through 5 classifies the ID token as invalid.

Once verified, the pod maps the ID token to an 8-hour access token.
Session creation takes the subject and the scopes from the same mapping, reduces the scopes to read and drops the groups (Section 4.1).

- `subject` is `oidc-`, the issuer key, `:` and `sub` verbatim (Section 3).
- `groups` is the sorted, deduplicated list of ID token groups that appear as keys in the configured scope map.
  A group mapped to an empty array `[]` still appears in `groups`.
- `scopes` is the sorted, deduplicated union of the scope-map entries for those matched groups.
- The `email` claim is recorded only in server logs alongside the subject and issued token ID and is never placed in the access token.

### 7.3. Token exchange

`POST /-/auth/token` implements OAuth 2.0 Token Exchange (RFC 8693).
A CLI client obtains an ID token directly from the IdP, for example through a device flow between the CLI and the IdP (Section 7.5), and exchanges it here for a margit access token.
margit exposes no device-flow endpoint of its own.

Every response from `POST /-/auth/token` MUST carry `Content-Type: application/json` and `Cache-Control: no-store`.
Error responses return `{"error":"<code>"}` with no extra detail so callers cannot probe internal failure modes, while the pod logs refusals with their reason.

The pod validates the request in the order below.

1. If the query string is non-empty, return 400 with `invalid_request`.
1. If the `Content-Type` media type is not `application/x-www-form-urlencoded` (media-type parameters are allowed), return 400 with `invalid_request`.
1. If the request body exceeds 16384 bytes, fails to read, or stalls, return 400 with `invalid_request`.
1. If the body is not valid URL-encoded form data, return 400 with `invalid_request`.
1. If any form parameter appears more than once, return 400 with `invalid_request`.
1. If `grant_type` is missing or empty, return 400 with `invalid_request`.
1. If `grant_type` is present and not `urn:ietf:params:oauth:grant-type:token-exchange`, return 400 with `unsupported_grant_type`.
1. If any parameter other than `grant_type`, `subject_token`, and `subject_token_type` is present, return 400 with `invalid_request`.
1. If `subject_token` is empty, or `subject_token_type` is not `urn:ietf:params:oauth:token-type:id_token`, return 400 with `invalid_request`.
1. Verify `subject_token` as an ID token (Section 7.2) with the CLI client ID as audience and no nonce check.
   If the ID token is invalid, return 400 with `invalid_grant`.
   On any other error (IdP or JWKS unavailable, revocations unreadable, or aborted request), return 500 with `server_error`.
1. Issue an 8-hour access token signed with the pod's issuing key.
   If issuing fails (for example, because the encoded token exceeds 4096 bytes), return 400 with `invalid_grant`.
1. Write a `TokenIssued` audit event ([Spec 11, Audit log](11-audit-log.md)).
   If the write fails, return 500 with `server_error`, and the token is never sent.

The endpoint takes requests from anyone, so a slow body must not hold a connection for long.
While it reads the body, the pod MUST fail the read when 60 seconds pass without any body bytes arriving.
When the pod answers without reading the whole body, such as a refused request or a body that stalled, it MUST NOT wait for more of the body, and closes the connection after the response unless the rest had already arrived.
Reading the rest to reuse the connection would hold it, with no deadline, for a client that stopped sending.

On success, the pod returns HTTP 200 with keys in sorted order and a trailing newline.

```json
{
  "access_token": "mgt_...",
  "expires_in": 28800,
  "issued_token_type": "urn:ietf:params:oauth:token-type:access_token",
  "token_type": "Bearer"
}
```

### 7.4. Browser login and LoginState cookie

Browser login runs OAuth 2.0 Authorization Code (RFC 6749) with PKCE (RFC 7636) and an OpenID Connect `nonce` across `GET /-/auth/login` and `GET /-/auth/callback`.
Because pods are stateless, login state travels in a signed browser cookie so any pod sharing the token-key directory can handle the callback.
This is storage's own login, which ends in a token for the person to copy and starts no session.
Section 7.6 specifies the login of the web UI.

```mermaid
sequenceDiagram
    participant Browser
    participant Pod
    participant IdP
    participant Bucket

    Browser->>Pod: GET /-/auth/login
    Pod->>Browser: 302 to IdP authorization_endpoint + Set-Cookie __Host-margit-login
    Browser->>IdP: Authenticate user (PKCE S256 challenge, state, nonce)
    IdP->>Browser: 302 to /-/auth/callback?code=...&state=...
    Browser->>Pod: GET /-/auth/callback with __Host-margit-login cookie
    Pod->>IdP: POST token_endpoint (authorization_code, code_verifier)
    IdP->>Pod: Token response with id_token
    Pod->>Bucket: Read or revalidate auth/revocations
    Bucket->>Pod: Revocation state
    Pod->>Browser: 200 HTML page showing token once + clear cookie
```

On `GET /-/auth/login`, a pod whose account pin disagrees with its OIDC settings replies with a 500 HTML error page before setting a cookie (Section 7.8).
Otherwise the pod generates `state`, `nonce`, and `code_verifier`, each from 32 random bytes encoded as unpadded base64url (43 characters).
It builds a `LoginState` protobuf message with `schema_version` set to `1` and `expires_at` set to the current time plus 10 minutes, seals it with the pod's issuing key, and sets `Cache-Control: no-store` together with the `__Host-margit-login` cookie.
If sealing fails, the pod replies with a 500 HTML error page.
Otherwise it replies with HTTP 302 to the IdP's `authorization_endpoint` with query parameters `response_type=code`, `client_id` (the browser client ID), `redirect_uri` (`<public-url>/-/auth/callback`), `scope` (configured OIDC scopes joined by spaces), `state`, `code_challenge` (unpadded base64url of SHA-256 of `code_verifier`), `code_challenge_method=S256`, and `nonce`.

```protobuf
message LoginState {
  uint32 schema_version = 1;
  string state = 2;
  string nonce = 3;
  string code_verifier = 4;
  google.protobuf.Timestamp expires_at = 5;
  string org = 6;
  string repo = 7;
  string repo_id = 8;
  string pull_request_id = 9;
  string version_id = 10;
  MergeTicket merge_ticket = 11;
  string ssh_epoch = 12;
}
```

Fields 6 to 10 name the pull request version that a person signs in to approve ([ADR 0091](../adr/0091-browser-approval.md)).
Version 2 uses all five fields, version 5 uses fields 6 to 8, and an ordinary login leaves all five empty.
The new version number makes a pod that knows only ordinary logins refuse such a sign-in.
Otherwise it would show the person an access token that they never asked for.
Section 8.8 specifies the route that starts such a sign-in, and Section 7.4.1 the callback that completes it.
Both are off by default (Section 8.8.2).

Field 11 holds the values of the merge ticket that a sign-in for a merge starts from (Appendix B), without the ticket's MAC, because the login state has its own ([ADR 0092](../adr/0092-browser-merge.md#confirmation)).
It belongs to schema version 3, and the other versions leave it out.
A pod that knows only versions 1 and 2 refuses such a sign-in, for the same reason as above.
Section 8.9 specifies the route that starts such a sign-in, and Section 7.4.2 the callback that completes it.
Both are off by default and turn on together (Section 8.9).

Field 12 binds a sign-in for SSH login keys to the registry epoch at login start ([ADR 0135](../adr/0135-ssh-login-grants.md)).
It belongs to schema version 4.
Section 7.4.3 specifies the callback.
This sign-in turns on with the routes in Section 8.14.

The cookie value is the unpadded base64url encoding of `SignedToken` with no `mgt_` prefix, where `SignedToken.token` is the serialized `LoginState`, `mac.algorithm` is `"HMAC-SHA-384"`, `mac.key_id` is the issuing key ID, and `mac.value` is HMAC-SHA-384 over `"margit.v1.LoginState" || 0x00 || SignedToken.token`.
Because the domain prefixes `"margit.v1.AccessToken"` and `"margit.v1.LoginState"` differ, an access token never verifies as login state and a login cookie never verifies as an access token.

The cookie uses the attributes below (RFC 6265).

| Attribute | Value |
| --- | --- |
| Name | `__Host-margit-login` |
| `Path` | `/` |
| `Max-Age` | `600` |
| `Secure` | Present |
| `HttpOnly` | Present |
| `SameSite` | `Lax` |
| `Domain` | Omitted |

When verifying the cookie, the pod runs these checks in order.

1. Reject if the cookie value exceeds 1024 bytes or contains CR or LF.
1. Decode with strict unpadded base64url.
1. Decode `SignedToken`.
1. Reject if `mac.algorithm` is not `"HMAC-SHA-384"`.
1. Look up `mac.key_id` in the token-key directory (any loaded key verifies it, not only the issuing key).
1. Verify HMAC-SHA-384 over `"margit.v1.LoginState" || 0x00 || SignedToken.token` in constant time.
1. Decode `LoginState`.
1. Reject if `schema_version` is not `1`.
1. Reject if `state`, `nonce`, or `code_verifier` is empty.
1. Reject if `org`, `repo`, `repo_id`, `pull_request_id`, `version_id` or `ssh_epoch` is not empty, or if `merge_ticket` is present.
1. Reject if the current time is greater than or equal to `expires_at`.
1. Reject if `expires_at` is strictly greater than the current time plus 11 minutes.
   The extra minute allows the starting pod's clock to run up to 1 minute ahead of the verifying pod's, as for access tokens.

A sign-in for an approval uses the same cookie, MAC, lifetime and request to the IdP.
Its checks differ in two places.

- `schema_version` is `2`.
- `org` and `repo` follow the name rules of [Spec 6, Names and repository creation](06-names.md), and `repo_id`, `pull_request_id` and `version_id` are ULIDs of 26 uppercase characters.
  A pod checks only their form, because nobody has signed in yet who may learn whether they exist.

A sign-in for a merge also uses the same cookie, MAC and lifetime.
These rules apply to its login state.

- `schema_version` is `3`.
- `org`, `repo`, `repo_id`, `pull_request_id` and `version_id` are empty, because the ticket names the version.
- `merge_ticket` follows the rules of Appendix B.1.
  Its deadline is after the current time and at most 17 minutes after it, as when a pod checks a ticket (Appendix B.2).
- `expires_at` is a valid `Timestamp` after the current time.
  It is at most 10 minutes after it when a pod seals the login state, and at most 11 minutes when a pod checks it, because only the check has to allow for another pod's clock.
- No message in the login state has an unknown field.

The deadline is checked again when the cookie comes back, so a sign-in that outlasts the deadline is refused.
With the longest names, the cookie value is 943 bytes, which fits the limit of 1024.

An SSH login state follows the ordinary login rules with `schema_version` set to `4` and `ssh_epoch` set to the registry's ULID.
Its expiry follows the same rules as for a merge.
No message in the cookie has an unknown field.

Version 5 names a repository for a [branch protection edit](../adr/0143-browser-ref-policy.md).
It follows the ordinary login rules with `schema_version` set to `5` and `org`, `repo` and `repo_id` set as for version 2.
Fields 9, 10 and 12 are empty and field 11 is absent.
The expiry must be a valid timestamp and no message in the cookie may have unknown fields.
The reader checks the names and ID without looking up the repository or granting access.
This release has no writer for version 5 and the callback refuses it.

These requirements keep the five kinds of sign-in apart.

- A pod MUST NOT seal or accept a version 1 login state that sets any of the five values or `merge_ticket`, because an ordinary login approves and merges nothing.
- A pod MUST NOT seal or accept a version 2 login state whose five values break these rules or that sets `merge_ticket`, because the approval takes its version from the five values.
- A pod MUST NOT seal or accept a version 3 login state that breaks the rules for a merge, because the merge takes its values from the ticket there.
- A pod MUST NOT seal or accept a version 4 login state that breaks the SSH login rules, or a login state of any other version with a nonempty `ssh_epoch`.
- A version 5 reader MUST reject a login state that breaks the branch protection rules above.
- A pod MUST NOT issue an access token for a version 2, 3, 4 or 5 login state.
  A token would give the person every scope they have for 8 hours.

On `GET /-/auth/callback`, the pod runs the following steps in order.
For versions 2, 3 and 4, Sections 7.4.1, 7.4.2 and 7.4.3 respectively replace the last three steps.

1. If the `__Host-margit-login` cookie is absent, reply with a 400 HTML error page.
1. If the cookie fails verification, log the failure and reply with a 400 HTML error page.
1. Compare the query `state` against the cookie's `state` in constant time.
   If they do not match, reply with a 400 HTML error page and leave the cookie in place so a stray or forged callback cannot erase an in-progress login.
   In a malformed query string, only the parameters that decode count here, so a `state` that doesn't decode is a mismatch.
1. Once `state` matches, the pod MUST clear the cookie (`Set-Cookie` with the same name and attributes, empty value, and `Max-Age=0`) regardless of the outcome.
   This also applies when another pod started the login and accounts have since closed.
1. If the query string is malformed anywhere, the `error` query parameter is present, even with an empty value, or `code` is empty, reply with a 400 HTML error page without calling `token_endpoint`.
   A parameter that doesn't decode could be the IdP's `error`, so the pod refuses the whole callback.
1. If the account pin disagrees with the OIDC settings (Section 7.8), reply with a 500 HTML error page without exchanging the code.
1. For version 4, check the cached registry epoch (Section 7.4.3).
1. Exchange `code` at `token_endpoint` with `grant_type=authorization_code`, `code`, `redirect_uri`, `code_verifier`, and client authentication using the browser client ID and client secret.
   Any exchange failure replies with a 400 HTML error page, even when the IdP is unreachable.
   The pod MUST NOT log text from a failed exchange's response, because that text can hold a token or anything else the IdP put there.
   It logs one fixed reason when its last request to `token_endpoint` gets a 5xx status or no valid HTTP response within the timeout, and another for every other failure.
   A response whose body breaks off or stalls after its headers counts as one of the other failures.
1. If the token response contains no `id_token` string, reply with a 400 HTML error page.
1. Verify `id_token` (Section 7.2) with the browser client ID as audience and the cookie's `nonce`.
   If the ID token is invalid, reply with a 400 HTML error page.
   On any other error (JWKS unavailable, revocations unreadable, or aborted request), reply with a 500 HTML error page.
1. Issue an 8-hour access token.
   If issuing fails, reply with a 400 HTML error page.
1. Write a `TokenIssued` audit event ([Spec 11, Audit log](11-audit-log.md)).
   If the write fails, reply with a 500 HTML error page, and the token is never shown.
1. Reply with a 200 HTML page displaying the access token once.

Every HTML page from `GET /-/auth/callback`, and the error page from `GET /-/auth/login`, MUST set all six headers below.
The login redirect sets only `Cache-Control: no-store`, and the redirects of Sections 7.4.1 to 7.4.3 add `Referrer-Policy: no-referrer`.

- `Content-Type: text/html; charset=utf-8`
- `Cache-Control: no-store`
- `Referrer-Policy: no-referrer`
- `X-Content-Type-Options: nosniff`
- `X-Frame-Options: DENY`
- `Content-Security-Policy: default-src 'none'; frame-ancestors 'none'`

No HTML page displays text returned by the IdP.
An error page includes a link back to `/-/auth/login`, unless the callback has accepted the cookie as a version 2, 3 or 4 login state.
From then on, every error page asks the person to open the link to the approval, merge or SSH login keys again and has no link to that login, because it ends in an access token.
A callback without an accepted cookie can't tell which kind of sign-in it ends.
A sign-in whose cookie is missing, expired or otherwise refused therefore gets the page with the link, and no credential.

#### 7.4.1. Callback of a sign-in for an approval

A sign-in for an approval ends in a cookie that can confirm one approval, and in no access token or session ([ADR 0091](../adr/0091-browser-approval.md), [ADR 0109](../adr/0109-review-grant-event.md)).
It is off unless the operator turns on the routes of the approval page (Section 8.8.2).
A pod that has it off refuses a version 2 login state as a cookie that fails verification, so it neither clears the cookie nor redeems the code, and its error page links to `/-/auth/login`.

The callback takes every step of Section 7.4 up to and including the verification of the ID token, and then admission (Section 7.7).
It then continues in this order.

1. Check access and look up the latest withdrawal (Section 8.5).
   If the person has no access to the repository, or it doesn't exist, reply with a 404 HTML error page that doesn't say which.
   If their subject is revoked, reply with 400.
   If they have no account, or it doesn't accept the ID token's `iat` (Section 6.3), reply with 403.
   If there is no decision, also because the check and the lookup took longer than 30 seconds together, reply with 500.
1. Create the token ID, the operation ID and the form token, and seal the `ReviewConfirmation` (Appendix A).
   If a value can't go into one, reply with a 400 HTML error page.
   A `<sub>` of more than 255 bytes doesn't get this far, because admission never passes it (Section 7.8).
1. Write a `ReviewGrant` audit event ([Spec 11, Audit log](11-audit-log.md)).
   If the write fails, reply with a 500 HTML error page.
1. Ask for confirmation of the account with the time in the token ID (Section 7.7).
1. Set the confirmation cookie and reply with HTTP 303 to `/-/review/confirm`.

The confirmation cookie uses the attributes below.
`SameSite` is `Lax` and not `Strict`, because the redirect that sets the cookie comes from the IdP, and a browser may leave a strict cookie out of the request that follows.

| Attribute | Value |
| --- | --- |
| Name | `__Host-margit-review` |
| `Path` | `/` |
| `Max-Age` | `1800` |
| `Secure` | Present |
| `HttpOnly` | Present |
| `SameSite` | `Lax` |
| `Domain` | Omitted |

- A pod MUST refuse every sign-in for an approval when it has no account directory, because nothing would then check the person's account.
- A pod MUST NOT create a token ID or write a `ReviewGrant` for a person whom admission or the access check refused, or for whom either had no decision.
  Audit events are never deleted, and one for a refused person would name a credential that nobody could have had.
- A pod MUST write exactly one `ReviewGrant` audit event for a confirmation, before it sets the cookie and before it asks for confirmation of the account, because an operator finds the ID to revoke there.
  A refused account confirmation therefore leaves an event for a cookie that nobody got.

#### 7.4.2. Callback of a sign-in for a merge

A sign-in for a merge ends in a cookie that can confirm that one merge, and in no access token or session ([ADR 0092](../adr/0092-browser-merge.md#confirmation), [ADR 0109](../adr/0109-review-grant-event.md)).
The callback accepts this sign-in only when browser merges are on (Section 8.9).
A pod that has it off refuses a version 3 login state as Section 7.4.1 describes for version 2.

The forge starts to cancel the merge at the ticket's deadline, so the callback compares the deadline with the current time three times, each time with a new reading of the clock.
The first is the check of the login state (Section 7.4), before the code is redeemed.
A login state whose deadline has passed fails verification.

The callback takes every step of Section 7.4 up to and including the verification of the ID token, and then admission (Section 7.7).
It then continues in this order.

1. Check the person's access to the repository in the ticket (Section 8.5).
   The refusals have the statuses of the first step in Section 7.4.1.
1. Check that the forge client in the ticket may still act on the repository ID.
   If it may not, reply with the 404 HTML error page of a missing repository.
   The operator can have removed the repository from the client after storage issued the ticket.
1. Check the deadline again, create the token ID and the form token, and seal the `MergeConfirmation` (Appendix C).
   If the deadline has passed or a value can't go into one, reply with a 400 HTML error page.
1. Write a `ReviewGrant` audit event that expires at the deadline ([Spec 11, Audit log](11-audit-log.md)).
   If the write fails, reply with a 500 HTML error page.
1. Ask for confirmation of the account with the time in the token ID (Section 7.7).
1. Check the deadline a third time, because the two steps before this one can take long.
   If it has passed, reply with a 400 HTML error page.
1. Set the confirmation cookie and reply with HTTP 303 to `/-/review/merge/confirm`.

The cookie is `__Host-margit-review-merge`, with the attributes in Section 7.4.1 except `Max-Age`.
`Max-Age` is the time left until the deadline, rounded up to a whole second.
The browser can therefore keep the cookie for up to a second too long, but the deadline inside it is exact.
The name differs from that of an approval, so neither sign-in replaces the confirmation of the other.

- A pod MUST refuse every sign-in for a merge when it has no account directory, because nothing would then check the person's account.
- A pod MUST NOT create a token ID or write a `ReviewGrant` for a merge that admission, the access check, the forge client check or the deadline refused, or for which one of them had no decision.
- A pod MUST write exactly one `ReviewGrant` audit event for a merge confirmation, before it asks for confirmation of the account and before it sets the cookie.
- A pod MUST NOT set the cookie of a merge confirmation once the deadline has passed.
  An event from before that stays, as after a refused account confirmation.

The callback doesn't look up the registration or compute the request digest.
It can therefore give a cookie to a person other than the one whom the forge named, and Section 8.10 finds that out.
The cookie alone merges nothing.

#### 7.4.3. Sign-in for SSH login keys

Managing SSH login keys requires fresh authentication, even if the person has a session at the IdP.
The sign-in uses the cached, verified registry epoch at the start (Section 7.4).
A pod without this sign-in refuses version 4 as Section 7.4.1 describes for version 2.

- The pod MUST request `max_age=0` and refuse to start the sign-in without an account directory and a verified epoch.
- After clearing the matching cookie and checking the account configuration, the pod MUST return 400 before code exchange or account admission if the cached epoch is missing or differs from `ssh_epoch`.
  Admission can create an account even if the later registry read would refuse the sign-in.
- Before admission it MUST check that the verified ID token has a JSON number named exactly `auth_time`, between one minute before login start and one minute after callback arrival, inclusive.

Both times are taken before contacting the IdP.
Login start is the login state's expiry minus ten minutes.
The callback follows Section 7.4 through ID token verification.
It checks `auth_time` in seconds since the Unix epoch, keeping fractions for both limits and rounding down to nanoseconds for `signed_in_at`.
It then asks for admission (Section 7.7) and creates a token ID dated at callback arrival.

- Before issuing a confirmation the pod MUST reread the registry, match its epoch to the login state, obtain the active account and check token and subject revocations.
- The pod MUST NOT set the confirmation cookie if any check fails, the epoch becomes unavailable or ten minutes have passed since the issue time in the token ID.

The callback seals the confirmation (Appendix D), writes `SSHLoginIssued` ([Spec 11, Audit log](11-audit-log.md), Section 6) and asks for account confirmation (Section 7.7).
The event remains even if that check fails.
On success it sets `__Host-margit-ssh` and replies with HTTP 303 to `/-/ssh/keys`.
The cookie has the attributes in Section 7.4.1 with the remaining lifetime rounded up to whole seconds for `Max-Age`.

### 7.5. CLI login and refresh

The CLI logs a human in with the OAuth 2.0 device flow (RFC 8628), which it runs directly against the IdP.
margit takes part only at the start, where `GET /-/auth/config` names the IdP, and at the end, where the token exchange in Section 7.3 turns the ID token into a margit token.
The exchange refuses an ID token issued more than 10 minutes ago (Section 7.2), and a margit token lives 8 hours, so a CLI that wants to stay logged in keeps the IdP's refresh token and uses it for fresh ID tokens.

A login runs these steps.

1. `GET /-/auth/config` on the host.
   The `issuer` MUST use `https` with a non-empty host, and `client_id` MUST be non-empty.
1. GET of the issuer, with one trailing `/` removed, followed by `/.well-known/openid-configuration`.
   The document's `issuer` MUST equal the configured issuer exactly, and `device_authorization_endpoint` and `token_endpoint` MUST use `https` with a non-empty host.
1. Device authorization with the CLI client ID as a public client, sent as the `client_id` form parameter, and exactly the scopes from the config.
   The CLI adds no scope of its own.
   An IdP issues a refresh token only for the scopes it asks for, such as `offline_access`, and the operator lists them in the configured scopes.
1. The CLI shows `verification_uri` and `user_code`.
   It MUST refuse a `verification_uri` that isn't `https` with a non-empty host or that holds a control character, and it MUST remove control characters from `user_code` before showing it.
1. The CLI polls the token endpoint as RFC 8628 section 3.5 requires.
   It keeps polling on `authorization_pending`, adds 5 seconds to the interval on `slow_down`, and stops with an error on any other error code.
1. The token response MUST hold an `id_token`, which the CLI exchanges at `POST /-/auth/token`.
1. The CLI keeps the margit token, the refresh token if there is one, the issuer, the CLI client ID and the token endpoint, and drops whatever it kept from an earlier login to that host.

Every request to the IdP uses a 10-second timeout, follows no redirects and carries no margit token, as the pod's IdP requests do.
Requests to the host's `/-/auth/` endpoints follow no redirects either.
An IdP error is reported by its `error` code alone, because `error_description` is text from the IdP.

A CLI refreshes a host's token before use when it holds a refresh token and the margit token is missing or expires within 5 minutes.
The refresh uses the issuer, client ID and token endpoint kept at login and never rereads `GET /-/auth/config`.
A host whose configuration changed, or was tampered with, therefore can't send the refresh token to another IdP.
To use a new configuration, the user logs in again.

Many IdPs rotate refresh tokens and refuse a spent one.
A refresh token that the IdP has rotated but the CLI has lost ends the session, so a refresh runs in this order.

1. The CLI takes an exclusive lock on its token store and reads the host's tokens again.
   If another process refreshed them while this one waited, it uses that token and stops.
1. It confirms that the store can be written before the IdP sees the refresh token.
1. It sends the refresh grant (RFC 6749 section 6) to the kept token endpoint with the kept client ID.
1. It stores the new refresh token at once, before anything else can fail.
   A response without a new refresh token keeps the old one.
1. A response without an `id_token` ends the refresh, and the user logs in again.
   Otherwise the CLI exchanges the ID token at `POST /-/auth/token` and stores the new margit token.

When the IdP answers `invalid_grant`, the CLI drops the stored refresh token and asks the user to log in again.
The second read in step 1 makes sure the refused token is the one stored.

### 7.6. Web UI login and browser sessions

The forge serves the web UI, and any forge pod and any storage pod must be able to serve a visitor's next request.
So the browser holds the ID and the secret of a session, the bucket holds its record, and no pod holds anything between requests.
For each page of an organization or a repository, and for the profile page, the forge trades the ID and the secret's digest for an access token that only reads, and drops the token when the page is done.
The browser never gets a margit token ([ADR 0075](../adr/0075-browser-sessions.md)).

```mermaid
sequenceDiagram
    participant Browser
    participant Forge
    participant IdP
    participant Storage
    participant Bucket

    Browser->>Forge: GET /-/login
    Forge->>Browser: 303 to IdP + login cookie
    Browser->>Forge: GET /-/callback?code=...&state=...
    Forge->>IdP: POST token_endpoint (code, code_verifier)
    IdP->>Forge: id_token
    Forge->>Storage: POST /-/sessions (id_token, nonce, digest)
    Storage->>Bucket: SessionGrant event, then session record
    Forge->>Browser: 303 to the target + session cookie
    Browser->>Forge: GET a private page
    Forge->>Storage: POST /-/sessions/token (id, digest)
    Storage->>Bucket: GET record, revocations, logout marker
    Storage->>Forge: Token for at most 5 minutes
```

#### 7.6.1. Cookies

The forge sets two cookies, both with `Path=/`, `Secure`, `HttpOnly`, `SameSite=Lax` and no `Domain`.
Cookies ignore ports, so the names differ from storage's `__Host-margit-login` in case both run on one host.

| Name | Value | `Max-Age` |
| --- | --- | --- |
| `__Host-margit-forge-login` | `state`, `nonce`, `code_verifier`, expiry and optionally the target, sealed with AES-256-GCM, at most 1,024 bytes in all | 600 |
| `__Host-margit-forge-session` | `<session ID>.<secret>`, the secret being 32 random bytes in unpadded base64url | What is left of the session, in seconds |

The login cookie is sealed under a random nonce, with the cookie's name as additional data.
The forge pods share its key and the key of the form token below.
Both are 32 bytes, and the forge refuses to start when either equals the other or the session secret.

#### 7.6.2. Login

The forge is a confidential OIDC client of its own, uses the same issuer as storage, and derives its callback, `https://<forge host>/-/callback`, from configuration and never from a request.
`GET /-/login` generates `state`, `nonce` and `code_verifier` from 32 random bytes each, sets the login cookie, and redirects with 303 to the `authorization_endpoint` with PKCE S256, as in Section 7.4.

A sign-in leads back to the page that it was started from, because a person who opens a link to a private repository has to sign in first.
That page's link names it, as in `/-/login?to=/acme/app`.
The forge keeps this target in the login cookie.
It MUST NOT send the target to the identity provider, which would otherwise learn the paths of private files.

The target comes from a link that anyone can write.
The forge MUST NOT redirect to one that isn't the path and query of a page on its own host, because the link could otherwise lead to a copy of the forge that asks for a password.
It MUST NOT redirect to a path under `/-/` except `/-/profile`, or to the link that continues a merge ([Spec 14, Forge API](14-forge-api.md)), because those do more than show a page.
It checks the decoded path, and refuses one with a `.` or `..` segment or an empty segment before the last, because a browser or a router would turn it into another path.
A target that is refused, repeated or too long for the cookie is no error, and the sign-in ends at `/`.

`GET /-/callback` runs these steps.

1. The forge MUST open the login cookie, check its 10-minute expiry and compare `state` in constant time before it uses `code`.
   A failure is a 400 page and leaves the cookie, so a stray request can't cancel a login.
1. It clears the login cookie, whatever happens next.
1. It exchanges `code` at the `token_endpoint` and verifies the ID token and its nonce (Section 7.2).
   It checks no revocations, because storage does.
1. It generates a new session secret and sends the ID token, the nonce and the secret's SHA-256 to `POST /-/sessions`.
   When its pull request forms are on ([Spec 14, Forge API](14-forge-api.md), sections 6.9 and 6.10), it adds `write: true`, which asks for a session that can prove write access.
   The session's tokens still only read.
   Storage records which of the session's scopes could write ([Spec 4, Data formats](04-formats.md), section 5.8), and answers whether the person may write to a repository each time the forge asks ([Spec 13, Storage API](13-storage-api.md), section 14.1).
   The forge MUST NOT send a failed session creation again, because it may have taken effect.
1. If profiles are on, it checks whose session storage created and assigns the profile (Section 7.6.6).
1. It works out how much of the session is left after the steps above.
   A session that has expired by then is a 503 page without a session cookie.
1. It sets the session cookie and redirects with 303 to the target in the login cookie, or to `/` if there is none.

An error from the IdP, a refused code and an ID token that the forge or storage refuses are a 400 page.
A person whom storage's account checks refuse (Section 7.7) gets a 403 page without a session cookie, which doesn't say why.
A refused session secret is a fault of the deployment and counts as an unexpected answer, although storage answers 403 to both ([Spec 13, Storage API](13-storage-api.md), section 14).
An IdP or storage that can't be reached or answers unexpectedly is a 503 page.
The profile step has outcomes of its own.

Storage verifies the ID token again, with the forge's client ID as audience and the nonce, writes the `SessionGrant` audit event, and then writes the record ([Spec 4, Data formats](04-formats.md), section 5.8) with one create-only write.
It refuses a session whose tokens would exceed 4096 bytes, because every exchange would fail.

#### 7.6.3. Pages

The forge exchanges the session once for each page that reads storage, and storage authorizes every call made with the token.
A visitor without a session cookie browses anonymously.

- A request whose session cookie is malformed, repeated or refused MUST NOT be served as anonymous.
  It gets a 401 page that offers a new login, even for a public repository, so an ended session never looks like a missing repository.
- When storage can't decide, the page is 503 with `Retry-After: 10`, and the cookie stays.
- A repository the visitor may not read and one that doesn't exist give the same 404 page.
- The forge MUST NOT pass the browser's cookies or `Authorization` header on to storage.

Every response from the forge carries `Cache-Control: no-store`, so going back after a logout doesn't show a private page from the HTTP cache.

With sign-in enabled, the forge can also link to storage for SSH login keys ([ADR 0135](../adr/0135-ssh-login-grants.md)).
The link is off by default and independent of the review pages.
Setting `-ssh-login-storage-url` makes the SSH keys page at `/-/ssh-keys` available to every visitor through Account settings.
That page links to `/-/ssh/login` on the configured storage origin.
Section 8.14 describes the storage page.

- The forge MUST refuse to start with this link unless both public origins are HTTPS and have different hosts, because cookies ignore ports.
  It compares the hosts as for the [approval link](14-forge-api.md#622-the-approval-link), including alternate spellings of the same host.
- The forge MUST use `-ssh-login-storage-url` only for this link and MUST NOT attach a query or send a referrer, because the page can name a private repository.

#### 7.6.4. Logout

Another site can make a browser send a form, so a logout has to prove that it came from a page of the forge.
Every page for a request with a session cookie has a form that sends `POST /-/logout` with the field `csrf`.
Its value is the unpadded base64url of HMAC-SHA-384, under the form key, over the value of the session cookie.
Two answers to the forms of [Spec 14, Forge API](14-forge-api.md), are exceptions, and have no form and no form token.
One is the answer to a form that fails the origin check below, because the request may come from another site (sections 6.9, 6.10, 6.15, 6.17, 6.19 to 6.21 and 6.24.1).
The other is the answer to a form to list oneself as a reviewer whose form token is stale, because an old decision must not get a new token (section 6.15).
A visitor who wants to sign out opens another page first.

1. The forge MUST refuse a logout with an `Origin` other than `null` or its own.
   With `Sec-Fetch-Site`, the value has to be `same-origin`, and without it, `Origin` has to be the forge's own.
   The pages send `Referrer-Policy: no-referrer`, which makes browsers send `Origin: null` with the forge's own forms, so `null` counts only together with `Sec-Fetch-Site`.
1. Without a session cookie there is nothing to end, and the answer is the redirect of the last step.
1. The forge MUST refuse a logout whose body doesn't hold exactly one `csrf` field with the session's form token, compared in constant time.
1. It sends `POST /-/sessions/end`.
1. The forge MUST NOT clear the session cookie until storage confirms the logout.
   It then redirects with 303 to `/`.

The forms of [Spec 14, Forge API](14-forge-api.md), sections 6.9, 6.10, 6.15, 6.17, 6.19 to 6.21 and 6.24.1, use the same origin check and the same form token.
The form of section 6.24.1 is also refused without `Sec-Fetch-Site`.

A refused logout is a 403 page, and an unconfirmed one is a 503 page with the form, so the visitor can try again.
Logout leaves the session at the IdP alone.

Storage ends a session in this order.

1. A session is over once 8 hours and 2 minutes have passed since the time in its ID, and ending it succeeds without a read.
   The 2 minutes cover pods whose clocks run up to 1 minute apart from the store's in either direction, because a slower pod may still exchange the session after its expiry.
1. It reads the record and checks the MAC, the digest and that the subject does not start with `forge:` (Section 3).
   A missing record is a success, and a failed check is a refusal.
1. It reads the logout marker, and a marker that exists is a success.
1. It writes the `SessionEndRequested` audit event.
1. It writes the empty `sessions/<id>/ended` with a create-only write.
   A pod MUST NOT report a logout as done until a write or a read has shown the marker in the bucket.

A forge that disconnects doesn't stop a logout that storage has begun.
Garbage collection deletes the record and the marker later ([Spec 3, Bucket layout](03-bucket-layout.md), section 7).

#### 7.6.5. Logs

The forge and the pods MUST NOT log a cookie, a session secret or its digest, an ID token, an access token, a client secret or the query of a callback.
A log line names a session by its ID.

#### 7.6.6. Profiles

A profile gives a storage account a handle that people can read ([ADR 0082](../adr/0082-forge-profiles.md)).
The forge keeps profiles in a PostgreSQL database of its own, and they are off unless the operator configures one.
Only the callback creates a profile, because only the callback has verified claims.

The ID token says who signed in, but only storage knows the account.
So the forge exchanges the new session for a read token at `POST /-/sessions/token` and asks `GET /-/api/v1/caller` whose token it is ([Spec 13, Storage API](13-storage-api.md), section 4.1).
The forge MUST NOT assign a profile unless `kind` is `human`, `account_id` is not null, and `subject` equals `oidc-<issuer-key>:<sub>` for the forge's configured issuer and the `sub` of the ID token that created the session.
Without that comparison, a mix-up of two sessions would give one person's name to another person's account, for good.

| Outcome | Sign-in |
| --- | --- |
| The account has a profile, or gets one | Succeeds |
| `account_id` is null, or `kind` isn't `human` | Succeeds without a profile |
| Assignment is off | Succeeds without a new profile |
| The exchange is 401, or the caller request is 401 or 403 | Refused, 400 page |
| `subject` names anyone else | Refused, 400 page |
| The exchange is 403, so storage refuses the forge's own secret | Refused, 503 page |
| Any other error from storage or the database, or no answer in time | Succeeds without a profile |

- The forge MUST NOT set the session cookie when this step refuses the sign-in.
  The session then stays in storage until it expires, but nobody has its secret.
- The forge MUST limit the exchange, the caller request and the database work to 2 seconds together, because browsing has to work while the database is down.
  The next sign-in tries again.
- The forge MUST NOT log the subject, the account ID, a claim or the handle in this step.

The default handle is `user-` and the first 16 characters of the lowercase base32 of the SHA-256 of the account ID, so it reveals no claim.
An operator can select one string claim instead, and use all of it or only the text before the last `@`.
The forge lowercases that text, replaces each run of characters outside `a-z` and `0-9` with `_`, and trims `_` from both ends.
It falls back to the default handle when the claim is missing, isn't a string or isn't ASCII, when `email` is selected and `email_verified` isn't the JSON value `true`, and when the result is empty, over 64 characters, reserved or taken.
`admin` and `margit` are always reserved, and the operator can add more.

- The forge MUST NOT change the handle of an account that has one, whatever a later sign-in or setting says.
  Of two concurrent first sign-ins, the first commit wins.
- Assignment of new handles is a switch of its own, and off by default.
  A restored database can lack handles that were given out, and a forge can't tell, so the operator keeps assignment off until they are back.

A handle is a label.
Identity and access follow from the subject and the account ID alone.

#### 7.6.7. Profile page

`GET /-/profile` shows a signed-in user their own handle, and nothing else about them.
The account behind a session can be suspended or bound while the session lasts, so the forge remembers no answer from an earlier request.
It exchanges the session, asks `GET /-/api/v1/caller` for the account, and looks up that account's profile.

| Outcome | Page |
| --- | --- |
| The account has a profile | 200 with the handle |
| No session cookie, a malformed or repeated one, or a 401 from the exchange or the caller request | 401, offers a new login |
| The caller request is 403 | 403 |
| A valid caller has no account ID, is not human, or has no profile | 404 |
| The exchange is 403, so storage refuses the forge's own secret | 503 |
| The caller request has a status other than 200, 401 and 403, or its answer lacks a field or has a malformed `kind`, `subject` or `account_id`, or a service account has a non-null `account_id` | 503, without a database lookup |
| Any other error from storage or the database, or no answer in time | 503 |

- The forge MUST take the account only from the caller request made for this page, and never from the URL, a header or an earlier answer.
  Otherwise a visitor could read another person's handle, or their own after a suspension.
- The page MUST NOT create a profile, even when assignment is on.
  After a restore a missing profile can be a lost one, and the operator has to put it back.
- The forge MUST limit the exchange, the caller request and the database work for this page to 2 seconds together, so a stalled database can't hold requests open.
- The forge MUST NOT log the subject, the account ID or the handle for this page, and an error page shows no text from storage or the database.

A 503 page carries `Retry-After: 10`, and no outcome changes the session cookie.
The 404 page is the same for a caller without an account and one without a profile.

The page exists only when profiles are on, and only then does the header of a page with a session cookie link to it.
There is no page for another person's profile and no list of profiles.

### 7.7. Account checks at sign-in

The identity provider says who a person is.
Whether that person may use this installation is a separate question, which the [account directory](03-bucket-layout.md#44-account-directory) answers ([ADR 0080](../adr/0080-account-provisioning.md), [ADR 0083](../adr/0083-account-suspension.md)).
A pod can therefore put two checks around the creation of a credential, admission before it and confirmation after it.
Ordinary logins can run without an account directory (Section 7.8).
Sign-ins for approvals, merges and SSH login keys require one.

Both checks get the configured issuer, the `sub` claim verbatim, the request ID and the ID token's `iat` without its fraction (Section 7.2).
Confirmation also gets the issue time in the ULID of the new token, session or confirmation, because later checks of the credential use that time.
Admission alone is not enough, because an administrator can suspend the person while the pod creates the credential.
Confirmation reads the account state again, without a cache, so it sees every suspension that was committed before that read.

- A pod MUST run both checks with the same policy in the token exchange (Section 7.3), every storage browser sign-in (Section 7.4) and session creation (Section 7.6), because a person refused by one could otherwise sign in through another.
- A pod MUST ask for admission after the ID token passes every check in Section 7.2 and before it creates a token, a session or a confirmation.
- A pod MUST ask for confirmation after it has created the credential and MUST NOT return the credential until it is confirmed.
- A pod MUST NOT return a credential when either check can't reach a decision.
- A pod MUST NOT log the subject or the email of a login that a check refused.

| Outcome of either check | Token exchange | Browser login | Session creation |
| --- | --- | --- | --- |
| Refused | 403 with `access_denied` | 403 HTML error page | 403 |
| No decision | 500 with `server_error` | 500 HTML error page | 503 |

A failed confirmation leaves the `TokenIssued`, `SessionGrant`, `ReviewGrant` or `SSHLoginIssued` audit event in place, and the session record too.
Such an event shows that a credential was created, and does not prove that anyone received it.

Exchanging a session for a token and ending a session are not sign-ins and run neither check.
A CLI refresh (Section 7.5) ends in a token exchange with a new ID token, so it runs both.

### 7.8. Turning accounts on

Accounts are off by default.
The operator turns them on with the pin of a [version 2](04-formats.md#595-version-2) account directory and the settings of its [recovery bucket](03-bucket-layout.md#45-account-recovery-bucket).
A pod without the pin runs none of the checks, so it still accepts a suspended person.
The operator therefore gives every pod the same settings.
Before turning accounts on or changing the provisioning mode, the operator drains the sign-ins and stops every pod with the old settings, because such a pod could still bind a person or return a credential that the new settings refuse.
Before a downgrade that removes these checks, the operator fences sign-ins and disables every still-suspended subject at its identity provider.
The operator carries forward revocation cutoffs for every affected subject, including reactivated accounts and all linked identities.
If the older release cannot enforce those cutoffs for every token and session, traffic stays fenced until all affected credentials expire ([ADR 0083](../adr/0083-account-suspension.md)).

The provisioning mode decides what admission does with a `<sub>` that has no binding ([ADR 0080](../adr/0080-account-provisioning.md)).

| Mode | Bound `<sub>` | `<sub>` without a binding |
| --- | --- | --- |
| `restricted`, the default | Admitted | Refused |
| `automatic` | Admitted | Bound to a new account and admitted |
| `disabled` | Admitted | Refused |

The directory holds no `<sub>` of more than 255 bytes ([Spec 4, Data formats](04-formats.md), section 5.9), which is also the limit of OpenID Connect.
Such a person is therefore refused in `restricted` and `disabled` mode.
In `automatic` mode the binding fails before anything is written, and that counts as no decision.

An operator can also bind a subject before sign-in in `restricted` or `automatic` mode ([Spec 3, Bucket layout](03-bucket-layout.md), section 4.4).
Admission does not look at suspensions, so confirmation refuses a suspended account in every mode.

A pod with the pin can also hold the client secret of the two active accounts routes ([Spec 13, Storage API](13-storage-api.md), sections 4.2 and 14.2).
It is 32 random bytes in unpadded base64url, and a second one can be set while it rotates.
The secret is optional, and a pod without it starts as usual and keeps those routes closed.

- A pod with the pin MUST run the check of Section 6.3, both checks of Section 7.7, and the caller's account lookup, both active accounts routes and the account suspensions and reactivations ([Spec 13, Storage API](13-storage-api.md), sections 4.1 to 4.3 and 14.2) against one shared state of the directory, because a rollback or a loss that one of them finds has to stop the others.
- A pod MUST refuse to start if the pin is malformed, if any setting is missing or unknown, or if an account setting is given without the pin.
  An ignored setting would leave the checks off without a sign of it.
- A pod MUST refuse to start if a client secret of the active accounts routes is unreadable or malformed, if one is given without the pin, or if the second is given without the first.
- A pod MUST refuse to start if a client secret of the active accounts routes equals a session secret or the browser client secret, because a leak of one would then open the other's routes too.
- If the pin names another issuer or other client IDs than the pod's OIDC settings, the pod MUST start, MUST answer every sign-in, human credential, account lookup, suspension and reactivation as if there were no decision, and MUST NOT read or write the directory or the recovery bucket.
  A stale configuration could otherwise bind a person under the wrong issuer.
  The other requests of service accounts, anonymous requests and the end of a session work as usual, because they don't depend on the directory.
  The pod doesn't contact the identity provider, so its browser login route answers with the 500 error page instead of a redirect.
- A pod MUST NOT bind a `<sub>` during a sign-in unless the mode is `automatic`.
- A pod MUST start to load the directory when it starts, apart from any request, and MUST NOT make its readiness or the requests of service accounts wait for it.
  An outage of the directory or the recovery bucket then stops people and not automation.

## 8. Authorization

Authorization combines a repository's visibility with the scopes carried by the principal.
Every repository starts private, every unrecognized visibility value fails closed to private, and unauthorized callers receive the same denial regardless of whether the target repository exists.

### 8.1. Visibility

Repository visibility is stored in `Manifest.visibility` (field 8 of `Manifest`, [Spec 4, Data formats](04-formats.md)) using the `Visibility` enum.

| Enum value | Integer | Effective visibility |
| --- | --- | --- |
| `VISIBILITY_UNSPECIFIED` | `0` | Private |
| `VISIBILITY_PRIVATE` | `1` | Private |
| `VISIBILITY_PUBLIC` | `2` | Public |
| Any other integer | Other | Private |

A repository is public if and only if `Manifest.visibility` equals `VISIBILITY_PUBLIC` (`2`).
Every other value, including `VISIBILITY_UNSPECIFIED` (`0`) and any unknown future value, MUST be treated as private so an older pod never exposes a repository whose visibility it does not recognize.
A newly created repository leaves `visibility` unset (`0`) and is therefore private.

Changing visibility accepts only `VISIBILITY_PRIVATE` or `VISIBILITY_PUBLIC` as the target, commits a `SetVisibility` WAL entry (field 19 of `Entry`) and a manifest compare-and-swap with no pack, treats an unset stored value as private for no-change detection and `SetVisibility.old`, and records any unknown stored value verbatim in `SetVisibility.old`.
Clients change visibility through the Storage API ([Spec 13, Storage API](13-storage-api.md)).

### 8.2. Scopes

A scope grants actions on one repository or on every repository of one organization, using the syntax `<org>/<repo>:<action>`.
One more scope, the literal string `host:admin`, grants the host-level administrative action and nothing else.
We keep the two apart so that a repository administrator can't issue tokens, and an administrator token used by mistake can't push.
It is not a security boundary against a leaked administrator token, because a host admin can issue a token with any repository scope through the Storage API ([Spec 13, Storage API](13-storage-api.md), section 11).
The API never issues `host:admin` itself.
Parsing compares the whole string with `host:admin` first, then splits at the first `:` and then at the first `/`.

- `<org>` MUST match `^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$` and MUST NOT be the reserved name `api` ([Spec 6, Names and repository creation](06-names.md)).
- `<repo>` MUST be `*` or match `^[a-z0-9][a-z0-9._-]{0,99}$` without ending in `.git`.
- `<action>` MUST be `read`, `write`, `admin`, `check` or `status`.
- For `status`, `<repo>` MUST NOT be `*`, so a single grant cannot cover all repositories in an organization.

There is no organization wildcard (`*/*`).
Every repository grant is bounded to a single organization.

Authorization knows three kinds of target.
A repository is `{org, repo}`.
An organization is `{org}` with no repository name, and only `Admin` applies to it, for creating a repository inside it.
The host is the empty target, and only `HostAdmin`, `ReadSelf`, `WriteSelf` and `ManageSSHKeys` apply to it.

When matching a `<org>/<repo>:<action>` scope against a repository or organization target and an action, all three conditions below MUST hold.

1. The scope's `<org>` equals the target `org` verbatim.
1. The scope's `<repo>` is `*` for an action that permits it, or the target is a repository and the scope's `<repo>` equals its `repo` verbatim.
1. The scope's `<action>` grants the requested action, as the table shows.

| Scope action | `Read` | `Write` | `Admin` | `Check` | `ReportStatus` |
| --- | --- | --- | --- | --- | --- |
| `read` | Yes | No | No | No | No |
| `write` | Yes | Yes | No | No | No |
| `admin` | Yes | Yes | Yes | No | No |
| `check` | No | No | No | Yes | No |
| `status` | No | No | No | No | Yes |

`check` and `status` grant separate reporting actions.
Neither `write` nor `admin` grants either action, because the author of a change could otherwise report its checks.
A reporter that has to read a private repository also needs a `read` scope.

A token scoped to one repository therefore can't create repositories, because only `<org>/*:admin` grants `Admin` on an organization.

An unparseable scope string grants nothing.
Scopes attached to the anonymous principal are ignored.
`host:admin` grants no repository action, and no repository scope grants `HostAdmin`.

### 8.3. Built-in authorizer

Authorization defines nine actions, `Read`, `Write`, `Admin`, `Check`, `ReportStatus`, `HostAdmin`, `ReadSelf`, `WriteSelf` and `ManageSSHKeys`.
On Git over HTTP endpoints ([Spec 8, Git over HTTP](08-git-http.md)), `git-upload-pack` ref advertisement and POST map to `Read`, and `git-receive-pack` ref advertisement and POST map to `Write`.
The active accounts route of the Storage API checks `Write` too, and needs a client secret of the forge besides the caller's token ([Spec 13, Storage API](13-storage-api.md), section 4.2).
`Admin` covers changes to a repository's settings, repository creation and the withdrawal of another person's approval ([Spec 13, Storage API](13-storage-api.md), section 4.6).
`Check` covers reporting the result of a status check for a commit ([Spec 13, Storage API](13-storage-api.md), section 4.9).
`ReportStatus` covers posting a Gitea commit status ([Spec 13, Storage API](13-storage-api.md#410-gitea-commit-statuses)).
These reports cannot satisfy a required check ([ADR 0131](../adr/0131-gitea-commit-statuses.md)).
An authorizer MUST NOT allow `Check` or `ReportStatus` to any principal whose subject isn't `serviceaccount:<name>` with a valid name, whatever its scopes, because a person could otherwise report a success for their own change.
`HostAdmin` covers actions on the host as a whole, such as creating an organization.
`ReadSelf` covers a caller reading its own identity or the Gitea compatibility version ([Spec 13, Storage API](13-storage-api.md), sections 4.1 and 4.10).
No scope grants `ReadSelf`, because the built-in authorizer allows it for every named principal.
A server MUST NOT let `ReadSelf` alone open any other route, because that would open the route to everyone who can sign in.
The access check of an approval in the browser asks for it too, but only together with `Read` and `Write` (Section 8.5).

`WriteSelf` covers a person changing what belongs to their own account, which today is their signer keys ([Spec 13, Storage API](13-storage-api.md), section 4.8).
The built-in authorizer allows it for a human whose token can write to some repository.
The tokens of a browser session only read, so a compromised forge can't change the accounts of its visitors.

`ManageSSHKeys` covers a person's own SSH login keys ([ADR 0135](../adr/0135-ssh-login-grants.md)).
A person who loses repository access still needs to revoke a key.
The built-in authorizer MUST allow `ManageSSHKeys` if and only if the target is the host and the principal is human, regardless of scopes.
The storage page uses it for the list and both form submissions (Section 8.14).

The built-in authorizer evaluates rules in the exact order below.

1. If the action and target don't fit together, deny.
   `HostAdmin`, `ReadSelf`, `WriteSelf` and `ManageSSHKeys` fit only the host target.
   `Admin` fits an organization or a repository.
   `Read`, `Write`, `Check` and `ReportStatus` fit only a repository.
   Any other action fits nothing.
1. If the target organization or repository name fails name validation, deny.
1. If the action is `Read` and the repository is public, allow for any caller including anonymous.
1. If the principal is anonymous, deny.
1. If the action is `ReadSelf`, allow.
1. If the action is `WriteSelf`, allow when the principal is a human who carries a valid repository scope with `write` or `admin`, and deny otherwise.
1. If the action is `ManageSSHKeys`, allow a human and deny everyone else.
1. If the action is `HostAdmin`, allow when the principal carries the scope `host:admin`, and deny otherwise.
1. If the principal is not a service account, deny `Check` and `ReportStatus`.
1. If any scope on the principal matches the target and action, allow.
1. Otherwise deny.

The authorizer contract distinguishes a denial (`false`) from an error.
An error means no decision, MUST be treated as a denial, and produces HTTP 500 at Smart HTTP.
The built-in authorizer itself never returns an error.

### 8.4. Git over HTTP check order

A Smart HTTP response MUST NOT reveal whether an unauthorized repository exists.
If a server answered 404 for missing names and 401 or 403 for private repositories, an unauthenticated or unauthorized caller could enumerate private repository names across organizations.

To allow anonymous reads on public repositories without leaking existence, the pod looks up the repository's manifest before running the authorizer, treats a missing or unreadable repository as private during the authorization decision, and reports lookup failures only after authorization succeeds.

```mermaid
flowchart TD
    route["Valid route and #lt;org#gt;/#lt;repo#gt;"]
    auth["Authenticate request"]
    lookup["Read name claim and manifest visibility"]
    authz["Authorize action on #lt;org#gt;/#lt;repo#gt;"]
    exists["Name exists and manifest readable"]
    r404["404 Not Found"]
    r401["401 Unauthorized (Basic realm)"]
    r403["403 Forbidden"]
    r500["500 Internal Server Error"]
    ok["Serve Git response (no-cache)"]

    route -->|"no"| r404
    route -->|"yes"| auth
    auth -->|"invalid, revoked or refused by the account check"| r401
    auth -->|"revocation or account check error"| r500
    auth -->|"ok or anonymous"| lookup
    lookup -->|"missing or unreadable as private"| authz
    authz -->|"error"| r500
    authz -->|"deny, anonymous"| r401
    authz -->|"deny, named"| r403
    authz -->|"allow"| exists
    exists -->|"missing"| r404
    exists -->|"unreadable"| r500
    exists -->|"ok"| ok
```

The concrete behavior on missing or corrupt repositories follows directly from this order.
For an unknown repository name, an anonymous caller receives 401, a named principal without a matching scope receives 403, and a named principal holding `<org>/*:read` receives 404 on `git-upload-pack` (403 on `git-receive-pack`).
For a repository whose manifest has an unknown schema version, an anonymous caller receives 401, while a named principal with a matching scope receives 500.

### 8.5. Access check of an approval in the browser

A person approves in the browser on a page that storage serves ([ADR 0091](../adr/0091-browser-approval.md#access-check)).
The page shows them their identity and a version of a repository that can be private, so storage checks all of their access before it reads either.
The routes that make the check are off by default (Section 8.8.2).

The check runs at two points, and they start from different values.

| | Callback of the sign-in | Every request and commit attempt after it |
| --- | --- | --- |
| Subject and scopes | From the verified ID token (Section 7.3) | From the confirmation cookie (Appendix A) |
| Issue time | The ID token's `iat` without its fraction | The time in the cookie's `token_id` |
| Token ID | None | The cookie's `token_id` |
| Expiry | Checked with the ID token (Section 7.2) | 30 minutes after the issue time |

The callback runs the check after admission (Section 7.7) and before it creates the token ID ([ADR 0109](../adr/0109-review-grant-event.md#when-it-is-written)).
The log then records no grant for a person who is refused here.
The ID token's `iat` stands in for the issue time, because no credential exists yet.

A pod checks in this order.

1. After the callback, the token ID is a ULID and the confirmation hasn't expired.
1. The subject isn't revoked for the issue time, and neither is the token ID if there is one (Section 6.2).
   At the callback, a `before` later than the current time also refuses the person, as in Section 7.2.
   The `iat` can be up to 1 minute ahead of the pod's clock, so a `before` between the two would revoke the confirmation as soon as it is issued.
1. The subject is a human with an active account that accepts the issue time (Section 6.3).
1. The names lead to a repository with the repository ID of the version, and its manifest can be read.
1. Authorization allows `Read` and `Write` on the repository, and `ReadSelf` on the host.

- A pod MUST NOT read a registration, a diff or the latest withdrawal for the page before every check has passed.
- A pod MUST make every check again for each request and for each compare-and-swap attempt of the approval, because access can end between two of them.
  That includes the expiry, because a confirmation that was valid when the request arrived can expire while the pod prepares the commit.
  The revocations and the account directory can be copies up to 10 seconds old, as for an access token.
- A pod MUST NOT tell apart a missing repository, one with another ID and a denied action, because the answer would show someone without access that the repository exists.
  As in Section 8.4, authorization decides first, and a failed read counts only for someone who has access.

An error at any step means no decision, and the person gets no access.

For the callback, the pod then looks up the latest withdrawal of the person's approval in the review index of the manifest that the check read.
A missing record means that there is no withdrawal only if the index is complete ([Spec 4, Data formats](04-formats.md), section 3.5.9).

- A pod MUST NOT treat an index that it can't use, or an invalid withdrawal record, as one without a withdrawal.
  The approval would then name none, and storage would refuse it although the person did nothing wrong.

The callback of a sign-in for a merge (Section 7.4.2) runs the same check with the names and the repository ID of the ticket, and looks up no withdrawal.
Section 8.10 has the checks after that callback.

### 8.6. Data of the approval page

After the access check, storage collects what the person has to see before they approve.
The forge can link to the wrong version or show a false diff, so nothing here comes from it.
Section 8.7 specifies the page that shows it, and Section 8.8 the route that serves it.

The data is the account ID and subject from the access check, the review marker, both full refs, both tips, the merge base and the latest withdrawal that the confirmation names.
The refs, tips and merge base are those of the registration ([Spec 4, Data formats](04-formats.md), section 3.5.8).
A person or a forge can have registered the version (Section 3.5.15 there), and the page takes the values in the same way for both.
The withdrawal comes from the sign-in, so an approval through an old page can't undo a withdrawal that the person hasn't seen.

The data also holds the patch from the registered merge base to the registered source tip, with renames detected.
It is Git's text for every change between the two commits, and an empty patch means that they hold the same files.
Git leaves out the content of a binary file, so the data lists the path of each file that Git reports as binary, with the old path of a renamed one.
That includes a binary file that only moved or changed its mode, which the patch itself doesn't call binary.
The list comes from the line counts that Git prints for every changed file, which are two decimal numbers, or two dashes for a binary file.
A file that only moved or changed its mode has a count too.
A path in the list is quoted and escaped if it holds a quote, a backslash or anything but printable ASCII.
Other characters can be invisible, look like each other or change the order in which a browser shows the path.
A path that starts or ends with a space is quoted too, because `logo.bin` and `logo.bin` with a space after it are two files that look the same.

- A pod MUST NOT return part of a patch, because the person would approve changes that they can't see.
- A pod MUST replace every bidirectional control character in the patch with U+FFFD, and MUST say in the data that it did, because these characters can make code appear in another order than it runs in.
- A pod MUST escape every character outside printable ASCII in the listed paths.
- A pod MUST quote a listed path that starts or ends with a space.

There is no patch if a branch isn't at its registered tip, because the repository can lack the commits by then.

The data also says whether the person may approve.
They may not in these cases, and the data then holds the reason.

- The version is stale, the person isn't independent, or another rule for approvals refuses them ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.5).
- The confirmation doesn't name the latest withdrawal, and the person has to sign in again.
- The patch is over 1 MiB (1,048,576 bytes) as Git prints it, or it isn't valid UTF-8.
  The data then holds no patch, and the person can still approve through the Storage API.
- Their approval counts already.
  It counts if it is later than their latest withdrawal, and their account still accepts the issue time of the credential that approved.

- A pod MUST take the refs, tips and merge base of the page from the registration, and MUST NOT take them from the request or the forge.
- A pod MUST make the access check again after it has collected the data and before it returns any of it, because Git can run for most of a minute in between.
- A pod MUST NOT say that the person may approve unless the data holds the whole patch.
- A pod MUST NOT return data for the page if Git fails to produce the patch or the list of binary files.
  A pod stops Git once the patch passes the limit, and that isn't a failure.
- A pod MUST NOT return data for the page if a line count is malformed, or if only one of Git's two outputs reports a change, because the page could then hide a change or leave out a binary file.
- A pod MUST NOT return data for the page if it can't read the registration or decide whether the person may approve.
  An error isn't a refusal, and the person could take it for one.

The answer is only advice.
The approval itself makes these checks again on the manifest that it replaces, except whether an approval counts already.
Only the page refuses for that reason.
The Storage API doesn't check whether the patch can be shown, because its client reads the patch in another way.
A new approval of the same version replaces the old one ([Spec 4, Data formats](04-formats.md), section 3.5.13).

### 8.7. The approval page

The page puts the data of Section 8.6 in front of the person, with a form that approves the version.
Storage serves it from the origin that also signs people in, and most of what it shows was written by somebody else.
The names and the patch must therefore stay text, and must look like what they are.
Section 8.8 specifies the route that serves it.

The page is a single HTML document without a script and without another file.
It shows the following.

- The account ID and subject of the person, because this sign-in can select another account than the one in the web UI.
- The name and ID of the repository, the IDs of the pull request and the version, both full refs, both tips and the merge base.
  Two versions can have the same refs and commits, and only the IDs tell them apart.
- The reason, if the person may not approve.
  If the patch can't be shown, the page also points to the Storage API.
- The path of each binary file, the whole patch, and a notice if bidirectional control characters in the patch were replaced.
- A link to `/<org>/<repo>/pulls/<pull_request_id>` on the configured origin of the forge.
  It is the only link.

A browser hides many characters, and shows a CR as a line break.
It also shows right-to-left letters in another order than the bytes have, so the refs `refs/heads/א/1` and `refs/heads/1/א` look the same.
The page therefore shows some characters as escapes, such as `\r`, `\x00` or `\u202e`.

In the subject and the refs, only printable ASCII stays as it is.
A backslash is shown as `\\`, and a byte that isn't UTF-8 as an escape such as `\xff`.
The patch has to stay readable, so it keeps letters of every script, backslashes and line feeds.
Its escapes are for the characters that aren't printable or that a browser doesn't show, such as variation selectors and fillers.
White space can also change what a file does.
A tab in a Makefile looks like spaces, and a space after the backslash at the end of a shell line stops the line from continuing.
The patch therefore shows a tab as `\t` and each space at the end of a line as `\x20`.
The space that Git puts in front of an unchanged line isn't part of the file, so it stays as it is when the line is empty.

Long lines wrap, because a person could miss text that needs scrolling.
The rest of a wrapped line can start with `-` or `+` and look like another line of the patch, so each line has a number and a row that continues one has none.

- A pod MUST escape every value on the page for HTML.
- A pod MUST escape a backslash and every character outside printable ASCII in the subject and the refs.
- A pod MUST escape every character of the patch that isn't printable, that Unicode lists as a default ignorable code point or that is U+2800 (the blank braille pattern), except line feeds.
- A pod MUST escape each space at the end of a line of the patch, except the one in the first column of an unchanged line.
- A pod MUST show where each line of the patch starts, so that the rest of a wrapped line can't pass for a line of its own.
- A pod MUST show each escape of a character in markup of its own, because a file can hold the text `\r` too.
- A pod MUST NOT put a form on the page if the data says that the person may not approve.
- A pod MUST NOT send any of the page if it can't render all of it, if a value of the form is missing, or if the data is for another version, person, credential or withdrawal than the confirmation.

The form sends a POST to `/-/review/confirm` with these fields.
All of them are hidden, and the person only presses the button.

| Field | Value |
| --- | --- |
| `form_token` | `form_token` of the confirmation |
| `operation_id` | `operation_id` of the confirmation |
| `account_id` | The account ID that the page shows |
| `marker` | The review marker in the data |
| `repository_id`, `pull_request_id`, `version_id` | The IDs that the page shows |
| `source_ref_raw`, `target_ref_raw` | The bytes of the full refs in padded base64, as in the Storage API, because a ref can hold bytes that a form can't send |
| `source_oid`, `target_oid`, `merge_base` | The commits that the page shows |
| `latest_withdrawal_seq` | The sequence in the confirmation in decimal, `0` if there is no withdrawal |

- The form MUST repeat every field of this table, so that storage can compare what the page showed with the cookie and the registration.
  A second tab replaces the cookie, and the form of the first one would otherwise approve what the second one shows.

The subject isn't a field.
The form token belongs to one confirmation, which names the subject.

- A pod MUST send all six headers below with the page.

- `Content-Type: text/html; charset=utf-8`
- `Cache-Control: no-store`
- `Referrer-Policy: no-referrer`
- `X-Content-Type-Options: nosniff`
- `X-Frame-Options: DENY`
- `Content-Security-Policy: default-src 'none'; style-src 'sha256-<hash>'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'`

`<hash>` is the base64 SHA-256 of the page's only style sheet, which is part of the document.
A browser then refuses any other style, and every script.
The status is 200, also for a page without a form.

### 8.8. Routes of the approval page

One route starts the sign-in for a version, another shows the page after it, and a third takes the form of the page.
All of them are on storage's own origin, which holds the login cookie and the confirmation cookie.
They are off by default (Section 8.8.2).

`GET /-/review/approve` is where a link from the forge leads.
Its query names the version, and the parameters are those of ADR 0091.

| Parameter | Value |
| --- | --- |
| `org`, `repo` | The names of the repository, by the rules of [Spec 6, Names and repository creation](06-names.md) |
| `repository_id`, `pull_request_id`, `version_id` | ULIDs of 26 uppercase characters |

If the query is in order, the pod starts a sign-in with a version 2 login state (Section 7.4) and replies with HTTP 302 to the IdP.

- A pod MUST refuse the query unless it holds each of the five parameters exactly once, in the form above, and nothing else.
  Two values for one name would leave open which version the person asked for.
- A pod MUST NOT look up the repository, the pull request or the version on this route, because nobody has signed in yet who may learn whether they exist.

`GET /-/review/confirm` shows the page to the person whom the callback sent there.
It takes no parameter.
The confirmation cookie names the person, the version and the withdrawal, and the pod checks the cookie (Appendix A.2) before it does anything else with the request.
It then checks access (Section 8.5), collects the data (Section 8.6) and replies with the page (Section 8.7).

- A pod MUST take the version and the person from the confirmation cookie alone, and MUST refuse a request that has a query string or more than one such cookie.
- A pod MUST NOT accept another credential on any of these routes.
  It ignores an `Authorization` header, a session and a login cookie, because none of them shows that the person signed in for this version.
- A pod MUST take a read slot for the Git commands of the page ([Spec 8, Git over HTTP](08-git-http.md), section 8.3), and MUST wait no longer than 30 seconds for each slot.
  The slots are the ones that fetches use, so the page can't start more Git processes than the pod allows.
- A pod MUST give the same 403 page on this route for every refusal by the account check, and MUST NOT say which one it was.
  A person who signed in for the first time can get it by mistake, because the pod's copy of the account directory can be up to 10 seconds old and lack their new account (Section 6.4).
  The page therefore suggests that a person who has signed in for the first time waits 10 seconds and reloads.
  The refusal leaves the confirmation cookie in place, so the reload needs no new sign-in while the confirmation is valid.
- An error page MUST NOT name the person, the repository or the version, or tell apart the cases for which Section 8.5 requires the same answer.

An error page has the headers of the callback's pages (Section 7.4), and the redirect to the IdP adds `Referrer-Policy: no-referrer` to `Cache-Control: no-store`.
Section 10 lists the statuses.

#### 8.8.1. Submitting the form

`POST /-/review/confirm` approves the version.
A valid cookie isn't enough for that, because another site could make the browser send the request, and a second sign-in could have replaced the cookie since the page was shown.
The form shows what the person saw, and the cookie shows who they are.

The pod checks the request in this order.

1. It comes from a page of storage's own origin.
1. The confirmation cookie is in order, as for the page.
1. The body is the form of Section 8.7.
1. The form repeats the values of the confirmation.
1. The access check of Section 8.5 passes, and the account ID in the form is the one that it finds.

The first check follows the rules for signing out of the web UI ([ADR 0075](../adr/0075-browser-sessions.md#logout-and-failure)).
The page sends `Referrer-Policy: no-referrer`, so a browser sends `Origin: null` with the form.

- A pod MUST refuse the form if an `Origin` header is neither `null` nor storage's own origin.
  With `Sec-Fetch-Site`, there has to be one such header with the value `same-origin`, and without it, one `Origin` header with storage's own origin.
- A pod MUST refuse a body that isn't `application/x-www-form-urlencoded`, is over 16 KiB (16,384 bytes) or isn't complete 30 seconds after the pod starts to read it.
- A pod MUST refuse the form unless it holds each field of Section 8.7 exactly once with a value, and nothing else.
  The refs have to be in canonical base64 and the sequence in canonical decimal, as the page writes them.
- A pod MUST refuse the form unless its form token, operation ID, repository ID, pull request ID, version ID and withdrawal are those of the confirmation, and MUST compare the form token in constant time.
  The form of an old tab then approves nothing after a new sign-in.
- A pod MUST refuse the form if the access check finds another account than the one in the form.
- A pod MUST NOT wait for the body of a request that it refuses before it reads the form.
- A pod MUST end the request if the form and the first access check together take longer than 60 seconds.
  The time limits of the approval start only after that check, so a slow object store could otherwise hold the request with no limit.

The pod then approves the version as [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.5, specifies, with the subject and the token ID of the confirmation.
That compares the marker, the refs and the commits in the form with the repository and the registration.
Every attempt makes the access check of Section 8.5 where Spec 5 requires a check of the caller.

- A pod MUST refuse a new approval from the form in each attempt if the page couldn't show the whole patch (Section 8.6).
  The page has no form then, but a person could write one by hand.

The operation ID comes from the confirmation, so sending the form again with the same cookie is the same operation.
The person then gets the first receipt, even if the approval counts already, is withdrawn, or a branch has moved.
They need the access of Section 8.5 for that too, and a confirmation that hasn't expired.
The reply says that the approval was recorded and gives the sequence of its entry.

- A pod MUST NOT say in that reply that the approval still counts.
  The receipt is of a past commit, and the approval can have stopped counting since.
- After an unknown outcome, a pod MUST NOT say that nothing was approved.
  The page tells the person to send the same form again.

#### 8.8.2. Turning the routes on

The operator turns on the three routes and the callback of Section 7.4.1 together, by giving every pod the forge's external URL.
Pages link back only to that URL.
The setting enables review in no repository, and it gives the forge no right.
A pod without it treats a path under `/-/review/` as a Git request.

The URL has the form of the public URL (Section 7.1), `https://<host>[:port]`.
A browser rewrites the host and the port of a URL before it uses them, and that decides which host gets a cookie and what an `Origin` header holds.
While the routes are on, the pod therefore reads both URLs as a browser does.

| Part | Accepted | Written as |
| --- | --- | --- |
| Host name | Labels of 1 to 63 ASCII letters, digits, hyphens and underscores, with no hyphen at either end and 253 characters in all, and optionally a final dot | In lower case |
| IPv4 address | Four decimal numbers without leading zeros, and optionally a final dot | Without the final dot |
| IPv6 address | Any spelling in brackets, without a zone | In the form of RFC 5952, but with an IPv4-mapped address in hexadecimal only |
| Port | 1 to 65535 | In decimal without leading zeros, and left out if it is 443 |

Storage's own origin (Section 8.8.1) and the links to the forge have the written form.

- A pod MUST refuse to start if the forge's URL is given but empty or malformed, or is given without OIDC login or without the account pin (Section 7.8).
  Without accounts, nothing would tell whether two logins are the same person.
- A pod MUST refuse to start if the forge's URL and the public URL have the same host, also with different ports.
  Cookies ignore ports, so a browser would send the confirmation cookie to the forge.
  Case, a final dot and the spelling of an IP address don't make two hosts different.
- A pod MUST refuse to start if the forge's URL is given and the host or the port of either URL isn't in the table.
  A browser reads `192.0.2.001`, `0xc0000201` and `192.0.513` as IPv4 addresses, so a comparison of the text would miss that two hosts are the same.
  A host that isn't ASCII has to be in its `xn--` form, because a browser encodes it before it compares.
  The pod checks for ASCII before it changes case, because Unicode lower case turns `İ` (U+0130) into an ASCII `i` and so into another host.

If the account pin disagrees with the OIDC settings (Section 7.8), the pod starts, but the routes start no sign-in and accept no confirmation.

### 8.9. Starting a sign-in for a merge

A merge in the browser begins with a ticket that the forge got from storage (Appendix B).
The forge sends the person to storage with it, and storage has them sign in for that one merge ([ADR 0092](../adr/0092-browser-merge.md#confirmation)).
This route only starts the sign-in.
The callback of Section 7.4.2 completes it, and Section 8.12 specifies the route of the page that asks the person to confirm the merge.
Browser merges are off by default, and the pod then answers 404 on this route.
The storage setting `-browser-merge` enables the ticket issuer, sign-in, callback and confirmation page together.

- A pod MUST refuse to start with `-browser-merge` unless both `-review-forge-url` and `-forge-clients-file` are set.
- A pod MUST refuse to start with `-browser-merge` unless it enforces ref policy on every merge.

`GET /-/review/merge` takes one parameter, `ticket`, which holds the ticket as Appendix B.2 encodes it.
The pod checks the ticket and starts a sign-in with a version 3 login state (Section 7.4), which holds the ticket's values.
It then replies with HTTP 302 to the IdP, with the redirect URI of an ordinary login.
Opening the link again before the deadline starts another sign-in, because a ticket merges nothing and storage keeps no record of it.

- A pod MUST NOT start a sign-in for any method but `GET`, including `HEAD`, because each start replaces the login cookie and so ends a sign-in in progress.
- A pod MUST refuse the query unless it holds `ticket` exactly once, with a value, and nothing else.
- A pod MUST NOT start a sign-in for a ticket that fails a check of Appendix B.2.
  The person would sign in for a merge that nobody asked for or that can no longer be confirmed.
- A pod MUST take the values of the merge from the ticket alone, and MUST ignore every other credential in the request.
  An `Authorization` header, a session or a confirmation cookie doesn't show that the forge asked for this merge.
- A pod MUST NOT look up the repository, the version or the forge client on this route, because nobody has signed in yet who may learn whether they exist.
- A log line, an error page or the URL of the IdP MUST NOT hold the ticket or a value of it.
  The reason for a refusal can quote the ticket, so the log has one fixed reason for all of them.

The browser keeps the login cookie, whose value anybody with access to that browser can decode.
It holds the IDs and the digest of the ticket, but not the ticket's MAC, so nobody can turn it back into a ticket.

The error pages and the redirect have the headers of the routes in Section 8.8.
Section 10 lists the statuses.

### 8.10. Data of the merge page

After the sign-in for a merge, storage decides whether the person may confirm it, and collects what they have to see first ([ADR 0092](../adr/0092-browser-merge.md#confirmation)).
The ticket shows only that the forge asked for a merge.
It leaves out the refs, the commits and the person, and covers them with the request digest.
Section 8.11 specifies the page that shows the data, Section 8.12 its route and that of its form, and Section 8.13 the commit.

A pod first checks that the forge client in the ticket may still act on the repository ID.
It then makes the access check of Section 8.5 with the names and the repository ID of the ticket, and last compares the ticket's deadline with the current time.
A forge client that may not act on the repository gives the same answer as a missing repository.
A passed deadline ends the confirmation as an expiry does.
The deadline comes last because the other checks take time.

- A pod MUST make all of these checks before it reads the registration, and again after it has collected the data and before it returns any of it.
  Git can run for most of a minute in between, and the forge starts to cancel the merge at the deadline.

The data is the account ID and subject from the access check, the whole merge binding ([Spec 4, Data formats](04-formats.md), section 3.5.10) and the patch of Section 8.6.

- A pod MUST take the refs, tips and merge base from the registration and the marker from its own records, and MUST NOT take them from the request or the forge.

A person or a forge can have registered the version ([Spec 4, Data formats](04-formats.md), section 3.5.15).
The forge client ID in the binding is the one in the ticket, also when another forge client registered the version.

The pod computes the request digest ([Spec 13, Storage API](13-storage-api.md), section 17) from these values, the IDs in the ticket and the person who signed in.

- A pod MUST NOT say that the person may merge unless this digest equals the one in the ticket.
  Another digest means that another person signed in, or that the forge asked for a version with other values.

The data also says whether the person may confirm the merge, and holds the reason if they may not.

- A pod MUST NOT say that the person may merge if the index has a receipt under the ticket's forge client ID and operation ID.
  If the digest in the receipt equals the one in the ticket, this merge or its cancellation has committed, and a cancellation leaves both branches where they were.
- A pod MUST NOT say that this merge has ended if the digest in that receipt differs from the one in the ticket.
  The forge used the operation ID for another merge, so the reason is a conflict, as for the merge itself ([Spec 13, Storage API](13-storage-api.md), section 4.7).
- A pod MUST NOT say that the person may merge if a rule for merges refuses it on the manifest that the data comes from.
  The rules are those of a new merge, which are admission, the ref policy with its approvals, required checks and signer pins (Section 9.2), and a fast-forward of a registered version that isn't stale ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.7).
- A pod MUST NOT say that the person may merge unless the data holds the whole patch.
  The limits of Section 8.6 apply, and there is no patch if a branch isn't at its registered tip.
- A pod MUST NOT return data for the page if it can't read the registration or decide whether the person may merge.
  That includes a receipt that breaks the rules of [Spec 4, Data formats](04-formats.md), section 3.5.11.
  An error isn't a refusal, and the person could take it for one.

The rules for who may approve don't apply.
The opener, whoever introduced the commits and a reviewer can all merge.

The answer is only advice.
The merge makes every check again on the manifest that it replaces (Section 8.13).
The data doesn't say whether the receipt would fit the manifest ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.3), which only the commit can tell.

### 8.11. The merge page

The merge page puts the data of Section 8.10 in front of the person, with a form that merges the version.
It is the page of Section 8.7 with other words, so a person who knows one can read the other.
Section 8.12 specifies the route that serves the page and takes its form.

The page shows the same account, repository, IDs, refs, commits and patch as the approval page, and links only to the pull request.
A merge moves a branch and an approval doesn't, so the title, the heading and the button name the merge.
The page also says that the merge, if the person confirms it, will be in the name of the account and move the target branch to the source commit.
The condition matters on a page without a form, where the person signed in may not be the one who asked for the merge.

If the person may not merge, the page gives the reason and the values that storage has registered.
If the patch can't be shown, it points to git for the patch and to the Forge API for another merge.
The forge has reserved the pull request for this merge by then, so the page says that another one has to wait until this one has ended.
A forge may not serve the route for merges ([Spec 14, Forge API](14-forge-api.md), section 6.23), so the page names the Forge API only as a possibility.

- A pod MUST follow the rules of Section 8.7 on escapes, line numbers and headers for this page too.
- A pod MUST NOT put a form on the page if the data says that the person may not merge.
- A pod MUST NOT put a form on the page unless the request digest of the values on the page equals the one in the ticket.
  The data already says whether the person may merge, and this check keeps a mistake there from offering a merge that the forge didn't ask for.
- A pod MUST NOT send any of the page if it can't render all of it, if a value of the form is missing, or if the IDs, the forge client, the digest, the person or the credential in the data differ from those of the confirmation.

The form sends a POST to `/-/review/merge/confirm` with these hidden fields.

| Field | Value |
| --- | --- |
| `form_token` | `form_token` of the confirmation |
| `operation_id`, `forge_client_id` | The IDs in the ticket |
| `request_digest` | The digest in the ticket as 96 lowercase hex digits, as in the Storage API |
| `account_id` | The account ID that the page shows |
| `marker` | The review marker in the data |
| `repository_id`, `pull_request_id`, `version_id` | The IDs that the page shows |
| `source_ref_raw`, `target_ref_raw` | The bytes of the full refs in padded base64 |
| `source_oid`, `target_oid`, `merge_base` | The commits that the page shows |

- The merge form MUST repeat every field of this table, so that storage can compare what the page showed with the cookie and the registration.

These are all the values of the merge binding except the subject, which the form token and the digest cover.
The status is 200, also for a page without a form.

### 8.12. Route of the merge page

`GET /-/review/merge/confirm` shows the page to the person whom the callback of Section 7.4.2 sent there.
It takes no parameter.
The route is off together with the one of Section 8.9, and a pod then answers 404.

The cookie `__Host-margit-review-merge` names the person and the merge, and the pod checks it (Appendix C.2) before it does anything else with the request.
It then collects the data with the checks of Section 8.10 and replies with the page of Section 8.11.
Showing the page writes nothing, so the person can reload it until the deadline.

- A pod MUST refuse every method but `GET` and `POST` on this route, including `HEAD`, before it reads the cookie.
  A `HEAD` would run every check and Git for a page that nobody sees.
  Section 8.12.1 specifies the `POST`.
- A pod MUST take the merge and the person from the merge confirmation cookie alone, and MUST refuse a request that has a query string or more than one such cookie.
- A pod MUST NOT accept another credential on this route.
  It ignores an `Authorization` header, a session, a login cookie and the confirmation of an approval, because none of them shows that the person signed in for this merge.
- A pod MUST take a read slot for the Git commands of the merge page, by the rules of Section 8.8.
- A pod MUST give the same 404 page for a missing repository, a repository without access and a forge client that may not act on the repository.
- A pod MUST give the same 403 page on the route of the merge page for every refusal by the account check, and MUST NOT say which one it was.
  The page suggests a reload after a first sign-in, for the reason in Section 8.8.
- An error page of this route MUST NOT name the person, the repository, the version or the forge client.
- A log line about a merge confirmation that fails a check of Appendix C.2 MUST NOT hold the cookie or a value of it.
  The reason for a refusal can quote the cookie, so the log has one fixed reason for all of them, as in Section 8.9.

The error pages have the headers of the routes in Section 8.8.
Section 10 lists the statuses.

#### 8.12.1. Submitting the merge form

`POST /-/review/merge/confirm` commits the merge.
A second sign-in can have replaced the cookie since the page was shown, and another site can make a browser send a request, so the cookie alone isn't enough.

The pod checks that the request comes from storage's own origin, then the merge confirmation cookie, and then the form.
Only after that does it commit the merge as Section 8.13 specifies, which checks the forge client, access and the deadline.

- A pod MUST apply the rules of Section 8.8.1 on the origin, the media type, the size and the time of the body, and on not waiting for it, to the merge form too.
- A pod MUST refuse the merge form unless it holds each field of Section 8.11 exactly once with a value, and nothing else.
  The refs have to be in canonical base64 and the digest in lowercase hexadecimal, as the page writes them.
- A pod MUST refuse the merge form unless its form token, IDs, forge client ID and request digest are those of the confirmation, and MUST compare the form token in constant time.
- A pod MUST refuse the merge form unless its request digest is the one computed from the values in the form and the subject of the confirmation.
  The cookie doesn't hold the account, the marker, the refs or the commits, but the digest covers them all.
  Section 8.13 then compares the same digest with the registration and the account that signed in, so the three agree.

The answer depends on what storage knows about the merge.

| Result | What the page says |
| --- | --- |
| A receipt that the merge committed | The merge is committed, with the sequence of its entry |
| A receipt that the merge was cancelled | The merge was cancelled and moved no branch, with the sequence of the cancellation |
| An unknown outcome | It is unknown whether the version was merged, the merge is still pending, and the person can send the same form again |
| A refusal | This request merged nothing, with the reason |

- A pod MUST NOT say that a merge is committed unless a receipt says so.
  The receipt of a cancellation answers the same operation ID, and an error is no receipt.
- After an unknown outcome of a merge, a pod MUST NOT say that nothing was merged.
- A pod MUST NOT say in the reply to a merge form that the target branch is still at the source commit.
  The receipt is of a past commit, and the branch can have moved since.
- A pod MUST escape a reason on an answer to the merge form by the rules of Section 8.7 for refs, because a reason can name one.
  Each escape has markup of its own there too, so a ref that holds the text of an escape can't pass for another one.

If admission finds that the person has no write access, the answer is the 404 page of Section 8.12 and not a refusal with a reason.
The access check can pass right before access ends, and the reason of admission names the repository.

A refusal speaks only of its own request, because another send of the same form can have committed.
It ends nothing for the forge, which keeps the merge pending until it has a receipt ([ADR 0107](../adr/0107-merge-manifest-cap.md#refusal-and-retries)).
After the deadline the cookie no longer works, and the pull request shows the result once the forge has it.

### 8.13. Committing a confirmed merge

A person confirms the merge with the form of Section 8.11, and storage then commits it under the name of the person who signed in.
Nothing that the page found still has to hold, because a branch can move, an approval can be withdrawn and access can end while the person reads.
The commit therefore repeats all of it.
Section 8.12.1 specifies the route that takes the form, with its checks of the origin, the cookie and the form.

The merge follows [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.7, with its limits on attempts and time.
The confirmation takes the place of the access token, and the ticket that of the forge credential.

- A pod MUST check the forge client, the access of Section 8.5 and the deadline, as for the page, in every attempt before it reads the registration and again before it calls for the commit.
  The answer of an earlier attempt or of the page doesn't count, and a receipt needs these checks too.
- In every attempt, a pod MUST build the merge binding from its own records as for the page, and MUST refuse the merge before it looks for a receipt unless the digest of the binding equals the one in the ticket.
  The registration, the marker and the account are then the ones that the forge named and the page showed.
- Without a receipt, a pod MUST apply every rule for a new merge in every attempt, on the manifest that the compare-and-swap replaces.
  If a withdrawal that commits first leaves too few approvals, it stops the merge, and so does a required check that no longer succeeds.
  Other withdrawals and the results of checks that no rule requires don't.
- Without a receipt, a pod MUST refuse the merge in each attempt if the page couldn't show the whole patch (Section 8.6).
  The page has no form then, but a person could write one by hand.

The deadline is checked before the commit begins, and the compare-and-swap can land after it.
That is safe, because the cancellation that the forge sends after the deadline has the same operation ID, and only one of the two can commit.

The operation ID comes from the ticket, so sending the form again with the same cookie is the same operation.
The person gets its receipt, also if a rule would refuse the merge by then.
The receipt can say that the merge was cancelled.
A refusal or an unknown outcome leaves the merge pending for the forge.

### 8.14. SSH login key page

Signing in alone grants no Git access.
The person sees the exact grant on storage before adding or renewing a key ([ADR 0135](../adr/0135-ssh-login-grants.md)).
The page and the SSH listener are off by default and turn on together ([Spec 15, Git over SSH](15-git-ssh.md#7-startup-and-shutdown)).

`GET /-/ssh/login` starts the fresh sign-in in Section 7.4.3.
`GET /-/ssh/keys` redirects there with 303 if the cookie is missing.
Otherwise it lists the account's keys with their types, fingerprints, grant scopes and expiry or revocation status.
Neither route takes a query string or a bearer credential.
The pages forbid caching, framing, scripts and referrers.

- With these routes enabled, storage MUST return 503 for requests under `/-/ssh/` while it has no verified registry epoch.
- For the list and both form submissions, storage MUST verify the single `__Host-margit-ssh` cookie, check token and subject revocations and require the same active account, registry epoch and host action `ManageSSHKeys`.
- Storage MUST show and change only keys belonging to that account, even if another account knows their fingerprints and event IDs.
- Every POST MUST pass the origin check of Section 8.8.1 and supply one `application/x-www-form-urlencoded` body of at most 64 KiB within 30 seconds.

The first POST to `/-/ssh/keys` prepares a change and writes nothing.
The body carries `action` and the fields for that action, each once and no others.

| Action | Other fields |
| --- | --- |
| `add` | `public_key` in OpenSSH format and `proof` in SSHSIG armor |
| `renew`, `revoke` | `fingerprint` and the current `event_id` (Appendix D.3) |

- Before preparing an addition, storage MUST verify possession of a key enabled for SSH login by checking its signature in the `margit-ssh-login` namespace over `margit-ssh-login-v1`, the storage origin and the account ID, each followed by LF.
  This proof cannot register a commit signing key.
- The confirmation page MUST show the subject, account, action and fingerprint and the exact scopes and expiry of the grant to install or remove, if any.

The second POST sends the five fields in Appendix D.3 as `action`, `fingerprint`, `algorithm`, `rsa_bits` and `event_id`, plus `form_token`.
A signed addition binds the result of the proof check, so the browser need not send the key or proof again.

- Storage MUST verify the form token against the current cookie and submitted fields, refuse a disabled key type on addition and recheck access on each write attempt.

The [registry writer](03-bucket-layout.md#411-ssh-login-keys) checks ownership, capacity and the event or absence of the key on each attempt.
A grant ends eight hours after `signed_in_at` and renewal needs a later sign-in.
An owner can revoke permanently even without Git scopes or room for another key.

### 8.15. OpenFGA model

margit includes an OpenFGA schema 1.1 model as a JSON request body for `WriteAuthorizationModel`.
The server does not use it to authorize requests.

The table lists the stored tuple forms.
`<account>`, `<org>`, `<team>`, `<repo>` and `<event>` are ULIDs for a human account, organization, team, repository and audit event, respectively.
`<name>` is the team name and `<role>` is `reader`, `writer` or `admin`.

| User | Relation | Object |
|---|---|---|
| `user:*` | `initialized` | `organization:<org>` |
| `revision:<event>` | `revision` | `organization:<org>` |
| `user:<account>` | `owner` or `ordinary_member` | `organization:<org>` |
| `organization:<org>` | `organization` | `team_name:<org>/<name>` |
| `organization:<org>` | `organization` | `team:<team>` |
| `team_name:<org>/<name>` | `name` | `team:<team>` |
| `user:*` | `active` | `team:<team>` |
| `user:<account>` | `assigned_member` | `team:<team>` |
| `user:<account>` | `direct_<role>` | `repository:<org>/<repo>` |
| `team:<team>#member` | `team_<role>` | `repository:<org>/<repo>` |

The name reservation omits the team ID so two teams claiming the same name in one organization produce the same tuple.
Both organization roles imply membership.
A team member needs an assignment, an active team and membership in the team's organization.

The repository owner tuple `(organization:<org>, organization, repository:<org>/<repo>)` is contextual, never stored.
The model cannot compare the team's organization ID with the repository owner's ID.
An account inherits a team grant only if it also belongs to the repository's organization.
A direct grant needs no membership.
The `granted_<role>` relations combine both sources, with admin implying writer and writer implying reader.
The relations `can_read`, `can_write` and `can_admin` each require the corresponding grant and the `initialized` marker on the contextual owner.

## 9. Admission

Repository authorization checks whether a principal may invoke `git-receive-pack` on a repository, while push admission inspects the push itself before any object is uploaded to the bucket.
Running admission inside the pod while the `pre-receive` hook waits keeps credentials inside the pod and out of the hook process environment.

Admission runs once per push, after Git has received the pack into quarantine and run `fsck` on it, and after the pod has parsed the ref-update lines delivered by `pre-receive` ([Spec 8, Git over HTTP](08-git-http.md)).
It runs before ref-name validation, object-type checks, connectivity checks, no-op filtering, and any bucket upload or manifest compare-and-swap.
A malformed ref-update line fails before admission with `margit: push refused: malformed ref update "<line>"` for an unsigned push or `margit: push certificate refused` for a signed one.

The pod passes an `AdmissionRequest` protobuf message to the admission policy.

```protobuf
message AdmissionRequest {
  uint32 schema_version = 1;
  string repo_id = 2;
  string org = 3;
  string repo = 4;
  Principal principal = 5;
  repeated RefUpdate updates = 6;
  Visibility visibility = 7;
}
```

| Field | Contents |
| --- | --- |
| `schema_version` | MUST be `1`. Readers MUST refuse any other value. |
| `repo_id` | Immutable repository ULID. |
| `org`, `repo` | URL organization and repository names after `.git` stripping. |
| `principal` | Authenticated `Principal` unchanged, including `token_id`. |
| `updates` | Every parsed `RefUpdate` (`ref`, `old_oid`, `new_oid`, [Spec 4, Data formats](04-formats.md)) in Git's order, including no-op deletes and unvalidated ref names. The all-zero Git OID becomes an empty string. |
| `visibility` | Raw `Visibility` value from the manifest snapshot reconciled under the exclusive push lock. |

Quarantined Git objects are not passed in `AdmissionRequest`.

The current admission policy runs one check, authorizing `Write` on `{org, repo, public = (visibility == VISIBILITY_PUBLIC)}` with the same built-in authorizer used at Smart HTTP.
Admission has three outcomes, and any error that is not an explicit denial MUST fail closed.

- Allowed lets the push proceed to certificate verification (Section 9.3) when signed, then ref-name validation, connectivity checks and bucket commit.
- Denied refuses the push, exits the `pre-receive` hook with status 1, and sends the denial text to the Git client as `remote:` lines.
  When the write-access check denies a push, the client receives `margit: push: admission: denied: no write access to <org>/<repo>`.
- No decision (any other error, including an authorizer error or unknown `schema_version`) refuses the push, exits the hook with status 1, and sends only `margit: the push failed` to the client.

Because admission runs before any bucket upload, both denied and no-decision outcomes leave the bucket unchanged.

### 9.1. Ref policy on a push

Write access alone lets a caller force-push or delete any branch.
A ref policy ([Spec 4, Data formats](04-formats.md), section 3.6) takes that away for the branches it names, from every caller.
The check has no input that says who pushes, so not even an administrator passes a rule.
An administrator has to change the policy, and that leaves an entry in the log.

- The pod MUST check every ref update of a push against the `ref_policy` of the manifest that the push replaces, after Git's object checks and before it uploads anything ([Spec 8, Git over HTTP](08-git-http.md), section 6.2).
  Updates include deletes of refs that don't exist.
- A rule applies to the ref whose name equals its `ref` byte for byte, and a ref without a rule needs no check.

A branch with SSH signer pins also needs the signature checks below.

| Update of a branch with a rule | `required_approvals` is `0` and `required_checks` is empty | `required_approvals` is `1` or more, or `required_checks` isn't empty |
| --- | --- | --- |
| Fast-forward | Allowed | Refused |
| Create | Allowed without signer pins | Refused |
| Not a fast-forward | Refused | Refused |
| Delete, also of a branch that doesn't exist | Refused | Refused |

A branch with required checks moves only through a merge, even at `0` approvals ([ADR 0098](../adr/0098-required-status-checks.md#rule)).
The pod doesn't look up check results on a push, so it refuses the push also when every check has succeeded.

An update is a fast-forward when the old commit is the new one or an ancestor of it.
Git decides that, with `git merge-base --is-ancestor`.
Exit status 0 means yes and 1 means no, and any other result means that Git couldn't tell.
A sandbox that fails to start Git exits with a status other than 0 and 1, because a Git that never ran has given no answer.

- The pod MUST refuse the whole push if the policy refuses one of its updates.
  A push is one entry and one compare-and-swap, so the allowed updates can't land without the refused one.
- The pod MUST refuse the push if the policy is invalid or if Git can't decide whether an update is a fast-forward.
  Otherwise a damaged policy, or a rule from a newer release, would leave its branch open.

A refusal by a rule is a denial, and its text reaches the client.
If this check finds an invalid policy or can't decide the ancestry, that is no decision, so the client sees only `margit: the push failed`.
A policy that makes the manifest unreadable fails the request before this check runs, so a caller with write access gets HTTP 500 instead (Section 10).

For a policy without pins, a push that loses its compare-and-swap keeps the answer only while the policy has the same `revision` ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 6.1).

A signer pin names a key and the human account that owns it ([ADR 0134](../adr/0134-required-ssh-signatures.md)).
Who pushes or merges has no bearing on which signatures qualify.

- The pod MUST refuse creation of a branch with signer pins.
- For each branch with pins, the pod MUST verify a signature by a pinned key still registered to the listed active account on every newly reachable commit.
  Walk from the new tip, excluding only commits reachable from this branch's old tip.
  Include merges, their side histories and commits already on another ref.
  Read the complete commits and verify their signatures as in [Spec 7, Signatures](07-signatures.md), section 10, ignoring dates and any displayed result.
- The pod MUST refuse the update if signature work exceeds 1,000 branch and commit pairs, 8 MiB of `git cat-file --batch` output or 10 seconds per attempt.
  The limits cover all branches together and include waiting for one of four slots per pod for the trust reads.
  An earlier request or retry deadline still applies.
- The pod MUST repeat the live trust checks on every attempt, even at the same policy revision.
  Read and verify `auth/signer-keys` afresh, confirm `auth/accounts` for the same directory and check that the signer registry still has the same object version.
  Removal or suspension after the corresponding read can let that attempt finish.

Missing evidence or a failed check refuses the entire update without identifying a signer.

`-required-ssh-algorithms` takes a comma-separated list of [SSH signature formats](../adr/0104-ssh-commit-signatures.md#algorithms).
For example, `rsa-sha2-256` and `rsa-sha2-512` are distinct formats even though both use `ssh-rsa` keys.

- The pod MUST refuse to start if `-required-ssh-algorithms` appears more than once or lists an empty, repeated or unsupported format.
- For rules with pins, the pod MUST use exactly the listed signature formats on pushes and merges, allowing none if the flag is absent.
- Operators MUST record each change to this list and use `Recreate` with identical settings on every storage pod.
  During a rolling change, the same push could pass on one pod and fail on another.

An admin sets the policy through the Storage API ([Spec 13, Storage API](13-storage-api.md), section 6.3), and a new policy applies from the next commit.
It doesn't judge what a branch already holds.

### 9.2. Ref policy on a merge

A branch that requires approvals or checks moves only through a merge, so the merge has to show that it has them.
A merge ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.7) passes the same admission as a push of the same ref update, with the person who merges as the principal.
Then the pod checks the rule of the target branch ([ADR 0093](../adr/0093-ref-policy.md#rules)).
No role passes a rule here either.
[Spec 13, Storage API](13-storage-api.md), section 4.7, has the route.

- The pod MUST check a merge against the `ref_policy` of the manifest that the merge replaces, in every attempt and before it uploads anything.

When the target branch has signer pins, each new merge attempt also has to pass the signature checks of Section 9.1.
Replaying a receipt makes no new admission decision.

| Merge into a branch with a rule | Result |
| --- | --- |
| Not a fast-forward | Refused |
| Fast-forward, `required_approvals` is `0` and `required_checks` is empty | Allowed |
| Fast-forward, `required_approvals` is `1` or more or `required_checks` isn't empty | Allowed with at least that many approvals and a `success` for every required check |

Git decides whether the merge is a fast-forward, as for a push.
The approvals are those that count under [Spec 4, Data formats](04-formats.md), section 3.5.14.

- The pod MUST refuse a merge into a branch with required checks unless the review index of the manifest that the merge replaces holds a result with the state `success` for each required `context` and `reporter` and the exact source commit.
  A check name doesn't show who reported it, so the result of another reporter never counts ([ADR 0098](../adr/0098-required-status-checks.md#rule)).
  The index holds only the current result, so a newer `pending` or `failure` takes an earlier `success` away.
- The pod MUST refuse the merge if the policy is invalid, if Git can't decide the ancestry, or if the number of approvals or the result of a required check is unknown.
  A result is unknown if a node on its path in the index can't be read or its record is invalid.

A missing result, or one in any state other than `success`, is a denial, and its text names the check and the reporter.
An unknown result is no decision.

A branch without a rule needs neither Git nor approvals for this check, but the merge must still be a fast-forward of a registered version.

### 9.3. Push certificates

A [signed push](08-git-http.md#611-push-certificates) binds the update lines to the authenticated account.
The `pusher` and `pushee` headers supply no authority.
Storage checks the certificate after admission, before dropping any no-op deletes or uploading anything.

- The pod MUST verify the SSH signature in the `git` namespace over the exact certificate bytes before the signature armor and require the signature format on the `-push-cert-signatures` list.
  The signature rules of [Spec 7, Signatures](07-signatures.md#102-the-signature) apply, including verification of both halves of a composite.
  This list is independent of the formats allowed for branch rules.
- On every commit attempt the pod MUST confirm that the human account checked at authentication is active and still owns the registered signing key.
  Use the live trust reads of Section 9.1 even on a branch without pins.
- The pod MUST refuse the push if the certificate checks take more than 10 seconds or run past an earlier request or retry deadline.
  This includes the wait for one of the four slots shared with Section 9.1.

Missing evidence or a failed check refuses the push with `margit: push certificate refused` on the first attempt.
A failed recheck on a newer manifest leaves the push in conflict ([Spec 5, The write-ahead log and commit protocol](05-wal.md#61-retrying-on-the-newer-manifest)).

## 10. HTTP status behavior

Plain-text error responses on Smart HTTP endpoints carry `Content-Type: text/plain; charset=utf-8`, `X-Content-Type-Options: nosniff`, and the status text followed by a newline.
The table below lists Smart HTTP outcomes in evaluation order.

| Situation | Status | Headers and body |
| --- | --- | --- |
| Route or repository name invalid | 404 | Plain-text body `404 page not found` |
| Credentials present and fail (any token check, revoked, refused by the account check, multiple `Authorization` headers, header over 8192 bytes, unsupported scheme, or empty header) | 401 | `WWW-Authenticate: Basic realm="margit"`, plain-text body `Unauthorized` |
| Internal authentication error (revocations unreadable or unknown schema version, or an account check that can't decide) | 500 | Plain-text body `Internal Server Error` |
| Authorizer error | 500 | Plain-text body `Internal Server Error` |
| Denied, anonymous caller | 401 | `WWW-Authenticate: Basic realm="margit"`, plain-text body `Unauthorized` |
| Denied, named principal | 403 | Plain-text body `Forbidden` |
| Allowed, repository name missing | 404 | Plain-text error body |
| Allowed, name claim or manifest unreadable | 500 | Plain-text error body |
| Allowed, invalid request headers or body | 415, 413, or 400 | [Spec 8, Git over HTTP](08-git-http.md) |
| Allowed, repository ready | 200 | `Cache-Control: no-cache`, Smart HTTP response ([Spec 8, Git over HTTP](08-git-http.md)) |

OIDC endpoints under `/-/auth/` ignore `Authorization` and return JSON or HTML depending on the endpoint.
The session routes under `/-/sessions` take the forge's secret there and have their own statuses ([Spec 13, Storage API](13-storage-api.md), section 14).
The callback rows that don't name a kind of sign-in apply to every kind.
Once the callback has accepted the cookie of a sign-in for an approval, merge or SSH login keys, its error page asks the person to open that link again, in place of the link to `/-/auth/login` in those rows (Section 7.4).
With a missing or refused cookie, the page has the link for every kind.

| Situation | Status | Headers and body |
| --- | --- | --- |
| `GET /-/auth/config` after discovery | 200 | `Content-Type: application/json`, `Cache-Control: no-store`, JSON config object |
| `GET /-/auth/config` when the account pin disagrees with the OIDC settings | 500 | `Content-Type: application/json`, `Cache-Control: no-store`, `{"error":"server_error"}` |
| `POST /-/auth/token` with query string, wrong media type, body over 16384 bytes, malformed form body, duplicate or unknown parameter, missing `grant_type`, empty `subject_token`, or wrong `subject_token_type` | 400 | `Content-Type: application/json`, `Cache-Control: no-store`, `{"error":"invalid_request"}` |
| `POST /-/auth/token` with a present `grant_type` other than token exchange | 400 | `Content-Type: application/json`, `Cache-Control: no-store`, `{"error":"unsupported_grant_type"}` |
| `POST /-/auth/token` with an invalid ID token or token-issuing failure | 400 | `Content-Type: application/json`, `Cache-Control: no-store`, `{"error":"invalid_grant"}` |
| `POST /-/auth/token` refused by an account check (Section 7.7) | 403 | `Content-Type: application/json`, `Cache-Control: no-store`, `{"error":"access_denied"}` |
| `POST /-/auth/token` with IdP or JWKS unavailable, revocations error, audit write failure, no decision from an account check, or aborted request | 500 | `Content-Type: application/json`, `Cache-Control: no-store`, `{"error":"server_error"}` |
| `POST /-/auth/token` valid exchange | 200 | `Content-Type: application/json`, `Cache-Control: no-store`, RFC 8693 JSON token response |
| `GET /-/auth/login` normal redirect | 302 | `Cache-Control: no-store`, `Set-Cookie` for `__Host-margit-login`, `Location` at IdP `authorization_endpoint` |
| `GET /-/auth/login` with an account pin mismatch or cookie sealing failure | 500 | HTML error page with callback security headers |
| `GET /-/auth/callback` with missing or invalid cookie, mismatched `state`, malformed query string, `error` parameter (even an empty one), empty `code`, code-exchange failure, missing `id_token`, invalid ID token, or issuing failure | 400 | HTML error page with callback security headers and link to `/-/auth/login` (cookie cleared once `state` matches) |
| `GET /-/auth/callback` refused by an account check (Section 7.7) | 403 | HTML error page with callback security headers and link to `/-/auth/login` (cookie cleared) |
| `GET /-/auth/callback` with an account pin mismatch before code exchange, JWKS unavailable, revocations error, audit write failure, no decision from an account check, or aborted request | 500 | HTML error page with callback security headers and link to `/-/auth/login` (cookie cleared) |
| `GET /-/auth/callback` valid ordinary login | 200 | HTML page displaying the token once with callback security headers (cookie cleared) |
| `GET /-/auth/callback` of a sign-in for an approval, with a subject that the access check (Section 8.5) finds revoked, or a value that can't go into the confirmation | 400 | HTML error page with callback security headers (cookie cleared) |
| `GET /-/auth/callback` of a sign-in for an approval, with no account at the access check, or one that doesn't accept the sign-in | 403 | HTML error page with callback security headers (cookie cleared) |
| `GET /-/auth/callback` of a sign-in for an approval, without access to the repository, or with no such repository | 404 | HTML error page with callback security headers, the same for both (cookie cleared) |
| `GET /-/auth/callback` of a sign-in for an approval, with no account directory or no decision from the access check | 500 | HTML error page with callback security headers (cookie cleared) |
| `GET /-/auth/callback` valid sign-in for an approval | 303 | `Location: /-/review/confirm`, `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `Set-Cookie` for `__Host-margit-review` (login cookie cleared) |
| `GET /-/auth/callback` for SSH login keys with invalid `auth_time`, a mismatched or unavailable epoch, a revoked login or an expired confirmation | 400 | HTML error page with callback security headers (login cookie cleared) |
| `GET /-/auth/callback` for SSH login keys without an account directory or with a registry read error | 500 | HTML error page with callback security headers (login cookie cleared) |
| `GET /-/auth/callback` valid sign-in for SSH login keys | 303 | `Location: /-/ssh/keys`, `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `Set-Cookie` for `__Host-margit-ssh` (login cookie cleared) |

The routes under `/-/review/` (Section 8.8) ignore `Authorization` too.
Every error page there has the callback's security headers.

| Situation | Status | Headers and body |
| --- | --- | --- |
| `GET /-/review/approve` with a missing, repeated, unknown or malformed parameter | 400 | HTML error page |
| `GET /-/review/approve` with an account pin mismatch or cookie sealing failure | 500 | HTML error page |
| `GET /-/review/approve` normal redirect | 302 | `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `Set-Cookie` for `__Host-margit-login`, `Location` at IdP `authorization_endpoint` |
| `GET /-/review/confirm` with a query string, or with a confirmation that is missing, repeated, invalid, expired or revoked | 400 | HTML error page that asks the person to open the link again |
| `GET /-/review/confirm` with no account, one that doesn't accept the sign-in, or another account at the second access check | 403 | HTML error page, the same for all three, that suggests a reload after 10 seconds to a person who signed in for the first time |
| `GET /-/review/confirm` without access to the repository, or with no such repository | 404 | HTML error page, the same for both |
| `GET /-/review/confirm` for a version that isn't registered | 404 | HTML error page that says so, only after the access check has passed |
| `GET /-/review/confirm` where review is off or has ended | 409 | HTML error page |
| `GET /-/review/confirm` without a read slot in time | 429 | HTML error page, `Retry-After: 10`, `Connection: close` |
| `GET /-/review/confirm` that takes longer than 60 seconds to prepare, or whose client has left | 503 | HTML error page |
| `GET /-/review/confirm` with no decision, or a page that can't be shown whole | 500 | HTML error page |
| `GET /-/review/confirm` | 200 | The page with the headers of Section 8.7 |
| `POST /-/review/confirm` that doesn't come from storage's own origin | 403 | HTML error page |
| `POST /-/review/confirm` with a query string, or with a confirmation that is missing, repeated, invalid, expired or revoked | 400 | HTML error page that asks the person to open the link again |
| `POST /-/review/confirm` with a body that isn't the form or isn't complete within its 30 seconds, or a form of another confirmation or account | 400 | HTML error page that asks the person to open the link again |
| `POST /-/review/confirm` with no account, one that doesn't accept the sign-in, or another account at a later access check | 403 | HTML error page |
| `POST /-/review/confirm` without access to the repository, or with no such repository | 404 | HTML error page, the same for both |
| `POST /-/review/confirm` that a rule for approvals refuses, also because the version isn't registered with these values | 409 | HTML error page with the reason |
| `POST /-/review/confirm` for a patch that the page can't show | 409 | HTML error page with the reason |
| `POST /-/review/confirm` where review is off or has ended, or with another marker | 409 | HTML error page |
| `POST /-/review/confirm` with an operation ID that the account used for another request, with no room in the manifest, or after other writes won every attempt | 409 | HTML error page |
| `POST /-/review/confirm` without a read slot in time | 429 | HTML error page, `Retry-After: 10`, `Connection: close` |
| `POST /-/review/confirm` with an unknown outcome | 503 | HTML error page that asks the person to send the form again |
| `POST /-/review/confirm` that a time limit ended after the body was complete and before a compare-and-swap was sent, or whose client left in that time | 503 | HTML error page |
| `POST /-/review/confirm` with no decision | 500 | HTML error page |
| `POST /-/review/confirm` that approved the version, now or earlier | 200 | HTML page with the sequence of the approval and the link to the pull request |

When browser merges are off, a pod answers 404 on the routes of Sections 8.9 and 8.12.
The callback of Section 7.4.2 then answers 400 as for an invalid cookie.
These are their replies once they are on.

| Situation | Status | Headers and body |
| --- | --- | --- |
| `/-/review/merge` with another method than `GET`, including `HEAD` | 405 | `Allow: GET`, HTML error page |
| `GET /-/review/merge` with a missing, empty or repeated `ticket`, or with another parameter | 400 | HTML error page that asks the person to start the merge again |
| `GET /-/review/merge` with a ticket that is invalid or whose deadline has passed | 400 | HTML error page that asks the person to start the merge again, the same for every reason |
| `GET /-/review/merge` with an account pin mismatch or cookie sealing failure | 500 | HTML error page |
| `GET /-/review/merge` normal redirect | 302 | `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `Set-Cookie` for `__Host-margit-login`, `Location` at IdP `authorization_endpoint` |
| `GET /-/auth/callback` of a sign-in for a merge, with a revoked subject, a value that can't go into the confirmation, or a deadline that passed after the cookie was accepted | 400 | HTML error page with callback security headers (login cookie cleared) |
| `GET /-/auth/callback` of a sign-in for a merge, with no account at the access check, or one that doesn't accept the sign-in | 403 | HTML error page with callback security headers (login cookie cleared) |
| `GET /-/auth/callback` of a sign-in for a merge, without access to the repository, with no such repository, or with a forge client that may not act on it | 404 | HTML error page with callback security headers, the same for all three (login cookie cleared) |
| `GET /-/auth/callback` of a sign-in for a merge, with no account directory or no decision from the access check | 500 | HTML error page with callback security headers (login cookie cleared) |
| `GET /-/auth/callback` valid sign-in for a merge | 303 | `Location: /-/review/merge/confirm`, `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `Set-Cookie` for `__Host-margit-review-merge` (login cookie cleared) |
| `/-/review/merge/confirm` with another method than `GET` and `POST`, including `HEAD` | 405 | `Allow: GET, POST`, HTML error page that says that nothing was merged |
| `GET /-/review/merge/confirm` with a query string, with a confirmation that is missing, repeated, invalid or revoked, or after the deadline | 400 | HTML error page that asks the person to start the merge again |
| `GET /-/review/merge/confirm` with no account, one that doesn't accept the sign-in, or another account at the second access check | 403 | HTML error page, the same for all three, that suggests a reload after 10 seconds to a person who signed in for the first time |
| `GET /-/review/merge/confirm` without access to the repository, with no such repository, or with a forge client that may not act on it | 404 | HTML error page, the same for all three |
| `GET /-/review/merge/confirm` for a version that isn't registered | 404 | HTML error page that says so, only after the access check has passed |
| `GET /-/review/merge/confirm` where review is off or has ended | 409 | HTML error page |
| `GET /-/review/merge/confirm` without a read slot in time | 429 | HTML error page, `Retry-After: 10`, `Connection: close` |
| `GET /-/review/merge/confirm` that takes longer than 60 seconds to prepare, or whose client has left | 503 | HTML error page |
| `GET /-/review/merge/confirm` with no decision, or a page that can't be shown whole | 500 | HTML error page |
| `GET /-/review/merge/confirm` | 200 | The page with the headers of Section 8.7, without a form if the person may not merge |
| `POST /-/review/merge/confirm` that doesn't come from storage's own origin | 403 | HTML error page |
| `POST /-/review/merge/confirm` with a query string, with a confirmation that is missing, repeated, invalid or revoked, or after the deadline | 400 | HTML error page that asks the person to start the merge again |
| `POST /-/review/merge/confirm` with a body that isn't the form or isn't complete within its 30 seconds, or a form of another confirmation | 400 | HTML error page that asks the person to open the link again |
| `POST /-/review/merge/confirm` with no account, one that doesn't accept the sign-in, or another account at a later access check | 403 | HTML error page, the same for all three |
| `POST /-/review/merge/confirm` without access to the repository, with no such repository, or with a forge client that may not act on it | 404 | HTML error page, the same for all three |
| `POST /-/review/merge/confirm` for a version that isn't registered | 404 | HTML error page that says so, only after the access check has passed |
| `POST /-/review/merge/confirm` where the registration, the marker or the account gives another digest than the ticket's | 409 | HTML error page with the reason |
| `POST /-/review/merge/confirm` that a rule for merges refuses, for a patch that the page can't show, or with an operation ID that the forge client used for another merge | 409 | HTML error page with the reason |
| `POST /-/review/merge/confirm` where review is off or has ended, with no room in the manifest, or after other writes won every attempt | 409 | HTML error page |
| `POST /-/review/merge/confirm` without a read slot in time | 429 | HTML error page, `Retry-After: 10`, `Connection: close` |
| `POST /-/review/merge/confirm` with an unknown outcome | 503 | HTML error page that says that the merge is still pending and asks the person to send the form again |
| `POST /-/review/merge/confirm` that a time limit ended after the body was complete and before a compare-and-swap was sent, or whose client left in that time | 503 | HTML error page |
| `POST /-/review/merge/confirm` with no decision | 500 | HTML error page |
| `POST /-/review/merge/confirm` that merged the version, now or earlier | 200 | HTML page with the sequence of the merge and the link to the pull request |
| `POST /-/review/merge/confirm` for a merge that was cancelled first | 200 | HTML page that says so, with the sequence of the cancellation and the link to the pull request |

The SSH login key page (Section 8.14) uses the following replies once the pod has a verified epoch.

| Situation | Status | Result |
| --- | --- | --- |
| Any method except `GET` on `/-/ssh/login`, including `HEAD` | 405 | `Allow: GET` |
| Any method except `GET` or `POST` on `/-/ssh/keys`, including `HEAD` | 405 | `Allow: GET, POST` |
| List or prepared change | 200 | HTML page |
| Confirmed change | 303 | `Location: /-/ssh/keys` |
| Invalid cookie, form, proof or query | 400 | HTML error page |
| Refused origin or access | 403 | HTML error page. Only a GET suggests a reload after 10 seconds for a newly created account (Section 6.4). |
| Key or grant conflict, including a stale event | 409 | HTML error page |
| Unavailable check or unknown write outcome | 503 | An unknown outcome asks the person to check the list before trying again |

## 11. Security considerations

Every access token is a bearer credential.
Anyone who obtains a valid `mgt_` string exercises every scope in that token until `expires_at` (8 hours for human tokens, up to 5 minutes for session tokens, up to 366 days for service-account tokens) or until the token ID or subject is revoked.
Because each pod caches `auth/revocations` for up to 10 seconds before revalidating, a stolen token can remain accepted for up to 10 seconds plus one bucket GET after a revocation commits.
A token's ID is in a `TokenIssued` or `SessionGrant` audit event, so an operator can find the ID of a token to revoke without having recorded it.
Anyone who holds the token keys can still mint a token without the issuing tool, and no audit event records that.

Write access to the bucket bypasses revocation and visibility controls.
Neither `auth/revocations` nor `repos/<id>/manifest` carries a cryptographic signature.
An actor that can write to the bucket can overwrite `auth/revocations` to remove revoked token IDs or move a subject's `before` timestamp backward, re-enabling unexpired revoked tokens.
The same actor can rewrite `Manifest.visibility` to `VISIBILITY_PUBLIC`.
A pod refuses a manifest whose visibility differs from the state the entry at its `seq` signs ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 2.1).
The rewrite still exposes a private repository to anonymous reads when the manifest's `seq` is at or above the highest `seq` the pod has seen, and the entry at that `seq` signs a public state or carries no state hash.
That covers a rollback to an earlier public state, a losing writer's entry whose state is public, and an entry written before margit recorded the hash.
Operators MUST limit bucket write permissions to margit pods and authorized administrative hosts.

Read access to any file in the token-key directory lets an attacker forge valid `AccessToken`, `BrowserSession` and `LoginState` payloads for any subject and any scope.
It also lets an attacker forge `ReviewObservation` payloads ([Spec 4, Data formats](04-formats.md), section 3.5.7), `ReviewConfirmation` payloads (Appendix A), `MergeTicket` payloads (Appendix B), `MergeConfirmation` payloads (Appendix C), `SSHLoginConfirmation` payloads and SSH login form tokens (Appendix D), `RefPolicyConfirmation` payloads (Appendix E) and branch protection form tokens (Appendix F).
Domain separation between `"margit.v1.AccessToken"`, `"margit.v1.BrowserSession"`, `"margit.v1.LoginState"`, `"margit.v1.MergeConfirmation"`, `"margit.v1.MergeTicket"`, `"margit.v1.RefPolicyConfirmation"`, `"margit.v1.RefPolicyForm"`, `"margit.v1.ReviewConfirmation"`, `"margit.v1.ReviewObservation"`, `"margit.v1.SSHLoginConfirmation"`, `"margit.v1.SSHLoginForm"`, and `"margit.v1.TokenKeyID"` stops MACs created for one purpose from verifying in another, and bounding key length to 32 through 128 bytes keeps keys within one SHA-384 block.

Clock skew affects both token acceptance and revocation cutoffs.
Access token verification permits up to 1 minute of forward skew on the ULID issue time, and OIDC ID token verification accepts `iat` between 10 minutes in the past and 1 minute in the future while enforcing `exp` and `nbf` strictly with no leeway.
An issuing host whose clock runs more than 1 minute ahead of a pod will mint tokens that the pod rejects until its clock catches up, and could mint tokens whose ULID timestamps land past a subject revocation's `now + 1 minute` cutoff.
Revocation pruning waits 367 days (the 366-day maximum token lifetime plus 1 day) so a writer with up to 1 day of forward clock skew does not drop a revocation while affected tokens remain unexpired.

The `__Host-margit-login` cookie is authenticated with HMAC-SHA-384 and not encrypted, so `state`, `nonce`, and `code_verifier` are readable to anything with access to the cookie bytes.
Binding the cookie with `__Host-`, `Secure`, `HttpOnly`, `Path=/`, `SameSite=Lax`, no `Domain`, and a 10-minute lifetime restricts exposure to the exact HTTPS origin and prevents script access.
Because pods store no per-login state, clearing the cookie on a matching `state` is best-effort at the browser rather than a server-side replay table.
Leaving the cookie intact when `state` does not match prevents an attacker from aborting a user's active login via a forged callback, and the callback's `no-store`, `no-referrer`, `DENY`, `nosniff`, and `default-src 'none'` headers together with omitting IdP text limit leakage of the displayed token.

The session cookie is a bearer credential too.
Whoever steals it reads what its owner can read, through the forge, until the session expires, is ended or is revoked, and can neither push nor administer anything.
With the pull request forms on, they can also comment on, close and describe pull requests as its owner, list the owner as a reviewer or withdraw the listing, and see, search, assign and remove reviewers, in repositories the owner may write to.
Bucket read access gives no way into a session, because the record holds only the digest of the secret and the session routes also need the forge's secret.
Bucket write access can't forge a record, because a record needs a token key.
It can delete or roll back a logout marker, which restores an ended session until its 8 hours are over.
A compromised forge can read whatever its visitors can read while they use it, and learn where those with a session created with write may write.

## 12. Not specified yet

This document specifies token authentication, revocations, OIDC login and token exchange, browser sessions, visibility and scope authorization, and write-access push admission as they are built today.
The items below are left for later specifications.

- Management of organization members, teams and repository grants is not specified yet.
- An OpenFGA authorizer is not specified yet.
  Groups are carried on principals and passed to admission, while the built-in authorizer grants nothing from groups.
- Additional admission steps are not specified yet.
  Host baseline checks and admission webhooks will run after repository write authorization.

## Appendix A. ReviewConfirmation

`ReviewConfirmation` is what storage keeps in a cookie of its own between a sign-in for an approval and the approval.
Any pod can serve the next request, so the cookie holds everything that the approval needs from the sign-in.
The callback of Section 7.4.1 writes it, and the confirmation page of Section 8.8 reads it.

### A.1. Message

```protobuf
message ReviewConfirmation {
  uint32 schema_version = 1;
  string org = 2;
  string repo = 3;
  string repo_id = 4;
  string pull_request_id = 5;
  string version_id = 6;
  string operation_id = 7;
  uint64 latest_withdrawal_seq = 8;
  string subject = 9;
  string token_id = 10;
  google.protobuf.Timestamp issued_at = 11;
  string form_token = 12;
  string scope = 13;
}
```

| Field | Content |
| --- | --- |
| `schema_version` | `1` |
| `org`, `repo`, `repo_id`, `pull_request_id`, `version_id` | The version to approve, from the `LoginState` |
| `operation_id` | A ULID that storage makes, so submitting the page again names the same approval |
| `latest_withdrawal_seq` | The WAL sequence of the latest withdrawal of the person's approval of this version, or 0 if there is none |
| `subject` | The person who signed in |
| `token_id` | A ULID that the approval records as the ID of its credential |
| `issued_at` | When storage issued the confirmation, which lasts 30 minutes |
| `form_token` | A value that the page's form repeats, 32 random bytes in unpadded base64url (43 characters) |
| `scope` | The only scope, `<org>/<repo>:write` |

These rules apply to the fields.

- `org` and `repo` follow the name rules of [Spec 6, Names and repository creation](06-names.md).
- Every ID is a ULID of 26 uppercase characters.
- `latest_withdrawal_seq` isn't `1`, because the entry at that `seq` always creates the repository.
- `subject` is that of a human, `oidc-<issuer-key>:<sub>` (Section 3), with a `<sub>` of 1 to 255 bytes.
  Only a person can approve, and an approval record holds no longer subject ([Spec 4, Data formats](04-formats.md), section 3.5.9).
- `issued_at` is a valid `Timestamp` and equals the millisecond time in `token_id`.
  The approval record has the same rule for its credential, so a confirmation that broke it could never become an approval.
- `scope` names the same `org` and `repo` as the other fields, so the confirmation can't carry access to another repository.
- No message in the cookie has an unknown field.

- A pod MUST NOT seal a confirmation that breaks these rules.
  The person would otherwise find out only when they submit the page.

### A.2. Cookie value

The value is encoded as that of the login cookie (Section 7.4), the unpadded base64url encoding of a `SignedToken` whose `token` is the serialized `ReviewConfirmation`.
`mac.algorithm` is `"HMAC-SHA-384"`, `mac.key_id` is the issuing key ID, and `mac.value` is HMAC-SHA-384 over `"margit.v1.ReviewConfirmation" || 0x00 || SignedToken.token`.
The prefix is its own, so a login cookie or an access token never verifies as a confirmation, and a confirmation never verifies as either of them.

A pod checks the value in this order.

1. It is at most 2048 bytes and contains no CR or LF.
1. It decodes as strict unpadded base64url, and the result as a `SignedToken`.
1. `mac.algorithm` is `"HMAC-SHA-384"`, and `mac.key_id` names a key in the token-key directory.
1. The MAC matches, compared in constant time.
1. `SignedToken.token` decodes as a `ReviewConfirmation` that follows the rules of Appendix A.1.
1. The current time is before `issued_at` plus 30 minutes.
1. `issued_at` is at most 1 minute after the current time.
   That minute allows for the clock of the issuing pod, as for access tokens.

- A pod MUST refuse a confirmation cookie that fails any of these checks.
  Nothing in the message can be trusted before the MAC has matched, and an old confirmation could approve a version that the person looked at long ago.

A valid value shows that storage issued it for this person and this version, and that less than 30 minutes have passed since `issued_at` by the verifying pod's clock.
If the issuing pod's clock runs 1 minute ahead of the verifying pod's, the value passes for up to 31 minutes after storage issued it.
It doesn't show that the person still has access, that their account is active, that the subject isn't revoked or that the version can still be approved.
It doesn't show either that the form carried the right `form_token`, which the route must compare.

## Appendix B. MergeTicket

A `MergeTicket` shows that a forge client asked storage for one merge in the browser ([ADR 0092](../adr/0092-browser-merge.md#ticket)).
The forge has reserved the merge in its own database, which storage can't read, so storage needs a statement of its own that the forge asked.
A ticket merges nothing.
A person has to sign in to storage and confirm the merge there.

[Spec 13, Storage API](13-storage-api.md), section 4.7.2, specifies the route that issues tickets.
The same setting enables both the issuer and the route that accepts a ticket (Section 8.9).

### B.1. Message

```protobuf
message MergeTicket {
  uint32 schema_version = 1;
  string org = 2;
  string repo = 3;
  string repo_id = 4;
  string pull_request_id = 5;
  string version_id = 6;
  string operation_id = 7;
  string forge_client_id = 8;
  google.protobuf.Timestamp deadline = 9;
  bytes request_digest = 10;
}
```

| Field | Content |
| --- | --- |
| `schema_version` | `1` |
| `org`, `repo`, `repo_id` | The repository |
| `pull_request_id`, `version_id` | The version to merge |
| `operation_id` | The operation that the forge reserved |
| `forge_client_id` | The client whose credential asked for the ticket |
| `deadline` | When the merge can no longer be confirmed |
| `request_digest` | The request digest of the merge ([Spec 13, Storage API](13-storage-api.md), section 17) |

The digest covers the values of the merge binding that the ticket leaves out, such as the refs, the tips and the person.
Storage can therefore compare them later without a longer ticket.

These rules apply to the fields.

- `org` and `repo` follow the name rules of [Spec 6, Names and repository creation](06-names.md).
- Every ID except `forge_client_id` is a ULID of 26 uppercase characters.
- `forge_client_id` is 1 to 64 bytes of `a-z`, `0-9` and `-`.
- `request_digest` is 48 bytes.
- `deadline` is a valid `Timestamp`.
- No message in the ticket has an unknown field.

The forge sets the deadline 15 minutes ahead, and a new ticket for the same operation keeps it.
Storage allows one minute more for the forge's clock.

- A pod MUST NOT seal a ticket that breaks these rules, or whose deadline isn't after the current time or is more than 16 minutes after it.
  A later deadline would let an abandoned merge be confirmed long after the forge asked for it.

### B.2. Encoding

The ticket is encoded as the value of the login cookie is (Section 7.4), the unpadded base64url encoding of a `SignedToken` whose `token` is the serialized `MergeTicket`.
`mac.algorithm` is `"HMAC-SHA-384"`, `mac.key_id` is the issuing key ID, and `mac.value` is HMAC-SHA-384 over `"margit.v1.MergeTicket" || 0x00 || SignedToken.token`.
The prefix is its own, so a ticket never verifies as an access token, a login cookie or an approval confirmation, and none of them verifies as a ticket.

A pod checks a ticket in this order.

1. It is at most 1024 bytes and contains no CR or LF.
1. It decodes as strict unpadded base64url, and the result as a `SignedToken` without unknown fields.
1. `mac.algorithm` is `"HMAC-SHA-384"`, and `mac.key_id` names a key in the token-key directory.
1. The MAC matches, compared in constant time.
1. `SignedToken.token` decodes as a `MergeTicket` that follows the rules of Appendix B.1.
1. The current time is before `deadline`.
1. `deadline` is at most 17 minutes after the current time.
   That is the limit for sealing and 1 minute for the clock of the issuing pod, as for access tokens.

- A pod MUST refuse a ticket that fails any of these checks.
  Nothing in the message can be trusted before the MAC has matched.

A valid ticket doesn't show that the pull request is open, current or reserved, because storage takes the forge's word for that.
It doesn't show either that the version is registered, that the digest matches the registration, or that the client may still use the repository.

## Appendix C. MergeConfirmation

`MergeConfirmation` is what storage keeps in a cookie of its own between a sign-in for a merge and the merge ([ADR 0092](../adr/0092-browser-merge.md#confirmation)).
It holds the values of the merge ticket together with the person who signed in, so any pod can serve the next request.

The callback of Section 7.4.2 writes one and the route of Section 8.12 reads it, and both are off.

### C.1. Message

```protobuf
message MergeConfirmation {
  uint32 schema_version = 1;
  MergeTicket merge_ticket = 2;
  string subject = 3;
  string token_id = 4;
  google.protobuf.Timestamp issued_at = 5;
  string form_token = 6;
  string scope = 7;
}
```

| Field | Content |
| --- | --- |
| `schema_version` | `1` |
| `merge_ticket` | The ticket's values from the `LoginState`, without the ticket's MAC |
| `subject` | The person who signed in |
| `token_id` | A ULID that the merge records as the ID of its credential |
| `issued_at` | When storage issued the confirmation |
| `form_token` | A value that the page's form repeats, 32 random bytes in unpadded base64url (43 characters) |
| `scope` | The only scope, `<org>/<repo>:write` |

The confirmation has no expiry of its own.
It ends at the `deadline` in `merge_ticket`, however late the person signs in, because the forge holds the pull request for this merge and starts to cancel it then.

These rules apply to the fields.

- `merge_ticket` follows the rules of Appendix B.1.
- `deadline` in `merge_ticket` is after `issued_at` and at most 17 minutes after it, the limit for opening a ticket (Appendix B.2).
- `subject`, `token_id`, `issued_at` and `form_token` follow the rules of Appendix A.1.
- `scope` names the `org` and `repo` of `merge_ticket`.
- No message in the cookie has an unknown field.

- A pod MUST NOT seal a merge confirmation that breaks these rules.
  The person would otherwise find out only when the page refuses the cookie.

### C.2. Cookie value

The value is encoded as that of the login cookie (Section 7.4), the unpadded base64url encoding of a `SignedToken` whose `token` is the serialized `MergeConfirmation`.
`mac.algorithm` is `"HMAC-SHA-384"`, `mac.key_id` is the issuing key ID, and `mac.value` is HMAC-SHA-384 over `"margit.v1.MergeConfirmation" || 0x00 || SignedToken.token`.
The prefix is its own, so a confirmation of an approval never verifies as one of a merge, and a confirmation of a merge never verifies as one of an approval.

A pod checks the value in this order.

1. It is at most 2048 bytes and contains no CR or LF.
1. It decodes as strict unpadded base64url, and the result as a `SignedToken` without unknown fields.
1. `mac.algorithm` is `"HMAC-SHA-384"`, and `mac.key_id` names a key in the token-key directory.
1. The MAC matches, compared in constant time.
1. `SignedToken.token` decodes as a `MergeConfirmation` that follows the rules of Appendix C.1.
1. The current time is before `deadline` in `merge_ticket`.
1. `issued_at` is at most 1 minute after the current time.
   That minute allows for the clock of the issuing pod, as for access tokens.

- A pod MUST refuse a merge confirmation cookie that fails any of these checks.
  Nothing in the message can be trusted before the MAC has matched, and a confirmation past its deadline could merge a version that the forge has started to cancel.

A valid value doesn't show that the person still has access, that their account is active, that the subject isn't revoked, that the forge client may still use the repository, that the request digest matches or that the version can still be merged.
It doesn't show either that the form carried the right `form_token`.

## Appendix D. SSHLoginConfirmation

An SSH login confirmation binds a fresh sign-in to one storage account and one registry epoch ([ADR 0135](../adr/0135-ssh-login-grants.md)).
The confirmation is for managing login keys.
Section 7.4.3 describes how the callback issues it.

### D.1. Message

```protobuf
message SSHLoginConfirmation {
  uint32 schema_version = 1;
  string epoch = 2;
  string account_id = 3;
  string subject = 4;
  string token_id = 5;
  google.protobuf.Timestamp signed_in_at = 6;
  repeated string scopes = 7;
}
```

The schema version is 1.
The epoch, account ID and token ID are ULIDs.
The subject is a human subject (Section 3) with a `sub` of 1 to 255 bytes.
The issue time in `token_id` is the callback arrival time to the millisecond, captured before the code exchange.
The account confirmation (Section 7.7) and revocation checks use that time, so a slow exchange cannot move the credential past a cutoff.
The valid timestamp `signed_in_at` records the earlier of the provider's `auth_time` and the callback time.
It lies between 11 minutes before issue (login lifetime plus clock skew) and the end of the issue millisecond, inclusive.

A confirmation keeps only repository `read` and `write` scopes from sign-in, including wildcards, with repository `admin` reduced to `write` (Section 8.2).
They are sorted in increasing byte order with duplicates removed.
An empty list permits only listing and revocation.
Keeping the whole list or none avoids silently dropping access to some repositories.

- A writer MUST omit all scopes if they exceed 2 KiB including field tags and lengths, or if the cookie would exceed 4 KiB.
- A writer MUST refuse to seal an SSH login confirmation that breaks these rules or has unknown fields.

### D.2. Cookie value

The cookie value uses the encoding and MAC verification of Section 7.4 with `SignedToken.token` holding the serialized `SSHLoginConfirmation`.
The MAC covers `"margit.v1.SSHLoginConfirmation" || 0x00 || SignedToken.token`.
The value limit is 4025 bytes, leaving 71 bytes for `__Host-margit-ssh=` and the attributes of Section 7.4.
Even the longest subject and 2 KiB of scopes together fit.

- A reader MUST refuse a cookie that fails decoding or MAC verification, has unknown fields in any message or breaks the rules of Appendix D.1.
- A reader MUST refuse a confirmation issued more than one minute ahead of its clock or at least ten minutes ago.

A valid MAC says nothing about a subsequent change of epoch, suspension or revocation.

### D.3. SSH login form token

A second tab can replace the cookie or change the key between preparing a form and submitting it.
The form token binds one action to the exact cookie and the state of that key ([ADR 0135](../adr/0135-ssh-login-grants.md)).
The cookie supplies the epoch, subject, account, token ID, sign-in time and exact scopes.
For add and renewal, grant expiry is eight hours after `signed_in_at`.
Revocation grants nothing.

The MAC input starts with `"margit.v1.SSHLoginForm"` and a zero byte.
It continues with these ASCII fields in order, separated by one zero byte.

1. The cookie value from Appendix D.2.
1. The action `add`, `renew` or `revoke`.
1. The fingerprint, `SHA256:` followed by the unpadded standard base64 of the SHA-256 digest of the SSH wire key.
1. The key type `ssh-ed25519`, `ssh-rsa` or `ssh-mldsa44-ed25519`.
1. `3072` or `4096` for the size in bits of an RSA key being added, `0` otherwise.
1. The key's current event ULID for renewal or revocation, empty for an add because the key must be absent.

For an add, the key comes from the verified proof of possession.
For renewal and revocation, the key and event come from the registry.
The token is the strict unpadded base64url encoding of a `Signature` with algorithm `HMAC-SHA-384`, the issuing key ID and the MAC over the input above.
It contains no copy of the cookie.
The cookie and form can name different keys during rotation.

- A writer and a reader MUST verify the cookie under Appendix D.2 and refuse invalid fields or an add or renewal without Git scopes.
- A reader MUST reject a form token longer than 256 bytes before decoding, and reject line breaks, decoding errors, unknown fields, other algorithms and unknown keys.
- A reader MUST compare the MAC in constant time and reject a mismatch, so a change of cookie, action or key invalidates the form.

A valid MAC does not establish that the account still has access or that the key still has the same owner and event.
Section 8.14 describes the checks that still apply on submission.

## Appendix E. RefPolicyConfirmation

The `__Host-margit-ref-policy` cookie identifies one sign-in for editing branch protection on one repository ([ADR 0143](../adr/0143-browser-ref-policy.md)).
This release can read the cookie but never issues it or accepts it on a route.
A valid cookie alone does not establish current access, account status or repository identity.

The value uses the encoding and MAC verification of Section 7.4.
The MAC covers `"margit.v1.RefPolicyConfirmation" || 0x00 || SignedToken.token`.
The reader checks the 2048-byte limit on the encoded value before decoding and refuses line breaks.
It checks the MAC before decoding `SignedToken.token` as `RefPolicyConfirmation`.
No message in the cookie may contain unknown fields.

| Field | Name | Type | Check |
| --- | --- | --- | --- |
| 1 | `schema_version` | `uint32` | Version 1, within the unsigned 32-bit range. |
| 2 | `org` | `string` | Organization name under [Spec 6](06-names.md). |
| 3 | `repo` | `string` | Repository name under Spec 6. |
| 4 | `repo_id` | `string` | Repository ULID. |
| 5 | `subject` | `string` | Human subject in the form `oidc-<issuer key>:<sub>`, at most 293 bytes. |
| 6 | `account_id` | `string` | Account ULID. |
| 7 | `token_id` | `string` | Revocable grant ULID. |
| 8 | `issued_at` | `google.protobuf.Timestamp` | Valid timestamp equal to the time in `token_id`, at most one minute ahead of the reader's clock. |
| 9 | `expires_at` | `google.protobuf.Timestamp` | Valid timestamp exactly ten minutes after issue and strictly later than the reader's clock. |

A reader MUST refuse a branch protection confirmation that fails any check in Appendix E.

## Appendix F. Branch protection form token

The reader binds each step of an edit to the exact cookie from Appendix E.
This release has no writer or route for these tokens.
The token is a strict unpadded base64url encoding of a `Signature` with algorithm `HMAC-SHA-384`, a known key ID and the MAC.
The reader rejects values over 256 bytes and line breaks before decoding, and rejects decoding errors and unknown fields.
The cookie and form may use different keys during rotation.

The MAC input starts with `"margit.v1.RefPolicyForm" || 0x00`.
It continues with five fields separated by one zero byte.

1. The encoded cookie, still valid under Appendix E.
1. The action, `preview` or `replace`.
1. The repository ULID from the cookie.
1. The original revision ULID, empty when the policy has never been set.
1. For `preview`, an empty field.
   For `replace`, the complete canonical replacement request, 1 to 65536 bytes, including every rule and the signer version.

Only the last field may contain zero bytes.
The caller supplies the validated request bytes for the same revision.
The reader checks their size and compares the MAC in constant time.
It does not interpret the rules or decide whether the caller may replace them.

A reader MUST verify the cookie and reject a malformed token, an invalid field or a MAC mismatch under Appendix F.

## References

This document relies on the specifications and companion documents below.

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- H. Krawczyk, M. Bellare, and R. Canetti, "HMAC: Keyed-Hashing for Message Authentication", RFC 2104, February 1997.
- S. Josefsson, "The Base16, Base32, and Base64 Data Encodings", RFC 4648, October 2006.
- S. Kawamura and M. Kawashima, "A Recommendation for IPv6 Address Text Representation", RFC 5952, August 2010.
- A. Barth, "HTTP State Management Mechanism", RFC 6265, April 2011.
- D. Hardt, "The OAuth 2.0 Authorization Framework", RFC 6749, October 2012.
- M. Jones and D. Hardt, "The OAuth 2.0 Authorization Framework: Bearer Token Usage", RFC 6750, October 2012.
- N. Sakimura, J. Bradley, and N. Agarwal, "Proof Key for Code Exchange by OAuth Public Clients", RFC 7636, September 2015.
- J. Reschke, "The 'Basic' HTTP Authentication Scheme", RFC 7617, September 2015.
- M. Jones, A. Nadalin, B. Campbell, J. Bradley, and C. Mortimore, "OAuth 2.0 Token Exchange", RFC 8693, January 2020.
- W. Denniss, J. Bradley, M. Jones, and H. Tschofenig, "OAuth 2.0 Device Authorization Grant", RFC 8628, August 2019.
- N. Sakimura, J. Bradley, M. Jones, and E. Jay, "OpenID Connect Discovery 1.0".
- N. Sakimura, J. Bradley, M. Jones, B. de Medeiros, and C. Mortimore, "OpenID Connect Core 1.0".
- [Spec 1, Overview and terminology](01-overview.md).
- [Spec 3, Bucket layout](03-bucket-layout.md).
- [Spec 4, Data formats](04-formats.md).
- [Spec 6, Names and repository creation](06-names.md).
- [Spec 7, Signatures](07-signatures.md).
- [Spec 8, Git over HTTP](08-git-http.md).
- [Spec 11, Audit log](11-audit-log.md).
- [Spec 13, Storage API](13-storage-api.md).
- [ADR 0075](../adr/0075-browser-sessions.md).
- [ADR 0080](../adr/0080-account-provisioning.md).
- [ADR 0091](../adr/0091-browser-approval.md).
- [ADR 0092](../adr/0092-browser-merge.md).
- [ADR 0093](../adr/0093-ref-policy.md).
- [ADR 0101](../adr/0101-forge-cancellation-actor.md).
- [ADR 0108](../adr/0108-merge-receipt-credentials.md).
- [ADR 0109](../adr/0109-review-grant-event.md).
- [ADR 0098](../adr/0098-required-status-checks.md).
- [ADR 0131](../adr/0131-gitea-commit-statuses.md).
- [ADR 0082](../adr/0082-forge-profiles.md).
- [ADR 0083](../adr/0083-account-suspension.md).
