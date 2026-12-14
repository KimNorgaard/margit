# 0051. IdP key refresh

- Status: accepted
- Date: 2026-12-14
- Feature: OIDC login and access tokens (phase 1), upkeep in [#348](https://github.com/KimNorgaard/margit/issues/348)
- Supersedes: in [0023](0023-oidc-login.md), the use of go-oidc for JWKS caching and rotation, and signature checks

## Context

[ADR 0023](0023-oidc-login.md) verifies ID tokens with a go-oidc `RemoteKeySet`.
In go-oidc v3.22.0 it keeps the IdP's keys until no cached key verifies a token, and then refetches the JWKS.
It has no expiry and ignores `Cache-Control`.
So a key the IdP removed, for example after a compromise, stays trusted until a pod restarts or a refetch happens (threat T5.3a in the [threat model](../threat-model.md)).
go-oidc checks only the `alg` header before the signature, and checks the claims after it.
So any client can send `/-/auth/` a compact JWS with a supported `alg` and a bad signature, and trigger a JWKS fetch, with no limit.

## Decision

`internal/authn/oidc` replaces `gooidc.NewRemoteKeySet` with its own `keySet`, which implements `gooidc.KeySet`.

- It parses the JWKS into `jose.JSONWebKey` values with `github.com/go-jose/go-jose/v4`.
  As in go-oidc, it skips a key whose `alg` margit doesn't support or whose type go-jose doesn't support, and any other parse error fails the fetch.
  A JWKS without a `keys` array, or with no key left after skipping, also fails the fetch.
  A failed fetch keeps the current keys.
- It parses the token with `jose.ParseSignedCompact`, limited to `-oidc-algorithms`, and tries each key that matches the token.
  go-jose checks the signature.
  go-jose doesn't read `key_ops`, so `keySet` reads it from the raw JSON.
  A key matches when all of these hold:
    - its `kid` equals the token's `kid`, or the token has none,
    - its `use` is absent or `sig`,
    - its `key_ops` is absent or contains `verify`,
    - its `alg` is absent or equals the token's.
- It fetches the JWKS on the first verification and again once the keys are older than 15 minutes.
  If there are no keys, or they are older than 15 minutes, and no fetch succeeds, verification fails with `ErrUnavailable` and the old keys aren't used.
- When no key verifies a token, it fetches the JWKS and tries again.
- No fetch starts within a minute of the previous one, whatever triggered it and whether it failed.
  Within that minute a token that no key verifies fails the signature check, and missing keys or keys older than 15 minutes give `ErrUnavailable`.
- One fetch runs at a time, and requests that need its result wait for it.
  The fetch runs on a context detached from the request, so a client that disconnects doesn't cancel it.
  A waiting request stops waiting when its own context ends.
  A fetch is bounded by the IdP HTTP client's timeout and reads at most 1 MiB.
- Both intervals are constants, not flags.

The fetch errors, the 500 for an unavailable JWKS and every other rule of ADR 0023 stay as they are.

## Alternatives

- **Wrap go-oidc's `RemoteKeySet`.**
  It has no refresh method and no hook before a fetch.
  Replacing it on a timer bounds key age but can't limit fetches.
- **Verify through `gooidc.StaticKeySet`.**
  It takes bare public keys, so it drops `kid`, `use` and `alg`.
  It also stops at the first key of a type it doesn't know, so one such key in the JWKS breaks every login.
- **Verify JWS with the standard library.**
  ADR 0023 rejected owning JWS parsing, and go-jose is already a direct dependency.
- **Limit only fetches for an unknown key ID.**
  go-oidc also refetches for a known key ID with a bad signature, so this leaves the fetch open to anyone.
- **Follow the JWKS `Cache-Control`.**
  The IdP would set how long a removed key stays trusted.
  A fixed bound is simpler to reason about.
- **Refresh in a background goroutine.**
  It needs a lifecycle in `serve` and fetches when no one logs in.
  A refresh on demand gives the same bound.

## Consequences

- A key the IdP removed is trusted for at most 15 minutes.
- A pod makes at most one JWKS fetch a minute, whatever its clients send.
- A key marked `use` `enc`, limited by `key_ops` to other operations, or bound to another `alg`, no longer verifies ID tokens.
  go-oidc and go-jose ignore these fields.
- When the IdP rotates to a key margit hasn't fetched, logins can fail for up to a minute after an earlier fetch.
  IdPs publish a new key before they sign with it, so the 15-minute refresh usually has it already.
- A login after an IdP outage of over 15 minutes fails even if the old keys would verify.
  A login needs the IdP's token endpoint anyway.
- No format, bucket key or token changes, and nothing breaks.
- The implementation updates step 1 of [Spec 9](../spec/09-auth.md) section 7 and closes T5.3a in the threat model.
- Tests use a fake clock and an `httptest` JWKS server that counts fetches.
  They cover the refresh after 15 minutes, a failed refresh, the one-minute limit under concurrent bad tokens and failed fetches, `use`, `key_ops` and `alg` matching, an empty JWKS, a disconnecting client, and the existing `TestVerifyKeyRotation`.
