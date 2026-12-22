# 0036. Storage API admin

- Status: accepted, the `storageapi.proto` messages, `ttl` as `google.protobuf.Duration` and the sentence on how GC measures retention under Verify superseded by [0038](0038-storage-api-openapi.md), the rejection of `git fsck` under Alternatives superseded by [0073](0073-git-check-in-verify.md)
- Date: 2026-12-13
- Feature: Storage API (phase 1), [#29](https://github.com/KimNorgaard/margit/issues/29)

## Context

Service-account tokens are issued and revoked only by `margit-store token issue|revoke`, which runs in a pod where the token key Secret and the signing keys are mounted ([ADR 0022](0022-access-tokens.md)).
ADR 0022 left an HTTP endpoint to the Storage API, because it needs an authorization model for admin actions, and [ADR 0033](0033-storage-api-foundation.md) gave it `host:admin`.
The architecture lists verify and usage as admin actions of the Storage API ([architecture.md](../architecture.md)).
Nothing checks a repository's stored objects against its manifest today, except the readers that happen to touch them.
Issue #29 decided that `host:admin` gates tokens, verify and usage.

A token with `host:admin` that can issue tokens can give itself any repository scope.
If it could also issue `host:admin`, a leaked admin token could mint a replacement with a lifetime of up to 366 days, and revoking the leaked token's subject wouldn't end the access.

## Decision

### Endpoints

Every route checks `HostAdmin` on the host, with the host resource kind of ADR 0033.
The repository routes check the names in the path as every route does, then read the name claim in the handler, after the check.
A repository without a name claim is 404.

| Method and path | Body | Returns |
|---|---|---|
| `POST /-/api/v1/tokens` | `IssueTokenRequest` | 201 and `IssuedToken` |
| `POST /-/api/v1/revocations` | `RevokeRequest` | 200 and `Revocation` |
| `POST /-/api/v1/repos/{org}/{repo}/verify` | none | 200 and `VerifyReport` |
| `GET /-/api/v1/repos/{org}/{repo}/usage` | none | 200 and `Usage` |

### Messages

```proto
message IssueTokenRequest {
  string name = 1;                       // the subject is serviceaccount:<name>
  repeated string scopes = 2;
  google.protobuf.Duration ttl = 3;
}
message IssuedToken {
  string token = 1;
  string id = 2;
  google.protobuf.Timestamp expires = 3;
}
message RevokeRequest {
  oneof target {
    string token_id = 1;
    string subject = 2;
  }
}
message Revocation {
  string token_id = 1;
  string subject = 2;
  google.protobuf.Timestamp before = 3;  // set for a subject, null otherwise
}
message Problem {
  string key = 1;                        // the object that failed
  string message = 2;
}
message VerifyReport {
  uint64 seq = 1;
  uint64 entries = 2;
  uint64 checkpoints = 3;
  uint64 packs = 4;
  uint64 bytes = 5;                      // read from packs and indexes
  repeated Problem problems = 6;
}
message Usage {
  uint64 seq = 1;
  uint64 refs = 2;
  uint64 packs = 3;
  uint64 pack_bytes = 4;
  uint64 index_bytes = 5;
  uint64 pending_entries = 6;            // entries above the checkpoint
  bool checkpointed = 7;                 // the manifest names a checkpoint
}
```

### Tokens

- `name` follows the organization name rules, as in `token issue`.
- Each scope must pass `builtin.CheckScope` and must not be `host:admin`.
  `host:admin` tokens come only from `margit-store token issue`.
- `ttl` must be positive and at most `token.MaxLifetime`.
- A bad name, scope or `ttl`, and any `token.ErrInvalid` from `token.Issue`, such as a token over 4 KiB, is 422.
- The token is signed with the key that `-token-issue-key-id` names.
  The flag no longer needs `-oidc-issuer`, and `serve` fails at startup if the key isn't in `-token-key-dir`.
  `storageapi.Config` gains `IssueKey *token.Key`, nil without the flag, and then `POST /-/api/v1/tokens` is 501.
- The server writes the `TokenIssued` audit event before it answers, and if that write fails, the request is 500 and returns no token.
  The response is the only copy of the token.
- A `RevokeRequest` with no target, a `token_id` that isn't a ULID, or a `subject` that fails the check of `token revoke -subject` is 422.
- A revocation takes effect on each pod when it next revalidates its revocation cache, at most `token.MaxStale` (10 seconds) later, as for `token revoke` ([ADR 0022](0022-access-tokens.md)).
- The audit events name the caller's subject, token ID and request ID as the actor, where the commands write `operator`.
- A new use case package, `internal/usecases/tokens`, holds what the commands and the handler share.
    - `Issue` returns the token, its ID and its expiry, counted from the time in the ID as today.
    - `Revoke` returns `before` for a subject.
    - `ValidSubject` is today's `validSubject`.
  Each takes the actor as a `wal.Actor`, and leaves scope policy to its caller, so `token issue` still issues `host:admin`.

### Verify

`POST /-/api/v1/repos/{org}/{repo}/verify` reads everything the manifest names and compares it with the manifest.
It runs inside the request, with no server time bound, and the client sets its own timeout.
It uses POST because a single call can read gigabytes.

1. Read the manifest once and keep that snapshot.
   A manifest that is missing or doesn't decode is a problem, and verify reports it and stops.
   `manifest.Read` gains `manifest.ErrCorrupt` (new) for a manifest that doesn't decode.
1. Walk the WAL from the manifest's `seq` down to 1 through the checkpoint chain, as WAL read does in [ADR 0035](0035-storage-api-wal-audit-read.md).
   Read each entry with `wal.Read` and each checkpoint with `checkpoint.Read`.
   Every sequence number from `seq` down to 1 must appear exactly once.
   A missing number, a repeated one, or a chain that ends above 1 is a problem keyed by the manifest or checkpoint that holds the break.
   A checkpoint that fails ends the walk, because the entries below it can't be found.
1. GET each pack's data and index, and compare the size and SHA-384 with the `ObjectRef`.
   If one is missing, verify reads the manifest again and skips the pack when the current manifest no longer names it.
   GC measures `gc.Retention` from an object's `LastModified`, so it can delete a pack that compaction replaced during the run.

- A problem is `wal.ErrCorrupt`, `checkpoint.ErrCorrupt`, `manifest.ErrCorrupt`, `signing.ErrSignature`, `objectstore.ErrNotFound`, a size or hash mismatch, or a sequence break.
  Verify records it and goes on with the next object.
- Any other error, such as a store error or a timeout, fails the request with 500, so a store outage is never reported as damage.
- Verify writes no WAL entry or audit event.

### Usage

`Usage` comes from the manifest alone, with one GET.
A manifest that can't be read is 500.

### Specs

- Spec 13 gains sections on tokens, verify and usage, and drops them from "not specified yet".
- Spec 9 says that tokens can be issued and revoked through the Storage API, and drops that line from "not specified yet".

## Alternatives

- **Issue `host:admin` through the API, with an expiry no later than the caller's.**
  A human's OIDC token is short, so an admin could only issue short tokens, and a leaked long-lived admin token could still renew itself until it expires.
- **No restriction on scopes.**
  A leaked admin token could mint a fresh `host:admin` token, and revoking its subject wouldn't end the access.
- **Refresh the pod's revocation cache after a revocation.**
  Other pods still wait up to `token.MaxStale`, so it only narrows the window on one pod.
- **Verify asynchronously, with a job and a status endpoint.**
  margit has no job store, and a job would need one in the bucket, with leases.
- **Verify only the WAL chain and the existence and size of packs.**
  It misses bit rot inside a pack, which is what verify is for.
- **Verify also runs `git fsck` on the cached repository.**
  It needs the repository in the cache and can take much longer, and the pack hashes already catch damage to stored bytes.
- **Usage per organization or per host.**
  It reads every manifest of the organization or the bucket, and no phase 1 caller needs a total.
- **`DELETE /-/api/v1/tokens/{id}` for a single revocation.**
  A subject revocation needs a body anyway, and one route for both matches `token revoke`.

## Consequences

- New routes and messages in `margit.storageapi.v1`, none breaking.
- `-token-issue-key-id` no longer needs `-oidc-issuer`, which accepts configurations it used to refuse.
- No bucket format changes.
  Audit events written through the API name a principal as actor where the commands write `operator`.
- `host:admin` can issue any repository scope, so it is effectively full access to every repository.
  `docs/architecture.md` says so.
- The commands stay, for the first `host:admin` token and for when the API is down.
- Tests:
    - Issue and revoke by ID and by subject, each with its audit event and the caller as actor, and the issued token authenticates until revoked.
    - `host:admin` in `scopes`, a bad scope, name or `ttl`, a token over 4 KiB, an empty or bad `RevokeRequest`, and a missing issue key are refused.
    - A failed audit write fails the issue and returns no token.
    - `serve` accepts `-token-issue-key-id` without `-oidc-issuer` and refuses an unknown key ID.
    - Verify on a clean repository with entries in the manifest and in two checkpoints reports no problems.
    - Verify on one repository with a tampered WAL entry, a tampered checkpoint, a pack with a wrong hash, a missing index and a sequence break reports each, so it goes on past a problem.
    - A missing or undecodable manifest is a problem, and a pack that compaction replaced and GC deleted during the run is skipped.
    - A store error during verify fails the request and is never a problem.
    - Usage matches the manifest.
    - With `host:admin`, a missing repository is 404 on verify and usage.
      Without it, every route is 403, or 401 for an anonymous caller.
    - The route test covers the new routes.
