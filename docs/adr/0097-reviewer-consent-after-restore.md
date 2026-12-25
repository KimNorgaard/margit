# 0097. Reviewer consent after a restore

- Status: accepted
- Date: 2026-12-25
- Feature: [Find users and select reviewers #721](https://github.com/KimNorgaard/margit/issues/721)
- Supersedes, only for `POST` and `DELETE {repo}/reviewers/self`: the rule in [0078](0078-forge-persistence.md#migration-and-restore) that storage is what rejects requests from before a restore, and the rule in [0084](0084-reviewer-search-and-assignment.md#forge-api) that a replay returns the recorded outcome, when the consent value is stale

## Context

[ADR 0084](0084-reviewer-search-and-assignment.md#consequences) deletes all reviewer listings after a restore of the forge database.
A request from before the restore can still arrive afterwards.
A delayed opt-in can list a person who has withdrawn, and a delayed withdrawal can remove a listing made after the restore.
This can also happen after a restore of the bucket or one manifest, because PostgreSQL has no key for a request that never reached the forge.
[ADR 0078](0078-forge-persistence.md#migration-and-restore) requires that such requests are rejected after each of these restores.
Storage can't do that here, because listings and their idempotency keys are only in PostgreSQL.

## Decision

Opting in and withdrawing through the API both need a consent value that stops working when the operator replaces the forge's CSRF key.
The forge already requires [that key](0075-browser-sessions.md#logout-and-failure) wherever the reviewer API can run.

### API

| Route | Change |
|---|---|
| `GET {repo}/reviewers/self` | New. Needs write access and returns `{"consent":"<value>"}` |
| `POST {repo}/reviewers/self` | Needs the value in the new header `Margit-Reviewer-Consent` |
| `DELETE {repo}/reviewers/self` | Needs the same header |

- The value is HMAC-SHA-384 under the CSRF key, in unpadded base64url.
  It covers the text `margit-reviewer-consent-v1`, the caller's account ID and the repository ID, separated by NUL.
  The forge stores nothing for it.
- The GET makes the same caller, account, repository and write checks as the other two.
  It changes nothing and doesn't say whether the caller is listed.
- The POST and the DELETE make those checks, then compare the value in constant time, and only then look up the idempotency key.
  A missing or malformed header is 400.
  A wrong or stale value is 409 with the message `consent value is stale`, also if the key is recorded.
- The request digest covers the operation and the value.
  A recorded key sent with a new value is therefore 409 too.

### Client

1. Get the value and wait for the reply.
1. Only then ask the person to agree to the notice of ADR 0084, or to confirm the withdrawal.
1. Send the request with that value and a new idempotency key.
   After a lost reply, send the same value and key again.

The answer `consent value is stale` refuses only the send that it answers.
An earlier send with the same key can have made the change before the CSRF key was replaced.
What the client must tell the person depends on those sends:

| Earlier sends with this key | Outcome to report |
|---|---|
| None | The request was refused and changed nothing |
| At least one, whatever its answer | The retry was refused, and it is unknown whether an earlier send took effect. The person may be listed or not |

In both cases the client then starts again at step 1 if the person still wants the change.
It must never replace the value of a request that the person has already confirmed.
Otherwise a GET that is delayed past a restore would give an old decision a fresh value.
The forge can't detect a client that breaks this rule.

### Restore

This applies to a restore of the forge database, the bucket or one manifest.
A failover to a standby that lacks commits counts as a database restore.
The steps are those of [ADR 0095](0095-browser-reviewer-assignment.md#restore), so one procedure covers the API and the browser forms:

1. Remove `-reviewer-secret-file` and, if set, `-browser-pull-requests` from every forge pod, and wait until the old pods have stopped.
1. Follow every [restore step of ADR 0087](0087-review-storage.md#restore), even if only the database is restored.
   Without the confirmation that no earlier storage write can still land, don't restore.
   For a database, also follow the [forge database procedure](../recovery.md#forge-database).
1. Delete every reviewer listing, also after a restore of only the bucket or one manifest.
1. Give every forge pod a new CSRF key that was never used before, and wait until no pod has the old one.
1. Finish the [reconciliation](../recovery.md#reconcile-with-storage), then set the flags again.

A POST or DELETE from before the restore then gets 409 and changes nothing, whether or not PostgreSQL holds its key.
The forge can't detect a restore or a reused CSRF key, so skipping a step is unsupported.

### Schema

The `idempotency_keys` table requires a pull request and a version, so it can't record a listing operation.
ADR 0084 already needs such records.
Before these routes ship, a new migration must let a row leave out the pull request, version and comment together and hold the outcome of a listing operation instead.
Keys stay unique per repository and account across all operations.
The consent value itself needs no table or column.

## Alternatives

- Deleting the listings alone doesn't stop a request that arrives later.
- A withdrawal without the value could remove a listing made after the restore, which ADR 0078 forbids.
- Keeping withdrawals or an epoch in PostgreSQL fails, because the restore rewinds them too.
- An epoch in the configuration adds a setting that does the same as replacing the CSRF key.
- A time limit on requests depends on the clocks of clients and pods, and makes the operator wait after a restore.
- Waiting until all access tokens from before the restore expire keeps the API off for hours.

## Consequences

- Opting in and withdrawing each take one more request.
- Replacing the CSRF key without a restore also makes values stale.
  A client that lost a reply then can't learn the outcome from a retry, and a refused withdrawal leaves the listing in place until the person confirms it again or it expires.
  During that rollout, pods with different keys can answer 409.
- A restore of even one manifest removes the listings of every repository and makes every consent value and form token stale, because all repositories share the CSRF key.
- ADR 0078 still blocks other Forge API writes after a restore, including assignment, until their delayed requests are rejected too.
- The browser forms of [ADR 0095](0095-browser-reviewer-assignment.md#forms) don't use the consent value, because their form token depends on the same key.
- The routes of ADR 0084 aren't built yet, so the change breaks no client.
  The forge schema changes as described above, and no storage route, bucket format or flag changes.
- Update Spec 14, the architecture, threat model, deployment guide and recovery guide with the implementation.
- Test a database restore from before the listing, from between listing and withdrawal, and from after the withdrawal.
    - Deliver the delayed POST and its retry, and expect 409 and no listing.
    - List the person again, deliver the delayed DELETE and its retry, and expect 409 and an unchanged listing.
    - Repeat both with the old CSRF key and a backup without the request's key, and expect the change to happen, which shows that the new key is needed.
- Hold a POST before it reaches the forge, withdraw, restore only one manifest and follow the steps.
  Deliver the POST, and expect 409 and no listing.
  Repeat with the old CSRF key, and expect a listing.
  Do the same with a restore of only the bucket, and with a held DELETE and a new listing.
- Hold a GET until after a withdrawal and a restore, and expect the client to send no POST until the person agrees after the reply.
  Do the same for a withdrawal.
- Rehearse a database-only restore without the provider's confirmation, and expect it to stop before the restore, as in ADR 0087.
- Send a value of another account and of another repository to both routes, and expect 409.
- Without a restore, lose the reply to each request and retry on another pod, and expect the first result.
  List, withdraw and retry the first request, and expect no listing.
- Opt in and withdraw in a repository without pull requests, and replay both.
  Reuse such a key for a pull request, and a pull request's key for a listing, and expect 409.
  Test the migration with existing keys.
- Commit a POST, lose its reply, replace the CSRF key without a restore and retry.
  Expect 409, an unchanged listing and a client that reports an unknown outcome.
  Do the same with a DELETE.
  Send a first request with a stale value, and expect the client to report a refusal.
- Withdraw with an old value after a key change, and expect 409, then success with a new value and a new key.
- Call the GET as a reader and as a service account, and expect 403.
