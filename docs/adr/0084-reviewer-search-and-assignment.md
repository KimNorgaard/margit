# 0084. Reviewer search and assignment

- Status: accepted, the caller's bearer token for the active accounts check for browser reviewer assignment superseded by [0095](0095-browser-reviewer-assignment.md), the rule in "Forge API" that a replay returns the recorded outcome, only for `POST` and `DELETE {repo}/reviewers/self` with a stale consent value, superseded by [0097](0097-reviewer-consent-after-restore.md), and only for `POST {repo}/pulls/{id}/reviewers` and `DELETE {repo}/pulls/{id}/reviewers/{handle}` with a stale intent value, superseded by [0099](0099-forge-writes-after-restore.md)
- Date: 2026-12-23
- Feature: [Find users and select reviewers #721](https://github.com/KimNorgaard/margit/issues/721)

## Context

A pull request author needs to find a reviewer without the forge exposing a directory of users.
Storage authorizes only the caller, from the scopes in the caller's token ([architecture](../architecture.md#policy)).
It keeps no list of who can read a repository, so nobody can ask whether another account has access.
It also has no route that reports whether another account is suspended, or whether the caller can write to a repository.
This decision depends on three proposals, 0081 for the [caller API](https://github.com/KimNorgaard/margit/issues/718), 0082 for [profiles](https://github.com/KimNorgaard/margit/issues/720) and 0083 for [suspension](https://github.com/KimNorgaard/margit/issues/717).

## Decision

### Opt-in listing

- A person is unlisted by default.
  People opt in separately for each repository.
  Nobody can list someone else.
- Listing requires a human account, a profile and write access to the repository at that moment.
  Before opting in, tell the person that writers can find their handle and assign them.
  Explain that assignments remain visible to writers after listing consent expires or is withdrawn.
- A listing records consent to be found.
  It expires after 30 days unless the person explicitly renews it.
  The forge excludes expired listings on every lookup, even if cleanup has not run.
  A listing does not prove that the person can still read the repository.

### Forge API

A new package `internal/forge/reviewers` serves these routes under `/-/forge/v1`.
`{repo}` stands for `repos/{org}/{repo}`.

| Route | Caller needs | Effect |
|---|---|---|
| `POST {repo}/reviewers/self` | Write | List the caller or renew consent |
| `DELETE {repo}/reviewers/self` | Write | Remove the caller's listing |
| `GET {repo}/reviewers?q=` | Write | Search listed reviewers |
| `POST {repo}/pulls/{id}/reviewers` | Write | Assign one reviewer by exact handle |
| `DELETE {repo}/pulls/{id}/reviewers/{handle}` | Write | Remove an assignment |

- Callers present an access token as in [ADR 0076](0076-pull-request-versions.md).
  The forge resolves the caller through the caller API and the repository ID through `GetRepo` on every request.
- Every POST and DELETE requires an `Idempotency-Key` under the rules of [ADR 0078](0078-forge-persistence.md).
  A replay checks access again and returns the recorded outcome without changing anything.
- Responses contain handles and never account IDs or subjects.

### Storage route

- Add `POST /-/api/v1/repos/{org}/{repo}/active-accounts` and `pkg/client.ActiveAccounts`.
  The [route table](0033-storage-api-foundation.md) declares it `signedIn` with the existing `Write` action on the repository.
  Require both the caller's bearer token and a dedicated rotating forge credential in a single `Margit-Reviewer-Client` header.
  Use the secret format and rotation procedure of [ADR 0075](0075-browser-sessions.md) with an independent secret.
  Reject a missing or invalid client credential before reading the body with 403 and a distinct `invalid_reviewer_client` code.
  The forge maps this code to 503 because only the operator can repair that credential.
  Redact both credentials, accept neither from a browser and never follow redirects.
  A caller without a human account gets 403.
- The body holds 0 to 100 account IDs.
  The answer holds the repository ID and those of the given IDs that are active.
  Unknown and suspended IDs are both left out, without a reason.
- Read the state from the verified directory copy that proposal 0083 keeps on each pod, which is at most 10 seconds old.
  If the state is unavailable, return 500.
- The route accepts no subject, handle or search term, and says nothing about the access of the given accounts.
- An empty list checks only the caller's write access.
  Check write access before searching, listing or changing records, including on replay.
  Compare every returned repository ID with the one from `GetRepo` and abort on a mismatch.
  Look up the pull request by that immutable repository ID and pull request ID together for every operation.
  Return 404 for a request from another repository.

### Search

- `q` is a handle prefix of at most 64 characters from `a-z`, `0-9`, `_` and `-`, matched literally.
  An empty `q` returns every active listing in the repository.
- Order by handle and use the limits and `Link` header of ADR 0033.
  Read unexpired listings in batches of 100 and pass each batch to `ActiveAccounts`, until the page is full and one more active match is found.
  The cursor is the last handle returned, so neither it nor `Link` reveals a suspended account.
- Call `ActiveAccounts` even when nothing matches, because it checks write access.
- Return no totals and no count of hidden entries.

### Assignment

- The body names one exact handle.
  A prefix never selects anyone, even if only one handle matches.
- Look up the handle among the repository's listings, then call `ActiveAccounts`.
  An unknown, unlisted or suspended person gives the same 422 response.
  Refuse the opener's own account with 422.
- In one transaction, lock the pull request and the listing in the authorized repository, recheck the handle, account ID, unexpired consent and open state, and insert the assignment.
- Assignments belong to the pull request and stay when it gets a new version.
  Withdrawing a listing or suspending the account blocks new assignments and leaves existing ones.
- Only repository writers see the handles of assignees.
  The page doesn't show account state.
- An assignment grants no access and is never sent to storage as evidence.
  The assignee needs their own access to open the request, and storage decides [approval eligibility](https://github.com/KimNorgaard/margit/issues/39) and counts accounts itself.

### Data

| Table in `margit_collaboration` | Primary key | Other columns |
|---|---|---|
| `reviewer_listings` | `repository_id`, `account_id` | Acting subject, `expires_at` |
| `reviewer_assignments` | `repository_id`, `pull_request_id`, `account_id` | Assigner's account ID and acting subject, `created_at` |

[ADR 0077](0077-storage-accounts.md) requires the acting subject.
Store no email, name, access result or account state, and do not log search terms.
Read handles from the profile, so a rename keeps the assignment.

### Failures

Pass on 401 for a rejected or suspended credential, 403 for a caller authorization denial, 429 from storage and 404 from `GetRepo`.
Return 503 for any other storage failure or an unavailable database.
A 404 from the caller API or `ActiveAccounts` is such a failure, because an older pod lacks the route.
Never return unfiltered results.

## Alternatives

- Searching all profiles lets any user with one repository list everyone.
- Suggesting people from Git history or the WAL exposes identities without consent, and commit emails do not identify accounts.
- A route that checks another account's repository access needs stored grants.
  The built-in authorizer has none, so this waits for [OpenFGA #31](https://github.com/KimNorgaard/margit/issues/31).
- Letting readers search would open the listings of a public repository to every signed-in user.

## Consequences

- A repository has no candidates until people list themselves.
  Someone with a default handle is hard to recognize, because the forge stores no other name.
- A person who loses write access cannot withdraw through the API.
  The operator can remove their listing and assignments on request.
  An assigner can therefore pick someone who cannot open the request.
- The forge can check whether a known account ID is active only with an authorized writer token.
  A compromised forge with such a token can check arbitrary IDs.
- [Browser sessions](0075-browser-sessions.md) carry only read tokens, so these routes serve API clients first.
  A browser picker waits for the decision on delegated writes that ADR 0076 calls for.
- The storage route and both tables are additive, and no bucket format changes.
  Upgrade all storage pods before enabling the forge routes.
- A database restore can bring back a withdrawn listing.
  Delete all listings before reopening the forge after a restore, and let people list themselves again.
- Update the architecture, recovery guide, Specs 9 and 13, OpenAPI and the Go client.
- Test pagination across suspended accounts, handles that share a prefix, `_` in a query, and equal responses for unknown, unlisted and suspended people.
  Test callers with read access only, service accounts, a public repository and a foreign pull request ID.
  Cover expired consent after losing access, a missing forge credential and replay after repository replacement.
  Race withdrawal and close against assignment, and lose a commit reply.
  Change a handle in the database and check that the assignment stays.
  Assign and approve through two logins of one account, and expect one assignment and one counted reviewer.
