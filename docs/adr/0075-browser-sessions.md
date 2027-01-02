# 0075. Browser sessions for the web UI

- Status: accepted, the session routes and session contents for browser pull request forms superseded by [0090](0090-browser-review-actions.md), the three session routes for browser reviewer assignment superseded by [0095](0095-browser-reviewer-assignment.md), the page after sign-in superseded by [0121](0121-return-after-sign-in.md), the cookie, callback and private session route for access explanations superseded by [0148](0148-inspecting-organization-access.md)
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
| `/-/sessions/token` | Verify the record, digest and expiry, then check revocations and the logout marker before issuing a bearer token. |
| `/-/sessions/end` | Verify the record and digest before marking the session ended. An absent, expired or already ended session counts as success. |

- Storage writes a new `margit.v1.BrowserSession` at `sessions/<id>/record` once with a create-only write.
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
  Record `SessionEndRequested` with the verified ID and subject before writing a logout marker.
  Both writes must succeed before the corresponding action.
  Neither event proves completion.

### Logout and failure

- Require POST to `/-/logout` with a hidden form token on both ordinary and enhanced requests.
  Each pod computes HMAC-SHA-384 over the session ID and cookie secret with a dedicated shared CSRF key and compares in constant time.
  Require `Sec-Fetch-Site: same-origin` when present.
  Otherwise require the exact configured Origin.
  Reject any conflicting non-null Origin.
  This permits [same-origin forms](https://fetch.spec.whatwg.org/#append-a-request-origin-header) with a null Origin under `no-referrer` only with same-origin Fetch Metadata.
  Clear the cookie only after storage confirms logout.
  On uncertainty report failure and allow retry.
  Leave the IdP session alone.
- Storage writes a fixed, empty marker at `sessions/<id>/ended` with a create-only PUT.
  The marker reuses the session ULID so every pod can find it by GET.
  This is a new exception to the [fresh ULID per upload](../architecture.md#storage-invariants) rule, never to the ban on overwriting or reusing an object key.
  The marker is immutable and its presence always denies access.
  On conflict or unknown outcome, confirm by direct GET before reporting success.
  Concurrent requests may repeat the audit event but only one marker can be created.
- Each exchange checks [ordinary revocations](../spec/09-auth.md#62-pod-cache-and-revalidation), then makes an uncached GET for the marker.
  Only a definitive missing marker permits issuance.
  A lookup started after confirmed logout fails on every pod.
  Overlapping exchanges may finish and issued tokens remain usable until expiry or ordinary revocation.
  Deleting or rolling back a marker can restore access until session expiry.
- Reject invalid sessions without anonymous fallback.
  On backend failure keep the cookie and return 503.
  Send `Cache-Control: no-store` and redact cookies, credentials and callback queries from logs.

## Alternatives

- Pod memory needs sticky routing and loses sessions on restart.
- Encrypted token cookies risk exceeding cookie limits and need shared revocation on logout.
- A separate session database adds another service to operate.
- Appending every logout to `auth/revocations` would retain IDs for 367 days and burden Git authentication.
  Logout never writes or recreates that object.

## Consequences

- Each signed-in page adds an API call and two bucket reads for the session and marker.
  Logout leaves the session record intact.
  [Only GC deletes](0004-object-store.md) either object, after session expiry and once each object's own `LastModified` is older than the [seven-day retention window](../spec/03-bucket-layout.md#7-garbage-collection).
- New routes, keys and token lifetime rules require updates to the architecture, threat model and Specs 3, 4, 9, 11 and 13.
  Existing clients keep their contracts.
  Enable only after all storage pods support the routes.
- Test cross-pod login and logout without JavaScript, sibling-origin requests, token mismatch, replay, audience separation, scope reduction, revocation lag, lost replies, audit failures, GC and back navigation after logout.
  Prime another pod's cache, race two logouts and immediately retry the old cookie there.
  Verify that exchange fails, marker read errors deny access, the record remains and logout neither calls `Delete` nor recreates missing revocations.
