# 0132. Show a branch move that returned to the reviewed commit

- Status: proposed
- Date: 2026-12-30
- Feature: [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51), [automatic versions #1122](https://github.com/KimNorgaard/margit/issues/1122)

## Context

A branch can move away from a recorded commit and back.
Storage then refuses approval of that version ([ADR 0086](0086-approval-attestations.md)).
[ADR 0112](0112-automatic-pull-request-versions.md#forge) matches a comparison to a report of branch moves by sequence number.
[Spec 14](../spec/14-forge-api.md) sections 6.2 and 6.21 require one storage answer and forbid a browser refresh when both tips match.
Clients [reject false movement flags](0126-cli-pull-request-reads.md).

## Decision

This requires the storage permission and forge polling flag specified in ADR 0112.
Only with that flag, `margit-forge serve -automatic-versions`, does `internal/forge/pulls` supplement tip checks with [storage's record of branch moves](../architecture.md#forge-pull-requests).
This applies to the current registered version of an open pull request.

1. On GET and on the browser page, keep the result of the existing tip checks.
   If a branch could have moved without changing its tip, ask `moved-versions` with the forge credential alone for that repository ID, registration marker, pull request and version.
   Storage checks `automatic_versions` for that client and repository.
1. Only if the report adds a move, compare both branches with `review=true` as the reader.
   Use the pair only when the marker and both branch sequences agree.
   Retry the pair once on a sequence mismatch.
   Take both tips and the merge base from that comparison.
1. A confirmed move sets that branch's flag and `outdated` to true even at equal tips.
   Return null for a branch with no evidence of movement, including a negative report.
   Derive `fast_forward` from the same comparison.

For a new browser refresh, match the report to the comparison that supplies the commits to register.
Reapply the table of ADR 0112 even at equal tips.
Only a confirmed move allowed by that table permits a same-tip refresh.
Keep recorded retries and the API's POST of a version unchanged.

All optional calls, including a retry, share one deadline within the existing comparison budget.
Reserve time for the rest of the page, the final access check and any write.
Without a usable pair, including on timeout, use only the ordinary tip checks and their errors.
An oversized review comparison alone never proves movement.

## Alternatives

- **Ask from every forge.** Requests without permission consume storage's refusal log budget.
- **Compare commits alone.** A reviewer can see a current version that storage already refuses.
- **Return false for a negative report.** Clients following ADR 0126 reject the whole response.

## Consequences

- This breaks two behavioral guarantees of Spec 14.
  The response shape, storage formats, approval rules and past versions stay the same.
- A reader can see that a branch moved between identical tips.
  With the flag on, unchanged tips cost one extra lookup.
  If grants cover only some repositories, lookups for the others count against the refusal log budget.
  A reported move can add a comparison and one retry of both calls.
- Test both branches moving away and back, a mismatch on either sequence, denied permission, loss of access, and a move between rendering and submission.
  Check that the default sends no lookup.
  Cover timeouts, the CLI, comments on the earlier version and retries after a lost reply.
