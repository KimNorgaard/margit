# 0090. Pull request forms in the browser

- Status: accepted, the rule in "Forms" that repository pages use only public APIs, only for the reviewer listing page and its forms, and the return of the retry handle with a stale form token, only for `list`, superseded by [0095](0095-browser-reviewer-assignment.md), the list of forms, the contents of a retry handle and the form on an error page, only for the form that edits a description, and the result that a retry returns, only for the description fields, superseded by [0105](0105-pull-request-description.md), who requests, authors and resends a version in "Session routes", and the lookup before a resend, the end of an attempt after a refusal and the write check before publication in "Registration and retries", only for automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md), the origin check in "Forms", only for the POST of the browser merge form and only when `Sec-Fetch-Site` is missing, superseded by [0113](0113-browser-merge-handoff.md), the rules in "Forms" that repository pages use only public APIs and that pull request pages offer no data that the API lacks, only for the section of the front page with waiting pull requests, superseded by [0120](0120-pull-requests-waiting.md), the cookie, callback and private session route for access explanations superseded by [0148](0148-inspecting-organization-access.md)
- Date: 2026-12-24
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39), [Forge API #50](https://github.com/KimNorgaard/margit/issues/50), [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, only for the forms below: the read-only limit in [0074](0074-web-ui-architecture.md), [0076](0076-pull-request-versions.md) and [0077](0077-storage-accounts.md), the three routes and the session contents in [0075](0075-browser-sessions.md), and the path and caller's token for registering a first or later version in [0087](0087-review-storage.md#operations)

## Context

A [browser session](0075-browser-sessions.md) gives the forge only a read token, so a browser can't change a pull request.
Comments and closes change only the forge's database, but independent review also needs storage to register the opener and each version.
A pull request opened without registration can never get independent review ([ADR 0076](0076-pull-request-versions.md#state-and-api)).

## Decision

The web UI gets forms to open, comment on, refresh and close a pull request.
Approval, withdrawal, merge and reviewer assignment stay outside this decision.

### Session routes

Storage adds three POST routes under `/-/sessions`, with the forge secret and request rules of [Spec 13](../spec/13-storage-api.md#14-browser-sessions).
Each request holds the session's `id` and `digest`, `org` and `repo`.

| Route | Also needs | Effect |
|---|---|---|
| `/-/sessions/write-access` | | Returns only `repository_id` |
| `/-/sessions/register-pull-request` | `Margit-Forge-Client`, `account_id` and the ADR 0087 request | Registers a pull request with its first version |
| `/-/sessions/register-version` | The same | Registers a later version |

- Storage makes every check of `/-/sessions/token`, then requires a human [account](0088-checked-account.md) and calls `Authorizer.Check` for `Write`.
  A refusal of either is 403 with the new code `write_denied`.
- A registration takes the opener or author from the session, and is refused if `account_id` or the repository ID differs.
  Every other rule of ADR 0087 applies, and each CAS attempt repeats the session, account and `Write` checks.
- The WAL entry records the session's subject and account ID, with the session ID as token ID.
- No route returns a write token, and session tokens stay read-only.
- `BrowserSession` and `SessionGrant` gain `repeated uint32 writable`, the ascending zero-based positions in the final sorted and deduplicated `scopes` whose exact target had `write` or `admin`.
  Storage refuses a repeated, unordered or out-of-range position, and reads `:write` for `:read` at the listed ones in the `Write` check.

### Forms

- `internal/transport/webui` serves POST `/{org}/{repo}/pulls`, and `/comments`, `/versions` and `/close` under `/{org}/{repo}/pulls/{id}`, with the fields of [Spec 14](../spec/14-forge-api.md).
- Every form passes the origin and form token checks of [logout](0075-browser-sessions.md#logout-and-failure) before anything changes.
  A body over 64 KiB or with a missing, repeated or unknown field is refused.
- The forms and the JSON API share the code in `internal/forge/pulls` except for the write check and the registration call.
  Both call `VerifiedCaller`, so a denied `ReadSelf` stops both.
- The title and ref limits move into that code.
- After CRLF becomes LF, a form's API fields are encoded as the JSON body of the matching API route, with the shortest escapes.
  A form is refused if they can't be encoded or that body exceeds the 16 KiB of [Spec 14](../spec/14-forge-api.md#3-conventions).
  The API's own limit doesn't change.
- The rule of #53 that the UI uses only public APIs stays for repository pages.
  Pull request pages call the Forge API's code in the same process and offer no operation or data that the API lacks.

### Registration and retries

- Open and refresh commit a pending registration, which no page or API shows, and call storage with the session of that request.
  The forge publishes the pull request or version only after every registered value matches.
- After an unknown outcome, the registration stays pending under its key.
  A retry first gets it by its exact IDs, and sends the recorded values again with the retry's own session only if storage has no such registration.
  The forge never stores the session's secret or digest.
- If storage refuses the tips, marker, limits or repository, the attempt ends unseen and the form gets a new key only if no earlier send has an unknown outcome.
  Otherwise the registration stays pending, and the next retry gets it again.
- Publishing repeats the write and repository ID checks, then stores the result and completes the key in one PostgreSQL transaction.
  For a refresh, the statement that makes the version current also requires an open pull request at the expected version, as in [Spec 14](../spec/14-forge-api.md#68-new-versions).
  A pending refresh blocks neither a close nor another refresh.
  If one of them commits first, the answer is 409, also on every retry.
  The registered version then stays in storage, but the forge never shows it or makes it current.
- Each form holds a retry handle, which is a random `idempotency_key`, the original `version_id` except when opening, and a `context` checksum.
  `context` is the SHA-384 of the key, account ID, repository ID, action, pull request ID and version ID, separated by NUL, with an absent ID left empty.
- `context` uses no secret, so it survives a rotation of the CSRF key.
  It only catches an accidental switch of account or form, and never replaces an access check or the form token.
- Every submission, including a retry, passes the form token check, repeats the caller, repository and write checks and compares `context` before it looks up the key or changes anything.
  If `context` doesn't match, the answer is 403 without the handle.
- A 401, 403, 404, 429 or 503 can follow a commit, so the page says that the change may exist.
  It has an empty form with the same handle, and the sign-in link opens a new tab.
  If the account or repository ID is unknown, the handle is returned without comparing `context`, because the next submission compares it.
- After a new sign-in or a rotation of the CSRF key the form token is stale, so submitting changes nothing and gets 403.
  If `context` matches, that page has an empty form with a new form token and the same handle.
- An error page repeats no input except a handle whose fields are well-formed.
  A request that fails the origin check gets no form.
- A retry keeps the original version even if another one is current by then.
  The user enters the other values again, and different values under a recorded key are 409 ([Spec 14](../spec/14-forge-api.md#5-idempotency)).
- Pages with a form and all answers to one send `Cache-Control: no-store`.
  The forge keeps no drafts, and puts no input in a cookie, URL or log.

### Rollout

1. Upgrade every storage pod before the forge, which reports the 404 of an older pod as 503.
1. Turn on `-browser-pull-requests`, which is off by default and needs sign-in and the pull request API.
   The forge then sends `write: true` when it creates a session, and storage records `writable` only for those sessions.
1. Comment and close can ship first, but the routes and forms for open and refresh exist only with a forge client credential, in a release where the API registers too.

- If storage can't register in a repository, open and refresh fail there and the page points to the API, which works as before.
- Removing the flag stops the forms, but sessions keep `writable` for up to 8 hours.
  If a cookie may be stolen, revoke its subject before turning the flag on again.

## Alternatives

- A session token with write scope would let a compromised forge push to Git as every visitor.
- Registering on the forge's word alone would let it name any opener.

## Consequences

- A stolen cookie can now open, comment, refresh and close for up to 8 hours.
- A compromised forge can register versions as any visitor with a live writable session, but can't push, approve or merge as them.
- The formats and routes change additively under the [two-release rule](../spec/04-formats.md#62-release-compatibility-policy), and the forge database needs a migration for pending registrations.
- Update the #53 row in `docs/features.md`, `docs/ui.md`, the architecture, threat model, deployment guide and Specs 4, 9, 11, 13 and 14.
- Test denied `ReadSelf`, a comment of 9,000 double quotes, mixed pod versions, and overlapping read, write, admin and wildcard scopes.
  Lose each reply, then retry on another pod, after a new sign-in, after a rotation of the CSRF key and as another account.
  Lose the reply to a comment, a refresh and a close, let another user refresh where the pull request is still open, and expect each retry to return the first result.
  Expect no input except the handle on any error page, and no form after a failed origin check.
  Lose a registration's reply, move a branch and retry, and expect the registered version.
  Close or refresh between a registration and its publication, and expect 409 and an unchanged current version.
  Log out, suspend and remove `Write` before each registration CAS, and swap the account, repository and either credential.
  Approve a browser-opened pull request as another account, and expect refusal for its opener.
