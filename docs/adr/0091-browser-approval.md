# 0091. Browser approval

- Status: accepted
- Date: 2026-12-24
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39), [Forge API #50](https://github.com/KimNorgaard/margit/issues/50), [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, only for approval in the browser: the caller's token in [0087](0087-review-storage.md#operations), the forge's pending approval operation in [0076](0076-pull-request-versions.md#approval-and-merge), PostgreSQL's ownership of its operation ID in [0078](0078-forge-persistence.md#ownership-and-availability), the limit of `ReadSelf` to the caller route in [0081](0081-caller-identity.md#decision), and the login state and callback result in [0023](0023-oidc-login.md#endpoints)

## Context

[ADR 0090](0090-browser-review-actions.md) gives the browser pull request forms, but none to approve.
Its session routes trust the forge to report what the visitor did, so a compromised forge could use such a route to approve as any visitor with write access.
Storage already signs people in through [its own OIDC client](0023-oidc-login.md), whose codes and ID tokens the forge never sees.

## Decision

A person confirms each approval on a page that storage serves, after signing in to storage for that one approval.
The forge only links to the page and stores nothing, and its sessions and credential gain no right to approve.
This ADR grants no authority to merge, and a separate ADR must decide the merge form.

### Sign-in

| New route on storage's `-public-url` | Effect |
|---|---|
| `GET /-/review/approve` | Starts a sign-in for `org`, `repo`, `repository_id`, `pull_request_id` and `version_id`, without looking them up |
| `GET /-/review/confirm` | Shows the page |
| `POST /-/review/confirm` | Commits the approval |

- `LoginState` holds the five values and has schema version 2, so an older pod refuses it.
  Ordinary logins keep version 1.
- For version 2, `/-/auth/callback` makes every check of a storage login, including the [account checks](../spec/09-auth.md#77-account-checks-at-sign-in), but issues no access token.
  After the access check below it writes a new `ReviewGrant` audit event, sets the cookie `__Host-margit-review` and redirects to the page.
- The cookie lasts 30 minutes and holds a new `margit.v1.ReviewConfirmation`, with a MAC in its own domain under the token keys.
  It names the five values, an operation ID, the person's latest withdrawal, the subject, a token ID, the issue time, a form token and the single scope `<org>/<repo>:write`.
- No other route accepts the cookie, and these routes accept no access token.

### Access check

The callback, every GET and POST of the page and every CAS attempt check access before storage reads a registration or diff.

1. Check revocations, and require an active human account.
1. Resolve `org` and `repo`, and compare the result with `repository_id`.
1. Call `Authorizer.Check` for `Read` and for `Write` on the repository, and for `ReadSelf` on the host.
   All three must pass.
   `ReadSelf` is checked because the page shows the caller's identity, and it never replaces `Read` or `Write`.

A missing repository, another repository ID and a denied `Check` give the same 404 page.

### Page and approval

- The page shows the repository, pull request ID, version ID, full refs, tips, merge base and whole patch, because two versions can have the same refs and commits.
  It also shows the verified account ID and subject, because this sign-in can select another account than the forge session.
- Storage takes nothing on the page from the forge.
- There is no form if the version is stale, the person isn't independent or their approval already counts.
  There is also none if the patch is over 1 MiB or isn't valid UTF-8, and the page then points to the API.
- The page names each file that Git reports as binary, and replaces bidirectional control characters.
  It has no script, can't be framed, and sends `no-store`, `no-referrer` and `form-action 'self'`.
- The form repeats the form token and every value that an approval binds.
  Storage refuses a difference from the cookie or the registration, so a second tab can't change what an open page approves.
- The POST passes the origin rules of [logout](0075-browser-sessions.md#logout-and-failure), and each CAS attempt applies every rule of [ADR 0086](0086-approval-attestations.md) and ADR 0087.
- After an unknown outcome, submitting again with the same cookie returns the first receipt.
  Without the cookie, opening the link again shows whether the approval counts.

### Rollout

1. Upgrade every storage pod, and enable review storage for the repository.
1. Route `/-/review/` and `/-/auth/callback` on storage's public HTTPS origin to `-listen`, with `Cookie`, `Origin` and `Sec-Fetch-Site` unchanged.
   The callback URL is already registered for the storage client.
1. Set the new `-review-forge-url` on storage, which turns the routes on and is the only target of links back.
   It requires OIDC and accounts, and its host must differ from that of `-public-url`, because cookies ignore ports.
1. Set the new `-storage-public-url` on the forge to storage's `-public-url`, which turns the links on.
   The forge sends no request there, and keeps `-storage-url` for its own requests, also when that is an internal origin.

## Alternatives

- A session route or a write token for the forge lets a compromised forge approve as any visitor.
- An ID token for the forge's client, bound to the version, proves a sign-in but not that the person saw the version.
- A sign-in session on storage saves redirects, but one cookie could then approve many versions.
- Approval through the API only needs no new page, and stays the fallback.

## Consequences

- A compromised forge can still link to another version and show a false diff, so the person must read storage's page.
- `Write` is checked against the scopes from the sign-in, so a later group change at the IdP has no effect for up to 30 minutes.
  Revoking the subject or suspending the account cuts that short.
- Storage now renders repository text beside its signing keys, which [ADR 0074](0074-web-ui-architecture.md#alternatives) avoided for browsing.
- The IdP may not ask for a password, so someone at an unlocked browser can approve as its owner.
- The formats and routes are additive, and nothing breaks while the flags are unset.
- Update the feature list, `docs/ui.md`, architecture, threat model, deployment guide and Specs 4, 9, 11 and 13 with the implementation.
- Test with a forge that holds all its secrets and a visitor's session, and expect no approval without a POST from storage's page.
    - Remove `Read` and `Write` in turn before the callback, a GET, a POST and a CAS retry, and expect the page for a missing repository.
    - Deny only `ReadSelf` at the same four points, and expect that page without the account ID or subject, and no approval.
    - Post from another origin, from an old tab, without the form token, with each value changed and with every other credential.
    - Open two versions with the same commits, and sign in as another account than the forge session.
    - Suspend, revoke, move each ref and withdraw before each CAS attempt, and lose each reply.
    - Show hostile text, a binary file and a patch on each side of 1 MiB.
    - Finish a sign-in on an older pod, and expect no token.
    - Use an internal `-storage-url`, and expect links only to the public origin.
