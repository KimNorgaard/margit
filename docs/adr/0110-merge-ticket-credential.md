# 0110. Credential and errors of the merge ticket route

- Status: accepted, the sentence in "What an answer means" that every other route keeps its credentials and challenges, only for the two routes for automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md)
- Date: 2026-12-27
- Feature: [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, only for the route that issues merge tickets:
    - `Authenticate`, `Check` and the 404 for a missing name in the [wrapper](0033-storage-api-foundation.md#routes-and-authorization) of 0033, and the challenge in a 401 that the wrapper takes from [0020](0020-authn-authz-admission.md#smart-http).
    - The decoder's error text in a 400 in [0038](0038-storage-api-openapi.md#wire-changes).
    - The source of the account ID and subject in the digest that storage computes in [0100](0100-review-request-digest.md#who-computes-it).
    - The sentence in [0108](0108-merge-receipt-credentials.md#decision) that every other route keeps its credentials and its challenge, only for the challenge.

## Context

For a merge in the browser, the forge asks storage for a ticket with [only its forge credential](0092-browser-merge.md#ticket), because nobody has signed in to storage yet.
The wrapper of ADR 0033 needs a principal, and ADR 0092 doesn't say what replaces it or how storage answers a refused request.
[ADR 0101](0101-forge-cancellation-actor.md#decision) and [ADR 0108](0108-merge-receipt-credentials.md#decision) answer this for cancellations and receipt reads, but their exceptions name only those routes.
The request holds a person's account ID and subject, and the refs and commits of a repository that can be private, so it is [private review data](../prior-art.md#private-review-data).

## Decision

Storage authenticates POST `/-/api/v1/repos/{org}/{repo}/review/merge-tickets` only by the `Margit-Forge-Client` header.
The route stays in the route table, but its check uses the forge credential in place of a principal.

### Before the body

Storage makes these checks in this order, before it reads the body.
The first row that matches gives the answer.

| Request | Answer |
|---|---|
| Any `Authorization` header, valid or not, or empty | 401, without verifying the token |
| No valid forge credential | 401 |
| The name lookup fails for another reason than a missing name | 500 |
| The name in the path doesn't exist, or its repository ID isn't in the client's list | 403, the same for both |
| The manifest can't be read or verified | 500 |
| Storage runs without `-browser-merge` | 501 |

- Every 401 has exactly one challenge, `WWW-Authenticate: Margit-Forge-Client realm="margit"`, the scheme that ADR 0108 defines.
  The route refuses every Bearer token, so a Bearer challenge would ask for a credential that never works.
- The checks of the path and of the query's syntax still come first, as on a cancellation.
- The manifest is read before the body, as in ADR 0033, and the checks of the body use that manifest.

### The body

The body is the operation that the forge reserved, which is the whole [binding](0087-review-storage.md#formats) and the deadline.

| Request | Answer |
|---|---|
| Malformed JSON, or an unknown or duplicate field | 400 with a fixed message |
| A malformed value, another forge client ID than the credential's, or a digest that isn't [that of the binding](0100-review-request-digest.md#who-computes-it) | 422 |
| A deadline that has passed or is more than 16 minutes ahead | 422 |
| Another repository ID than that of the name, a [marker](0087-review-storage.md#marker) that storage doesn't accept, or a review index whose `through_seq` isn't the manifest's `seq` | 409 with the code `merge_refused` |
| None of these | 200 and the ticket |

- Storage computes the digest with the account ID and subject from the binding, because the request has no caller.
  At the confirmation it computes the digest again with the signed-in account and subject, as ADR 0092 requires.
- An index falls behind when a push lands under a `restored-` marker, and it stays [refused](0087-review-storage.md#restore) even if someone puts the old marker back.
- The answers for a wrong content type, a body over 64 KiB and a stalled body stay those of every other route.
- The 400 has a fixed message because the decoder's own text repeats unknown member names.
- Errors and logs hold neither the ticket, the client ID nor any value of the request except the repository ID.

### What an answer means

- Issuing a ticket writes nothing to the bucket, so there is no actor to record.
  After a lost reply, the forge sends the same operation again.
- No answer changes the reservation.
  After a refusal the pull request stays `merging`, and [recovery](0092-browser-merge.md#recovery) continues until it gets a matching receipt or an operator reconciles the operation.
  After a restore without a receipt, storage also refuses the cancellation, so only an operator can end it.
- A ticket doesn't show that the person in the binding asked for the merge or has access.
  Storage checks that person at the [confirmation](0092-browser-merge.md#confirmation).

ADR 0092 is otherwise unchanged, and so are the credentials and challenges of every other route.

## Alternatives

- **Require the person's token too.**
  A [browser session](0075-browser-sessions.md) gives the forge only read tokens, which don't show that the person may merge, and the confirmation checks that person anyway.
- **Ignore the `Authorization` header.**
  A request with a revoked token would succeed, against [ADR 0022](0022-access-tokens.md#verifying).
- **Keep the Bearer challenge, as a cancellation does.**
  [RFC 9110](https://www.rfc-editor.org/rfc/rfc9110.html#section-15.5.2) requires a challenge that applies to the resource, and Bearer doesn't.
- **Answer 404 for a missing name.**
  Any forge client could then find out which repositories exist.
- **Answer 404 without `-browser-merge`.**
  The forge couldn't tell a storage pod with the flag off from one of an older version.

## Consequences

- A stolen forge credential gets tickets for any values in that client's repositories, as ADR 0092 already accepts.
  A merge still needs a person to confirm it on storage's page.
- The route and its errors are new, so nothing breaks, and no stored format changes.
- The implementation updates the architecture, the threat model, Specs 9 and 13, their traceability rows and the OpenAPI document.
  Spec 13 adds the route to those that don't send the Bearer challenge.
- Tests:
    - Send a valid, a revoked, a malformed and an empty `Authorization` header with a valid forge credential.
      Expect 401, the one challenge and no call to the authenticator.
    - Send no credential, a wrong one, one for another repository and one for a missing name, each with a valid and a malformed body.
      Expect the answers in the first table, and identical 403 responses except for the request ID.
    - Fail the name lookup, and expect 500 with a valid credential and 401 without one.
    - Fail the manifest read with a valid and a malformed body, and expect 500 with a valid credential and 401 without one.
    - Turn the flag off, and expect 501 only after the credential checks and the manifest read pass.
    - Send the client ID and each binding value as an unknown member name, and expect the fixed message.
    - Change each value of the binding without changing the digest, and expect a refusal.
      Send a deadline just before and after each limit.
    - Send an old marker after a restore, and expect 409 and no ticket.
      Push under the `restored-` marker, put the old marker back and send it again, and expect the same.
    - Get a ticket for one person's binding and sign in as another, and expect no form.
    - Send the same operation twice, and expect two tickets with the same values and an unchanged bucket.
    - Search the errors and logs, and expect no ticket, no client ID and no value of the request except the repository ID.
    - In the forge, refuse a ticket and lose a reply, and expect the pull request to stay `merging`.
      After a restore without a receipt, expect it to stay `merging` after the deadline too.
    - Expect a cancellation and a registration to keep the Bearer challenge.
