# 13. Storage API

- Status: draft
- Updated: 2027-01-02

## Abstract

This document specifies the Storage API, the HTTP interface through which clients manage organizations and repositories on a margit storage pod.
It defines the paths, the JSON encoding, errors, pagination, and the authorization check that every route passes before it does anything.
The CLI and the forge use only this interface, so its shape is their contract.
It also defines the seven routes through which the forge starts, uses and ends browser sessions.

## 1. Introduction

Git over HTTP moves objects and refs ([Spec 8, Git over HTTP](08-git-http.md)).
Everything else a client wants from storage, such as creating a repository or making it public, goes through the Storage API.
The API runs in the same pod and on the same listener as Git over HTTP, uses the same access tokens, and makes the same authorization decisions ([Spec 9, Authentication and authorization](09-auth.md)).

Most of the security bugs we found in other Git servers' APIs follow one pattern.
A route forgot the check that its sibling had.
So the API has one authorization path, every route declares what it checks, and no route runs code before the check.

This version covers the caller's identity, active accounts, account suspension, signer keys, organizations, repositories, ref policies, refs, trees, files, history, compare, tags, registrations, approvals and their withdrawals, check results, Gitea commit statuses, merges, their cancellations and the receipts of both, merge tickets, moved versions, automatic versions, the write-ahead log, the audit log, tokens, verify, usage and browser sessions.
Section 17 defines the digest that storage computes for a review request, and section 18 lists what later revisions add.
The design follows [ADR 0033](../adr/0033-storage-api-foundation.md) and [ADR 0038](../adr/0038-storage-api-openapi.md).
The OpenAPI 3.1 document `pkg/api/storageapi/v1/openapi.json` describes the routes under `/-/api/v1/` and `/api/v1/` and the schema of each body.
This spec gives the rules a schema can't express, such as the order of the checks and what a response may reveal.

## 2. Requirements language

The key words "MUST", "MUST NOT", "SHOULD", "SHOULD NOT" and "MAY" in this document are to be interpreted as described in BCP 14 (RFC 2119, RFC 8174) when, and only when, they appear in all capitals.

## 3. Conventions

Paths start with `/-/api/v1/`, except for the Gitea routes under `/api/v1/` (section 4.10) and the session routes of section 14.
Sections 3 and 4 apply to session routes only where section 14 says so.
No organization name starts with `-`, and `api` is reserved ([Spec 6, Names and repository creation](06-names.md)).
The `v1` segment names the API version.
Until margit `v0.1.0`, any release MAY change the API without changing the segment.

### 3.1. Encoding

Request and response bodies are JSON objects with `snake_case` fields, each described by a schema in `openapi.json`.
The Gitea status list is a JSON array (section 4.10).
A server MUST emit every field a schema marks required, including empty strings and empty lists, so a client never has to tell an absent list from an empty one.
Integers are JSON numbers.
Counts and sizes stay below 2^53 in practice, so a JavaScript client reads them exactly.
A commit's `time` is the exception, because git stores any 64-bit value there, and a client that needs exact values beyond 2^53 parses the number itself.
A time is RFC 3339 in UTC, ending in `Z`, with trailing zeros of the fraction left out, or `null` where the time may be unset.
These schemas are separate from the bucket formats in `margit.v1` ([Spec 4, Data formats](04-formats.md)), so a change to either never changes the other.
A visibility is the string `public` or `private`, and a default branch is the full ref name as a string, such as `refs/heads/main`.

A request with a body MUST carry `Content-Type: application/json`, parameters allowed.
A server MUST refuse any other content type with 415, and a body over 64 KiB with 413.
While it reads a body, a server MUST answer 408 and close the connection when 60 seconds pass without any body bytes arriving, so a client that sends headers and stops doesn't hold its connection.
When it answers a request without reading its whole body, such as a refused request, a server MUST NOT wait for more of the body, and closes the connection after the response unless the rest had already arrived, for the same reason.
It MUST refuse with 400 malformed JSON, a body that isn't an object, an unknown or repeated field, and data after the object.
Field names match exactly, so `defaultBranch` and `Name` are unknown fields.
Refusing unknown fields means a misspelled field fails loudly instead of doing nothing.
The JSON content type also keeps HTML forms out, because a browser can't send it across origins without a preflight that the API never answers.

### 3.2. Errors

Every error response has this body:

```json
{"message": "...", "request_id": "01JF..."}
```

`request_id` is the ULID the server assigned to the request and returned in `X-Request-Id` ([Spec 11, Audit log](11-audit-log.md)).
A server MUST NOT copy a client's `X-Request-Id` into it.
Where a client has to tell apart two errors with the same status, the body also has a `code`, a fixed string.
The only codes are `invalid_reviewer_client` (sections 4.2 and 14.2), `invalid_forge_client` and `not_registered` (section 4.5), `registration_refused`, `registration_mismatch`, `registration_conflict`, `manifest_too_large` (sections 4.5.1, 4.5.3, 4.6, 4.7, 4.9.1 and 6.3) and `outcome_unknown` (sections 4.5.1, 4.5.3, 4.9.1 and 4.10.1), `source_seq_ahead` and `superseded` (section 4.5.3), `decision_refused`, `decision_conflict` and `operation_reused` (section 4.6), `merge_refused` (sections 4.7 and 4.7.2), `merge_conflict` (section 4.7), `receipt_not_found` (section 4.7.1), `check_refused`, `check_conflict` and `check_busy` (section 4.9.1), `list_changed` (section 4.9.2), and `write_denied` (sections 14.1, 14.2 and 14.3), and every other error leaves the field out.
A 409 from the routes of section 4.3 also has `account`, the current state of the account.
A failed check of a name or value in a body is 422.
A 500 response carries no detail, and the server logs the cause with the request ID.

### 3.3. Headers

A server MUST set `X-Content-Type-Options: nosniff`, `Cache-Control: no-store` and `Content-Security-Policy: sandbox` on every API response, including errors.
A browser that opens a response directly then runs no script from it.
A server MUST NOT send `Access-Control-*` headers and MUST NOT reflect `Origin`.
A 401 response carries `WWW-Authenticate: Bearer realm="margit"`, except from the two routes that read merge receipts, the one that issues merge tickets and the two for moved and automatic versions, which refuse every Bearer token and have a challenge of their own (section 4.7.1).

### 3.4. Pagination

Except for Gitea statuses (section 4.10), a list takes `limit`, from 1 to 100 with a default of 30, and an opaque `cursor`.
Any other `limit` is 422.
A query string that doesn't parse as `application/x-www-form-urlencoded`, including one with `;` separators, is 400 on every route.
A server checks this before the credentials, except on the routes of section 4.7.1, which check it after them.
A page can hold fewer items than `limit` even when more follow, because some lists also bound a page's size in bytes.
When more items follow, the response carries a `Link` header with `rel="next"` and a path-absolute URI for the next page.
A client MUST follow that URI and MUST NOT build a cursor itself.
The cursor of a list of check results ends with the next commit to the repository (section 4.9.2).
Cursor pages have no page numbers or totals, because counting the items would mean reading all of them.

## 4. Authorization

Every request passes these steps, in this order, before the route does anything.
The cancellation of a merge, the reads of merge receipts, the request for a merge ticket, the question about moved versions and the registration of an automatic version have no caller, and sections 4.5.2, 4.5.3 and 4.7 say what replaces steps 2 to 4 for them.

1. Match the route, and check the organization and repository names in the path with the rules of [Spec 6, Names and repository creation](06-names.md).
   An unknown path, method or version, a path that isn't in clean form (with `//`, `.` or `..` segments, or a trailing `/`), or an invalid name, is 404.
   A server MUST NOT redirect such a path, because a redirect would answer before the check.
1. Authenticate the request ([Spec 9, Authentication and authorization](09-auth.md)).
   A credential that fails verification is 401.
   A route that needs a signed-in caller answers an anonymous request with 401 here, before step 3, so the answer doesn't depend on whether the repository exists or is public.
1. For a repository route, read the name claim and the manifest, and check the manifest against the signed log ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 2.1), to learn the visibility.
   A repository whose claim or manifest can't be read, or whose manifest the check refuses, is checked as private.
1. Check the route's action on its target.
   An error from the check is 500.
   A denial is 401 for an anonymous caller and 403 for any other.
   If the check allows and step 3 found no claim, the answer is 404, and if step 3 failed in another way, it is 500.
1. Read and check the body, then act.

Step 3 comes before step 4 so a public repository can be read without credentials.
Step 4 comes before any 404, so a caller who may not read a name gets the same answer whether or not the repository exists.
The body is read last, so a caller without access learns nothing from how its body would have been judged.

Each route checks one of three targets ([Spec 9, Authentication and authorization](09-auth.md), section 8.2).

| Target | Used by |
| --- | --- |
| The host | Caller identity, Gitea version probe, account suspension, signer keys, organization create and get, audit log, tokens, verify, usage |
| The organization in the path | Repository create |
| The repository in the path | Repository get and update, ref policy, active accounts, registrations, approvals and withdrawals, check results, Gitea status reports and lists, merges, refs, browse, write-ahead log |

The two repository lists check `Read` on each item instead (sections 6.1 and 6.2).
The cancellation of a merge, the reads of merge receipts, the request for a merge ticket, the question about moved versions and the registration of an automatic version have no action, because there is no principal to check it for.

### 4.1. Caller identity

An access token names a subject and no account, and only storage can read the account directory ([Spec 3, Bucket layout](03-bucket-layout.md), section 4.4).
A client that needs to know whose token it holds, such as the CLI or the forge, asks storage ([ADR 0081](../adr/0081-caller-identity.md)).

| Method and path | Action | Success |
| --- | --- | --- |
| `GET /-/api/v1/caller` | Signed in, `ReadSelf` on the host | 200 and a `Caller` |

`Caller` has the fields `kind`, `subject` and `account_id`.
`subject` is the verified subject of the credential, unchanged, and `kind` follows from its form ([Spec 9, Authentication and authorization](09-auth.md), section 3).
`account_id` is the ID of the account bound to a human in the current confirmed directory, or null.
The built-in authorizer allows `ReadSelf` for every signed-in caller, so a token without scopes gets an answer too.

| Caller | Answer |
| --- | --- |
| Human with a bound account | 200, `human` and the account ID |
| Human without a binding, or any human when accounts are disabled | 200, `human` and null |
| Service account | 200, `service` and null |
| Anonymous | 401 |
| Expired, revoked or otherwise invalid credential | 401 |
| Caller whom the authorizer denies | 403 |
| Allowed caller who sends a body that section 3.1 refuses | 400, 408, 413 or 415 |
| Human whose account lookup finds no free slot | 429 |
| Verified subject of any other form | 500 |

Accounts are off unless the operator turns them on ([Spec 9, Authentication and authorization](09-auth.md), section 7.8).

- A server MUST take the caller from the credential alone and ignore any subject, account ID or name in the query or a header, because a route that accepted one would let a caller look up other users.
  The route needs no body and defines no body fields.
  A body follows section 3.1 all the same, so one that names a subject or an account ID has an unknown field and is 400.
- A server MUST NOT return the caller's groups, scopes, token ID or claims, or anything about another account.
- A server MUST answer 500, and not a null `account_id`, when it can't read the directory, verify it or confirm it in the recovery archive.
  A client would otherwise take an outage for a person without an account.
- A server MUST NOT create an account or a binding for this request.
- A server MUST NOT read the directory for a service account, which never has an account.
- A server MUST bound the account lookups that run at once, because each one can read 8 MiB.
  margit runs 4 per pod.
  A request that gets no slot within 30 seconds is 429 with `Retry-After: 10` on a closed connection.
- A server MUST NOT set a time limit of its own on a whole account lookup, because a pod that has confirmed no generation yet replays the complete history of the directory, and a replay that is cut off keeps nothing.
  With a limit shorter than the replay, every lookup on that pod would fail, however often the client tried again.
  A lookup ends when it has an answer, when a store request fails, or when the client goes away.

The same happens when the client gives up before the replay is done.
So a server with accounts enabled starts the replay itself when it starts, apart from any request, because a client can't be relied on to wait for it ([Spec 9, Authentication and authorization](09-auth.md), section 7.8).

A binding made after a response changes the next one, so a client asks again for each action that depends on the account.
A client MUST NOT treat a `kind` it doesn't know as a human, because later versions can add kinds.
A pod that runs an older version answers 404, so an operator upgrades every pod before turning on a client that needs the route.

### 4.2. Active accounts

The forge lets a writer find reviewers who have agreed to be listed, and it must not offer someone whose account is suspended ([ADR 0084](../adr/0084-reviewer-search-and-assignment.md)).
Only storage knows who is suspended.
So the forge sends the account IDs it already has, and storage returns the active ones.

| Method and path | Action | Success |
| --- | --- | --- |
| `POST /-/api/v1/repos/{org}/{repo}/active-accounts` | Signed in, `Write` on the repository | 200 and an `ActiveAccounts` |

The request carries two credentials.
`Authorization` holds the access token of the person the forge acts for, as a Bearer token.
`Margit-Reviewer-Client` holds a secret that only the forge has, 32 random bytes as 43 characters of unpadded base64url.
The secret is separate from the one for the session routes (section 14), has the same form, and rotates in the same way, with two accepted at once.

`ActiveAccountsRequest` has `account_ids`, a list of 0 to 100 account IDs.
An absent or null list, more than 100 IDs, an ID that isn't a ULID and a repeated ID are 422.
`ActiveAccounts` has `repository_id`, the ID of the repository whose write access was checked, and `account_ids`, the active ones in the order of the request.
The client compares `repository_id` with the repository it means to act on, because a name could lead to another repository by then.
An empty list checks the caller and reads no account state.
The forge sends one before it opens, refreshes, describes or closes a pull request or records a comment ([Spec 14, Forge API](14-forge-api.md), section 4).

After the steps 1 to 4 of section 4, and before it reads the body, the server checks these in order.

1. The access token came as a Bearer token.
   A server MUST refuse Basic credentials on this route with 401, because a browser can attach them to a request by itself.
1. The client secret is valid.
   A server MUST refuse a request that doesn't have exactly one `Margit-Reviewer-Client` header with an accepted secret with 403 and the code `invalid_reviewer_client`.
   The code separates a wrong setting, which only the operator can repair, from a person without access.
1. The caller is a human with an account, looked up as in section 4.1.
   A server MUST answer 403 for a service account and for a human without an account.

- A server without a client secret MUST refuse every request as if the secret were wrong, so the route stays closed until an operator opens it.
- A server MUST leave out unknown and suspended accounts alike and give no reason, because the difference would tell the client which IDs exist.
- A server MUST NOT return an account ID that the request doesn't name.
- A server MUST answer 500, and not a shorter list, when it has no account directory or can't decide from it.
  The state comes from the pod's shared copy of the directory, under the rules of [Spec 9, Authentication and authorization](09-auth.md), section 6.4.
- A server MUST NOT write either credential to a log or a response.
- A client MUST NOT send the client secret over plain HTTP or follow a redirect from this route, because the request carries two credentials.

The route takes no subject, handle or search term, and it doesn't say what the accounts may access.
A caller lookup that gets no slot is 429, as in section 4.1.
A pod that runs an older version answers 404, so an operator upgrades every pod before turning on the forge routes that need this one.
The operator opens the route with a client secret on a server that has accounts on ([Spec 9, Authentication and authorization](09-auth.md), section 7.8).
Section 14.2 has the same question for a person who has a browser session and no access token.

### 4.3. Account suspension

Someone who leaves, or whose laptop is stolen, has to lose access on every pod, whatever the identity provider still says about them ([ADR 0083](../adr/0083-account-suspension.md)).
A host admin suspends the person's account, and pods that check credentials against accounts refuse every credential of that person within 10 seconds ([Spec 9, Authentication and authorization](09-auth.md), section 6.4).
Reactivating the account lets the person sign in again, but the old credentials stay refused.
Service-account tokens that the person issued or knows keep working, so an administrator revokes those separately (section 11).

| Method and path | Action | Success |
| --- | --- | --- |
| `POST /-/api/v1/accounts/suspend` | Signed in, `HostAdmin` on the host | 200 and an `AccountStatus` |
| `POST /-/api/v1/accounts/reactivate` | Signed in, `HostAdmin` on the host | 200 and an `AccountStatus` |

`SuspendAccountRequest` has `subject`, the exact subject of the person's access tokens, `oidc-<issuer key>:<sub>`.
`ReactivateAccountRequest` has `subject` and `suspension_event_id`, the event ID of the suspension to lift.
The subject is in the body and not in the path, because an identity provider may put any character in a `sub`.

`AccountStatus` is the confirmed state of the account.

| Field | Content |
| --- | --- |
| `account_id` | The account's ULID |
| `suspended` | Whether the account is suspended |
| `not_before` | The cutoff before which the account's credentials are refused, or null before the first reactivation |
| `event_id` | The ID of the audit event of the last suspension or reactivation, or empty for an account that was never suspended |

[Spec 3, Bucket layout](03-bucket-layout.md), section 4.4, defines the write behind both routes and the checks it repeats on every attempt.
The server answers with its outcome.

| Outcome | Answer |
| --- | --- |
| The account was suspended or reactivated | 200 |
| The account to suspend is already suspended | 200 with the event ID of the existing suspension, and nothing is written |
| The writer refuses the administrator's credential | 401 |
| The account to reactivate is the administrator's own | 403 |
| The subject has no account | 404 |
| The suspension to lift is not in effect, or no longer is | 409 with the confirmed current state |
| Another administrator reactivated the account while the suspension ran | 409 with the confirmed current state |
| No slot for the change comes free in time | 429, and this request changed nothing |
| Accounts are off on the server | 501 |
| The server can't establish the outcome | 503 |
| Any other failure, after which this request changed nothing | 500 |

A 409 has an `AccountConflict` as its body, which is the error body of section 3.2 with the `AccountStatus` in `account`.
The event ID is therefore at `account.event_id` on a 409 and at `event_id` on a 200.
A 409 confirms the current state and leaves open whether this request changed it earlier.

- A server MUST record the caller's subject and token ID and the request ID in the signed intent of the change, so the audit log names the administrator who made it.
- A server MUST refuse with 422 a `subject` that isn't the full subject of a human, because a bare `sub` can name different people at two issuers.
- A server MUST refuse with 422 a reactivation whose `suspension_event_id` isn't a ULID.
  A reactivation that named no suspension could arrive late and lift a newer one.
- A server MUST answer 401 when the writer refuses the administrator's credential, as it does for any suspended or outdated credential.
- A server MUST answer 403 when administrators ask to reactivate their own account.
- A server MUST put the confirmed current state of the account and its event ID in the 409, so an administrator decides from the state the account is in now.
- A server MUST NOT say in a 409 that the request changed nothing, because its change can commit and lose its reply before another change supersedes it.
- A server MUST answer 503 when it can't establish whether the change took effect or still can, even if the writer has refused the administrator's credential since.
  A 401 or a 500 would tell the administrator that nothing changed.
- A server MUST bound the suspensions and reactivations that run at once, because each attempt can read 8 MiB and an administrator may send many requests together.
  margit runs 2 per pod, counting both routes.
  A request that gets no slot within 30 seconds is 429 with `Retry-After: 10` on a closed connection, and this request changed nothing.
- A server MUST NOT let account lookups (section 4.1) take the slots of these changes, because a lookup can hold its slot for as long as a replay takes, and a suspension can't wait for that.

A 503 doesn't say that a write was sent.
The server can fail before the write, and then fail to read the directory that would settle the outcome.
Its message is `the server could not establish the outcome, so check the account's current state and event ID`.
If a proxy changes the status to 429 and leaves that message intact, the outcome is still unknown.
Storage's own 429 says `too many account changes on this server, try again later` and comes before any write.

After a 503, sending a reactivation again is safe, because it names the one suspension it lifts.
The second request can be 409 whether or not the first one took effect, and the account in it can be active or suspended.
If the first one landed and another administrator suspended the account again, the 409 shows that newer suspension.
A client MUST take the state of the account from `suspended` and `event_id` in the answer, and MUST NOT treat a 409 as proof that the account is active.
An administrator who finds a newer suspension decides whether to lift it, and names its event ID in a new request.
Sending a suspension again also suspends an account that another administrator reactivated in the meantime.
Only a 200 says that the account was suspended when the server confirmed its state.
A 409 can report a reactivation that overtook the second request, and the account is then active.

margit spends at most 30 seconds on a change once it has a slot.
A pod that has confirmed no generation yet may need longer to replay the directory's history, and then answers 500 without a change.
A pod that runs an older version answers 404, as for a subject without an account, so an operator upgrades every pod before anyone relies on these routes.

The operator turns the routes on together with accounts ([Spec 9, Authentication and authorization](09-auth.md), section 7.8), and they work in every provisioning mode.
With accounts off, both routes answer an administrator's valid request with 501.
A server whose account settings don't match its OIDC settings answers 500 and changes nothing, because accounts are on but it can't tell which directory is right.

### 4.4. Forge client credential

Some review operations are only for the forge, such as registering a pull request that it created ([ADR 0087](../adr/0087-review-storage.md#operations)).
The forge proves itself with a credential in the `Margit-Forge-Client` header, because `Authorization` holds the token of the person it acts for.
Only the routes of sections 4.5 and 4.7 and the two of section 14.3 take it so far.

The header's value is the client ID, a colon and the client's secret, 32 random bytes as 43 characters of unpadded base64url.
The server holds only digests of the secret, two while it rotates, and a list of repository IDs for each client.
[Spec 12, Operations](12-operations.md), section 7, specifies the file they come from.

- A server MUST accept the credential only if the request has exactly one `Margit-Forge-Client` header, the client is configured, and the SHA-384 digest of the secret's 32 bytes is one of that client's digests.
- A server MUST refuse a valid credential for a repository whose ID isn't in the client's list.
  The server compares the repository ID and never the name, because a name can lead to another repository later.
- A server without a client file MUST refuse every forge credential.
- A server MUST NOT take the forge credential for an access token, on this API or for Git.
  It says nothing about a person, so it gives no access through Git and can't replace a person's token where an operation needs one.
  Without a person's token, it only lets a forge cancel its own merges, read their receipts and ask for merge tickets (section 4.7), and with a further permission ask about moved versions and register automatic ones (sections 4.5.2 and 4.5.3).

### 4.5. Registrations

An approval counts only for a pull request version that storage registered itself ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4).
After a lost reply only storage can say whether it registered the version.
For an automatic version the forge repeats the request as in section 4.5.3.
For a person's version it asks for the registration by its exact IDs and continues only if every value is the one it sent ([ADR 0087](../adr/0087-review-storage.md#operations)).

| Method and path | Action | Success |
| --- | --- | --- |
| `GET /-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/versions/{version_id}` | Signed in, `Read` on the repository | 200 and a `Registration` |

The request carries two credentials.
`Authorization` holds the access token of the person the forge acts for, as a Bearer token, and `Margit-Forge-Client` holds the forge's own credential (section 4.4).
The person needs no account, because reading a registration records nobody.
The query has `repository_id` and `marker`, the review marker under which the forge sent the registration.
The IDs are part of the request because a name can lead to another repository, and the marker because a restore can undo a registration.

After the steps 1 to 4 of section 4, the server checks these in order.

1. The access token came as a Bearer token.
   A server MUST refuse Basic credentials on the registration routes with 401, as on the active accounts route.
1. The forge credential is valid for the repository in the path.
   A server MUST refuse any other request with 403 and the code `invalid_forge_client`, whether the credential is wrong or its client may not act on the repository.
1. A body, if there is one, passes section 3.1.
   The route needs none and defines no body fields, so any field is unknown and is 400.
1. `repository_id` and `marker` are each given exactly once, and the repository, pull request and version IDs are ULIDs.
   Anything else is 422.
1. The repository has the ID in `repository_id` and takes review requests with that marker.

- A server MUST answer from the manifest that it read in step 3 of section 4, and not from a newer one.
  The repository can turn private during the request, and a caller who may read only public repositories would otherwise get a registration made after that.
- A server MUST answer 409 unless `repository_id` is the ID of the repository, `marker` is both the one the server holds and the one in `review`, and `through_seq` equals `seq` ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.1).
  A repository where review was never enabled has no marker, so every request for it is 409.
- A server MUST answer 404 with the code `not_registered` only when it has read a complete index that doesn't hold the version under that pull request.
  A missing repository and a pod of an older version are 404 without the code, so the forge can tell them apart from an answer about the registration.
  An index that holds the version but not its pull request is damaged, because no commit writes a version before its pull request, so the answer is 500.
- A server MUST answer 500, and not 404, when it can't read or verify the manifest or a node of the index.
- A server MUST NOT write either credential of a registration request to a log or a response.
- A client MUST NOT take `not_registered` as proof that a registration failed, because a compare-and-swap whose outcome is unknown can land after the read.
- A client MUST NOT send the forge credential over plain HTTP or follow a redirect from a registration route.

`Registration` has these fields.

| Field | Content |
| --- | --- |
| `repository_id`, `marker`, `pull_request_id`, `version_id` | The values of the request |
| `opener_account_id`, `opener_subject` | Who registered the pull request |
| `source_ref`, `source_ref_raw`, `target_ref`, `target_ref_raw` | The full names of both branches, as `name` and `name_raw` of a ref (section 7) |
| `first_version_id` | The version registered with the pull request |
| `author_account_id`, `author_subject` | Who registered this version. Both are empty for an automatic version |
| `automatic` | True for an automatic version, and left out for every other |
| `source_oid`, `target_oid`, `merge_base` | Both tips and their merge base |

A client compares the raw names, because two names can have the same text.
The answer says nothing about whether the branches are still at those commits.

An automatic version is one that a forge registered by itself, without a person ([Spec 4, Data formats](04-formats.md), section 3.5.15).
Nobody is its author, and an account in the answer would name a person who asked for nothing.
The two empty fields also protect clients that don't know `automatic`, because they refuse a registration without an author.

- A server MUST set `automatic` to true and leave both author fields empty for an automatic version, and MUST NOT set `automatic` for a version that a person registered.
- In a `Registration` a server MUST NOT return the client ID of an automatic version, its previous version or the `seq` of its source move.
  The caller may read the repository, but which forge acts on it is the operator's business.
- A client MUST refuse a registration with `automatic` true that has an author or is the first version of its pull request, and one without `automatic` that has no author.
- A client MUST refuse a registration in which an author field is missing or isn't a string, or in which `automatic` is present and isn't a boolean, null included, because it would otherwise take a damaged answer for one that states the kind of the version.

A client compares `automatic` with the value it expects, like every other value.
An automatic version where the client expects a person's is well formed, so it is a registration with other values and not a malformed answer.

A client reads a missing `automatic` as false, so the answer of a server from before automatic versions means what it always did.
Release `v0.1.0-rc.2` reads automatic versions but can't register one.

#### 4.5.1. Registering

Independent review rests on who opened a pull request and which commits each version compares.
The forge knows both, but a forge that is compromised or has a fault could say anything, so storage takes the person from their own credential and checks the commits itself ([ADR 0087](../adr/0087-review-storage.md#operations)).
The forge chooses the IDs and records them before it sends the request, so that it can ask for them after a lost reply.

| Method and path | Action | Success |
| --- | --- | --- |
| `POST /-/api/v1/repos/{org}/{repo}/review/pull-requests` | Signed in, `Write` on the repository | 200 and a `Registration` |
| `POST /-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/versions` | Signed in, `Write` on the repository | 200 and a `Registration` |

The first route registers a pull request with its first version, and the second a later version.
Both carry the two credentials of section 4.5.
The person needs an account, because the registration records who they are.

| Field | Request | Content |
| --- | --- | --- |
| `repository_id`, `marker` | Both | As in the query of section 4.5 |
| `pull_request_id` | First version | The new pull request's ULID. The second route has it in the path |
| `version_id` | Both | The new version's ULID |
| `source_ref_raw`, `target_ref_raw` | First version | The full names of two different branches, at most 1,000 bytes each, in standard base64 |
| `source_oid`, `target_oid` | Both | The commits that the branches are at |
| `merge_base` | Both | The merge base of the two commits, as compare returns it (section 8.6) |

Every field is required.
The raw name is the only one, because a branch name need not be UTF-8.

After the steps 1 to 4 of section 4, the server checks these in order.

1. The access token came as a Bearer token, and the forge credential is valid for the repository, as in section 4.5.
1. Authentication found a human account for the caller.
   A server MUST answer 403 to a registration by a service account or by a person without an account, and MUST NOT look the account up in another way.
   A second lookup could find an account that the check of the credential never saw.
1. The body passes section 3.1, and every value has its form.
   A malformed value is 422.
1. The registration passes the checks of [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.

The request has no field for the opener or the author, so one that names a person has an unknown field and is 400.
The same holds for `automatic`, because a person can't register an automatic version.

A commit can lose its compare-and-swap to another write and be tried again, and Git can run for most of a minute.
The caller's token can be revoked, their account suspended or their access removed in that time.

- In every attempt, and also when the registration exists already, a server MUST repeat steps 2 to 4 of section 4 where [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.2, requires a check of the caller.
  It reads the visibility from the manifest as it is then, because a decision made for a public repository doesn't hold for one that has turned private.
- A server MUST answer a check that fails during a registration with the status that section 4 gives it, and with 403 if the credential now belongs to another account, subject or token.
  It MUST NOT report the failure as a conflict or an unknown outcome, because sending the request again doesn't restore access.
- A server MUST take a read slot for the Git commands of a registration, as for a browse request (section 8.7).
  A request that gets no slot in time is 429 with `Retry-After: 10` on a closed connection.
  A registration that exists needs no Git, so its answer needs no slot.

The server answers with the outcome.

| Outcome | Status | Code |
| --- | --- | --- |
| The version is registered with the values of the request, by this request or an earlier one | 200 | |
| The later version's pull request isn't registered | 404 | `not_registered` |
| The repository has another ID, or takes no review request with this marker | 409 | `registration_refused` |
| A branch is at another commit, the merge base is another one, or the version is over a limit | 409 | `registration_refused` |
| The pull request or version ID is registered with another value, the person included, or the version ID belongs to an automatic version | 409 | `registration_mismatch` |
| Other writes won every attempt | 409 | `registration_conflict` |
| The manifest has no room ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.3) | 409 | `manifest_too_large` |
| The compare-and-swap was sent and its outcome is unknown | 503 | `outcome_unknown` |
| A time limit ended the request before a compare-and-swap was sent | 503 | |
| The manifest or the index can't be read or verified | 500 | |

A 200 doesn't say which request made the registration, because after a lost reply nobody needs to know.
A 409 with one of the codes in the table, or a 404 with `not_registered`, proves that this request registered nothing.
It proves nothing about another request for the same IDs that is still running ([ADR 0102](../adr/0102-registration-manifest-cap.md#refusal-and-unknown-outcome)).

- A server MUST answer `outcome_unknown` whenever it has sent a compare-and-swap and can't tell whether it landed, whatever made the read-back fail.
- A client MUST NOT take any other answer, or none, as proof that its request registered nothing.
  This includes a 409 without a code or with one that isn't in the table.
  A proxy can replace the answer to a registration that committed, and the status alone doesn't show who sent it.
- After such an answer, a client MUST keep the registration pending until it gets the registration by its IDs, or until the same request, sent again, returns it.
  Only the same login can send it again, because the account and the subject are among the values.

Section 14.3 has the same two operations for a person who has a browser session and no token that can write.

#### 4.5.2. Moved versions

A forge can register a version by itself after the source branch of a pull request has moved ([ADR 0112](../adr/0112-automatic-pull-request-versions.md)).
To find such a move it asks storage, because equal tips don't show that a branch stayed where it was.
The forge polls without a signed-in person, so this route has no caller.
It has a check of its own instead, because a forge that may act on a repository for people doesn't need to see how its branches move when nobody asks.

| Method and path | Action | Success |
| --- | --- | --- |
| `POST /-/api/v1/repos/{org}/{repo}/review/moved-versions` | The forge credential of section 4.4 alone, and the permission for automatic versions | 200 and a `MovedVersions` |

The permission belongs to a client and a repository ID.
The operator grants it through `automatic_versions` in [the forge client file](12-operations.md#7-the-forge-client-file).

The body is a `MovedVersionsRequest`, and all its fields are required.

| Field | Content |
| --- | --- |
| `repository_id` | The ID of the repository that the forge means |
| `marker` | The review marker that the forge expects the repository to have |
| `versions` | 1 to 100 objects, each with the `pull_request_id` and the `version_id` of a registered version |

`MovedVersions` has the same three fields.
Its `versions` has one object for each version in the request, in the same order, also if the request repeats one.

| Field | Content |
| --- | --- |
| `pull_request_id`, `version_id` | The IDs from the request |
| `source_moved`, `target_moved` | Whether the branch was updated or deleted after the version was registered, also if it is back at the same commit |
| `source_seq`, `target_seq` | The `seq` of the last update or deletion of the branch, or the one at which review was enabled if there has been none since, and never below 2 |

[Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.4, says how a server finds these values and when it has to refuse the request.
That section also lists what the answer must not hold, such as a ref name or a commit ID.
The request writes nothing, so a forge that loses the answer asks again.

- A server MUST check the credentials of this route as for a cancellation (section 4.7), with the same statuses, before it reads the manifest or the body.
- A server MUST answer a client without the permission for this repository ID as it answers for a missing repository, and before it reads the manifest or the body.
  A client could otherwise find out which repositories exist, or that one can't be read.
- A server without a source for the permission MUST refuse every client.
- A server MUST send exactly one challenge with a 401 from this route, the `Margit-Forge-Client` challenge of section 4.7.1, and no Bearer challenge.
- A server MUST read and verify the manifest once, after these checks and before it reads the body, and answer the whole request from it.
- A server MUST bound the time of that read and that of the reads of the index.
  margit gives each of them 30 seconds, and answers 500 when the first runs out and 503 when the second does, as for a receipt.
- A server MUST refuse a request with no version or with more than 100.
  Each version can need reads of its own from the index, and one request for many could run out of time on a slow object store.
- A server MUST answer a body with 400 and the same fixed message if it is malformed, isn't an object, has an unknown or repeated field, or has a value of the wrong type other than null.
  The text of a JSON decoder can repeat what the body holds.
- A server MUST take null for a field, or for an object in `versions`, as a missing value and answer 422.
  The 400 is for a body that can't be decoded ([ADR 0112](../adr/0112-automatic-pull-request-versions.md#storage-routes)), and null decodes to an empty value, which then fails the check of its field.
  A body that is only null is 400, because it isn't an object.
- An error or a log line about these requests MUST NOT hold the client ID or a value of the request, except the repository ID.
- A client MUST NOT send an `Authorization` header to this route, not even after a 401 with another challenge.
  The token would be that of a person who asked for nothing, and the server would refuse the request.
- A client MUST NOT send the forge credential over plain HTTP or follow a redirect from this route.
- A client MUST refuse the whole answer unless it names the repository ID and the marker of the request and has exactly the requested versions in their order.
  The forge could otherwise ask for a new version of the wrong pull request.
- A client MUST refuse the whole answer if a value of any version is missing, null or of the wrong type, and MUST NOT take it for a branch that hasn't moved.
- A client MUST refuse the whole answer if a `source_seq` or `target_seq` is less than `2`.
  `seq` `1` is always the creation of the repository, which moves no branch and doesn't enable review.
- A client MUST refuse the whole answer if a version that the request repeats has different values in two places.
  The server answers from one manifest, so one of the two is wrong and the client can't tell which.

| Outcome | Status | Code |
| --- | --- | --- |
| The answer for every version | 200 | |
| The body is malformed JSON, isn't an object, has an unknown or repeated field, or has a value of the wrong type other than null | 400 | |
| The repository doesn't exist, isn't in the client's list, or the client has no permission for automatic versions there | 403 | |
| At least one version isn't registered under its pull request | 404 | `not_registered` |
| The repository has another ID, or takes no review request with this marker | 409 | |
| A value is missing or null, an ID isn't a ULID, the marker is empty, or `versions` doesn't have 1 to 100 objects | 422 | |
| The reads of the index take longer than the server's bound | 503 | |
| The manifest or the index can't be read or verified, or the read of the manifest takes longer than the server's bound | 500 | |

A server of an older version answers 404 without the code.

#### 4.5.3. Automatic versions

The forge asks storage to register the source move it observed in section 4.5.2.
Storage chooses the commits from the manifest that the registration replaces ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.5).

| Method and path | Action | Success |
| --- | --- | --- |
| `POST /-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/automatic-versions` | The forge credential alone and the permission of section 4.5.2 | 200 and an `AutomaticVersion` |

`RegisterAutomaticVersionRequest` has five required fields.

| Field | Content |
| --- | --- |
| `repository_id`, `marker` | The repository and review marker of the observation |
| `version_id` | The ULID the forge reserved for the new version |
| `previous_version_id` | The ULID of the version the forge asked about |
| `source_seq` | The sequence number of the source move, at least 2 |

- The server MUST apply the credential, permission, challenge and initial manifest checks of section 4.5.2 before reading the body.
- It MUST apply the rules of section 4.5.2 for malformed bodies, null fields and the omission of request values and client IDs from errors and logs.
- It MUST take the client ID from the credential and the refs from the registered pull request, and decide and commit as in Spec 5, section 3.4.5.
  Storage reads the manifest again after decoding the request.
  That snapshot supplies both the decision and the condition on the write.
- On success it MUST return the five fields of the request, `pull_request_id` from the path and the registered `source_oid`, `target_oid` and `merge_base`.
  This answer lets the forge match the comparison to its pending request.
  A replay returns the same comparison even after a branch moves or disappears.

| Outcome | Status | Code |
| --- | --- | --- |
| The version is registered for this client and request | 200 | |
| The version ID is in use with other values | 409 | `registration_mismatch` |
| The repository or marker differs, a previous registration is missing, a branch is gone, the tips have no merge base or a limit is exceeded | 409 | `registration_refused` |
| The source move is ahead of the one storage sees | 409 | `source_seq_ahead` |
| The source has moved again, the move is no later than the previous version or it already has an automatic version | 409 | `superseded` |
| Another write won the compare-and-swap | 409 | `registration_conflict` |
| The manifest has no room | 409 | `manifest_too_large` |
| An ID isn't a ULID, the marker is empty, the two version IDs are equal or `source_seq` is missing or below 2 | 422 | |
| Storage can't tell whether the write committed | 503 | `outcome_unknown` |

A new registration needs a read slot for Git as in section 4.5.1.
The same 429, 500 and 503 responses apply.
Only `superseded` ends the pending request on a refusal.
After a lost reply the forge repeats the same request, because reading a registration by its IDs needs a person's token.

- A client MUST send only the forge credential over HTTPS, without a person's token or cookies, and MUST NOT follow a redirect or retry the POST on its own.
  The forge claims each send separately ([Spec 14, Forge API](14-forge-api.md), section 5.3).
- A client MUST refuse a success unless it names the pull request in the path, repeats all five request fields and gives valid object IDs for both tips and the merge base.
  A comparison for a different request could otherwise become the current version.
- After sending the request a client MUST treat every failure as an unknown outcome unless it gets a 409 with a complete error body and a code listed for 409 above.
  Only `superseded` is final, because a later attempt can succeed after any other refusal.

### 4.6. Approvals and withdrawals

An approval is worth something only if storage knows who gave it and what that person saw ([ADR 0086](../adr/0086-approval-attestations.md)).
So the reviewer sends it to storage with their own access token, and repeats the comparison they saw.
Storage compares it with its own registration and never fills in a value that is missing.

| Method and path | Action | Success |
| --- | --- | --- |
| `POST /-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/versions/{version_id}/approvals` | Signed in, `Write` on the repository | 200 and a `ReviewReceipt` |
| `POST /-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/versions/{version_id}/withdrawals` | Signed in, `Write` on the repository for the caller's own approval, `Admin` for the approval of someone else | 200 and a `ReviewReceipt` |

Whose approval a withdrawal names is in its body, which the server reads only after step 4 of section 4.

- In step 4 of section 4, a server MUST let a withdrawal pass if the caller has `Write` or `Admin` on the repository, and MUST NOT take that for the permission to withdraw the approval that the body names.
  An authorizer can grant `Admin` without `Write`, and a check of `Write` alone would stop that admin.

Neither route takes the forge credential of section 4.4, and a request that carries it gains nothing from it.

| Field | Request | Content |
| --- | --- | --- |
| `repository_id`, `marker` | Both | As in the query of section 4.5 |
| `operation_id` | Both | A ULID that the client chose for this request |
| `source_ref_raw`, `target_ref_raw` | Approval | The full names of both branches, as in section 4.5.1 |
| `source_oid`, `target_oid`, `merge_base` | Approval | The commits of the comparison that the reviewer saw |
| `latest_withdrawal_seq` | Approval | The `seq` in the receipt of the latest withdrawal of the caller's approval of this version, or `0` to state that there is none |
| `reviewer_account_id` | Withdrawal | The account whose approval is withdrawn, which can be the caller's own |

Every field is required.

After the steps 1 to 4 of section 4, the server checks these in order.

1. Authentication found a human account for the caller.
   A server MUST answer 403 to an approval or a withdrawal by a service account or by a person without an account, and MUST NOT look the account up in another way.
1. The body passes section 3.1, and every value has its form.
   A malformed value is 422.
1. The request passes the checks of [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.5.

- A server MUST refuse with 422 an approval whose `latest_withdrawal_seq` is missing or null, and MUST NOT take it for `0`.
  The client would otherwise state that there is no withdrawal without having looked for one.

An approval has no field for the reviewer, so one that names a person has an unknown field and is 400.
An approval also records when the caller's token was issued, which its ID says.
A token whose ID isn't a ULID can't approve, and the answer is 403.

Git can run for most of a minute, and a commit can lose its compare-and-swap and be tried again, as for a registration.

- In every attempt, and also when a receipt exists already, a server MUST repeat steps 2 to 4 of section 4 where [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.5.2, requires a check of the caller, with `Admin` as the only action for a withdrawal of someone else's approval and `Write` for everything else.
- A server MUST answer a check that fails during an approval or a withdrawal with the status that section 4 gives it, and with 403 if the credential now belongs to another account, subject or token.
  It MUST NOT report that failure as a conflict or an unknown outcome, because sending the request again doesn't restore access.
- A server MUST take a read slot for the Git commands of an approval, as for a browse request (section 8.7).
  A request that gets no slot in time is 429 with `Retry-After: 10` on a closed connection.
  A withdrawal and an approval that has a receipt need no Git and no slot.

The server answers with the outcome.

| Outcome | Status | Code |
| --- | --- | --- |
| This request or an earlier one with the same values from the same login committed | 200 | |
| The version of a withdrawal isn't registered | 404 | `not_registered` |
| The repository has another ID, or takes no review request with this marker | 409 | `decision_refused` |
| A rule for approvals refuses it ([Spec 4, Data formats](04-formats.md), section 3.5.13), an unregistered version included | 409 | `decision_refused` |
| The account used the operation ID for another request | 409 | `operation_reused` |
| Other writes won every attempt | 409 | `decision_conflict` |
| The manifest has no room for an approval ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.3) | 409 | `manifest_too_large` |
| The compare-and-swap was sent and its outcome is unknown | 503 | `outcome_unknown` |
| A time limit ended the request before a compare-and-swap was sent | 503 | |
| The manifest or the index can't be read or verified | 500 | |

`ReviewReceipt` has these fields.

| Field | Content |
| --- | --- |
| `repository_id`, `marker`, `operation_id`, `pull_request_id`, `version_id` | The values of the request |
| `reviewer_account_id` | The account whose approval was given or withdrawn |
| `seq` | The sequence number of the commit that recorded it |

A receipt says what happened at `seq`.
It doesn't say that the approval still counts, because it can have been withdrawn or gone stale since.
The `seq` of a withdrawal is what the reviewer's next approval of the version names.
No route reads the latest withdrawal.
A reviewer who doesn't know its `seq`, for example because an admin withdrew the approval, withdraws their own approval again under a new operation ID.
That is accepted without an approval to withdraw, and its receipt has the `seq` that the next approval names.

A 409 with one of the codes in the table, or a 404 with `not_registered`, proves that this request recorded nothing.
It proves nothing about another request with the same operation ID that is still running or whose outcome is unknown ([ADR 0106](../adr/0106-approval-manifest-cap.md#refusal-and-retries)).

- When a server checks the registration for a new withdrawal, it MUST answer 500, and not 404, if the index holds the version without its pull request, or if the pull request names the version as its first and the index lacks it or holds it as an automatic version.
  One commit registers a pull request with its first version, which a person asks for, and a later version needs the pull request, so such an index is damaged and `not_registered` would hide that.
  A withdrawal of another version that the index lacks gets `not_registered`, even if the first version is missing too, because the server looks up only the version that the request names.
  A withdrawal that has a receipt gets its answer before this check ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.5).
- A server MUST answer `outcome_unknown` for an approval or a withdrawal whenever it has sent a compare-and-swap and can't tell whether it landed, whatever made the read-back fail.
- A client MUST store the operation ID and the values of an approval or a withdrawal before it sends the request, because after a lost reply only the same request finds the receipt.
- A client MUST NOT take any other answer, or none, as proof that its approval or withdrawal recorded nothing.
- After such an answer, or none, a client MUST report the outcome as unknown unless the same request, sent again with the same login, gets a receipt.
  A refusal of a later send doesn't settle the earlier one.
  For example, the later send can find no receipt and no room in the manifest, and the earlier one commits after that, once compaction has made room.
- A client MAY stop sending the request at any time, and the outcome can then stay unknown forever.
  Sending it again doesn't always lead to a receipt.
  For example, an approval is lost before it commits, and an admin then withdraws the reviewer's approval.
  Every later send names an older withdrawal and is refused, so no receipt ever appears.

A person can also approve in the browser, on a page that storage serves and not the forge.
[Spec 9, Authentication and authorization](09-auth.md), section 8.8, specifies its routes, which aren't part of this API.

### 4.7. Merges and cancellations

A merge moves the target branch and records a receipt in one commit ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.7).
A forge that loses the reply to a merge doesn't know whether the branch moved.
It sends the same merge again, or cancels it so that it can never commit ([ADR 0087](../adr/0087-review-storage.md#operations)).
A merge and its cancellation have the same operation ID, and storage records only one of them.

| Method and path | Action | Success |
| --- | --- | --- |
| `POST /-/api/v1/repos/{org}/{repo}/review/merges` | Signed in, `Write` on the repository, with the forge credential of section 4.4 | 200 and a `MergeReceipt` |
| `POST /-/api/v1/repos/{org}/{repo}/review/merge-cancellations` | The forge credential of section 4.4 alone | 200 and a `MergeReceipt` |

Both take a `MergeBinding`, which names everything about the merge.
A cancellation repeats the binding of the merge with the same digest.

| Field | Content |
| --- | --- |
| `operation_id` | A ULID that the forge chose for the merge |
| `request_digest` | The digest of the other values (section 17), as 96 lowercase hex digits |
| `marker`, `repository_id` | As in the query of section 4.5 |
| `forge_client_id` | The client ID in the forge credential |
| `pull_request_id`, `version_id` | The version to merge |
| `source_ref_raw`, `target_ref_raw` | The full names of both branches, as in section 4.5.1 |
| `source_oid`, `target_oid`, `merge_base` | The commits of the version |
| `actor_account_id`, `actor_subject` | The person who merges |

Every field is required.

After the steps 1 to 4 of section 4, the server checks a merge in this order.

1. The access token came as a Bearer token, the forge credential is valid for the repository, and authentication found a human account.
   The answers are those of section 4.5.1.
1. The body passes section 3.1, and every value has its form.
   A malformed value is 422.
1. The request passes the checks of [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.7.
   A binding that names another person or forge client than the credentials, or whose digest isn't that of its values, is also 422.

No person takes part in a cancellation, so the forge credential replaces the principal in steps 2 to 4 of section 4 ([ADR 0101](../adr/0101-forge-cancellation-actor.md)).
The server makes these checks before it reads the body.

- A server MUST answer 401 to a cancellation that has an `Authorization` header, valid or not, and MUST NOT verify what it holds.
  Ignoring the header would let a request with a revoked token succeed.
- A server MUST answer 401 to a cancellation without a valid forge credential, before it looks up the name in the path.
- A server MUST give the same 403 to a cancellation whether the name doesn't exist or its repository ID isn't in the client's list, because a difference would tell the client which names exist.
  A lookup that fails in another way is 500.

The body then passes the checks of [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.6, with the statuses of a merge.

- A server MUST answer a cancellation's malformed body with a fixed message, because the text of a JSON decoder can repeat the names of unknown fields.

Section 9 has the rule for the other errors and for the log.
A commit can lose its compare-and-swap and be tried again, as for a registration.

- In every attempt, and also when a receipt exists already, a server MUST repeat the checks of the credentials where [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.7.2, requires them, for a merge both the person's and the forge's.
- A server MUST answer a check that fails during a merge or a cancellation with the status that the same failure has before the body is read, and with 403 if a credential now belongs to someone else.
  It MUST NOT report that failure as a conflict or an unknown outcome, because sending the request again doesn't restore access.
- A server MUST take a read slot for the Git commands of a merge, as for a browse request (section 8.7).
  A request that gets no slot in time is 429 with `Retry-After: 10` on a closed connection.
  A cancellation and a merge that has a receipt need no Git and no slot.

The server answers with the outcome.

| Outcome | Status | Code |
| --- | --- | --- |
| The operation ID has a receipt with the same binding, from this request or an earlier merge or cancellation | 200 | |
| The repository has another ID, or takes no review request with this marker | 409 | `merge_refused` |
| Admission, the ref policy or another rule for merges refuses it | 409 | `merge_refused` |
| The forge used the operation ID for another merge | 409 | `operation_reused` |
| Other writes won every attempt | 409 | `merge_conflict` |
| The manifest has no room for the receipt ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.3) | 409 | `manifest_too_large` |
| The compare-and-swap was sent and its outcome is unknown | 503 | `outcome_unknown` |
| A time limit ended the request before a compare-and-swap was sent | 503 | |
| The manifest, the index or the state of an approver's account can't be read or verified | 500 | |

`MergeReceipt` has these fields, all from what storage recorded.

| Field | Content |
| --- | --- |
| `binding` | The recorded `MergeBinding` |
| `outcome` | `committed` or `cancelled` |
| `seq` | The sequence number of the commit that recorded it |
| `entry_key` | The object key of the WAL entry of that commit |

The answer to a merge can say `cancelled`, and the answer to a cancellation can say `committed`, because the other request came first.

- A server MUST answer `outcome_unknown` for a merge or a cancellation whenever it has sent a compare-and-swap and can't tell whether it landed, whatever made the read-back fail.
- A client MUST store the whole binding before it sends a merge, because only the same binding finds the receipt or cancels the merge.
- A client MUST take the result from `outcome` and not from the status, because both results are 200.
- A client MUST NOT treat a merge as ended until it has a receipt with the same binding.
  A refusal proves only that this request recorded nothing, and an earlier send of the merge can still commit ([ADR 0107](../adr/0107-merge-manifest-cap.md#refusal-and-retries)).
- A client MUST NOT take any answer except a 409 with a code in the table as proof that its merge recorded nothing.
  A proxy can replace the answer to a merge that committed, as for a registration (section 4.5.1).
- A client MUST NOT send the credentials of a merge or a cancellation over plain HTTP or follow a redirect from these routes.

A merge in the browser starts with a ticket (section 4.7.2).

#### 4.7.1. Reading receipts

A forge that lost a reply can ask what became of the merge without sending anything that commits.
After a restore this is the only way left, because storage then refuses every merge and cancellation in the repository ([ADR 0087](../adr/0087-review-storage.md#restore)).

| Method and path | Action | Success |
| --- | --- | --- |
| `GET /-/api/v1/repos/{org}/{repo}/review/merges/{operation_id}` | The forge credential of section 4.4 alone | 200 and a `MergeReceipt` |
| `GET /-/api/v1/repos/{org}/{repo}/review/merges` | The forge credential of section 4.4 alone | 200 and a `MergeReceiptList` |

Both return the receipts of merges and of cancellations, and `outcome` says which one it is.
`MergeReceiptList` has `receipts`, a list of `MergeReceipt` in the byte order of their operation IDs, paged as in section 3.4.
The query has `repository_id`, the ID of the repository that the forge means.
It has no marker, because the forge compares the marker in the receipt with the one it sent.
It has no client ID either.
The server takes that from the verified credential, so two clients can use the same operation ID and each gets only its own receipt.

A forge recovers a merge without a signed-in person, so these routes have no caller either ([ADR 0108](../adr/0108-merge-receipt-credentials.md)).
The forge has to check a person's access itself before it shows them a value from a receipt.

A missing receipt leaves the merge open, because a request sent earlier can still commit.
The forge therefore gives each merge a deadline, and after it ends the merge with the cancellation of section 4.7.
A cancellation can't be undone, so the forge first gives the merge its time and then asks once more.

- A forge that recovers a merge MUST NOT cancel it unless a lookup that it sent after the deadline got 404 with the code `receipt_not_found`.
  A 404 without the code, a refusal or a timeout says nothing about the receipt.
- A forge MUST keep a merge pending after the deadline until it has a receipt, also when storage refuses the cancellation.
  After a restore storage refuses every one, and only an operator can then settle a merge without a receipt.

A receipt in a list settles a merge only under the rule of section 4.7, like any other receipt.
The forge compares every value of its binding, with the request digest, to the binding it stored before it sent the merge.
The operation ID alone doesn't identify the merge, and a digest from the same answer proves nothing about the values next to it.

- A server MUST check the credentials of these routes as for a cancellation, with the same statuses, before it reads a body or looks at the query or the operation ID.
- A server MUST answer from a manifest that it reads after that check and before it reads a body, under the rules of [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.8.
- A server MUST send exactly one challenge with a 401 from these routes, `WWW-Authenticate: Margit-Forge-Client realm="margit"`, and no Bearer challenge.
  HTTP requires a 401 to name a credential that the resource takes, and these routes refuse every Bearer token.
- A server MUST answer a body that is malformed or has any field with a fixed message, for the reason given for a cancellation.

`Margit-Forge-Client` is an authentication scheme private to margit and not registered with IANA.
Its challenge tells the client to send the `Margit-Forge-Client` header of section 4.4 and no `Authorization` header.
`realm` is its only parameter, and a client ignores any other.

- A client MUST NOT send an `Authorization` header to these routes, not even after a 401 with another challenge.
  Recovery acts for no person, so a person's token here would be sent for nothing.
- A client MUST NOT send the forge credential over plain HTTP or follow a redirect from these routes.

A cache treats a request as authenticated only if it has an `Authorization` header, so these answers depend on the `Cache-Control: no-store` of section 3.3.

| Outcome | Status | Code |
| --- | --- | --- |
| The receipt, or a page that can be empty | 200 | |
| The query doesn't parse, or a body is malformed or has any field | 400 | |
| `repository_id` isn't given exactly once as a ULID, or the operation ID, `limit` or `cursor` is invalid | 422 | |
| The client has no receipt under the operation ID | 404 | `receipt_not_found` |
| The repository has another ID, or review was never enabled in it | 409 | |
| The reads of the index take longer than the server's bound | 503 | |
| The manifest can't be read or verified, or its read takes longer than the server's bound | 500 | |
| A node of the index or a receipt can't be read or verified | 500 | |

A receipt of another client gets the same 404 as one that doesn't exist.
A pod of an older version answers 404 without the code, so the code marks an answer about the receipt.

- A server MUST NOT answer 404 with the code `receipt_not_found`, or 200 with an empty page, for a repository without `review`.
  It has no index to ask, and the forge would take the answer for a statement about its merges.
- A server MUST bound the time that it spends on the manifest and the index for one request.
  margit gives each of them 30 seconds.
- A server MUST answer 500, and not 503, when the read of the manifest runs past its bound.
  That read is the last step of the credential check, which has one answer for every manifest that can't be read ([ADR 0108](../adr/0108-merge-receipt-credentials.md#decision)).
- An error or a log line about these requests MUST NOT hold the client ID, the operation ID or a value of a binding, except the repository ID.

[Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.8, says what a forge can conclude from a missing receipt.

#### 4.7.2. Merge tickets

A browser session can't merge, because a compromised forge could then merge as any visitor.
For a merge in the browser, the forge reserves the merge in its own database and asks storage for a ticket, and a person later confirms the merge on a page that storage serves ([ADR 0092](../adr/0092-browser-merge.md), [ADR 0110](../adr/0110-merge-ticket-credential.md)).
[Spec 9, Authentication and authorization](09-auth.md), sections 8.11 to 8.13, specifies that page, its routes and the commit.
Storage issues tickets only with browser merges enabled ([Spec 9](09-auth.md), Section 8.9).

| Method and path | Action | Success |
| --- | --- | --- |
| `POST /-/api/v1/repos/{org}/{repo}/review/merge-tickets` | The forge credential of section 4.4 alone | 200 and a `MergeTicket` |

The body is a `MergeTicketRequest`.

| Field | Content |
| --- | --- |
| `binding` | The `MergeBinding` of section 4.7 that the forge reserved |
| `deadline` | When the merge can no longer be confirmed, in RFC 3339 |

Both fields are required.
`MergeTicket` has one field, `ticket`, a string in the encoding of [Spec 9, Authentication and authorization](09-auth.md), appendix B.
It holds the names in the path, the client ID from the credential, the deadline, and the IDs and the digest of the binding.

- A server MUST check the credentials of this route as for a cancellation, with the same statuses, before it reads the body.
- A server MUST send exactly one challenge with a 401 from this route, the `Margit-Forge-Client` challenge of section 4.7.1, and no Bearer challenge.
- A server MUST read and verify the manifest after that check and before it reads the body, and check the body against that manifest.
- A server MUST bound the time of that read and answer 500, and not 503, when it runs past the bound.
  margit gives it 30 seconds, as for a receipt.
- A server with browser merges off MUST answer 501 to every request that passes the checks of the credentials and the manifest.
  The forge can then tell the setting from an older version, which answers 404.
- A server MUST refuse the request unless the binding passes the checks of form, repository, forge client and digest that a cancellation's binding has to pass.
  A person's login has to give the same digest later, so a wrong one could never be confirmed.
- A server MUST refuse the request unless the binding's marker, the one it holds and the one in the current manifest are the same and the review index is complete.
  Every request for a review operation has this rule, so no ticket is issued after a restore.
- A server MUST refuse a deadline that isn't in the future or is more than 16 minutes ahead.
- A server MUST answer a body that it refuses with 400 or 422 with a fixed message, for the reason given for a cancellation.
- An error or a log line about these requests MUST NOT hold the ticket, the client ID or a value of the request, except the repository ID.
- A client MUST NOT send an `Authorization` header to this route, not even after a 401 with another challenge.
  The forge asks for itself, and storage refuses a request that has a person's token.
- A client MUST NOT send the forge credential over plain HTTP or follow a redirect from this route.
- A client MUST refuse a ticket that is empty, longer than 1024 characters or not canonical unpadded base64url.
  A proxy can replace the answer, and the forge passes the ticket on to a browser.

The server doesn't look up the registration, compare the branches or count approvals, because nobody with access to the repository has signed in yet.
It writes nothing.
A forge that loses the reply asks again with the same body and gets a new ticket with the same deadline.

| Outcome | Status | Code |
| --- | --- | --- |
| The ticket | 200 | |
| The body is malformed JSON, or has an unknown or repeated field | 400 | |
| A value has the wrong type or form, the binding names another forge client or has the wrong digest, or the deadline is refused | 422 | |
| The repository has another ID, or takes no review request with this marker | 409 | `merge_refused` |
| Browser merges are off | 501 | |
| The manifest can't be read or verified, or its read takes longer than the server's bound | 500 | |

The server checks the field names of the whole body before any value, so a body with both an unknown field and a value of the wrong type gets 400.

No answer changes the forge's reservation, so after a refusal the forge keeps the merge pending ([ADR 0110](../adr/0110-merge-ticket-credential.md#what-an-answer-means)).

### 4.8. Signer keys

People sign commits and tags with SSH keys, and margit can say who signed one only if it knows whose key it is ([ADR 0104](../adr/0104-ssh-commit-signatures.md)).
These routes let people register their own keys.
A registered key never gives access.

| Method and path | Action | Success |
| --- | --- | --- |
| `GET /-/api/v1/signer-keys` | Signed in, `WriteSelf` on the host | 200 and a `SignerKeyList` |
| `POST /-/api/v1/signer-keys` | Signed in, `WriteSelf` on the host | 201 and a `SignerKey`, or 200 if the caller already has the key |
| `DELETE /-/api/v1/signer-keys/{fingerprint}` | Signed in, and `WriteSelf` or `HostAdmin` on the host | 200 and a `SignerKey` |

`SignerKeyList` has `signer_keys`, the caller's keys, removed ones included.
`SignerKey` has `fingerprint` as `SHA256:` and 43 base64 characters, `algorithm`, `title`, `added_at`, and `removed_at`, which is null while the key counts.
In the path, the fingerprint is the 32 bytes of the digest in unpadded base64url.

`AddSignerKeyRequest` has three fields.

| Field | Content |
| --- | --- |
| `public_key` | One line as in a `.pub` file, with the key type, the key and an optional comment |
| `title` | What the person calls the key, up to 100 characters, without control characters and characters that change the direction of text |
| `proof` | A signature by the new key, as `ssh-keygen -Y sign` writes it |

The proof is a signature in the namespace `margit-signer-key` over three lines, each with a newline at the end.
They are `margit-signer-key-v1`, the server's public URL and the caller's account ID.
The URL has the scheme, the host in lowercase, and the port unless it is the default, with nothing after them.
Without a proof, somebody could register another person's public key and show up as the signer of that person's commits.
A proof names the server and the account, so one that was given to another server or by another person is worthless here.

The key types are `ssh-ed25519`, `ecdsa-sha2-nistp256`, `ecdsa-sha2-nistp384`, `ecdsa-sha2-nistp521`, `ssh-rsa` with 2048 to 8192 bits, `sk-ssh-ed25519@openssh.com`, `sk-ecdsa-sha2-nistp256@openssh.com` and `ssh-mldsa44-ed25519`.

- A server MUST take the account from the caller's credential, checked against the live directory for each request.
  A suspended person is 401, and a caller without an account, such as a service account, is 403.
- A server MUST refuse with 422 a request to add a key whose proof doesn't verify with that key for this server and this account, before it says anything about who has the key.
- A server MUST answer 409 when the key belongs to another account, also when that account removed it.
- A server MUST need `WriteSelf` to remove the caller's own key, and `HostAdmin` to remove anyone else's.
- A server MUST answer a caller without `HostAdmin` with the same 404 for another account's key as for one that nobody has.
- A server MUST answer 503 when it can't read, verify or trust the signer keys, and not an empty list.
  That includes a server whose operator hasn't created them yet.
- A server MUST answer 503 when it can't establish whether a change took effect.
  Sending the request again is safe, because adding a key that is there and removing one that is gone change nothing.
- A server MUST NOT answer 200 to a removal while the key still counts.
  If the owner added the key again before the removal took effect, the answer is 503, and the client sends the removal again.
- A server MUST bound the requests for signer keys that run at once, because each can read 16 MiB.
  margit runs 4 per pod.
  A request that gets no slot within 30 seconds is 429 with `Retry-After: 10` on a closed connection.

A removal by a host administrator is written even if the owner, or a thief with the owner's token, removed the key before.
The key then no longer counts toward the owner's 200 ([Spec 3, Bucket layout](03-bucket-layout.md#410-signer-keys)), and its `removed_at` stays.

The answer to an add can show a key with `removed_at` set.
Somebody then removed the key between the server's write and its answer.

With accounts off, the routes answer 501.
A pod that runs an older version answers 404.

### 4.9. Check results

A CI system reports what it found for a commit, and a branch that requires the check moves only after a success ([ADR 0098](../adr/0098-required-status-checks.md)).
Reports can arrive late, so each one names the result that it replaces.
[Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.9, has the rules of the commit, and this section the two routes.

| Method and path | Action | Success |
| --- | --- | --- |
| `POST /-/api/v1/repos/{org}/{repo}/review/checks` | Signed in, `Check` on the repository | 200 and a `CheckResult` |
| `GET /-/api/v1/repos/{org}/{repo}/review/checks/{commit}` | Signed in, `Read` on the repository | 200 and a `CheckResultList` |

`Check` includes no `Read`, so a reporter for a private repository needs a scope for each.
Neither route takes the forge credential of section 4.4.

#### 4.9.1. Reporting

`CheckReport` has these fields.

| Field | Content |
| --- | --- |
| `repository_id`, `marker` | As in the query of section 4.5 |
| `commit` | The full ID of a commit that the repository has |
| `context` | The name of the check, 1 to 255 bytes without control characters |
| `state` | `pending`, `success`, `failure`, `error` or `skipped` |
| `id` | A ULID that the client chose for this report |
| `after` | The `seq` of the result that the report replaces, or `0` to state that there is none |
| `description` | Optional, a text of at most 255 bytes |
| `target_url` | Optional, a link of at most 1,024 bytes under the rules of [Spec 4, Data formats](04-formats.md), section 3.5.12 |

The reporter is the caller, so a body that names one has an unknown field and is 400.

- A server MUST answer 403 to a report by anyone but a service account, before it reads the body and whatever the authorizer allows.
  A person could otherwise report a success for their own change.
- A server MUST refuse with 422 a report in which a required field is missing or any value is null.
  A missing `after` would otherwise read as `0`, and state that there is no result to replace.

A report records the ID of the caller's token, so a token whose ID isn't a ULID can't report, and the answer is 403.

Git looks for the commit, and a commit can lose its compare-and-swap and be tried again, as for an approval.

- In every attempt, and also when the result is recorded already, a server MUST repeat steps 2 to 4 of section 4 where [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.9.1, requires a check of the caller.
- A server MUST answer a check that fails during a report with the status that section 4 gives it, and with 403 if the credential now belongs to another subject or token, and MUST NOT report it as a conflict or an unknown outcome.
- A server MUST take a read slot for the Git command of a report, as for a browse request (section 8.7).
  A request that gets no slot in time is 429 with `Retry-After: 10` on a closed connection.
  A recorded result and a conflict need no Git and no slot.

| Outcome | Status | Code |
| --- | --- | --- |
| This request, or an earlier one with the same values, is the current result | 200 | |
| A value fails its check, or the repository has no such commit | 422 | |
| The current result isn't the one that `after` names, or has the `id` of the report and other values | 409 | `check_conflict` |
| Other writes won every attempt (Spec 5, section 3.9.1) | 409 | `check_busy` |
| The repository has another ID, or takes no review request with this marker | 409 | `check_refused` |
| The commit has 100 results that no rule requires, and the report would add another | 409 | `check_refused` |
| The manifest has no room ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.3) | 409 | `manifest_too_large` |
| The compare-and-swap was sent and its outcome is unknown | 503 | `outcome_unknown` |
| A time limit ended the request before a compare-and-swap was sent | 503 | |
| The manifest or the index can't be read or verified | 500 | |

A 409 with one of these codes proves that this request recorded nothing.
An earlier copy of it can still commit.

After a lost reply, `outcome_unknown` or `manifest_too_large`, the client sends the same report again, on any pod and with a renewed token if it needs one ([ADR 0119](../adr/0119-check-and-policy-manifest-cap.md)).
After a 429 or a 503 without a code it can do the same.
margit sends those only when the request recorded nothing, but a proxy can replace the answer to a report that committed, and the status alone doesn't show who sent it.

- A client MUST NOT take any answer except a 409 with a code in the table as proof that its request recorded nothing.
- After any other answer except a 200, or none, a client MUST treat the outcome as unknown until the same request, sent again, returns the result.
  A 409 to the second request doesn't settle the first, which can have committed and been replaced, or can still commit.
  A client that has to stop after a 409 therefore leaves the outcome unknown.
- A client MUST store the `id` and the values of a report before it sends the request, because after a lost reply only the same request finds the result.
- A client MUST stop on any 409 except `manifest_too_large` or `check_busy`, and MUST NOT advance `after` to resend an old result.
  A newer run may have reported, and an old success would replace its result.

After 409 `check_busy`, a client MAY resend the identical report ([ADR 0137](../adr/0137-check-report-contention.md)).
Only resends prompted by that code count against the contention limit.
Other answers never reset the count.

- A client MUST limit resends for `check_busy` to two per report within its original deadline, with increasing randomized backoff and the same reporter and report values.
- A client that resumes contention retries after restart MUST save the deadline before the first send and count each contention retry in durable state before it sends that retry.
- Without that state a restarted client MUST stop on a recorded `check_busy`.
  A send without a recorded reply still follows the lost reply rule.

When the client stops on `check_busy`, it reports that it couldn't confirm the result.
An earlier unknown outcome stays unknown.
Older servers also use `check_conflict` for contention, so their clients stop even if only unrelated writes won.

`CheckResult` has these fields, all of them present.

| Field | Content |
| --- | --- |
| `context`, `state`, `id`, `after` | The values of the report |
| `description`, `target_url` | The values of the report, empty if it had none |
| `reporter` | The subject of the service account that reported it |
| `seq` | The sequence number of the commit that recorded it, which the next report names in `after` |

The result leaves out the ID of the reporter's token, which the log has.

#### 4.9.2. Listing

A run lists the results before its first report, to learn the marker and the `seq` that it replaces.
The query has `repository_id`, the ID of the repository that the client means.
It has no marker, because the client learns it here.

`CheckResultList` has `marker` and `results`, a list of `CheckResult` paged as in section 3.4.
Their order has no meaning.
A commit that the repository doesn't have has no results, and the answer doesn't say that the commit is missing.

A commit can have more results than fit in one page, so a client that reads several could mix two states of the repository.
Each request reads the current manifest to check the caller's access, and an older one isn't kept.
The cursor therefore holds for one manifest.

- A server MUST answer from the manifest that it read in step 3 of section 4, and refuse a cursor from a manifest with another `seq` with 409 and the code `list_changed`.
  The client then starts again without a cursor.
- A client MUST NOT take the results for complete before it has a page without a `Link` header.
- A server MUST NOT answer any part of the page when it can't read or verify a node of the index or a result.
  A result that is left out would look like a check that nobody reported.
- A server MUST bound the time that it spends on the index for one request.
  margit gives each read of a node 10 seconds, and all of them together 30 seconds.
  Whichever limit ends first ends the request with 503, and any other failure to read or verify the index is 500.

A client that asks for 100 results at a time needs one page for all but a commit with a long history of required checks.
On a repository with constant writes, a list of several pages can need several starts.

| Outcome | Status | Code |
| --- | --- | --- |
| A page, which can be empty | 200 | |
| A body has any field | 400 | |
| `repository_id` isn't given exactly once as a ULID, or `{commit}`, `limit` or `cursor` fails its check | 422 | |
| The repository has another ID, or review is unavailable in it | 409 | |
| The repository changed since the first page | 409 | `list_changed` |
| A read of a node, or all reads of the index together, run past their time limit | 503 | |
| The manifest can't be read or verified, also because its read timed out | 500 | |
| The index can't be read or verified for a reason other than a time limit | 500 | |

Review is unavailable if it was never enabled, if the marker that the server holds isn't the one in `review`, or if `through_seq` isn't `seq`.

A pod of an older version answers 404 on both routes.

### 4.10. Gitea commit statuses

The Forgejo SDK v3.0.0 asks for a version before reporting or listing statuses.
The answer covers only this compatibility interface ([ADR 0131](../adr/0131-gitea-commit-statuses.md)).
The server omits the reporter, and the unsigned rows never satisfy a required check.

| Method and path | Action | Success |
| --- | --- | --- |
| `GET /api/v1/version` | Signed in, `ReadSelf` on the host | 200 and `{"version":"1.11.0+margit.status"}` |
| `POST /api/v1/repos/{org}/{repo}/statuses/{sha}` | Signed in, `ReportStatus` on the repository | 201 and the recorded row |
| `GET /api/v1/repos/{org}/{repo}/commits/{sha}/statuses` | Signed in, `Read` on the repository | 200 and a JSON array in reverse write order |

A server MUST keep all three routes off by default and answer 404 while they are off.
The list requires a signed-in caller even for a public repository.
A percent escape in any of these paths gives 404.
Only these routes accept `Authorization: token <margit-token>` as `Bearer` ([Spec 9, Authentication and authorization](09-auth.md#42-http-credentials)).
A server MUST answer 401 to multiple `Authorization` headers or to a `Sudo`, `Margit-Forge-Client` or `Margit-Reviewer-Client` header.

Either GET may omit the body or send an empty JSON object.
The version probe and POST accept no query parameters.
The list accepts only `page=1` and `limit=0`, each optional and at most once.
The list has no `Link` to another page.
None of the routes accepts a query credential or `sudo`.
After authorization, the server MUST answer 422 for an unknown or repeated query parameter or an invalid value.
`{sha}` is a full lowercase commit ID ([Spec 3, Bucket layout](03-bucket-layout.md#35-git-commit-ids)).

To list statuses, the server reads up to 30 rows in one object ([Spec 4, Data formats](04-formats.md#512-gitea-commit-statuses)), without checking whether Git has the commit.
It MUST return `[]` only for an absent object and fail the whole list with 500 if the object is unreadable or corrupt.
Before returning even an empty list, the server MUST repeat authentication and authorization and require the same repository ID and caller.
If access still passes but the repository ID, subject, token ID, account ID, scopes or groups changed, the answer is 403.
Each row MUST contain exactly four strings, `status` from `state`, `context`, `description` and `target_url`.
An absent description or URL becomes the empty string.
Descriptions and URLs are untrusted text.

#### 4.10.1. Reporting

The built-in authorizer requires `{org}/{repo}:status` on a service account token.
This scope grants neither `Read` nor `Check`.
Even if the authorizer allows the request, the server MUST answer 403 before reading the body unless the caller is a service account, its token ID is a ULID and it has no human account ID.

`GiteaStatusReport` requires `context` and `state`.
The state is `pending`, `success`, `error`, `failure` or `warning`.
The optional fields are `description` and `target_url`.
All four are strings and follow [Spec 4, Data formats](04-formats.md#512-gitea-commit-statuses), including the credential rules.
A server MUST give a fixed 400 message for a decoding error, because decoder messages can repeat submitted values.
Missing required fields, nulls and invalid values are 422.

A server MUST check that the repository has the commit, using a read slot for Git (section 8.7) and a 60-second deadline for the lookup.
A request that gets no slot in time is 429 with `Retry-After: 10` on a closed connection.
A missing commit is 422.
Before every conditional PUT, including a resend, the server MUST repeat the checks of section 4.10 with `ReportStatus` in place of `Read`.
[Spec 4, Data formats](04-formats.md#5121-publishing-a-report) gives publication a separate 60 seconds, including read-back.
A server MUST return 201 on known success without a further access check.
If a write may have landed and the server cannot tell, it MUST answer 503 with `outcome_unknown`.
A failed access check that blocks a resend cannot settle the earlier PUT.
Otherwise a failed access check has its ordinary status.

The response has the same four fields as a list row.
Storage uses its own request ID throughout one POST.
A new POST after a lost reply can add another row and evict another reporter's only row.
A delayed success can appear above a newer failure.

## 5. Organizations

| Method and path | Action | Success |
| --- | --- | --- |
| `POST /-/api/v1/orgs` | `HostAdmin` on the host | 201 and an `Organization` |
| `GET /-/api/v1/orgs/{org}` | `HostAdmin` on the host | 200 and an `Organization` |

`Organization` has the fields `id`, the organization's ULID, and `name`.
`POST` takes a `CreateOrganizationRequest` with `name` and creates the organization as [Spec 6, Names and repository creation](06-names.md) describes, with an `OrganizationCreated` audit event that names the caller, its token ID and the request ID.

Only `host:admin` can create organizations.
An organization is never deleted, so a name taken by mistake stays taken.
`GET` exists for a client that got 503 from a create and needs to learn whether the organization exists.

## 6. Repositories

| Method and path | Action | Success |
| --- | --- | --- |
| `GET /-/api/v1/orgs/{org}/repos` | `Read` on each repository | 200 and a `RepositoryList` |
| `GET /-/api/v1/repos` | `Read` on each repository | 200 and a `HostRepositoryList` |
| `POST /-/api/v1/orgs/{org}/repos` | `Admin` on the organization | 201 and a `Repository` |
| `GET /-/api/v1/repos/{org}/{repo}` | `Read` on the repository | 200 and a `Repository` |
| `PATCH /-/api/v1/repos/{org}/{repo}` | `Admin` on the repository | 200 and a `Repository` |

`Repository` has the fields `id`, `org`, `name`, `visibility` and `default_branch`.
A stored visibility other than public reads as `private` ([Spec 9, Authentication and authorization](09-auth.md), section 8.1).

`POST` takes a `CreateRepositoryRequest` with `name` and an optional `default_branch`, empty meaning `refs/heads/main`.
The new repository is private.
Only `<org>/*:admin` grants `Admin` on an organization, so a token scoped to one repository can't create it.

`PATCH` takes an `UpdateRepositoryRequest` whose fields `default_branch` and `visibility` are both optional.
A server MUST check every field present before it writes anything.
It reads and checks the manifest as in step 3 of section 4, then sets the default branch and the visibility, in that order, each as its own WAL entry ([Spec 6, Names and repository creation](06-names.md), [Spec 9, Authentication and authorization](09-auth.md)).
The two entries are not atomic.
If the second write fails, the first stays, and the client reads the repository to see where it ended up.
A field equal to the stored value writes nothing, and a `PATCH` with no fields answers with the repository as it is.
The WAL entries name the caller, its token ID and the request ID.

### 6.1. Listing

A list returns the organization's repositories in name order, and only those the caller may read.
For each name, the server reads the claim and the manifest and checks `Read` as in section 4, steps 3 and 4.
A repository the check denies is left out.
A check error, or a failed read of a repository the check allows, fails the whole request with 500, so a store error never hides a repository from a caller who may see it.

The list of an organization that doesn't exist is empty, so the answer doesn't tell which organizations exist.
A page carries `Link` only when the server has found another repository the caller may read.
Otherwise the header itself would say that unreadable repositories follow.

### 6.2. Listing all repositories

A visitor who knows no organization has nowhere to start.
`GET /-/api/v1/repos` returns the repositories of all organizations that the caller may read, so the names of public repositories are open to everyone who can reach the server.

`HostRepositoryList` has `repositories` and `incomplete`.
The server lists `names/` and looks up the first 500 valid names in the order of their keys, whether or not the caller may read them.
For each one it reads the claim and the manifest and checks `Read`.
A repository the check denies is left out, and so is a name whose claim is gone.
A list can't be continued.

- A server MUST set `incomplete` when more names follow the last one it looked up.
- A server MUST leave out a repository whose claim or state it can't read, and MUST set `incomplete` for every caller.
  Without its manifest the server can't tell whether the repository is public, so it can't tell who misses it either.
  One damaged repository would otherwise take the list away from everyone, or shorten it without a word.
- A server MUST also leave out a repository whose default branch is over 4096 bytes, and MUST set `incomplete` for the callers who may read it.
  A branch name can be as long as a request body, so a few repositories could otherwise make the list too large for any client.
- A server MUST answer 500, and no part of the list, when it can't list `names/` or when a check fails with an error.
- A server MUST bound the lists that run at once, because each one can read a thousand objects and more, and anyone can ask for it.
  margit runs 4 per pod, with 8 lookups at once in each.
  A request that gets no slot within 5 seconds is 429 with `Retry-After: 10` on a closed connection.

The request needs no body and defines no body fields.
A body follows section 3.1 all the same.

`incomplete` tells a caller a little about repositories that the caller may not read.
Section 16 says what.
A server older than this route answers 404.

### 6.3. Ref policy

A ref policy protects branches of one repository from everyone who can write to it ([Spec 4, Data formats](04-formats.md), section 3.6).
[Spec 9, Authentication and authorization](09-auth.md), sections 9.1 and 9.2, says what a rule refuses.
An admin replaces the whole policy at once, so two admins who edit it at the same time could undo each other's rules without noticing.
Each request therefore names the revision that it replaces.

| Method and path | Action | Success |
| --- | --- | --- |
| `GET /-/api/v1/repos/{org}/{repo}/ref-policy` | `Read` on the repository | 200 and a `RefPolicy` |
| `PUT /-/api/v1/repos/{org}/{repo}/ref-policy` | `Admin` on the repository | 200 and a `RefPolicy` |

`RefPolicy` is the body of both responses and of the `PUT` request, so a client can change what it read and send it back.

| Field | Meaning |
| --- | --- |
| `revision` | In a response, the revision of the stored policy, empty if none was ever set. In a request, the revision that the client last read. |
| `rules` | The rules, at most 100, each for another branch. A response sorts them by the bytes of the branch name, and a request can have them in any order. |
| `ssh_signers_version` | Optional signed 64-bit integer. Version `1` tells the server that the client understands SSH signer pins. |

Each rule has these fields.

| Field | Meaning |
| --- | --- |
| `ref_raw`, `ref` | The full branch name, as `name_raw` and `name` of a ref (section 7). A request can leave out `ref`. |
| `required_approvals` | How many approvals a merge needs, from 0 to 100. |
| `required_checks` | The checks that a merge needs, each with a `context` and a `reporter`. A response sorts them by `context` and then `reporter`, and a request can have them in any order. A response leaves the field out if there are none. |
| `required_ssh_signers` | Optional list of 1 to 100 pins, each with an `account_id` and a `fingerprint`. Omit for none. |

A public repository shows its policy to anonymous callers unless the policy has pins.
Release N of [ADR 0134](../adr/0134-required-ssh-signatures.md) allows an admin to keep, renew or remove existing pins without checking the keys or accounts.
Adding pins needs N+1 or later, after every storage pod can enforce them.

A value of `ssh_signers_version` that cannot be decoded as a signed 64-bit integer, such as a string, a fraction or an integer outside that range, gives 400.
A null value gives 422, as for any other field.
The server checks a decoded version after repeating the access check and returns 422 for an unsupported version.

A pin names a human account by ULID and a key by `SHA256:` followed by the 32 fingerprint bytes in standard base64 without padding.
A response sorts pins by account ID and then raw fingerprint bytes.
A request can give them in any order.
A rule cannot repeat a pin, a fingerprint can have only one owner, and a policy can have at most 100 distinct pins.

- A server MUST answer an anonymous `GET` or `HEAD` of a pinned policy with 401, even on a public repository.
  The check follows `Read` because the server learns that the policy has pins from the manifest.
- A server MUST include `ssh_signers_version: 1` and all pins in a response with pins, and omit the version otherwise.
- A server MUST refuse an empty pin list or a noncanonical fingerprint with 422.

- A server MUST refuse with 422 a request without `revision` or `rules`, or with a rule that lacks `ref_raw` or `required_approvals`.
  A missing number would otherwise read as 0, which opens the branch to pushes.
- A server MUST refuse with 422 a request in which any value is null.
  A null `ref` or `required_checks` would otherwise read as one that was left out, and skip the check of its value.
- A server MUST refuse with 422 a rule whose `ref` isn't the `name` that belongs to its `ref_raw`.
  A client that edits only `ref` would otherwise protect another branch than the one it shows.
- A server MUST accept rules that require approvals or checks also while review is unavailable in the repository.
  Otherwise an admin couldn't set a lost rule again after a restore, which ends review for good.

Rules that break a limit of Spec 4, section 3.6, such as the one of 60 KiB, are 422 too.
A pair of `context` and `reporter` that a rule names twice is 422 as well.
The branch need not exist, but a rule that requires approvals, checks or SSH signatures then blocks every push that would create it.
A merge needs review, so without review a rule requiring approvals or checks freezes the branch until an admin removes both requirements.
The server accepts the rule all the same and doesn't warn.
With review, a merge into a branch with `required_checks` needs a current `success` from each `reporter` for the source commit (section 4.9).

A client can send the body as slowly as section 3.1 allows, and the caller can lose access in that time.

- After it has read and checked the body of a `PUT`, a server MUST repeat steps 2 to 4 of section 4, and base the commit on the manifest that it reads then.
- A server MUST refuse a `PUT` with 422 if the version is present and differs from 1, or if it is absent and either the current or the requested policy has pins.
  The current policy is the one read in this second check, even for a stale revision.
  An older client can omit a whole rule, so checking only the proposed rules would let it remove the last pin.
  Version 1 remains valid after removal so the client can retry a lost reply.
- In release N, the server MUST refuse a current-revision `PUT` with 422 if it adds any signer pair to a branch.
  This includes a pair copied from another branch or placed on a new branch.
  A stale revision follows the ordinary comparison below.

For a request that passes these checks, the result depends on the revision in the request and on the policy in that manifest ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.1).

| `revision` in the request | `rules` in the request | Result |
| --- | --- | --- |
| Current, and the manifest has room | Any, also equal to the stored rules or empty | 200, and the rules are stored under a new revision |
| Current, but the change would grow the manifest past its limit ([Spec 5](05-wal.md), section 3.3) | Any | 409 with the code `manifest_too_large` |
| Not current | Equal to the stored rules | 200, and nothing is written |
| Not current | Different | 409 |
| Current, but another commit to the repository lands first | Any | 409 |

Without a stored policy the current revision is empty, and any other one with empty rules is the third row.
The response is then a policy with an empty revision.

A 503 for an unknown outcome means that the server can't tell whether the policy was set.
The client sends the same request again.
If the first one landed, its revision is no longer current, and the retry succeeds without a write as long as nobody has set other rules since.
The 200 says only that the rules in the response were stored when the server read them, because someone else may have set the same ones.

A 409 with the code `manifest_too_large` means that this request stored nothing, and an earlier copy of it can still commit ([ADR 0119](../adr/0119-check-and-policy-manifest-cap.md)).
The client can send the identical request again, with the same revision, once compaction or a deletion of refs has made room.
Every other 409 has no code, and the client then reads the policy again before it decides what to send.

A restored manifest brings back its older policy and revision.
A `PUT` from before the restore can therefore name a revision that is current again, and [ADR 0093](../adr/0093-ref-policy.md#restore) has the steps that prevent this.
In those steps, the admin reads the policy again also after `manifest_too_large`, because the older `PUT` can use the new room first.

## 7. Refs

| Method and path | Action | Success |
| --- | --- | --- |
| `GET /-/api/v1/repos/{org}/{repo}/refs` | `Read` on the repository | 200 and a `RefList` |
| `GET /-/api/v1/repos/{org}/{repo}/refs/{ref}` | `Read` on the repository | 200 and a `Ref` |

`Ref` has the fields `name`, `name_raw` and `oid`.
A ref name is bytes and need not be UTF-8 ([Spec 4, Data formats](04-formats.md)).
`name` is the name with each run of bytes that aren't valid UTF-8 replaced by one U+FFFD, and `name_raw` is the exact name in standard base64 with padding.
A client MUST use `name_raw` to address a ref, because two names can have the same `name`.
`oid` is the object ID in lowercase hex, which for an annotated tag is the tag object.

The list returns the refs of the current manifest in byte order of their names, and takes `prefix`, which keeps only the names that start with it, as well as `limit` and `cursor`.
`HEAD` is not a ref in the list, and `default_branch` of the repository names its target.

In the single-ref path, `{ref}` is the full name without its leading `refs/`, and may hold `/`.
A client percent-encodes every byte of the name that isn't an unreserved URI character, `/` excepted.
A name that isn't a ref of the current manifest is 404.

## 8. Browse

| Method and path | Action | Success |
| --- | --- | --- |
| `GET /-/api/v1/repos/{org}/{repo}/tree` | `Read` on the repository | 200 and a `Tree` |
| `GET /-/api/v1/repos/{org}/{repo}/tree/{path}` | `Read` on the repository | 200 and a `Tree` |
| `GET /-/api/v1/repos/{org}/{repo}/last-commits` | `Read` on the repository | 200 and a `LastCommits` |
| `GET /-/api/v1/repos/{org}/{repo}/last-commits/{path}` | `Read` on the repository | 200 and a `LastCommits` |
| `GET /-/api/v1/repos/{org}/{repo}/paths` | `Read` on the repository | 200 and a `PathList` |
| `GET /-/api/v1/repos/{org}/{repo}/blob/{path}` | `Read` on the repository | 200 and the file's bytes |
| `GET /-/api/v1/repos/{org}/{repo}/commits` | `Read` on the repository | 200 and a `CommitList` |
| `GET /-/api/v1/repos/{org}/{repo}/commits/{oid}` | `Read` on the repository | 200 and a `Commit` |
| `GET /-/api/v1/repos/{org}/{repo}/compare` | `Read` on the repository | 200 and a `Comparison`, or a patch |
| `GET /-/api/v1/repos/{org}/{repo}/compare/file` | `Read` on the repository | 200 and the patch of one file |
| `GET /-/api/v1/repos/{org}/{repo}/branches` | `Read` on the repository | 200 and a `BranchList` |
| `GET /-/api/v1/repos/{org}/{repo}/tags` | `Read` on the repository | 200 and a `TagList` |

Browse reads git objects from a copy of the repository that matches the current manifest or a newer one ([Spec 8, Git over HTTP](08-git-http.md), section 4).

That copy can be newer than the manifest that step 3 of section 4 read, and the repository can turn private in between.
If the manifest snapshot the copy matches is not public and step 3 read the repository as public, the server MUST authorize the principal again, with the repository as private, before it reads any object.
A denial or an error from that check answers as in step 4.
Without it, a client authorized on the public state would be served commits pushed after the repository turned private.

### 8.1. Revisions

A browse request names its commit with the `ref` parameter.

- An absent or empty `ref` means the default branch.
- A full ref name, such as `refs/heads/main` or `refs/tags/v1`, means that ref in the manifest the server reads the objects at.
- A 40-character lowercase hex object ID means that object.

A server MUST refuse any other value with 422 before it reads any object.
That includes abbreviated object IDs, short names such as `main`, `HEAD`, and git's revision syntax, such as `main~1`, `main@{1}` and `:/text`.
The object is then peeled to a commit, so an annotated tag means the commit it tags.
A ref that isn't in the manifest, an unborn default branch, an object that doesn't exist and an object that doesn't peel to a commit are 404.

### 8.2. Paths

`{path}` is the path from the root tree, with `/` between names, and a client percent-encodes every byte of a name that isn't an unreserved URI character.
A name may hold any byte but NUL and `/`.
A path is always literal, so `*` names the file `*`.
A server MUST answer 404 for a path that holds NUL, an empty, `.` or `..` name, or a trailing `/`, and MUST NOT redirect it.

### 8.3. Trees

`Tree` has `oid`, `entries` and `truncated`.
Each `TreeEntry` has `name`, `name_raw`, `type`, `mode`, `oid` and `size`.
`name` and `name_raw` follow the rules for ref names in section 7.
`type` is `blob`, `tree` or `commit`, which is a submodule.
`mode` is the octal mode git stores, such as `100644`, `100755`, `120000` for a symbolic link, `040000` or `160000`.
`size` is the blob's length in bytes, and 0 for other types.

Entries are in the order git stores them.
A response holds at most 10,000 entries and at most 8 MiB of them, as `git ls-tree -l -z` prints them, and `truncated` is true when the tree has more.
The count alone doesn't bound the response, because a name can be 4,096 bytes long.
A tree path that names anything but a tree is 404.

#### 8.3.1. Last commits

A file browser shows the commit that last changed each file.
git stores no such thing, so the server walks the history to find it.
That can take seconds in a long history, so it is a request of its own and the tree doesn't wait for it.

`LastCommits` has `oid`, `entries`, `commits` and `truncated`.
`oid` is the tree's object ID.
A ref can move between the request for the tree and this one, and a client that shows them together compares the two IDs.
Each `LastCommitEntry` has `name` and `name_raw`, as in a `TreeEntry`, and `commit_oid`.
`commits` holds each commit that an entry names once, as in section 8.5.

The last commit of an entry is the first one that `git log` lists for its path from the revision.
A merge is the last commit only when its entry differs from the entry in every parent.
A rename counts as a change, and the history under the old name isn't followed.
For a directory, a change to anything below it counts.

margit runs `git last-modified`, which finds all entries in one walk.
Git calls the command experimental, and 2.56.1 aborts on some merges when commit dates aren't strictly increasing.
margit then runs `git log` for each entry that is missing, which gives the same answer more slowly.
It starts no more of them after 2 seconds, and entries that are still missing then make `truncated` true.
It does the same with a git older than 2.54, which lacks the options.

The order of `entries` isn't specified.
A response holds at most 10,000 entries, read from at most 8 MiB of git's output, and at most 8 MiB of commits.
Past any of these, `truncated` is true and the remaining entries are missing.
A path that names anything but a tree is 404.

#### 8.3.2. Paths of all files

A person who knows part of a file's name wants to open it without going through the directories.
A tree has only one level, so a client would need a request for each directory to find it.

`GET /-/api/v1/repos/{org}/{repo}/paths` lists the paths of all files at the revision `ref` (section 8.1).
`PathList` has `paths_raw` and `truncated`.
Each entry of `paths_raw` is the path of a file or a symbolic link from the root, as base64 of its raw bytes.
There is no second form with replaced bytes, as `name` is in a `TreeEntry`, because it would double a large response.
Submodules aren't listed, because the repository doesn't have their content.

Paths are in the order git stores them.
A response holds at most 100,000 paths and at most 8 MiB of them, counted before base64.
The server also reads at most about 13 MiB of git's output, in which submodules count too.
`truncated` is true when the server stopped at one of these bounds, and files after the last path can be missing.
A list can't be continued from there.
The list is made for each request, without an index.

A server older than this route answers 404.

### 8.4. Files

A file response is the blob's bytes, with `Content-Length`.
`HEAD` answers the same headers without the body.
A path that names a tree or a submodule is 404.

A branch can move between two requests, so a client that asks for a file and then for its commit can get two versions.
The response therefore names the commit in the header `Margit-Commit-Oid`, as a 40-character lowercase hex commit ID.
A server MUST send `Margit-Commit-Oid` exactly once with every file, and MUST take its value from the commit that it read the file from.
An error doesn't have the header.
A server from before this header doesn't send it, so a client can't rely on it.

A symbolic link is answered as the blob git stores for it, which holds the link's target.

The server picks the content type from the first 8,000 bytes, and never from the name, a sniffer or a request header.

| First 8,000 bytes | Headers |
| --- | --- |
| No NUL, and valid UTF-8 apart from a sequence that the 8,000th byte cuts off in a longer file | `Content-Type: text/plain; charset=utf-8` |
| Anything else | `Content-Type: application/octet-stream` and `Content-Disposition: attachment` |

A file that names itself `index.html` is still text, so a browser that opens it neither renders nor runs it, together with the headers of section 3.3.
If reading the file fails after the headers are sent, the server MUST close the connection without completing the body, so a client never takes part of a file for all of it.

### 8.5. History

`Commit` has `oid`, `parents`, `author`, `committer` and `message`.
`parents` holds object IDs in the order the commit stores them.
`author` and `committer` are each a `Signature` with `name`, `email`, `time` and `tz_offset`.
`time` is Unix seconds and `tz_offset` is the offset as git stores it, such as `+0200`, because git accepts times that an RFC 3339 timestamp can't hold.
`name`, `email` and `message` have each run of bytes that aren't valid UTF-8 replaced by one U+FFFD.

The list walks the history of `ref` (section 8.1) in git's default order, newest first, and takes `limit` and `cursor` (section 3.4).
With `path`, it returns only the commits that change that path.
`path` is a literal relative path, and a server MUST refuse with 422 a `path` that holds NUL, starts or ends with `/`, or has an empty, `.` or `..` name.
A page holds at most 8 MiB of commits, because git doesn't limit the length of a message.
A commit larger than that is 422, on its own and as the first of a page.
A client can read past it by starting a new list at one of its parents.
A page's `Link` names the commit the walk started at, so a ref that moves between pages doesn't change the pages that follow.

`{oid}` MUST be a 40-character lowercase hex object ID, and is otherwise 422.
An object that isn't a commit, an annotated tag included, is 404.

Both routes take `signatures` (section 8.8).

### 8.6. Compare

Compare takes `base` and `head`, each a revision as in section 8.1, and shows what `head` adds to `base` since their merge base.
Commits with no common ancestor are 404.

`Comparison` has `base_oid`, `head_oid`, `merge_base`, `ahead_by`, `behind_by`, `commits`, `files` and `truncated`.
`base_oid` and `head_oid` are the commits that `base` and `head` resolved to, both in the one manifest the server reads the objects at.
A branch can move right after the response, so a client that wants the same comparison again, or its patch, sends these two IDs and not the branch names.
The other fields describe the comparison of these two commits.

A server older than `base_oid` and `head_oid` leaves them out.
A client that relies on them MUST refuse a comparison in which either one is missing or isn't a 40-character lowercase hex object ID, because it can't tell which commits were compared.
It MUST also refuse one that differs from the commit ID the client sent for that side, because the comparison is then of other commits.
The ID of an annotated tag resolves to the commit it tags (section 8.1), so such a client sends commit IDs or full ref names.

`ahead_by` counts the commits in `head` that aren't in `base`, and `behind_by` the commits in `base` that aren't in `head`.
`commits` holds the commits ahead, newest first, at most 250 and at most 8 MiB of them.
`files` holds the files that differ between the merge base and `head`, in path order, at most 300, with renames found.
`truncated` is true when either list holds fewer than there are.
A client SHOULD refuse a comparison with more than 250 commits or 300 files at the first one over, because a small response with many empty objects can take many times its size in memory.

Each `FileChange` has `path`, `path_raw`, `old_path`, `old_path_raw`, `status`, `additions` and `deletions`.
`status` is `added`, `modified`, `deleted`, `renamed` or `type_changed`.
`old_path` is the path before a rename, and empty otherwise.
`additions` and `deletions` count lines, and are -1 for a binary file.
The paths follow the rules for ref names in section 7.

A registration names the repository's review marker (section 4.5), so a forge has to learn it before it registers a pull request.
It also has to know when storage can't register at all, because a pull request can then still be opened without independent review.
With the query parameter `review=true`, `Comparison` therefore also has `review` for a signed-in caller, an object with the fields `marker`, `source_seq` and `target_seq`.
The parameter has no effect on a patch, which has no field for it.
None of the three is secret, and the write-ahead log shows them to the same callers (section 9).

| Repository in the manifest that `base` and `head` were resolved in | `marker` |
| --- | --- |
| It has no `review`, because review was never enabled | null |
| `through_seq` differs from `seq` | null |
| The server holds a `restored-` marker for it | null |
| Any other repository with `review` | The marker in `review` |

The first three rows can't register a pull request.
After a restore, the second and the third stay that way ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.1).
The last row includes a server that holds no marker for the repository, or another `initial-` marker.
Such a server refuses registrations, but an operator can correct its configuration, and null would make that mistake look like the end of review.
A pull request opened without registration in the meantime could never get independent review.

- A server MUST answer 422 to a `review` parameter with any value but `true`, or one given more than once, because a client that misspells it would otherwise take the answer for one of an older server.
- A server MUST leave `review` out when the request doesn't ask for it, because it would otherwise push an unchanged comparison over the size limit of a client that doesn't need it.
- A server MUST leave `review` out for an anonymous caller, also when the request asks for it, because reading the marker in the write-ahead log needs a signed-in caller too.
- For every signed-in caller that asks for it, a server MUST send `review` with the marker that the table gives.
- A server MUST take the marker from the manifest that it resolved `base` and `head` in, and MUST NOT send the one that it holds itself, because the two differ after a restore or a mistake in its configuration.
- A client that asks for `review` MUST refuse a comparison without it and MUST NOT take it for a null marker, because a server older than the parameter ignores it, and an anonymous caller gets none.
- It MUST also refuse a comparison in which `review` isn't an object, or in which `marker` is missing or is neither null nor `initial-` and a ULID, because it would otherwise take a damaged answer for one that says review is off.
- A client that asks for `review` MUST NOT take a comparison over its size limit for a sign that a branch moved, because `review` counts toward the limit and can push an unchanged comparison over it.
  margit's client reads at most 16 MiB, `review` included.

Two equal tips don't show that a branch stayed where it was, because it can move away and back.
`source_seq` is therefore the `seq` of the last update of the ref that `head` names, and `target_seq` that of the ref that `base` names.
They come from the ref records of the review index ([Spec 4, Data formats](04-formats.md), section 3.5.1).
For a ref that hasn't moved since review was enabled, the value is the `seq` at which it was enabled.
An empty `base` or `head` names the default branch.

A value is null when the server doesn't know it, which is the case when `marker` is null, when the revision is an object ID, or when the server can't read the record.
The last case is no error, because a client that opens a pull request needs only the marker, and storage checks the index again when it registers.
A server older than the two fields leaves them out.

- A server MUST take `source_seq` and `target_seq` from the review index that the manifest in which it resolved `base` and `head` names, because a value from another manifest can belong to another tip.
- A server MUST send null for a value that it doesn't know, and MUST NOT refuse the comparison or change `marker` because of it.
- A client MUST take a value that is null or missing as unknown, and MUST NOT take it for a branch that hasn't moved.
- A client that asks for `review` MUST refuse a comparison in which `source_seq` or `target_seq` is present and is neither null nor an integer from 1 to 2^64 - 1, because it would otherwise take a damaged answer for one from a server that doesn't know the value.

A marker in the answer doesn't promise that a registration succeeds.
Storage checks it again in every attempt.

A request whose `Accept` header lists `text/plain` gets the patch from the merge base to `head` instead, as `text/plain; charset=utf-8`, in git's patch format with renames found.
A patch over 10 MiB is 422.
A server MAY treat a large file as binary, in the file list and in the patch, so that comparing it doesn't hold both versions in memory.
The patch can hold bytes that aren't UTF-8, because it holds the files' bytes.

A patch doesn't name the commits it starts and ends at.
It starts at `base` only if `base` is an ancestor of `head`, and otherwise at an older commit.
It ends at the commit that `head` resolves to, which for the ID of an annotated tag is the commit it tags.
The response therefore names the first commit in the header `Margit-Merge-Base` and the last in `Margit-Head-Oid`, each as a 40-character lowercase hex commit ID.
A server older than the headers leaves them out.

- A server MUST send `Margit-Merge-Base` and `Margit-Head-Oid` exactly once each with every patch, the patch of one file (section 8.6.1) included, and MUST take their values from the comparison that made the patch, because a client can't tell from the patch that it is between other commits than `base` and `head`.
- A server MUST NOT send either header with an error, because an error shows no patch.
- A client that shows a patch as that of a pull request version MUST refuse it unless the response has exactly one `Margit-Merge-Base` with the version's merge base and exactly one `Margit-Head-Oid` with its source commit, because a reviewer could otherwise approve another change than the patch shows.
  Other patches, such as that of one commit from its first parent, need no such check, because nobody approves them.

Compare takes `signatures` (section 8.8), which has no effect on a patch.

#### 8.6.1. The patch of one file

The patch of a large change is slow to load, and past 10 MiB there is none.
A client that shows a change file by file asks for each patch when a reader opens the file.

`GET /-/api/v1/repos/{org}/{repo}/compare/file` takes these parameters.

| Parameter | Value |
| --- | --- |
| `base` | A 40-character lowercase hex commit ID |
| `head` | A 40-character lowercase hex commit ID |
| `path` | The file's `path_raw` from its `FileChange`, as percent-encoded bytes |
| `old_path` | Only for a renamed file, its `old_path_raw`, which differs from `path` |

Both paths are literal and follow the rules for `path` in section 8.5, but can't be empty.
Each is at most 4,096 bytes long after percent-decoding, because an operating system limits the length of an argument to git.
Ref names aren't accepted, because a branch that moves between two files would mix two changes.

- A server MUST refuse with 422 a query that lacks `base`, `head` or `path`, that gives any of the four parameters more than once, or that holds a value of another form, because a guess at the intended value could show another change.
- A server MUST compare the paths byte for byte with git's own list of the change before it makes the patch, and answer 404 unless `path`, with `old_path` if given, matches exactly one changed file and nothing else.
  A path that names a directory would otherwise return the files under it.
- With `old_path`, a server MUST also answer 404 unless git lists that rename in the whole change from the merge base to `head`, because git can pair two files differently when it sees only those two.
- A server MUST bound the list of the whole change that it reads for a rename, and answer 422 when the list is longer, because a list that was cut can't show that the rename isn't in it.
  margit's bound is 8 MiB, as `git diff --name-status -z` prints the list.
- A server MUST answer 422 when the patch is over 1 MiB, and MUST NOT send part of it, because a patch has no field that says it was cut.

The response is the patch from the merge base of `base` and `head` to `head`, as `text/plain; charset=utf-8`, whatever the `Accept` header lists.
It has the format of the full patch, can hold bytes that aren't UTF-8, and can show a large file as binary.
The headers `Margit-Merge-Base` and `Margit-Head-Oid` name the merge base and `head`, as in section 8.6.
A client SHOULD send `Accept: text/plain`.

A commit that doesn't exist, an ID that names another object, an annotated tag included, and commits with no common ancestor are 404.
Without `old_path`, the server looks only at `path`, so the new name of a renamed file is an added file and its old name a deleted one.
A file that a directory of the same name replaced, or the reverse, is 404 under that name if the directory holds a file or a submodule at any depth, because the name then matches those entries too.
For the same reason, a rename between a path and a path under it, such as `a` to `a/b` or `a/b` to `a`, is 404.
The full patch shows such a change.
A commit can also store a directory that holds neither, and git doesn't list it.
A file that such a directory replaced is a deleted file, and a file that replaced one is an added file.

The route has a path of its own because a server that doesn't know it answers 404.
A new parameter on `compare` would be ignored by an older server, which would send the full patch.
An operator upgrades every pod before turning on a client that needs the route.

### 8.7. Limits

A server MAY bound the time a browse request spends reading objects and sending a file.
Past the bound, a request whose headers aren't sent yet is 503, and a file response that is still sending is cut off as in section 8.4.

Browse runs git against the pod's copy of the repository, as a fetch does, and shares the pod's read slots with fetches ([Spec 8, Git over HTTP](08-git-http.md), section 8.3).
A browse request MUST take a read slot for its git commands, after it holds the repository's shared lock and the copy is reconciled, and MUST release it when they finish.
A request that gets no slot within 30 seconds, or before the bound above ends, is 429 with `Retry-After: 10`, and the server MUST close the connection.

Every response except a file is built in memory before the server sends it, and it stays there until the client has read it.
The read slot is free by then, so it doesn't limit how many responses wait for slow clients.
A server MUST bound the total size of the responses over 64 KiB that wait at once, on every route.
margit's bound is 256 MiB per pod.
A response that would pass the bound is discarded, and the request is 429 with `Retry-After: 10` on a closed connection.
It doesn't wait for room, because it would use the memory while it waited.
Responses of 64 KiB or less always go out.

### 8.8. Signatures and tags

The history, commit and compare routes take `signatures=true`.
Each `Commit` in the answer then has `signature`, a `SignatureResult`.
Without the parameter nothing is checked, and `signature` is missing.

- A server MUST answer 422 to any other value of `signatures`, and to more than one.
- A link to the next page MUST keep `signatures=true`.

A server older than the parameter ignores it.
A client MUST take a missing `signature` to mean that nothing was checked.

`SignatureResult` has `state`, one of the states of [Spec 7, Signatures](07-signatures.md#101-states).
The other fields are missing where they don't apply.

| Field | Present for | Content |
| --- | --- | --- |
| `fingerprint` | `verified` and `unknown_key` | The key's fingerprint, as in a `SignerKey` |
| `algorithm` | `verified` and `unknown_key` | The SSH key type |
| `account_id` | `verified` | The account that registered the key |

- A server MUST NOT send `account_id` to an anonymous caller.
  It links all the keys of one person, and a reader of a public repository doesn't need that.

`GET /-/api/v1/repos/{org}/{repo}/tags` lists the refs under `refs/tags/`.
It takes `prefix`, `limit` and `cursor` as the refs do (section 7), and the prefix is that of the full name.
The refs come from the manifest that the server reads the objects at.

`Tag` has `name`, `name_raw`, `oid` and `signature`, whose fields are those of a `Ref` and a `SignatureResult`.
An annotated tag also has `target_oid`, the object that it names directly, and `tagger`, a `Signature` as in section 8.5.
`tagger` is missing if the object has none or one that git couldn't have written.

- A server MUST bound the bytes of the objects that it reads for one request, and report `unavailable` for the objects past the bound.
  margit's bound is 8 MiB.
  A tag object counts once for each ref that names it, because each of them needs a check of its own.
  A tag past the bound has no `target_oid` and no `tagger`.

margit uses a copy of the signer keys that it revalidates once it is 10 seconds old.
A key can therefore count for up to 10 seconds after its removal, on a pod that didn't make the change.
If the keys can't be read within 2 seconds, the answer has `unavailable` in the results and is otherwise the same.

### 8.9. Branches

A list of branches is more useful when it shows how old each one is, and the refs (section 7) don't say.
Reading each commit with a request of its own would take one request per branch.

`GET /-/api/v1/repos/{org}/{repo}/branches` lists the refs under `refs/heads/` with the commits that they name.
It takes `prefix`, `limit` and `cursor` as the refs do (section 7), and the prefix is that of the full name.
The refs come from the manifest that the server reads the commits at, so a branch and its commit always match.

`BranchList` has `branches` and `commits`.
`branches` holds a `Ref` for each branch, in byte order of the names.
`commits` holds each commit that a branch names once, as in section 8.5, and a client finds a branch's commit by the branch's `oid`.

The server reads at most 8 MiB of commits, in the order of `branches`, and counts them before they are escaped as JSON.
The first commit that passes the bound and all commits after it are missing, and their branches are still listed.
A client can read a missing commit on its own, unless that commit alone passes the bound (section 8.5).
A branch that names an object other than a commit, which a push can't create, has no commit with its `oid`.
A client ignores a commit whose `oid` no branch has.

A server older than this route answers 404, and a client then lists the refs instead.

## 9. Write-ahead log

A repository's write-ahead log is the signed record of every change to it ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).
The API lets a reader see that record, so a question like "who moved `main`, and when" has an answer that doesn't depend on trusting the server's memory.
Each entry names the subject that acted, the ID of its token and the ID of the request.
A public repository's readers need not learn those, so both routes need a signed-in caller as well as `Read` (section 4, step 2).

| Method and path | Action | Success |
| --- | --- | --- |
| `GET /-/api/v1/repos/{org}/{repo}/wal` | Signed in, `Read` on the repository | 200 and a `WALEntryList` |
| `GET /-/api/v1/repos/{org}/{repo}/wal/{seq}` | Signed in, `Read` on the repository | 200 and a `WALEntry` |

The list starts at the manifest the request read and returns entries newest first.
It walks the manifest's entries, then the checkpoint chain, because compaction moves entries into checkpoints and keeps every one ([Spec 5, The write-ahead log and commit protocol](05-wal.md)).
It takes `limit` and `cursor` (section 3.4).
The cursor is the decimal sequence number to continue below, so a page is the same whether or not a compaction ran since the last one.
A page ends before the entry that would take the stored size of its entries past 8 MiB, but it always holds at least one, because one push can update tens of thousands of refs.
A cursor that isn't an integer from 1 to the manifest's `seq` is 422.
In the single-entry path, `{seq}` is a decimal from 1 to the manifest's `seq`, and anything else is 404.

A server MUST read each entry as [Spec 5, The write-ahead log and commit protocol](05-wal.md) requires of any reader.
It checks the size and SHA-384 hash the descriptor records, both signatures, and the repository ID and sequence number inside the signed entry.
An entry that fails a check, or a chain that skips a sequence number, fails the request with 500, and the server logs it.
A server MUST NOT skip such an entry, because a log with a silent hole tells the reader something false.

`WALEntry` has these fields.

| Field | Content |
| --- | --- |
| `entry_id` | The entry ID (section 9.1) |
| `repository_id` | The `repo_id` inside the signed entry |
| `seq` | The sequence number |
| `time` | The writing pod's clock when it wrote the entry |
| `actor`, `actor_token_id`, `request_id` | Who caused the change, empty in entries written before margit recorded them. In the cancellation of a merge and the registration of an automatic version, `actor` is the text `forge` and `actor_token_id` is empty |
| `key_ids` | The IDs of the keys that signed the entry |
| `push` | `updates`, the ref updates, each with `ref`, `ref_raw`, `old_oid` and `new_oid` |
| `create_repository` | `org`, `name` and `default_branch` |
| `set_default_branch` | `old` and `new` |
| `set_visibility` | `old` and `new`, each `public` or `private` |
| `enable_review` | `marker`, the review marker of the repository ([Spec 4, Data formats](04-formats.md), section 4.7) |

Exactly one of `push`, `create_repository`, `set_default_branch`, `set_visibility` and `enable_review` is set, except in seven cases where none is.
The first is an entry body this server doesn't know.
The second is a registration, `RegisterPullRequest` or `RegisterVersion` ([Spec 4, Data formats](04-formats.md), section 4.8).
The third is an approval or its withdrawal, `Approve` or `Withdraw` (section 4.9 there).
The fourth is the cancellation of a merge, `CancelMerge` (section 4.11 there).
The fifth is a `SetRefPolicy` entry, because `WALEntry` has no field for one yet.
The sixth is a `ReportCheck` entry (section 4.12 there).
The seventh is the registration of an automatic version, `RegisterAutomaticVersion` (section 4.13 there).
`ref` and `ref_raw` work as `name` and `name_raw` of a ref (section 7).
`old_oid` is empty for a new ref and `new_oid` for a deleted one.
`WALEntry` leaves out the `actor_account_id` of the stored entry.
Branch names in `create_repository` and `set_default_branch` have each run of bytes that aren't valid UTF-8 replaced by one U+FFFD.

Storage commits a registration before the forge publishes the pull request or version, and the forge may never publish it.
Storage can't tell the two cases apart, so the log hides the content of every registration ([ADR 0090](../adr/0090-browser-review-actions.md#registration-and-retries)).
An approval or a withdrawal names a registered version, so the log hides its content too.
So do a merge and its cancellation, and their bindings also name the forge client.
The signed `actor` of a cancellation holds the client ID too ([ADR 0101](../adr/0101-forge-cancellation-actor.md#wal-read)).
A merge still moves a ref, which every reader of the repository can see, so it appears as a `push` with its one update and nothing that marks it as a merge.

- A server MUST NOT return the pull request ID, version ID, refs or commits of a registration in a `WALEntry`.
- A server MUST NOT return any field of an `Approve` or a `Withdraw` in a `WALEntry`.
  The entry's own `actor` and `actor_token_id` stay visible, although an approval repeats them.
- A server MUST NOT return any field of `Push.certificate` in a `WALEntry`.
- A server MUST NOT return any field of `Push.merge` or of a `CancelMerge` in a `WALEntry`.
  The ref update and the `actor` of a merge stay visible, although the binding repeats them.
  So does the entry's own `repository_id`.
- A server MUST return `forge` as the `actor` of a `CancelMerge`, to every caller including a host admin.
- A server MUST NOT put the client ID or a value of the binding, except the repository ID, in an error, a log line or a verify report about a `CancelMerge`.

The entry still appears with its other fields, because leaving it out would be a silent hole.
A reader therefore learns that the `actor` changed something at that `time`, and can guess that it was one of these.
The entry of a cancellation shows that a forge cancelled a merge, but not which forge or which merge.
An operator finds both in the signed entry in the bucket.

A forge can also register a version by itself, without a person ([ADR 0112](../adr/0112-automatic-pull-request-versions.md#formats)).
That entry is a registration, and its signed `actor` holds the client ID, so the log hides both.

- A server MUST NOT return any field of a `RegisterAutomaticVersion` in a `WALEntry`.
- A server MUST return `forge` as the `actor` of a `RegisterAutomaticVersion`, to every caller including a host admin.

In the log of a manifest below version `5` such an entry is damage ([Spec 4, Data formats](04-formats.md), section 4.13).
An answer that showed it would present a damaged log as an ordinary one.

- A server MUST fail a WAL read with 500 if it reads a `RegisterAutomaticVersion` and the manifest's `schema_version` is below `5`.

This affects a request for the entry itself or for a page that would hold it, and other requests still succeed.
If it is the newest entry, every WAL read fails, because the server checks that entry before it accepts the manifest ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 2.1).

A check result counts only while the review markers match and the review index is complete ([ADR 0098](../adr/0098-required-status-checks.md#reporter-and-report)).
WAL read checks neither, so a result in the log could look current after a restore.

- A server MUST NOT return the commit of a `ReportCheck` or any value of its result in a `WALEntry`, apart from the entry's own `actor`, `actor_token_id` and `seq`.

### 9.1. Entry IDs

A reader that follows the log stores the sequence number of the last entry it applied.
After a restore of the manifest, the next change reuses a sequence number, and the number alone no longer says which entry the reader applied.
`entry_id` tells the two entries apart ([ADR 0115](../adr/0115-wal-entry-id.md)).

An entry ID is `v1:` followed by 96 lowercase hexadecimal digits, the SHA-384 of the entry's signatures.
The hash covers the `value` of every `Signature` in `SignedEntry.signatures`, in stored order, and before each value its length in bytes as a 4-byte big-endian integer.
It covers no other field, because the API hides some of the signed ones and the ID must not depend on them.

- A server MUST compute `entry_id` over every signature in the entry, including those that verification skips.
  An ID over the verified ones only would change with the trusted keys.
- A server MUST return the same `entry_id` for the same stored entry on both routes.
- A server MUST NOT return or log the `value` of an entry's signature.
- A server MUST NOT change what the `v1:` form is computed from, because readers store IDs.
  Another derivation takes another prefix.

Compaction, key rotation and an endorsement leave the stored entry as it is, so its ID stays too.
Any change to the values or their order gives another ID, even if the signed bytes are the same.

As an example, two signatures with the ASCII values `first` and `second` give this ID.

```text
v1:dd165dcaee866a5585f59822fe6de0f07d6430df056865a679071e91d6db4d4999247264fe6a903cb3c971795ea89741
```

A reader compares both `repository_id` and `entry_id` of the entry at its cursor with the values that it stored.
An equal ID covers that entry and says nothing about the others.

A 404 for the entry doesn't show that the log is shorter now, because a missing repository gives 404 too.
A list with `limit=1` returns the newest entry, which shows the repository and its last `seq` in one answer.

A server older than these two fields leaves them out.
A reader MUST treat a missing `entry_id` or `repository_id`, or an `entry_id` with a prefix it doesn't know, as a failure to compare and not as another entry.

## 10. Audit log

The audit log records host actions, such as issuing a token or creating an organization, as signed events under `audit/` ([Spec 11, Audit log](11-audit-log.md)).
Those actions belong to the host, so reading the log takes `HostAdmin`.

| Method and path | Action | Success |
| --- | --- | --- |
| `GET /-/api/v1/audit` | `HostAdmin` on the host | 200 and an `AuditEventList` |
| `GET /-/api/v1/audit/{id}` | `HostAdmin` on the host | 200 and an `AuditEvent` |

Nothing names an event, so the list lists `audit/` and returns the objects in key order.
An object at the key `audit/` itself, which some bucket consoles write for a folder, is not in the list, because it has no ID to page past.
An event's key is its ULID, and a ULID starts with its time, so for events key order is time order, oldest first.
The list takes `limit` and `cursor` (section 3.4).
The cursor is the key, without `audit/`, of the last object a page returned, and the next page lists from just after it.
A server SHOULD start the listing at that key, so a reader that follows the log doesn't list it from the start for every page ([Spec 2, The object store contract](02-object-store.md)).

`since`, an RFC 3339 time, starts the list at the first event in the same millisecond or later, because a ULID holds milliseconds.
So a page can begin with events from earlier in that millisecond.
A `since` before 1970 starts at the beginning, and one that doesn't parse is 422.
A `cursor` takes precedence over `since`, and `Link` carries only the cursor.

A server MUST read each object as [Spec 11, Audit log](11-audit-log.md) requires, which checks the size, both signatures and the ID.
An object that fails one of those checks is in the list as an `AuditEvent` with `corrupt` set, and with `id` set to its key without `audit/`, and nothing else.
An operator then sees that the object is there, and a junk object at any key can't stop audit reads.
Any other failure, such as a store error while reading the object or the signing keys, fails the request with 500.
A server MUST NOT show an event as corrupt because of such a failure, because the event may be valid.
An object that disappears between the list and the read fails the request too, because events are never deleted.

In the single-event path, `{id}` MUST be a ULID, and anything else is 404.
A ULID with no object is 404, and a corrupt object is 200 with `corrupt` set, as in the list.
A corrupt object at a key that isn't a ULID shows only in the list.

`AuditEvent` has these fields.

| Field | Content |
| --- | --- |
| `id` | The event's ULID, or a corrupt object's key without `audit/` |
| `time` | The writing pod's clock when it wrote the event |
| `actor`, `actor_token_id`, `request_id` | Who acted, as [Spec 11, Audit log](11-audit-log.md) defines them |
| `key_ids` | The IDs of the keys that signed the event |
| `corrupt` | Set for an object that fails its checks |
| `token_issued` | `token_id`, `subject`, `scopes` and `expires` |
| `token_revoked` | `token_id` for one token, or `subject` and `before` for a subject |
| `signing_key_added` | `key_id` and `algorithm` |
| `organization_created` | `org_id` and `name` |
| `signing_key_revoked` | `key_ids` and `before` |
| `session_grant` | `session_id`, `subject`, `scopes`, `writable` and `expires` |
| `session_end_requested` | `session_id` and `subject` |
| `review_grant` | `token_id`, `subject`, `scopes`, `expires` and `purpose` as the protobuf enum name, or as a string holding its decimal number, such as `"3"`, if this server doesn't know the value |
| `account_directory_intent` | `directory_id`, `epoch`, `generation`, `writer_token` in lowercase hexadecimal and `mutation` as the protobuf enum name. Only a bind includes `issuer` and `subject`. Only a bind, a suspension or a reactivation includes `account_id`. |
| `signer_key_added`, `signer_key_removed` | `fingerprint`, `algorithm`, `account_id`, `directory_id` and `generation` |
| `signer_keys_initialized`, `signer_keys_signed` | `directory_id` and `generation` |
| `signer_keys_restored` | `directory_id`, `generation`, `copy_sha256` in lowercase hexadecimal and `removed_fingerprints` |
| `ssh_login_keys_changed` | `operation` as the protobuf enum name or the decimal string of an unknown value, `directory_id`, `epoch`, `generation`, `grant_expires` and `scopes`. A change to one key also gives its `fingerprint` as in a `SignerKey`, `algorithm` and owner's `account_id`. |
| `ssh_login_issued` | `token_id`, `subject`, `scopes` and the confirmation cookie's `expires` |
| `ref_policy_grant` | `subject`, `account_id`, `token_id`, `org`, `repo`, `repo_id`, `issued_at` and `expires` |

At most one of the bodies is set, and none is set for a corrupt object or a body this server doesn't know.

In `ssh_login_keys_changed`, `grant_token_id` identifies the proposed grant or the grant being revoked ([Spec 11, Audit log](11-audit-log.md#33-bodies)).
Without a grant the field is absent and `grant_expires` is null.
The array `scopes` gives the proposed Git scopes on add or renewal and is empty otherwise.

A server MUST report the cookie's expiry and exact reduced Git scopes in `ssh_login_issued`, with `[]` for listing and revocation only.
The cookie and a grant made with it share the same token ID for revocation, but the grant can outlive the cookie.

A server MUST report all eight fields of a recognized `ref_policy_grant` body, including the revocable `token_id`.
The reader returns absent timestamps as null.
This release does not issue the grant.

The scopes in `session_grant` all say `read`, so `writable` shows an administrator which of them the person could also write.
It holds the stored event's ascending zero-based positions in `scopes` ([Spec 11, Audit log](11-audit-log.md)).
It is empty for a session that wasn't created with write, and for an event from before the field existed.

A server MUST include `account_id` in the intent of a bind, a suspension or a reactivation, because an administrator who revokes a leaked token has to find the accounts it changed.

## 11. Tokens

A host admin issues service-account tokens and revokes tokens by ID or subject here, as the offline tool does ([Spec 9, Authentication and authorization](09-auth.md)).
Both routes check `HostAdmin` on the host.

| Method and path | Body | Success |
| --- | --- | --- |
| `POST /-/api/v1/tokens` | `IssueTokenRequest` | 201 and an `IssuedToken` |
| `POST /-/api/v1/revocations` | `RevokeRequest` | 200 and a `Revocation` |

`IssueTokenRequest` has `name`, `scopes` and `ttl_seconds`, the token's lifetime in whole seconds.
The token's subject is `serviceaccount:<name>`, and `name` follows the organization name rules ([Spec 6, Names and repository creation](06-names.md)).
Each scope MUST be a repository scope ([Spec 9, Authentication and authorization](09-auth.md), section 8.2).
A server MUST refuse `host:admin` in `scopes`, because a leaked admin token could otherwise mint its own replacement, and revoking the leaked token's subject wouldn't end the access.
Only the offline tool issues `host:admin`.
`ttl_seconds` MUST be positive and at most 366 days.
A bad name, scope or `ttl_seconds`, or a token whose encoding would be over 4 KiB, is 422.

The server records the `TokenIssued` audit event before it answers, and if that write fails, the request fails and returns no token ([Spec 11, Audit log](11-audit-log.md)).
`IssuedToken` has `token`, `id` and `expires`.
The response is the only copy of the token.
A server without an issuing key answers 501 ([Spec 9, Authentication and authorization](09-auth.md), section 5).

`RevokeRequest` holds exactly one of `token_id` and `subject`.
`token_id` MUST be a ULID.
`subject` MUST have the shape of a subject that the offline tool accepts, which is `serviceaccount:<name>`, `oidc-<issuer key>:<sub>` or `oidc:<sub>`.
A request with both is malformed, and is 400.
A request with neither, an invalid `token_id` or an invalid `subject` is 422.
A subject revocation revokes every token of the subject issued before `before`, which the `Revocation` returns, and which lies a little in the future to cover clock skew ([Spec 9, Authentication and authorization](09-auth.md), section 6).
For a single token, `before` is null.
Each pod refuses a revoked token once it next revalidates its copy of the revocations, within 10 seconds plus one bucket GET.

The server checks the shape of the subject, so a valid issuer key from another deployment can pass that check.
A human subject includes the key of the exact configured issuer and the `sub` for one client ([Spec 9, Authentication and authorization](09-auth.md), section 3).
The cutoff also applies to an ID token issued before `before` that the person has yet to exchange (section 7.2 of that spec).
Such a token leaves no issuance event in storage's audit log until the exchange.

The audit events of both routes name the caller's subject, token ID and request ID as the actor.

## 12. Verify

A repository's stored objects are read in full only when someone needs them, so damage to an old pack or WAL entry can sit unnoticed for years.
Verify reads everything a repository's manifest names, now, and reports what fails a check.

| Method and path | Action | Success |
| --- | --- | --- |
| `POST /-/api/v1/repos/{org}/{repo}/verify?git=` | `HostAdmin` on the host | 200 and a `VerifyReport` |

`git` is `true` or `false`, the default, and `true` adds the git check of section 12.1.

The check comes before the lookup, as for every host route, so a repository without a name claim is 404 only for a host admin.
Verify uses POST because one call can read gigabytes.
The server sets no time bound on it, and the client sets its own timeout.

1. Verify reads the manifest once.
   A manifest that is missing, isn't a manifest, or has invalid refs or an invalid default branch is the only problem, and verify stops there.
1. It walks the WAL from the manifest's `seq` down to 1, through the checkpoint chain, as WAL read does (section 9).
   It reads each entry with every check of [Spec 5, The write-ahead log and commit protocol](05-wal.md), and each checkpoint with its size and hash.
   Every sequence number from `seq` down to 1 MUST appear exactly once.
   A server MUST report a manifest whose `seq` is 0 as a problem keyed by the manifest, because every repository has its `CreateRepository` entry at `seq` 1 ([Spec 4, Data formats](04-formats.md), section 4.4).
   A number in the wrong place, or a chain that ends above 1, is a problem keyed by the manifest or checkpoint that holds the break, and the walk goes on from the entry it found.
   A checkpoint that fails ends the walk, because the entries below it can't be found.
   A server MUST report a problem keyed by the entry at the manifest's `seq` when the manifest's `review`, or its absence, doesn't match that entry's `review_sha384` ([Spec 4, Data formats](04-formats.md), section 4.2).
   A server MUST report a problem keyed by the entry at the manifest's `seq` when the manifest's `ref_policy`, or its absence, doesn't match that entry's `ref_policy_sha384` ([Spec 4, Data formats](04-formats.md), section 4.2).
   The replay below goes on after either problem.
   A server MUST report every `RegisterAutomaticVersion` entry it reads as a problem keyed by that entry when the manifest's `schema_version` is below `5` ([Spec 4, Data formats](04-formats.md), section 4.13).
   The replay goes on after this problem too.
   Verify doesn't compare `review_sha384` in older entries, and it can't tell when the entry at the manifest's `seq` was replaced by a signed one with the same state and no `review_sha384`.
   The replay below compares `ref_policy_sha384` in every entry it reaches.
   It still can't tell when the entry that set the current policy, at the manifest's `seq`, was replaced by a signed one with the same state and no `ref_policy_sha384`, if the manifest lost its `ref_policy` too and had none before.
1. As soon as the walk has checked the entry at the manifest's `seq`, verify checks the review index.
   A push reads only the nodes on the paths to its own records, so damage elsewhere in the index can go unnoticed until a lookup needs it.
   A server MUST read every node of the review index when the manifest's `review` matches the entry at its `seq`, and MUST report a node that is missing or breaks a rule as a problem keyed by that node ([Spec 4, Data formats](04-formats.md), section 3.5.5).
   A server MUST NOT read a node when they don't match or that entry fails a check, because nothing else shows that the `root` is the one a pod committed.
   A `RegisterAutomaticVersion` under a manifest below version `5` fails such a check, even if its `review_sha384` matches.
   If several entries have that `seq`, only the last one counts, as it does for a pod that reads the manifest.
   A pod finds that entry by its key, so a key counts only if it has `seq` with exactly 20 digits.
   The check ends at the first bad node, because the nodes below it can't be found, so one report names at most one node.
   The walk of the WAL then goes on.
   An index whose `through_seq` is below the manifest's `seq` is no problem, and its nodes get the same check.
   Verify walks the tree of the manifest it read at the start, and a commit during the walk can replace nodes of that tree.
   A server MUST report a missing node even if a commit may have replaced it, because the nodes below it were never checked.
   The problem says that verify couldn't check the index it started with, and it doesn't say why the node is missing.
   Garbage collection keeps a replaced node for at least 7 days, apart from clock errors ([Spec 3, Bucket layout](03-bucket-layout.md), section 7.2), so only an unusually long run can miss a node for that reason.
   An operator SHOULD run verify again before treating a missing node as lost, because a new run checks the index that the manifest names then.
   Without `review`, verify sends no request for this step.
1. During the walk, it replays the entries backward from the manifest's refs, default branch and visibility, undoing each entry ([ADR 0052](../adr/0052-signed-state-hash.md)).
   Before it undoes an entry that carries `state_sha384`, the state MUST hash to it ([Spec 4, Data formats](04-formats.md), section 4.2).
   A push requires each ref at its `new_oid` and sets it to `old_oid`, where an empty OID means the ref is absent.
   `SetDefaultBranch` and `SetVisibility` require the field at `new` and set it to `old`.
   `EnableReview`, `RegisterPullRequest`, `RegisterVersion`, `Approve`, `Withdraw`, `CancelMerge`, `ReportCheck` and `RegisterAutomaticVersion` change neither these three nor the policy, so there is nothing to undo.
   `SetRefPolicy` requires the policy to be `new`, which its own `ref_policy_sha384` covers, and sets it to `old`.
   Every entry requires the policy to match its `ref_policy_sha384`, where an empty one means no policy.
   The replay takes the policy to start from out of the first entry, because the walk has compared that entry with the manifest.
   `CreateRepository` requires no refs, its default branch, private visibility and no policy.
   A server MUST report a `CreateRepository` entry above `seq` 1, and an entry of any other type it knows at `seq` 1, as a problem when the replay reaches it, because a repository's log starts with its creation ([Spec 4, Data formats](04-formats.md), section 4.4).
   A failed requirement is a problem keyed by the entry, and the replay stops.
   The replay also stops at the first sequence break and at an entry it can't read, which the walk reports.
   An entry of a type the server doesn't know counts as no change when it and the entry below it carry equal `state_sha384` and equal `ref_policy_sha384`, and the first isn't empty.
   Otherwise the replay stops at it without a problem, because a newer server may have written it, and the report names its `seq` in `replay_stopped_at`.
   The replay holds one state, so its memory grows with the refs and not with the history.
1. It reads each pack's data and index and compares the size and SHA-384 with the manifest.
   It reads at most one byte past the recorded size.
   If an object is missing, verify reads the manifest again and skips the object when the current manifest no longer names it, because GC deletes packs that the manifest no longer names, once they are older than its retention window ([Spec 3, Bucket layout](03-bucket-layout.md), section 7).
   If the manifest is damaged by then, that is a problem too, and every missing object counts.

An object that is missing, fails a size, hash or signature check, or doesn't decode is a `Problem` with its `key` and a `message`, and verify goes on with the next object.
Any other failure, such as a store error, fails the request with 500.
A server MUST NOT report a store failure as a problem, because an operator would then look for damage that isn't there.
Verify writes nothing to the bucket.

`VerifyReport` has `seq`, the counts of `entries`, `checkpoints` and `packs` read, `bytes` read from packs and their indexes, and `problems`, which is empty when no check found a problem.
It doesn't count the nodes of the review index.
It has `replay_stopped_at` only when the replay stopped at an entry of an unknown type.
It has `git_checked` or `git_error` only with `git=true`.

### 12.1. Git check

The hashes in the manifest show that a pack is the one that was pushed.
They can't show that the pack holds every object the refs need, or that its index matches it, because a compromised `git` can commit a push where neither is true ([ADR 0068](../adr/0068-compromised-git-during-a-push.md)).
The git check finds both ([ADR 0073](../adr/0073-git-check-in-verify.md)).

1. While verify reads the packs, it also writes each one, without its index, to a new directory on the pod's cache volume.
   If a pack or an index is missing or damaged, the git check fails there.
1. It builds a new index from each pack with `git index-pack`.
   If the SHA-384 of the new index differs from the one in the manifest, the stored index is a problem.
   Git MUST NOT read the stored index, because a forged one can make it loop until it runs out of memory.
1. It writes the refs and the default branch of the same manifest next to the packs, and lists the objects the refs need and git can't find, with `git rev-list --objects --all --missing=print`.
   Each one that no new index holds is a problem keyed by the manifest.
   The report names the first 100, and has one more problem with the total when there are more.
   More than 1,048,576 missing objects are a failed check, because the server holds their IDs in memory.
   If a new index holds one, git couldn't read the pack, and the check failed.
1. If no object is missing, it runs `git fsck --full`.
   What `fsck` finds is a failed check with git's message, because git exits with the same code for damage and for running out of memory.

- A server MUST NOT report a git command that exits with an error, is killed or can't start, or a file it can't write, as a problem.
- A server MUST replace the control characters in git's output before it returns it, because the pusher may have chosen that text.

`git_checked` is `true` when the check ran to its end, with or without problems, and is absent otherwise.
`git_error` then says why the check failed, with at most the first 4 KiB of git's output.
A server that doesn't know the parameter ignores it and returns neither, so a client MUST NOT take a report without `git_checked` as a passed git check.

One git check runs at a time on each pod.
A second one gets 429 with `Retry-After: 10` before it reads anything.

## 13. Usage

Usage tells a host admin how much a repository stores, without reading anything but its manifest.

| Method and path | Action | Success |
| --- | --- | --- |
| `GET /-/api/v1/repos/{org}/{repo}/usage` | `HostAdmin` on the host | 200 and a `Usage` |

As for verify, the check comes before the lookup, and a repository without a name claim is 404.
The server reads the manifest once, and a manifest it can't read is 500.

| Field | Content |
| --- | --- |
| `seq` | The manifest's sequence number |
| `refs` | The number of refs |
| `packs` | The number of live packs |
| `pack_bytes`, `index_bytes` | The sizes the manifest records for the live packs' data and indexes |
| `pending_entries` | The WAL entries above the latest checkpoint, which compaction will fold |
| `checkpointed` | Whether the manifest names a checkpoint |

The sizes are what the manifest records, not what the store holds.
Packs that compaction replaced and GC hasn't deleted yet, and the WAL entries and checkpoints, are not counted.

## 14. Browser sessions

The forge serves the web UI and needs no store of its own for that, so storage keeps its browser sessions.
[Spec 9, Authentication and authorization](09-auth.md), section 7.6, says what a session is and how the forge uses it.
This section is the contract between the two.

The caller is the forge and never a user, so these routes take a secret of their own in place of an access token.
The secret grants no access to any repository.
The routes are off unless the operator configures the forge's OIDC client ID and its secret, and then answer 404 like any unknown path.
An operator turns the forge's sign-in on only after every storage pod serves them.

| Method and path | Request fields | Success |
| --- | --- | --- |
| `POST /-/sessions` | `id_token`, `nonce`, `digest`, optional `write` | 200 with `id` and `expires_at` |
| `POST /-/sessions/token` | `id`, `digest` | 200 with `token` |
| `POST /-/sessions/end` | `id`, `digest` | 204 without a body |
| `POST /-/sessions/write-access` | `id`, `digest`, `org`, `repo` | 200 with `repository_id` |
| `POST /-/sessions/active-accounts` | `id`, `digest`, `org`, `repo`, `account_ids` | 200 with `repository_id` and `account_ids` |
| `POST /-/sessions/register-pull-request` | `id`, `digest`, `org`, `repo`, `account_id` and the fields of section 14.3 | 200 and a `Registration` |
| `POST /-/sessions/register-version` | The same, without the refs | 200 and a `Registration` |

Every field except `write` and `account_ids` is a required string.
`account_ids` is a required list, which section 14.2 describes.
`digest` is the SHA-256 of the 32-byte session secret, as 43 characters of unpadded base64url.
Storage never sees the secret itself.
`org` and `repo` name a repository under the rules of [Spec 6, Names and repository creation](06-names.md).
`id` is the session's ULID, and `expires_at` is an RFC 3339 time in UTC with whole seconds.

- `POST /-/sessions` verifies the ID token with the forge's client ID as audience and `nonce` as the expected nonce, and creates a session.
  A failed creation may have taken effect, so the forge starts a new login and never sends the request again.
  With `write` set to `true`, the session also records which of its scopes could write ([Spec 4, Data formats](04-formats.md), section 5.8), and section 14.1 says what that allows.
  Without the field or with `false`, the session only reads.
  Any other value is 400, `null` included, because a client that sends it has a fault and would get a session that can't write.
  An older pod refuses the field with 400, so an operator upgrades every storage pod before the forge sends it.
- `POST /-/sessions/token` returns an access token with the session's read scopes that lasts at most 5 minutes.
  The forge recognizes a single `Margit-Memberships: 1` response header as an indication that this deployment serves the [membership route](../adr/0148-inspecting-organization-access.md#management-and-inspection).
  Current storage omits it.
  The hint controls navigation only and grants no access.
  Keeping it out of the JSON body lets older clients continue to reject unknown fields.
- `POST /-/sessions/end` ends the session, and is safe to send again.
  A session that is absent or already ended is a success.
- `POST /-/sessions/write-access` says whether the session's person may write to a repository, and returns the ID of the repository it checked.
- `POST /-/sessions/active-accounts` makes the same decision, and also says which of the given accounts are active.
- `POST /-/sessions/register-pull-request` and `POST /-/sessions/register-version` register a pull request or a later version for the session's person.

A server checks a request in this order.
Section 14.2 adds a check between steps 3 and 4 for its route, and section 14.3 says what follows step 4 for its two.

1. The path is exactly one of the seven, and anything else is 404.
   A server MUST NOT redirect a session request, because the client would send its secret again.
1. The method is `POST`, and any other is 405 with `Allow: POST`.
1. Exactly one `Authorization` header holds the `Bearer` scheme and the secret, 32 random bytes as 43 characters of unpadded base64url.
   A server MUST refuse any other request with 403 before it reads the query or the body.
   The status is not 401, because the forge takes 401 for an ended session and would sign every visitor out over a wrong setting.
1. There is no query string, the content type is `application/json`, the body is at most 16 KiB and arrives without a 60-second stall, and it is a JSON object with valid fields and no unknown or repeated one.
   Anything else is 400.
1. The ID token or the session is valid.
   A refusal is 401 with `WWW-Authenticate: Bearer realm="margit"`, and says nothing about which check failed.
1. For `POST /-/sessions`, the account checks of [Spec 9, Authentication and authorization](09-auth.md), section 7.7, accept the login when they are on.
   A refusal is 403 with the message `sign-in refused`, where a wrong secret has `invalid client credentials`.
   These two messages are part of the contract, because the forge tells a refused person from a fault of its own by the exact text.
   It treats a 403 with any other message as a fault.
   Sending the login again at once doesn't help, but a refusal isn't permanent.
   A later login can succeed after an operator changes the account, or without a change once the cutoff that a reactivation sets has passed ([ADR 0083](../adr/0083-account-suspension.md)).

A server MUST answer 503, and not 401, when it can't decide whether the ID token or the session is valid or can't confirm a write.
The forge then keeps the browser's cookie, and the visitor tries again.

An operator can configure two secrets, and the server accepts both.
To rotate, the operator adds the new secret on every storage pod, switches the forge to it, and then removes the old one.

An error has the body of section 3.2, and every response carries `Cache-Control: no-store`.
A request answered without reading its whole body is closed as in section 3.1.

### 14.1. Write access

A person who signed in through the web UI has a session and no token that can write.
Before the forge changes a pull request for that person, it has to know whether they may write to the repository, and only storage can say ([ADR 0090](../adr/0090-browser-review-actions.md)).
So the forge sends the session and the repository's name, and storage decides for the person the session belongs to.

After steps 1 to 4 above, the server checks these in order.

1. The session is valid.
   A server MUST make every check that it makes before it issues a session token ([Spec 9, Authentication and authorization](09-auth.md), section 4.1), so a session that ended, expired or was revoked gets the same 401.
1. The session belongs to a human with an account.
   A server MUST refuse any other session with 403 and the code `write_denied`.
   It takes the account from the account check of the first step and doesn't look it up again.
1. The person may `Write` to the repository.
   The scopes are those of the session, with `write` in place of `read` at the positions in `writable`, so a session created without `write` never passes.
   A denial is 403 with the code `write_denied`, and it MUST be the same whether or not the repository exists.
1. The repository exists.
   Otherwise the answer is 404 with the message `repository not found`.
   That message is part of the contract, because a pod of an older version doesn't have this route and answers 404 too, with the message `not found`.
   The forge reads a 404 with any other message as storage that can't answer yet, reports it as 503, and never takes it for a missing repository.

The code separates a person without access from a wrong forge secret, which is a 403 without a code.

- A server MUST answer 503, and not 403, when accounts are off or when it can't decide about the account, the access or the repository.
- A server MUST NOT return anything but `repository_id` on success, because a token that can write would let a compromised forge push as every visitor.

The client compares `repository_id` with the repository it means to act on, because a name could lead to another repository by then.
The answer holds for the moment of the check, so the forge asks again for each change.

### 14.2. Active accounts

A person who assigns reviewers in the web UI must not be offered someone whose account is suspended ([ADR 0095](../adr/0095-browser-reviewer-assignment.md)).
The route of section 4.2 answers that for a token that can write, and a browser session never gives one.
So this route takes the session in place of the token, makes the decision of section 14.1 and then answers as section 4.2 does.

The request carries two secrets of the forge.
`Authorization` holds the one for the session routes, and `Margit-Reviewer-Client` holds the one of section 4.2, in the same form and with the same two values accepted while it rotates.
The second one is needed because the answer tells whether an account is active, which the first one alone must not open.

`account_ids` in the request is a list of 0 to 100 account IDs.
An absent or null list, more than 100 IDs, an ID that isn't a ULID and a repeated ID are 400, like every other malformed body on the session routes.
In the answer, `repository_id` is the ID of the repository whose write access was checked, and `account_ids` has the active ones in the order of the request.
An empty list checks the session and its write access, and the server then reads no account state for the answer.

After steps 1 to 3 above, the server checks these in order.

1. The reviewer secret is valid.
   A server MUST refuse a session request for active accounts that doesn't have exactly one `Margit-Reviewer-Client` header with an accepted secret with 403 and the code `invalid_reviewer_client`, before it reads the query or the body.
   A wrong session secret is refused first and has no code, so the forge can tell which of its two settings is wrong.
1. The query, the content type and the body pass step 4 above.
1. The session, its account, its write access and the repository pass section 14.1.
   A server MUST make every check of section 14.1 with the same refusals before it reads the state of a given account.

- A server without a reviewer secret MUST refuse every request to this route as if the secret were wrong.
- A server MUST leave unknown and suspended accounts out of this answer alike and give no reason, because the difference would tell the forge which IDs exist.
- A server MUST NOT return an account ID on this route that the request doesn't name.
- A server MUST answer 503, and not a shorter list, when it can't decide whether a given account is active.
  The forge would otherwise take an outage for a suspension.
- A server MUST NOT write either secret or the digest to a log or a response.

The answer says nothing about what the accounts may access, and it holds no token.
The client compares `repository_id` as in section 14.1.
A pod of an older version answers 404 with the message `not found`, so an operator upgrades every storage pod before turning on a forge that needs the route.

### 14.3. Registering

A pull request opened in the browser can get independent review only if storage registered it, and the person who opens it has no token that can write.
So these two routes take the session in place of the token and register what the routes of section 4.5.1 register ([ADR 0090](../adr/0090-browser-review-actions.md)).
Storage still takes the opener and the author from the session, so the forge can't choose either.

The request carries two secrets of the forge.
`Authorization` holds the one for the session routes, and `Margit-Forge-Client` holds the credential of section 4.4.

Besides `id`, `digest`, `org` and `repo`, the body has these fields, all required.

| Field | Route | Content |
| --- | --- | --- |
| `account_id` | Both | The account that the forge recorded as the opener or the author |
| `repository_id`, `marker`, `version_id`, `source_oid`, `target_oid`, `merge_base` | Both | As in section 4.5.1 |
| `pull_request_id` | Both | The pull request's ULID, which the second route of section 4.5.1 has in its path |
| `source_ref_raw`, `target_ref_raw` | `register-pull-request` | As in section 4.5.1 |

After steps 1 to 4 of section 14, the server checks these in order.
Step 4 covers the form of every ID, of the names and of the digest, and that `marker` isn't empty.

1. The session, its account, its write access and the repository pass section 14.1, with the same refusals.
1. The session's account is the one in `account_id`.
   A server MUST refuse a registration for another account with 403 and the code `write_denied`.
   The person signed in as someone else since the forge recorded the registration, and only the first account can finish it.
1. The forge credential is valid for the repository, as in section 4.5.
   The refusal is 403 with the code `invalid_forge_client`.
1. Every ref and commit has its form.
   A malformed one is 400, like every other malformed body on the session routes.
1. The registration passes the checks of [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.

A visitor can sign out, be suspended or lose their access while Git runs or between two attempts.

- In every attempt, and also when the registration exists already, a server MUST repeat steps 1 and 2 where [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.2, requires a check of the caller.
- A server MUST answer a check that fails during a session's registration as it answers the same failure before it, and never as a conflict or an unknown outcome.
  If the name leads to another repository by then, the answer is 409 with the code `registration_refused`.
- A server MUST NOT return a token from either route, because the session of a visitor would then let a compromised forge push as that visitor.

The entry records the session's subject and account, with the session's ID as the token ID.
The answer is that of section 4.5.1, with the same outcomes, codes and read slots.
What each outcome proves is also the same, so the forge keeps a registration pending after any answer that proves nothing.
None of 401, `write_denied` and `invalid_forge_client` says anything about an earlier request, which can have registered the version.

The session isn't among the values of a registration.
The same account and subject can therefore send the request again after a new sign-in, and get the registration that exists.

A pod of an older version answers 404 with the message `not found`, which has no code and so proves nothing either.

## 15. Status codes

This table covers the routes under `/-/api/v1/` and `/api/v1/`.

| Cause | Status |
| --- | --- |
| A name, branch or visibility in the body fails its check, or the default branch isn't an existing branch | 422 |
| Anonymous read of a pinned ref policy (section 6.3) | 401 |
| A ref policy lacks a required field, has a null value, breaks a limit, has mismatched `ref` and `ref_raw`, specifies an unsupported signer version or adds a signer pin to a branch at the current revision in release N (section 6.3) | 422 |
| A ref policy request names another revision and other rules than the stored ones (section 6.3) | 409 |
| A ref policy would grow the manifest past its limit (section 6.3) | 409 with the code `manifest_too_large` |
| The organization or repository already exists | 409 |
| The manifest changed between the read and the write | 409 |
| The organization or repository doesn't exist, for a caller who may know | 404 |
| A browse revision fails the check of section 8.1, or a history `path`, `cursor` or `{oid}` its check in section 8.5 | 422 |
| `signatures` has another value than `true`, or more than one (section 8.8) | 422 |
| A compare patch is over 10 MiB | 422 |
| A query for the patch of one file fails its check, that patch is over 1 MiB, or the list that its rename is checked against is over the server's bound (section 8.6.1) | 422 |
| A commit is over 8 MiB (section 8.5) | 422 |
| A WAL `cursor` fails its check in section 9, or an audit `since` its check in section 10 | 422 |
| The `git` parameter of verify isn't `true` or `false` (section 12) | 422 |
| The client secret of an active accounts request is missing or wrong, or the caller has no human account (section 4.2) | 403 |
| The forge credential of a person's registration request is missing, wrong or not for the repository (section 4.5), or a caller who registers has no human account (section 4.5.1) | 403 |
| An ID, the marker, a ref or a commit of a registration request fails its check (sections 4.5 and 4.5.1) | 422 |
| The repository has another ID than a registration request names, or takes no review request with its marker (section 4.5) | 409 |
| The pull request has no registered version with the requested IDs (section 4.5), or a later version's pull request isn't registered (section 4.5.1) | 404 |
| A registration doesn't fit the repository, names an ID with other values, loses to other writes or finds no room in the manifest (sections 4.5.1 and 4.5.3) | 409 |
| An automatic version names an unknown previous version, a move ahead of storage or a superseded move (section 4.5.3) | 409 |
| A registration gets no read slot in time (sections 4.5.1 and 4.5.3) | 429 |
| A registration runs past a time limit before its compare-and-swap (sections 4.5.1 and 4.5.3) | 503 |
| A request for moved versions or an automatic version has an `Authorization` header or no valid forge credential (sections 4.5.2 and 4.5.3) | 401 |
| The repository of a request for moved versions or an automatic version doesn't exist, or the forge client may not act on it or has no permission for automatic versions there (sections 4.5.2 and 4.5.3) | 403 |
| A field of a request for moved versions or an automatic version fails its check (sections 4.5.2 and 4.5.3) | 422 |
| A version in a question about moved versions isn't registered (section 4.5.2) | 404 |
| The repository has another ID than a question about moved versions names, or takes no review request with its marker (section 4.5.2) | 409 |
| A question about moved versions runs past the server's bound for the index (section 4.5.2) | 503 |
| A caller who approves or withdraws has no human account, or isn't an admin and withdraws someone else's approval, or an approval comes with a token whose ID isn't a ULID (section 4.6) | 403 |
| An ID, the marker, a ref, a commit or `latest_withdrawal_seq` of an approval or a withdrawal is missing or fails its check (section 4.6) | 422 |
| The version of a withdrawal isn't registered (section 4.6) | 404 |
| An approval or a withdrawal is refused by a rule, reuses an operation ID, loses to other writes or, for an approval, finds no room in the manifest (section 4.6) | 409 |
| An approval gets no read slot in time (section 4.6) | 429 |
| An approval or a withdrawal runs past a time limit before its compare-and-swap (section 4.6) | 503 |
| The forge credential of a merge is missing, wrong or not for the repository, or the caller has no human account (section 4.7) | 403 |
| A cancellation, a read of merge receipts or a request for a merge ticket has an `Authorization` header or no valid forge credential (section 4.7) | 401 |
| The repository of a cancellation, a read of merge receipts or a request for a merge ticket doesn't exist, or the forge client may not act on it (section 4.7) | 403 |
| The binding of a merge or a cancellation is malformed, names another person or forge client, or has the wrong digest (section 4.7) | 422 |
| A merge or a cancellation is refused by a rule, reuses an operation ID, loses to other writes or finds no room in the manifest (section 4.7) | 409 |
| A merge gets no read slot in time (section 4.7) | 429 |
| A merge or a cancellation runs past a time limit before its compare-and-swap (section 4.7) | 503 |
| The query or the operation ID of a read of merge receipts fails its check (section 4.7.1) | 422 |
| The forge client has no receipt under the operation ID (section 4.7.1) | 404 |
| The repository has another ID than a read of merge receipts names, or no review index (section 4.7.1) | 409 |
| A read of merge receipts runs past the server's bound for the index (section 4.7.1) | 503 |
| The binding or the deadline of a request for a merge ticket fails its check (section 4.7.2) | 422 |
| The repository has another ID than a request for a merge ticket names, or takes no review request with its marker (section 4.7.2) | 409 |
| A request for a merge ticket reaches a server with browser merges off (section 4.7.2) | 501 |
| A caller who reports a check isn't a service account, or has a token whose ID isn't a ULID (section 4.9.1) | 403 |
| A field of a check report is missing, null or fails its check, or the repository has no such commit (section 4.9.1) | 422 |
| A check report doesn't replace the current result, reuses an ID, is refused by a rule, loses to other writes or finds no room in the manifest (section 4.9.1) | 409 |
| A check report gets no read slot in time (section 4.9.1) | 429 |
| A check report runs past a time limit before its compare-and-swap (section 4.9.1) | 503 |
| The commit or the query of a list of check results fails its check (section 4.9.2) | 422 |
| A list of check results names another repository ID, finds review unavailable or has a cursor from before another commit (section 4.9.2) | 409 |
| A list of check results runs past a time limit for the index (section 4.9.2) | 503 |
| A signed-in caller lacks a service account token for a Gitea status report (section 4.10.1) | 403 |
| A Gitea query, commit ID or report value fails its check, or a reported commit is missing (section 4.10) | 422 |
| A Gitea report gets no read slot in time (section 4.10.1) | 429 |
| A Gitea report times out checking the commit or exhausts its retries after contention (section 4.10.1) | 503 |
| The `account_ids` of an active accounts request fail their check (section 4.2) | 422 |
| The `subject` or `suspension_event_id` of a suspension or reactivation fails its check (section 4.3) | 422 |
| The subject of a suspension or reactivation has no account (section 4.3) | 404 |
| A suspension or reactivation doesn't apply to the account's current state, or another change superseded it (section 4.3) | 409 |
| An administrator asks to reactivate their own account (section 4.3) | 403 |
| A suspension or reactivation reaches a server with accounts off (section 4.3) | 501 |
| The `public_key`, `title` or `proof` of a signer key fails its check, or the account or the server can hold no more keys (section 4.8) | 422 |
| A signer key belongs to another account (section 4.8) | 409 |
| A caller without a human account, or without write access anywhere, uses the signer key routes (section 4.8) | 403 |
| The signer keys can't be read or trusted (section 4.8) | 503 |
| A signer key request gets no slot in time (section 4.8) | 429 |
| A signer key request reaches a server with accounts off (section 4.8) | 501 |
| A list of all repositories gets no slot in time (section 6.2) | 429 |
| A caller or active accounts request gets no account lookup slot in time (section 4.1) | 429 |
| A suspension or reactivation gets no slot in time (section 4.3) | 429 |
| A git check already runs on the pod (section 12.1) | 429 |
| A browse request runs past the server's bound | 503 |
| A browse request gets no read slot in time (section 8.7) | 429 |
| A response over 64 KiB passes the bound on waiting responses (section 8.7) | 429 |
| A token issue request reaches a server without an issuing key | 501 |
| A write's outcome is unknown ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 4.3 for accounts, section 4.8 for signer keys and section 4.10.1 for Gitea status reports) | 503 |
| A WAL entry fails its checks, or the chain skips a sequence number | 500 |
| Any other failure | 500 |

A client that gets 503 MUST read the organization or repository back before it retries a create.
A retry after the first create succeeded gets 409, and the read tells the two cases apart.

## 16. Security considerations

Every route under `/-/api/v1/` or `/api/v1/` passes the single check of section 4, with the forge credential in place of a principal for a cancellation, a read of merge receipts, a merge ticket, a question about moved versions and the registration of an automatic version, and each route declares its action and target in one place, so no route can skip the check.
Responses never depend on whether a repository exists unless the caller may read it, including the `Link` header of a list.
The list of all repositories is the exception (section 6.2).
Its `incomplete` tells a caller that the server has more than 500 names, or that a repository can't be read, whether or not the caller may read it.
Above 500 names, a new private repository can push a public one off the end, so a caller who compares two answers can learn that a name was added before it.
The time it takes to answer grows with the number of names, hidden ones included.
The answer never names a repository that the caller may not read.
The caller route tells a caller only about itself, so it can't be used to find out who else has an account.
The active accounts route does tell whether a known account ID is active, so it needs the forge's secret as well as a writer's token.
A compromised forge that holds such a token can check any ID it knows or guesses.
The route that reads a registration names the accounts and subjects of a registration that the forge may never have published, so it needs the forge's credential for that repository as well as the token of someone who may read it.
The routes that register take the opener and the author from that person's token, so a forge can't choose either.
A compromised forge can still register versions as anyone whose write token it holds.
It can also approve as that person, because an approval needs only their token ([ADR 0086](../adr/0086-approval-attestations.md#consequences)).
It can merge as that person too, within the ref policy.
With a token that allows `Admin` on the repository, it can also change that policy, and the log then names the person.
Signer pins link account IDs to keys, so a policy with pins needs an authenticated reader (section 6.3).
A writer could infer a signer's suspension from refusal of an otherwise eligible commit whose signature still shows as `verified` (section 8.8).
The forge credential on its own approves and merges nothing.
It does cancel merges of its own client, and a cancelled merge changes no branch.
It also reads the receipts of its own client, and never those of another client.
With browser merges on, it gets a ticket for any merge of its own client, also for one that it never reserved.
The ticket alone merges nothing, because a person still has to confirm the merge on storage's page.
With the permission for automatic versions, a stolen credential tells whether and when the branches of a version have moved, if the thief knows the IDs and the marker.
It also lets the thief register one version per source move and learn both tips and the merge base.
The thief cannot choose the commits or transfer an approval.
A receipt names a person, but that of a cancelled merge doesn't show that this person asked for it.
Storage may never have received the merge, and the forge alone supplied the name ([ADR 0101](../adr/0101-forge-cancellation-actor.md#signed-entry)).
Whoever holds a reporter's token can report any result under that name, and no credential of the forge can.
A result's description and link come from the reporter, so a client shows them as text that storage hasn't checked beyond its form.
The suspension routes tell whether a subject has an account and whether it is suspended, so only a host admin reaches them.
A stolen token with a `write` scope can register the thief's SSH key for its owner, and commits signed with that key then name the owner until someone removes it.
Revoking the token doesn't remove the key.
Adding a key tells its holder whether another account has it, which only the holder of the private key can ask.
A browse request accepts only full ref names and object IDs, so git's revision syntax, which can search the whole history, and option syntax never reach git.
The API accepts bearer tokens (including the `token` alias in section 4.10) and Basic credentials, never cookies.
That holds for the session routes too, because the forge sends its own secret and never the browser's cookies.
The forge's secret alone starts and uses no session.
Its holder also needs an ID token issued to the forge, or the ID and secret of a session.
The write access route tells such a holder where a person may write, and lets nobody write.
The two routes that register let a compromised forge register versions as any visitor whose session can write, for the repositories in its client's list.
It can't push as that visitor, because no session route returns a token that can write.
The active accounts route of the sessions also needs the reviewer secret.
A compromised forge holds both secrets, so with the session of a visitor who may write it can check any account ID it knows or guesses.

## 17. Review request digest

A client that loses the reply to an approval or a merge sends the request again.
Storage must then tell the same request from another one that reuses its operation ID.
It therefore records a digest of each approval, withdrawal, merge and merge cancellation, and compares the digest of a later request with it ([ADR 0100](../adr/0100-review-request-digest.md)).
The forge computes the digest of a merge too, and it can run another release than storage.
The digest is therefore computed over the bytes below and not over the JSON body or a protobuf message, because two encoders can write the same values differently.

[Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.5, says how a writer records and compares the digest of an approval or a withdrawal, and what a refusal proves about other requests with the same operation ID.
An approval that the manifest has no room for leaves no digest and no receipt, and a withdrawal is never refused for that ([ADR 0106](../adr/0106-approval-manifest-cap.md)).
Section 4.6 has the routes that take these requests.
Sections 3.6 and 3.7 there say the same for a merge cancellation and a merge, whose digest comes from the forge.
Section 4.7 has the routes that take them.
Once a release can write a receipt, these bytes stay fixed, because a changed form would turn the retry of a recorded request into a conflict.

### 17.1. Bytes

The digest is SHA-384 without a key, 48 bytes long.
It is computed over these bytes, in this order.

1. The 23 ASCII bytes `margit.v1.ReviewRequest`.
1. One zero byte (`0x00`).
1. The kind of the operation, `merge`, `approve` or `withdraw`, as a length and its ASCII bytes.
1. The values of that kind, in the order of section 17.2.

Every value except a sequence number is written as its length in bytes and then the bytes themselves.
A length and a sequence number each take 8 bytes, big-endian.
The lengths keep the values apart, so moving a byte from the end of one value to the start of the next changes the digest.

- An implementation MUST compute a request digest over exactly these bytes, because storage refuses a merge or its cancellation if the forge's digest differs from its own.

IDs, the marker, the subject and OIDs are the bytes of their text, in the forms of [Spec 4, Data formats](04-formats.md), section 3.5.10.
A ref is its raw bytes, because Git allows names that aren't UTF-8.
An implementation that first turned a ref into text could give two branches the same digest.

A digest shows only that two requests have the same values.
It doesn't show that a value is well formed or that the caller may do anything, and it has no key, so anyone who knows the values can compute it.

### 17.2. Values

| Place | `merge` | `approve` | `withdraw` |
| --- | --- | --- | --- |
| 1 | Operation ID | Operation ID | Operation ID |
| 2 | Marker | Marker | Marker |
| 3 | Forge client ID | Repository ID | Repository ID |
| 4 | Repository ID | Pull request ID | Pull request ID |
| 5 | Pull request ID | Version ID | Version ID |
| 6 | Version ID | Caller's account ID | Caller's account ID |
| 7 | Source ref | Caller's subject | Caller's subject |
| 8 | Target ref | Source ref | Account ID of the reviewer whose approval is withdrawn |
| 9 | Source OID | Target ref | |
| 10 | Target OID | Source OID | |
| 11 | Merge base | Target OID | |
| 12 | Actor's account ID | Merge base | |
| 13 | Actor's subject | Sequence number of the latest withdrawal | |

The values of `merge` are the fields of `MergeBinding` in the order of their field numbers, without `request_digest`.
A cancellation has no kind of its own.
It names the binding of the merge it cancels and has the digest of that merge.
Both will use the same receipt key, the forge client ID with the operation ID, and both will commit through a compare-and-swap of the manifest, so at most one of them commits.
The order of the commits decides which one, and the order of arrival doesn't.
A merge that arrives first can stall before its compare-and-swap, and a cancellation that arrives later then finds no receipt and can commit before it.
The merge loses its compare-and-swap, and a lookup under the shared key then finds the receipt of the cancellation.

An approval names the latest withdrawal of the caller's approval of that version by the `seq` of its commit, which is what a withdrawal record holds ([Spec 4, Data formats](04-formats.md), section 3.5.9).
An approval that states there is none has `0` in that place.
No commit has the sequence number `0`, so the two can't be confused.

The token ID, the issue time of the credential, the session and the deadline are not covered.
A person whose token was renewed between two sends of a request therefore gets the same digest.

### 17.3. Test vectors

The vectors use these values.
The source ref ends in the byte `0xe9` and isn't valid UTF-8.

| Value | Bytes |
| --- | --- |
| Operation ID | `01KDA000000000000000000001` |
| Marker | `initial-01KDA000000000000000000002` |
| Forge client ID | `forge-1` |
| Repository ID | `01KDA000000000000000000003` |
| Pull request ID | `01KDA000000000000000000004` |
| Version ID | `01KDA000000000000000000005` |
| Account ID of the caller or actor | `01KDA000000000000000000006` |
| Subject of the caller or actor | `oidc-0123456789abcdef0123456789abcdef:alice` |
| Source ref | `refs/heads/caf` followed by the byte `0xe9` |
| Target ref | `refs/heads/main` |
| Source OID | The digit `1`, 40 times |
| Target OID | The digit `2`, 40 times |
| Merge base | The digit `3`, 40 times |

| Request | Bytes hashed | Digest in hexadecimal |
| --- | --- | --- |
| `merge`, and its cancellation | 505 | `33d400e8c7e718de92102830317976b6c02d7451f326ab261c11b4e87821964a31d4d96d20f21ab5ea5e05f651a439f0` |
| `approve` without an earlier withdrawal | 500 | `bbf9801a7c82da6732b00354031a97a390fb9aa31c2b15b0cce2c0c6664641cc1c510ee268e3b3b7d71fb92973f04a4b` |
| `approve` that names the withdrawal with sequence number 42 | 500 | `5fe546a7ac6afd8a6b68dbe86385e5a337220ad34bd97999523d7d7c93ab49cfe37f0f7dc545478aa7f616d8b8992be4` |
| `withdraw` of the caller's own approval | 337 | `4404b4db5e85f9298f516a7f74f4932765a11457795ce58d12dbb96fbb03a002a5cb0bab191bdf9ad4c635f997eab391` |
| `withdraw` of the approval of `01KDA000000000000000000007` | 337 | `b0f8421c02d5a1d0d290d60b4dc7ab54621fb887ef7d7db2dba89cdee08953cb28f59db85b7eb69b69f374b7825924a7` |

## 18. Not specified yet

- Rename, transfer, deletion, membership and user-managed webhooks are not specified yet.

## References

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- G. Klyne, C. Newman, "Date and Time on the Internet: Timestamps", RFC 3339, July 2002.
- M. Nottingham, "Web Linking", RFC 8288, October 2017.
- R. Fielding, M. Nottingham, and J. Reschke, "HTTP Semantics", STD 97, RFC 9110, June 2022.
- OpenAPI Initiative, "OpenAPI Specification", version 3.1.0, <https://spec.openapis.org/oas/v3.1.0>.
- [Spec 2, The object store contract](02-object-store.md).
- [Spec 3, Bucket layout](03-bucket-layout.md).
- [Spec 4, Data formats](04-formats.md).
- [Spec 5, The write-ahead log and commit protocol](05-wal.md).
- [Spec 6, Names and repository creation](06-names.md).
- [Spec 8, Git over HTTP](08-git-http.md).
- [Spec 9, Authentication and authorization](09-auth.md).
- [Spec 11, Audit log](11-audit-log.md).
- [Spec 12, Operations](12-operations.md).
- [ADR 0131, Gitea commit statuses for display](../adr/0131-gitea-commit-statuses.md).
- [ADR 0134, Required SSH signatures on protected branches](../adr/0134-required-ssh-signatures.md).
