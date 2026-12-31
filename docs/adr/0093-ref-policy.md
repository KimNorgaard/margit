# 0093. Ref policy

- Status: accepted, the row in "Rules" that allows a push at 0 approvals, only for a rule with checks, and the policy limits, which gain a size limit, superseded by [0098](0098-required-status-checks.md), schema version 4 for a manifest with `ref_policy`, and no other version having it, in a repository with an automatic version, superseded by [0112](0112-automatic-pull-request-versions.md), the rule in "Setting a policy" that a PUT with the current revision always writes, only for the manifest size cap, superseded by [0119](0119-check-and-policy-manifest-cap.md), the permission in "Rules" to create or push at 0 approvals and to merge on approvals alone, only for signer rules, and GET access and PUT validation in "Setting a policy", only for current or proposed SSH signer pins, superseded by [0134](0134-required-ssh-signatures.md)
- Date: 2026-12-24
- Feature: [In-repo ref policy #36](https://github.com/KimNorgaard/margit/issues/36), needed by [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)
- Supersedes, only for a repository with a policy: schema version 3 for a manifest with `review` in [0087](0087-review-storage.md#formats) and [0089](0089-review-index.md#signed-root), and schema version 2 for one without `review` in [0087](0087-review-storage.md#formats)

## Context

Anyone with `Write` can force-push or delete any branch, because [admission](../architecture.md#policy) checks only write access.
[ADR 0076](0076-pull-request-versions.md#approval-and-merge) needs branches that move only through a merge with enough approvals.
[ADR 0086](0086-approval-attestations.md#withdrawal-replay-and-races) and [ADR 0087](0087-review-storage.md#consequences) leave two questions to #36, which are policy changes during a push retry and branches that can't move after a restore.
The [ref policy lessons](../prior-art.md#lessons-for-ref-policy) apply.

## Decision

A repository's policy is a list of rules in its manifest, and storage checks it on every push and merge.

### Rules

A rule names one full, valid ref under `refs/heads/`, matched byte for byte, and sets `required_approvals` from 0 to 100.
A policy has at most 100 rules and one per branch, and one invalid rule refuses the whole policy.

| Update of a branch with a rule | `required_approvals` is 0 | 1 or more |
|---|---|---|
| Push, fast-forward or creating the branch | Allowed | Refused |
| Push, not a fast-forward, or a deletion, also of a missing branch | Refused | Refused |
| Merge, fast-forward | Allowed | Allowed with that many [valid approvals](0086-approval-attestations.md#what-counts-at-merge) |

- "Allowed" applies only to a caller with `Write`, because a rule never grants access.
- One refused update refuses the whole push.
- No role bypasses a rule, so an admin has to change the policy, which leaves a WAL entry.

### Check

- Storage defines the interface `RefChecker` in `internal/admission`, which `admission/policy` implements.
  It runs after `Admit` and git's object checks, and the merge of #51 must call it too.
- `git merge-base --is-ancestor` decides ancestry, and only exit status 0 allows the update.
- An error, a missing checker or an unknown field in the policy refuses the update.
- The policy comes from the manifest that the CAS replaces.
  After a lost CAS, a push [retries](0043-disjoint-cas-retry.md) only if the policy revision is unchanged, and otherwise returns `ErrConflict`.
  A merge checks everything again on every attempt.

### Storage

- `Manifest.ref_policy` holds the rules and a revision, a fresh ULID for every policy write.
- A manifest with `ref_policy` has schema version 4, with or without `review`, and no other version may have it.
  Older pods refuse version 4, so none can skip a rule, and an emptied policy stays, so the version never goes back.
- `Entry` gets the body `SetRefPolicy`, with the old and new policy, and `ref_policy_sha384`, a hash of the revision and rules in a fixed byte form.
- Every entry, whatever its body, signs `review_sha384` if its manifest has `review` and `ref_policy_sha384` if it has `ref_policy`.
  `wal.Guard` refuses a manifest if either state, or its absence, doesn't match its head entry.

### Setting a policy

GET `/-/api/v1/repos/{org}/{repo}/ref-policy` needs `Read` and returns the rules and the revision, which is empty if no policy was ever set.
PUT needs `Admin`, replaces all rules and names the revision it expects.

| Expected revision | Rules | Result |
|---|---|---|
| Current | Any, also equal or empty | Writes the rules under a fresh revision |
| Not current | Equal to the stored rules | Succeeds and writes nothing |
| Not current | Different | 409 |
| Any, but another write wins the CAS | Any | 409 |

- After a lost reply, the client sends the same PUT again.
  If the revision has changed, it succeeds if the current rules equal the requested ones, even if they differed in between, and returns 409 if they differ.
- A policy applies from the next commit and doesn't judge existing branches.

The branch must exist before an admin sets a rule that needs approvals.
Otherwise the rule blocks creating it, until an admin sets `required_approvals` to 0.
Merging to the branch under that rule requires working [review storage](0087-review-storage.md).

### Restore

A restored manifest brings back its older policy and revision, or none, so a delayed PUT that expects that revision could undo a newer change.
While only an admin can reach storage, the admin therefore sets the policy of every restored repository once, even if the rules already match or none are wanted.

1. GET the policy, note its revision, and PUT the wanted rules, which can be empty, with that revision.
1. GET the policy again, and reopen only if it has the wanted rules and a revision other than the noted one.
   Otherwise, start again.

After that, a PUT that expects an older revision can't change the rules.
PUT accepts `required_approvals` of 1 or more while review is unavailable, so an admin can set a lost rule again where [review can't be enabled anymore](0087-review-storage.md#marker).
That branch is frozen until an admin lowers the number, and margit never does so itself.

## Alternatives

- A policy file in the Git tree lets a push change its own rules, and a broken file could block its own fix.
- Wildcards need a rule for overlaps, and requiring approvals on all of `refs/heads/` blocks the source branches of pull requests.
- A hash of the rules as the revision repeats when an earlier policy returns, so a delayed PUT could undo a newer change.
- A PUT that never writes equal rules can't renew the revision after a restore without setting a different policy first.

## Consequences

- The formats and the API change additively, and only repositories with a policy refuse older pods.
  Release N reads and enforces version 4, including `review`, and release N+1 is the first that can set a policy ([Spec 4](../spec/04-formats.md#62-release-compatibility-policy)).
  A repository with a policy can't go back to a release before N, and the restore steps give every restored repository one.
- A push runs one more git process per existing branch with a rule that it updates, at most 100, and sends no extra store request.
  The time on a long history is unmeasured.
- Each policy write costs a WAL entry and a manifest CAS, even with equal rules, and makes a push that loses to it fail instead of retry.
- Branches without a rule, including a new default branch, stay unprotected, and an admin can lift a rule, push and set it again.
- Rules for tags, the host baseline (#35), required checks (#40) and signatures (#37, #47) need their own decisions.
- Update the architecture, planned design, limitations, threat model, restore runbook and Specs 4, 5, 6, 8, 9 and 13 with the implementation.
- Test every row of both tables, a push that mixes refused and allowed branches, both hashes on every entry type, and policy writes that race a push, a merge and another PUT.
  Change A to B, lose the reply, set A again, retry and expect 409.
  Restore A, follow the restore steps with a lost PUT reply, deliver a delayed PUT of B before and after the admin's PUT, and expect A under a new revision before reopening.
  Repeat with no policy and empty rules, and with a restore to before review was enabled.
