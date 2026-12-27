# 0076. Pull request versions and fast-forward merges

- Status: accepted, the read-only browser limit for browser pull request forms superseded by [0090](0090-browser-review-actions.md), the forge's pending approval operation for browser approval superseded by [0091](0091-browser-approval.md), the read-only browser limit for browser merge reservations and the caller's token and forge credential on the merge request for browser merges superseded by [0092](0092-browser-merge.md), the read-only browser limit for browser reviewer assignment superseded by [0095](0095-browser-reviewer-assignment.md), the read-only limit for the browser form that edits a description, and the result that a retry returns, only for the description fields and the state of an edited pull request, superseded by [0105](0105-pull-request-description.md), who requests, authors and resends a version, the query to storage after a registration's lost reply, and the forge credential granting no standalone registration, only for automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md)
- Date: 2026-12-22
- Feature: [Forge API #50](https://github.com/KimNorgaard/margit/issues/50) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)

## Context

A reviewer can open a diff, leave the page open and approve after either branch moves.
A second forge pod can receive a merge retry before it sees the first result.
The [Gitea cases](../prior-art.md#lessons-for-pull-requests-and-reviews) show why a branch name and a cached mergeable flag cannot identify the reviewed change.
[ADR 0078](0078-forge-persistence.md) separates PostgreSQL collaboration records from the facts storage needs for admission.

## Decision

Accept this workflow after ADR 0078.
Start with two distinct branches of one repository.
The first slice creates, lists and displays pull requests and their diffs.
Add comments, approvals and merge in that order.

### State and API

- `cmd/margit-forge` serves the new JSON resource `/-/forge/v1/repos/{org}/{repo}/pulls`.
  Use POST to open and GET to list.
  GET `/{id}` returns the current version and state.
  GET `/{id}/versions/{version}/diff` compares the recorded commits through `pkg/client`.
- PostgreSQL owns pull requests, immutable versions and comments.
  The forge assigns ULIDs under the immutable repository ID.
  Record the authenticated opener's [account ID and subject](0077-storage-accounts.md), title, full branch refs and first version.
  POST `/{id}/close` closes an open request without moving a ref.
  Retargeting requires a new pull request.
- A version records the source and target tip OIDs and their merge base from one manifest snapshot.
  Record the version author’s account and acting subject.
  If either tip changes, show the version as outdated and require POST `/{id}/versions` to refresh it before approval or merge.
  Pin Compare to those OIDs.
  Reject a missing branch or unrelated histories.
  Show an incomplete comparison explicitly.
- POST `/{id}/comments` records a published comment on a version.
  Line comments include raw path, side and line in that diff.
  Keep the original anchor after a push.
  Resolve replies within the same repository, pull request and version.
- Rebuild only derived indexes and cursors from the WAL.
- API clients present a margit access token over HTTPS.
  The forge passes it only to the configured storage origin and follows no redirects.
  Require sign-in even on public repositories because review records identify principals.
  Require repository read access for views and write access for mutations.
  Storage authenticates the caller and takes no author or reviewer identity from the body.
- Require an `Idempotency-Key` on every POST.
  Commit the key, request digest and result or pending operation ID with the change in PostgreSQL.
  Scope keys to the caller and repository, recheck access on replay and reject a different request under the same key.
- For independent review, persist a pending registration before exposing a version for approval.
  Register the authenticated opener at creation, before completing an independently reviewable request.
  Requests created without registration never qualify for independent review.
  A refresh cannot establish or change the opener.
  Storage verifies the tips and acting account on each version.
  Bind the repository, request and version IDs to the opener, full refs and OIDs.
  Reject conflicting bindings.
  After a lost reply, query storage by ID and resume only an exact match.
  A new attempt requires the original caller's authority.

### Approval and merge

- POST `/{id}/approvals` names the version the reviewer saw.
  Storage checks both tips and records the [approval](https://github.com/KimNorgaard/margit/issues/39) for that repository, target ref and head OID.
  Persist a pending operation ID before submitting an approval.
  Storage commits the ID and result with the attestation, bound to the repository, account, version and request digest.
  Reject conflicting reuse.
  After a lost reply, retry only under the same caller and ID.
  Replay returns the original outcome without reinstating a withdrawn approval.
  Bind independent reviews to the pull request and version as well.
  Count each eligible human account once across all logins.
  Exclude the opener and every account that introduced a proposed commit.
  Refuse independent approval if any required account is unknown.
  #39 defines withdrawal and how storage resolves push attribution.
  A new head, including a rebase, needs fresh approvals and checks under the [initial policy](../planned-design.md#merging-protected-refs).
  A target-only refresh also needs new independent reviews because the comparison can change.
- POST `/{id}/merge` names the expected version.
  In one database transaction, verify the request is open and current and reserve it with a pending operation ID.
  Block close, refresh and competing merges while pending.
  Outside that transaction, storage requires both the authenticated forge and a caller authorized to push.
  Storage verifies the registered version for independent review, both tips and strict fast-forward ancestry.
  It runs the same admission rules as a push, including required approvals and successful checks from trusted reporters.
  Commit the target update and merge result for that pull request and version in one manifest CAS.
  Refs requiring independent pull request review reject direct pushes, including pushes with standalone approvals.
  A merge and a close cannot both win.
  On conflict, restart validation or refuse the merge.
- Bind the operation ID to the restore epoch, repository, request, version, actor and expected tips.
  Storage returns the same committed result on retry and rejects conflicting reuse.
  The forge marks a merge complete only from matching storage evidence.
  On timeout, keep it pending.
  A separate forge credential identifies the deployment and its allowed repository IDs.
  It can accompany a user request or independently list, query and atomically cancel its own merge operations in those repositories.
  It grants no standalone registration, approval, Git or merge authority.
  Never reuse the browser session secret.
  A terminal refusal releases the reservation and prevents delayed execution.
  Reconcile after restore by listing outcomes per repository as in ADR 0078.

## Alternatives

- Storing comments in the WAL makes discussion writes contend with pushes.
- Merging the latest source tip can publish commits the reviewer never saw.
- Carrying approvals across rebases by patch similarity can miss a change relative to the target.

## Consequences

- The APIs are additive.
  Forge credential issuance and rotation, registration, durable outcomes, cancellation and new WAL bodies require a separate storage ADR covering encoding, lookup, retries, recovery and rollout before any writer emits them.
  Readers skip unknown entry bodies under [Spec 4](../spec/04-formats.md).
  Keep ref updates visible to existing readers and deploy readers before writers.
- [Browser sessions](0075-browser-sessions.md) stay read-only.
  Browser mutations need a separate decision on delegated authority and CSRF protection.
- Approval and merge wait for the policy and attestation decisions.
  Revisit [ADR 0043](0043-disjoint-cas-retry.md) before admission depends on mutable evidence.
- Test projection rebuilds and database restore, foreign reply IDs, stale pages, rebase, self-approval and skipped checks.
  Retry opening and commenting after lost replies and try a direct push with the opener’s approval.
  Race each branch update and an approval withdrawal against merge.
  Lose the success reply and retry on another pod after a later push.
  Expect one target update and one merge result.
  Test a refresh by another user, a retry after withdrawal and cancellation outside the credential's scope.
