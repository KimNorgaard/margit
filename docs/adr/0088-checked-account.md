# 0088. Checked account from authentication

- Status: proposed
- Date: 2026-12-23
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39)
- Supersedes: the return values of `authn.Authenticator.Authenticate` in [0020](0020-authn-authz-admission.md)

## Context

[ADR 0086](0086-approval-attestations.md) and [ADR 0087](0087-review-storage.md) record the account ID of the person who pushes or reviews.
Storage must resolve that ID when it authenticates the request and never infer it afterwards.
The suspension check in [ADR 0083](0083-account-suspension.md) already resolves the account, but `Authenticate` returns only the principal.

## Decision

`Authenticate(r *http.Request) (p Principal, accountID string, err error)` replaces the signature in `internal/authn`.

- `accountID` is the bound human account that the suspension check found active for this credential.
  `token.AccountChecker` returns it from the same directory copy that decided the check, with no second read.
- `accountID` is empty for anonymous callers, service accounts, humans without a binding, deployments with accounts off and every error.
- Code that attributes a push or review uses only this value and never looks up an account to replace an empty one.
- `Principal` keeps its four fields, and policy and admission receive it unchanged.
- This ADR adds the ID to no API response, log, admission request or hook.

## Alternatives

- A fifth `Principal` field would pass the ID to every authorizer and admission step, which don't need it.
- A second lookup could use another directory generation than the check and return an account that the check never saw.

## Consequences

- Every `Authenticator` and its callers change inside `internal`.
- No format or public contract changes, and nothing breaks.
- The implementation updates `docs/architecture.md` and marks this part of ADR 0020 superseded.
- Tests cover each empty case, a bound active account, a suspended account and an unavailable directory.
  With accounts on, a request causes exactly one account check if its human credential passes token verification and the revocation check.
  A request causes no account check if it is anonymous, uses a service account, has a credential that an earlier check rejected, or reaches a deployment with accounts off.
  Service accounts still authenticate while the directory is unavailable.
  The principal reaches admission unchanged.
