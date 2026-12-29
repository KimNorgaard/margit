# Model of the commit protocol

`Margit.tla` is a TLA+ model of one repository: pushes, compaction, garbage collection and cache reads, with and without a bucket writer.
[ADR 0056](../docs/adr/0056-formal-model.md) lists what it contains, what it leaves out and the properties it checks.
It models the rules in [Spec 5](../docs/spec/05-wal.md) and [Spec 3, section 7](../docs/spec/03-bucket-layout.md#7-garbage-collection), not the Go code.
[Conformance](#conformance) checks the Go code against it.

The model has one value, `st`, for all the state that an entry signs.
The guard's check `e[5] = m.st` therefore stands for the comparisons of the state hash, the review hash and the ref policy hash, and of the absence of the last two ([Spec 5, section 2.1](../docs/spec/05-wal.md)).
Setting a ref policy commits like every other settings change.
The model has no separate value for the review state or the ref policy, and no configuration or broken variant exercises those checks on their own.
`TestGuardRead` and `TestGuardChecksRefPolicy` in `internal/wal` test them in the Go code.

## Running it

TLC, the model checker, needs Java 8 or later.
The recipe downloads TLC on the first run and checks its checksum.

```sh
just model             # every configuration and broken variant, about 9 minutes
just model commit read # only these configurations
```

## Files

- `Margit.tla` is the model.
- Each `.cfg` file is a configuration.
  It sets the bounds and names the properties to check.
- `broken.txt` lists variants that break one rule or bound.
  TLC has to find a violation of the named property in each, which shows that the property can fail.

- `conformance/` has the module that checks a recorded history, and its configuration.

## Conformance

`just conformance` runs pushes, compactions, GC, cache reads and pod restarts through the Go code against a real store with injected faults.
It uses `wal.Writer`, `wal.Guard`, `compact.Compactor`, `gc.GC` and `cache.Cache`.
It records every store request and asks TLC whether the model's transitions can produce that history.
It needs Java and the servers that `just up` starts, and CI runs it in the `e2e` job.

- `internal/wal/conformance_histories_e2e_test.go` has the histories, and `conformance_e2e_test.go` records them.
  The recorder fails on a request the model doesn't have.
- `conformance/MargitTrace.tla` maps each request to a step of the model.
  A request can take effect only after every request that ended before it started, and overlapping requests can take effect in any order.
- TLC also compares the refs, packs, entries, checkpoint and `seq` of every manifest, and the content of every checkpoint, with the model's.
  The test checks that the entry at that `seq` signs the manifest's state.
- A history has its own clock, and one tick is a third of GC's window.
  The recorder gives GC that clock, and puts the tick of each upload in the listings as `LastModified`.
- `TestConformanceRejects` alters one step of a recorded history at a time, and the model has to reject each result.
- A read that waited for the cache's lock may read the manifest again only if the cache still isn't current for it ([ADR 0123](../docs/adr/0123-queued-cache-reads.md)).
  The history "stale reads queue for the lock" covers this, and an altered copy with one more manifest read has to be rejected.
  `broken.txt` has no variant for it, because an extra reconcile violates no safety property.

The check has these limits:

- A bucket writer is not covered.
- GC's own clock and the store's are the same, and the store's real `LastModified` isn't used.
- The clock ticks only while no push, compaction or read runs, and GC runs one at a time.
- GC may leave an object that the model's GC deletes, such as an entry that is alone at its `seq`.
  The test checks the number of files that each run deletes.
- It doesn't require GC's second listing, because the model has no operator restores.
- Name claims, unnamed repositories and probe objects are left out, because the model has one repository, which has a name.
  So it checks that GC reads its clock before the manifest, and not that it does so before the claims.
- It has no history with a failed or lost reply to a GC request.
- A restart is a new guard, writer and cache in the same process, and only pushes die with it.
  A dead compaction or read is not covered.
- A compaction with nothing to do only reads the manifest.
  It is left out, because the model has no step for it.
- It has no history with a failed pack or entry upload, because the model has no step for one.
- It doesn't compare what an entry says about its push, such as its ref updates and pack, or the manifest's default branch.
- The model counts resends and retries but has none of the Go code's time limits.
  It rejects a correct push that stops early because of the 10-second retry window or the 60-second commit deadline, so the injected faults have to be short.
- The high-water `seq`, the accepted manifest, the state of the cache and the point where a client read its ref aren't recorded.
  TLC derives them from the model, so a wrong value shows only if it changes a request or a result.
- It doesn't require the checkpoint reads that lead a guard to the head entry.
- It accepts a request that skips the guard's check if another request on the pod checked the same version.
- A passing history shows that this run matches the model, not that every run does.

`just conformance` keeps every history in `histories/`, and CI uploads that directory when the check fails.
The failure message names the directory of the rejected history.
`History.tla` in it is the history, and TLC runs on `MargitTrace.tla` next to it.

## Changing it

- A new rule needs a property that fails without it, and a line in `broken.txt` that shows so.
- When TLC reports a violation, it prints the steps that lead to it.
  Check them against the spec and the code first, because the model can be wrong too.
- More pushes, pods or retries multiply the states.
  Keep `just model` under 30 minutes in CI.

## Browser session collection

[Sessions.tla](sessions/Sessions.tla) models a single session, concurrent logouts and collection of its record and marker ([ADR 0075](../docs/adr/0075-browser-sessions.md)).
The model checks that a confirmed logout stays effective until every pod considers the session expired, and that GC leaves the record while a marker remains.
It assumes a bounded clock difference and a bounded delay between checking the session and writing its marker.
It excludes bucket restores, operator deletion and token revocation.
Run `just model sessions/expiry sessions/skew` for the two configurations, or `just model` to include the variants that must fail.

## Review node collection

[Review.tla](review/Review.tla) models garbage collection of the nodes of one review index ([ADR 0094](../docs/adr/0094-review-node-retention.md)).
Commits change the tree, enable review or fail and leave their nodes behind, while GC records observations and deletes nodes.

The model checks three properties:

- `LiveExists` says that every node the manifest names exists.
- `BackupKept` says that a backup that ends at most `B` ticks after it copied the manifest finds every node that manifest names.
- `UploadKept` says that GC deletes no node until more than `R - S` ticks after its upload, which is the retention less the clock skew.
  It covers the nodes of an enable that never commits, which the other two don't.

| Configuration | Bounds |
|---|---|
| `review/nodes` | 2 commits, repeated GC runs, 6 ticks |
| `review/two-gcs` | 1 commit, 2 GC runs at once, 5 ticks |
| `review/enable` | An enable and a push with 1 retry each, repeated GC runs, 6 ticks |

Retention is 3 ticks, a backup takes 2, and the commit bound, the delivery delay and the clock skew are 1 each.
These margins are tight.
One tick less retention, or one more of any other, violates a property, and `broken.txt` has a variant for each.

The Go GC can write observations and delete both nodes and used observations ([Spec 3, section 7.2](../docs/spec/03-bucket-layout.md#72-unreferenced-review-nodes) and the two sections after it), and `serve` turns that on for the repositories in its marker file.
No release can enable review yet, so only the deletes of an abandoned enable can happen there.
`just conformance` covers neither the observations nor these deletes.

The model allows more than the ADR does, which needs fewer states.
A pass may use any observation from before the cutoff, skip any node and end at any point, and it overlaps the observation of its own run.
So the model covers a crash and a failed batch, but doesn't show that a pass reaches every node.

It leaves out:

- The shape of the tree, which here is a root and one leaf, and damaged nodes.
- Bucket restores, restored nodes, `restored-` markers and gaps in `through_seq`.
  It therefore has no second listing, which only protects a node that an operator put back.
- A manifest that a bucket writer replaced, and the check of the signed head entry that refuses it.
- Unnamed repositories.

`LiveExists` and `BackupKept` also hold without the check against the current tree, because a node outside the observed tree that is old enough can't become live again.
The ADR keeps that check as a second safeguard, and no variant covers it.

Run `just model review/nodes review/two-gcs review/enable` for the three configurations.

## Merges and cancellations

[Review.tla](review/Review.tla) also models the race of one merge with its cancellation ([ADR 0087](../docs/adr/0087-review-storage.md#operations), [Spec 5, section 3.6](../docs/spec/05-wal.md#36-merge-cancellations)).
Every request has the same operation ID and binding, and a retry by the forge is another request.
A request reads the manifest, looks for a receipt, checks the branches of a merge and sends one CAS, and starts over on a newer manifest if the CAS lost.
It can end without an answer at any point after its first read, and the store can still apply its CAS after that.
Pushes move the source, the target or another branch, also away and back.

The model checks six properties:

- `OneOutcome` says that the merge commits or is cancelled, at most once.
- `ReceiptMatches` says that the receipt is that of the committed entry.
- `AnswerKept` says that every receipt that the forge got names the committed entry, by outcome, request and attempt, so all requests get the same one, and that no merge commits after a cancelled receipt.
- `RefusalKept` says that a merge refused because a branch moved has not committed and never will.
- `MergeCurrent` says that a merge commits only if neither branch has moved since the version was registered.
- `RefsAtomic` says that the CAS that commits a merge moves the target to the reviewed head and leaves the source, and that the one that commits a cancellation leaves both.

| Configuration | Bounds |
|---|---|
| `review/merge` | 2 merge requests, 1 cancellation and 2 pushes, with 1 retry each on a newer manifest |
| `review/cancel` | 1 merge request, 2 cancellations and 1 push, with 1 retry each on a newer manifest |

`review/cancel` covers a cancellation that the forge sends again after a lost reply.
`broken.txt` has a variant for each rule, and two that show that a merge and a cancellation can commit.
Three variants can fail only through the race they are for:

- `tipsOnly` needs two pushes that move a branch away and back, because a push never moves a branch to where it already is.
- `noAnswerEnds` needs the CAS of the only merge request to land after that request ended.
- `noCancelReplay` needs a second cancellation after the first one committed.

Run `just model review/merge review/cancel` for the two configurations.

[Spec 5](../docs/spec/05-wal.md), sections 3.6 and 3.7, describes the cancellation and merge commits.
`just conformance` covers neither requests nor receipts, so nothing compares the Go code with this part.

It leaves out:

- GC and compaction during a merge, and the review nodes that a receipt changes.
- Account suspension, which a merge also has to check on each attempt.
  [Required checks](#required-checks) and [approvals](#approvals-and-the-ref-policy) have configurations of their own.
- Reuse of an operation ID with another binding, and other operations.
  Another merge into the target counts as a push that moves it.
- Markers, restores, a gap in `through_seq` and credentials.
- The size cap as a rule.
  A refusal for size is a request that ends without an answer.
- The forge's own state.
  The model doesn't show that a pending merge ever gets a receipt.

## Required checks

[Review.tla](review/Review.tla) also models a merge into a branch that requires one check ([ADR 0098](../docs/adr/0098-required-status-checks.md), [Spec 5, section 3.9](../docs/spec/05-wal.md#39-check-reports)).
At the start, an older CI run has reported pending for the reviewed head.
Its success is delayed, and a newer run reads the current result and reports pending.
The head also has a success from another reporter, and another commit has one from the required reporter.

A report reads the manifest, compares its ID and `after` with the current result and sends one CAS, and starts over on a newer manifest if the CAS lost.
A merge reads the required result from the manifest that its CAS replaces, after it has looked for a receipt.
Merges and reports can end without an answer, and the store can still apply their CASes after that.

The model checks five more properties here:

- `MergeChecked` says that a merge commits only on a manifest in which the reviewed head has a success from the required reporter.
- `NewerRunKept` says that the older run's success is never the current result once the newer run's pending has committed.
- `ReportOrdered` says that a report commits only on a manifest whose current result is the one that its `after` names.
- `ReportKept` says that every `seq` that a reporter got is that of a committed report with the ID it sent.
- `ReplayAnswered` says that no merge is refused once it has a receipt, and no report while it is the current result.

| Configuration | Bounds |
|---|---|
| `review/checks` | 2 merge requests, 2 requests for the older run's success and 1 for the newer run's pending, with 1 retry each on a newer manifest |

`broken.txt` has a variant for each rule, and one that shows that a merge can commit after a success:

- `anyCommit` and `anyReporter` accept the success of another commit or another reporter.
- `noCheckRecheck` repeats every check but the required one after a lost CAS, so a merge commits over the pending that won.
- `noAfter` lets the delayed success replace the newer pending.
- `stalePending` lets the pending replace a success that committed after the newer run read the current result.
  `NewerRunKept` allows that, and `ReportOrdered` doesn't.
- `ownReport` answers a repeated report with an entry that never committed.
- `currentReport` answers a report that finds its own entry after a lost reply with the current result, which can be that of a newer run.
- `noReportReplay` refuses a repeated report that is the current result.
- `checkFirst` looks at the required check before the receipt, so a pending that commits after the merge refuses the merge's retry.

Run `just model review/checks` for the configuration.

Two abstractions keep it small:

- An entry stands for its `seq`, because each `seq` has one entry.
- A merge without a success ends as `unchecked`.
  Unlike a refusal because a branch moved, this isn't final, because a later request can find a success.

It leaves out:

- Pushes, cancellations, GC and compaction during a report.
- Policy changes, more than one required check, and the states failure, error and skipped, which block a merge as pending does.
- A result from the newer run after its pending, and a second request for that pending.
- Reuse of a report ID with other values, the limit of 100 optional results and the manifest size cap.
  A pending that is refused for its size leaves an earlier success current ([ADR 0119](../docs/adr/0119-check-and-policy-manifest-cap.md#earlier-success)), and the model doesn't show that.
- Credentials, a leaked reporter token, markers and restores.

`just conformance` covers no reports, so nothing compares the Go code with this part.

## Approvals and the ref policy

[Review.tla](review/Review.tla) also models a merge into a branch that requires approvals ([ADR 0086](../docs/adr/0086-approval-attestations.md#withdrawal-replay-and-races), [ADR 0093](../docs/adr/0093-ref-policy.md#check), [Spec 5, sections 3.5 and 3.7](../docs/spec/05-wal.md#35-approvals-and-withdrawals)).
At the start, the branch requires one approval and has none.
Two reviewers can approve, anyone's approval can be withdrawn, and an admin can change the required number between 1 and 2.

An approval names the reviewer's latest withdrawal, which the reviewer read at any earlier time.
Approvals, withdrawals and merges read the manifest, decide and send one CAS, and start over on a newer manifest if the CAS lost.
A policy write has one attempt, because it ends in a conflict if its CAS loses.
A merge counts the approvals and reads the required number from the manifest that its CAS replaces, after it has looked for a receipt.
All but the policy write can end without an answer, and the store can apply any CAS after its request ended.

The model checks two more properties here, and `ReplayAnswered` also covers a merge with too few approvals:

- `MergeApproved` says that a merge commits only on a manifest that has as many approvals that count as its own policy requires.
- `ApprovalOrdered` says that an approval commits only on a manifest in which the version isn't stale and the reviewer's latest withdrawal is the one that the approval names.

| Configuration | Bounds |
|---|---|
| `review/approvals` | 2 merge requests, 2 approvals and 1 withdrawal, with 1 retry each on a newer manifest |
| `review/policy` | 1 merge request, 2 approvals and 1 withdrawal, with 1 retry each on a newer manifest, and 2 policy writes |
| `review/withdrawals` | 1 reviewer, 1 approval and 2 withdrawals, with 1 retry each on a newer manifest |

`review/policy` has no second merge request, so it leaves out `ReplayAnswered`.
`review/withdrawals` has no merge and checks only `ApprovalOrdered`.
In it, an approval can name the first withdrawal and arrive after the second, which the other two can't show with 1 withdrawal.
TLC visits only one order of the reviewers and of the merges, approvals and policy writes, because those of one kind are interchangeable.

`broken.txt` has a variant for each rule, and two that show that a merge can commit after an approval:

- `withdrawnCounts` counts an approval that was withdrawn.
- `samePolicy` keeps the answer after a lost CAS if the policy has the same revision, as a push may, so a merge commits over the withdrawal that won.
- `oldPolicy` counts the approvals again after a lost CAS, but against the number that the merge read first, so a merge commits over the policy write that won.
- `anyWithdrawal` ignores the withdrawal that an approval names, so a delayed approval undoes a newer one.
- `olderWithdrawal` accepts an approval that names any withdrawal, also one that isn't the latest.
- `noDecisionRecheck` checks an approval only on its first attempt.
- `staleApproval` accepts an approval after the merge moved the target.
- `checkFirst` counts before it looks for the receipt, so a withdrawal that commits after the merge refuses the merge's retry.

Run `just model review/approvals review/policy review/withdrawals` for the three configurations.

It leaves out:

- Who may approve, withdraw or set the policy, and which reviewers are independent.
- Account suspension and the directory, which can change without a new manifest.
- Pushes, cancellations and required checks during a decision, GC and compaction.
- A required number of 0 or more than 2, and rules for other branches.
- A merge or a second reviewer together with 2 withdrawals, and more than 2 withdrawals.
- The revision that a policy write expects, and its answer.
- Another request with the operation ID of an approval or a withdrawal, and the receipts of both.
- The limit of 100 approvals, the manifest size cap, markers and restores.

`just conformance` covers none of these requests, so nothing compares the Go code with this part.

## Restores

[Review.tla](review/Review.tla) also models what a restore does to review ([ADR 0087](../docs/adr/0087-review-storage.md#restore), [Spec 4, section 3.5.6](../docs/spec/04-formats.md#356-changing-records)).
This part has a manifest of its own, with a `seq`, a marker and `through_seq`.
At the start, review was never enabled and the pods hold an `initial-` marker.
An operator runs `review enable`, and pushes, a settings change and operations commit around two restores.

An operation stands for a registration, an approval, a withdrawal, a merge, a cancellation or a check report, because all of them check the marker and `through_seq` in the same way.
Each one names the `initial-` marker, so one that no pod has read before a restore is a delayed request after it.

A restore is one step, because no pod runs during it.
It assumes that the operator follows ADR 0087:

- Every pod has stopped, and no CAS that was sent before can still land.
- Every pod starts again with a new `restored-` marker.
- The manifest is one that was committed earlier, unedited.
  In an enabled repository, the current one also stands for a restore of only the forge database.

After a restore, somebody can put the `initial-` marker back, which the ADR forbids.
Some pods then hold one marker and some the other.

The model checks four properties:

- `RestoreEndsReview` says that no enable or operation commits after a restore, and that no other commit changes the marker or `through_seq`, until the `initial-` marker is put back.
- `NoLateOperation` says that no operation whose CAS was sent before a restore commits after it.
- `GapKept` says the same of every commit on a manifest whose `through_seq` differs from its `seq`, whatever marker the pod holds.
  A gap therefore stays through every later write, also after the `initial-` marker is back.
- `WritesAccepted` says that no push or settings change is refused because of a `restored-` marker or a gap.

| Configuration | Bounds |
|---|---|
| `review/restore` | 1 enable, 2 pushes, 1 settings change and 2 operations, with 1 retry each on a newer manifest except for the enable, and 2 restores |
| `review/restore-enable` | 2 enables, 1 push and 1 operation, with 1 retry each on a newer manifest except for the enables, and 2 restores |

`review/restore-enable` is separate to keep `review/restore` small.
Only it can enable review, restore a manifest from before that and enable review again.

`broken.txt` has a variant for each rule:

- `enableRestored` lets `review enable` use a `restored-` marker.
- `noPodMarker` compares the marker of an operation only with the manifest, so a delayed one commits after a restore.
- `restoredRaises` lets a push or a settings change raise `through_seq` under a `restored-` marker.
- `sameMarker` restores without a new marker.
- `noDrain` restores only the database of an enabled repository while the CAS of an operation is under way, and the CAS commits despite the new marker.
  It has to violate `NoLateOperation`, because a late `review enable` alone would violate `RestoreEndsReview`.
- `pushClosesGap`, `settingClosesGap` and `operationSkipsGap` each ignore the gap for one kind of commit.
  They can fail only after the `initial-` marker is back.
- `restoredStopsWrites` refuses pushes and settings changes under a `restored-` marker.

Four more lines in `broken.txt` break no rule.
Two show that a push and a settings change commit after a restore.
The other two show what the gap doesn't prevent.
If a restored manifest already has review enabled and the `initial-` marker comes back before the first commit after the restore, the index can have no gap, and operations commit again (`StaysClosed`).
An operation after a `review enable` that follows the restore doesn't count here.
A manifest from before `review enable` has no `through_seq` and never gets a gap, so after a rollback to it, review can be enabled a second time (`StaysDisabled`).
Only the operator prevents both, by never putting an earlier marker back and by not passing `-confirm-never-restored` for a restored repository.

Run `just model review/restore review/restore-enable` for the two configurations.

It leaves out:

- What an operation decides or writes, the index and its nodes, and reads.
  The other configurations check decisions, and none of them has a restore.
- Receipts, and a repeated operation that finds one.
- Whether a provider can confirm the drain, and a restore without these steps, which is unsupported.
- A pod with no marker or another `initial-` marker.
  It refuses pushes and settings changes too while the index has no gap.
- The value of each `restored-` marker, so the model doesn't show that every restore needs a new one.
- The high-water `seq` and signed entries of the guard, compaction and GC.
- The ref policy that a restore brings back, whose rules can still refuse a push, and the order in which storage is closed and opened.

`just conformance` covers no restores, so nothing compares the Go code with this part.
