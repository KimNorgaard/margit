# 0086. Approval attestations

- Status: proposed
- Date: 2026-12-23
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39), for [Forge API #50](https://github.com/KimNorgaard/margit/issues/50) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)

## Context

[ADR 0076](0076-pull-request-versions.md) requires approvals from people who neither opened a pull request nor introduced its commits.
It leaves withdrawal and the attribution of pushes to #39.
WAL entries name the pusher's subject but no account, and [ADR 0077](0077-storage-accounts.md) forbids inferring one later.
The [Gitea lessons](../prior-art.md#the-person-a-rule-judges) show how a stale approval or a wrongly identified person can satisfy a rule.
This ADR decides which approvals count.

## Decision

### Approval

- An approval is a WAL entry that storage writes for one registered pull request version.
  It binds the repository ID, pull request ID, version ID, full source and target refs, both tip OIDs and the merge base.
- The approval request carries all of these values as the reviewer saw them.
  Every diff response, including a plain patch, states the refs and OIDs of the comparison it shows, and the client sends those back.
  The forge passes them on unchanged and never fills them in from its database.
- Storage compares every value with its own registration and refuses the approval if one is missing or differs.
  The registration therefore includes the merge base, which storage checks against the registered tips.
- It records the reviewer's account ID, acting subject, token ID and the issue time of the credential.
  Storage takes all four from the authenticated request.
- The caller needs a human account that is active and `Write` on the repository.
  The forge credential, a review assignment, a team or a service account cannot approve.
- Storage refuses the approval if the version is stale or the caller isn't independent under the rules below.
- An approval without a registered version never counts as independent review.
  This ADR defines no such approval.

### Who introduced a commit

The proposed commits are those reachable from the registered source tip and not from the registered target tip.
A push introduces a commit when its updates make the commit reachable and no ref in the manifest that its winning CAS replaces reached it.
Storage determines this again for every CAS attempt, because a concurrent deletion can turn an already reachable commit into an introduced one.
Only the attempt that commits counts.
This covers pushes to any ref, at any time before the merge.
If a commit became unreachable and was pushed again, every such push counts.

| Commit introduced by | Effect |
|---|---|
| A push with a recorded human account | That account cannot approve |
| A push by a service account, workload or human without an account | Independent review is refused |
| A push recorded without an account ID, including all pushes before the rollout | Independent review is refused |
| Anything other than a push, or no record found | Independent review is refused |

- Storage resolves the account when it authenticates the push and signs it into the push's entry.
  It never fills in an account afterwards.
- Git author and committer names and emails are not evidence.
- To make refused commits reviewable, a person recreates them with new OIDs and pushes them.
  That person then counts as having introduced them.

### What counts at merge

Storage counts distinct accounts with a valid approval for the exact version being merged.
[Ref policy #36](https://github.com/KimNorgaard/margit/issues/36) sets how many are required.
The opener and every account that introduced a proposed commit never count.
Who presses merge changes nothing.
Approvals have no time limit.

| Event | Effect on an approval |
|---|---|
| Either ref moves or is deleted after the version is registered | The version is stale and the approval never counts again, even if both tips return to the registered OIDs |
| A new version, even with the same OIDs | Does not carry over |
| The reviewer or a repository admin withdraws it | Stops counting |
| The reviewer's account is suspended | Stops counting, also after reactivation |
| The repository is restored | Every version registered before the restore is stale, because the restore can undo a withdrawal or a ref movement |
| The reviewer changes handle or email, or the token expires or is revoked | Still counts |
| The reviewer loses write access | Still counts until withdrawn, because storage [cannot look up another person's access](0084-reviewer-search-and-assignment.md) |

- Storage decides whether a version is stale from the ref updates committed since its registration, because equal tips don't show that a ref never moved.
  A stale version accepts no approval or merge, and a new version needs new approvals.
- For suspension, apply the `not_before` rule of [ADR 0083](0083-account-suspension.md) to the recorded issue time.
  Use its verified directory copy, at most 10 seconds old, and check it on every merge attempt.
- A suspended opener or pusher stays excluded and does not block the merge.
- Refuse the merge if the directory is unavailable or lacks the account of the opener or of anyone who introduced a commit.
  An approval whose account is missing does not count.
- A later decision that links accounts must make linked accounts count as one person.

### After a restore

A restore to an older manifest can drop the push that introduced a commit.
Someone else can then push the same OID and hide the first introducer.

- After a restore, storage refuses independent approvals and merges that need them in that repository until it has verified that attribution is complete.
- Attribution is complete when storage has verified the committed entry of every sequence number that the restore dropped and recorded who introduced which commits.
  These introducers stay excluded like any others.
- Trusted evidence kept outside the restored data must show the last sequence number before the restore, because the remaining entries can't show that later ones are missing.
- For every dropped sequence number, that evidence must also identify the one entry whose manifest CAS won, by its key and SHA-384.
  Storage accepts only the entry that matches both.
- A valid signature and a matching state hash don't show that an entry committed.
  When two accounts race to push the same commit to the same ref, the loser can leave a signed entry with the same sequence number and state hash ([ADR 0052](0052-signed-state-hash.md#what-stays-undetected)).
  Storage never picks between such entries, even if only one is left.
- If an entry, an object or any of that evidence is missing, or the evidence is ambiguous or doesn't match, the refusal stays.
  No administrator can override it.
- A restarted pod accepts a restored manifest without noticing ([ADR 0052](0052-signed-state-hash.md#what-stays-undetected)).
  The storage ADR must therefore define a restore marker that restoring the repository or the bucket doesn't rewind.
  Storage refuses independent review while the marker is missing or doesn't match.

### Withdrawal, replay and races

- A reviewer withdraws their own approval of a version, and a repository admin can withdraw anyone's.
  Both need a human account, and the reviewer needs `Write`.
  A withdrawal is accepted when no approval exists and when the version is stale.
- A new approval names the latest withdrawal for that reviewer and version, or states that there is none.
  Storage refuses it if a newer withdrawal exists, so a delayed approval cannot undo one.
- Operation IDs follow ADR 0076.
  A replay returns the first outcome and changes nothing.
- Approvals, withdrawals and merges each commit through the repository's manifest CAS, so they have one order.
  A withdrawal that commits first counts against the merge.
  One that commits after the merge does not undo it.
- After a lost CAS, evaluate every rule again on the newer manifest or refuse.
  A failed operation leaves no approval.
  After an unknown outcome, look up the operation ID before reporting a result.
- Direct pushes keep the retry in [ADR 0043](0043-disjoint-cas-retry.md), with one addition.
  Each retry determines attribution again on the newer manifest before it signs the new entry, and returns `ErrConflict` if it can't.
  Direct pushes never depend on approvals, because refs that require independent review reject them.
  #36 must decide how a policy change affects that retry.

## Alternatives

- Taking the commit author as the introducer trusts text that the pusher chooses.
- Counting only the pusher of the source tip lets someone approve commits they pushed earlier or to another branch.
- Letting an administrator vouch for machine or unattributed commits adds an exception to ADR 0076.
- Restoring approvals on reactivation would revive any that an attacker made with the account.
- Accepting incomplete attribution after a restore lets an introducer approve their own commit.

## Consequences

- Pull requests that contain bot commits or commits pushed before the rollout cannot get independent review until a person recreates those commits.
- A restore that loses WAL entries for good ends independent review in that repository, unless a later ADR defines a way out.
  Update the [restore runbook](../recovery.md#restore-a-manifest) with the marker and the reconciliation.
- Any movement of a target branch makes every open version against it stale.
- Someone who writes a change and has another person push it is not detected.
- Revoking a leaked token does not void approvals made with it.
  Withdraw them or suspend the account.
- A compromised forge that receives a person's write token can approve as that person.
  Reviewer-signed approvals are [listed for later](../features.md#later).
- A merge that checked the directory just before a suspension can still commit, as in ADR 0083.
- This ADR changes no format or contract and breaks nothing.
  The separate storage ADR that ADR 0076 requires must be accepted before any writer.
  It defines registration, encoding, durable outcomes, the restore epoch and marker, reconciliation, lookup and rollout.
  Its lookup must find introducers, approvals and ref movements without walking the WAL during a push, approval or merge.
  Missing or incomplete lookup data means refusal.
- Update the architecture, threat model and specs with the implementation.
- Test each table row, and also:
    - Approve as the opener, through a second login of one account, and after pushing one commit to another branch.
    - Delete a branch and push its commits again as someone else, and expect both accounts to be excluded.
    - Change each ref, tip OID and merge base of a version in the forge database, approve from the diff it then shows, and expect a refusal.
      Omit each value from the request and expect the same.
    - Push a branch at a commit that another branch reaches while that branch is deleted, let the deletion win the CAS, and expect the retry to exclude the pusher.
      Race two pushes of one new commit to different branches, and expect only the pusher whose CAS wins first to be excluded.
    - Move the source tip away and back without registering a new version, then do the same with the target tip and with a deleted and recreated branch.
      Expect the old approval, a new approval and a merge of that version to be refused.
    - Register a new version with the same OIDs, and expect the old approval not to count.
    - Suspend and reactivate a reviewer, then merge with the old approval.
    - Race a withdrawal, a source push and a target push against a merge, including a merge that retries.
    - Deliver an approval after a later withdrawal, and replay an approval after its withdrawal with a lost reply.
    - Restore a manifest from before a withdrawal and from before a ref movement, and expect every older version to be stale.
    - Restore to before a push, push the same OID as someone else, and expect independent review to be refused on running and restarted pods.
      Reconcile, and expect both accounts to be excluded.
      Repeat with a dropped entry missing and with the last sequence number unknown, and expect the refusal to stay.
    - Race two accounts that push the same commit to the same ref, and keep the loser's signed entry, which has the same sequence number and state hash as the winner's.
      Restore to before the race and push the commit again from a third account.
      Reconcile with evidence that identifies the winning entry, and expect the winner and the third account to be excluded, but not the loser.
      Repeat with no evidence for that sequence number, with evidence that names both entries, and with only the losing entry left, and expect the refusal to stay.
    - Merge with the directory unavailable and with an introducer's account missing.
