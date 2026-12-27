# 0113. Handoff of a browser merge to storage

- Status: proposed
- Date: 2026-12-27
- Feature: [Forge API #50](https://github.com/KimNorgaard/margit/issues/50), [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, only for merges in the browser:
    - When the forge asks for a [ticket](0092-browser-merge.md#ticket), and that a retry of a pending merge gets a new one, in 0092.
    - The origin check of the form's POST, which 0092 takes from [0090](0090-browser-review-actions.md#forms), only when `Sec-Fetch-Site` is missing.

## Context

[ADR 0092](0092-browser-merge.md) reserves a merge with a form on the forge and confirms it on storage's origin, but doesn't say how the browser gets from one to the other.
Every forge page has the policy `form-action 'self'` from [ADR 0074](0074-web-ui-architecture.md#content-safety).
Chrome applies that policy to every redirect that follows a form, and Firefox only to the form's own target.
Storage's `GET /-/review/merge` redirects again, to the identity provider (IdP).

Trials with local servers on three origins gave these results in Chrome for Testing 156 and 159 and in Firefox 162.
The first two rows redirect from the form's POST straight to storage.

| Handoff | Chrome | Firefox |
|---|---|---|
| `form-action 'self'` | Blocked before storage | Works |
| `form-action 'self'` and storage's origin | Reaches storage, then blocked before the IdP | Works |
| The decision below, with `form-action 'self'` | Works | Works |

Safari is not tested.

## Decision

The form's POST never leaves the forge's origin.
The person continues to storage with an ordinary link, which `form-action` doesn't cover.
No content security policy changes, on the forge or on storage.

1. The form sends POST `/{org}/{repo}/pulls/{id}/merge`, which reserves the merge as in ADR 0092.
   It asks for no ticket, and answers 303 to the pull request page on the forge.
1. While the merge is pending, that page has the link "Confirm merge" to the new route GET `/{org}/{repo}/pulls/{id}/merge/{continuation}`.
   The continuation is an opaque value that matches only the operation that the form reserved.
1. The GET asks storage for a ticket for that operation and answers 303 to `/-/review/merge?ticket=<ticket>` on the origin in `-storage-public-url`.
   Storage then continues as in ADR 0092.

### The continuation

The Forge API returns no operation ID, and pull request pages show [no data that the API lacks](0090-browser-review-actions.md#forms).
The link therefore holds a value that the forge derives from the ID.

- The value is HMAC-SHA-384 under the CSRF key, as 64 characters of unpadded base64url, like the [intent value](../spec/14-forge-api.md#51-the-intent-value).
  It covers the text `margit-browser-merge-v1`, the visitor's account ID, the repository ID and the operation ID, separated by NUL.
- The forge doesn't store it.
  The GET reads the pull request's one pending operation, computes the value for it and compares the two in constant time.
- It proves nothing about the visitor and grants nothing, so the GET makes every check below as well.
- A new CSRF key makes old links stale, and the pull request page then has a new one.
- No page, link or error message of the forge shows the operation ID.
  Only the ticket carries it through the browser, as ADR 0092 decided.

### The link and the GET

The page shows the link only if all of these hold, and the GET checks them again before it asks for a ticket.

- The forge runs with `-browser-merge`.
- The visitor is signed in and has write access, checked with the repository ID as for the POST.
- The pull request has a pending operation in this repository, and its deadline hasn't passed.
- The form reserved it, and not the Forge API.
- The operation's account ID and subject are the visitor's, because storage shows no form to anyone else.

The GET also follows these rules.

- It refuses a continuation that is malformed or doesn't match the pending operation.
- It takes no parameters except those in the path, and the ticket's values come only from the recorded operation.
- If recovery cancels the merge and the person reserves a new one, the old link gets no ticket, and the page has a link to the new operation.
- It reserves nothing and changes neither the operation nor its deadline.
  Opening the link again gets another ticket for the same operation.
- It needs exactly one `Sec-Fetch-Site` header, with the value `same-origin` or `none`.
  A missing or repeated header or any other value is a 403 before the forge asks for a ticket.
  `none` means that no site started the navigation, as for a bookmark, but a missing header shows nothing.
  The session cookie is `SameSite=Lax`, so a browser also sends it when another site links here.
- If a check fails or storage gives no ticket, the answer is an error page on the forge with a link to the pull request.
  This doesn't change the operation.

The form's POST needs exactly one `Sec-Fetch-Site: same-origin`, also when `Origin` is the forge's own.
Otherwise a browser without the header could reserve a merge that it can't confirm.

### Merges that the Forge API reserved

The browser never continues a merge that the Forge API reserved.
The API sends a merge [at most once](../spec/14-forge-api.md#623-merging), because a retry could commit a merge that storage had refused, for example after a missing check has passed.
A confirmation in the browser could do the same.
Pull request pages also offer [no operation that the API lacks](0090-browser-review-actions.md#forms), and the API can't continue a merge.
ADR 0092 makes an exception only for a merge that the form reserved, where the person confirms each try on storage's page.

- The page shows such a merge as pending, without the link.
- The digest that the forge stores with each idempotency key starts with the kind of request.
  The form uses the new kind `browser-merge`, and the API keeps `merge`.
  The GET computes the form's digest from the recorded pull request and version, and refuses the operation if the stored one differs.
- A key that one of them used is a 409 on the other, as for any [other route](../spec/14-forge-api.md#5-idempotency).
- Both still use the reservation and recovery of ADR 0092, so a pull request has at most one pending merge.

### An operation without a ticket

A failed handoff leaves the pull request `merging`, and only a receipt that matches the operation ends that.
[Recovery](0092-browser-merge.md#recovery) asks storage for the receipt, and cancels the merge if there is none after the deadline.
After a [restore](0087-review-storage.md#restore) without the receipt, storage refuses both the ticket and the cancellation.
The pull request then stays `merging`, also after the deadline, until an operator reconciles the operation.

### The ticket

- The ticket is only in the `Location` header of the GET's answer and in the request to storage that follows.
- That answer has no body, `Cache-Control: no-store` and `Referrer-Policy: no-referrer`.
  Go's `http.Redirect` writes the target into the body of an answer to a GET, so the forge doesn't use it here.
- No page, form, cookie, log or database row of the forge holds a ticket.
- The redirect's origin comes only from `-storage-public-url`, never from the request or from storage's answer.
  The forge refuses to start with `-browser-merge` but without `-storage-public-url`.

### Other forms

A POST to the web UI redirects only to the forge's own origin.
All forms do this today, so none of them changes.
Storage's confirmation form also stays on its own origin, and its result page links back to the pull request as for [approvals](0091-browser-approval.md#page-and-approval).

## Alternatives

- **Add storage's origin to `form-action`, on every page or only on a page for the merge form.**
  Chrome still blocks the redirect to the IdP.
- **Add the IdP's origin too.**
  The IdP can redirect to other origins that margit doesn't know, such as a company's own sign-in page.
  Injected markup on such a page could also send a form to these origins.
- **Let storage answer the ticket with a page that links to the IdP.**
  The forge's policy would still have to allow storage's origin, and the person would click as often as in the decision.
- **Answer the POST with a `Refresh` header.**
  It worked in both browsers and saves a click.
  It needs a second way to continue after a failed or repeated handoff, and Firefox has a setting that blocks it (not tested).
- **Put the operation ID in the link.**
  The page would show data that the API doesn't return, which needs an exception to ADR 0090.
- **Put nothing in the link that depends on the operation, and continue whichever merge is pending.**
  An old link could then get a ticket for a later merge than the one it was shown for.
- **Let the browser continue a merge that the API reserved.**
  This needs an exception to the rules of the API and of ADR 0090, and the person can start a new merge in the browser after recovery cancels the first one.
- **Record who reserved a merge in a new column.**
  It needs a migration, and the stored digest already tells the two apart.
- **Accept a missing `Sec-Fetch-Site`, as for [images](0111-repository-images.md).**
  The forge couldn't tell a link on its own page from one on another site.
- **Show a page with the ticket in a link or a hidden field.**
  The ticket would be in a page, where scripts, extensions and saved copies can read it.
- **Remove `form-action`.**
  `default-src` doesn't cover forms, so injected markup could send a form anywhere.

## Consequences

- A merge takes one more click, and works without JavaScript.
- A browser or proxy that leaves out `Sec-Fetch-Site` can't merge in the browser, and nothing is reserved for it.
  The deployment guide already tells operators to pass the header through.
- A person whose API merge was refused waits for recovery before they can merge in the browser.
- A person who closes the browser can continue from the pull request page until the deadline.
- A refused or lost ticket no longer affects the answer to the reservation.
- The GET and the link are new and off by default, so nothing breaks.
  No migration, storage route or flag is added.
  No release serves a merge route yet, so no stored digest changes.
- The implementation updates `docs/ui.md`, the architecture, the threat model, the deployment guide, Spec 14 with its traceability rows, and the [review workflow](../review-workflow.md).
- Tests:
    - Expect the exact policy of ADR 0074 on the pull request page, the POST's answer and the GET's answer.
    - Expect every POST route of the web UI to redirect only to a path on the forge.
    - Expect no ticket request from the POST, and none from the GET when each check above fails in turn.
      Include another account, another login of the same account, a passed deadline, a settled operation, and a continuation from another pull request.
    - Send the GET with the operation ID, a malformed value, another account's continuation and one from an old CSRF key.
      Expect no ticket, and one from the new link after the key changed.
    - Search every page, link and error message of the forge for the operation ID, and expect no match.
    - Open a link, let recovery cancel its operation and reserve a new merge with the same login.
      Expect no ticket from the old link and one for the new operation from the new link.
    - Refuse an API merge because of a missing check, and let the check pass before the deadline.
      Expect no link, no ticket from a GET with the continuation computed for it, and still 503 for an API retry.
    - Use the form's key on the API and the API's key on the form, and expect 409 and no second operation.
    - Send the GET with each value of `Sec-Fetch-Site`, twice with `same-origin`, and without it.
      Expect a ticket request only for a single `same-origin` or `none`.
    - Send the POST without the header and with the forge's own `Origin`, and expect 403 and no reservation.
    - Restore storage without the receipt while a merge is pending.
      Expect no ticket, a refused cancellation after the deadline, and a pull request that stays `merging`.
    - Open the link twice, and expect two tickets, one operation and an unchanged deadline.
    - Search every body, cookie, log line and table of the forge for the ticket, also after storage refuses or its reply is lost.
    - Send another `Host` header, and expect the redirect to keep the configured origin.
    - Go from the form to storage's confirmation page in Chrome, Firefox and Safari, with an IdP on a third origin and the production policies.
      The pull request that builds this records the browser versions.
