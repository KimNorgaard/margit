# 0133. CEL conditions for host branch protection

- Status: proposed
- Date: 2026-12-30
- Feature: [Host baseline policy #35](https://github.com/KimNorgaard/margit/issues/35)

## Context

An operator wants to prevent deletion of release branches across repositories and require two approvals on existing production branches.
Grouping conditions under one approval count avoids editing several copies of that count.
[Repository rules](0093-ref-policy.md) name exact branches and a repository admin can remove them.
The [host baseline](../planned-design.md#policy) applies from the first push and a repository can only tighten it.
The [ref policy lessons](../prior-art.md#lessons-for-ref-policy) show how rule order and invalid patterns can weaken protection.

## Decision

Storage uses the [Common Expression Language](https://cel.dev/overview/cel-overview) (CEL) to select branches in operator rules.
Each rule has a boolean condition, `required_approvals` from 0 to 100 and one valid full branch name that must match at startup.
For example, `ref == "refs/heads/main" || (ref.startsWith("refs/heads/release/") && !ref.endsWith("/scratch"))` groups the production branches under one count.

- Version 1 exposes only `ref`, the full destination branch name as a string, without normalization.
  With host rules enabled, storage refuses updates to branches with [non-UTF-8 names](../spec/04-formats.md) rather than replacing bytes.
- Allow only string and boolean literals, equality, `startsWith`, `endsWith`, `!`, `&&` and `||` on the declared types.
  Expressions have no access to identity, time, network or Git objects.
  [Authorization](../architecture.md#policy) still runs first.
- Storage type-checks and compiles the entire baseline once before serving writes.
  Reject unknown fields, unsupported syntax and non-boolean results.
  Limit the baseline to 100 rules and each condition to 1,024 source bytes, 32 parser recursion levels and 64 syntax tree nodes.
  Evaluate each rule once per branch per attempt within the [existing hook input limit](../spec/08-git-http.md).
  Refuse more than 100 distinct protected branch updates per push to preserve the [ancestry check bound](0093-ref-policy.md#consequences).
  Any invalid rule prevents activation and any evaluation error refuses the whole operation.

`internal/admission/policy` checks every branch in a push and the merge target, including when the manifest has no policy.
Every matching rule protects the branch against non-fast-forward updates and deletion, even at zero approvals.
The largest matching host or repository count applies to the same [valid approvals](0086-approval-attestations.md#what-counts-at-merge).
All [repository checks](0098-required-status-checks.md#rule) still apply.
A positive count or required check blocks direct pushes, including creation.
One refusal rejects the entire push through [Git pre-receive](https://git-scm.com/docs/githooks#pre-receive).
A false condition skips only its own rule.

Every writer must enforce the same host revision and CEL semantics on every attempt, including retries and after restore.
Before implementation, an activation ADR must specify the configuration format, stale writer exclusion, audit, upgrades and [branch initialization and policy edits](../configuration-plan.md).
It must define separate, audited paths for initialization and single-repository recovery.
Ordinary pushes and merges have no exceptions.

## Alternatives

- Flat prefix, suffix and exclusion fields would split the example across two rules with separate counts.
  Nested groups would need their own expression format.
- Taking the [most permissive force-push setting as GitLab does](https://docs.gitlab.com/user/project/repository/branches/protection_rules/#force-push-permissions) lets a repository weaken the baseline.

## Consequences

- Disabled by default, this is a compatible upgrade with no API, manifest or WAL format change.
  Enabling host rules breaks pushes over 100 protected branches and updates to any non-UTF-8 branch.
  Equivalent limits on other servers are unverified.
  Repository rules stay exact and contain no expressions.
- Positive counts prevent new matching branches even in new repositories.
  They freeze existing branches where review is disabled or [refused after restore](0087-review-storage.md#restore).
  There is no administrator bypass.
- `cel.dev/cel-go/cel` is a candidate for parsing, type checking and evaluation.
  Implementation requires [dependency review](../dependencies.md) and measurements of the proposed bounds.
  If the library fails review, revisit structured fields before writing a parser.
- Host requirements for check reporters and repository visibility remain open under #35.
- Test overlapping rules in both orders, a mismatched example, invalid input, 100 and 101 protected branches, large unrelated pushes, first pushes, mixed pushes and merge retries.
