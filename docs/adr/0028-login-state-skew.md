# 0028. Clock skew in the login state cookie

- Status: accepted
- Date: 2026-12-12
- Feature: OIDC login and access tokens (phase 1), [#15](https://github.com/KimNorgaard/margit/issues/15)
- Supersedes: the upper bound on `expires_at` in the login state check in [0023](0023-oidc-login.md)

## Context

[ADR 0023](0023-oidc-login.md) refuses a login state cookie whose `expires_at` is more than 10 minutes ahead of the verifying pod's clock.
The pod that starts a login sets `expires_at` to its own time plus 10 minutes.
When `/-/auth/callback` reaches a pod whose clock runs behind the starting pod's by more than the time the user spent at the IdP, the callback fails with 400 ([#164](https://github.com/KimNorgaard/margit/issues/164)).
A user who is already signed in at the IdP returns within seconds, so a few seconds of drift is enough.
Access tokens and ID tokens already allow one minute of forward skew (`token.MaxSkew`, ADRs [0022](0022-access-tokens.md) and 0023).

## Decision

- A login state cookie passes only when `expires_at` is at most `token.LoginLifetime` plus `token.MaxSkew` (11 minutes) ahead of the verifying pod's clock.
- The expiry check doesn't change.
  A cookie whose `expires_at` isn't in the future fails, with no leeway, as for access tokens.
- `token.OpenLogin` in `internal/authn/token/login.go` makes the change.
- Every other check on the cookie stays as ADR 0023 defines it.

## Alternatives

- **Keep the strict check.**
  Logins fail whenever the callback reaches a pod whose clock runs behind by more than the user's time at the IdP, and the load balancer picks that pod.
- **Drop the upper bound.**
  The bound stops a pod with a badly wrong clock from issuing cookies that live for hours.
  Removing it gives up that check for no gain.
- **Allow skew on the expiry as well.**
  It would only help a pod whose clock runs ahead, which loses at most one minute of a 10-minute login.
  Access tokens make the same choice.

## Consequences

- No format changes.
  The verifier accepts a cookie that it refused before, so the change isn't breaking.
- A cookie can live up to 11 minutes on a pod whose clock runs one minute behind.
  The browser drops it after `Max-Age=600` either way.
- `docs/spec/09-auth.md` section 7.4 changes the last cookie check from 10 to 11 minutes.
- Tests in `internal/authn/token`:
    - A cookie with `expires_at` 11 minutes ahead passes.
    - A cookie with `expires_at` 11 minutes and one second ahead fails.
    - The existing expiry tests stay.
