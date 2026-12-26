# 0099. Forge API writes after a restore

- Status: accepted, the result that a retry returns, only for the description fields and the state of an edited pull request, and sending an outstanding request again, only for edits of a description, superseded by [0105](0105-pull-request-description.md)
- Date: 2026-12-25
- Feature: [Find users and select reviewers #721](https://github.com/KimNorgaard/margit/issues/721), [Forge API #50](https://github.com/KimNorgaard/margit/issues/50) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)
- Supersedes, only for the routes below: the rule in [0078](0078-forge-persistence.md#migration-and-restore) that storage rejects pre-restore requests, except for merges, and the rule in [0084](0084-reviewer-search-and-assignment.md#forge-api) that a replay returns the recorded outcome, when the intent value is stale

## Context

A Forge API write from before a restore can arrive later and repeat a comment, close a reopened pull request or assign a removed reviewer.
The restored database can lack its key, and storage can't refuse it because these changes are only in PostgreSQL.
Replacing the forge's CSRF key already stops delayed listings ([ADR 0097](0097-reviewer-consent-after-restore.md)) and browser forms ([ADR 0095](0095-browser-reviewer-assignment.md#restore)).

## Decision

These routes under `/-/forge/v1/repos/{org}/{repo}` need an intent value that a new CSRF key makes stale:

- Existing: `POST /pulls`, and `POST /pulls/{id}/versions`, `/comments` and `/close`.
- Not built: `POST /pulls/{id}/reviewers`, `DELETE /pulls/{id}/reviewers/{handle}` and `POST /pulls/{id}/merge`.

Listing routes and browser forms keep their own values and refuse this one, and approval is out of scope.

### API

- The new route `GET /-/forge/v1/repos/{org}/{repo}/write-intent` returns `{"intent":"<value>"}`.
  It makes the same access checks as the writes and changes nothing.
- The value is built like the [consent value](0097-reviewer-consent-after-restore.md#api), but over the text `margit-write-intent-v1`, the caller's account ID and the repository ID.
  It isn't stored and grants nothing without an access token.
- A write carries it in the new header `Margit-Write-Intent`.
  The forge checks access, then compares the value in constant time, and only then looks up the idempotency key or compares branches.
- A missing, repeated or malformed header is 400, and a wrong or stale value is 409 with the message `intent value is stale`, also if the key is recorded.
- The request digest doesn't cover the value, so recorded keys stay valid.

### Merge

The merge route checks the value before it creates a [reservation](0092-browser-merge.md#reservation), and a stale value leaves an existing one unchanged.
Otherwise a delayed merge could block close and refresh until an operator reconciles it, because storage refuses merge and cancel after a restore.
[Recovery](0092-browser-merge.md#recovery) needs no value, and all other merge rules stay in force.

A fresh value doesn't show that storage still accepts merges.
The registration check that ADR 0092 requires before a reservation is therefore a new request to storage each time, the existing [Get a registration](0087-review-storage.md#operations) with the marker that the merge binding will hold.
After a restore storage refuses it, because the pod's `restored-` marker never equals the one in the manifest.
Unless storage returns the matching registration, the forge records no reservation and no key, and the pull request stays `open`.
A restore can't start between the check and the reservation, because its first step stops and drains these writes.
A retry whose key already has a reservation skips the check.

### Client

1. Get the value and wait for the reply.
1. Only then ask the person to confirm, or in a script, read the state it acts on.
1. Store the request, a new idempotency key, and the account ID and repository ID that storage returns.
   Then send the request, value and key, and after a lost reply send them again.

One value can serve many changes if the client had it before each confirmation.
The client must never replace the value of a confirmed change, except as below.
Otherwise a GET delayed past a restore gives an old decision a fresh value, which the forge can't detect.

### Outstanding requests

A request is outstanding if it was sent before with the same key and never got a success answer, and clients keep it across the upgrade.
If its retry gets `intent value is stale`, or its first send had no header, the change may exist whatever the retry's answer, so the client does this:

1. Tell the person that the outcome is unknown, and get a new value.
1. Compare the current account ID and repository ID from [storage](../spec/13-storage-api.md#41-caller-identity) with those of the first send.
   Under another ID the key is unknown, and the forge would make the change again.
1. If both match, ask the person to confirm again, then send the same request and key with the new value.
   What the forge does depends on the key:
    - With a completed result, it returns that result.
    - With a pending merge, it answers that the merge is pending and reserves no second one.
      Recovery settles it, or after a restore possibly only an operator, and the request stays outstanding until then.
    - Without the key, it handles the request as new, including the [registration check](#merge) for a merge.
1. If an ID differs or wasn't stored, don't retry.
   The person can use the original account, or check the pull request and send a new change with a new key, warned about duplicates.

Without an earlier send, `intent value is stale` means that nothing changed, and the client can start again at [step 1](#client).

### Restore and rollout

- The restore steps of [ADR 0097](0097-reviewer-consent-after-restore.md#restore) and all other restore rules of ADRs 0078 and [0087](0087-review-storage.md#restore) apply unchanged.
  Removing `-reviewer-secret-file` turns off these routes too.
- The header is required from the first release that has it, and on the merge route from the start.
  Older builds ignore it, so after a restore turn the API on only when every pod checks it.

## Alternatives

- An optional header lets delayed requests through, and sharing the consent value lets a value fetched for a comment list a reviewer.
- A value for each operation or request needs more GETs and stops nothing more.
- A digest that covers the value makes a confirmed retry with a new value a conflict, and the forge can't read storage's restore marker.

## Consequences

- This breaks clients of the four existing routes, needs a `CHANGELOG.md` entry and costs clients an extra request per repository.
- Replacing the CSRF key without a restore also makes values stale, and pods can answer 409 during that rollout.
- No schema, stored digest, storage route, bucket format or flag changes.
  Spec 14, the architecture, threat model, deployment guide and recovery guide change with the implementation.
- Test every route, with the restore cases of merge in their own item:
    - Hold a request, restore the database, only the bucket or one manifest, and expect 409 and no change, but the change with the old CSRF key.
      For assignments, relist the reviewer before delivery, and also restore to before an assignment and its removal.
    - Lose a reply, replace the CSRF key and expect 409, then the first result with a new value and the same key.
      Repeat with a comment from an older build, and expect 400 first.
      With another account or repository ID, or no stored IDs, expect no retry.
    - Hold a merge, replace the CSRF key and expect 409 and no reservation, but one with the old key, and expect recovery to finish a pending merge.
    - Lose a merge reservation in a restore of the database, then reconfirm with a new value and the same key.
      Expect no reservation or key, and a pull request that is `open` and can be closed.
      Repeat with a new merge after a restore of only the bucket or one manifest.
    - Reserve a merge, stop the forge before it contacts storage, replace the CSRF key and retry with a new value and the same key.
      Expect a pending answer and one reservation, then the recorded result once recovery has settled it.
    - Expect 400 for no value or two, and 409 for a consent value or one of another account or repository, without a key lookup or comparison.
      Expect 409 for an intent value on listing routes, and 403 for the GET as a reader or service account.
    - Hold the GET until after a restore, and expect no write until the person confirms after the reply.
      Without a restore, expect a retry on another pod to return the first result, and browser comments and closes to need no value.
