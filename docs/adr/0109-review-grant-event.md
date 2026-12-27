# 0109. Audit event for a review sign-in

- Status: proposed
- Date: 2026-12-27
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39), [Forge API #50](https://github.com/KimNorgaard/margit/issues/50), [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53)

## Context

[ADR 0091](0091-browser-approval.md#sign-in) lets a person approve on a page that storage serves, after a sign-in for that one approval.
The sign-in writes a new `ReviewGrant` audit event, but the ADR doesn't define its fields.
[ADR 0092](0092-browser-merge.md#confirmation) uses the same sign-in for a merge, with another cookie and another expiry.
Audit events are signed and [never deleted](0026-audit-log.md#listing-and-retention), so a missing field can't be added to old events and a private one can't be removed.
[Prior art](../prior-art.md#who-can-approve) requires that storage can tell a reviewer's own credential from any other, and the log must show that too.

## Decision

`AuditEvent` in `pkg/api/margit/v1/audit.proto` gets the body `ReviewGrant review_grant = 29`, for both sign-ins.
Numbers 24 to 28 are left for the signer key events of [ADR 0104](0104-ssh-commit-signatures.md), which are not merged yet.

```proto
message ReviewGrant {
  string token_id = 1;
  string subject = 2;
  repeated string scopes = 3;
  google.protobuf.Timestamp expires = 4;
  ReviewGrantPurpose purpose = 5;
}

enum ReviewGrantPurpose {
  REVIEW_GRANT_PURPOSE_UNSPECIFIED = 0;
  REVIEW_GRANT_PURPOSE_APPROVAL = 1;
  REVIEW_GRANT_PURPOSE_MERGE = 2;
}
```

| Field | Value |
|---|---|
| `token_id` | The token ID in the cookie. It is the ID to revoke, and the `actor_token_id` of the WAL entry made with the cookie |
| `subject` | The verified, issuer-qualified subject in the cookie |
| `scopes` | Exactly one scope, the cookie's `<org>/<repo>:write` |
| `expires` | The time from which storage refuses the cookie, as in the next table |
| `purpose` | What the cookie can confirm. Storage never writes `UNSPECIFIED` |

| Purpose | Cookie | `expires` |
|---|---|---|
| `APPROVAL` | `ReviewConfirmation` | The cookie's issue time, which is the time in `token_id`, plus 30 minutes |
| `MERGE` | `MergeConfirmation` | The deadline in the merge ticket, however late the person signs in |

The first four fields have the names, numbers and types of `TokenIssued`.
In the header, `actor` is the subject, `request_id` is the ID of the callback request, and `actor_token_id` is empty because the person used no margit token, as for `SessionGrant`.

### What the event leaves out

- The pull request, version, repository, operation and forge client IDs, and the latest withdrawal.
  The WAL entry of the [approval](../spec/04-formats.md#49-approve-and-withdraw) or [merge](../spec/04-formats.md#411-merges-and-cancelmerge) holds what was confirmed.
  After an abandoned sign-in, the audit log doesn't show which pull request the person opened.
- The cookie, its MAC, the merge ticket, the form token and the ID token.
- The ID token's `email` and groups claims.

`actor` and `subject` hold the ID token's `sub` [verbatim](0025-oidc-subject-issuer.md), as in every event about a person.
If the issuer puts an email address or other personal information in `sub`, the event keeps it forever.

### When it is written

1. The callback makes the checks of a storage login up to admission, and then the access check of ADR 0091.
   For a merge, it also refuses a deadline that has passed.
   A refusal writes no `ReviewGrant`.
1. It creates the token ID and writes the event.
   If the write fails, the callback returns 500 and sets no cookie, as for a failed `TokenIssued` write.
1. It asks for the [account confirmation](../spec/09-auth.md#77-account-checks-at-sign-in), and sets the cookie only if that passes.

Each sign-in that sets a cookie writes exactly one `ReviewGrant`.
The account checks can write [`AccountDirectoryIntent` events](../spec/11-audit-log.md) of their own before it, with the same `request_id`.
Showing the page and submitting the form write no `ReviewGrant`.
The event means that storage authorized the grant.
It doesn't prove that the browser got the cookie, that the person saw the page or that they confirmed anything.

### Reading

The Storage API returns the body as `review_grant` with the same five fields, and `purpose` as the protobuf enum name.
Only host admins can read it, like every audit event.

## Alternatives

- **Write `TokenIssued`.** The first four fields fit, but that event records an access token, and no API route accepts these cookies.
- **Write `SessionGrant`.** The cookie is no browser session, and has no record or logout.
- **A separate event for merges.** It would repeat every field to record one difference.
- **Leave out the purpose.** The expiry doesn't tell the two apart, and an operator could not see whether a leaked cookie can merge.
- **Record the pull request and version.** This would show abandoned reviews, but keeps a person's reading history forever and repeats the WAL entry for the others.
- **Leave out the scope.** An operator could not see which repository a leaked cookie could reach.

## Consequences

- An operator can find and revoke a review credential from the log, and match it with the approval or merge it made.
- The scope names the repository as it was called at sign-in, also for a private one.
  After a rename or a reused name, the event alone doesn't identify the repository.
- What the event leaves out can still be in other logs.
  The GET that starts a sign-in carries the pull request and version IDs, or the merge ticket that holds them, so an ingress that logs URLs keeps them after an abandoned sign-in.
  The deployment guide tells operators to leave the query strings of `/-/review/approve` and `/-/review/merge` out of the ingress's access log.
- The change to the event format and the Storage API is additive and not breaking.
  An older reader verifies and lists the event without a body.
  Storage writes none until the operator turns the routes on, after [upgrading every pod](0091-browser-approval.md#rollout).
- `MERGE` is defined now but not written until ADR 0092 is built, which then needs no change to the event.
- Update the architecture, threat model, deployment guide and Specs 4, 9, 11 and 13 with the implementation.
- Tests, for each purpose when its sign-in is built:
    - A sign-in writes one verifiable `ReviewGrant` with the right header and purpose, whose other fields equal the cookie's values.
    - A merge sign-in 14 minutes after the reservation records the ticket's deadline, and one after the deadline writes no event and sets no cookie.
    - With an `email` claim that differs from `sub`, the encoded event holds neither that address nor any other value listed as left out.
      With the same address in both claims, `actor` and `subject` hold it as part of the subject.
    - The first sign-in of an unbound person in `automatic` mode writes one `ReviewGrant` beside its `AccountDirectoryIntent` events, also after a lost race.
    - A refused admission or access check writes no `ReviewGrant`.
    - A failed audit write gives 500 and no cookie, and a lost reply to a write that landed still gives one `ReviewGrant` and a cookie.
    - A refused confirmation, or one without a decision, sets no cookie and leaves the event.
    - The `actor_token_id` of the approval or merge equals `token_id`, and revoking that ID refuses the cookie.
    - Reloading the page and submitting twice add no `ReviewGrant`.
    - The Storage API returns the body, and a reader without field 29 returns the event without one.
    - The golden-file test lists `ReviewGrant` as unwritten until a release writes it.
