# 0023. OIDC login

- Status: accepted, the human subject format superseded by [0025](0025-oidc-subject-issuer.md), the upper bound on the login state's `expires_at` superseded by [0028](0028-login-state-skew.md), JWKS caching, rotation and signature checks superseded by [0051](0051-idp-key-refresh.md), the login state and callback result for browser approval superseded by [0091](0091-browser-approval.md), the login state and callback result for browser merges superseded by [0092](0092-browser-merge.md), the login state and callback result for SSH key management superseded by [0135](0135-ssh-login-grants.md), the login state and callback result for branch protection edits superseded by [0143](0143-browser-ref-policy.md)
- Date: 2026-12-12
- Feature: OIDC login and access tokens (phase 1), [#15](https://github.com/KimNorgaard/margit/issues/15)

## Context

Humans log in through OIDC, in a browser or with the device flow from the CLI ([authentication](../architecture.md#authentication)).
[ADR 0022](0022-access-tokens.md) defined margit access tokens, their keys and revocation, and gave service accounts an offline issuing command.
Humans need a way to turn an OIDC login into a margit token.
Without OpenFGA, the built-in authorizer decides from token scopes alone ([policy](../architecture.md#policy)), so a human's token needs scopes too.
This ADR covers the issuer configuration, the login and exchange endpoints, and how a human's subject, groups and scopes are set.

## Decision

### Configuration

OIDC is optional.
Without `-oidc-issuer`, `serve` registers no auth endpoints, and only service-account tokens exist.

| `serve` flag | Value |
|---|---|
| `-public-url` | margit's external URL, `https://<host>[:port]` |
| `-oidc-issuer` | Issuer URL, `https`, one per deployment |
| `-oidc-client-id` | Confidential client for the browser flow |
| `-oidc-client-secret-file` | Its secret |
| `-oidc-cli-client-id` | Public client for the CLI device flow |
| `-oidc-scopes` | Comma-separated scopes requested from the IdP, default `openid`, must include `openid` |
| `-oidc-groups-claim` | Top-level ID token claim with the groups, default `groups`, never split on `.` |
| `-oidc-algorithms` | Accepted signature algorithms, default `RS256,RS384,RS512,PS256,PS384,PS512,ES384,ES512` |
| `-oidc-scope-map` | JSON file mapping group names to scopes |
| `-token-issue-key-id` | Key in `-token-key-dir` that signs human tokens and login state |

- `-oidc-issuer` requires every flag in the table that has no default.
  The browser client is confidential, so a leaked PKCE verifier alone can't redeem a code.
  Many IdPs refuse the device flow for a confidential client, so the CLI has its own, and the two client IDs must differ.
  Any of the other flags in the table without `-oidc-issuer` is a usage error.
- Checks that need no file or network are usage errors, exit 2.
  The others make `serve` exit 1.
- `-public-url` must be `https`, have a host, and have no user, query, fragment or path.
  One trailing `/` is dropped.
- `-oidc-scopes` must name `openid`, with no empty or repeated entry.
- `-oidc-groups-claim` must be non-empty and not a registered claim such as `sub` or `aud`.
- `-oidc-algorithms` must be a non-empty subset of `RS256`, `RS384`, `RS512`, `PS256`, `PS384`, `PS512`, `ES256`, `ES384`, `ES512` and `EdDSA`.
  The default leaves out ES256 and EdDSA ([signing keys](../architecture.md#signing-keys)).
- `serve` refuses to start, before it opens the listener, when:
    - the issuer or the discovered `authorization_endpoint`, `token_endpoint` or `jwks_uri` isn't `https`, or discovery fails,
    - `-token-issue-key-id` isn't in `-token-key-dir`,
    - the secret file is unreadable or empty after trailing whitespace is trimmed,
    - the scope map isn't a JSON object of non-empty group names to arrays of scopes, has a duplicate key, a `null`, or trailing data, or holds a scope that fails `builtin.CheckScope`.
      `main` runs that check and passes the map to `internal/authn/oidc`, so storage doesn't import policy ([principles](../principles.md)).
- Every request to the IdP has a 10-second timeout and follows no redirect, so a redirect can't carry the code, verifier or secret to another host.

### Verifying an ID token

New package `internal/authn/oidc`.
It uses `github.com/coreos/go-oidc/v3` for discovery, JWKS caching and rotation, and signature checks, and `golang.org/x/oauth2` for the code exchange.
An ID token passes when all of these hold:

- The signature uses an algorithm from `-oidc-algorithms` and a key from the issuer's JWKS.
- The JOSE `typ` header is absent, `JWT` or `application/jwt`, in any case, and there is no `events`, `scope` or `scp` claim.
  This refuses logout tokens and the common JWT access token shapes.
  It is a best effort, because some IdPs issue access tokens that look like ID tokens.
- `iss` equals `-oidc-issuer`.
- `aud` contains the endpoint's client ID: `-oidc-client-id` at the callback, `-oidc-cli-client-id` at the exchange.
  A present `azp` must equal that client ID, and a token with more than one audience must have `azp`.
- `exp` is in the future, a present `nbf` isn't, and `sub` is non-empty.
- `iat` is present, at most 10 minutes ago, and at most one minute ahead, as in ADR 0022.
  So a token's groups are at most 10 minutes old when margit issues it, and a token from an IdP whose clock runs ahead can't escape a subject revocation.
- The browser flow also checks `nonce`.
- The groups claim is absent, or an array of non-empty strings.
  `null`, a `null` element or any other type fails.
- The subject has no revocation in `auth/revocations` whose `before` is after `iat` or after margit's clock.
  The second check refuses a login that would yield a margit token revoked from the start.

### Claims of a human token

| Field | Value |
|---|---|
| `subject` | `oidc:<sub>` |
| `groups` | The ID token's groups that appear in the scope map, sorted and without duplicates |
| `scopes` | The sorted union of the scope map entries for those groups |
| Lifetime | 8 hours |

- Groups outside the scope map are left out, so a user in hundreds of IdP groups still fits in 4 KiB.
  A token that still doesn't fit fails the exchange.
- A login with no mapped group still gets a token.
  It can read public repositories, as an anonymous client can.
- Group changes at the IdP reach new tokens within 10 minutes, and issued tokens keep their scopes for up to 8 hours.
  `margit-store token revoke -subject oidc:<sub>` cuts off existing tokens within 10 seconds, and refuses ID tokens issued before it.
  The server log records the subject, the ID token's `email` if present, and the token ID of every issued token, so an operator can find the subject to revoke.
- A change to the scope map takes effect when the pods restart.

### Endpoints

All live under `/-/auth/`, which no organization name can start with.
These endpoints ignore the `Authorization` header.

| Endpoint | Does |
|---|---|
| `GET /-/auth/config` | Returns `{"issuer": string, "client_id": string, "scopes": [string]}` with the CLI client ID |
| `POST /-/auth/token` | Exchanges an ID token for a margit token, RFC 8693 |
| `GET /-/auth/login` | Starts the browser flow |
| `GET /-/auth/callback` | Ends the browser flow and shows the token once |

`/-/auth/token`:

- Requires `Content-Type: application/x-www-form-urlencoded` and reads at most 16 KiB of body.
- Checks, in order, each failing with 400 and the JSON `{"error"}` shown:
  1. A query string, a wrong content type, a body over the limit, or a repeated parameter: `invalid_request`.
     A client that puts the ID token in the URL learns of it.
  1. `grant_type` other than `urn:ietf:params:oauth:grant-type:token-exchange`: `unsupported_grant_type`.
  1. A parameter other than `grant_type`, `subject_token` and `subject_token_type`, a missing one, or a `subject_token_type` other than `urn:ietf:params:oauth:token-type:id_token`: `invalid_request`.
     This refuses `scope`, `audience`, `resource` and `actor_token`.
  1. Any failed ID token check, or a margit token over 4 KiB: `invalid_grant`.
- An error reading the revocations or fetching the JWKS gives 500 with `{"error": "server_error"}`.
- Errors carry no detail, and the reason goes to the server log.
- Replies `{"access_token", "issued_token_type": "urn:ietf:params:oauth:token-type:access_token", "token_type": "Bearer", "expires_in"}`.
- Every reply has `Cache-Control: no-store`.

The device flow runs between the CLI (#30) and the IdP.
The CLI then exchanges the ID token at `/-/auth/token`, and later repeats that with a fresh ID token to refresh.
An IdP that returns no fresh ID token on a refresh grant means a new device login every 8 hours.

The browser flow is the authorization code flow with PKCE (S256):

- `/-/auth/login` makes a random state, nonce and PKCE verifier and stores them in a cookie.
  Its reply has `Cache-Control: no-store`, so no proxy hands one login state to two browsers.
  The cookie is `__Host-margit-login`, with `Path=/`, `Secure`, `HttpOnly`, `SameSite=Lax` and `Max-Age=600`.
  It redirects to the IdP with the redirect URL `<public-url>/-/auth/callback`.
- The cookie value is the unpadded base64url of a `SignedToken` from ADR 0022 whose `token` is a `LoginState`:

  ```proto
  // login.proto
  message LoginState {
    uint32 schema_version = 1;                  // 1
    string state = 2;                           // 32 random bytes, base64url
    string nonce = 3;                           // 32 random bytes, base64url
    string code_verifier = 4;                   // 32 random bytes, base64url
    google.protobuf.Timestamp expires_at = 5;   // 10 minutes after login
  }
  ```

  The MAC is HMAC-SHA-384 over `margit.v1.LoginState`, a zero byte and the message, so a login state never verifies as an access token.
  A cookie passes when it is at most 1 KiB, decodes, has algorithm `HMAC-SHA-384` and a key ID from `-token-key-dir`, has a valid MAC, has schema version 1, has non-empty `state`, `nonce` and `code_verifier`, and expires in the future but no more than 10 minutes ahead.
  Any key in `-token-key-dir` verifies it, so any pod can serve the callback, also during key rotation.
- `/-/auth/callback` verifies the cookie and checks that `state` matches.
  On a match its reply clears the cookie, with the same name and attributes and `Max-Age=0`, whatever the outcome.
  The IdP accepts each code once, so a replayed callback fails at the code exchange.
  On a mismatch it leaves the cookie, so a stray request can't cancel a login.
- An `error` parameter from the IdP, with a matching state, ends the login with a fixed error page and no code exchange.
- Every callback reply, the token page and the error pages alike, is `text/html; charset=utf-8` with `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, and `Content-Security-Policy: default-src 'none'; frame-ancestors 'none'`.
  No page shows text from the IdP.
  A revocations or JWKS error gives 500, and every other failure 400.

## Alternatives

- **Scopes from an ID token claim.**
  Every IdP would have to learn margit's scope grammar, and a mistake there grants access margit can't check.
- **No scopes for humans until OpenFGA.**
  Humans couldn't push to private repositories in phase 1.
- **RFC 8693 `scope` for downscoping.**
  Useful, but not needed for login.
  Rejecting the parameter now keeps the option open.
- **An own JWT verifier on the standard library.**
  Discovery, JWKS rotation and JWS parsing are security code that go-oidc already does and tests.
  The principles allow a dependency that replaces substantial code.
- **Several issuers.**
  Needs a config file and an issuer in every subject.
  A later ADR can add it with a new subject prefix, so `oidc:<sub>` stays valid.
- **ID tokens as git credentials.**
  They live as long as the IdP decides, can't be revoked by margit, and their audience is the client, not margit.
- **Server-side login sessions.**
  Would need a contended object or sticky routing, and the signed cookie needs neither.
- **A public browser client.**
  The PKCE verifier would then be enough to redeem a code, and it sits in a cookie that proxies may log.
- **Encrypting the login cookie.**
  A confidential client makes the verifier useless on its own, so encryption adds a key derivation for no gain.
- **Redirect URL from the request or `X-Forwarded-*`.**
  Behind a TLS-terminating ingress it comes out `http`, and forwarded headers can be spoofed.
- **Email as the subject.**
  An email can be reassigned to another person, and `sub` can't.

## Consequences

- New format: `LoginState` in `login.proto`, schema version 1, which lives only in a browser cookie for 10 minutes.
  Human tokens are `AccessToken`s from ADR 0022 with an `oidc:` subject.
- `serve` gets the optional flags above.
  Nothing breaks for deployments without them.
- New dependencies: `github.com/coreos/go-oidc/v3` and `github.com/go-jose/go-jose/v4`.
- With OIDC set, `serve` needs the issuer reachable at startup.
- `docs/architecture.md` changes in the implementation:
  the endpoints, the human token claims, the scope map, and `/-/` as a reserved path.
- Host audit events for logins come with the audit log (#23).
- Tests use an `httptest` TLS issuer that serves discovery and a JWKS, and signs ID tokens with test RSA and P-384 keys.
    - The exchange refuses each failed check above on a token built to break it, among them `alg: none`, ES256 under the default list, `typ: at+jwt`, a `scp` claim, a foreign `azp`, the browser client's audience, a missing, old or future `iat`, a `null` group, and a subject revoked after `iat`.
    - An unreadable revocations object gives 500.
    - The exchange refuses extra and repeated parameters, a body over 16 KiB, a query string and a wrong content type, with the error codes in the stated order.
    - The exchange refuses a subject revoked before margit's clock but after `iat`, and a token with a future `nbf`.
    - Groups map to the union of their scopes, unmapped groups are dropped, and the margit token verifies with the ADR 0022 authenticator.
    - `-oidc-groups-claim`, `-oidc-cli-client-id`, `-oidc-scopes` and a custom `-oidc-algorithms` each change the result of a test.
    - The browser flow succeeds end to end with the client secret and PKCE, with login on one key and callback after a rotation.
    - The callback refuses a missing or mismatched state, an expired `LoginState`, an empty nonce in it, a bad MAC, an access token as the cookie, the CLI client's audience, and a wrong nonce, and clears the cookie on a matching state, also after an IdP `error`.
    - An IdP endpoint that redirects fails the request.
    - `serve` exits 2 for missing or stray OIDC flags, equal client IDs, a bad algorithm list, scopes without `openid`, a bad groups claim name, and a `-public-url` that isn't `https` or has a path.
      It exits 1 for an `http` issuer or `jwks_uri`, an unknown `-token-issue-key-id`, an empty secret, each bad scope map, and an unreachable issuer.
    - Fuzz tests for the scope map parser and the `LoginState` decoder.
