# 0100. Review request digest

- Status: accepted, the source of the account ID and subject for the digest, only for merge ticket issuance, superseded by [0110](0110-merge-ticket-credential.md)
- Date: 2026-12-26
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)

## Context

Storage records a request digest with every approval, withdrawal, merge and cancellation, and a retry must match it ([ADR 0087](0087-review-storage.md#operations), [ADR 0089](0089-review-index.md#nodes-and-records)).
For a browser merge, the digest covers every other value of the merge binding ([ADR 0092](0092-browser-merge.md#ticket)).
No ADR names the hash, or says what the digest covers for other operations.
The forge and storage can run different releases and must still agree on it.

## Decision

The request digest is a SHA-384 without a key, 48 bytes long.
[Spec 13](../spec/13-storage-api.md) defines the exact bytes it is computed over and gives test vectors.

### What it covers

The input starts with a fixed name for this digest and the operation's kind from ADR 0089, followed by these values.

| Kind | Values |
|---|---|
| `merge` | Every value of the binding in [ADR 0087](0087-review-storage.md#formats) except the digest itself |
| `approve`, `withdraw` | Operation ID, marker, repository ID, pull request ID, version ID, and the caller's account ID and subject |
| `approve` also | Both full refs, both tips, merge base, and the latest withdrawal that the request names or its absence |
| `withdraw` also | The withdrawn reviewer's account ID |

- A cancellation names the binding of the merge it cancels, with that merge's digest and the kind `merge`.
- The digest leaves out the token ID, the credential's issue time, the session and the deadline, so a renewed token of the same login gives the same digest.
- Each set of values has one encoding, and different values never give the same bytes.
  Refs are raw bytes, because Git allows names that aren't UTF-8.

### Who computes it

- For a merge, the forge computes the digest from the binding it is about to reserve, and stores both.
- Storage always computes the digest itself.
  It takes the account ID and subject from the authenticated caller, or from the binding for a cancellation, which has no caller.
- A merge or cancellation carries the forge's digest, and storage refuses it before the receipt lookup if its own result differs.
  An approval or withdrawal carries none.
- A matching digest never replaces a check of the caller, the forge credential, the marker or the registration.

### Retries

The receipt key is the operation ID with the forge client ID for a merge or cancellation, and with the caller's account ID otherwise ([ADR 0087](0087-review-storage.md#index)).
A retry is a request that passes every check before the receipt lookup and whose receipt key already has a receipt in that repository.

| Request | Answer |
|---|---|
| Retry with the same digest | The recorded receipt |
| Retry with another digest | Conflict |
| No receipt under its key | Handled as new, with every check, even if an earlier send was lost |
| Another repository ID or marker than storage has | Refused before the lookup, as in ADR 0087 |

- A request with another receipt key is a new request, so the [ADR 0087 test](0087-review-storage.md#consequences) that expects a conflict on retry doesn't cover it and stays in force.
- An approval or withdrawal sent again through another login of the account has another subject, so it is a conflict only if the first send left a receipt.
- An `Idempotency-Key` of the Forge API belongs to the account, so another login can repeat a merge request there ([Spec 14](../spec/14-forge-api.md#5-idempotency)).
  If the key has a reservation, the forge returns the recorded result or answers that the merge is pending ([ADR 0099](0099-forge-writes-after-restore.md#outstanding-requests)).
  It never changes the recorded binding or digest, and never sends the merge to storage under the new login.
- A browser merge must be confirmed with the login that reserved it ([ADR 0092](0092-browser-merge.md#confirmation)).

### Changes

Once a release can write a receipt, the hash, the coverage and the byte form of a kind stay fixed.
A change needs a new ADR that says how recorded digests and pending merges still match.

## Alternatives

- HMAC would need a key that the forge and storage share, and the access checks and the ticket's MAC already prove who asked.
- Hashing the protobuf message or the JSON body fails because two encoders can write the same values differently.
- Leaving the subject out of approvals and withdrawals gives them another rule than merges.
- Trusting the forge's digest could commit a receipt whose digest doesn't match its binding.

## Consequences

- After a lost reply, only the same login gets the receipt of an approval or withdrawal.
  For now each account has one login ([ADR 0077](0077-storage-accounts.md#first-deployment)).
- The digest that the forge stores with an `Idempotency-Key` is separate and doesn't change.
- Nothing writes or accepts a request digest yet, so nothing breaks.
  Spec 13 must define the byte form before release N+1 (ADR 0089).
- Update Specs 4 and 13 and `docs/cryptography.md` with the implementation.
- Test the forge and storage against the vectors in Spec 13, and also:
    - Change the kind and each covered value in turn, add and remove the earlier withdrawal, move bytes between neighboring values, and expect another digest each time.
      Include a ref that isn't UTF-8.
    - Send each row of the table under [Retries](#retries) for each kind, and change each part of the receipt key.
      Expect a conflict for an approval and a withdrawal by one account with the same operation ID, and for a merge by another account.
    - Repeat an approval with a renewed token and expect the first receipt, then with another login and expect a conflict.
      Lose one before it reaches storage, send it with another login and expect it to be handled as new, then deliver the first and expect a conflict.
    - Lose the reply to a merge reservation and repeat it with the same key and another login.
      Expect the pending answer, then the recorded result, one reservation and an unchanged binding.
      Confirm a browser merge with another login, and expect no form.
    - Send a merge and a cancellation with a wrong digest, and expect a refusal and no receipt.
      Cancel before and after a merge commits, and expect one receipt with the same digest.
