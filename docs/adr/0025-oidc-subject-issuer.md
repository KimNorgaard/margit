# 0025. Issuer in the OIDC subject

- Status: accepted
- Date: 2026-12-12
- Feature: OIDC login and access tokens (phase 1), [#15](https://github.com/KimNorgaard/margit/issues/15)
- Supersedes: the human subject format in [0023](0023-oidc-login.md)

## Context

[ADR 0023](0023-oidc-login.md) gives a human the subject `oidc:<sub>`, with one issuer per deployment.
A `sub` is unique only within its issuer ([OpenID Connect Core, section 2](https://openid.net/specs/openid-connect-core-1_0.html#IDToken)).
If an operator changes `-oidc-issuer`, a person at the new IdP whose `sub` equals one at the old IdP gets the same subject, and inherits its revocations ([#173](https://github.com/KimNorgaard/margit/issues/173)).
Today only `auth/revocations` and human tokens, which live 8 hours, store human subjects.
The audit log (#23), OpenFGA relationships (#31) and approval attestations (#39) will store them too, some in the WAL, which is never rewritten.

## Decision

A human's subject is `oidc-<issuer-key>:<sub>`.

| Part | Value |
|---|---|
| `<issuer-key>` | The first 16 bytes of the SHA-256 of the `-oidc-issuer` string, as 32 lowercase hex characters |
| `<sub>` | The ID token's `sub`, verbatim, as before |

- The hash input is the exact `-oidc-issuer` value, which ADR 0023 already requires `iss` to equal.
- `internal/authn/oidc` computes the key once at startup and builds every human subject from it.
- The revocation check at login refuses an ID token when either `oidc-<issuer-key>:<sub>` or `oidc:<sub>` is revoked after its `iat` or after margit's clock.
  So a revocation written in the old format before the upgrade still refuses the ID tokens it covered.
  Like any subject revocation, an `oidc:` entry refuses only ID tokens issued before its `before` time, so it stops refusing logins 10 minutes after that time.
- `margit-store token revoke -subject` accepts only `serviceaccount:<name>`, `oidc-<32 hex>:<non-empty sub>` and `oidc:<non-empty sub>`.
  Any other shape is a usage error, exit 2.
  The check is on the shape only, so a wrong `sub` or another deployment's issuer key still writes a revocation that matches nothing.
  `oidc:` stays accepted for tokens issued by pods that run the old version during a rollout or after a rollback.
- The token authenticator refuses a token whose subject starts with `oidc:`.
  Human tokens from before the upgrade stop working, and their holders log in again.

## Alternatives

- **Record the issuer in the bucket and refuse to start after a change.**
  The refusal would have to hold until every old subject is revoked, and margit keeps no list of subjects.
  It also protects only revocations, so OpenFGA tuples and audit entries would still pass to the new IdP's users.
- **Keep the `oidc:` prefix, as `oidc:<issuer-key>:<sub>`.**
  A `sub` may contain `:`, so an old subject can have the same string as a new one, and the authenticator can't tell the formats apart.
- **An operator-chosen issuer name instead of a hash.**
  It is easier to read, but reusing a name for a different IdP brings back the collision.
- **The full issuer URL in the subject.**
  It is readable, but it puts `:` and `/` into the namespace, and long subjects cost space in every token and tuple.

## Consequences

- The subject format of human tokens changes.
  This is breaking for humans holding a token at upgrade time, who log in again.
  Service accounts are not affected.
- Changing `-oidc-issuer`, even only adding a trailing `/`, gives every human a new subject.
  This is the intended behavior for a new IdP.
- Subject revocations written for `oidc:` subjects stop matching tokens on upgraded pods, and the 367-day pruning removes them.
- During a rollout or after a rollback, pods run both versions, so revoking a human means revoking both `oidc-<issuer-key>:<sub>` and `oidc:<sub>`.
- Several issuers per deployment need no further subject change.
- `docs/spec/09-auth.md` changes in the implementation: the subject format in section 3, a verification step that refuses `oidc:` subjects in section 4.3, and the login revocation lookup in section 7.2.
  The human token claims in `docs/architecture.md` change too.
- Tests:
    - Two issuers that give the same `sub` produce different subjects, and a revocation of one doesn't refuse the other.
    - A login refuses an ID token whose `sub` was revoked in the `oidc:` format after its `iat`.
    - The issuer key matches a fixed test vector.
    - The authenticator refuses a valid-MAC token with an `oidc:` subject.
    - `token revoke -subject` exits 2 for an issuer key of the wrong length or case, an empty `sub`, and an unknown prefix.
