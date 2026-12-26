# 0105. Pull request description

- Status: accepted
- Date: 2026-12-26
- Feature: [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51), [Forge API #50](https://github.com/KimNorgaard/margit/issues/50) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, for every POST that returns a pull request and only for the fields named under "Fields", the rule in [0076](0076-pull-request-versions.md#state-and-api), [0078](0078-forge-persistence.md#writes-and-retries), [0090](0090-browser-review-actions.md) and [0099](0099-forge-writes-after-restore.md#outstanding-requests) that a retry returns the first result
- Supersedes, only for the new route and form below:
    - In [0090](0090-browser-review-actions.md), the list of forms, the contents of a [retry handle](0090-browser-review-actions.md#registration-and-retries), and the rule that an error page offers the form again.
    - The read-only limits of [0074](0074-web-ui-architecture.md), [0076](0076-pull-request-versions.md) and [0077](0077-storage-accounts.md), as 0090 does for its forms.
    - The rule in [0078](0078-forge-persistence.md#migration-and-restore) that storage rejects requests from before a restore.
    - The rule in [0099](0099-forge-writes-after-restore.md#outstanding-requests) that a client sends an outstanding request again with a new intent value.

## Context

A pull request has a title and no text that says what the change does and why ([ADR 0076](0076-pull-request-versions.md#state-and-api)).
Its opener can add a comment, but a comment belongs to one version and can't be changed.
The reference design in the [UI guide](../ui.md) shows one.
A description changes while people review, so two edits can meet, and a reader has to see that the text changed after they read it.

## Decision

A pull request gets one description, which belongs to the pull request and not to a version.
It lives only in the forge's PostgreSQL.
Storage never sees it, and no approval, check or merge depends on it.

### Fields

| Field in the pull request body | Meaning |
|---|---|
| `description` | The text, empty if there is none |
| `description_revision` | 1 for a new pull request, and one higher after each edit |
| `description_edited_at` | When the last edit was made, absent before the first |

- A GET of one pull request, and the response to opening, closing, refreshing or editing it, have all three.
  The list leaves out `description`, because 100 of them can be 1.6 MB, and keeps the other two.
- The text is valid UTF-8 without NUL.
  The limit of 16 KiB on the whole request bounds its length, as for a comment.
- The server stores the text as sent.
  The web UI shows it like a comment, and as escaped text until [rendering](https://github.com/KimNorgaard/margit/issues/1003) exists.

- A retry of any POST returns these three fields as they are now, because earlier texts aren't kept.
  A retry of an edit also returns `state` as it is now, because the key's row doesn't record it.
  This is an exception to the rule in [Spec 14](../spec/14-forge-api.md#5-idempotency) that a retry repeats the first body.

### Opening

`POST {repo}/pulls` takes an optional `description`, and so does the browser form of ADR 0090 when it is built.
The request digest covers it only when it isn't empty, so recorded keys stay valid.

### Editing

`POST {repo}/pulls/{id}/description` has two required fields.
`description` can be empty.
`description_revision` is the revision that the text was edited from, a JSON integer from 1 to 2,147,483,647.
Another number is 422, and another type is 400.

- Only the account that opened the pull request can edit, from any of its logins, and it needs current write access like for every other change.
- An edit is allowed in every state, also while a merge is pending and after it.
- One SQL statement checks the opener and the revision, stores the text and raises the revision.
- The answers are checked in the order below.
  The forge checks access to the repository again before it sends any of them.

| Case | Answer |
|---|---|
| The key was used for another request | 409 |
| The key was used for this edit | 200, and nothing changes |
| No such pull request in the repository | 404 |
| The caller didn't open it | 403 |
| The revision isn't the current one | 409 with the message `the description has changed` |

- The route is one more route that needs the intent value of [ADR 0099](0099-forge-writes-after-restore.md), and follows the rules of Spec 14 for access and idempotency keys.
  The digest covers the action, the pull request, the revision in decimal and the text.
  The key's row holds the version that was current, as for a close.
- After the answer `intent value is stale`, a client never sends an edit again, because after a restore the same revision number can name another text.
  It reads the description and makes a new edit with a new key.
- Earlier texts aren't kept.
  The page says when the text was last edited.

### Browser

- With `-browser-pull-requests` on, the page of a pull request shows its opener a form with the current text.
  Nobody else gets the form, and the page doesn't say who the opener is.
- The form sends POST `/{org}/{repo}/pulls/{id}/description` with the fields `csrf`, `idempotency_key`, `context`, `description_revision` and `description`.
  `context` covers the revision in the place of the version ID.
  The origin, form token, size and access checks of ADR 0090 apply.
- The form holds the exact stored text, escaped, and saves line breaks as LF like the other forms.
  The page's replacement of bidirectional control characters doesn't apply there, because saving would then change the text.
- No error page has this form or its handle, only a link to the pull request.
  It says that the edit may have been stored only where that is possible, and for a changed description it says that nothing was stored.
  An empty form would erase the text when it is sent again, and after a restore an old revision number can name another text.
  The page of the pull request shows whether the edit was stored.
- Opening a pull request in the browser isn't built, so a first description comes from the API or from this form.

### Schema

A migration adds `description`, `description_revision` and `description_edited_at` to `pull_requests`, with an empty text and revision 1 for existing rows.
The role of `margit-forge serve` needs `SELECT` and `UPDATE` on the three columns and `INSERT` on `description`.
The operator grants them after the migration and before the new pods start.

## Alternatives

- Letting every writer edit would let someone else change what the opener says about their own change.
  A writer who disagrees can comment.
- The description as the first comment needs editable comments, and a comment belongs to one version.
- A description for each version makes the opener repeat it after each refresh.
- Letting the last edit win loses a text without notice, for example from a second browser tab.
- Keeping every text needs a view, a limit and a way to remove a leaked secret from the history.
  It can be added later without changing the fields above.

## Consequences

- The API changes additively, except for what a retry returns in the three new fields.
- Pull requests are unavailable from the migration until the new pods run, as for every schema change.
  Without the new grants every route that returns a pull request or a diff answers 503, so the change has an entry in `CHANGELOG.md`.
- If the opener's account is suspended or loses write access, nobody can change the description.
- A reviewer can approve and then see another text, because an approval covers commits and not the description.
- A restore of the database brings back an older text and revision.
  A delayed edit from before the restore is refused by the intent value or the form token, once the operator has replaced the CSRF key.
- Spec 14, the architecture, `docs/ui.md`, the deployment guide and the recovery guide change with the implementation.
- Tests:
    - Another writer, the opener without write access, the opener's second login, and a pull request of another repository.
    - Two edits of one revision at once, on PostgreSQL, where exactly one wins.
    - A lost reply followed by another edit and a retry of the first, retries of an open, a refresh and a close after an edit, and a retry of an edit after a close.
    - A stale form token, after which no page offers an empty form, and a form from before a restore.
    - A text with bidirectional control characters and one that starts with a newline, saved unchanged, and one with CRLF.
    - An edit in each state, and a repository that turns private during the edit.
    - An open request recorded before the upgrade and retried after it.
    - Text with markup, and a request at the 16 KiB limit.
