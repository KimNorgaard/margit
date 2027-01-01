# 14. Forge API

- Status: draft
- Updated: 2027-01-01

## Abstract

This document specifies the Forge API, the HTTP interface through which clients open, list, read, refresh, describe, close and merge pull requests, list their versions, read their diffs, comment on them, approve a version, list and find reviewers, and assign, read and remove the reviewers of a pull request, on a margit forge.
It defines who may call it, how the forge asks storage about that person, what a retry returns, and what a response may reveal.
A pull request counts for independent review only if the forge registered it in storage, which the operator turns on.

## 1. Introduction

A pull request is a request to merge one branch of a repository into another.
The forge keeps it in a PostgreSQL database of its own, and storage keeps the branches and decides who may read and write them ([ADR 0078](../adr/0078-forge-persistence.md)).
Storage learns of a pull request only if the forge registers it there (section 5.2).
It then records the opener, the branches and the commits of each registered version, and never the title, the description or the comments.

A branch moves, so its name doesn't say what a reviewer looked at.
A pull request therefore has versions ([ADR 0076](../adr/0076-pull-request-versions.md)).
Each version records the commits that both branches pointed at and their merge base, and never changes.

The API is off unless the operator configures the database and the forge's reviewer secret ([Spec 13, Storage API](13-storage-api.md), section 4.2).
Without them the web UI answers these paths like any other it doesn't know, with 404 for GET and HEAD and 405 for other methods.
The rest of this document describes the API when it is on.

## 2. Requirements language

The key words "MUST", "MUST NOT", "SHOULD", "SHOULD NOT" and "MAY" in this document are to be interpreted as described in BCP 14 (RFC 2119, RFC 8174) when, and only when, they appear in all capitals.

## 3. Conventions

Every path starts with `/-/forge/v1/` on the forge's own origin.
An unknown path or method, and a path that isn't in clean form (with `//`, `.` or `..` segments, or a trailing `/`), is 404.
A server MUST NOT redirect such a path, because a client could send its token along.

Bodies are JSON objects with `snake_case` fields, except for a patch (section 6.5).
A time is RFC 3339 in UTC, ending in `Z`.
An error body has one field, `message`.
Only a POST has a request body, and margit ignores the body of a GET.

- A server MUST refuse a POST body with another content type than `application/json` with 415, and one over 16 KiB with 413.
- A server MUST refuse with 400 a POST body that is malformed JSON or not an object, that has an unknown or repeated field, or that has data after the object.
- A server MUST set `X-Content-Type-Options: nosniff`, `Cache-Control: no-store` and `Content-Security-Policy: sandbox` on every response, including errors.
- A server MUST NOT send `Access-Control-*` headers, because no page of another origin has a reason to read a response.

## 4. Access

The forge has no list of users and no permissions of its own.
It takes the caller's access token, asks storage what that token allows, and does so again for every request.

- A server MUST answer 401 unless the request has exactly one `Authorization` header with a Bearer token, also when the repository is public, because review records are about people.
- A server MUST NOT accept a cookie as a credential, because a browser attaches it to a request that another site caused.
- A server MUST send the token only to the configured storage origin, over HTTPS, and MUST NOT follow a redirect from it.
- A server MUST take the caller from the caller route of storage ([Spec 13, Storage API](13-storage-api.md), section 4.1) and never from the request, because a writer could otherwise open, refresh or close a pull request or comment in somebody else's name.
- A server MUST resolve the repository in the path to its ID through storage for every request, with the caller's token, so that storage decides whether the caller may read it.
- A server MUST resolve the repository again after the last database query, list of branches and comparison and before it sends a pull request, a comment, a list of pull requests, versions or comments, a diff, a 409 because the pull request to close or refresh isn't open or has another current version, any answer of section 6.18 after the key was looked up, or a 422 because the branches or the recorded commits of a pull request can't be compared or their patch can't be sent, and MUST NOT send any of it if storage refuses the caller or returns another repository ID, because the repository can turn private in the meantime.
  This includes the response to a POST and to its retry.
- A server MUST make the same final read check before sending a 422 about the diff for a line comment (section 6.6), because even a missing line can reveal what changed.

A diff needs the second check too, although storage authorizes the comparison itself.
Its headers (section 6.5) hold the two branch names, which come from the forge's database and not from storage.

A POST and both GETs of section 5.1 also need a person with write access.

- A server MUST answer 403 unless the caller's `kind` is `human` and `account_id` is not null.
- A server MUST check the caller's write access with an empty list on the active accounts route ([Spec 13, Storage API](13-storage-api.md), section 4.2), because a readable repository says nothing about writing.
- A server MUST NOT store anything when the active accounts route, in a check before the commit, names another repository ID than the repository route did.
  The name led to two repositories during one request, and the forge can't tell which one the caller meant.
  A check after the commit (section 6.14) finds this too late to prevent the change, so it only withholds the answer.

The forge checks repository availability after it checks access.
Requests that only issue an intent or consent value need no collaboration records.

- A server MUST answer 503 before reading or changing collaboration records if it cannot confirm that the repository admits collaboration, because a restore can leave its history in doubt.
  The configured enrollment and the presence of a control row must agree.
  An enrolled repository needs an open row with both target and cursor.
  A request admitted before a block can finish, but a later read can return 503 even after a write commits.
  Retry with the same key as in section 5.

## 5. Idempotency

A client that loses the reply to a POST doesn't know whether the pull request, the version or the comment exists, or whether the pull request is closed.
So every POST carries an `Idempotency-Key` header, 1 to 255 visible ASCII characters that the client chooses, and the client sends the same request with the same key again.

The key belongs to the caller's account and the repository, whichever route it was used on.
Another person can use the same key, and a second login of the same account can finish a retry except for an approval (section 6.25).

- A server MUST refuse a POST that doesn't have exactly one `Idempotency-Key` header with 400.
- A server MUST make every check of section 4 again before it answers a retry, because knowing a key proves nothing about the caller.
- A server MUST look the key up before it compares the branches, so that a retry succeeds after a branch was deleted or moved.
- A server MUST look the key up again, after another check of write access, before it answers that the branches can't be compared, because another attempt can have opened the pull request or added the version since the first lookup.
- Except for approvals (section 6.25), a server MUST answer a retry with the status and body of the first success, even if the pull request has been refreshed or closed since, except for the description fields of section 6.3 and the `state` in the answer to an edit.
  Those are as they are now, because earlier descriptions aren't kept and a key doesn't record the state.
- A server MUST refuse with 409 a request that uses a key again with other values, for another pull request or on another route.
  For a comment, a close, a refresh, an edit and an approval this comes before the 404 of sections 6.6 to 6.8, 6.18 and 6.25, so a client that reuses a key learns that even if the version it names doesn't exist.
  For an assignment and a removal it comes before the 404, the 422 and the 409 for a closed pull request of section 6.14, except for a handle that nobody can have.
  A path whose pull request ID isn't a ULID is an unknown path, and the server answers it with 404 without looking the key up.
- A server MUST NOT acknowledge a pull request, a version, a comment, a close or a description before PostgreSQL has committed it durably together with its key.

After a 503 or a lost reply the change may have been made, and the client sends the request again with the same key and, where required, the same intent value (section 5.1).
The same goes for a 401, 403, 404 or 429 from an access check, because the last check of section 4 comes after the commit.
That check withholds the response and undoes nothing.
An approval needs a receipt from storage even on a retry, and storage can refuse it after a restore (section 6.25).
An earlier attempt can still be running then, and the second lookup doesn't see it until it commits.
A 422 about the branches is therefore final only when no other attempt with the key is running.
The client can't rule out another delivery from the 422 alone, so it keeps the request pending (section 5.1.1).

### 5.1. The intent value

A write can be delayed on its way and arrive after the operator has restored the database, the bucket or one manifest.
The restored database can lack the key of a request that already took effect, so the key doesn't stop it.
It could then repeat a comment, close a pull request that was open again, or assign a reviewer who was removed.
Storage can't refuse it either, because these changes are only in the forge's database.

Every POST of sections 6.1, 6.6 to 6.8, 6.14, 6.18 and 6.23 and the DELETE of section 6.14 therefore carry an intent value, which stops working when the operator replaces the forge's CSRF key, as a restore requires ([ADR 0099](../adr/0099-forge-writes-after-restore.md)).
The client gets the value from one of the two GETs below and sends it in the header `Margit-Write-Intent`.

The value is HMAC-SHA-384 under the CSRF key, as 64 characters of unpadded base64url.
It covers the text `margit-write-intent-v1`, the caller's account ID and the repository ID, separated by NUL.
The forge doesn't store it, and it grants nothing without an access token.
One value serves any number of changes by the account in the repository, on every forge pod with the same CSRF key.
The routes of section 6.11 and the forms of the web UI have values of their own for the same purpose and refuse this one.

- A server MUST make the checks of section 4 for a write before it returns or checks an intent value, because the value proves nothing about the caller.
- A server MUST NOT change anything when it answers either GET.
- A server MUST refuse with 400 a POST of section 6.1, 6.6, 6.7, 6.8, 6.14, 6.18 or 6.23 and a DELETE of section 6.14 that doesn't have exactly one well-formed intent value.
- A server MUST compare the intent value in constant time before it looks the key up or compares branches, and answer a wrong one with 409 and the message `intent value is stale`, even if the key is recorded, because the record can come from a restored backup.
- A server MUST NOT let the intent value decide whether a request is a retry, because a client that lost a reply could then never learn the outcome with a new value.

A malformed body or key can be refused before the checks of section 4, as that answer says nothing about the repository.
A malformed or stale intent value is refused after them, and before the pull request ID in the path is looked at.

`GET /-/forge/v1/repos/{org}/{repo}/write-intent` answers 200 with `{"intent":"<value>"}`.
It doesn't check which account and repository the client expects.
A client that asks storage and the forge with separate tokens can get an intent for a different account.
The same repository name can also lead to another repository ID.

`GET /-/forge/v1/repos/{org}/{repo}/write-intent/checked` compares the IDs that the forge gets from storage with the ones the client got from storage ([Spec 13, Storage API](13-storage-api.md), sections 4.1 and 6).
The client sends the account ID in `Margit-Expected-Account-ID` and the repository ID in `Margit-Expected-Repository-ID`.
Each header holds one ULID of 26 uppercase Crockford base32 characters, with a first digit from `0` to `7`.
The headers test equality only.
The answer gives neither ID.

- A server MUST finish the write access checks of section 4 before it examines either header, because neither header proves who the caller is.
- A server MUST answer 400 if either header is missing, repeated or malformed, even if the other names a different ID.
- With two well-formed headers, a server MUST answer 409 with the message `write identity mismatch` if either ID differs from the one storage returned.
- If both IDs match, a server MUST answer 200 with only `{"checked_intent":"<value>"}`, using the same value it would return for the first GET.
- A client requesting the check MUST accept only a 200 with a JSON object whose sole field is `checked_intent` holding a well-formed intent value.
- It MUST NOT follow a redirect or fall back to another route or credential, because it would lose the check or send private values to another host.

The client waits for the intent value before it asks the person to confirm the change or, in a script, reads the state it acts on.
It stores the request, the key, the intent value and both IDs from storage before it sends the request.
A client using the checked GET also saves the original storage and forge origins with the IDs, because a restored copy can have the same IDs ([ADR 0127](../adr/0127-cli-write-destinations.md)).
Before making any request on retry or reconfirmation, that client compares both normalized origins with the saved pair.
It stops if either saved origin is missing or either origin differs.

- A client MUST NOT replace the intent value of a change that the person has already confirmed, except as described below, because an old decision would then pass for a new one.
  The forge can't detect this.

The answer `intent value is stale` refuses only the send that it answers.
If the client never sent the key before, nothing changed, and it starts again with a GET.
If it did and never got a success, an earlier send can have made the change.
The same goes for a request that was first sent without the header, to a server that didn't ask for it yet.
The client then tells the person that the outcome is unknown.
With the unchecked GET, it gets a new value first, then asks storage for both IDs and compares them with those of the first send.
With the checked GET, it asks storage for both IDs first and sends them to the forge for a new value only if both match those of the first send.
It stops if either saved ID is missing, either ID differs or the GET fails.
Otherwise it asks the person to confirm again and sends the same request and key with the new value.
The answer is the first result if the key is recorded, and otherwise the server handles the request as new.
An edit of section 6.18 is an exception, because a restored database can have another text under the same revision.
The client reads the description again and lets the person make a new edit with a new key.

- A client MUST NOT retry with a new intent value when the account ID or the repository ID differs from that of the first send or wasn't stored, because the key is unknown under other IDs and the server would make the change again.

#### 5.1.1. Recognizing a refusal

A proxy can forward a request and then answer with a 409 of its own.
A client MUST NOT treat an error as a refusal of a write with an intent value unless the route, status and exact `message` in the error body of section 3 match one row below.

Open is `POST /-/forge/v1/repos/{org}/{repo}/pulls`.
The other routes start with that path and `/{id}/`.
Refresh, comment and close use POST on `versions`, `comments` and `close`.
Edit, assign and merge use POST on `description`, `reviewers` and `merge`.
Unassign uses DELETE on `reviewers/{handle}`.

| Route | Status | Exact `message` | Action |
| --- | --- | --- | --- |
| All eight | 409 | `intent value is stale` | Follow section 5.1 |
| All eight | 409 | `the Idempotency-Key was used for another request` | Stop |
| Open, refresh | 409 | `storage refused to register the version, so a new request needs a new Idempotency-Key` | Key settled |
| Open, refresh | 409 | `another login of this account started the request, and only that login can finish it` | Keep pending |
| Refresh | 409 | `the pull request was closed, merged or refreshed before the new version was published` | Key settled |
| Refresh, close, merge | 409 | `the pull request is already closed` | Stop |
| Assign, unassign | 409 | `the pull request is closed` | Stop |
| Refresh, close, merge | 409 | `version_id is not the current version of the pull request` | Stop |
| Refresh, close, assign, unassign, merge | 409 | `the pull request is already merged` | Stop |
| Refresh, close, assign, unassign | 409 | `a merge of the pull request is pending` | Keep pending |
| Merge | 409 | `a merge of the pull request is pending` | Stop |
| Edit | 403 | `only the person who opened the pull request can edit its description` | Stop |
| Edit | 409 | `the description has changed` | Stop |
| Assign | 422 | `nobody with this handle can be assigned` | Stop |
| Merge | 409 | `the merge was canceled, so a new merge needs a new Idempotency-Key` | Key settled |
| Merge | 409 | `storage doesn't confirm the registration of the version, so it can't be merged now` | Stop |
| Merge | 422 | `the version isn't registered in storage, so it can't be merged` | Stop |
| Merge | 422 | `the values of this merge are too large for storage` | Stop |

"Stop" and "Key settled" both end retries.
With "Stop" the outcome of an earlier send remains unknown.
The three answers marked "Key settled" also settle an earlier send with that key (sections 5.2 and 6.23).
Even those answers can't rule out a change lost in a restore.
After any recognized 409 on a merge except a stale intent, another merge needs fresh confirmation and a new key.

With "Keep pending" the client retains the request, key and intent for retry and reports the outcome as unknown ([ADR 0128](../adr/0128-cli-write-retries.md)).
It does the same for a lost or malformed reply and any other error, including a 404, a 422 about the branches and a 503 while this merge awaits a receipt.

### 5.2. Registering in storage

Approvals count only for a version that storage registered itself ([Spec 13, Storage API](13-storage-api.md), section 4.5).
A forge with a forge client credential therefore registers a pull request and each later version, and shows them only afterwards.
The credential is optional.
A forge without it registers nothing, and for it this section matters only under a key that started a registration while the forge had one.
If the operator configures a credential that is malformed or can't be read, margit's forge doesn't start, because it would otherwise open pull requests that can never get independent review.
It doesn't start either if the file with its OIDC client secret contains the secret of the credential, because it sends the client secret to the identity provider.
The check covers the whole file, because the forge trims trailing whitespace from the client secret, and a secret of random bytes can end in it.
The forge also refuses to start if the percent-decoded password in the URL of its database contains the secret, because whoever learns that password would then also hold the credential.

The comparison of section 6.1 or 6.8 also asks for the repository's review marker ([Spec 13, Storage API](13-storage-api.md), section 8.6).
A null marker means that storage can't register there, and the server then opens or refreshes without registration.
It also refreshes without one, and without asking for the marker, if the pull request was opened without one, because storage refuses a version of a pull request that it doesn't know.
In every other case it records the attempt under the key, registers the version with the caller's token and then publishes it.

The reply to a registration can be lost, and a registration that storage has can't be taken back.
So a key that has started one never leads to anything else.
A retry continues the attempt without a comparison, and gets the commits that the first request recorded.

- A server that registers MUST take the marker, both tips and the merge base from one comparison, because a registration is refused unless they fit together.
- It MUST answer 503 and store nothing when the comparison doesn't say whether there is a marker, as from a storage pod of an older version, because a pull request that is opened without registration can never get one.
- It MUST answer 503 and store nothing for a new refresh if its records hold more than one published registration that opened the pull request, because it can't tell which one storage has, and MUST NOT refresh without registration instead.
- It MUST NOT open or refresh a pull request without registration under a key that has started one, also when the marker is null by then or the forge has no credential anymore, because storage can have the registration.
- It MUST commit the key, the IDs and every value that it sends before it sends them, because it could otherwise not ask for them after a lost reply.
- It MUST ask storage for the registration by its IDs before it sends one again whose outcome is unknown, and MUST send the recorded values and not those of the branches now.
- It MUST record a send and read whether another one is unresolved in the same atomic step, before it asks storage, because another pod can otherwise send in between and lose the reply.
  A send that it recorded and then didn't make counts as one that registered nothing only once the server has committed that result.
  If the reply to the commit that records the send is lost, the server doesn't make the send, but it can't tell whether the send was recorded.
  It then leaves the count as it is, because subtracting a send that was never added could hide another one that can still commit.
  A recorded send without a result stays unresolved, and the next attempt to send asks storage first.
- It MUST NOT send the registration of a refresh once a close, a merge or another refresh has committed first, and MUST answer 409 to every retry from then on, because the forge can never publish that version.
  The same goes for a request whose own send or lookup fails after the close, the merge or the other refresh has committed.
  If the outcome of any send is unknown, the attempt still stays pending until storage answers with the registration ([Spec 13, Storage API](13-storage-api.md), section 4.5.1).
  A close that commits after the last check and before the send can still leave the version in storage, unpublished.
- It MUST NOT publish a refresh while a merge of the pull request is pending, and MUST leave the attempt pending when that merge stops the send or the publication, because the pull request opens again if the merge is cancelled.
  The answer is then 409, and a retry after a cancellation continues the attempt with the recorded values.
  The server sends nothing if it finds the merge before the send.
  A merge that is reserved during a send doesn't change what storage's answer to it proves.
  An unknown outcome is still 503, and a refusal that no other try can overcome still ends the attempt if no other send can commit it.
- It MUST NOT publish before storage has answered with every recorded value and the checks of write access and the repository ID have passed again after that answer, because registering can take long enough for the caller to lose access.
- It MUST record the organization and repository name of the request with the pull request in the same transaction that publishes, and MUST NOT change that name for a retry of a published request, an attempt that ends without a publication or a version without registration, because only then has storage confirmed where the name leads.
  The name is for finding the repository later without a person ([ADR 0112](../adr/0112-automatic-pull-request-versions.md#forge)), and no response holds it.
  The repository ID alone still says which repository the pull request belongs to, because a name can later lead to another one.
- It MUST NOT end an attempt because of a refusal while another send of the same registration can still commit.
- It MUST NOT show an unpublished registration or its IDs in any response, because the forge may never publish it.
- It MUST resolve the repository again (section 4) before it sends a 409 of this section, because each one tells the caller about the repository.

| Outcome | Answer | The same request again |
| --- | --- | --- |
| Storage has the registration, and the forge published it | 201 | Gets the same answer |
| Storage gave no answer that proves an outcome, or a refusal that another try can overcome | 503 | Continues the attempt |
| Storage refused the registration, and no other send can commit it | 409 | Gets 409. Only a new key starts another attempt |
| Storage doesn't have it, and another login of the account started it | 409 | Can succeed with the first login, because storage records the subject |
| A pending merge stopped the send or the publication of a refresh | 409 | Continues the attempt if the merge is cancelled, and otherwise gets 409 |
| A close, a merge or another refresh came before the publication | 409 | Gets 409 |

The last row goes before the second and the fourth one, because no later answer of storage and no other login can make that version publishable.

A forge without the credential can't ask storage or publish, so it gives these answers from its own records and changes none of them.
It answers 503 for a registration that is still pending, also to another login of the account.
The exception is a pending refresh when a close, a merge or another refresh has committed first, which is 409 here too.
A merge that is only pending makes no difference here, because the registration can still be published.

A 401, 403 or 429 from storage on the registration itself is a 503 here.
It can follow the commit, and a 403 can mean that storage refused the forge's credential.
A comparison near the client's size limit can be 422 only because it also carries the marker, and the server doesn't then fall back to opening without registration.

### 5.3. Requesting an automatic version

A push moves the source branch, and until somebody refreshes the pull request nobody can review the new commits.
A forge can ask storage for a version by itself then, without a person ([ADR 0112](../adr/0112-automatic-pull-request-versions.md)).
Several pods can see the same move, and a pod can stop before it learns what storage did.
So the forge first records the whole request in its database, and every pod sends that one.

Storage reports the move as the `seq` of the last update of the source branch.
That number only grows, so a report that the source moved stays true for as long as its version is the current one.
The source can move again after the report, and only a new report shows the later `seq`.
A move of only the target branch leads to no request.

- A forge MUST check, in the same atomic step that records a request, that the pull request is open, that the version in storage's report is the current one, that it was registered with the marker in the report and that the repository's name is known, because a close, a merge or a refresh could otherwise come in between.
- It MUST commit the new version ID, the previous version ID, the `seq` of the move, the repository ID and name, the marker and its client ID before it sends them, and MUST NOT change them afterwards, because storage gives its first answer again only to the same request from the same client.
- It MUST NOT record a second request for the same move of a pull request, whatever became of the first, because two pods could otherwise ask for two versions.
- It MUST NOT let a request block a close, a merge or a refresh, because no person asked for it.

The name only finds the repository.
It can lead to another one by the time of a send, so the request carries the repository ID too, which alone says where the pull request belongs.

A move keeps its first request even if the current version is another one by then.
That happens when a person's version, which storage registered before the move, is published after the request was recorded.

Every pod can find the same request, so a pod claims each send before it makes it.
Claims of the same request run one after the other, and each one is refused until the stored wait has passed.
The wait starts when a claim updates the request, and the next claim compares it with the time of its own update.

- A forge MUST claim every send first, in one atomic step that repeats the checks above and also checks that the request is pending and due and was recorded with the marker in the report and the forge's client ID, because the pull request can have changed since the last send.
- It MUST record in the same step that the next send is due 10 seconds after the first claim updates the request, and after twice the previous wait for each later claim, up to 15 minutes, because a refusal or a lost reply can repeat for hours.
- It MUST NOT send unless it knows that the claim was committed, because another pod could otherwise claim the same send.

A pending merge refuses the claim and leaves the wait as it is, so the request goes on if the merge is cancelled.
A claim is not a lock.
If a claim takes longer than the wait to commit, or a send takes longer than the wait, another pod can claim and send the same request at the same time.
If storage has registered the version, it answers the same request with that registration again.
It doesn't repeat a refusal, so the same request can get another answer later, for example after compaction made room for it.

Storage answers a registered request with the two tips and their merge base.
The forge then publishes the version, which makes it the current one of the pull request.
The current version can be another one than the request names, if a person's version that storage registered before the move was published in the meantime.
The forge then needs a report about that version.

- Before a forge publishes a version, it MUST have storage's answer to the recorded request and a report from storage that the source branch of the current version last moved at the `seq` in the request, because a version that was registered after that move must not be replaced.
- It MUST check, in the same atomic step that publishes the version, that the request is pending and equals the one that was sent, that the report has its marker and was made to its client, and that the pull request is still open at the version in the report, which was registered with that marker, because all of this can change while storage answers.
- It MUST take the source tip, the target tip and the merge base from storage's answer and the refs from the previous version in the request, and MUST NOT name an author, because no person asked for the version.
- It MUST store the version, make it the current one and mark the request as published in that one step, because a pod can stop at any point.
- It MUST NOT change an earlier version or its comments, or move them to the new version.
- It MUST leave the request pending while a merge is pending, because the merge can still be cancelled.
- After a pending merge has refused a publication and was cancelled, it MUST get a new report from storage before it publishes, and MUST NOT use one from before the cancellation, even if the current version is the same, because the source can have moved while the merge was pending.
- If the request is already published, it MUST change nothing, and report success only if the published version has the commits of the answer.

The cancelled merge leaves the current version as it was, so the version alone doesn't show that the source moved.
A pod can also receive a report and pause while a merge starts and is cancelled, and it sees neither.
The forge keeps a record of every cancelled merge, so it can count them.

- A forge MUST count the cancelled merges of the current version before it asks for the report that it publishes with, and MUST refuse the publication if the number has changed in the atomic step that publishes, because the report can then be from before a cancellation.

The check needs no time and no order of IDs, because the clocks of two pods can differ.
If the new report names a later `seq`, the forge records a request for that move and doesn't publish the earlier one.

Of several pods that publish the same answer, one publishes the version and the others find it published.
So does a pod that repeats a publication after it lost the reply of its database.
Approvals stay in storage, each with the version that it was given to.

A request that can never be published has to end, or a forge would send it for as long as its database exists.
Three things end it.
The pull request is closed or merged, storage refuses the request as `superseded`, or a published version was registered after the move and so already has it.
The first needs nothing from storage.
The second is final because `seq` only grows.
The third can be shown in two ways.
The request of a published automatic version holds the `seq` of its move.
Storage registers a version only for the last move, so a later `seq` than the one in the pending request shows that the version came after that move.
This stays true when the source branch moves again or is deleted, and when another version becomes the current one, for example because a person refreshes.
A version that a person requested records no move, and neither its ID nor its time shows whether storage registered it after one.
For the current version, whoever requested it, storage can also report that the source branch hasn't moved since it registered the version, and that the last move before that is the one in the request or a later one.

- A forge MUST end a request only while it is pending, and MUST NOT change a published one, because its version is already shown.
- It MUST check the state of the pull request in the same atomic step that ends the request, and MUST NOT end it while a merge is pending, because the merge can still be cancelled.
- It MUST NOT end the request of an open pull request because of an unknown outcome or a refusal other than `superseded`, because the same request can succeed later.
- It MUST NOT end a request because of a version unless that version was published for the same pull request, was registered with the marker of the request, and is shown by its own request or, if it is the current version, by a report from storage to have been registered after the move, because the commits of the move could otherwise be in no version.
- It MUST NOT use a report for this unless storage made it to the client of the request, and it says that the source branch hasn't moved since the registration and last moved at the `seq` in the request or later, because any other report leaves open which came first.
- It MUST NOT end a request because of an automatic version that its records also name as registered by a person, in whatever state that registration is, because storage keeps only one kind under an ID and the forge can't tell which.

A refusal because the manifest is too large ends nothing, because compaction can make room.
A report that the source has moved again since the current version ends nothing by itself either, even if its `seq` is later than the one in the request.
It doesn't say whether the move in the request came before or after the registration.
A close, a merge or a refresh doesn't end the request itself, so a request can stay pending for a while after one.

Ending a request prevents later claims and its publication, but it can't take back a send.
A pod can claim a send and pause while another pod ends the request.
If the first pod then sends it, storage can still register the version, and no forge publishes it.

A pod can stop between any two of these steps, so the database is the only place that knows which requests are left.
After a restart, a forge reads its pending requests from there and continues each one.
A published automatic version for a later move can end a request without a report.
Any other request of an open pull request needs a new report about the version that is current now.
One that waits for a merge or for its next send needs no send yet.

- A forge MUST look up its pending requests in all repositories by its own client ID, because storage gives its first answer again only to the same client.
- It MUST take the repository of each request from the recorded repository ID, and MUST NOT take it from the recorded name, because the name can lead to another repository by now.
- It MUST include the pending requests of closed and merged pull requests, because a close or a merge doesn't end them.

A forge that continues a request of an open pull request asks storage twice.
The first report shows whether the current version already has the move, which ends the request, or whether the request still needs a send.
The second one shows whether the answer can still be published.

- Before a forge claims a send, it MUST get a new report from storage about the version that is current now, because the source can have moved, or a merge can have been cancelled, since the last one.
- It MUST NOT claim or send another request in place of the one that it continues, even if the report names the move of the other, because each request has its own wait and its own answer.
- After storage answers the request, a forge MUST get another report about that version, and MUST NOT publish the answer if the report names another last move than the request, because the source can move, and a merge can start and be cancelled, during the send.
- It MUST NOT publish the answer if the second report contradicts the first one, because the `seq` of a branch only grows, and a report that goes back can hide a later move.
- It MUST NOT keep a database transaction open while it waits for storage, because a slow storage could otherwise block a close, a merge or a refresh.

A report contradicts an earlier one about the same version if it names an earlier `seq` for a branch, if it names the same `seq` but differs on whether the branch has moved, or if it names a later `seq` for a branch that it says hasn't moved.
The forge counts the cancelled merges when it claims the send, so a merge that is cancelled during the send or the second report stops the publication.
The request then stays pending, and a later send gets the first answer again and new reports.

The first report can name a later move than the request.
The forge still sends the request then, because only storage knows whether an earlier send registered it.
Storage refuses it as `superseded`, which ends it, or repeats its first answer, which the forge doesn't publish.
In the second case the request stays pending until the version for the later move is published or something else above ends it.

Before any of this, a forge has to find the moves.
It reads from its database which versions to ask storage about, across all repositories.

- A forge that looks for moves MUST ask storage only about the current version of an open pull request, and only if that version was published with its registration, because storage has no record of another one and a request can't be recorded while a merge is pending.
- It MUST name the repository ID that it recorded for the pull request and the marker that the version was registered with, which for an automatic version is that of the registration that opened the pull request, because the name alone can lead to another repository.

A pull request without a recorded repository name has no path to ask at, so it waits for a person's next refresh.
The forge can also leave out a pull request whose records contradict each other, for example if two published registrations claim to have opened it, because it could record no request for it.
What the database says can change before storage answers, so the forge checks it again when it records a request.

The question is the request for moved versions of [Spec 13, Storage API](13-storage-api.md), section 4.5.2.
It can be about up to 100 versions, and storage answers it from one manifest.
The answer says for each version whether each branch has moved since the registration, and the `seq` of its last move.
A branch that moved away and back has moved, so equal commits never mean that nothing happened.
Several pushes between two questions are one move for the forge, because it only learns the last `seq`.

- A forge MUST ask with its own credential, as one client, and MUST NOT use a person's, because nobody has to be there when it polls and storage repeats an answer to a registration only to the client that sent it.
- It MUST NOT put versions with different repository IDs, names or markers in one question, because storage checks the repository ID and the marker once for the whole question.
- It MUST NOT record a request from an answer unless the whole answer has the repository ID and the marker of the question, exactly its versions in the same order, and for both branches of each version a `seq` of at least 2, because a wrong entry leaves open which versions the other entries are about.
- It MUST NOT record a request for a version of which only the target branch moved, because every merge to the target would otherwise add a version to every open pull request.
- It MUST NOT keep a database transaction open while it asks, because a slow storage could otherwise block a close, a merge or a refresh.
- It MUST go on with the other questions after one fails, because one unreachable or damaged repository could otherwise keep every other one from being polled.

`seq` 1 creates the repository, so no branch has its last move there.
A pull request that was closed, merged or refreshed since the forge read its list gets no request from the old answer.
The forge doesn't need to remember a failed question, because the next answer still names the last move.

A poll is one round over both lists.
The forge first asks about the open versions of every repository and records the moves, and then continues its pending requests, so a move can become a version in the round that finds it.
A round keeps nothing for the next one except what is in the database, so another pod can go on after a restart.

- A forge that polls MUST go on with the other requests after one fails, and with its pending requests after it can't read which versions to ask about, because one damaged repository or one failed read could otherwise keep every other request waiting.

For each committed claim the forge sends the recorded request once, as in [Spec 13, Storage API](13-storage-api.md), section 4.5.3.
It uses the credential of the client that recorded the request, because only that client gets the original answer after a lost reply.

Polling is off by default.
With `-automatic-versions` each forge pod starts a round at startup and reads both lists in pages of 100.
It waits 30 seconds after each round, even if the round failed.
The interval between two checks of the same version therefore includes the time spent polling.

## 6. Pull requests

| Method and path | Caller needs | Success |
| --- | --- | --- |
| `GET /-/forge/v1/repos/{org}/{repo}/write-intent` | An account and write access | 200 and an intent value (section 5.1) |
| `GET /-/forge/v1/repos/{org}/{repo}/write-intent/checked` | An account and write access | 200 and an intent value for the expected IDs (section 5.1) |
| `POST /-/forge/v1/repos/{org}/{repo}/pulls` | An account and write access | 201 and a pull request |
| `GET /-/forge/v1/repos/{org}/{repo}/pulls` | Read access | 200 and a page of pull requests |
| `GET /-/forge/v1/repos/{org}/{repo}/pulls/{id}` | Read access | 200 and a pull request |
| `GET /-/forge/v1/repos/{org}/{repo}/pulls/{id}/versions/{version}/diff` | Read access | 200 and a `Comparison`, or a patch for `Accept: text/plain` |
| `GET /-/forge/v1/repos/{org}/{repo}/pulls/{id}/versions/{version}/diff/file` | Read access | 200 and the patch of one file |
| `POST /-/forge/v1/repos/{org}/{repo}/pulls/{id}/close` | An account and write access | 200 and a pull request |
| `POST /-/forge/v1/repos/{org}/{repo}/pulls/{id}/versions` | An account and write access | 201 and a pull request |
| `GET /-/forge/v1/repos/{org}/{repo}/pulls/{id}/versions` | Read access | 200 and a page of versions |
| `POST /-/forge/v1/repos/{org}/{repo}/pulls/{id}/comments` | An account and write access | 201 and a comment |
| `POST /-/forge/v1/repos/{org}/{repo}/pulls/{id}/approvals` | An account and write access | 200 and the IDs and sequence number of the approval (section 6.25) |
| `POST /-/forge/v1/repos/{org}/{repo}/pulls/{id}/description` | The account that opened it, and write access | 200 and a pull request |
| `GET /-/forge/v1/repos/{org}/{repo}/pulls/{id}/versions/{version}/comments` | Read access | 200 and a page of comments |

### 6.1. Opening

The body has four fields, and all but `description` are required.

| Field | Value |
| --- | --- |
| `title` | 1 to 256 characters without NUL |
| `description` | Text without NUL, empty if the field is missing |
| `source_ref` | Full name of the branch with the change, such as `refs/heads/topic`, at most 1000 bytes |
| `target_ref` | Full name of the branch to merge into, at most 1000 bytes |

The two names differ and both start with `refs/heads/`.
A value that breaks these rules is 422.
Only the limit of 16 KiB on the whole request (section 3) bounds the length of the description.
A branch whose name isn't valid UTF-8 can't be named in JSON, so no pull request can use it.

The server compares the branches with the caller's token ([Spec 13, Storage API](13-storage-api.md), section 8.6), with the target as `base` and the source as `head`.
A missing branch and branches without a common ancestor are 422.

- A server MUST record both tips and the merge base from one comparison, because two requests could see the branches at different times.
- A server MUST check write access and the repository ID again after the comparison and before it stores the pull request, because the comparison names no repository and can take long enough for the caller to lose access.

### 6.2. Reading

A pull request belongs to a repository ID and not to a name.

- A server MUST look a pull request up by the repository ID and the pull request ID together, and answer 404 for a pull request of another repository.

The response has the current state and the current version.
The commits in it stay as recorded when a branch moves, so the version also has `outdated`, which says whether the branches have left those commits.
The server learns that from storage, with the caller's token.

It first asks for one page of the branches, up to 100 refs that start with `refs/heads/` ([Spec 13, Storage API](13-storage-api.md), section 7).
Storage reads the page from one manifest and runs no git for it.
The refs are in byte order of their names, so a branch that is missing from the page and sorts before its last ref isn't on a later page either.
Storage lets a branch point only at a commit ([Spec 8, Git over HTTP](08-git-http.md)), so its `oid` can be compared with the recorded commit as it is.

| The page has | `outdated` |
| --- | --- |
| Either branch, at another commit than the recorded one | true |
| Both branches, at the recorded commits | false |
| Not both, and it is the only page | true, because a branch is gone |
| Not both, and a missing one sorts before the last ref in the page | true, because a branch is gone |
| Not both, each missing one sorts after the last ref in the page, and there are more pages | Not known yet |

In the last case the server compares the two branches as in section 6.1 and uses only the tips in that answer.
A comparison that is too large for the server then means `outdated`, because the one of the recorded commits fit.
When the page has the answer, the size of the comparison doesn't matter for `outdated`.

- A server MUST set `outdated` to true when either branch points at another commit or is gone, or when the branches have no common ancestor anymore, because a reader would otherwise take an old comparison for the current one.
- A server MUST NOT answer from tips that it read in two requests, because a branch can move between them and the two tips may never have existed together.
- A server MUST answer 503 when the list of branches is malformed, because a branch that is missing from it by mistake would look deleted.

`outdated` doesn't say which branch has moved, or whether the target can still move to the source without a merge commit.
Four more fields of the version do ([ADR 0112](../adr/0112-automatic-pull-request-versions.md)).

`source_moved` and `target_moved` are true when the branch points at another commit than the recorded one or is gone, and null when the server doesn't know of a move.
They are never false.
A branch can move away and back to the same commit, and storage then refuses the version although its tips are the recorded ones ([ADR 0086](../adr/0086-approval-attestations.md)).
The tips can't show this, so a branch at its recorded commit has null unless storage's record of branch moves shows otherwise.
With that record, `outdated` can be true although both tips are the recorded ones.

`fast_forward` compares the two current tips, and not the recorded ones.

| Current tips | `fast_forward` |
| --- | --- |
| The source is ahead of the target, so the target is their merge base | `possible` |
| Each branch has commits that the other lacks | `rebase_needed` |
| The target contains the source, or both are the same commit | `integrated` |
| A branch is gone, the branches have no common ancestor, or the comparison failed or was too large | null |

`integrated` doesn't mean that the pull request was merged.
A push can have put the same commits on the target, so `state` stays `open` until a receipt shows a merge (section 6.3).
`possible` doesn't promise a merge either, because it says nothing about reviews, checks or the rules of the target branch.

`fast_forward_reason` says why `fast_forward` is null, and is null itself when `fast_forward` has a value.

| `fast_forward_reason` | Meaning |
| --- | --- |
| `branch_gone` | The page of branches shows that at least one branch is gone |
| `not_comparable` | Storage answered the comparison with 404, because a branch is gone or the branches have no common ancestor |
| `comparison_too_large` | The comparison is too large for the server |
| `comparison_failed` | Storage gave no valid answer in time, or too little time was left to ask |

Storage answers 404 in both cases of `not_comparable`, so the server can't tell them apart.
Only `comparison_failed` can change while both branches stay as they are, so it is the only one for which the same request is worth sending again at once.
The others can change after a push, or after another pull request is merged, because a merge moves its target branch without a push (section 6.23).
If two branches have no common ancestor and such a merge gives the target a commit that contains both histories, `not_comparable` becomes `integrated`.
A later version can add values, and a client that gets an unknown one knows only that `fast_forward` is null.

The merge base follows from the two tips.
When the page shows both branches at the recorded commits, the server therefore uses the recorded merge base and makes no comparison.
When the page shows that a branch is gone, there is nothing to compare.
In every other case the server compares the branches as in section 6.1.
If the comparison succeeds, all the fields come from it, and `outdated` can then be false although the page said otherwise, because a branch moved back in between.
If it gives no answer, `fast_forward` is null, `fast_forward_reason` says what became of the comparison, and the other three come from the page.
If the page had no answer either, a 404 or a comparison that is too large means `outdated` with that reason and the other three null, and any other failure is an error (section 7).

margit gives a comparison at most 20 seconds when the page already has an answer, and keeps the last 10 of the request's 90 seconds for the access check that follows (section 4).
If less is left, it makes no comparison.

With `-automatic-versions`, the server then also asks storage for its record of branch moves ([ADR 0132](../adr/0132-matched-branch-movement.md)).
It asks only if a branch isn't known to have moved, and not after `branch_gone`, `not_comparable` or `comparison_too_large`, because the comparison below would then fail too.
The question is the request for moved versions of [Spec 13, Storage API](13-storage-api.md), section 4.5.2, for this one version.

1. If the record adds no move to those that the tips show, the answer stays as it is.
1. Otherwise the server compares the branches with `review=true` ([Spec 13](13-storage-api.md), section 8.6), which returns the marker and the `seq` of the last move of each branch.
1. If a `seq` differs from the one in the record, a branch moved between the two answers, and the server asks for both once more.
1. If the marker and both `seq` match, all the fields come from this comparison.
   Each branch that moved according to the record has true, and so does `outdated`.

In every other case, the answer of the tips stays.
The comparison that the page made necessary and all of these calls share the 20 seconds.
When the page had no answer, the time starts after the comparison that gave one.
Without `-automatic-versions`, or without the permission for the repository, only the tips count.

- A server MUST NOT send false for `source_moved` or `target_moved`, even when storage reports no move, because equal tips don't show that a branch never moved and a client can refuse an answer with false.
- A server MUST send null for `source_moved`, `target_moved` or `fast_forward` when it doesn't know the value, and MUST NOT leave the field out, because a client could otherwise not tell an unknown value from a server that predates the field.
- A server MUST take `outdated`, `source_moved`, `target_moved` and `fast_forward` in one response from the same answer of storage, or from a comparison and a record of branch moves that match as described above, because together they could otherwise describe branches that never existed at the same time.
- A server MUST NOT refuse the request because the comparison fails when the page of branches has already shown that the version is outdated, because the rest of the answer doesn't depend on it.
- A server MUST send one of the values above for `fast_forward_reason` when `fast_forward` is null, and null when it isn't, because a client could otherwise not tell a deleted branch from a comparison that failed.
- A server MUST NOT put text or a status from storage in `fast_forward_reason`, because that text can name things that the answer doesn't show.
- A server MUST treat a comparison in which a tip or the merge base is missing, malformed or all zeros as failed, because it would otherwise classify branches from a damaged answer.
- A server MUST NOT ask for the record unless the operator has turned automatic versions on, because each refusal of a client without the permission counts toward the limit on how many storage logs.
- It MUST ask with the forge credential alone, and only about the current version of an open pull request that was published with its registration, because storage has no record of another one.
- It MUST make the comparison with the caller's token, because the forge credential doesn't show that the caller may read the branches.
- It MUST NOT use the record unless the comparison has the marker that the version was registered with and both sequence numbers of the record, because a branch can move between the two answers.
- It MUST keep the answer of the tips when the record or the comparison fails, is missing a value or doesn't match, and MUST NOT take a comparison that is too large for a sign of a move, because the review fields count toward the size limit.
- It MUST bound all of these calls together and leave time for the access check that follows (section 4), because the answer of the tips doesn't depend on them.

Only the response to a GET of one pull request has these five fields.
A list leaves them out (section 6.4).
The response to a POST leaves them out too.
A retry repeats the first body except for the fields that section 5 names, and says nothing about what happened to the branches since.

### 6.3. The pull request body

This is the response to a GET of one pull request.

```json
{
  "id": "01JP...",
  "repository_id": "01JR...",
  "title": "Add search",
  "state": "open",
  "created_at": "2026-12-23T12:00:00.123456Z",
  "description": "Finds a file by its name.",
  "description_revision": 2,
  "description_edited_at": "2026-12-23T13:00:00.123456Z",
  "independent_review_eligible": false,
  "version": {
    "id": "01JV...",
    "source_ref": "refs/heads/topic",
    "target_ref": "refs/heads/main",
    "source_oid": "1111111111111111111111111111111111111111",
    "target_oid": "2222222222222222222222222222222222222222",
    "merge_base_oid": "3333333333333333333333333333333333333333",
    "created_at": "2026-12-23T12:00:00.123456Z",
    "outdated": true,
    "source_moved": true,
    "target_moved": null,
    "fast_forward": "possible",
    "fast_forward_reason": null
  }
}
```

IDs are ULIDs.

`state` says whether the pull request can still change, and how it ended if it can't.

| `state` | Meaning | Can become |
| --- | --- | --- |
| `open` | Nobody has closed or merged it, and no merge is pending | `merging`, `closed` |
| `merging` | The forge has reserved a merge and has no receipt for it from storage yet | `merged`, `open` |
| `merged` | A receipt from storage shows that the merge committed | Nothing |
| `closed` | A person ended it without a merge (section 6.7) | Nothing |

Storage commits a merge before the forge learns of it, so the target branch of a `merging` pull request can already have moved.
A cancelled merge makes the pull request `open` again, and another merge of the same version can then be reserved.

A client that reads the pull request again learns its state at that moment, and not what became of one merge.
Two reads can both say `merging` for different merges, and `merged` can come from a later merge than the one the client asked about.
The outcome of one merge is in the result that the forge records for that operation.
A client learns it by sending the same merge request again with the same key (section 6.23).

A merge, a close, a refresh and a change of the reviewers need the state `open`.
In the API, the refusal of each says whether the pull request is closed or merged or has a pending merge.
Only an open pull request can have the approval link (section 6.22).
Comments and edits of the description work in every state.
A merge moves the target branch, so a merged pull request is normally `outdated` (section 6.2), and that says nothing about whether the merge worked.
Both the optional API route of section 6.23 and the optional browser form of section 6.24 can reserve a merge.
A client can therefore see `merging` and `merged` even if the API merge route has never been enabled.

The web UI shows the state on the list and on the page of a pull request as Open, Merging, Merged or Closed.
The page marks an outdated version in every state, also after a merge, but only an open pull request can be refreshed.

`description` is empty if there is none.
It belongs to the pull request and not to a version.
`description_revision` is 1 for a new pull request and one higher after each edit (section 6.18).
`description_edited_at` is the time of the last edit, and missing before the first one.
The server stores the text as sent and doesn't interpret it, so a client that shows it in a page has to escape it.

`independent_review_eligible` says whether the server published the version in the response with its registration in storage (section 5.2).
Without one, no approval of the version can count as independent review.
Storage has to record who opened the pull request at the moment it is opened, and every later version too.
Registering a pull request later would rest on the forge's word alone, so one that was opened without registration stays false.
A registered pull request gets a version without registration when storage says that review has ended in the repository, or when the forge has no credential anymore.
The field is false for that version, and can be true again for a later one that is registered.
It is true for an automatic version, which a forge registers by itself without a person ([Spec 13, Storage API](13-storage-api.md), section 4.5), because the forge publishes one only with its registration.
Storage registers one only for a pull request that was opened with registration, so the field is false if the forge has no published registration of the opening, or more than one.
The response doesn't say that a version is automatic.

A true value doesn't promise that an approval can count.
Storage registers a version even if it can't tell which person introduced one of the commits, for example because a service account pushed it, and then refuses every approval.
Review can also have ended since, a branch can have moved, and the reader may be the one who opened the pull request.
Storage decides about each approval itself, and never asks the forge.

- A forge MUST NOT give the `state` of a pull request with a pending merge as `closed` or `merged`, or show it as either on the list or the page of a pull request, because the merge can still commit or be cancelled.
- A server MUST set `independent_review_eligible` to false for a pull request that was opened without registration in storage.
- A server MUST set it to true only for a version that it published with its registration in storage, because storage refuses every approval of an unregistered version.
- A server MUST answer 503 in place of a pull request with a version that its records name both as automatic and as registered by a person, because storage keeps only one kind under an ID and the forge can't tell which.
- A server MUST NOT put an account ID or a subject in a response.
  A subject identifies a person at the identity provider, and reading a repository gives no right to it.

### 6.4. Listing

The list holds pull requests in every state, each as in section 6.3 with its current version, but without `description` and the five fields of section 6.2 about its branches.
The body has one field, `pull_requests`, which is an empty list when there are none.

The commits in the list are the recorded ones, and the branches can have left them.
The server doesn't check, because that can take a comparison in storage for each pull request.
A client that needs to know reads the pull request itself (section 6.2).

The order is descending by ID.
An ID starts with the time in milliseconds, so the newest pull request comes first, and two from the same millisecond are in either order.
The list takes `limit` and `cursor` and sends a `Link` header as in [Spec 13, Storage API](13-storage-api.md), section 3.4.
A pull request that is opened while a client follows the links doesn't repeat or hide an older one.

- A server MUST list only pull requests of the repository ID that storage returned for the path.
- A server MUST refuse with 422 a `limit` that isn't an integer from 1 to 100, because the limit is what bounds a page.

### 6.5. Diff

The diff of a version shows what its source commit adds to its target commit since their merge base.
It answers what a reviewer of that version looked at, also after the branches have moved or were deleted.

By default the body is the `Comparison` of [Spec 13, Storage API](13-storage-api.md), section 8.6, with the recorded target commit as `base_oid` and the recorded source commit as `head_oid`.
It lists commits and changed files with their line counts, and holds no patch.
Names and emails in it come from the Git commits, which the caller can read in storage too.

A request with exactly one `Accept` header whose whole value is `text/plain` gets storage's patch from the recorded merge base to the recorded source commit instead, as `text/plain; charset=utf-8`.
The value is compared without regard to case or to spaces and tabs around it.
Any other `Accept`, such as a list or a media type with parameters, gets the default.
The patch can hold bytes that aren't UTF-8, and storage can show a large file in it as binary.
An error is JSON for these requests too.

A patch doesn't name the commits it was made from.
If the recorded merge base weren't an ancestor of the source commit, for example because somebody changed the database, storage would start the patch at an older commit.
If the recorded source commit were the ID of an annotated tag, storage would end the patch at the commit it tags.
Storage names both commits, so the server can compare them with the record without a second comparison.
Two branches that were merged into each other can have several merge bases, and storage picks one of them.
The recorded merge base is an ancestor of the source commit, so it is the only merge base of those two, and storage has nothing to pick.

An approval repeats the branches and commits that the reviewer saw ([Spec 13, Storage API](13-storage-api.md), section 4.6).
A patch has no place for them and a `Comparison` doesn't name the branches, so every diff has them in its headers.

| Header | Value | Field of the approval |
| --- | --- | --- |
| `Margit-Source-Ref-Raw` | The full name of the source branch, in standard base64 with padding | `source_ref_raw` |
| `Margit-Target-Ref-Raw` | The full name of the target branch, in the same form | `target_ref_raw` |
| `Margit-Source-Oid` | The recorded source commit | `source_oid` |
| `Margit-Target-Oid` | The recorded target commit | `target_oid` |
| `Margit-Merge-Base` | The recorded merge base | `merge_base` |

A branch name need not be UTF-8, and a header can't hold every byte safely, so a name is always in base64, also when it is ASCII.
A client can copy each value into the approval as it is.
The headers name what the version records and say nothing about where the branches are now.

- A server MUST send each of these headers exactly once with every successful diff, a patch and the patch of one file (section 6.5.1) included, because a reviewer could otherwise approve another comparison than the one they read.
- A server MUST NOT send them with an error, because an error shows no comparison.
- A server MUST look a version up by the repository ID, the pull request ID and the version ID together, and answer 404 unless all three belong together.
- A server MUST ask storage to compare the recorded commit IDs and never the branches, because a branch can have moved since.
- A server MUST ask for a patch with the recorded merge base as `base` and the recorded source commit as `head`, because a patch from another merge base would show another change without saying so.
- A server MUST answer 503 when the comparison has other tips or another merge base than the version records, because it then shows another change than the one under review.
- A server MUST answer 503 when storage doesn't confirm that a patch starts at the recorded merge base and ends at the recorded source commit ([Spec 13, Storage API](13-storage-api.md), section 8.6), because the headers would otherwise name another comparison than the patch shows.
- A server MUST pass on `truncated`, which is true when commits or files are missing from the lists, because a reader would otherwise take part of a change for all of it.
- A server MUST answer 422 when a patch is over its own limit or storage's, and MUST NOT send part of it, because a patch has no field that says it was cut.
  margit's limit in the forge is 1 MiB, below the 10 MiB of storage.

If storage doesn't have the recorded commits, or can't compare them, the answer is 422.

#### 6.5.1. One file

The patch of a whole version can be too large to send while the patch of each file in it is small.
A client can therefore read the `Comparison` first and then ask for the patch of one file in it.
The version lookup, the recorded commits, the headers and the limit of 1 MiB are those of the patch in section 6.5.

| Query parameter | Value |
| --- | --- |
| `path` | The bytes of the file's `path_raw`, percent-encoded |
| `old_path` | The bytes of its `old_path_raw`, percent-encoded, only for a renamed file |

Both are the decoded bytes and not the base64 text, and they need not be UTF-8.
A path is relative and has no empty, `.` or `..` name and no NUL.
`path` and `old_path` are each at most 4096 bytes, counted after percent-decoding.
`old_path` isn't empty and differs from `path`.

The answer is `text/plain; charset=utf-8` whatever the `Accept` header says, and an error is JSON.
This is a route of its own because a forge that doesn't know it answers 404.
An older forge would ignore a new parameter of the diff route and send the diff of the whole version.

A malformed query string is 400.
When storage denies the caller, is busy or can't answer, the status is the one in section 7 and not 422, because the file can still have a patch.

- A server MUST refuse with 422 a well-formed query that doesn't have exactly one `path`, at most one `old_path`, and values that follow the rules above, because a path that is read in two ways can name another file than the client meant.
- A server MUST answer 422 when storage answers that it has no such change, and MUST NOT send the patch of another file or of the whole version instead, because a reader would take it for the change of the file they opened.

Storage gives the same answer for a file that didn't change, for missing commits and when it is too old to know the request, so the 422 doesn't say which of them it was.

### 6.6. Comments

A comment belongs to one version.
The client names the version its user looked at, so a comment never moves to commits that its author didn't see.
The version need not be the current one, and the pull request can be closed.

A POST requires `version_id` and `body` and can also have either `parent_id` or `position`.

| Field | Value |
| --- | --- |
| `version_id` | ID of a version of the pull request in the path |
| `body` | At least 1 character, without NUL |
| `parent_id` | ID of the comment that this one replies to, only for a reply |
| `position` | Object naming a line in the diff of the version, only for a line comment |

For `version_id`, `body` and `parent_id`, a value that isn't a JSON string is 400, except that `null` counts as a missing field.
A `position` that isn't an object, even `null`, is 400.
Sending both a parent ID and a position is 422.
A missing required field, a `version_id` or `parent_id` that isn't a ULID and a `body` that breaks its rule are 422.
Only the limit of 16 KiB on the whole request (section 3) bounds the length of the text, and JSON escapes count toward it.

The response is the comment:

```json
{
  "id": "01JW...",
  "body": "Why is this a list?",
  "created_at": "2026-12-23T12:00:00.123456Z"
}
```

A reply also has `parent_id`, in this response and in the list, and any other comment lacks the field.
The parent can be a reply itself.

A line comment has the same `position` in the POST, its response and the list.
Comments on the whole version and replies omit it, even replies to a line comment.

| Field | Value |
| --- | --- |
| `side` | `old` for the merge base or `new` for the source commit |
| `path_raw` | Raw path on that side (section 6.5.1), in canonical standard base64 with padding |
| `line` | Line number in the file on that side, an integer from 1 to 2147483647 |

All three fields of `position` are required.
A missing or `null` field is 422.
Otherwise `side` and `path_raw` take strings and `line` takes a JSON number without a fraction or exponent.
A wrong type or number format is 400 and a value outside the rules above is 422.

The server checks a new position against the version's recorded diff (section 6.5).
Listing comments returns the stored positions even if the commits are gone.
For a rename, `old` uses the change's `old_path_raw` and `new` uses its `path_raw`.
An added file has only a new side and a deleted file only an old side.
For a change of file type, the deletion and addition belong to the same patch.
Context lines count on both sides.
A `Subproject commit` line counts where the patch shows it.
Patch headers and the marker for a missing final newline count on neither side.

The server stores the text as sent and doesn't interpret it, so a client that shows it in a page has to escape it.
The response doesn't say who wrote the comment.
The server records the author, but section 6.3 keeps account IDs and subjects out of every response.

The list has one field, `comments`, which is empty when there are none.
The order is ascending by ID, so the oldest comment comes first, and two from the same millisecond are in either order.
The list takes `limit` and `cursor` and sends a `Link` header, with the rules of section 6.4.
A comment gets its ID before it is committed, so a client that is following the links can miss one that is written meanwhile.
Reading the list again from the start finds it.
A reply can come before its parent, because the clocks of two servers can differ, and the two can be on different pages.

- A server MUST look the version of a comment up by the repository ID, the pull request ID and the version ID together, for a POST and for a list, and answer 404 unless all three belong together or section 5 requires 409, because a comment could otherwise be added to or read from another repository.
- A server MUST look the parent of a reply up by the repository ID, the pull request ID, the version ID and the comment ID together, and answer 404 unless all four belong together or section 5 requires 409, because a reply could otherwise point to a comment on other commits or in a repository that the caller can't read.
- After checking access and intent, a server MUST look up the key of a line comment before reading the diff, because the recorded commits can disappear after a successful POST.
  A retry returns the saved position without checking it again, even after a push or refresh.
  Changing the position under the same key is a conflict (section 5).
- For a new line comment, a server MUST match the raw path on the given side to exactly one listed change and use both paths of a rename for the file patch, because a path alone can show a rename as a deletion or addition.
  A missing or ambiguous match is 422, even if the comparison is truncated.
  If a path is missing from a truncated comparison, the message says the comparison was truncated.
- A server MUST answer 422 if the complete file patch has no hunk showing the line on that side, because the line would be outside the reviewed change.
  A change that the comparison marks as binary is 422 on both sides, even if a change of type leaves text on one side.
  The server needs the patch of one file (section 6.5.1) and answers 422 if that patch is missing or over 1 MiB.
  A rename between `a` and a path under it, such as `a/b`, has no such patch.
  When a file `a` replaces a directory `a` or the reverse, the answer for `a` is also 422 if the directory holds a file or submodule at any depth.
  Only the full patch shows these changes ([Spec 13, Storage API](13-storage-api.md#861-the-patch-of-one-file), section 8.6.1).
  A malformed patch from storage is 503.
- After checking the diff, a server MUST check write access to the same repository again before storing the comment or answering 422, because access or the repository ID can change during the comparison.
- Before that 422, a server MUST look up the key again after the write check, because another attempt can have committed meanwhile.
  The saved result or a key conflict takes precedence.

### 6.7. Closing

A close ends a pull request without merging it.
Any person with an account and write access can close it, not only the one who opened it.
Nothing opens it again.

The body has one required field, `version_id`, the ID of the version that the client takes for the current one.
A missing field and a string that isn't a ULID are 422.
As in section 6.6, `null` counts as a missing field, and any other value that isn't a string is 400.
The client names the version so that a close decided on an old page doesn't end a pull request that has changed since.

The response is the pull request as in section 6.3, with `state` set to `closed` and without the five fields of section 6.2 about its branches.
A pull request that is already closed is 409 for every request but a retry of the one that closed it.
So is one that is merged or has a pending merge, because a merge and a close can't both take effect.
If the merge is cancelled, the pull request is open again, and the same request with the same key can succeed.
The 409 has a different `message` for a used key, a closed pull request, a pending merge, a merged pull request and an old version.

The server records who closed the pull request, as an account ID and the subject of the login.
Section 6.3 keeps both out of every response.

- A server MUST look the version up by the repository ID, the pull request ID and the version ID together, and answer 404 unless all three belong together or section 5 requires 409, because a close could otherwise reach another repository.
- A server MUST check that the pull request is open and that the version is the current one in the same atomic step that closes it, and answer 409 without a change if either is false, because another request can close or change it after a separate check.
- A server MUST record the caller's account ID and subject in the step that closes the pull request, and MUST NOT change them on a retry, because a retry can come from another login of the same account.
- A server MUST NOT create, move or delete a ref when it closes a pull request, because closing decides nothing about the branches.

### 6.8. New versions

A push to either branch leaves the current version `outdated` (section 6.2) and doesn't change the pull request.
Somebody has to ask for a version with the new commits, and this is called a refresh.
Any person with an account and write access can ask, not only the one who opened the pull request.

The body has one required field, `version_id`, the ID of the version that the client takes for the current one, with the rules of section 6.7.
The client names it so that two people who refresh at once don't replace each other's version unseen.

The server compares the two branches of that version as in section 6.1.
A missing branch and branches without a common ancestor are 422, and the current version stays.
The branches need not have moved, so a new version can record the same commits as the one before.

The response is the pull request as in section 6.3 with the new version, and without the five fields of section 6.2 about its branches.
A pull request that is closed or merged, or that has a pending merge or another current version, is 409, with the messages of section 6.7.
The server answers so without a comparison if it is true before one.

An earlier version stays readable under its ID, with its diff (section 6.5) and its comments (section 6.6).
A client that doesn't have the ID finds it in the list of section 6.8.1.
A new version is registered in storage only as section 5.2 says, and a refresh never makes a pull request that was opened without registration eligible for independent review.

- A server MUST look the expected version up by the repository ID, the pull request ID and the version ID together, and answer 404 unless all three belong together or section 5 requires 409, because a refresh could otherwise reach another repository.
- A server MUST take both branch names from the expected version and never from the request, because a pull request that moves to other branches is another request.
- A server MUST record both tips and the merge base of the new version from one comparison, because two requests could see the branches at different times.
- A server MUST check write access and the repository ID again after the comparison and before it stores the new version, for the reason in section 6.1.
- A server MUST check that the pull request is open and that the expected version is the current one in the same atomic step that adds the new version and makes it the current one, and answer 409 without a change if either is false, because another request can close or refresh it during the comparison.
- A server MUST record the caller's account ID and subject as the author of the new version, and MUST NOT change who opened the pull request, because a refresh by somebody else doesn't make the change theirs.
- A server MUST NOT change an earlier version or its comments when it adds one, because they say what a reviewer looked at.

#### 6.8.1. Listing the versions

A refresh replaces the current version, and the comments on the one before stay with it.
A reader who wants to know what was reviewed earlier needs the IDs of the older versions, and this list has them.
It works in every state of the pull request.

```json
{
  "current_version_id": "01JX...",
  "versions": [
    {
      "id": "01JX...",
      "source_ref": "refs/heads/topic",
      "target_ref": "refs/heads/main",
      "source_oid": "4444444444444444444444444444444444444444",
      "target_oid": "2222222222222222222222222222222222222222",
      "merge_base_oid": "3333333333333333333333333333333333333333",
      "created_at": "2026-12-24T09:00:00.123456Z"
    }
  ]
}
```

Each version is as in section 6.3, without the five fields of section 6.2 about its branches, because the server compares no branches for a list.
The list has only published versions, so a registration that is pending or was refused isn't in it (section 5.2).
It doesn't say who made a version, because section 6.3 keeps account IDs and subjects out of every response.

The order is descending by ID, and the list takes `limit` and `cursor` and sends a `Link` header, with the rules of section 6.4.
The newest version normally comes first.
An ID holds the time of the server that made it, and the clocks of two servers can differ, so the current version can also come later or be on another page.
`versions` is empty when no version sorts after the cursor, and `current_version_id` is there all the same.

`current_version_id` and the versions of a page come from one state of the database.
Two pages can come from two states, because somebody can refresh the pull request in between.
A client that sees another `current_version_id` than on the page before starts again without a cursor, because the new version can be missing from the pages it has.

- A server MUST look the pull request of the list up by the repository ID and the pull request ID together, and answer 404 for a pull request of another repository.
- A server MUST name the current version in `current_version_id` on every page, because its place in the list doesn't identify it.

#### 6.8.2. The version pages

The web UI shows the same list and each version to a signed-in visitor who may read the repository.
Both pages come with the page of the pull request, which links to the list, and need none of the flags for the forms.

| Path | Shows |
| --- | --- |
| `GET /{org}/{repo}/pulls/{id}/versions` | 30 versions in the order of section 6.8.1, with the current one marked |
| `GET /{org}/{repo}/pulls/{id}/versions/{version}` | The title and state of the pull request, and the recorded commits, the diff and the comments of one version |

The list takes `cursor`, and `version` with the ID of the version to mark as selected.
The page of a version links to the list with its own ID there, so the visitor sees where they came from.
The mark stays when the visitor opens the next page.
The current version in the list links to the page of the pull request, where a visitor who may write finds the forms.

The page of a version takes `commit` and `cursor`, and says whether the version is the current one.
It doesn't say whether a branch has moved, because the forge compares no branches for it.
The page shows 30 comments at a time, oldest first, and a reply names its parent as on the page of the pull request.
A refresh doesn't disturb it, because an earlier version and its comments stay as they are.
Someone can still comment on an earlier version through section 6.6, and that comment appears here.

The next page of the list is different.
A new version would be missing from the pages that the visitor has seen, so the forge puts the ID of the current version in the cursor and answers 409 if it has changed.

- A forge MUST look the pull request and the version of these pages up by the repository ID and the IDs in the path together, and answer 404 unless all belong together, because a visitor could otherwise read another repository's versions or comments.
- A forge MUST NOT show a form that changes the pull request, or the link of section 6.22, on the page of a version, even of the current one, because a refresh can replace that version while the page is open.
- A forge MUST show only comments on the version in the path there, on every page of them, because a comment says something about the commits of its own version.

| Status of the pages | Meaning |
| --- | --- |
| 200 | The page, with a notice in place of a diff that can't be read |
| 401 | The visitor isn't signed in, or storage refused the session |
| 404 | Unknown repository, pull request or version, the visitor can't read the repository, the query is malformed, a `cursor`, `commit` or `version` that the page takes is invalid or repeated, or the version doesn't list the `commit` |
| 409 | The pull request was refreshed since the previous page of the list |
| 503 | Storage or the database can't answer, or the forge is busy |

### 6.9. The comment form

A browser has a session cookie and no access token, so it can't use the routes above.
The web UI therefore has a form of its own to comment on the current version, which the operator turns on separately, together with the close form of section 6.10 ([ADR 0090](../adr/0090-browser-review-actions.md)).
Each comment on the page also has a form to reply to it, which differs only in the field `parent_id`.
It makes the same record as section 6.6, under the same rules for keys.
It has no intent value, because its form token depends on the same CSRF key.

The form sends `POST /{org}/{repo}/pulls/{id}/comments` as `application/x-www-form-urlencoded`, with five fields, and a reply has a sixth.

| Field | Value |
| --- | --- |
| `csrf` | The form token of the session ([Spec 9, Authentication and authorization](09-auth.md), section 7.6.4) |
| `idempotency_key` | 32 random bytes in unpadded base64url |
| `version_id` | ID of the version that the page showed |
| `context` | A checksum, described below |
| `body` | The text |
| `parent_id` | ID of the comment that this one replies to, only for a reply |

`idempotency_key`, `version_id` and `context` together are the retry handle.
A visitor who sends them again with the same text, and for a reply the same `parent_id`, gets the first result, on any forge pod and after a new sign-in.

`context` is the unpadded base64url of a SHA-384 over the key, the account ID, the repository ID, the action, the pull request ID and the version ID, in this order and separated by NUL.
The action is `comment`, or for a reply `reply:` followed by the parent's ID.
It has no secret, so it survives a change of the form key.
It catches a form that is sent as another account, to another pull request or as a reply to another comment by accident, and proves nothing.
Section 6.6 still decides whether the parent is a comment on that version.

The forge turns CRLF in `body` into LF, because browsers send every line break as CRLF.
The limit of section 3 applies to the JSON body that the API would need for the same version, parent and text, written with the shortest escapes.

- A forge MUST refuse a form that fails the origin check of [Spec 9, Authentication and authorization](09-auth.md), section 7.6.4, with 403 before it reads the body, and MUST NOT put a form in the answer.
- A forge MUST refuse a form over 64 KiB, or with a missing, repeated, unknown or malformed field, because a value that is read in two ways can end up in another place than the visitor saw.
- A forge MUST make the checks of section 4 for every submission, retries included, with a read token of the session, and MUST ask storage's session route for write access in place of the active accounts route.
  The session's token can't show write access, because it only reads.
- A forge MUST compare the form token and `context` before it looks the key up or changes anything.
- A forge MUST NOT return the handle when `context` doesn't match the account and repository that storage named, because the handle belongs to somebody else's form.
- A forge MUST NOT repeat anything else from the request in an error page, or put any of it in a cookie, a URL or a log, because the text can be private and an error page can outlive the session.

A comment that was stored redirects with 303 to the page of the pull request.
Every other answer is a page.

| Status | Meaning | Form in the page |
| --- | --- | --- |
| 400 | The form is malformed, or the text isn't UTF-8 | Only if the fields are well-formed |
| 401 | There is no session, or storage refused it | Yes, with a sign-in link that opens a new tab |
| 403 | The request came from another site, or `context` doesn't match | No |
| 403 | The form token is stale, or the visitor may not write | Yes |
| 404 | Unknown repository, pull request, version or parent comment | Yes, unless the path is malformed |
| 409 | The key was used for another text or another request | No |
| 413 | The form or the text is too large | Only if the form was read whole |
| 422 | The text is empty or holds a NUL | Yes |
| 429, 503 | Storage or the database can't answer, or the forge is busy | Yes |

A form in such a page is empty but for the handle and the form token of the current session.
After a reply it has an empty field for `parent_id`, because the page can't repeat the ID, and the visitor copies it from the page of the pull request.
Another ID than the first one is a 403 without a form, because `context` doesn't match.
After a refresh the page of the pull request no longer shows the comments on the earlier version, so the visitor finds the ID on the page of that version (section 6.8.2) or through the list of section 6.6.
The page with the form therefore names the `version_id` of the handle and the path of that list, and warns that another ID loses the form.
A new sign-in makes the old token stale, so the first submission after it is a 403 that stores nothing, and the second one counts.
As in section 5, a 401, 403, 404, 429 or 503 can follow the commit, and the page says so.

[Spec 13, Storage API](13-storage-api.md), section 14.1, specifies the session route for write access.
Its 404 has two meanings, which the forge tells apart by the message.
With `repository not found` the repository doesn't exist, and the form's answer is 404.
Any other 404 comes from a storage pod of an older version, which can't say anything about the repository, so the form's answer is 503.

### 6.10. The close form

The web UI also has a form to close an open pull request, for the same reason and under the same flag as the comment form.
It makes the same record as section 6.7, and closes the pull request only at the version that the page showed.
A pull request in another state has no close form, but still takes comments.

The form sends `POST /{org}/{repo}/pulls/{id}/close` as `application/x-www-form-urlencoded`.
It has the fields `csrf`, `idempotency_key`, `version_id` and `context` of section 6.9 and no others.
The action in `context` is `close`, so the handle of a comment closes nothing, and the handle of a close posts nothing.
Section 6.9's requirements for a form apply to this one too.

A close redirects with 303 to the page of the pull request, and so does its retry, even from another pod or after a new sign-in.
Every other answer is a page.

| Status | Meaning | Form in the page |
| --- | --- | --- |
| 400 | The form is malformed | No |
| 401 | There is no session, or storage refused it | Yes, with a sign-in link that opens a new tab |
| 403 | The request came from another site, or `context` doesn't match | No |
| 403 | The form token is stale, or the visitor may not write | Yes |
| 404 | Unknown repository, pull request or version | Yes, unless the path is malformed |
| 409 | A merge of the pull request is pending | Yes |
| 409 | The pull request is closed or merged, it has another current version, or the key was used for another request | No |
| 413 | The form is too large | No |
| 429, 503 | Storage or the database can't answer, or the forge is busy | Yes |

The visitor has nothing to enter again, so a retry is one press of the button in that page.
A 401, 403, 404, 429 or 503 can follow the commit, and the page says that the pull request may be closed.
A retry of the form that closed the pull request gets its 303, so a 409 means that this form closed nothing.
While a merge is pending, the 409 isn't final, because a cancelled merge opens the pull request again (section 6.7).
The page says that a merge is pending, and the same form closes the pull request after a cancellation.
Any other 409 is final, and the page links to the pull request.
The pull request can still be open and unchanged, because the key also conflicts with an API request of the same account in the repository.
The page therefore names each of the causes of a final 409 and doesn't say which one applies.

- A forge MUST offer the handle of a form to close or refresh a pull request again after a 409 because a merge is pending, because the same key can succeed after a cancellation and only that key can finish a registration that an earlier attempt to refresh left pending.

### 6.11. Listing oneself as a reviewer

A writer can agree to be found as a reviewer by the other writers of a repository ([ADR 0084](../adr/0084-reviewer-search-and-assignment.md)).
The listing belongs to the repository and to no pull request, and it ends 30 days after the person agreed or renewed it.

| Method and path | Success |
| --- | --- |
| `GET /-/forge/v1/repos/{org}/{repo}/reviewers/self` | 200 and `{"consent":"<value>"}` |
| `POST /-/forge/v1/repos/{org}/{repo}/reviewers/self` | 200 and `{"expires_at":"<time>"}`, and the caller is listed or the listing renewed, except on a retry |
| `DELETE /-/forge/v1/repos/{org}/{repo}/reviewers/self` | 204, and the caller isn't listed, whether or not they were before, except on a retry |

Withdrawn listings are deleted, so a database restored from a backup can hold a listing that the person has withdrawn, and lack the idempotency key of a request that was already used.
The operator deletes all listings after a restore, but a request from before it can still arrive, and it would list the person again or remove a newer listing.
The POST and the DELETE therefore carry a consent value, which stops working when the operator replaces the forge's CSRF key ([ADR 0097](../adr/0097-reviewer-consent-after-restore.md)).

The value is HMAC-SHA-384 under the CSRF key, as 64 characters of unpadded base64url.
It covers the text `margit-reviewer-consent-v1`, the caller's account ID and the repository ID, separated by NUL.
The client gets it from the GET and sends it in the header `Margit-Reviewer-Consent`.

All three routes need an account and write access, with the checks of section 4.
The GET changes nothing.
The DELETE needs an `Idempotency-Key` like a POST, and the rules of section 5 apply to both, except where this section says otherwise.
Neither needs a body, and one that is sent follows the rules of section 3 for a POST and has no fields.

- A server MUST check the caller, the repository and write access for every GET, and for every POST and DELETE with a valid body and `Idempotency-Key`, retries included, before it returns or checks a consent value or looks the key up, because a consent value and a key prove nothing about the caller.
  It can refuse a malformed body or key before these checks, because that answer says nothing about the repository or the listing.
  A malformed consent value is refused only after them.
- A server MUST NOT say in the response to the GET whether the caller is listed.
- A server MUST refuse with 400 a POST or DELETE that doesn't have exactly one well-formed consent value.
- A server MUST compare the consent value in constant time before it looks the key up, and answer a wrong one with 409 and the message `consent value is stale`, even if the key is recorded, because the record can come from a restored backup.
- A server MUST refuse with 409 a recorded key that comes with another consent value or for the other operation.
- A server MUST NOT change a listing when it answers a retry, because the person can have withdrawn or listed themselves again since.

The answer to a retry says what the first request did, and nothing about the listing now.
A retry of a POST gets the first `expires_at`, even if the person has withdrawn since.
A retry of a DELETE gets 204, even if the person has listed themselves again since and is still listed.
A person without a profile has no handle to be found by, and gets 422 for a POST.
That request leaves its key unused.

A client gets the value first, and only then asks the person to agree or to confirm the withdrawal.
Before the person agrees to be listed, it tells them that writers can find their handle and assign them, and that assignments stay visible to writers after the listing ends.

- A client MUST NOT replace the consent value of a request that the person has already confirmed, because an old decision would then pass for a new one.
- A client MUST use a new idempotency key for each action that the person newly confirms, because the server answers a used key as a retry and changes nothing.
  After a lost reply it sends the same request again, with the same consent value and key.

The answer `consent value is stale` refuses only the send that it answers.
If the client sent the same key before, whatever the answer, it is unknown whether that send took effect, and the client says so.
If it didn't, the request changed nothing.
In both cases the client starts again with a GET if the person still wants the change.

A proxy can pass a request on and then answer it with a 409 or a 422 of its own, so the status alone doesn't show that the forge refused a change.
A client can tell by the message.

| Status | Message | Method |
| --- | --- | --- |
| 409 | `consent value is stale` | POST, DELETE |
| 409 | `the Idempotency-Key was used for another request` | POST, DELETE |
| 422 | `only a person with a profile can be listed` | POST |

If the client sent a well-formed key, it is unknown after any other 409 or 422 whether the change was made.

### 6.12. Finding reviewers

A writer finds the people who listed themselves in a repository (section 6.11) by the start of their handle.
Nobody else can be found, because a search over all profiles would show every user to anyone with a repository ([ADR 0084](../adr/0084-reviewer-search-and-assignment.md)).

`GET /-/forge/v1/repos/{org}/{repo}/reviewers` needs an account and write access, with the checks of section 4.

| Query parameter | Value |
| --- | --- |
| `q` | At most 64 characters from `a-z`, `0-9`, `_` and `-`. The handle starts with exactly this text, so `_` is no wildcard. An empty or missing `q` matches every listing |
| `limit`, `cursor` | As in [Spec 13, Storage API](13-storage-api.md), section 3.4 |

A malformed query string is 400.
A `q`, `limit` or `cursor` that is given more than once, even with the same value, and a value that breaks its rule are 422.
As on the other routes, margit ignores a parameter that it doesn't know, also when it is repeated, and leaves it out of `Link`.

The answer is 200 and a page of handles, in byte order.

```json
{
  "reviewers": [
    {"handle": "ann"},
    {"handle": "ann2"}
  ]
}
```

`reviewers` is empty when nobody matches.
A `Link` to the next page carries the same `q`, and its cursor is the last handle on this page.
Someone who lists themselves while a client follows the links can be missed, and reading the list again from the start finds them.

A listing is consent to be found and says nothing about access.
A person in the answer may have lost their access to the repository since they listed themselves.

- A server MUST check the caller, the repository and write access before it reads a listing, and MUST check write access and the repository ID again after its last read and before it answers, also when nobody matches, because the caller can lose access during the search.
- A server MUST leave out a listing that has expired by the database's clock, even if it is still stored, because the consent has ended.
- A server MUST leave out everyone whom the active accounts route ([Spec 13, Storage API](13-storage-api.md), section 4.2) doesn't return, because that person may be suspended.
- A server MUST NOT show that it left someone out, in a total, a count, a page that is shorter than `limit` with a `Link`, or a `Link` that no active person follows, because the caller has no right to know who is suspended.
  It therefore reads on until the page is full and it has found one more active person, or no listing is left.
- A server MUST ask the active accounts route about one account, for example the caller's own, when it has no listing left to ask about, and MUST answer as section 7 says if that request fails, because storage can check write access while it can't read account states, and a failure for listed people alone would show that a suspended person is listed.
- A server MUST NOT log `q`, `cursor` or a handle that it found, because they say whom the caller was looking for.

When storage or the database fails during the search, the answer is the error, without the handles found so far.

### 6.13. Reading assigned reviewers

A writer can see who is assigned to a pull request as a reviewer ([ADR 0095](../adr/0095-browser-reviewer-assignment.md#reading-assignments)).
Readers can't, because an assignment is visible only to the writers of the repository, also when the repository is public.
The one exception is a person's own assignments, which the front page of the web UI shows them while they can read the repository ([ADR 0120](../adr/0120-pull-requests-waiting.md)).
The page omits assignments in repositories that cannot admit collaboration (section 4) and marks the list incomplete when the visitor can read such a repository with an assignment.
No route of this API returns those.

`GET /-/forge/v1/repos/{org}/{repo}/pulls/{id}/reviewers` needs an account and write access, with the checks of section 4.
It changes nothing, and it answers for a pull request in every state.

The query parameters `limit` and `cursor` are those of [Spec 13, Storage API](13-storage-api.md), section 3.4.
A malformed query string is 400.
A `limit` or `cursor` that is given more than once or breaks its rule is 422, and margit ignores any other parameter and leaves it out of `Link`.

The answer is 200 and a page of handles in byte order, in the form of section 6.12.
`reviewers` is empty when nobody is assigned.
The cursor of the next page is the last handle on this one.
Someone who is assigned or whose handle changes while a client follows the links can be missed or come twice, and reading the list again from the start corrects it.

An assignment stays when the person withdraws their listing, when it expires, when their account is suspended and when they lose access to the repository.
The list therefore holds everyone who is assigned, and a handle in it doesn't mean that the person can review.

- A server MUST check the caller, the repository and write access before it looks the pull request up, and MUST check write access and the repository ID again after the last read and before it answers, also with an empty list or a 404 for the pull request, because the caller can lose access during the read.
- A server MUST look the pull request up by the repository ID and the pull request ID together, and answer 404 unless both belong together, because the caller could otherwise read the reviewers of another repository.
- A server MUST NOT show in the answer that a person's listing has ended, or that their account is suspended, because the caller has no right to know either.
- A server MUST NOT log `cursor` or a handle that it found, because they say who reviews the pull request.

### 6.14. Assigning and removing reviewers

A writer can ask a listed person (section 6.11) to review a pull request ([ADR 0084](../adr/0084-reviewer-search-and-assignment.md#assignment)).
The assignment grants no access and proves nothing to storage.
It belongs to the pull request and stays when the pull request gets a new version.

| Method and path | Success |
| --- | --- |
| `POST /-/forge/v1/repos/{org}/{repo}/pulls/{id}/reviewers` | 201 and `{"handle":"<handle>"}`, or 200 and the same body if the person was already assigned |
| `DELETE /-/forge/v1/repos/{org}/{repo}/pulls/{id}/reviewers/{handle}` | 204, and the person isn't assigned, except on a retry |

Both need an account and write access, with the checks of section 4, and an intent value (section 5.1).
The DELETE needs an `Idempotency-Key` like a POST, and the rules of section 5 apply to both.

The body of the POST has one required field, `handle`, the whole handle of one person.
A prefix selects nobody, even if only one handle starts with it.
A value that isn't a JSON string, `null` included, is 400, and a missing field gets the 422 of a malformed handle.
The DELETE needs no body, and one that is sent follows the rules of section 3 for a POST and has no fields.

Any writer can remove any assignment, whoever made it.
While the pull request is open, removing a handle that belongs to nobody who is assigned is 404, whether or not somebody has it.
A pull request that is closed or merged keeps its reviewers, so both routes answer 409 for one.
They also answer 409 while a merge is pending.
If the merge is cancelled, the pull request is open again, and the same request with the same key can succeed.
The 409 has a different `message` for a used key, a closed pull request, a pending merge and a merged pull request.
The state comes before the person.
If the pull request isn't open, a well-formed handle gets the 409 even if nobody has it, the person can't be assigned or the person to remove isn't assigned.
The rules below for people who can't be assigned therefore apply only while it is open.
A request that is refused before the commit doesn't record its key.
A 401, 403, 429 or 503 can also come from the last check of write access and the repository ID, after the commit.
The change and its key then stay in the repository that the request began with, and a retry gets the answer once the caller has access again (section 5).
If the name led to another repository, the answer is 503, and a retry gets the first answer only when the name leads to the first repository again.

A handle is 1 to 64 characters from `a-z`, `0-9`, `_` and `-`.
Any other handle is malformed.
A server refuses it with 422 for an assignment and 404 for a removal, in every state of the pull request and without looking the key up.

- A server MUST check write access and the repository ID again before it assigns the person, and once more after its last use of the database and before it answers, also with a refusal that says something about the pull request, because only writers may learn who is assigned.
- A server MUST look the pull request up by the repository ID and the pull request ID together, and answer 404 unless both belong together, because the caller could otherwise change the reviewers of another repository.
  If the key was used for another request, the 409 of section 5 comes first.
- A server MUST NOT assign a person without a listing in the repository that is unexpired by the database's clock, a person whom the active accounts route ([Spec 13, Storage API](13-storage-api.md), section 4.2) doesn't return, or the person who opened the pull request.
- While the pull request is open, a server MUST give the same 422 for each of these people and for a handle that nobody has, because the caller has no right to know who is suspended or whose listing has ended.
- A server MUST ask the active accounts route about one account for each of them too, for example the caller's own, and MUST answer as section 7 says if that request fails, because storage can check write access while it can't read account states, and a failure for listed people alone would show who is listed.
- A server MUST look the key up again before it refuses a person whom the active accounts route doesn't return, because another attempt can have assigned them since the first lookup.
- A server MUST check that the pull request is open and that the handle still belongs to the listed person in the same atomic step that stores the assignment and its key, because the pull request can be closed or the listing withdrawn while storage answers.
- A server MUST NOT refuse to remove a person because their listing has ended or their account is suspended, because they would otherwise stay assigned.
- A server MUST NOT change an assignment when it answers a retry, because somebody can have removed the person or assigned them again since.
- A server MUST NOT log the handle, because it says who reviews the pull request.

The answer to a retry says what the first request did, and nothing about the assignment now.
A retry of a successful POST repeats the handle of the request, even if the person has another one since, and a retry of a successful DELETE is 204 without a body.

### 6.15. The forms of the listing page

The web UI has a page on which a writer lists themselves, renews the listing or withdraws it, under the same flag as the comment form ([ADR 0095](../adr/0095-browser-reviewer-assignment.md)).
`GET /{org}/{repo}/reviewers` shows it to a signed-in person with an account and write access.
The page has one form to list oneself or renew, with the notice of section 6.11, and one to withdraw.

| Status of the page | Meaning |
| --- | --- |
| 200 | The two forms |
| 401 | The visitor isn't signed in, or storage refused the session |
| 403 | The visitor can read the repository, but has no account or no write access |
| 404 | Unknown repository, or the visitor can't read it |
| 503 | Storage can't answer, or the forge is busy |

The forms make the same changes as section 6.11, under the same rules for keys.
They send `application/x-www-form-urlencoded` with the fields `csrf`, `idempotency_key` and `context` of section 6.9 and no others.

| Path of the POST | Action in `context` | Effect |
| --- | --- | --- |
| `/{org}/{repo}/reviewers` | `list` | The visitor is listed for 30 days or the listing renewed, except on a retry |
| `/{org}/{repo}/reviewers/withdraw` | `withdraw` | The visitor isn't listed, except on a retry |

In `context`, the pull request ID and the version ID are empty.
A form has no consent value, because its form token depends on the same CSRF key.
A key that a form used is therefore a conflict in the API, and the other way around.

Section 6.9's requirements for a form apply to these too, except that a form to list oneself with a stale token doesn't come back.

- A forge MUST show the notice of section 6.11 with every form that lists the visitor, also on an error page, because the person agrees by sending it.
- A forge MUST check the form token of a form that lists the visitor before it asks storage anything, and MUST NOT put its handle or a form in the answer if the token is stale or there is no session, because the form can be from before a restore or a withdrawal and would pass an old decision for a new one.
- A forge MUST NOT say on the page or in the answer to a form whether the visitor is listed now, because the API doesn't either.

A change redirects with 303 to the listing page, and so does its retry.
Every other answer is a page.
It links to the listing page, except after a request from another site or for a malformed path.
The page after a stale form to list oneself has no form at all, not even the one to sign out.

| Status | Meaning | Form in the page |
| --- | --- | --- |
| 400 | The form is malformed | No |
| 401 | There is no session | Only the one to withdraw |
| 401 | Storage refused the session | Yes, with a sign-in link that opens a new tab |
| 403 | The request came from another site, or `context` doesn't match | No |
| 403 | The form token is stale | Only the one to withdraw |
| 403 | The visitor may not write | Yes |
| 404 | Unknown repository | Yes, unless the path is malformed |
| 409 | The key was used for another request | No |
| 413 | The form is too large | No |
| 422 | The visitor has no profile and can't be listed | Yes |
| 429, 503 | Storage or the database can't answer, or the forge is busy | Yes |

A 401, 403, 404, 429 or 503 can follow the commit, and the page says that the change may have been made.
A retry repeats the earlier request and doesn't make a new decision.
If the person withdrew successfully, lost the reply and listed themselves again, a retry of the withdrawal gets its 303 and the newer listing stays.
A page that offers the form again therefore says that a retry changes nothing if an earlier attempt worked, and sends a person who wants the change now to the listing page, whose forms have new keys.

### 6.16. The reviewers page

The web UI has a page on which a writer sees who is assigned to a pull request and searches the people who listed themselves, under the same flag as the comment form ([ADR 0095](../adr/0095-browser-reviewer-assignment.md)).
`GET /{org}/{repo}/pulls/{id}/reviewers` shows it to a signed-in person with an account and write access.

| Query parameter | Value |
| --- | --- |
| None | The page lists the assigned reviewers, as in section 6.13 |
| `q` | The page lists the people whom a search for this text finds, as in section 6.12. An empty `q` finds every active listing |
| `cursor` | The last handle of the previous page of the same list |

A page has at most 30 handles.
Its link to the next page keeps `q`, and so does the one back to the first page.
The page links to the pull request, and a search also links to the assigned reviewers.
Each person in the list has a form, which section 6.17 describes.

- A forge MUST make every check of section 6.12 for a search and of section 6.13 for the assigned reviewers, with a read token of the session, and MUST ask a session route in place of the active accounts route for tokens, because a session gives no token that can write.
  A search asks the active accounts route of the sessions ([Spec 13, Storage API](13-storage-api.md), section 14.2), and the assigned reviewers need only the write access route (section 14.1 there).
- A forge MUST look the pull request up by the repository ID and the pull request ID together for a search too, and answer 404 unless both belong together, because the page belongs to the pull request.
- A forge MUST NOT show a handle on the page of the pull request, or link from there to this page unless storage has confirmed that the visitor may write, because readers can open that page.
- A forge MUST NOT log `q`, `cursor` or a handle, or repeat one of them on an error page, because they say whom the visitor looked for or who reviews the pull request.

| Status of the page | Meaning |
| --- | --- |
| 200 | One page of the list, which can be empty |
| 401 | The visitor isn't signed in, or storage refused the session |
| 403 | The visitor has no account or no write access |
| 404 | Unknown repository or pull request, the visitor can't read the repository, or the query string is malformed, repeats `q` or `cursor`, or has an invalid `cursor` or a `cursor` with an invalid `q` |
| 422 | `q` breaks the rule of section 6.12, and there is no `cursor` |
| 503 | Storage or the database can't answer, or the forge is busy |

### 6.17. The forms of the reviewers page

On the reviewers page, each person that a search finds has a form to assign them, and each assigned reviewer has one to remove them ([ADR 0095](../adr/0095-browser-reviewer-assignment.md#forms)).
The forms make the same changes as section 6.14, under the same rules for keys.
They send `application/x-www-form-urlencoded` with the fields `csrf`, `idempotency_key` and `context` of section 6.9, the field `handle` and no others.

| Path of the POST | Action in `context` | Effect |
| --- | --- | --- |
| `/{org}/{repo}/pulls/{id}/reviewers` | `assign:` followed by the handle | The person is assigned, except on a retry |
| `/{org}/{repo}/pulls/{id}/reviewers/remove` | `remove:` followed by the handle | The person isn't assigned, except on a retry |

`handle` is the whole handle of the one person in that row, and the page fills it in.
In `context`, the version ID is empty, because an assignment belongs to the pull request.
A form has no intent value, because its form token depends on the same CSRF key.
A form and the API give the same request the same meaning, so a key that one of them used gets its first result from the other too.

Section 6.9's requirements for a form apply to these too.

- A forge MUST make every check of section 6.14 for these forms, retries included, and MUST ask a session route in place of the active accounts route for tokens, because a session gives no token that can write.
  An assignment asks the active accounts route of the sessions ([Spec 13, Storage API](13-storage-api.md), section 14.2), and a removal needs only the write access route (section 14.1 there).
- A forge MUST refuse a form whose `handle` isn't the one in `context`, because a typing error in a retry could otherwise change another person's assignment.
- A forge MUST give the same answer for everyone whom section 6.14 answers with the same 422, because the visitor has no right to know who is suspended or whose listing has ended.

A change redirects with 303 to the page of the assigned reviewers, and so does its retry.
Every other answer is a page.
It links to the reviewers page, except after a request from another site or for a malformed path.

| Status | Meaning | Form in the page |
| --- | --- | --- |
| 400 | The form is malformed | No |
| 401 | There is no session, or storage refused it | Yes, with a sign-in link that opens a new tab |
| 403 | The request came from another site, or `context` doesn't match | No |
| 403 | The form token is stale, or the visitor may not write | Yes |
| 404 | Unknown repository or pull request, or the person to remove isn't assigned | Yes, unless the path is malformed |
| 409 | A merge of the pull request is pending | Yes |
| 409 | The pull request is closed or merged, or the key was used for another request | No |
| 413 | The form is too large | No |
| 422 | The person can't be assigned | Yes |
| 429, 503 | Storage or the database can't answer, or the forge is busy | Yes |

A form in such a page has an empty field for the handle, because the page can't repeat it.
Another handle than the first one is a 403 without a form, and so is one that isn't well-formed.
The page for a pending merge and the one for a merged pull request each say so, and never call the pull request closed.
The form in the first one works again if the merge is cancelled.
A 401, 403, 404, 429 or 503 can follow the commit, and the page says that the change may have been made.
A retry changes nothing if an earlier attempt worked and the database still has its key, even if somebody made the opposite change since.
A database restored from an older backup can lack that key, and the retry then can make the change again.
A page that offers the form again says both.

After a restore the operator has replaced the CSRF key, so a form from before it gets 403 and changes nothing.
Its page asks for the handle again under a new form token, and sending that form is a new decision.
If the restored database lacks the key, it assigns or removes the person again.
The page therefore tells the visitor to look at who is assigned first.

### 6.18. Editing the description

The person who opened a pull request can replace its description, from any login of their account and in every state.
They need write access like for every other change.
Nobody else can, and a writer who disagrees can comment.

The body has two required fields.

| Field | Value |
| --- | --- |
| `description` | The whole new text without NUL, which can be empty |
| `description_revision` | The revision that the text was edited from, an integer from 1 to 2147483647 |

A missing field, a `null` description and a value that breaks these rules are 422.
A value of another JSON type is 400, and so is a `null` revision.
The client names the revision so that two edits at once don't replace each other unseen.

The response is the pull request as in section 6.3, without the five fields of section 6.2 about its branches.
When several of these answers apply, the first one counts.

| Case | Answer |
| --- | --- |
| The key was used for another request | 409 |
| The key was used for this edit | 200, and nothing changes |
| The repository has no such pull request | 404 |
| The caller didn't open it | 403 |
| The description has another revision | 409 with the message `the description has changed` |

The 403 says that the caller isn't the opener, and nothing else in a response says who is.
Earlier texts aren't kept.

- A server MUST look the pull request up by the repository ID and the pull request ID together, because an edit could otherwise reach another repository.
- A server MUST check the opener's account ID and the revision in the same atomic step that stores the text and raises the revision, and MUST NOT change anything if either differs, because another edit can come after a separate check.

### 6.19. The description form

The web UI has a form to edit the description, under the same flag as the comment form.
Only the page for the person who opened the pull request has it, and it makes the same record as section 6.18.

The form sends `POST /{org}/{repo}/pulls/{id}/description` as `application/x-www-form-urlencoded`.
It has the fields `csrf`, `idempotency_key` and `context` of section 6.9, `description_revision` and `description`, and no others.
`context` has the revision in the place of the version ID, and the action is `description`.
The forge turns CRLF into LF as in section 6.9.
Section 6.9's requirements for a form apply to this one too.

The form holds the stored text exactly, escaped for HTML, also where the page replaces characters that change the direction of text.
Saving it would otherwise change the text.

- A forge MUST NOT put this form or its handle in an error page, because an empty form would erase the text, and after a restore the same revision can be another text.

An edit that was stored redirects with 303 to the page of the pull request, and so does its retry.
Every other answer is a page that links to the pull request, with the statuses of section 6.9.
A 409 means that this form stored nothing, because the description has another revision or the key was used for another request.
A 401, 403, 404, 429 or 503 can follow the commit, and the page then says that the text may have been stored.
It says the same when the commit fails and the forge can't tell whether it was sent, or when the reply to it is lost.
Every one of them can also come before the commit, for example when storage refuses write access or the database can't be reached.
If the forge knows that the commit was never sent, the page says that this attempt stored nothing, because the visitor would otherwise look for an edit that can't exist.

### 6.20. The form to open a pull request

The web UI has a form to open a pull request, on the page that lists them ([ADR 0090](../adr/0090-browser-review-actions.md#registration-and-retries)).
It exists only in a forge that has the comment form and the credential of section 5.2.
A visitor who can't write gets a note in its place.

The form sends `POST /{org}/{repo}/pulls` as `application/x-www-form-urlencoded`.
It has the fields `csrf`, `idempotency_key` and `context` of section 6.9, the four fields of section 6.1 and no others.
`description` is always there and can be empty.
The branches are full names, as in the API.
In `context`, the action is `open`, and the pull request ID and the version ID are empty.
The forge turns CRLF into LF and applies the limit of section 3 as in section 6.9.
Section 6.9's requirements for a form apply to this one too.

The form registers as section 5.2 says, but with the session of the request in place of the caller's token ([Spec 13, Storage API](13-storage-api.md), section 14.3).
A retry sends the recorded values with its own session.
Registering can take storage a minute, so the forge waits longer for these forms than for a page.
margit's forge gives one 95 seconds, of which the work after the session's exchange gets at most 90, and up to 10 more to record that a send registered nothing.
When the time runs out, the answer is 503 with the handle, and it doesn't say what became of the request.
A registration that has started can still be pending.
The pull request or version can also be published already, because the forge checks read access once more after it commits, and the time can run out during that check.
The visitor sends the same form again to learn the outcome.
The forge runs fewer of these forms at once than pages, and answers 503 to the others, so that slow registrations don't stop visitors from reading repositories.
margit's forge runs 4 per pod.

- A forge MUST NOT open or refresh a pull request from a form of the web UI without registering it in storage, because the visitor would get one that can never have independent review.
- A forge MUST offer the handle again after a 409 that only another login of the account can resolve, because storage can still get the registration and a form with a new key could open a second pull request.
- A forge MUST offer the handle again after a 409 because the key of a form to open a pull request was used with other values, and MUST say that the first request can still open one, because the registration of that request can be pending and only its key can finish it.
- A forge MUST say, when it refuses a form to open a pull request because `context` doesn't match, that an earlier request can still open one, because the list doesn't show the pending registration of another account and a new form could open a second pull request.

A pull request that was opened redirects with 303 to its page, and so does a retry.
Every other answer is a page.
It links to the list of pull requests, except after a request from another site or for a malformed path.

| Status | Meaning | Form in the page |
| --- | --- | --- |
| 400 | The form is malformed, or a field isn't UTF-8 | Only if the handle and the names of the fields are right |
| 401 | There is no session, or storage refused it | Yes, with a sign-in link that opens a new tab |
| 403 | The request came from another site, or `context` doesn't match | No |
| 403 | The form token is stale, or the visitor may not write | Yes |
| 404 | Unknown repository | Yes, unless the path is malformed |
| 409 | Another login of the account sent the form first | Yes, with a sign-in link that opens a new tab |
| 409 | The key was used with other values | Yes |
| 409 | Storage refused the registration | No |
| 413 | The form or its fields are too large | Only if the form was read whole |
| 422 | A field breaks a rule of section 6.1, or the branches can't be compared | Yes |
| 422 | Storage can't register in this repository | No, and the page names the route of section 6.1 |
| 429, 503 | Storage or the database can't answer, the outcome is unknown, or the forge is busy | Yes |

A form in such a page has none of the values that the visitor entered, so the visitor enters them again.
Other values under a key that was used are a 409.
A typing error in a retry is enough to get one, and it says nothing about the first request, which can have opened the pull request or have a pending registration.
The visitor sends the values of the first request to finish it.
A 401, 403, 404, 429 or 503 can follow the commit or leave a registration that a retry finishes, and the page says so.
The form in the list has a new key.
The visitor needs it after storage refused the registration.
In every other case the handle is the safe way to try again, because the list doesn't show a pending registration and a new key can open a second pull request.

### 6.21. The refresh form

The page of an open pull request says what its branches have done since the current version was recorded, and has a form to refresh it when a new version is of use ([ADR 0112](../adr/0112-automatic-pull-request-versions.md#forge)).
The form exists under the same conditions as the one of section 6.20.
The forge decides from the fields of section 6.2, and a branch counts as moved only if `source_moved` or `target_moved` is true.
With `-automatic-versions`, the page also asks storage for its record of branch moves, under the conditions and with the steps of section 6.2 ([ADR 0132](../adr/0132-matched-branch-movement.md)).
A branch that moved away and back then counts as moved.

| `fast_forward` | The page says | Refresh allowed |
| --- | --- | --- |
| `possible` | Which branch has moved | If either branch has moved |
| `rebase_needed` | Also that the source needs a rebase onto the target and a push | Only if the source has moved |
| `integrated` | Also that the target contains the source, and that the pull request stays open | No |
| null | Also the reason in `fast_forward_reason` | No |

A version for a target that moved away from the source would have the same source commit, and it couldn't be merged either.
A refresh is of use only after the rebase, and the push of the rebased branch moves the source.
A source that moved away and back has null in `source_moved` when the record isn't used or doesn't match, and the forge then treats it as one that hasn't moved.
The API refreshes in every case in which it can compare the branches (section 6.8).

A pull request that isn't open can't be refreshed.
Its page says only that a branch has moved, and the forge compares its branches only if the page of branches doesn't show that.
A pending merge can be cancelled while the forge reads the page.
If the pull request is open again after the comments were read, the forge looks at the branches once more, because the page of an open pull request needs all of the table.

margit gives the whole page 40 seconds.
When the page of branches already has an answer, the comparison for the page of an open pull request gets at most 10 of them, and none of the last 30.
The calls for the record of branch moves share that time.
If less is left, the forge makes none of these calls.
The recorded diff comes after it and gets at most 20 seconds, but none of the last 5, because the page shows nothing without the access check that follows (section 4).
The page of one version (section 6.8.2) shows none of this.

- A forge MUST show this form only if the pull request is open and a refresh is allowed by the table above, because any other version would have no changes, or the same source commit that still needs a rebase.
- A forge MUST show the visitor the rebase advice, that the target contains the source, or why the branches couldn't be compared, whether or not the visitor may write, because the page would otherwise not say why it has no form.
- A forge MUST NOT call a pull request merged because the target contains the source, because a push can have put the same commits there.
- A forge MUST still show the page when only the comparison fails and the page of branches has shown that the version is outdated, because the recorded commits and the comments don't depend on it.

The form sends `POST /{org}/{repo}/pulls/{id}/versions` with the fields of the close form (section 6.10).
The action in `context` is `refresh`.
Section 6.9's requirements for a form apply to this one too, and so do those of section 6.20.
It makes the same record as section 6.8, and only at the version that the page showed.

A branch can move after the page was made, so the forge applies the table again when it gets the form.
It uses the comparison that names the commits to register.
If the tips in it allow a refresh, or the target contains the source, that is the answer.
Otherwise no branch has moved, or the source needs a rebase, and a move that the tips don't show can change that.
With `-automatic-versions`, the forge then asks for the record, only for a version published with its registration.

1. If the record adds no move, the refusal stays.
1. If the marker and both `seq` of the comparison match the record, the forge applies the table with the moves of the record.
1. If a `seq` differs, the forge asks for the record and makes a new comparison, once.
   If those two match, the table applies to them, and the new comparison names the commits to register.

In every other case, the refusal that the first comparison gave stays.
These calls get at most 20 seconds together, and none of the last 40 of the form's 90, because the registration and the checks around it need that time.
If less is left, the forge makes none of them.

A key that already recorded its commits never gets this far, so a retry isn't refused for what the branches did since.
Storage takes a version for stale once a branch has moved, even if it moved back ([ADR 0086](../adr/0086-approval-attestations.md)).
Approving the same commits then needs a new version.
The visitor adds it with this form if the record shows the move and the table allows a refresh, and otherwise through the API.

- A forge MUST NOT start a registration from this form if the comparison of the request has both tips of the expected version, unless a matching record shows that a branch moved, because the new version would have the same commits and take the comments off the page.
- A forge MUST NOT use the record for this form unless the comparison that names the commits to register has the marker that the version was registered with and both sequence numbers of the record, because it could otherwise register commits that the record says nothing about.
- A forge MUST keep the refusal that the tips gave when the record or the second comparison fails or doesn't match, and MUST leave time for the registration and the last checks, because the answer of the tips doesn't depend on them.
- A forge MUST look the key up again after that comparison and before it refuses the form, because another request with the key can have recorded other commits meanwhile.
- A forge MUST apply the table again to the comparison that names the commits to register, and MUST NOT start a registration if a refresh isn't allowed, because a branch can move after the page was made.
- A forge MUST NOT start a registration if a tip or the merge base in that comparison is missing, malformed or all zeros, because it would otherwise apply the table to a damaged answer.
- A forge MUST check write access, the state of the pull request, its current version and read access again before it says that a refresh isn't allowed, because that answer tells the visitor about the branches.
- A forge MUST NOT apply the table to a retry whose first request recorded its commits, because storage can have that registration and only the same key can finish it.

A refresh redirects with 303 to the page of the pull request, and so does its retry, even if the pull request has another version by then.
A retry whose first request recorded its commits adds the version with those, even if a branch has moved since (section 5.2).
The page with the form to retry says so, because the form on the page of the pull request promises the commits that the branches have now.
Every other answer is a page with the statuses of section 6.20, with these differences.

- 404 also means an unknown pull request or version.
- 409 with a form also means that a merge of the pull request is pending, as in section 6.10.
  If the merge is cancelled, the same form adds the version.
- 409 without a form also means that the pull request was closed or merged or has another current version, or that the key was used for another request.
  The visitor enters no values here, so a typing error can't cause it.
  This form then never makes a version current, and the page links to the pull request.
- 422 with a form means only that the branches can't be compared.
- 422 without a form also means that the pull request was opened without registration.
  The page names the route of section 6.8.
- 422 without a form also means that neither branch has moved from the commits of the version.
  That page names the same route and links to the pull request.
- 422 without a form also means that the source needs a rebase, or that the target contains the source.
  Both pages link to the pull request, whose page has a form with a new key once a refresh is allowed.

### 6.22. The approval link

A person approves a version in the browser on a page of storage, after signing in there ([ADR 0091](../adr/0091-browser-approval.md)).
A compromised forge could otherwise approve in the name of its visitors.
The forge only links to that page, stores nothing about it and doesn't learn what the person did there.
It has the link only if the operator configures storage's public origin.

The link is on the page of the pull request, and it is a GET of `/-/review/approve` on that origin.
The query names the version that the page shows.

| Parameter | Value |
| --- | --- |
| `org`, `repo` | The names in the path of the page |
| `repository_id` | The repository ID of the pull request |
| `pull_request_id` | The ID of the pull request |
| `version_id` | The ID of the current version |

Everyone who can read the page gets the link, the opener included.
The sign-in at storage can select another account than the forge session has, so the forge can't tell who will approve.
Storage makes every decision itself, and can refuse a version that the forge links to.

- A forge MUST NOT show the link unless the pull request is open and its current version is registered in storage and not `outdated`, because storage refuses a version that isn't registered or whose branches have moved, and a closed pull request needs no approval.
  The missing link prevents nothing.
  Closing changes only the forge's record, so storage can still accept an approval from a person who opened the link before the pull request was closed, or who has its URL.
  The link also doesn't show that storage will accept the version.
  `outdated` compares the current tips with the recorded commits, and storage refuses a version if either branch has moved since the registration, even if it has moved back.
- A forge MUST take the origin of the link only from its configuration, and MUST refuse to start if that isn't an HTTPS origin or has the same host as its own, because cookies ignore ports and the cookies of the two servers would then share a host.
- A forge that is configured to show the link MUST compare the two hosts as browsers write them, and MUST refuse to start if either is a host that browsers refuse, a name with characters outside ASCII or an IPv4 address in another form than four decimal numbers without leading zeros, because two spellings of one host would otherwise pass as two hosts.
  Browsers read `3221225985` and `0300.0.2.1` as `192.0.2.1`, and one IPv6 address has many spellings.
  A final dot in a name makes no other host.
  The comparison changes neither the forge's own origin nor the redirect URI of its sign-in.
- A forge MUST NOT choose the target of its own requests from the origin of the link, because they go to the configured storage origin and only the visitor's browser has a reason to open the page.
  The operator can configure the same origin for both, and ordinary requests then reach it.

### 6.23. Merging

A merge moves the target branch to the source commit of the current version.
The forge asks for it, and storage decides whether it happens ([Spec 13, Storage API](13-storage-api.md), section 4.7).
The route is optional, and margit serves it only if the operator turns it on.
A forge without it answers the path like an unknown one.
Storage alone applies the rules of the target branch, so the operator turns the route on only once every storage pod enforces all of them, required checks included ([ADR 0098](../adr/0098-required-status-checks.md)).

`POST /-/forge/v1/repos/{org}/{repo}/pulls/{id}/merge` needs an account and write access.
The body has one required field, `version_id`, the ID of the version that the client takes for the current one, with the rules of section 6.7.
The request has an `Idempotency-Key` (section 5) and an intent value (section 5.1).

The server first reserves the merge, which makes the pull request `merging`.
While it is, nobody can close it, refresh it or merge it under another key.
Then the server sends the merge to storage with the caller's token and its own forge credential, and records the outcome in the receipt.
A receipt of the merge makes the pull request `merged`, which is final.
A receipt of a cancellation makes it `open` again.

The reply of storage can be lost, and a pod can stop before or after it sends.
Nothing records which of them happened, so a retry doesn't send the merge.
It reads what became of the reservation, and this is the same for every login of the account.
In the background the forge asks storage for the receipt, and cancels the merge if there is none 15 minutes after the reservation ([ADR 0092](../adr/0092-browser-merge.md#recovery)).
After a restore storage refuses to cancel, so a merge without a receipt stays pending until an operator settles it.

| Outcome | Answer | The same request again |
| --- | --- | --- |
| The merge is committed | 200 and the pull request of section 6.3, with `state` set to `merged` and without the five fields of section 6.2 about its branches | Gets the same answer |
| Storage refused the merge or gave no receipt, or the forge couldn't record the outcome | 503 | Gets 503 until the merge has ended, and then 200 or 409 |
| The merge was cancelled | 409 | Gets 409. Only a new key starts another merge |
| The pull request is closed or merged, or has another current version | 409 | Gets 409 |
| Another merge of the pull request is pending | 409 | Is handled as new if that merge is cancelled |
| Storage doesn't confirm the registration of the version, as after a restore | 409 | Is handled as new |
| The version was published without registration, or the values of the merge are too large for storage | 422 | Gets 422 |

The last four rows reserve nothing and leave the key free.
A pending merge isn't a success, so after a 503 a client keeps the request and the key and sends the same request again ([ADR 0099](../adr/0099-forge-writes-after-restore.md#outstanding-requests)).
A 409 with the message `intent value is stale` (section 5.1) says nothing about the merge.
Every other 409 from the forge (section 5.1.1) means that it found no pending merge for the request, so a client that still wants to merge asks the person again and uses a new key.

A refusal by storage is a 503 because it proves only that the refused request committed nothing.
If a proxy delivered the merge twice, the other delivery can still commit ([ADR 0107](../adr/0107-merge-manifest-cap.md#refusal-and-retries)).
A 401, 403 or 429 from storage on the merge itself is a 503 too, because it can follow the commit.

- A server MUST NOT serve this route unless it also looks for the receipts of pending merges in the background, because nothing else ends a merge whose answer is lost, and the pull request would stay reserved.
- A server MUST ask storage for the registration again before it reserves a merge, with the marker that it recorded, and MUST NOT reserve anything unless every value matches the recorded one, because after a restore storage would refuse both the merge and its cancellation.
  A retry whose key has a reservation skips this.
- For an automatic version, a server MUST expect a registration with `automatic` set to true and no author, and with the opener and the first version that it recorded for the pull request, because a registration by a person under the same ID is another version.
- A server MUST check that the pull request is open, that the version is the current one and that it is registered in the same atomic step that reserves the merge and records the key and the whole binding, because a close or a refresh could otherwise win too.
- A server MUST send a merge only in the request that reserved it, only after the reservation is committed, and at most once, because a retry could otherwise commit a merge that storage had refused.
  A proxy can still deliver that one request twice.
- A server MUST NOT answer 200 before it has durably recorded the outcome `committed` for the stored binding, from a receipt that matches the whole binding.
  It doesn't have to keep the `seq` and `entry_key` of the receipt, and margit doesn't.
- A server MUST keep the pull request reserved and answer 503 after a refusal, a timeout and an answer that isn't a receipt, because only a receipt ends a merge ([Spec 13, Storage API](13-storage-api.md), section 4.7).
- A server MUST resolve the repository again (section 4) before it sends a pull request, a 409 or a 422 of this section, except for a used key, because each one tells the caller about the pull request.

### 6.24. Reserving a merge in the browser

A person can also merge from the browser, and then confirms the merge on a page of storage ([ADR 0092](../adr/0092-browser-merge.md), [ADR 0113](../adr/0113-browser-merge-handoff.md)).
The forge only reserves it, so a compromised forge can't merge in the name of its visitors.
margit has the form, the link and the request for a ticket, but no release serves them yet.

The form names the version that the page showed, and has a key of its own.
The forge checks the form token in place of the intent value of section 5.1.
It checks access with the visitor's session, as for the comment form of section 6.9.
The reservation is the one of section 6.23, with the same check of the registration, the same atomic step, the same deadline and the same recovery.
A pull request therefore has at most one pending merge, whoever reserved it.

A retry of the form changes nothing.
It succeeds while the merge is pending and after it is committed, and gets 409 after a cancellation, because only a new key starts another merge.
Another login of the account can repeat the form, but can't confirm the merge.

Storage merges only a fast-forward, and a version never changes, so the forge can tell from its own record that some versions can never be merged.
If the recorded merge base isn't the target commit, the target has commits that the source lacks.
If both commits are the same, there is nothing to merge.
The form then gets 422 and leaves its key free.
The API doesn't make this check, and reserves such a merge until recovery cancels it (section 6.23).

- A forge MUST make the checks of section 4 for every submission of this form, retries included, with a read token of the session, and MUST ask storage's session route for write access in place of the active accounts route, because the session's token can't show write access.
- A forge MUST NOT send the merge to storage or ask storage for a ticket when it handles this form, because a person has to confirm the merge on storage's page first, and a ticket in the answer to a form would leave the forge's origin.
- A forge MUST store the kind of request with the key of a merge, and MUST refuse with 409 a key that the form used when the API sends it, and the reverse, also after that merge has ended, because the API sends a merge at most once and a confirmation in the browser would be another try.
- A forge MUST NOT reserve a merge for this form unless the recorded merge base of the version is its target commit and its source commit is another one, because storage refuses every other merge, and the reservation would block the pull request until recovery cancels it.
  A retry whose key has a reservation skips this, and gets the state of that merge.
- A forge MUST NOT let a visitor continue a pending merge in the browser unless the form reserved it, its account ID and subject are the visitor's and its deadline hasn't passed, because storage shows the confirmation to no other login and none after the deadline, and a merge that the API reserved can have been refused already.

Section 6.24.1 specifies the form, and section 6.24.2 the link that continues to storage.

#### 6.24.1. The merge form

The form sends `POST /{org}/{repo}/pulls/{id}/merge` as `application/x-www-form-urlencoded`, with the fields of the close form (section 6.10).
The action in `context` is `merge`, so the handle of another form merges nothing, and the handle of a merge does nothing else.
Section 6.9's requirements for a form apply to this one too.
The form is on the page of the pull request, and in the answer to a submission that can be repeated.
No release serves its route yet.

The other forms accept a request without `Sec-Fetch-Site` if its `Origin` is the forge's own.
This one doesn't, because the later step that asks storage for a ticket needs the header to tell a link on the forge's page from one on another site.
Without this rule, a browser that leaves the header out would block the pull request until recovery cancels the merge.

- A forge MUST NOT show the form on the page of the pull request unless the pull request is open, its current version is registered in storage and not `outdated`, the visitor has write access, and the forge also serves the link of section 6.24.2, because the merge would be refused, or would block the pull request until recovery cancels it.
  The missing form prevents nothing, and the forge checks every submission again.
  An answer to a submission follows the table below instead, because its form repeats a request that may have reserved a merge already.
- A forge MUST NOT show the form on the page of the pull request unless a merge of the current version is a fast-forward by the rule of section 6.24, because the forge would refuse the form.
- A forge MUST refuse this form with 403 before it reads the body unless the request has exactly one `Sec-Fetch-Site` header, with the value `same-origin`, also when `Origin` is the forge's own, because a browser without the header could reserve a merge that it can't confirm.
- A forge MUST redirect this form only to the page of the pull request on its own origin, because a browser can apply the page's `form-action` policy to every redirect that follows a form, and would then block one to storage.
- A forge MUST offer the handle again after a 409 because another merge is pending, because the same key can succeed after a cancellation, and MUST NOT offer it after any other 409 or a 422, because the form then has no pending merge to finish, and a person who still wants to merge has to decide again on the page of the pull request.
  This also holds if storage doesn't confirm the registration, although the same key could succeed once it does (section 6.23).

A merge that is pending or committed redirects with 303 to the page of the pull request, and so does a retry of its form.
Every other answer is a page.

| Status | Meaning | Form in the page |
| --- | --- | --- |
| 400 | The form is malformed | No |
| 401 | There is no session, or storage refused it | Yes, with a sign-in link that opens a new tab |
| 403 | The request came from another site or has no `Sec-Fetch-Site`, or `context` doesn't match | No |
| 403 | The form token is stale, or the visitor may not write | Yes |
| 404 | Unknown repository, pull request or version | Yes, unless the path is malformed |
| 409 | Another merge of the pull request is pending | Yes |
| 409 | The merge of this form was cancelled, the pull request is closed or merged or has another current version, storage doesn't confirm the registration, or the key was used for another request | No |
| 413 | The form is too large | No |
| 422 | The version isn't registered in storage or isn't a fast-forward, or the values of the merge are too large for storage | No |
| 429, 503 | Storage or the database can't answer, or the forge is busy | Yes |

A 401, 403, 404, 429 or 503 can follow the reservation, and the page says that the merge may be reserved.
After a restore the operator has replaced the CSRF key, so a form from before it gets 403 and reserves nothing.
Sending the form of that page is a new decision, and the forge then asks storage for the registration again unless the key has a reservation.

#### 6.24.2. Continuing to storage

The person continues to storage with a link and not with the form, because a browser can block a redirect to another origin that follows a form (section 6.24.1).
The link leads to `GET /{org}/{repo}/pulls/{id}/merge/{continuation}` on the forge, which asks storage for a ticket ([Spec 13, Storage API](13-storage-api.md), section 4.7.2) and redirects to storage's page with it ([Spec 9, Authentication and authorization](09-auth.md), section 8.9).
No release serves the route yet.

While a merge is pending, the page of the pull request has this link for the visitor who can confirm it.
Everyone else sees only the state `merging`, also when the Forge API reserved the merge.
If storage or the database can't answer, the page says that it can't tell, and has no link.
The same holds if the page has already taken so long that a lookup would leave too little time for the last check of section 4.
The lookup of the merge is a database query like any other, so the last check of section 4 comes after it, whether it finds a merge, finds none or fails.
If storage then refuses the visitor, names another repository ID or can't answer, the forge doesn't send the page at all.
The link stays until recovery has recorded the end of the merge or the deadline has passed, so it can still be there after the person has confirmed.

The continuation names one merge without showing its operation ID.
It is HMAC-SHA-384 under the CSRF key, as 64 characters of unpadded base64url.
It covers the text `margit-browser-merge-v1`, the visitor's account ID, the repository ID and the operation ID, separated by NUL.
The forge doesn't store it, and a new CSRF key makes old links stale.
It grants nothing, so the forge checks the visitor and the merge again on every GET.

- A forge MUST NOT show the link unless it finds, with the checks that the GET makes, a pending merge that this visitor can confirm and that is for the version on the page, because the link would otherwise lead to a refusal, show a visitor that somebody else's merge can be continued, or stand next to other commits than those it merges.
- A forge MUST NOT ask storage for a ticket when it shows the link, because no page may hold a ticket, and most visits to this page don't continue the merge.
- A forge MUST NOT show the link on the page of a version (section 6.8.2), even of the current one, because that page only reads.

For the GET, the forge checks the organization, repository and pull request ID in the path first.
If one of them is malformed, it answers 404 whatever `Sec-Fetch-Site` says, and asks storage and the database nothing, because no pull request can have that path.

- A forge MUST refuse a GET whose path has a well-formed organization, repository and pull request ID with 403, before it asks storage or the database anything, unless the request has exactly one `Sec-Fetch-Site` header, with the value `same-origin` or `none`, because the session cookie also comes with a link on another site, and a missing header doesn't show where the link was.
- A forge MUST answer 404 to a GET that passes the `Sec-Fetch-Site` check but has a query or a continuation that isn't 64 characters of unpadded base64url, before it asks storage or the database anything, because only the path names the merge.
- A forge MUST make the checks of section 4 for every GET with a read token of the session, and MUST ask storage's session route for write access, before it looks for the merge, because the link proves nothing about the visitor.
- A forge MUST compare the continuation in constant time with the value for the pending merge that this visitor can confirm, and MUST answer a wrong one with 404, as it does without such a merge, because an old link could otherwise continue a later merge.
- A forge MUST take every value of the ticket request from the recorded merge, and MUST NOT change the merge or its deadline when it handles this GET, because recovery cancels with the recorded values after the recorded deadline.
- A forge MUST put the ticket only into the `Location` header of a 303 without a body, and MUST NOT write it to a page, a cookie, a log or the database, because whoever has it can open the sign-in for the merge until the deadline.
- A forge MUST take the origin of that redirect only from the operator's configuration, and MUST NOT serve this GET without one, because a request or an answer could otherwise send the ticket to another host.
- A forge MUST NOT show the operation ID in a page, a link or an error message, because its API doesn't return the ID either.
- A forge MUST answer 503 when storage refuses the forge's own credential for the ticket, because that says nothing about the visitor.

Opening the link again gets another ticket for the same merge and the same deadline.
A failed GET leaves the merge pending, and recovery ends it as in section 6.23.

The redirect is a 303 to `/-/review/merge?ticket=<ticket>` on storage's origin.
Every other answer is a page with a link to the pull request, unless the path is malformed.

| Status | Meaning |
| --- | --- |
| 401 | There is no session, or storage refused it |
| 403 | The request came from another site or has no `Sec-Fetch-Site`, or the visitor may not write |
| 404 | The path or the continuation is malformed, the request has a query, the repository or pull request is unknown, or the link names no pending merge that this visitor can confirm |
| 409 | Storage refused the ticket, for example after a restore or because the deadline passed on the way |
| 429, 503 | Storage or the database can't answer, or the forge is busy |

### 6.25. Approving a version

The forge passes the reviewer's approval to storage with the caller's bearer token.
Only storage can record it ([Spec 13, Storage API](13-storage-api.md#46-approvals-and-withdrawals), section 4.6).
Every attempt needs the write checks of section 4 and an `Idempotency-Key`.
The forge ignores `Margit-Write-Intent` on this route.
Storage checks the review marker before looking for a receipt, so after a restore it refuses even a retry of an approval that committed.

The body has these required fields.

| Field | Value |
| --- | --- |
| `repository_id`, `version_id` | ULIDs of the repository and the version that the reviewer saw |
| `marker` | The `review.marker` from storage's comparison with `review=true`, consisting of `initial-` and a ULID |
| `source_ref_raw`, `target_ref_raw` | The two distinct full branch names from the diff headers (section 6.5), in canonical standard base64 with padding, at most 1000 bytes each after decoding |
| `source_oid`, `target_oid`, `merge_base` | The three commit IDs from those headers, each 40 lowercase hex digits and not all zero |
| `latest_withdrawal_seq` | The sequence number of the last withdrawal of this reviewer's approval of this version, or 0 to state there is none |

A missing or `null` field is 422.
The withdrawal sequence takes an unsigned 64-bit integer, written as a JSON number without a fraction or exponent.
Every other field takes a string.
A wrong type or number format is 400, as is a negative withdrawal sequence or one above 18446744073709551615.
A withdrawal sequence of 1 is 422.
For the other fields, a string that breaks its rule in the table is 422.
The forge chooses the operation ID, so a body with `operation_id` is 400.

Before looking up the key, the forge checks the repository ID against storage.
A key conflict takes precedence over a missing version or a comparison mismatch.

- Before sending, a client MUST save the forge origin, path, key, body, account ID and acting subject and use the same values for every retry, because a different account would start a new operation under the same key.
  A renewed token of that login works.
- A server MUST pass on the reviewer's own comparison unchanged and refuse a difference from the recorded version, because filling in a value would let it approve a change the reviewer never saw.
  The forge checks neither that the pull request is open nor that the version is current.
  Storage decides whether the version is stale, and a later close or refresh need not prevent a retry.
- A server MUST commit a fresh operation ID and the request values with the key before sending a new approval, and reuse that ID only for the same request and login, because a second ID could record a second approval.
  The key and the immutable version together hold those values.
  A reserved key says nothing about whether storage recorded the approval.
- A server MUST NOT submit an approval from the stored record alone, because only the reviewer's bearer token can authorize another send.
- A server MUST answer 200 only on a matching receipt from storage, because a lost reply can hide either outcome.
  The receipt has to name the same repository, marker, operation, pull request, version and reviewer account.
  The response body holds only `repository_id`, `pull_request_id`, `version_id` and the receipt's `seq`, which is at least 2 and greater than `latest_withdrawal_seq`.
  It confirms when storage recorded the approval, even if it no longer counts.
  A retry can return it after withdrawal and never reinstates that approval.
- A server MUST make the final read check of section 4 before returning a receipt, a comparison mismatch or a refusal from storage, because each reveals repository state.

The forge answers 409 for these conflicts.

| `message` | Meaning |
| --- | --- |
| `repository ID mismatch` | The repository in the path has another ID |
| `the Idempotency-Key was used for another request` | The key names another request or another login of this account |
| `approval does not match the recorded comparison` | A branch or commit differs from the version |
| `decision_refused: storage refused this send, the outcome of an earlier send is unknown` | Storage refused the marker, repository or approval |
| `operation_reused: storage refused this send, the outcome of an earlier send is unknown` | Storage has another request under the operation ID |
| `decision_conflict: storage refused this send, the outcome of an earlier send is unknown` | Other writes won every attempt |
| `manifest_too_large: storage refused this send, the outcome of an earlier send is unknown` | The manifest had no room for the approval |

Only a 409 with one of the last four exact messages confirms that storage refused this send ([ADR 0106](../adr/0106-approval-manifest-cap.md)).
After either of the last two, the same request can succeed later under the same key.
If the approval POST to storage yields neither a matching receipt nor one of those four refusals, the forge answers 503 with `the approval outcome is unknown, retry with the same request and key`.
This includes a 401, 403 or 429 from that POST.
If the final read check fails, the forge returns the access error instead of the receipt or conflict.
The outcome can therefore be unknown to the client even without the 503 message.
margit gives the forge request 90 seconds, so an approval that always needs longer can time out on every attempt.

- A client MUST report an unknown outcome after a lost reply or an unresolved send until it receives a matching success, because an earlier attempt can still commit after a later refusal.
  After a withdrawal, approving again takes a new key and the latest withdrawal sequence.

## 7. Failures

| Status | Meaning |
| --- | --- |
| 400 | A header with an expected ID in section 5.1 is missing, repeated or malformed, the body isn't the JSON that section 3 asks for, a field has the wrong JSON type, a POST or DELETE doesn't have one `Idempotency-Key`, a POST of section 6.1, 6.6, 6.7, 6.8, 6.14, 6.18 or 6.23 or a DELETE of section 6.14 doesn't have one well-formed intent value, a POST or DELETE of section 6.11 doesn't have one well-formed consent value, or the query string of a list, of a search or of a request for one file is malformed |
| 401 | No Bearer token, or storage refused it. The response has `WWW-Authenticate: Bearer realm="margit"` |
| 403 | Storage denied the caller, or the caller of a POST or of a route in section 5.1, 6.11, 6.12, 6.13 or 6.14 is not a person with an account, or didn't open the pull request whose description to edit |
| 404 | Unknown path, repository, pull request, version or parent comment, or nobody with the handle to remove is assigned |
| 409 | An expected ID in section 5.1 differs from the one storage returned, the key was used for another request, or the pull request to close or refresh is closed or merged, or has a pending merge or another current version, or the registration of section 5.2 was refused or belongs to another login, or the pull request whose reviewers to change is closed or merged or has a pending merge, or a merge of section 6.23 was cancelled or not reserved, or the description to edit has another revision, the intent value or the consent value is stale, or an approval conflicts (section 6.25) |
| 413, 415 | The body is too large or has the wrong content type |
| 422 | A value breaks a rule of section 5, 6.1, 6.5.1, 6.6, 6.7, 6.8, 6.11, 6.12, 6.13, 6.18, 6.23 or 6.25, the person can't be assigned, the version to merge isn't registered, a `limit` or `cursor` is invalid, the branches or recorded commits can't be compared, storage has no patch for the file, a patch is too large, or the diff has no such line |
| 429 | Storage is busy |
| 503 | Storage or the database can't answer, the repository doesn't admit collaboration (section 4), the forge is busy, the requested merge is pending, or the outcome of an approval is unknown |

A 429 and a 503 have `Retry-After: 10`.
A caller route or an active accounts route that answers 404 is a storage pod of an older version, and a refused reviewer secret is a wrong setting.
Both are 503, because only the operator can repair them.

- A server MUST answer 503 when storage or the database can't answer, and MUST NOT continue with anonymous access or an empty result.
- A server MUST NOT log a token, the reviewer secret, a subject or an account ID, or show text from storage or the database in a response.
- A server MUST bound the requests that run at once, because each one can hold a comparison of 16 MiB.
  margit runs 16 requests of sections 6.11 to 6.14 and 16 others per pod, and answers 503 to more.

## 8. Security considerations

The forge sees the access tokens of its API callers, with every scope they carry.
A compromised forge can therefore do whatever those people can do, until their tokens expire or are revoked.
That is more than it can do with a browser session, whose tokens only read ([Spec 9, Authentication and authorization](09-auth.md), section 7.6).

The forge serves plain HTTP, so TLS has to end in front of it.
A client that asks for a checked intent gives the forge both expected IDs.
Matching IDs don't identify the deployment, because a restored copy can have the same IDs ([ADR 0127](../adr/0127-cli-write-destinations.md)).

A pull request is a record of the forge and proves nothing to storage.
Whoever can write to the forge's database can change who opened, refreshed or closed one or what a comment or a description says, and for that reason storage never counts such a record as evidence.

## 9. Not specified yet

- Opening a closed pull request again is not specified yet.
- Changing or removing a comment and naming its author are not specified yet.

## References

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- [Spec 8, Git over HTTP](08-git-http.md).
- [Spec 9, Authentication and authorization](09-auth.md).
- [Spec 13, Storage API](13-storage-api.md).
- [ADR 0076](../adr/0076-pull-request-versions.md).
- [ADR 0078](../adr/0078-forge-persistence.md).
- [ADR 0084](../adr/0084-reviewer-search-and-assignment.md).
- [ADR 0086](../adr/0086-approval-attestations.md).
- [ADR 0090](../adr/0090-browser-review-actions.md).
- [ADR 0091](../adr/0091-browser-approval.md).
- [ADR 0092](../adr/0092-browser-merge.md).
- [ADR 0095](../adr/0095-browser-reviewer-assignment.md).
- [ADR 0097](../adr/0097-reviewer-consent-after-restore.md).
- [ADR 0099](../adr/0099-forge-writes-after-restore.md).
- [ADR 0102](../adr/0102-registration-manifest-cap.md).
- [ADR 0105](../adr/0105-pull-request-description.md).
- [ADR 0106](../adr/0106-approval-manifest-cap.md).
- [ADR 0107](../adr/0107-merge-manifest-cap.md).
- [ADR 0112](../adr/0112-automatic-pull-request-versions.md).
- [ADR 0113](../adr/0113-browser-merge-handoff.md).
- [ADR 0127](../adr/0127-cli-write-destinations.md).
- [ADR 0128](../adr/0128-cli-write-retries.md).
- [ADR 0132](../adr/0132-matched-branch-movement.md).
