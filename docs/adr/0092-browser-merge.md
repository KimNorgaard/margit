# 0092. Browser merge

- Status: accepted, when the forge asks for a ticket and the new ticket for a retry of a pending merge in "Reservation" and "Ticket" superseded by [0113](0113-browser-merge-handoff.md), the origin check of the form's POST in "Reservation", only when `Sec-Fetch-Site` is missing, superseded by [0113](0113-browser-merge-handoff.md)
- Date: 2026-12-24
- Feature: [Forge API #50](https://github.com/KimNorgaard/margit/issues/50), [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, only for merges in the browser: the caller's token and forge credential on the merge request in [0076](0076-pull-request-versions.md#approval-and-merge) and [0087](0087-review-storage.md#operations), the limit of `ReadSelf` to the caller route in [0081](0081-caller-identity.md#decision), and the login state and callback result in [0023](0023-oidc-login.md#endpoints)

## Context

[ADR 0090](0090-browser-review-actions.md) and [ADR 0091](0091-browser-approval.md) leave merging in the browser to a separate decision.
A merge moves a ref, so a compromised forge must not be able to merge as a visitor.
A merge also reserves the pull request in the forge's database, and a visitor can close the browser before it ends.

## Decision

Accept this ADR after ADR 0091.
The forge reserves the merge, and the person confirms it on a page that storage serves, after signing in to storage for that one merge.
Session routes and session tokens gain no right to merge.

### Reservation

The web UI serves POST `/{org}/{repo}/pulls/{id}/merge`, with the form checks and retry handle of [ADR 0090](0090-browser-review-actions.md#registration-and-retries).
The forge first checks that the version is registered and that its `MergeBinding` fits the 3,584 bytes of [ADR 0089](0089-review-index.md#nodes-and-records).
One PostgreSQL transaction then updates the pull request row from `open` to the new state `merging`, only if the named version is current.
It also inserts `org`, `repo`, the full binding of [ADR 0087](0087-review-storage.md#formats) and a deadline 15 minutes ahead into the new table `merge_operations`, where a partial unique index allows one pending operation per pull request.
The binding has only the repository ID, but the receipt and cancel routes also need both names.

- Close, refresh and the publication of a pending refresh update the same row and require `open`, so PostgreSQL serializes them with the reservation and the loser gets 409.
- A retry of a pending merge gets a new ticket for the same operation and deadline.
- The merge route of the Forge API uses the same reservation and recovery.

### Ticket

- After the commit, the forge sends the operation to the new route POST `/-/api/v1/repos/{org}/{repo}/review/merge-tickets` with only its forge credential.
  Storage checks that the credential covers the repository ID and that the deadline is at most 16 minutes ahead.
  It looks up no registration, because nobody with `Read` has signed in yet.
- The answer is a new `margit.v1.MergeTicket`, with a MAC in its own domain under the token keys.
  It holds `org`, `repo`, the repository, pull request, version and operation IDs, the forge client ID, the deadline and the request digest, which covers every other value of the binding.
- The ticket proves only that the forge asked for this merge.
  Storage can't see PostgreSQL, so it trusts the forge that the pull request is open, current and reserved.

### Confirmation

On storage's `-public-url`, the new route GET `/-/review/merge` checks the ticket and starts a sign-in.
GET `/-/review/merge/confirm` shows the page, and POST to the same path commits the merge.

- Sign-in, the access check for `Read`, `Write` and `ReadSelf`, and the page's content, rendering, patch limit, form and origin protections are those of ADR 0091.
  Its rules on who gets a form don't apply.
- `LoginState` gets schema version 3 and holds the ticket's values without the ticket's MAC, because it has its own.
  With the longest names it is 943 bytes encoded (calculated), under the existing limit of 1,024.
- The callback sets a separate cookie, `__Host-margit-review-merge`, with a new `margit.v1.MergeConfirmation` in its own MAC domain that expires at the deadline.
  Approval and merge confirmations can't replace each other.
- After the access check, storage computes the request digest from its own registration and marker, the ticket and the signed-in account and subject.
  If the digest differs, there is no form.
- Anyone who passes these checks can merge if the version meets the merge rules of [ADR 0086](0086-approval-attestations.md#what-counts-at-merge), including its opener, introducers and reviewers.
- Each CAS attempt first checks that `-forge-clients-file` still lists the ticket's repository ID for its forge client ID.
  If it doesn't, storage refuses the merge, even with a valid ticket and cookie.
- Each CAS attempt also repeats the access check, the digest and the deadline, and applies every merge rule of ADRs 0076, 0086 and 0087.

### Recovery

Every forge pod retries pending operations with a backoff, using only the row and the forge credential.
It gets the receipt from storage and, if there is none after the deadline, sends the cancel of ADR 0087.

- A receipt that matches the whole binding makes the pull request `merged`, or `open` if the merge was cancelled.
  One transaction stores this in both rows, and only while the operation is pending.
- After any other answer, including no receipt, a timeout or a refusal, it stays `merging`.
- The deadline never releases a reservation, because a merge CAS sent before it can land after it.
  Merge and cancel use the same manifest CAS and operation ID, so only one commits, and several pods can handle one row.
- After a [restore](0087-review-storage.md#restore), storage refuses the cancel, so an operation without a receipt stays pending until an operator reconciles it.

### Rollout

1. Upgrade every storage pod and finish the rollout of ADR 0091.
1. Turn on the new storage flag `-browser-merge`, which is off by default.
   Without it, storage refuses tickets, sign-ins and confirmations for merges.
   Storage refuses to start with the flag unless it enforces [ref policy #36](https://github.com/KimNorgaard/margit/issues/36) on every merge, and #36 is still undecided.
1. Migrate the forge database, and turn on the forge's own `-browser-merge`, which is off by default.
   Without it, the forge shows no form and refuses the form's POST before it reserves anything, also from a page opened earlier.
   Recovery also runs without it.
1. Keep the forge client ID, its credential and its access to the repository while any operation is pending, because only that client can cancel it.
   If the repository is removed from the client, its pending operations stay `merging` until it is added back.

To stop browser merges, turn the flag off on every forge pod before turning it off on storage.

## Alternatives

- A session route that merges lets a compromised forge merge as any visitor with write access.
- Checking the reservation from storage would make storage depend on the forge's database.

## Consequences

- An abandoned confirmation blocks close, refresh and other merges for about 15 minutes, or longer while storage or PostgreSQL is down.
- A compromised forge can get a ticket without a reservation, also for a closed pull request or an older version whose refs haven't moved.
  It still needs a person to confirm on storage's page, and storage still applies every merge rule.
- The formats, routes, table and pull request states are additive, and nothing breaks while the flags are off.
- Update the feature list, `docs/ui.md`, architecture, threat model, deployment guide, recovery runbook and Specs 4, 9, 13 and 14 with the implementation.
- Test with a forge that holds all its secrets and a visitor's session, and expect no merge without a POST from storage's page.
    - Race the reservation against a close, a refresh, the publication of a pending refresh and another merge.
    - Change each value of the ticket, cookie and form, swap approval and merge confirmations, and sign in as another account.
    - Complete a callback with the longest names, and merge as an opener and as a reviewer whose approval counts.
    - Move a ref, withdraw an approval, remove access, remove the repository from the forge client and turn the storage flag off before each step and CAS attempt.
    - Open the form, turn the forge flag off and submit it, and expect no reservation while recovery finishes an earlier one.
    - Stop the browser and the forge pod after each step, and expect recovery from the row alone.
    - Race merge against cancel, hold a merge CAS past the deadline and restore storage while a merge is pending.
