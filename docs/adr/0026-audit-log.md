# 0026. Audit log

- Status: accepted, operators issuing and revoking tokens in a storage pod superseded by [0040](0040-cli-commands-and-client.md), the values of `actor` in "Who acted", only for merge cancellations, superseded by [0101](0101-forge-cancellation-actor.md), and only for the registration of automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md), signed audit, only for the untrusted Gitea commit status rows, superseded by [0131](0131-gitea-commit-statuses.md)
- Date: 2026-12-12
- Feature: Audit log (phase 1), [#23](https://github.com/KimNorgaard/margit/issues/23)
- Supersedes: the `margit-store token issue` and `token revoke` flags in [0022](0022-access-tokens.md)

## Context

[Architecture, Audit](../architecture.md#audit) puts repository actions in that repository's WAL and host actions under `audit/<ulid>`.
WAL entries are signed, but they don't record who acted, so a push or a visibility change can't be attributed ([Spec 10](../spec/10-webhooks.md) notes the missing pusher).
Four host actions have a production code path: OIDC token issuance, `margit-store token issue`, `margit-store token revoke`, and adding signing keys to `auth/signing-keys` at startup.
Organization creation, repository creation, visibility and the default branch exist as use cases that only tests call until the Storage API ([#29](https://github.com/KimNorgaard/margit/issues/29)) serves them.
Membership ([#32](https://github.com/KimNorgaard/margit/issues/32)), rename and transfer ([#33](https://github.com/KimNorgaard/margit/issues/33)), policy ([#36](https://github.com/KimNorgaard/margit/issues/36)) and SSH keys ([#45](https://github.com/KimNorgaard/margit/issues/45)) have no code yet.

## Decision

### Who acted

Every record names an actor and a request ID.

| Field | Value |
|---|---|
| `actor` | The principal's subject, such as `oidc-<issuer-key>:<sub>` ([ADR 0025](0025-oidc-subject-issuer.md)) or `serviceaccount:<name>`. `operator` for a `margit-store` command, which the store credentials authorize. `pod:<hostname>` for an action a pod takes on its own |
| `actor_token_id` | The ID of the token the actor authenticated with. Empty when no token was used |
| `request_id` | A ULID per HTTP request. Empty for commands and pod actions |

- A new package `internal/requestid` provides HTTP middleware that assigns the ULID, adds it to the request context and the request's log lines, and returns it in an `X-Request-Id` response header.
  margit ignores a client's `X-Request-Id`, so a client can't make two requests look like one.
- A record never holds a token, a secret or a credential.
  A token appears only by its ID.

### Repository actions in the WAL

`Entry` in `pkg/api/margit/v1/wal.proto` gains `actor` (field 4), `actor_token_id` (field 5) and `request_id` (field 6).
They describe the entry as a whole, so every body type, including `Push`, gets them.
`wal.Writer` takes the actor in every commit method, and the push use case passes `push.Request.Principal`.
The actor is signed with the entry and committed in the same CAS, so the record and the action can't diverge.

### Host actions under `audit/`

A new file `pkg/api/margit/v1/audit.proto` defines the event:

```proto
message SignedAuditEvent {
  bytes event = 1;                    // an encoded AuditEvent
  repeated Signature signatures = 2;
}

message AuditEvent {
  string id = 1;                      // the ULID in the object key
  google.protobuf.Timestamp time = 2; // pod clock
  string actor = 3;
  string actor_token_id = 4;
  string request_id = 5;
  oneof body {
    TokenIssued token_issued = 16;
    TokenRevoked token_revoked = 17;
    SigningKeyAdded signing_key_added = 18;
    OrganizationCreated organization_created = 19;
  }
}
```

| Body | Fields | Written by |
|---|---|---|
| `TokenIssued` | token ID, subject, scopes, expiry | `/-/auth/` token exchange and browser login, `margit-store token issue` |
| `TokenRevoked` | token ID, or subject and `before` | `margit-store token revoke` |
| `SigningKeyAdded` | key ID, algorithm | `serve` at startup, after `signing.Publish` added a key |
| `OrganizationCreated` | organization ID, name | `createorg.Create`, after a GET finds no `orgs/<name>/org` |

- A new package `internal/audit` encodes the event once, signs `margit.v1.AuditEvent`, `0x00` and the encoded bytes with the pod's hybrid signer ([Spec 7](../spec/07-signatures.md)), and writes `audit/<id>` with `createonly.Put`.
  An unknown outcome is resolved by reading the key back and comparing bytes, because the fresh ULID makes the key the writer's own.
- Readers verify both signatures, then check that `AuditEvent.id` equals the ULID in the key.
  They skip body types they don't know, like WAL readers.
- Later features add body types: membership, SSH keys, organization changes.
  Rename, transfer and policy changes are WAL entry types in their repository.
- `margit-store token issue` gains the store flags and `-signing-key-dir`, and `token revoke` gains `-signing-key-dir`.
  Without them, the commands are usage errors.
  An operator runs both commands in a storage pod, which already mounts the token keys, the signing keys and the store credentials.
  Running them elsewhere copies the signing keys to that machine.

### Failure order

For token issuance, token revocation and organization creation, the audit event is written first, and the action runs only after the write succeeds.
If the write fails, the action fails, and the client gets an error.

| Action | Effect of a crash after the event and before the action |
|---|---|
| Token issuance | An event for a token that was never sent. The token value existed only in memory |
| Token revocation | An event for a revocation that didn't happen. The operator's command failed, so they rerun it |
| Organization created | An event for an organization that doesn't exist, or a second creator's event when two race for one name |

An event means the action was authorized and attempted.
A reader confirms the outcome against current state, such as the token ID in `auth/revocations`, or an `orgs/<name>/org` whose ID equals the event's organization ID.

`SigningKeyAdded` is the exception, and is written after `signing.Publish` adds the key.
The event is signed with the new key, so a verifier can't check it before the key is in `auth/signing-keys`.
Publishing a key grants nothing, because a key is trusted only once an operator configures its ID ([Signing keys](../architecture.md#signing-keys)).
If the event write fails, `serve` exits before it opens the listener.
A crash between the two loses the event, and the next start finds the key present and writes none.

Requiring the store adds failure modes.
OIDC issuance already reads `auth/revocations`, so it already fails when the store is unreachable, but now it also fails when the store refuses writes.
`margit-store token issue` worked without the store and now needs it.

### Listing and retention

- The audit read API (#29) lists `audit/` to find events, because no index names them.
  [Prior art](../prior-art.md#readers-must-not-discover-objects-by-listing) forbids LIST where a listed object can be visible before the objects it depends on.
  An audit event depends only on its signing key, which is in `auth/signing-keys` before any event it signs is written, so that failure can't occur.
  No other reader lists `audit/`.
- GC never deletes under `audit/`.
  Audit retention is unbounded until an operator need appears.

### Tamper evidence

A signed event can't be forged or changed without detection.
An actor with bucket write access can still delete events, and margit can't detect the deletion.
The deployer artifacts in [`storage-audit.md`](../storage-audit.md#deployer-artifacts) recommend S3 Object Lock in compliance mode or a versioned bucket for `audit/`, and the bucket's own access logs.

### Event bridge

`internal/eventbridge` sends only `Push` bodies.
It sends nothing for any other body type, including types it doesn't know, and still advances the cursor past them.
A test covers this.

### Practice in other servers

| | GitHub | GitLab | Gitea 28 |
|---|---|---|---|
| Actor, action, target, time | Yes | Yes | Yes |
| Request ID | `request_id` | Not stored (unverified for its streams) | No |
| Credential used | `token_id`, `hashed_token` | Not in the schema (unverified) | `ActorCredential`, such as `access-token:<id>` |
| Token issue and revoke, org and repo create, visibility, default branch, SSH keys | Yes | Yes | Yes |
| Git push | `git.push`, kept 7 days | Streamed only, not stored | No |
| Signed or chained | Not documented | Not documented (unverified) | No |
| Audit write fails | Unverified | A validation failure is logged and the action proceeds | Logged, and the action proceeds. Written after the action's transaction commits |

Sources: GitHub's [enterprise audit log](https://docs.github.com/en/enterprise-cloud@latest/admin/monitoring-activity-in-your-enterprise/reviewing-audit-logs-for-your-enterprise/about-the-audit-log-for-your-enterprise) and [access token events](https://docs.github.com/en/enterprise-cloud@latest/admin/monitoring-activity-in-your-enterprise/reviewing-audit-logs-for-your-enterprise/identifying-audit-log-events-performed-by-an-access-token), GitLab's [audit event schema](https://docs.gitlab.com/user/compliance/audit_event_schema/) and [`auditor.rb`](https://gitlab.com/gitlab-org/gitlab/-/raw/master/lib/gitlab/audit/auditor.rb), Gitea [PR #38189](https://github.com/go-gitea/gitea/pull/38189) and [`services/audit/event.go`](https://github.com/go-gitea/gitea/blob/main/services/audit/event.go).

margit records the same fields and actions, and adds pushes through the WAL.
It deviates in two places.
Events are signed, so bucket write access isn't enough to forge or change one, as for WAL entries.
The event is written before the action and its failure fails the action, because [principles](../principles.md#fail-closed) don't let a security record be lost silently.
GitLab and Gitea write after the action and continue on failure, so a crash or a store error loses the record.

## Alternatives

- **A hash chain or a signed manifest of audit events.**
  It needs one contended head object, so every host action on every pod serializes on one CAS.
  It detects a deletion in the middle, but an attacker can restore an older signed head and drop the newest events, so it doesn't detect truncation without an anchor outside the bucket.
- **Act first, then write the event.**
  A crash or a failed write then leaves an action with no record, which an attacker who can cause store errors can use.
- **Host actions as WAL entries of a host repository.**
  Every host action would CAS one manifest, with the same contention as a chain, and the WAL's retention and GC would apply to the audit log.
- **Leave `margit-store token issue` offline and unaudited.**
  Service-account tokens live up to 366 days, the longest of any credential, so they need the record most.
  Anyone with the HMAC keys can still mint a token outside margit, and the audit log can't record that.
- **Record the actor in each body type instead of in `Entry`.**
  Every new body type would have to repeat the field, and a consumer couldn't attribute an entry of a type it doesn't know.

## Consequences

- `wal.proto` gains three fields, and `audit.proto` is new.
  Both are additive, and old readers ignore the new fields.
  Entries written before this change have an empty actor.
- `margit-store token issue` now needs the store and the signing keys, and `token revoke` needs the signing keys.
  This is breaking for scripts that call either.
- Whoever runs these commands holds the keys that sign WAL entries, so they can forge entries.
  Bucket write access, which `token revoke` already needed, can't.
- Push entries record the pusher, so `docs/architecture.md` and Spec 10 become accurate.
- Specs change in the implementation: Spec 1 §7, Spec 3 for `audit/<ulid>`, Spec 4 for the new fields and messages, Spec 5 for the entry fields, Spec 7 for the `margit.v1.AuditEvent` prefix, Spec 9 for the command flags, Spec 10 for the pusher.
- `docs/architecture.md` changes in the implementation: "Audit", the GC bullet, the LIST and signature rules in "Storage invariants", and the offline `token issue` in "Authentication".
- Tests:
    - Each listed action writes one verifiable event with the right actor, request ID and body, and the event holds no token value.
    - A failed audit write fails the action: no token in the response, no revocation, no key added, no organization.
    - The fault proxy drops the reply to an audit write, and the write still resolves as written.
    - A push, a repository creation, a visibility change and a default branch change record the actor, token ID and request ID in a verifiable entry.
    - Creating an existing organization writes no event.
    - The event bridge advances past a `SetVisibility` entry and an unknown body type without sending anything.
    - A reader refuses an event whose `id` differs from its key.
    - A fuzz test for `SignedAuditEvent` decoding.
