# 0095. Reviewer assignment in the browser

- Status: accepted, the rule in "Reading assignments" that reading one needs write access, only for a person's own assignments in the section of the front page with waiting pull requests, superseded by [0120](0120-pull-requests-waiting.md)
- Date: 2026-12-25
- Feature: [Find users and select reviewers #721](https://github.com/KimNorgaard/margit/issues/721) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, only for the pages and forms below: the read-only limit in [0074](0074-web-ui-architecture.md), [0076](0076-pull-request-versions.md) and [0077](0077-storage-accounts.md), the three routes in [0075](0075-browser-sessions.md), the rule in [0090](0090-browser-review-actions.md#forms) that repository pages use only public APIs, its rule that a form with a stale token gets its [retry handle](0090-browser-review-actions.md#registration-and-retries) back, for `list` only, the rule in [0078](0078-forge-persistence.md#migration-and-restore) that storage rejects requests from before a restore, and the caller's bearer token for the active accounts check in [0084](0084-reviewer-search-and-assignment.md#storage-route)

## Context

[ADR 0084](0084-reviewer-search-and-assignment.md) defines opt-in listings, search and assignment for API clients, and [ADR 0090](0090-browser-review-actions.md) leaves assignment out of the browser forms.
Search and assignment ask storage which accounts are active, and that route needs a token with write access.
A browser session gives the forge only read tokens.
ADR 0084 also lets writers see who is assigned, but none of its routes returns that.

## Decision

The web UI gets two pages and four forms for the operations of ADR 0084.
They run the code of the API routes in `internal/forge/reviewers`, in the same process.
Every rule of ADR 0084 on consent, expiry, equal refusals and logging applies unchanged.

### Session route

Storage adds POST `/-/sessions/active-accounts`, with the forge secret and request rules of [Spec 13](../spec/13-storage-api.md#14-browser-sessions).
The body holds the session's `id` and `digest`, `org`, `repo` and 0 to 100 `account_ids`.

- The request also needs the `Margit-Reviewer-Client` header of ADR 0084.
  Storage checks both secrets before it reads the body, and refuses a wrong reviewer secret with 403 and `invalid_reviewer_client`.
- Storage then makes every check of [`/-/sessions/write-access`](../spec/13-storage-api.md#141-write-access), with the same refusals.
- The answer holds `repository_id` and the active IDs among those sent.
  Unknown and suspended IDs are left out alike.
- If storage can't decide about an account, the answer is 503 and never a shorter list.
- No route returns a write token, and session tokens stay read-only.

Search and assignment use this route wherever ADR 0084 calls `ActiveAccounts`.
The other operations use `/-/sessions/write-access`.

### Reading assignments

The Forge API adds `GET {repo}/pulls/{id}/reviewers`, which needs write access and returns the handles of the assigned reviewers.
It orders by handle and uses the limits and `Link` header of [ADR 0033](0033-storage-api-foundation.md#conventions).
The forge checks write access and the repository ID before the database read, and again before it answers.

### Pages

Both pages need a signed-in person with an account and write access.
The listing page belongs to a repository, so ADR 0090 would limit it to the public APIs.
This ADR lifts that limit for this page and its two forms, and for no other repository page.
Neither page offers an operation or data that the API lacks.

| Page | Shows |
|---|---|
| GET `/{org}/{repo}/reviewers` | The notice that ADR 0084 requires before opting in, a form to list oneself or renew, and a form to withdraw |
| GET `/{org}/{repo}/pulls/{id}/reviewers` | A search field, and the assigned reviewers with a form to remove each |
| The same with `?q=` | The search field, the search results with a form to assign each, and a link back to the assigned reviewers |

- The search field is a plain GET form that changes nothing.
  An empty `q` lists every active listing, as in the API.
- Each view shows one list, so its `cursor` always belongs to that list.
  `q` selects the search even when it is empty.
- A view shows 30 entries and has "First" and "Next" links like the other lists.
  "Next" carries the cursor from the API, and both links keep `q` in a search.
  A new search starts without a cursor.
- A repeated `q` or `cursor` and an invalid `cursor` get 404, as on the other pull request pages.
- The pull request page links to its reviewers only for a writer, and shows no handles.
- The listing page can't say whether the visitor is listed, because the API doesn't either.

### Forms

| POST | Action in `context` | Own field |
|---|---|---|
| `/{org}/{repo}/reviewers` | `list` | None |
| `/{org}/{repo}/reviewers/withdraw` | `withdraw` | None |
| `/{org}/{repo}/pulls/{id}/reviewers` | `assign:` and the reviewer's handle | `handle` |
| `/{org}/{repo}/pulls/{id}/reviewers/remove` | `remove:` and the reviewer's handle | `handle` |

- The origin check, form token, size limit, retry handle, `no-store` and error pages are those of [ADR 0090](0090-browser-review-actions.md#registration-and-retries).
  The forms have no `version_id`, because an assignment belongs to the pull request, and `context` leaves that ID empty.
  It also leaves the pull request ID empty for `list` and `withdraw`.
- `handle` is one exact handle, and the page fills it in for each row.
- After an unknown outcome the error page asks for the reviewer's handle again.
  A different one is refused with 403, because `context` doesn't match, so a typing error can't assign another person.
- The error page of `list` repeats the notice.
- If the form token of `list` is stale, no answer returns its retry handle or a form.
  The page links to the listing page, whose form has the notice and a new key, so sending that form is a new opt-in.
- A retry of a recorded `list` neither renews the listing nor restores a withdrawn one.
- A success redirects with 303 to the page without `q`.

### Restore

A restored database can lack the key of a form that was already used.
A delayed copy of that form could then list someone who has withdrawn, or repeat an assignment that was removed.
Storage can't refuse it as [ADR 0078](0078-forge-persistence.md#migration-and-restore) requires, because these changes are only in PostgreSQL.
The forge refuses it instead, once the operator has replaced the CSRF key.
This applies to a restore of the database, the bucket or one manifest.
Every other restore rule of ADR 0078 and [ADR 0087](0087-review-storage.md#restore) stays in force.

1. Remove `-browser-pull-requests` and `-reviewer-secret-file` from every forge pod, and wait until the old pods have stopped.
1. Follow every [restore step of ADR 0087](0087-review-storage.md#restore), even if only the database is restored.
   Without the confirmation that no earlier storage write can still land, don't restore.
1. Delete every listing as in [ADR 0084](0084-reviewer-search-and-assignment.md#consequences).
1. Give every forge pod a new CSRF key that was never used before, and wait until no pod has the old one.
1. Finish the [reconciliation](../recovery.md#reconcile-with-storage), then set the two flags again.

- A form from before the restore then gets 403 and changes nothing, even if its session and `context` are still valid.
- The 403 page has a form with a new token and the same retry handle, as in ADR 0090, except for `list`.
  The restored database can hold the key of a `list` whose listing was deleted, and a retry would then report success without listing anyone.
- The forge can't detect a restore or a reused key, so skipping these steps is unsupported.
- API requests have no form token, so the new CSRF key doesn't stop a delayed one.
  How the API treats a delayed request or a replayed key after a restore needs a separate decision.

### Rollout

1. Upgrade every storage pod.
   The forge reports the 404 of an older pod as 503.
1. Upgrade the forge after the API routes of ADR 0084 are released.
   The pages and forms are behind the existing `-browser-pull-requests`, which already needs the reviewer secret.

## Alternatives

- A session token with write scope would let a compromised forge push as every visitor.
- Adding `account_ids` to `/-/sessions/write-access` would open account state to a caller without the reviewer secret, or give one route two credential rules.
- A restore epoch in the database is rewound with it, and one in the configuration would repeat what the CSRF key does.
- Both lists on one page need two cursors in the URL, and each link must keep the position of the other list.
- Suggesting handles while the visitor types needs a script and sends more searches.
- Opting in only through the API would leave the notice to each client.

## Consequences

- A stolen cookie can now also search listings, list or withdraw its owner, and assign or remove reviewers, for up to 8 hours.
- A compromised forge can check any account ID with a visitor's live writable session, where ADR 0084 needed a writer's token.
- An ingress that logs URLs records search prefixes, as it does for the API.
- After a restore, the first submission of a comment or close form from before it is refused, and sign-out needs a page reload.
- The two routes are additive, and no stored format changes.
- Update the #53 and #721 rows in `docs/features.md`, `docs/ui.md`, the architecture, threat model, deployment guide, recovery guide and Specs 9, 13 and 14 with the implementation.
- Test the session route with each secret missing, wrong and swapped, a read-only, ended and suspended session, a service account, a repeated ID and 101 IDs.
    - Make the account directory unavailable, and expect 503 without a list.
    - Compare the pages for an unknown, an unlisted, an expired and a suspended reviewer, and expect no difference.
    - Open both pages and the new API route as a reader of a public repository, and expect no handle.
    - Remove write access between the database read and the answer, and expect no handle.
    - Post each form from another site, with a stale token, as another account and for another pull request, and expect no change.
    - Lose the reply to each form, then retry on another pod and after a new sign-in, and expect the first result.
      For `list` after a new sign-in, expect 403 with the link and no handle, also when the account lookup fails.
    - List, withdraw and send the first form again, and expect no listing.
    - List and withdraw, restore a database from before both, follow the restore steps and send the first form again.
      Expect 403 and no listing, then follow the link, send the form there and expect a listing.
      Repeat with a database from after listing and before withdrawing, and expect the same.
      Do the same with an assignment that was removed, and expect no assignment from the first form.
      Repeat with the old CSRF key and expect a listing, which shows that the new key is needed.
    - Rehearse a restore of only the database without the provider's confirmation, and expect it to stop before the restore.
    - Assign 31 reviewers, and list 31 other people with a common handle prefix and one without it.
      Follow "Next" in each view, and expect each of the 31 once, the same `q` on both search pages and nobody without the prefix.
      Assign and remove someone from the second page of each view.
    - Retry an assignment with another listed handle, and expect 403 and no assignment.
    - Use every form without JavaScript and with the keyboard alone.
