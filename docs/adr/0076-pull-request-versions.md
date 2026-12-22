# 0076. Pull request versions and fast-forward merges

- Status: proposed
- Date: 2026-12-22
- Feature: [Forge API #50](https://github.com/KimNorgaard/margit/issues/50) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)

## Context

A reviewer can open a diff, leave the page open and approve after either branch moves.
A second forge pod can receive a merge retry before it sees the first result.
The [Gitea cases](../prior-art.md#lessons-for-pull-requests-and-reviews) show why a branch name and a cached mergeable flag cannot identify the reviewed change.
The forge uses only the Storage API and must survive the loss of its [projection](../principles.md#one-source-of-truth).

## Decision

Start with two distinct branches of one repository.
The first slice creates, lists and displays pull requests and their diffs.
Add comments, approvals and merge in that order.

### State and API

- `cmd/margit-forge` serves the new JSON resource `/-/forge/v1/repos/{org}/{repo}/pulls`.
  Use POST to open and GET to list.
  GET `/{id}` returns the current version and state.
  GET `/{id}/versions/{version}/diff` compares the recorded commits through `pkg/client`.
- Storage assigns each pull request its opening WAL sequence within the immutable repository ID.
  The opening entry records the authenticated author, title, full source and target refs and first version.
  POST `/{id}/close` closes an open request without moving a ref.
  Retargeting requires a new pull request.
- A version records the source and target tip OIDs and their merge base from one manifest snapshot.
  Its ID is the sequence of the entry that records it.
  If either tip changes, show the version as outdated and require POST `/{id}/versions` to refresh it before approval or merge.
  Pin Compare to those OIDs.
  Reject a missing branch or unrelated histories.
  Show an incomplete comparison explicitly.
- POST `/{id}/comments` records a published comment on a version.
  Line comments include raw path, side and line in that diff.
  Keep the original anchor after a push.
  Resolve replies within the same repository, pull request and version.
- New typed Storage API operations commit these changes as signed repository WAL entries and serve the current state.
  The forge reads them directly until the [projector](https://github.com/KimNorgaard/margit/issues/49) can serve the same views.
  A projection never authorizes a request.
  API clients present a margit access token over HTTPS.
  The forge passes it only to the configured storage origin and follows no redirects.
  Require sign-in even on public repositories because review records identify principals.
  Require repository read access for views and write access for mutations.
  Storage authenticates the caller and takes no author or reviewer identity from the body.
- Require an `Idempotency-Key` on every POST.
  Scope it to the authenticated subject and repository ID.
  Commit it with the result, replay the result for an identical request after checking access, and reject reuse for another operation or payload.

### Approval and merge

- POST `/{id}/approvals` names the version the reviewer saw.
  Storage checks both tips and records the [approval](https://github.com/KimNorgaard/margit/issues/39) for that repository, target ref and head OID.
  Bind independent reviews to the pull request and version as well.
  Count each eligible human subject once.
  Exclude the opener and every subject that introduced a proposed commit, using WAL push records.
  Fail closed if attribution is missing.
  This distinguishes subjects, not people controlling multiple accounts.
  #39 defines withdrawal and how storage resolves push attribution.
  A new head, including a rebase, needs fresh approvals and checks under the [initial policy](../planned-design.md#merging-protected-refs).
  A target-only refresh also needs new independent reviews because the comparison can change.
- POST `/{id}/merge` names the expected version.
  Storage checks that the request is open and current, both tips still match and the head strictly descends from the target.
  It runs the same admission rules as a push, including required approvals and successful checks from trusted reporters.
  Commit the target update and merge result for that pull request and version in one manifest CAS.
  Refs requiring independent pull request review reject direct pushes, including pushes with standalone approvals.
  A merge and a close cannot both win.
  On conflict, restart validation or refuse the merge.
- A repeated merge of the same version returns its committed result, even after another push.
  An uncertain reply stays unresolved until storage can prove the outcome.
  Never infer a merge from ancestry or close a request on intent alone.

## Alternatives

- Storing comments only in Postgres loses them on a rebuild.
- Merging the latest source tip can publish commits the reviewer never saw.
- Carrying approvals across rebases by patch similarity can miss a change relative to the target.

## Consequences

- The APIs are additive.
  New WAL bodies require a separate storage ADR covering encoding, lookup, retries, recovery and rollout before any writer emits them.
  Readers skip unknown entry bodies under [Spec 4](../spec/04-formats.md).
  Keep ref updates visible to existing readers and deploy readers before writers.
- [Browser sessions](0075-browser-sessions.md) stay read-only.
  Browser mutations need a separate decision on delegated authority and CSRF protection.
- Approval and merge wait for the policy and attestation decisions.
  Revisit [ADR 0043](0043-disjoint-cas-retry.md) before admission depends on mutable evidence.
- Test replay after losing Postgres, foreign reply IDs, stale pages, rebase, self-approval and skipped checks.
  Retry opening and commenting after lost replies and try a direct push with the opener’s approval.
  Race each branch update and an approval withdrawal against merge.
  Lose the success reply and retry on another pod after a later push.
  Expect one target update and one merge result.
