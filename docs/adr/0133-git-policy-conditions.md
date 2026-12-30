# 0133. CEL conditions for Git policies

- Status: accepted
- Date: 2026-12-30
- Feature: [Host baseline policy #35](https://github.com/KimNorgaard/margit/issues/35) and [In-repo ref policy #36](https://github.com/KimNorgaard/margit/issues/36)

## Context

An operator wants the same branches to require two approvals, a successful build and signed commits.
Defining a different matching language for each requirement could give the same branch different protection.
[Admission](0020-authn-authz-admission.md#admission) already separates who can write from which updates storage accepts.
The [ref policy lessons](../prior-art.md#lessons-for-ref-policy) show how invalid conditions and rule order can weaken protection.

## Decision

Use the [Common Expression Language](https://cel.dev/overview/cel-overview) (CEL) wherever a Git policy accepts a configurable expression.
A condition answers one question, whether a typed rule applies.
For example, `ref == "refs/heads/main" || (ref.startsWith("refs/heads/release/") && !ref.endsWith("/scratch"))` could select the branches for each requirement above.

| Policy | What stays outside CEL |
|---|---|
| Host and repository rules | Storage combines all matching requirements. A repository can only tighten the host baseline |
| [Approvals #39](https://github.com/KimNorgaard/margit/issues/39) and [checks #40](https://github.com/KimNorgaard/margit/issues/40) | Storage counts valid approvals and checks the exact commit, context and reporter |
| Signatures [#37](https://github.com/KimNorgaard/margit/issues/37), [#47](https://github.com/KimNorgaard/margit/issues/47) and [push certificates #38](https://github.com/KimNorgaard/margit/issues/38) | Verifiers establish trust and signature validity |
| [CODEOWNERS #42](https://github.com/KimNorgaard/margit/issues/42) and [admission webhooks #43](https://github.com/KimNorgaard/margit/issues/43) | The owner file defines path matches. Storage resolves owners and calls hooks |

[Authorization](../architecture.md#policy), including [OpenFGA #31](https://github.com/KimNorgaard/margit/issues/31), runs separately.
A true result adds the rule's requirements.
A false result skips only that rule.
Use the highest required approval count and the union of required (context, reporter) pairs, regardless of rule order.
No expression can grant access, waive a requirement or supply evidence.

### Evaluation in storage

- Each use declares a versioned set of typed inputs, their source and their size limits.
  Use only facts available at that decision, from the same snapshot as the operation.
  CEL has no clock, I/O, callbacks or access to credentials.
- Start with string and boolean inputs and literals, equality, `startsWith`, `endsWith`, `!`, `&&` and `||`.
  Reject unknown inputs, unsupported syntax and non-boolean results.
  If a required string such as the full ref name contains invalid UTF-8, refuse the operation.
  Never replace bytes or treat the condition as false.
- Type-check and compile the whole policy before activation.
  Require a valid example input for each condition and verify that it matches at activation.
  Reject an invalid revision as a unit.
  Bound source size, parser depth, input size and total work across all evaluations in one operation.
  Missing required inputs, evaluation errors and exhausted limits refuse the whole operation.
- Storage enforces the active revision and language version on every attempt.
  Recompute conditions when an input changes on retry.
  A writer unable to enforce the active version refuses the write.

## Alternatives

- Fixed fields suffice for exact matches and stay in [repository rules](0093-ref-policy.md).
  A list of names and prefixes cannot exclude scratch branches from the release prefix.
  Supporting nested conditions across policy types would require our own syntax, type checker and diagnostics.
- A general allow or deny program duplicates authorization and lets policy authors redefine what counts as evidence.

## Consequences

- This decision adds no expressions to existing rules and changes no Git behavior, format or API.
  It is compatible with existing deployments.
- The first use under #35 needs a separate ADR for configuration, inputs, limits, audit, upgrades, stale writers, [branch initialization](../configuration-plan.md) and single-repository recovery.
  [Signature requirements](0104-ssh-commit-signatures.md) and other uses still need their own enforcement decisions.
- Evaluate `cel.dev/cel-go/cel` under the [dependency criteria](../dependencies.md) before adoption.
  If it fails, revisit the decision before implementing an evaluator.
- Test each version with shared examples across policy types and writers, including overlapping rules in both orders, mismatched examples, invalid UTF-8, missing facts, limits and retries.
