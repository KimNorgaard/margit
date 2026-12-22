# 0075. Browser sessions for the web UI

- Status: proposed
- Date: 2026-12-22
- Feature: Web UI, [#53](https://github.com/KimNorgaard/margit/issues/53)

## Context

[ADR 0074](0074-web-ui-architecture.md) keeps storage tokens out of the browser.
[Browser login](0023-oidc-login.md) displays a token once and the existing exchange accepts only the CLI audience.
Any pod must be able to finish login, serve a page or process logout.
The [forge](../principles.md#loose-coupling) has no database, bucket access or storage signing keys.

## Decision

### Login

- Register the forge as a third confidential OIDC client with a distinct audience and a fixed HTTPS callback derived from configuration.
  Bind the forge and store to the same issuer.
- `internal/transport/webui` starts the [authorization code flow](https://www.rfc-editor.org/rfc/rfc9700.html) at `GET /-/login`.
  Use PKCE S256 and fresh random state and nonce.
  Seal these and the verifier in a ten-minute login cookie using Go's AES-GCM with random nonces and a dedicated key shared by forge pods.
- `GET /-/callback` checks the cookie, expiry and state before exchanging the single-use code.
  Clear the login cookie, verify the ID token and nonce, and create a fresh session through `pkg/client` with a new 32-byte random secret.
  Redirect to a fixed local page.
- Both cookies use distinct `__Host-` names, `Secure`, `HttpOnly`, `SameSite=Lax`, `Path=/` and no Domain.
  The session cookie holds a ULID and a random 32-byte secret.

### Storage contract

Add three HTTPS POST routes under `/-/sessions`, disabled by default.
Authenticate the forge with a dedicated rotating client secret that grants no repository access.
Never forward browser cookies.
Each call supplies the SHA-256 digest of the session secret.

| Route | Action |
|---|---|
| `/-/sessions` | Verify the ID token under [Spec 9](../spec/09-auth.md#72-id-token-verification) with the UI audience and expected nonce. Return the new ID and expiry only after audit and creation succeed. |
| `/-/sessions/token` | Read the record by ID on each signed-in page request. Verify the record, digest, expiry and revocations before returning a bearer token. |
| `/-/sessions/end` | Check the ID and digest and delete the immutable record. An absent record counts as success. |

- Storage writes a new `margit.v1.BrowserSession` at `sessions/<id>` once with a create-only write.
  Authenticate the version, ID, digest, subject, read scopes and expiry under a distinct MAC domain using the token keys.
  Match the record ID to its key.
  Never reuse a key or retry an uncertain create.
- Use the existing issuer-qualified subject and group mapping.
  Map every repository scope, including organization wildcards, to `:read` on the same target.
  Deduplicate and drop `host:admin` and groups.
- The session lasts eight hours without refresh.
  Each [access token](../spec/09-auth.md#4-access-tokens) keeps the session ID and original issue time and expires within five minutes or at session expiry, whichever comes first.
  The forge retains it only for the request.
  Storage still authorizes each API call.
- Audit the session grant once with a new `SessionGrant` event (ID, subject, scopes and session expiry).
  Its short-lived tokens share that grant and do not emit separate `TokenIssued` events.
  Record `SessionEndRequested` with the ID and subject before deleting a live session.
  Both writes must succeed before the corresponding action.
  Neither event proves completion.

### Logout and failure

- Require POST to `/-/logout` with a hidden form token on both ordinary and enhanced requests.
  Each pod computes HMAC-SHA-384 over the session ID and cookie secret with a dedicated shared CSRF key and compares in constant time.
  Require `Sec-Fetch-Site: same-origin` when present.
  Otherwise require the exact configured Origin.
  Reject any conflicting non-null Origin.
  This permits [same-origin forms](https://fetch.spec.whatwg.org/#append-a-request-origin-header) with a null Origin under `no-referrer` only with same-origin Fetch Metadata.
  Clear the cookie after confirmed deletion.
  On uncertainty report failure and allow retry.
  Leave the IdP session alone.
- After deletion, new lookups fail across pods.
  In-flight tokens remain usable until expiry or revocation.
  Token and subject revocations follow [Spec 9](../spec/09-auth.md#62-pod-cache-and-revalidation).
  Restoring an unexpired record can restore access.
- Reject invalid sessions without anonymous fallback.
  On backend failure keep the cookie and return 503.
  Send `Cache-Control: no-store` and redact cookies, credentials and callback queries from logs.

## Alternatives

- Pod memory needs sticky routing and loses sessions on restart.
- Encrypted token cookies risk exceeding cookie limits and need shared revocation on logout.
- A separate session database adds another service to operate.

## Consequences

- Each signed-in page adds an API call and bucket read.
  GC removes expired records after the seven-day retention window.
- New routes, keys and token lifetime rules require updates to the architecture, threat model and Specs 3, 4, 9, 11 and 13.
  Existing clients keep their contracts.
  Enable only after all storage pods support the routes.
- Test cross-pod login and logout without JavaScript, sibling-origin requests, token mismatch, replay, audience separation, scope reduction, revocation lag, lost replies, audit failures, GC and back navigation after logout.
