# 0098. Required status checks

- Status: accepted, the nine record kinds in "Storage" superseded by [0112](0112-automatic-pull-request-versions.md), the rule in "Storage" that a required pair is never refused for lack of room, and the rules in "Order and replay" that any other report becomes current and that a client stops after a 409, only for the manifest size cap, superseded by [0119](0119-check-and-policy-manifest-cap.md), the rule to stop after a 409 for a check report that lost every write attempt superseded by [0137](0137-check-report-contention.md)
- Date: 2026-12-25
- Feature: [Required status checks #40](https://github.com/KimNorgaard/margit/issues/40)
- Supersedes:
    - In [0093](0093-ref-policy.md#rules): the row that allows a push at 0 approvals, only for a rule with checks, and the policy limits, which gain a size limit
    - In [0089](0089-review-index.md#nodes-and-records): the eight record kinds, which gain a ninth
    - In [0087](0087-review-storage.md#operations): for reading check results, the rule that a request names the marker

## Context

[ADR 0076](0076-pull-request-versions.md#approval-and-merge) requires successful checks from trusted reporters before a merge but doesn't define one.
A check name doesn't show [who reported it](../prior-art.md#who-reports-a-check), and a delayed report from an old CI run must not replace a newer result.

## Decision

A service account reports the result of a named check for one commit, and a ref rule names each required check and its reporter.

### Reporter and report

- Only the new scope `<org>/<repo>:check`, where `<repo>` can be `*`, grants the new action `Check`, and it grants nothing else.
  Storage also refuses a subject other than `serviceaccount:<name>`, and the OIDC group map and [sessions](0075-browser-sessions.md#storage-contract) refuse the scope.
- POST `/-/api/v1/repos/{org}/{repo}/review/checks` takes the values below and records the authenticated subject and token ID.
- GET `/review/checks/{commit}` under the same repository path names the repository ID and needs a signed-in caller with `Read`, so a reporter for a private repository also needs a `read` scope.
  It returns the marker, also without results, and each current result with its `seq`.
  It is refused if the pod's and the manifest's markers differ or the index is incomplete.

| Field | Value |
|---|---|
| `repository_id`, `marker` | As in every [review request](0087-review-storage.md#operations) |
| `commit` | Full OID of a commit that the repository has |
| `context` | Check name, 1 to 255 bytes of UTF-8 without control characters, matched byte for byte |
| `state` | `pending`, `success`, `failure`, `error` or `skipped` |
| `id`, `after` | ULID that the client chooses, and the `seq` of the result to replace, or 0 for none |
| `description`, `target_url` | Optional, at most 255 and 1,024 bytes, the URL with `http` or `https` |

### Order and replay

One result is current per commit, context and reporter, and never expires.
Every CAS attempt compares the report with the manifest it replaces, in this order.

| Current result | Outcome |
|---|---|
| Same `id` | Returns it and writes nothing if all values match, otherwise 409 |
| `seq` other than `after` | 409 |
| Anything else | The report becomes current |

- A CI run reads the marker and `seq` before it starts, reports `pending` with both, and then its result with the `seq` that `pending` returned.
  A newer run's `pending` therefore makes the older run's later reports fail.
- After a lost reply, the client sends the same report again.
  After a 409 it stops, and never sends an old result with a newer `after`.

### Storage

- `Entry` gains the body `ReportCheck`, and the [review index](0089-review-index.md) gains record kind 9.
  Its key is the commit OID and the SHA-384 of the context, a zero byte and the subject, and its value holds the reported values, subject, token ID and entry `seq`.
- A report needs review enabled, matching markers and a complete index, as an approval does.
- Storage refuses a report that would add a result to a commit with 100 results for pairs of context and reporter that no rule requires.
  A required pair is never refused for lack of room, and every CAS attempt counts again with the policy in the manifest it replaces.

### Rule

- A rule gains `required_checks`, at most 20 distinct pairs of `context` and `reporter`, a full service account subject, without patterns.
  A policy has at most 100 distinct pairs.
- A branch with required checks moves only through a merge, even at 0 approvals, and required approvals still apply.
- Every CAS attempt of a merge looks up each pair for the exact source commit in the manifest it replaces.
  Only `success` passes, and a missing result or an unreadable index refuses the merge.
- `ref_policy_sha384` covers the checks, and a rule without any keeps its current byte form.
- The rules of any policy are at most 60 KiB as compact JSON from Go's `encoding/json` without HTML escaping, or PUT returns 422.
  A GET result therefore fits the [request limit](../spec/13-storage-api.md#31-encoding) when sent back.
- PUT accepts required checks while review is unavailable, so the [restore steps](0093-ref-policy.md#restore) still work.

## Alternatives

- **Accept reports with `write`.** Authors could report their own checks.
- **Match only the context.** Any account with the scope could satisfy any rule.
- **Order by arrival, clock or run number.** A delayed `success` could win, clocks disagree and CI systems number runs differently.

## Consequences

- The changes are additive.
  Release M, which is release N of [ADR 0093](0093-ref-policy.md#consequences) or later, reads and enforces them, and M+1 is the first to accept reports and a PUT with checks.
  Use checks only when every pod runs M or later, and never go back to before M.
  The size limit applies from the first release that can set a policy.
- Required checks need review storage and a registered pull request, so after a restore the branch can't move until an admin removes them.
- Whoever holds the reporter's token can pass its checks, so a job that runs code from the change must not have it.
  Revoking it doesn't void its results, so after a leak, also name a new service account in every rule.
- A run that stops after `pending` blocks the merge until another run finishes.
- Reports compete with pushes for the CAS, and records are never removed.
  The cost is unmeasured, so run `just perf` with 20 reports per push before M+1.
- Gitea's [`CreateStatusOption`](https://github.com/go-gitea/gitea/blob/3d83eb375ee55d9d6d560c0b6578a81213f50ec4/modules/structs/status.go#L53-L62) has no `id`, `after`, `marker` or `repository_id`, and an adapter that fills in the current `seq` lets a late `success` replace a newer `failure`.
  [#41](https://github.com/KimNorgaard/margit/issues/41) therefore needs its own decision on order before it writes these records.
- Update the architecture, planned design, threat model, restore runbook, formal model and Specs 4, 5, 9, 11 and 13 with the implementation.
- Test every order row, state, scope and limit, fuzz the record decoder, and also:
    - Read a private repository's marker with only `check`, and expect a refusal.
    - Fill the optional places, then report required pairs while a policy change wins the CAS.
    - Merge with a result from another account, commit or repository, and race a `failure` and a policy change against a retrying merge.
    - Deliver an old run's `success` after a newer `pending`, and retry a lost reply on another pod.
    - Push to and create a branch with checks after success, and push and merge on a release before M, and expect refusals.
    - Restore, send the largest policy's GET result back, and expect a delayed `success` to fail.
      Remove the checks, and expect a fast-forward push to work.
