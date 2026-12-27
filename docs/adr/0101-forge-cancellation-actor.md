# 0101. Actor of a merge cancellation

- Status: accepted, the sentence in "Decision" that every other review request keeps its credentials, only for get and list of merge receipts, superseded by [0108](0108-merge-receipt-credentials.md), the rule in "Signed entry" that no other entry has a `forge:` actor, only for the registration of automatic versions, and the sentence in "Decision" that every other review request keeps its credentials, only for the two routes for automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md)
- Date: 2026-12-26
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)
- Supersedes, only for merge cancellations:
    - The values of `actor` in [0026](0026-audit-log.md#who-acted).
    - In [0033](0033-storage-api-foundation.md), `Authenticate` and `Check` in the [wrapper](0033-storage-api-foundation.md#routes-and-authorization), and the [actor taken from the principal](0033-storage-api-foundation.md#endpoints).
    - WAL read returning `actor` unchanged in [0035](0035-storage-api-wal-audit-read.md#wal-entries).
    - The decoder's error text in a 400 in [0038](0038-storage-api-openapi.md#wire-changes).
    - The caller's token being optional in [0087](0087-review-storage.md#operations).

## Context

Every WAL entry names an actor, which is a principal's subject, `operator` or `pod:<hostname>` ([ADR 0026](0026-audit-log.md#who-acted)).
A forge cancels its own merge with its forge credential ([ADR 0087](0087-review-storage.md#operations)), and the request has no caller ([ADR 0100](0100-review-request-digest.md#who-computes-it)), so none of these forms fits.
Any signed-in caller with `Read` can read the WAL, so its answer must not show [private review data](../prior-art.md#private-review-data).

## Decision

Storage authenticates a cancellation only by its `Margit-Forge-Client` header.
The route stays in the route table, but its check uses the forge credential in place of a principal.

| Request | Answer |
|---|---|
| Any `Authorization` header, valid or not | 401, without verifying the token |
| No valid forge credential | 401 |
| The name in the path doesn't exist, or its repository ID isn't in the client's list | 403 |

Storage does these checks before it reads the body, and then compares the repository ID in the body as ADR 0087 requires.
Every other review request keeps its credentials, and a merge keeps the person as its actor.

### Signed entry

An entry with the body `CancelMerge` has these header values.

| Field | Value |
|---|---|
| `actor` | `forge:<client-id>`, with the authenticated client ID |
| `actor_token_id`, `actor_account_id` | Empty, because no token or person made the request |
| `request_id` | The ULID that storage gave the HTTP request, the same for every CAS attempt |

- The account ID and subject in the binding are the forge's claim.
  Storage may never have received the merge, and the digest has no key, so the entry doesn't prove that this person asked for it.
- A writer refuses to sign, and a reader refuses as corrupt, a `CancelMerge` entry whose `actor` isn't `forge:` and the binding's client ID, whose token ID or account ID is set, or whose `request_id` isn't a ULID.
  A reader can't check which request the ULID belongs to.
- `forge:<client-id>` is not a principal, and no other entry or audit event uses it.
- An operator never gives a client ID to another forge, because old entries keep naming it.

### WAL read

- For a `CancelMerge` entry, WAL read returns `actor` as the fixed text `forge` and no body, to every caller including a host admin.
  The other fields of `WALEntry` stay as they are, so the log has no gap.
- WAL read shows a merge as a push with its ref updates, without the binding.
- Errors, logs and verify reports about a cancellation hold neither the client ID nor any binding value except the repository ID.
  A 400 for a malformed body has a fixed message, because the decoder's own text repeats unknown member names.

## Alternatives

- **The person in the binding.** The signed log would say that someone cancelled a merge when they did nothing.
- **`pod:<hostname>`, `operator` or `serviceaccount:<client-id>`.** The first two hide that a forge asked, and a service account can have the same name.
- **Ignore the `Authorization` header.** A request with a revoked token would succeed, against [ADR 0022](0022-access-tokens.md#verifying).
- **Hide every `actor` that starts with `forge:`.** This is safe, because storage issues no such subject, but unnecessary, because only `CancelMerge` uses the prefix.

## Consequences

- A signed-in reader can guess that a forge cancelled a merge, but not which forge or merge.
  An operator finds the client ID in the signed entry in the bucket.
- The entry format gets no new field, and nothing breaks, because no release writes `CancelMerge` yet.
  WAL read must hide these values in release N of [ADR 0087](0087-review-storage.md#rollout).
- Update the architecture, threat model, deployment guide and Specs 4, 5, 9, 11, 12 and 13 with the implementation.
  Spec 12 gets the rule that a client ID never goes to another forge.
- Tests:
    - Cancel a merge that storage never received, lose the first CAS, and expect the exact header values, the request ID of the HTTP response in every attempt, and the person only in the binding.
    - Change `actor`, set the token ID and the account ID, replace `request_id` with text that isn't a ULID, and change the binding's client ID, each in turn.
      Expect the writer and the reader to refuse.
    - Send a valid, a revoked and a malformed access token with a valid forge credential, and expect 401 and no entry.
      Send no credential, a wrong one, one for another repository and one for a missing name, and expect the answers in the table and no entry.
    - Send a malformed body, and one with the client ID and each binding value as an unknown member name, and expect the fixed message.
    - Read the cancellation in the WAL list and by `seq`, as a reader and as a host admin.
      Expect `actor` to be `forge` and the entry to have exactly the fields of an entry without a body.
      Use a client ID other than `forge`, and search only the cancellation's entry in each response, because other entries can show the marker, refs and OIDs.
    - Search the errors and logs of a cancellation and the verify report, and expect no client ID and no binding value except the repository ID.
    - Read a merge in the WAL, and expect the person as actor and only its ref updates.
