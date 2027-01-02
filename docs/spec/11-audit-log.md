# 11. Audit log

- Status: draft
- Updated: 2027-01-02

## Abstract

This document specifies how margit records who did what.
Changes to a repository are recorded in that repository's write-ahead log, and each entry names its actor.
Actions that belong to no repository, such as issuing a token, are recorded as signed audit events under `audit/<ulid>`.
Both kinds of record are signed with the keys that sign WAL entries, so bucket write access alone cannot forge or alter one.
Bucket write access can delete one, and this document says what that means.

## 1. Introduction

An audit log answers three questions after the fact: who acted, what they did, and when.
margit records repository changes and host actions separately.

A repository change already produces a signed WAL entry ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).
The entry is committed in the same manifest compare-and-swap as the change, so it cannot exist without the change or the change without it.
Adding the actor to the entry makes the WAL the repository's audit log, with no second record to keep in step.

A host-level action, such as issuing an access token or creating an organization, changes no repository.
It has no WAL to go into, and we do not want one shared log for the whole host.
A shared log would need one contended object that every host action on every pod writes, and every such action would wait on it.
So each host action writes its own immutable object, `audit/<ulid>`, and nothing else ever names it.

The design follows [ADR 0026](../adr/0026-audit-log.md) with one exception for Gitea commit statuses ([ADR 0131](../adr/0131-gitea-commit-statuses.md)).
These unsigned display rows produce neither a WAL entry nor a host audit event ([Spec 4, Data formats](04-formats.md#512-gitea-commit-statuses)).
Each row names the reporter subject, token ID and request ID, but a bucket writer can alter them and eviction removes the attribution.

## 2. Actors

Every record names its actor with the same three fields, in WAL entries ([Spec 4, Data formats](04-formats.md)) and in audit events alike.

| Field | Meaning |
| --- | --- |
| `actor` | Who acted. |
| `actor_token_id` | The ID of the access token the actor authenticated with, or empty when no token was used. |
| `request_id` | The ULID of the HTTP request that caused the action, or empty when no request did. |

`actor` takes one of four forms.

| Form | Used for |
| --- | --- |
| A principal's subject, such as `serviceaccount:ci` or `oidc-<issuer-key>:<sub>` ([Spec 9, Authentication and authorization](09-auth.md)) | An action an authenticated principal requested. |
| `operator` | An action taken by an operator command, which the object store credentials authorize rather than a principal. |
| `pod:<hostname>` | An action a pod takes on its own, such as publishing its signing keys at startup. |
| `forge:<client-id>` | The cancellation of a merge or the registration of an automatic version, which a forge requests with its own credential and without a principal ([Spec 4, Data formats](04-formats.md), sections 4.11 and 4.13). No other WAL entry and no audit event has this form. |

The prefix `forge:` is reserved for the actor of these two entries in the write-ahead log ([ADR 0101](../adr/0101-forge-cancellation-actor.md), [ADR 0112](../adr/0112-automatic-pull-request-versions.md#formats)).
Both belong to a repository, so neither writes an audit event.
A writer MUST NOT sign an audit event whose `actor` starts with `forge:`.
The rule covers the actor that a reader decodes from the signed bytes, because an encoder can write a second `actor` from the unknown fields after the known one, and a decoder uses the last value.
Reading has no such check, so an operator can still find an event that breaks the rule.

`actor_token_id` lets an operator who revokes a leaked token find the audited actions that used it.
A pod generates `request_id` for each HTTP request, returns it in the `X-Request-Id` response header, and logs it, so a record can be matched with the log lines of its request.
A pod MUST generate the request ID itself and MUST NOT take it from the client, because a client could otherwise make two requests look like one.

A record MUST NOT hold an access token, a secret, or any other credential.
Tokens appear only by their ID.

A WAL entry can also name the actor's human account in `actor_account_id` ([Spec 4, Data formats](04-formats.md), section 4.2).
An audit event has no such field.

## 3. Audit events

### 3.1. SignedAuditEvent

Each `audit/<ulid>` object holds one `SignedAuditEvent`.
Like `SignedEntry`, it keeps the encoded event as raw bytes and puts the signatures beside them, because protobuf encoding is not canonical and a verifier must never re-encode what it checks ([Spec 4, Data formats](04-formats.md)).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `event` | `bytes` | Protobuf-encoded `AuditEvent` message. |
| 2 | `signatures` | `repeated Signature` | Signatures covering the prefix and exact `event` bytes. |

### 3.2. AuditEvent

`AuditEvent` carries five header fields and a `oneof body` whose cases begin at field `16`, as in `Entry`.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `id` | `string` | The ULID in the event's key. |
| 2 | `time` | `google.protobuf.Timestamp` | Timestamp from the writing pod's clock. |
| 3 | `actor` | `string` | Who acted (section 2). |
| 4 | `actor_token_id` | `string` | Token the actor authenticated with, or empty. |
| 5 | `request_id` | `string` | ULID of the HTTP request, or empty. |
| 16 | `token_issued` | `TokenIssued` | `oneof body` case for a new access token. |
| 17 | `token_revoked` | `TokenRevoked` | `oneof body` case for a token revocation. |
| 18 | `signing_key_added` | `SigningKeyAdded` | `oneof body` case for a key added to `auth/signing-keys`. |
| 19 | `organization_created` | `OrganizationCreated` | `oneof body` case for a new organization. |
| 20 | `signing_key_revoked` | `SigningKeyRevoked` | `oneof body` case for a revocation of signing keys. |
| 21 | `session_grant` | `SessionGrant` | `oneof body` case for the grant of a browser session. |
| 22 | `session_end_requested` | `SessionEndRequested` | `oneof body` case for a verified request to end a browser session. |
| 23 | `account_directory_intent` | `AccountDirectoryIntent` | Proposed change to the account directory. |
| 24 | `signer_key_added` | `SignerKeyAdded` | Proposed addition of a person's SSH signer key. |
| 25 | `signer_key_removed` | `SignerKeyRemoved` | Proposed removal of a person's SSH signer key. |
| 26 | `signer_keys_initialized` | `SignerKeysInitialized` | Proposed first write of `auth/signer-keys`. |
| 27 | `signer_keys_signed` | `SignerKeysSigned` | Proposed new signature on `auth/signer-keys`. |
| 28 | `signer_keys_restored` | `SignerKeysRestored` | Proposed replacement of `auth/signer-keys` by a copy. |
| 29 | `review_grant` | `ReviewGrant` | `oneof body` case for a sign-in to confirm one approval or merge. |
| 30 | `ssh_login_keys_changed` | `SSHLoginKeysChanged` | Proposed write of `auth/ssh-login-keys`. |
| 31 | `ssh_login_issued` | `SSHLoginIssued` | Sign-in to manage SSH login keys. |
| 32 | `ref_policy_grant` | `RefPolicyGrant` | Sign-in to edit branch protection. Reader only. |
| 33 | `relationship_change_attempted` | `RelationshipChangeAttempted` | Proposed changes to one organization in OpenFGA. |

`id` is inside the signed bytes for the same reason `Entry` carries `repo_id` and `seq`.
Without it, anyone with bucket write access could copy a validly signed event to a second key and make one action appear twice.

`time` is informational.
Pods do not share a clock, and the order of two events from different pods is not defined.

### 3.3. Bodies

`AccountDirectoryIntent` records a proposed [account directory generation](04-formats.md#59-account-directory).
An intent can survive a failed write or a lost race.
Its presence alone proves neither publication nor ownership of an account.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `directory_id` | `string` | Directory ULID. |
| 2 | `epoch` | `string` | Archive epoch ULID. |
| 3 | `generation` | `uint64` | Proposed generation. |
| 4 | `writer_token` | `bytes` | The proposed directory's 16-byte writer token. |
| 5 | `mutation` | `AccountMutation` | Initialization, binding, client update, re-signing, recovery, suspension or reactivation. |
| 6 | `issuer` | `string` | Exact issuer URL for a bind. |
| 7 | `subject` | `string` | Exact external subject for a bind. |
| 8 | `account_id` | `string` | Proposed account ULID for a bind, or the account to suspend or reactivate. |

Only a bind sets fields 6 and 7.
Only a bind, a suspension or a reactivation sets field 8.
A suspension or reactivation requires a version 2 directory ([Spec 4, Data formats](04-formats.md#595-version-2)).
The event ID identifies the proposal, even when two writers propose the same generation.
A reader matching a verified event to a verified directory MUST check the event ID, a nonempty actor and every intent field against the proposed change.
For a bind, the binding with that event ID supplies the subject and account ID.
The issuer comes from the directory.
For a suspension or a reactivation, the state record with that event ID supplies the account ID.

An administrator suspends or reactivates an account with an access token, and the intent names that token in `actor_token_id`.
Without it, an operator who revokes a leaked token could not find the accounts it suspended or reactivated.
A writer MUST NOT sign the intent of a suspension or a reactivation unless `actor_token_id` is a ULID.
A reader matching such an intent to a directory MUST reject it unless `actor_token_id` is a ULID.
Reading or listing the event on its own does not apply this rule, so an operator can still find an intent that breaks it.
Other mutations can leave the field empty, because operator commands and sign-ins use no access token.

`TokenIssued` records a new access token, apart from the short-lived tokens of a browser session, which `SessionGrant` covers.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `token_id` | `string` | The token's ID. |
| 2 | `subject` | `string` | The token's subject. |
| 3 | `scopes` | `repeated string` | The token's scopes. |
| 4 | `expires` | `google.protobuf.Timestamp` | The token's expiry time. |

`TokenRevoked` records one revocation.
It sets `token_id` for a single token, or `subject` and `before` for every token of a subject issued before that time ([Spec 9, Authentication and authorization](09-auth.md)).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `token_id` | `string` | The revoked token's ID. |
| 2 | `subject` | `string` | The subject whose tokens are revoked. |
| 3 | `before` | `google.protobuf.Timestamp` | Tokens of `subject` issued before this time are revoked. |

`SigningKeyAdded` records a public key added to `auth/signing-keys` ([Spec 7, Signatures](07-signatures.md)).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `key_id` | `string` | The key's ID. |
| 2 | `algorithm` | `string` | The key's algorithm, `"ML-DSA-87"` or `"ECDSA-P384-SHA384"`. |

`OrganizationCreated` records a new organization ([Spec 6, Names and repository creation](06-names.md)).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `org_id` | `string` | The organization's ULID, `Organization.id`. |
| 2 | `name` | `string` | The organization's name. |

`SigningKeyRevoked` records that an operator endorsed the messages a compromised key pair signed before a cut-off ([Spec 7, Signatures](07-signatures.md)).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `key_ids` | `repeated string` | The revoked key IDs. |
| 2 | `before` | `google.protobuf.Timestamp` | The cut-off. Messages stored before it are endorsed. |

`SessionGrant` records the grant of a browser session ([Spec 9, Authentication and authorization](09-auth.md), section 7.6).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `session_id` | `string` | The session's ULID, which is also the ID of every token issued for it. |
| 2 | `subject` | `string` | The session's subject. |
| 3 | `scopes` | `repeated string` | The session's scopes, reduced to `read`. |
| 4 | `expires` | `google.protobuf.Timestamp` | The session's expiry time. |
| 5 | `writable` | `repeated uint32` | The record's `writable`, the positions in `scopes` that also had `write` or `admin` ([Spec 4, Data formats](04-formats.md), section 5.8). Empty unless the session was created with write. |

A session token shares the grant's ID and has no separate `TokenIssued` event, because the web UI gets one for almost every page.

`SessionEndRequested` records a request to end a session whose secret the pod has verified.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `session_id` | `string` | The session's ULID. |
| 2 | `subject` | `string` | The session's subject. |

Concurrent logout requests can repeat this event.
A request that finds the session absent, ended or long expired writes none.
Neither event proves that its object write completed.

Five bodies record writes of `auth/signer-keys` ([Spec 3, Bucket layout](03-bucket-layout.md#410-signer-keys)).
Each records a proposed write, so the event alone doesn't prove that the write took effect.
The change took effect if the key in the object names the event, or if a later version of the object followed from it.

`SignerKeyAdded` and `SignerKeyRemoved` have the same fields.
The actor of the event is whoever asked, who isn't the owner when an administrator removes a key.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `fingerprint` | `bytes` | The 32-byte SHA-256 digest of the public key. |
| 2 | `algorithm` | `string` | The SSH key type. |
| 3 | `account_id` | `string` | The account that owns the key. |
| 4 | `directory_id` | `string` | The ID of the account directory. |
| 5 | `generation` | `uint64` | The proposed generation. |

`SignerKeysInitialized` has only `directory_id` as field 1, because the first generation is always 1.
`SignerKeysSigned` has `directory_id` as field 1 and the proposed `generation` as field 2.

`SignerKeysRestored` names the copy, so the keys that came back can be compared with it later.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `directory_id` | `string` | The ID of the account directory. |
| 2 | `generation` | `uint64` | The proposed generation. |
| 3 | `copy_sha256` | `bytes` | The SHA-256 digest of the copy. |
| 4 | `removed_fingerprints` | `repeated bytes` | The keys that the operator named as removed since the copy. |

`ReviewGrant` records that storage authorized a sign-in to confirm one approval or one merge in the browser ([ADR 0109](../adr/0109-review-grant-event.md)).
The person gets a cookie that can confirm only that action, and the event lets an operator find the cookie's ID and revoke it.
The callback of a sign-in for an approval writes it ([Spec 9, Authentication and authorization](09-auth.md), section 7.4.1), which is off by default.
With browser merges enabled, the callback of a sign-in for a merge writes it too (section 7.4.2 there).

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `token_id` | `string` | The token ID in the cookie. It is the ID to revoke, and the `actor_token_id` of the WAL entry made with the cookie. |
| 2 | `subject` | `string` | The verified, issuer-qualified subject in the cookie. |
| 3 | `scopes` | `repeated string` | Exactly one scope, the cookie's `<org>/<repo>:write`. |
| 4 | `expires` | `google.protobuf.Timestamp` | The time from which storage refuses the cookie. |
| 5 | `purpose` | `ReviewGrantPurpose` | What the cookie can confirm. |

`ReviewGrantPurpose` has these values.

| Value | Name | Meaning |
| --- | --- | --- |
| 0 | `REVIEW_GRANT_PURPOSE_UNSPECIFIED` | Never written. |
| 1 | `REVIEW_GRANT_PURPOSE_APPROVAL` | The cookie can confirm an approval. It expires 30 minutes after its issue time, which is the time in `token_id`. |
| 2 | `REVIEW_GRANT_PURPOSE_MERGE` | The cookie can confirm a merge. It expires at the deadline of the merge ticket, however late the person signs in. |

The header's `actor` is the subject, and `actor_token_id` is empty because the person used no margit token.
The event doesn't prove that the browser got the cookie, or that the person saw the page or confirmed anything.
It names no pull request, because events are never deleted and would otherwise keep a record of every review a person opened and abandoned.
The WAL entry of the approval or merge holds what was confirmed.
The scope names the repository as it was called at sign-in, so after a rename the event alone doesn't identify it.

`SSHLoginKeysChanged` describes one proposed write of the [SSH login registry](03-bucket-layout.md#411-ssh-login-keys) ([ADR 0135](../adr/0135-ssh-login-grants.md)).
The event alone proves neither ownership nor a grant, since the write can fail after the event.
Writers use this body for initialization, re-signing, addition, renewal, revocation, exemption and restore.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `operation` | `SSHLoginOperation` | Proposed change. |
| 2 | `directory_id` | `string` | Account directory ULID. |
| 3 | `epoch` | `string` | Proposed registry epoch ULID. |
| 4 | `generation` | `uint64` | Proposed registry generation. |
| 5 | `fingerprint` | `bytes` | SHA-256 digest of the SSH wire key. |
| 6 | `algorithm` | `string` | SSH key type. |
| 7 | `account_id` | `string` | ULID of the account that owns the key. |
| 8 | `grant_token_id` | `string` | Token ID of the proposed grant or the grant being revoked, if any. |
| 9 | `grant_expires` | `google.protobuf.Timestamp` | Expiry of that grant. |
| 10 | `scopes` | `repeated string` | Exact reduced Git scopes on add or renewal. |

`SSHLoginOperation` has these values.

| Value | Name | Meaning |
| --- | --- | --- |
| 0 | `SSH_LOGIN_OPERATION_UNSPECIFIED` | Unset. |
| 1 | `SSH_LOGIN_OPERATION_INIT` | Create the registry with generation 1 and a fresh epoch. |
| 2 | `SSH_LOGIN_OPERATION_SIGN` | Sign the registry again. |
| 3 | `SSH_LOGIN_OPERATION_ADD` | Register one key and grant access. |
| 4 | `SSH_LOGIN_OPERATION_RENEW` | Replace one key's grant. |
| 5 | `SSH_LOGIN_OPERATION_REVOKE` | Revoke one key permanently. |
| 6 | `SSH_LOGIN_OPERATION_EXEMPT` | Exclude one tombstone from its owner's total. |
| 7 | `SSH_LOGIN_OPERATION_RESTORE` | Restore the registry with a fresh epoch and no grants. |

Only add, renewal, revocation and exemption name a key and owner in fields 5 to 7.
The header identifies who requested the change.
For an operator command, `actor` is `operator` and `actor_token_id` and `request_id` are empty.
For an owner's request, they hold the subject, the token ID used for this request and the HTTP request ID.
The token used to revoke a key can differ from the one that granted access.

`SSHLoginIssued` records a sign-in to manage SSH login keys before storage sets the confirmation cookie ([ADR 0135](../adr/0135-ssh-login-grants.md)).
The header's `actor` is the subject, `actor_token_id` is empty and `request_id` identifies the callback.
The event precedes the final account check, so a refused sign-in can leave an event.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `token_id` | `string` | The cookie's ULID and the ID to revoke. |
| 2 | `subject` | `string` | The verified, issuer-qualified subject. |
| 3 | `scopes` | `repeated string` | The exact reduced Git scopes in the cookie, empty for listing and revocation only. |
| 4 | `expires` | `google.protobuf.Timestamp` | Cookie expiry, ten minutes after the issue time in `token_id`. |

The event cannot prove that the browser received the cookie or that a key received a grant.
Any [grant](04-formats.md#513-ssh-login-keys) made with the cookie shares its token ID but expires eight hours after sign-in.
[Revocation](09-auth.md#6-revocations) matches the grant by that ID or by subject and the issue time in the ID, even after the cookie expires.

`RefPolicyGrant` identifies a sign-in to edit one repository's branch protection ([ADR 0143](../adr/0143-browser-ref-policy.md)).
This release reads the body but never writes it.
The event precedes final account confirmation and proves neither cookie delivery nor a policy change.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `subject` | `string` | Issuer-qualified subject. |
| 2 | `account_id` | `string` | Stable human account ID. |
| 3 | `token_id` | `string` | ID to revoke the grant. |
| 4 | `org` | `string` | Organization name at sign-in. |
| 5 | `repo` | `string` | Repository name at sign-in. |
| 6 | `repo_id` | `string` | Repository ULID. |
| 7 | `issued_at` | `google.protobuf.Timestamp` | Issue time. |
| 8 | `expires` | `google.protobuf.Timestamp` | Expiry ten minutes after issue. |

`RelationshipChangeAttempted` describes one proposed OpenFGA transaction for an organization ([ADR 0146](../adr/0146-openfga-relationship-writes.md)).
The event's `id` is the proposed revision.
The event alone cannot establish that OpenFGA committed the transaction.

This release can read the body but has no writer for it ([Spec 4, Data formats](04-formats.md#62-release-compatibility-policy)).
The [Storage API audit routes](13-storage-api.md#10-audit-log) return the event header and signing key IDs without this body.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 1 | `acting_account_id` | `string` | Account ID of the header's `actor`, empty if the actor has no account. |
| 2 | `store_id` | `string` | OpenFGA store ID. |
| 3 | `model_id` | `string` | OpenFGA authorization model ID. |
| 4 | `org_id` | `string` | Organization ID. |
| 5 | `prior_revision` | `string` | Revision the transaction would replace, empty only on initialization. |
| 6 | `changes` | `repeated RelationshipChange` | All proposed changes except the revision, including changes required by the requested one. |

Each `RelationshipChange` has an `operation` in field 1 and a `oneof relationship` in fields 2 through 6.
`RelationshipOperation` is 1 for an addition and 2 for a removal.
A role change takes two entries, one to remove the old role and one to add the new one.
If the reader does not recognize the relationship, the entry keeps its place in `changes` with `relationship` unset.

| Field | Name | Type | Description |
| --- | --- | --- | --- |
| 2 | `organization_initialization` | `OrganizationInitialization` | Addition of the permanent initialization marker. The message has no fields. |
| 3 | `organization_member` | `OrganizationMember` | An account's explicit organization role, member or owner. |
| 4 | `team` | `Team` | A team ID and name. Addition reserves the name, binds the team to the organization and marks it active. Removal clears only the active marker. |
| 5 | `team_member` | `TeamMember` | Membership of one account in one team. |
| 6 | `repository_grant` | `RepositoryGrant` | One repository role, reader, writer or admin. The `grantee` selects either `account_id` or `team_id`, so direct and team grants remain distinct. |

New kinds of host action add body cases.
A reader that decodes an event whose body carries a field number it does not recognize gets no body, and MUST skip the body rather than fail.
The event's other fields still hold, so the Storage API lists such an event without a body ([Spec 13, Storage API](13-storage-api.md)).

## 4. Signatures

An event is signed with the pod's hybrid key pair, the one that signs WAL entries ([Spec 7, Signatures](07-signatures.md)).
The signed message is the 20 ASCII bytes `margit.v1.AuditEvent`, one zero byte (`0x00`), and the exact bytes of `SignedAuditEvent.event`.
The prefix differs from the one WAL entries use, so a signature over an event never verifies as a signature over an entry, and the reverse.

Both signatures MUST verify against trusted key IDs, exactly as for a WAL entry.

## 5. Writing an event

A writer builds the event, signs it, and stores it, in this order:

1. Choose a fresh ULID from the pod's clock, and set `id` to it and `time` to the same instant.
1. Encode `AuditEvent` once, sign the prefixed bytes, and encode `SignedAuditEvent`.
   If the result is over 64 KiB, the writer MUST fail, because readers refuse it (section 7).
1. Write the result to `audit/<id>` with a create-only write.

The ULID is fresh, so no other writer uses the key.
That settles an unknown outcome simply.
If the write times out, fails with a 5xx, or returns 412, the writer reads the key back.
If it holds the writer's exact bytes, the event is written.
If the key is absent, the writer sends the write again, up to three times.
If the key holds other bytes, the write fails.
A writer MUST NOT report an event as written until a write or a read-back has shown it in the bucket.

A writer MUST NOT overwrite or delete an event.

## 6. Recorded host actions

Each host action writes one event per change, with the body named below.
An event is written before its action, and a failed write stops the action.
So the log can hold an event for an action that a later failure stopped, but never an action without its event.
Key publication is the exception, because its event is signed with the key it records.
A writer MUST stop before writing `auth/ssh-login-keys` if it cannot confirm the signed audit event for this attempt.
A pod MUST confirm one signed `SSHLoginIssued` event before it asks for account confirmation and sets the SSH login cookie, because an operator revokes the ID recorded there.

| Action | Body | Actor | Order |
| --- | --- | --- | --- |
| Issuing a service-account token with the operator tool | `TokenIssued` | `operator` | Before the token is printed. |
| Issuing a service-account token through the Storage API | `TokenIssued` | The caller | Before the token is sent. |
| Issuing a human token in a token exchange or storage's browser login | `TokenIssued` | The login's subject, with `request_id` | Before the token is sent. A failed write fails the login with HTTP 500 ([Spec 9, Authentication and authorization](09-auth.md)). |
| Completing a sign-in for an approval in the browser | `ReviewGrant` | The login's subject, with `request_id` | After the access check, and before the account is confirmed and the cookie is set. A failed write fails the sign-in with HTTP 500 ([Spec 9, Authentication and authorization](09-auth.md), section 7.4.1). |
| Completing a sign-in for a merge in the browser | `ReviewGrant` | The login's subject, with `request_id` | After the checks of access, the forge client and the deadline, and before the account is confirmed and the cookie is set. A failed write fails the sign-in with HTTP 500 ([Spec 9, Authentication and authorization](09-auth.md), section 7.4.2). |
| Completing a sign-in for SSH login keys | `SSHLoginIssued` | The login's subject, with `request_id` | After the registry, account and revocation checks, before final account confirmation and setting the cookie. A failed write fails the sign-in with HTTP 500 ([Spec 9, Authentication and authorization](09-auth.md), Section 7.4.3). |
| Creating a browser session | `SessionGrant` | The session's subject, with `request_id` | Before `sessions/<id>/record` is written. A failed write fails the login with HTTP 503 ([Spec 13, Storage API](13-storage-api.md)). |
| Ending a browser session | `SessionEndRequested` | The session's subject, with `request_id` | After a GET finds no logout marker, and before `sessions/<id>/ended` is written. A failed write fails the logout with HTTP 503. |
| Revoking a token ID or a subject with the operator tool | `TokenRevoked` | `operator` | Before `auth/revocations` changes. |
| Revoking a token ID or a subject through the Storage API | `TokenRevoked` | The caller | Before `auth/revocations` changes. |
| Binding a subject to a new account with the operator tool | `AccountDirectoryIntent` | `operator` | Before the conditional write of `auth/accounts`. A retry after a lost race writes another event. |
| Binding a subject to a new account at sign-in, in `automatic` mode ([Spec 9, Authentication and authorization](09-auth.md), section 7.8) | `AccountDirectoryIntent` | The login's subject, with `request_id` | Before the conditional write of `auth/accounts`, and before the token or session is created. A retry after a lost race writes another event. |
| Adding or removing a signer key through the Storage API | `SignerKeyAdded` or `SignerKeyRemoved` | The caller | Before each conditional write of `auth/signer-keys`. A retry after a lost race writes another event. |
| Creating, signing or restoring `auth/signer-keys` with the operator tool | `SignerKeysInitialized`, `SignerKeysSigned` or `SignerKeysRestored` | `operator` | Before the conditional write of `auth/signer-keys`. |
| Adding, renewing or revoking a login key as its owner | `SSHLoginKeysChanged` | The owner | Before each conditional write of `auth/ssh-login-keys`. |
| Initializing, re-signing or restoring `auth/ssh-login-keys`, revoking a login key or exempting a tombstone | `SSHLoginKeysChanged` | `operator` | Before each conditional write of `auth/ssh-login-keys`. |
| Creating an organization | `OrganizationCreated` | The caller | After a GET finds no organization, and before the create-only PUT ([Spec 6, Names and repository creation](06-names.md)). |
| A pod adding its public key to `auth/signing-keys` | `SigningKeyAdded`, one per added key | `pod:<hostname>` | After the key set holds the key, and before the pod opens its listener. |
| Revoking signing keys with the operator tool | `SigningKeyRevoked` | `operator` | Before the first endorsement is written. A rerun after a failure writes a second event. |

`TokenIssued.expires` equals the token's `expires_at`, which counts from the time in the token ID ([Spec 9, Authentication and authorization](09-auth.md)).
A subject revocation records the `before` it writes, and a token ID revocation leaves `before` unset.

A pod records only the keys that its own write to `auth/signing-keys` added, so two pods that start together with the same new keys record them once.
If the pod stops between publishing a key and writing its event, the event is lost, and no later start records it, because the key is then present.
The same happens when the reply to the pod's write is lost, because the read-back finds the key present and cannot tell which pod's write added it.
A failed event write stops the pod from serving.

The operator tools sign with the pods' signing keys.
An operator runs them in a storage pod, which holds those keys, and does not copy the keys elsewhere ([ADR 0026](../adr/0026-audit-log.md)).

## 7. Reading an event

A reader of `audit/<ulid>` MUST check, in this order:

1. The object is at most 64 KiB.
   An event holds a few short strings, so a larger object is not an event, and the limit keeps a reader from loading whatever a bucket attacker stores.
1. Both signatures verify over the prefixed `SignedAuditEvent.event` bytes.
1. The decoded `AuditEvent.id` equals the ULID in the key.

If any check fails, the reader MUST treat the object as corrupt and MUST NOT report the event.

## 8. Listing and retention

Nothing names an audit event, so the only way to find the events is to list `audit/`.
That is an exception to the rule that readers do not list the bucket ([Spec 3, Bucket layout](03-bucket-layout.md)), and it is safe.
The rule exists because a listed pack or WAL entry can be visible before what it depends on, or can belong to a commit that never happened.
An event depends only on its signing keys, which a pod publishes before it signs anything, and an event that is in the bucket is complete.

The Storage API lists and reads events for a host admin ([Spec 13, Storage API](13-storage-api.md)).

Audit events are never deleted, by garbage collection or anything else.
No retention period is specified yet.

## 9. What an audit log cannot prove

A signed event cannot be forged or changed without detection.
It can be deleted, by anyone with delete access to the bucket, and margit cannot detect that.

We considered chaining events, each naming the hash of the one before.
A chain needs one head object that every host action updates, so every action on every pod waits on one compare-and-swap.
It also catches only a deletion in the middle.
An attacker who can write the head can restore an older head, which is validly signed, and drop the newest events with nothing to show for it.
Closing that gap needs a copy of the head outside the bucket, which is a deployment's choice, not a format.

A deployment that needs deletions to be detectable or impossible SHOULD store `audit/` in a bucket with object versioning or S3 Object Lock in compliance mode, and SHOULD keep the object store's access logs.
The audit log shares its bucket with everything else, so Object Lock there needs a retention set on each object under `audit/`, and not a default retention on the bucket ([Spec 2, The object store contract](02-object-store.md), Section 7.2).

## 10. Not specified yet

- Retention of audit events is not specified yet.

## References

This specification relies on the BCP 14 requirement keywords and the companion specifications in this series.

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- [Spec 2, The object store contract](02-object-store.md).
- [Spec 3, Bucket layout](03-bucket-layout.md).
- [Spec 4, Data formats](04-formats.md).
- [Spec 5, The write-ahead log and commit protocol](05-wal.md).
- [Spec 6, Names and repository creation](06-names.md).
- [Spec 7, Signatures](07-signatures.md).
- [Spec 9, Authentication and authorization](09-auth.md).
- [Spec 13, Storage API](13-storage-api.md).
- [ADR 0026, Audit log](../adr/0026-audit-log.md).
- [ADR 0075, Browser sessions for the web UI](../adr/0075-browser-sessions.md).
- [ADR 0101, Actor of a merge cancellation](../adr/0101-forge-cancellation-actor.md).
- [ADR 0109, Audit event for a review sign-in](../adr/0109-review-grant-event.md).
- [ADR 0131, Gitea commit statuses for display](../adr/0131-gitea-commit-statuses.md).
- [ADR 0135, SSH login keys and eight-hour grants](../adr/0135-ssh-login-grants.md).
- [ADR 0146, Organization changes and revocation in OpenFGA](../adr/0146-openfga-relationship-writes.md).
