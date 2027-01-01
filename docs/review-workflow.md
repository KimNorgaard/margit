# Review workflow checklist

This checklist tracks the work that is left until margit can protect a branch, assign reviewers, review a pull request in the browser and merge it.
It adds no decisions.
Each item restates what an accepted ADR, a spec or [features.md](features.md) already requires, and those documents win where they differ.
Checked items were verified against `main` at `b05409e` (2026-12-25), unless their evidence names a later pull request or revision.

## State

- Pull requests can be opened, listed, read, refreshed, described, closed and commented on through the Forge API, which also lists their versions.
  The browser shows them and their earlier versions, can post comments and replies, and can close them and edit their descriptions.
  It also has forms to open and refresh them, but only with registration, so they work only in a repository with review enabled.
- A ref policy protects exact branches of a repository once an admin sets it (P3).
  Storage has routes that register a pull request and its versions and read a registration, for a forge with its client credential.
  They take the person's access token, or their browser session to register.
  `margit-forge` calls them only if it has `-forge-credential-file`, with the access token for the Forge API and the session for its forms.
  Two more routes approve a version and withdraw an approval, with the person's access token only.
  A route for merges takes the person's token and the forge's client credential, and one that cancels a merge takes the client credential alone.
  They all work only in a repository with review enabled, which only a build of `main` can do before release N+1 (R5).
- The Forge API has a merge route, which `margit-forge` serves only with `-api-merges`.
  The flag is off by default and needs `-recover-merges`, with which every forge pod settles pending merges.
  It must stay off until every storage pod enforces required checks, which `v0.1.0-rc.2` is the first release to do (R8), and it can merge only in a repository with review enabled.
- The forge can reserve a merge from the browser with `-browser-merge`.
  Storage has its own `-browser-merge` to issue tickets and confirm merges (B6).
  Both flags default to off.
  Production browser rollout (R6) still needs the release (R5) and browser merge verification (B14).
- Storage can serve a page on which a person approves a version in the browser, and the forge can link to it.
  Each has its own flag, `-review-forge-url` and `-storage-public-url`, and both are off by default.
  They need review enabled too.
  The maintainer accepted the browser approval report (B13, [#1427]).
  Its additional test is unavailable in this repository.
- The code that maintains the review index and the GC of its nodes are merged, and production code reads and writes manifests with review state.
  `margit-store review enable` turns review on for one repository, and no release has the command before R5.
  `serve` turns on that GC for repositories in its marker file.
- Pushes check the ref policy, and production code reads and writes manifests with a policy, also one with required checks.
  The policy routes (P3) set one, also with required checks (C5).
  The release that ships them is N+1, and R5 lists what it needs.
- Storage can load forge clients and verify their credential.
  Only the routes for registrations, moved versions, automatic versions, merges, merge cancellations, merge tickets and merge receipts accept it.
- Writers can list themselves as reviewers, search the listings, and assign, read and remove reviewers through the Forge API.
  In the browser they can do the same.
- The Forge API refuses to open, refresh, comment, close, merge, edit a description, or assign or remove a reviewer without the intent value of ADR [0099], and to list or withdraw a reviewer without the consent value of ADR [0097], so a write from before a restore changes nothing once the operator has replaced the CSRF key.
- The [CLI](#review-tooling) can request a merge through the same optional API route.
  The rollout requirements above still apply.
- Required checks follow ADR [0098].
  Direct pushes to a branch with required checks are refused, and a merge into it looks up their results.
  An admin can set a rule with checks (C5).
  A service account with the scope `check` reports results through the Storage API, and anyone signed in with `Read` lists them, in a repository with review enabled (C2).
  A branch with required checks therefore moves only in a repository with review enabled.
  Gitea commit statuses ([#41], ADR [0131]) are for display only and never satisfy a required check.

## How to update

- The status of a feature stays in the [margit project](../CONTRIBUTING.md#scope).
  This file tracks only the steps inside the features.
- A pull request names the item it works on, such as `S7`, next to its `Part of #N`.
- The pull request that meets the last criterion of an item checks the box and replaces "Done when" with "Evidence", in the same change.
  Evidence names the pull requests and the tests that fail when the item breaks.
  A merged part of an item leaves the box open.
- It also updates [State](#state) and [Next steps](#next-steps) if they changed.
- An item can start when every item it needs is checked and it has no "Blocked" line.
  Where "Needs" names only a part of an item, that part has to be merged, and the item itself can still be open.
- A "Blocked" line names the open decision, pull request or release that stops the work, and links the rule that requires it.
  Work that nobody has started isn't blocked.
  Remove the line in the change that resolves it.
- IDs are never renumbered or reused, and an item keeps its ID when it moves to another section.
  New work gets the next number in its group and links the ADR, spec or issue that requires it.
- If a checked item turns out to be wrong, uncheck it and link the issue.

## Next steps

These items can proceed at the same time.

| Lane | Next | Then | Overlaps with |
|---|---|---|---|
| Release | R5 and R7 together | R6 after browser verification | B14 |
| Browser merge verification | B14 | R6 after R5 and B14 | R5 and R7 |

Releases N (R1) and M (R8) are both `v0.1.0-rc.2`.
The release after it is the first that may turn on review, set a policy or accept checks, and R5 and R7 list what it needs.

## Foundations

- [x] **F1. Checked accounts.** Authentication returns the active human account of a caller, and WAL entries sign it.
  [#715], [#717], [#718], ADRs [0077], [0081], [0083] and [0088].
    - Evidence: PRs 768, 803, 804, 827 and 828.
      `TestAuthenticateAccount`, `TestCaller`, `TestServeAccountsCredentials`, `TestServeAccountsSuspension` and `TestPushRetry`.
- [x] **F2. Forge database.** Explicit migrations up to schema version 16 hold profiles, pull requests with descriptions, versions, comments with optional positions, reviewer listings and assignments, registrations, merge operations, automatic version requests, and idempotency keys with approval operation IDs.
  [#719], [#720], [#721], ADRs [0078], [0082] and [0084].
    - Evidence: PRs 767, 806, 819, 830, 864, 906, 908 and 921.
      `TestBootstrap`, `TestConcurrentMigrators`, `TestPullRequestConstraints`, `TestReplyConstraints`, `TestUpgradeKeepsReplies`, `TestCommentPositionConstraints`, `TestUpgradeKeepsPositions`, `TestApprovalKeyConstraints`, `TestListingConstraints`, `TestAssignmentConstraints`, `TestListingKeyConstraints`, `TestAssignmentKeyConstraints`, `TestUpgradeKeepsMerges`, `TestUpgradeKeepsAutomaticRequests`, `TestAutomaticRequestConstraints` and `TestAutomaticVersions` in `internal/forge/collabdb`.
- [x] **F3. Forge API without registration.** Open, list, read, diff, refresh, close, comment on a version or [a line](spec/14-forge-api.md#66-comments) and reply, with idempotent retries.
  [#50], [#51], ADR [0076].
    - Evidence: PRs 809, 818, 821, 831, 832, 859 and 870.
      `TestHandlerOpenAndGet`, `TestHandlerDiff`, `TestConcurrentRefreshAndClose`, `TestOpenLostReply`, `TestHandlerReply` and `TestHandlerLineComment` in `internal/forge/pulls`.
- [x] **F4. Browser pages.** A signed-in user can list pull requests, read the conversation and open the changes of one version.
  [#51], [#53], ADRs [0074] and [0076].
    - Evidence: PRs 855 and 860.
      `TestPullPages`, `TestPullRefreshed`, `TestChangesReads` and `TestServePullPages`.
- [x] **F5. Browser comments.** Comment and reply forms check write access with the session, which still has only read tokens.
  [#51], [#53], ADR [0090].
    - Evidence: PRs 862, 863, 866, 867, 869 and 873.
      `TestSessionWriteAccess`, `TestCommentRetry`, `TestCommentOrigin`, `TestReplyRetry` and `TestServeComment`.

## First working workflow

Production code can enable review since S9 and set a policy since P3.
Items from before S9 or P3 test with fixtures that write the review state or the policy directly.

### Review storage

All items belong to [#39] and [#51].
S1 to S5 and S7 were merged while production code refused version 3 manifests, so their tests use fixtures and not a repository with review enabled.

- [x] **S1. Index library.** Encode, validate, look up, walk and update the review B-tree.
  ADR [0089].
    - Evidence: PRs 835, 836, 837, 874, 879, 880 and 890.
      `TestLookup`, `TestWalk`, `TestUpdateSharedPaths`, `TestPackLevelLimit`, `TestRecordedCommitsBoundaries` and `FuzzDecodeNode` in `internal/reviewindex`.
- [x] **S2. Signed root.** One comparison of the review state with the signed head entry serves the guard and `verify`.
  ADR [0089].
    - Evidence: PRs 833, 846 and 885.
      `TestReviewHash`, `TestCheckReviewHashSubstitutedRoot`, `TestAttemptSignsReview` and `TestGuardRead`.
- [x] **S3. Push attribution.** Each commit attempt finds the introduced commits again, attributes them and uploads the new nodes before the entry.
  ADRs [0086], [0087] and [0089].
    - Evidence: PRs 881, 882, 886, 887, 888, 891, 892, 894 and 896.
      `TestAttemptAttributesRetry`, `TestIntroducedAfterConcurrentDeletion`, `TestIntroducedLimit`, `TestPublishNodesOrder` and `TestSettingsAdvanceReview`.
- [x] **S4. Marker file.** `serve -review-markers-file` gives every writer on the pod the operator's markers.
  ADR [0087].
    - Evidence: PRs 896 and 897.
      `TestParseReviewMarkersRefused`, `TestReviewMarkersCapacity` and `TestWithReviewMarkers`.
- [x] **S5. Index check in verify.** `verify` walks the index after it has matched the signed head entry.
  ADRs [0087] and [0089].
    - Evidence: PR 899.
      `TestVerifyReviewIndex`, `TestVerifyReviewUnsigned` and `TestVerifyReviewNode`.
- [x] **S6. Observation format.** Encode and authenticate `ReviewObservation`.
  ADR [0094].
    - Evidence: PR 902.
      `TestObservationFormat`, `TestOpenObservationRefused`, `TestObservationExpected`, `TestObservationConfiguredMarker` and `FuzzOpenObservation` in `internal/authn/token`.
- [x] **S7. GC of review nodes.** Write daily observations and delete only the nodes that ADR 0094 allows.
  ADRs [0089] and [0094].
    - Evidence: PRs 905, 916, 918, 929, 935, 939, 941 and 943.
        - Observations: `TestObservationDaily`, `TestObservationNotUsable`, `TestObservationInvalidIgnored` and `TestObservationsRetired` in `internal/gc`, and `TestOpenObservationRefused` in `internal/authn/token`.
        - Deletion: `TestReviewNodesUnreferenced`, `TestReviewNodesInvalidObservation`, `TestReviewNodesFails`, `TestReviewNodesBackup`, `TestReviewNodesLateCommit`, `TestReviewNodesPushesAndRestarts` and `TestReviewNodesConcurrent` in `internal/gc`.
        - Abandoned enables: `TestAbandonedEnable`, `TestAbandonedEnableKept`, `TestAbandonedEnableSigned` and `TestAbandonedEnableCommits` in `internal/gc`.
        - An unnamed repository keeps `review/` and `review-observations/`: `TestReviewObjectsKept` in `internal/gc`.
        - `verify` reports a node that is missing during its walk, even if a commit has replaced it: `TestVerifyReviewNode` in `internal/transport/storageapi`.
        - Crashes and races: the `review gc before observation`, `review gc after observation`, `review gc review`, `review gc retire` and `gc abandoned` cases of `TestCrash` in `cmd/margit-store`, and `TestLinearizableCompact` in `internal/wal`.
        - Formal model: `just model review/nodes review/two-gcs review/enable`.

      R4 has the rehearsed restore of a single node.
- [x] **S8. Version 3 in production.** Every reader, push, settings change, compaction and GC run handles a manifest with review state.
  ADRs [0087], [0089] and [0094].
    - Evidence: PRs 961, 963, 964, 965, 966, 967 and 968.
      The tests use fixtures for the review state, because nothing can enable review before S9.
        - Version: `TestReviewRoundTrip` in `internal/manifest` keeps version 3 on a rewrite.
          `TestGuardRefusesDowngrade` in `internal/wal` refuses a manifest that was rewritten to version 1 or 2 without its review state.
        - Commits: `TestReviewRecordsPush` and `TestReintroducedLimit` in `internal/usecases/push`, and `TestSettingsAdvanceReview` and `TestPushReadBackSnapshot` in `internal/wal`.
          The last one loses a push's CAS reply and commits a second push before the read-back.
        - Compaction: `TestCompactKeepsReview` in `internal/compact` loses the CAS reply or the race to a push, with a complete index and with a gap.
          `TestApplyKeepsReview` applies a plan to a newer manifest, also with both, without storing it.
        - Races: `TestLinearizableCompact` in `internal/wal` runs eight writers with compaction and GC on a stored index, and `TestLinearizableCompactS3` does so against a real store.
          The check takes the outcome of a push that lost its reply from the signed log, and `TestCheckManyUnknown` covers it on a history that otherwise times out.
          Every acknowledged push must be in the log and no failed or conflicting one, which `TestCheckOutcomes` covers for a commit after the last read.
        - Verify: `TestVerifyStoredReview` in `internal/transport/storageapi`.
        - Maintenance of `serve`: `TestMaintainerReviewNodes` in `cmd/margit-store` writes an observation, deletes the replaced nodes and keeps the live one, against the fake store.
          `TestMaintainerAbandonedEnable` and `TestReviewObservationsKeys` cover its markers and token keys.
        - Crashes, against a real store: the `review push`, `review settings`, `review compact`, `review gc before observation`, `review gc after observation`, `review gc review` and `review gc retire` cases of `TestCrash` in `cmd/margit-store`.
          They kill a pod, a compaction or a GC run around its writes, and check that the manifest still has version 3 and an index that matches the log.
          Then they start a pod on the same bucket and push to it.
          The exception is `review gc review restore undrained`, which restores a node while its delete is held, lets the GC run finish and checks that the node is gone.
        - Lost replies, against a real store: the `lost` cases of the same test, for each upload of a push, a settings change and a compaction, and for the manifest CAS of a push and a settings change.
          The process that lost the reply may not send an object under `repos/` twice or delete one there.
          The tests don't check for deletes by other processes.
          The `review compact read-back` case kills a compaction that lost its CAS reply.
        - Gap after a restore: `TestReviewGapStays` in `internal/compact`, and `TestRestoreGapS3` in `internal/wal` against a real store.
          The first commit after the restore is a push, a default branch change or a visibility change, and loses its CAS reply.
          A writer with the old marker, compactions and later commits of each type then leave the gap open.
          `TestRestoreGapS3` restores a manifest from before or after enabling, or the bucket.
          A manifest from before enabling has no `review` and so no gap, and the test checks that `review` stays absent.

      `just e2e` runs `TestCrash` in `cmd/margit-store` and `TestRestoreGapS3`.
      R3 owns the other failure tests of these ADRs, and R4 the rehearsed restore.
- [x] **S9. Enable command.** `margit-store review enable` commits `EnableReview` with an `initial-` marker and a ref record for every live ref.
  ADRs [0087], [0089] and [0094].
    - Evidence: PR 1232, with tests against the fake store, and PR 1289, with tests against a real store.
        - Refusals: `TestReviewEnableRefused` and `TestReviewEnableUsage` in `cmd/margit-store` cover a `restored-` marker, accounts that are off and a missing `-confirm-never-restored`, and expect no write to the repository.
          `TestReviewEnable` covers a repository that already has `review`, and `TestWriterEnableReviewRefused` in `internal/wal` the marker and `review` below the command.
        - Commit: `TestWriterEnableReview`, `TestWriterEnableReviewNoRefs`, `TestWriterEnableReviewLostReply` and `TestWriterEnableReviewRace` in `internal/wal`, `TestCreate` in `internal/reviewindex`, and `TestReviewEnableUnknownOutcome` in `cmd/margit-store`.
          `TestWriterEnableReviewCrash` in `internal/wal` stops the writer before and after each write.
          `TestWriterEnableReviewLinearizable` runs two enables and three pushers at once, with lost replies and late requests, and checks the history and the index.
        - ADR 0094, with the command and the GC of a pod: `TestReviewEnableAbandoned` and `TestReviewEnableCommitsDuringGC` in `cmd/margit-store`.
        - Crashes and lost replies, against a real store: the `policy enable` cases of `TestCrash` in `cmd/margit-store`, and `review enable lost manifest reply` for a repository without a policy.
          They kill the command before and after each kind of write, lose the store's reply to one, or interrupt the command while it can't learn the outcome of its CAS.
          Then they run it again, and check that review is enabled once, with a complete index that names no node of an abandoned run.

      `just e2e` runs `TestCrash` in `cmd/margit-store`.
- [x] **S10. Review messages.** Add entry bodies 20 to 25, `Push.merge`, the record values, `MergeBinding` and `ReviewOperation`.
  ADRs [0087], [0089], [0100](adr/0100-review-request-digest.md) and [0101](adr/0101-forge-cancellation-actor.md).
    - Evidence: PRs 924, 937, 944, 946, 955, 957, 959 and 980.
        - Size limits: `TestMergeBindingLimits` and `TestOperationLimits` in `internal/reviewindex`, and `TestMergeBindingSize` in `internal/wal`.
        - Decoders: `FuzzDecodeRegistration`, `FuzzDecodeReviewDecision`, `FuzzDecodeMergeBinding` and `FuzzDecodeOperation` in `internal/reviewindex`, and `FuzzDecode` in `internal/wal`.
        - Entries: `TestMergeRefused` and `TestForgeActorReserved` in `internal/wal`.
        - WAL read: `TestWALEnableReview`, `TestWALRegister` and `TestWALMerge` in `internal/transport/storageapi`.
        - `verify`: `TestReplayUndo`, `TestVerifyRegisterCorrupt` and `TestVerifyReviewWithoutCreation` in `internal/transport/storageapi`.
        - Request digest of [Spec 13](spec/13-storage-api.md#17-review-request-digest): `TestVectors` in `pkg/api/reviewdigest`.

      The routes of S12 write `RegisterPullRequest` and `RegisterVersion` entries with their pull request and version records.
      Those of S13 write `Approve` and `Withdraw` entries with their records, receipts and request digests.
      The S14 routes write `Push.merge` and `CancelMerge` for repositories with review enabled.
- [x] **S11. Forge client credential.** `serve -forge-clients-file` and the `Margit-Forge-Client` header, with two digests per client during rotation.
  ADR [0087].
    - Evidence: PR 922.
      `TestAuthenticate`, `TestRotation`, `TestNotAnAccessToken` and `TestParseRefused` in `internal/authn/forgeclient`, and `TestForgeClientsFlag` and `TestForgeClientSecretReused` in `cmd/margit-store`.
      The first route that accepts it is the one of S12 that reads a registration.
- [x] **S12. Registration.** Register a pull request, register a version and get a registration.
  ADRs [0076] and [0087].
    - Evidence: PRs 986, 993, 995, 997, 999 and 1000, and the crash tests in this pull request.
      The tests use fixtures for the review state, because nothing can enable review before S9.
        - Opener and author: `TestRegister` and `TestRefused` in `internal/usecases/register` take them from the caller and refuse a caller without a human account.
          `TestRegisterBody` in `internal/transport/storageapi` refuses a request that names a person.
        - Tips and merge base: `TestRefused`, `TestLostCAS` and `TestVersionLostCAS` in `internal/usecases/register`.
          The last two move a branch before the CAS and expect the retry to refuse the registration.
          `TestProposedMergeBaseAnswer` in `internal/usecases/push` covers git's answer.
        - Unregistered pull request: `TestRefused` in `internal/usecases/register` and `TestRegisterRefused` in `internal/transport/storageapi` refuse a later version of one.
        - Existing registrations: `TestMismatch` and `TestConcurrentOpeners` in `internal/usecases/register`, and `TestUpdateRegistered` in `internal/reviewindex`.
        - Limits: `TestLimits` in `internal/usecases/register` and `TestCountIntroducersBoundaries` in `internal/reviewindex`.
          `TestRegisterManifestSize` in `internal/wal`, and `TestManifestCapLostCAS` and `TestManifestCapOverlap` in `internal/usecases/register`, cover the storage side of [ADR 0102](adr/0102-registration-manifest-cap.md).
        - Access: `TestReauthorized` and `TestReplayAuthorized` in `internal/usecases/register`, `TestGetRegistrationPermissions`, `TestRegisterPermissions` and `TestRegisterReauthorized` in `internal/transport/storageapi`, and `TestForgeClientRegistration` in `cmd/margit-store`.
        - Reads and outcomes: `TestGetRegistration`, `TestGetRegistrationAbsent`, `TestGetRegistrationDamagedIndex`, `TestRegisterRoutes` and `TestRegisterUnknownOutcome` in `internal/transport/storageapi`.
        - Restored marker and gap: `TestAfterRestore` in `internal/usecases/register`.
        - Races and crashes, against the fake store: `TestRegisterLinearizable` and `TestRegisterCrash` in `internal/wal`.
        - Crashes and lost replies, against a real store: the `register first` and `register later` cases of `TestCrash` in `cmd/margit-store`, with and without a ref policy.
          They kill a pod before and after each write of a registration, or lose the store's reply to it.
          Then they look the registration up and send it again, and check that it exists once and matches its signed entry.

      `just e2e` runs `TestCrash` in `cmd/margit-store`.
- [x] **S13. Approve and withdraw.** Storage API routes that count only independent human accounts.
  ADRs [0086] and [0087].
    - Evidence: PRs 1013, 1021, 1024, 1026 and 1027, plus the tests below.
      The tests use fixtures for the review state, because nothing can enable review before S9.

      `CheckEligible` in `internal/reviewindex` decides from the index whether a reviewer may approve a version (`TestCheckEligible`, `TestCheckEligibleCommits`, `TestCheckEligibleLimits` and `TestCheckEligibleDamaged`).
      `Approve` and `Withdraw` in `internal/wal` commit the entry, its record and its receipt with one CAS, and answer a retry from the receipt (`TestDecide`, `TestDecideReplay`, `TestDecideRefusedBeforeUpload`, `TestDecideLostCAS`, `TestDecideLostReply`, `TestDecideUnknownOutcome`, `TestDecideReceiptEntry` and `TestWithdrawUnlimited`).
      An approval reads each index node once (`TestApproveReadsOnce`) and stops at the manifest cap of [ADR 0106](adr/0106-approval-manifest-cap.md) (the `approval` cases of `TestRegisterManifestSize` and the other tests in its file, `TestApproveManifestSizeLast`, `TestApproveManifestSizeOverlap` and `TestApproveManifestSizeAfterWithdrawal`).
      `TestDecideLinearizable` and `TestDecideCrash` race both and kill a pod at each upload, against the fake store.
      `internal/usecases/decide` checks who may decide, lists the proposed commits and tries again after a lost CAS.
        - Person and token: `TestDecide`, `TestApproveRefused`, `TestWithdrawRefused`, `TestAccess`, `TestReauthorized` and `TestReplayAuthorized`.
        - Registered values, tips and stale versions: `TestApproveRefused`, `TestApproveStale` and `TestApproveTooManyCommits`.
        - Introducers: `TestApproveAfterCompetingPushes` races two people who push the same new commit to different branches.
          Only the one whose CAS wins first is refused as a reviewer of that commit, and the other one can approve it.
          `TestApproveAfterReintroduction` deletes a branch and has someone else push its commits again, also when the deletion wins the CAS against that push.
          Both people are refused, and a third one can approve.
        - Races, replays and lost replies: `TestDecide`, `TestLostCAS`, `TestRetries`, `TestRetryWindow` and `TestUnknownOutcome`.
        - Git, time limits and failures: `TestSlot`, `TestPrepareDeadline`, `TestReadsNodesOnce` and `TestUnreadableIndex`.

      The routes `approvals` and `withdrawals` of a version take a decision with the person's access token ([Spec 13](spec/13-storage-api.md#46-approvals-and-withdrawals)).
        - Values and bodies: `TestDecisionRoutes` and `TestDecisionBody` in `internal/transport/storageapi`.
          The second one refuses an approval that leaves out the latest withdrawal, because the code below reads `0` as a statement that there is none.
        - Access: `TestDecisionPermissions`, `TestApproveNeedsIssueTime`, `TestDecisionReauthorized` and `TestWithdrawActions` there, and `TestForgeClientRegistration` in `cmd/margit-store`.
        - Outcomes: `TestDecisionRefused`, `TestDecisionConflict`, `TestDecisionUnknownOutcome`, `TestApproveManifestTooLarge` and `TestDecidedErrors` in `internal/transport/storageapi`.
        - Read slots: `TestApproveTakesReadSlot` in `internal/transport/storageapi`.
        - Crashes and lost replies, against a real store: the `policy approve` and `policy withdraw` cases of `TestCrash` in `cmd/margit-store`.
          They kill a pod before and after each write of a decision, or lose the store's reply to the CAS.
          Then they send the same request again, and check that it has one receipt, and that this receipt and the record of the decision match its signed entry.
          A replay of the approval and a delayed approval must not undo the withdrawal.
        - Restores: `TestAfterRestore` in `internal/usecases/decide`, against the fake store, and the `policy decide restore` cases of `TestCrash` in `cmd/margit-store`, with real pods and a real store.
          They restore a manifest from before a withdrawal, from before a ref movement, and from before the push that introduced the proposed commits, which someone else then pushes again.
          Every decision is refused on running and restarted pods, also with the old marker after the first push.

      `just e2e` runs `TestCrash` in `cmd/margit-store`.
    - Other items own the rest of ADR 0086: reconciliation after a restore (D7), the cases that need a merge (S14) and the changed forge database (B4).
    - No route reads the latest withdrawal, so a reviewer whose approval an admin withdrew withdraws again and names the `seq` of that receipt in their next approval.
      A route that reads it needs an ADR on who may.
- [x] **S14. Merge, cancel, get and list.** One CAS moves the target ref and commits the receipt.
  ADRs [0076], [0086], [0087] and [0093].
    - Evidence: PRs 1031 to 1035, 1037 to 1039 and 1041, the pull request from branch `feat/merge-receipts`, and the account and manifest cap tests in this pull request.
      The tests use fixtures for the review state and the policy, because nothing can enable review before S9 or set a policy before P3.

      `EvaluateMerge` in `internal/reviewindex` decides from the index which approvals can count for a merge, and returns the accounts that the caller has to check (`TestEvaluateMerge`, `TestEvaluateMergeIssueTime`, `TestEvaluateMergeRefused`, `TestEvaluateMergeLimits`, `TestApprovalLimitStopsReads`, `TestEvaluateMergeReads` and `TestEvaluateMergeDamaged`).
      `CountApprovals` in `internal/accounts` checks those accounts against one verified directory snapshot (`TestCountApprovals`, `TestCountApprovalsLimits`, `TestCountApprovalsExpiry`, `TestCountApprovalsFailedRead` and `TestCountApprovalsRefusedArchive`).

      `CancelMerge` in `internal/wal` commits a cancellation and its receipt with one CAS, and answers a retry, or the cancellation of a merge that committed first, from the receipt (`TestCancelMerge`, `TestCancelMergeReplay`, `TestCancelMergeRefused` and `TestCancelMergeLostCAS`).
      A retry reuses the index nodes that an earlier attempt read (`TestCancelMergeReusesReads`).
      Cancellations that race each other and a withdrawal, with lost replies and a pod that dies at each kind of upload, are checked against a sequential model (`TestDecideLinearizable` and `TestDecideCrash`).
      It stops at the manifest cap of [ADR 0107](adr/0107-merge-manifest-cap.md) before any upload (`TestMergeManifestSize`, `TestMergeManifestSizeAfterConflict`, `TestMergeLostReply` and `TestMergeUnknownOutcome`, which run for a merge and a cancellation).

      `Merge` in `internal/wal` moves the target branch and commits the receipt with one CAS, for a registered version whose branches haven't moved (`TestMergeCommit`, `TestMergeReplay`, `TestMergeCommitRefused`, `TestMergeLostCAS` and `TestMergeReusesReads`).
      A merge that races its cancellation gives one receipt, and the target moves only if the merge won (`TestMergeRacesCancelAfterCap`, `TestDecideLinearizable` and `TestDecideCrash`).

      `Merger.Merge` and `Decider.CancelMerge` in `internal/usecases/decide` make every check that the writer leaves to its caller.
        - Rules and approvals: `TestMerge` and `TestMergeRefused`, and `TestCheckMerge` in `internal/admission/policy`.
        - Copies of the request: `TestMergeCopiesBinding`, `TestMergeCopiesUpdate` and `TestOversizedBinding`.
        - Replays: `TestMergeReplay` and `TestCancelMerge`.
        - Reviewer accounts and credentials: `TestMergeCountsAccounts` merges against a stored account directory.
          It refuses the approval of a suspended reviewer, also after reactivation, and a merge if the opener or an introducer has no account or the directory can't be read.
          `TestMergeKeepsApproval` still counts an approval after the reviewer's token expired or was revoked, or after they lost `Write` or changed their email and profile.
        - Races: `TestMergeLostCAS` and `TestMergeCountsAgain`.
        - Manifest cap after a lost CAS: `TestMergeManifestCapLostCAS` refuses a merge and a cancellation if the winning write filled the manifest, and commits them if it made room.
        - Credentials: `TestMergeReauthorized` and `TestCancelMergeRefused`.
        - Time limits and lost replies: `TestMergeDeadline`, `TestMergeCommitsAfterPreparation` and `TestMergeUnknownOutcome`.
      `just model review/merge review/cancel` checks the target update and receipt when a merge races its cancellation ([model bounds](../model/README.md)).
      `TestMergeReceipts`, `TestMergeReceiptsRefused` and `TestMergeReceiptsDamaged` in `internal/wal` cover receipt reads.

      The Storage API has a route that merges and one that cancels ([Spec 13](spec/13-storage-api.md#47-merges-and-cancellations)).
        - Outcomes and receipts: `TestMergeRoute`, `TestCancelMergeRoute`, `TestMergeRefused`, `TestMergePolicy`, `TestMergeConflict`, `TestMergeUnknownOutcome` and `TestMergeManifestTooLarge` in `internal/transport/storageapi`.
        - Credentials: `TestMergePermissions`, `TestCancelMergePermissions` and `TestMergeReauthorized` there, and `TestForgeClientRegistration` in `cmd/margit-store`.
          `TestMergeManifestTooLarge` repeats the credential cases at the cap, with and without a receipt.
        - Requests and leaks: `TestMergeBody`, `TestCancelMergeLeaks` and `FuzzMergeBody`.
      `TestCancelMergeBelowMaintenanceLimits` in `internal/usecases/decide` checks cancellation at the manifest cap when maintenance skips compaction.
      `TestCrash` in `cmd/margit-store` checks both branch tips and the receipt after a pod dies during a merge or cancellation.

      Two more routes get and list a forge's receipts ([Spec 13](spec/13-storage-api.md#471-reading-receipts)).
        - Client isolation, also under the same operation ID, pages and reads after a restore, with and without a gap: `TestMergeReceipts` in `internal/transport/storageapi`.
        - Credentials and the challenge of [ADR 0108](adr/0108-merge-receipt-credentials.md): `TestMergeReceiptsPermissions` and `TestMergeReceiptsLookupFails` there, and `TestForgeClientRegistration` in `cmd/margit-store`.
        - Malformed requests, unreadable indexes, the time limit and leaks: `TestMergeReceiptsRequest`, `TestMergeReceiptsUnavailable` and `FuzzReceiptRequest`.

      `just e2e` runs `TestCrash` in `cmd/margit-store`.
    - Other items own the merge tests for required checks (C3), for the forge's reservation and its client (B5), and for restores and policy changes through PUT (R3).
- [x] **S15. Session registration.** `/-/sessions/register-pull-request` and `/-/sessions/register-version`.
  [#53], ADR [0090].
    - Evidence: the pull request from branch `feat/session-registration`.
        - Every attempt and every retry repeats the checks: `TestSessionRegistration` in `cmd/margit-store` logs out, suspends the account, removes `Write` and swaps the account before each check of two attempts, and again for a registration that exists.
          `TestSessionRegistrationLateCheck` there loses the access while Git runs and while the index is read, so the second check has to come after both.
          `TestSessionRegisterReauthorized` in `internal/transport/storageapi` covers errors that look like an outcome of the commit and a name that leads to another repository.
        - No write token: `TestSessionRegisterFields` in `internal/transport/storageapi` and `TestSessionWriteAccess` in `cmd/margit-store`.
        - Requests and refusals: `TestSessionRegister`, `TestSessionMalformed` and `FuzzSessionRegisterRequest` in `internal/authn/oidc`, and `TestSessionRegisterRefused` in `internal/transport/storageapi`.

### Protected branches

All items belong to [#36] and ADR [0093].

- [x] **P1. Policy format.** Schema version 4, `Manifest.ref_policy`, `SetRefPolicy` and `ref_policy_sha384`.
    - Evidence: PRs 932, 940, 942 and 945.
      `TestRefPolicyStoredBytes` in `internal/manifest` covers version 4 with and without `review`.
      `TestAttemptSignsRefPolicy` and `TestCommitSetRefPolicy` in `internal/wal` cover both hashes on all twelve entry types.
      `TestGuardChecksRefPolicy` and `TestGuardRead` in `internal/wal` cover a policy, or an absence, that the head entry doesn't sign.
      `TestVerifyRefPolicyHash` and `TestVerifyRefPolicyRemoved` in `internal/transport/storageapi` cover the same check and the replay in `verify`.
      These tests use fixtures, because nothing wrote a `SetRefPolicy` entry before P3.
      Pushes enforce a policy from P2, release N (R1) is the first to accept version 4, and P3 is the first to set a policy.
      The tests of S8 on version 4 manifests stay with R1.
- [x] **P2. Enforcement on pushes.** `RefChecker` runs after `Admit` and git's object checks.
    - Evidence: PRs 969 and 972.
      `TestCheckRefs` in `internal/admission/policy` covers every push row of ADR 0093 and a push that mixes refused and allowed branches.
      It also covers a rule with `required_checks`, which refuses every push to its branch, also one that creates it, even at 0 approvals ([ADR 0098](adr/0098-required-status-checks.md#rule)).
      `TestRefPolicy`, `TestNoRefChecker`, `TestRefPolicyAncestryStatus` and `TestRefPolicySandboxFails` in `internal/usecases/push` cover the refusal of the whole push, a missing checker and errors.
      `TestRetryRefPolicy` in `internal/usecases/push` loses the CAS to another policy, to equal rules under a new revision and to an emptied policy, and expects `ErrConflict` without a second CAS.
      It also commits on the retry when the revision is the same.
      `TestPushRefPolicy` in `internal/transport/smarthttp` pushes with a git client to a stored policy, also one with a required check.
      `TestWriterKeepsRefPolicy` in `internal/wal`, `TestCompactKeepsReview` in `internal/compact`, `TestVerifyStoredReview` in `internal/transport/storageapi` and `TestMaintainerReviewNodes` in `cmd/margit-store` cover stored version 4 manifests with and without `review`.
      The signed head entry of each manifest holds the hash of its policy, and of its `review` if it has one.
      The crash, restart and restore drills on version 4 manifests stay with R1.
- [x] **P3. Policy routes.** GET and PUT `/-/api/v1/repos/{org}/{repo}/ref-policy`.
    - Evidence: the pull request that checks this box.
      `TestSetRefPolicyRevisions`, `TestSetRefPolicyLostCAS` and `TestSetRefPolicyLostReply` in `internal/wal` cover every row of the revision table.
      `TestRefPolicyRevisions`, `TestRefPolicyLostReply` and `TestRefPolicyCASLost` in `internal/transport/storageapi` cover the same rows through the API.
      `TestRefPolicyRestore` there follows the restore steps with a lost reply and a PUT from before the restore, with a policy, with empty rules and without one, and with a restore to before review was enabled.
      `TestRefPolicyRefused` there covers the 422 for null values and for rules over the [size limit of ADR 0098](adr/0098-required-status-checks.md#rule).
      `FuzzRefPolicyBody` there fuzzes the body of a PUT.
      The manifest cap of [ADR 0119](adr/0119-check-and-policy-manifest-cap.md) stops a policy before any upload.
      `TestSetRefPolicyManifestSize`, `TestSetRefPolicyShrinksManifest`, `TestSetRefPolicyManifestSizeAfterConflict`, `TestSetRefPolicyLostReplyAtManifestSize`, `TestSetRefPolicyUnknownAtManifestSize` and `TestSetRefPolicyRacesMergeAtManifestSize` in `internal/wal` cover it, and `TestRefPolicyManifestTooLarge` and `TestRefPolicyRestoreManifestTooLarge` cover the API and a restore.
      C2 owns the cap for check reports and the recovery of an earlier success.
      `TestServeAPI` in `cmd/margit-store` sets a policy and pushes against it with a git client.
      R3 covers a PUT that races a merge, and R4 the restore on a real store.

### Required CI checks

All items belong to [#40] and ADR [0098].
Release M is the first that reads and enforces required checks, and M+1 is the first that accepts reports and a policy with checks.

- [x] **C1. ADR for required checks.** Decide who may report a check, how it is stored and how a rule requires it.
    - Evidence: PR 920 at `8ebc63e`, which was merged to accept the ADR.
      A decision has no tests of its own, and C2 to C5, R7 and R8 own those that the ADR lists.
- [x] **C4. Check formats.** The entry body `ReportCheck`, record kind 9 in the review index and `required_checks` in a rule.
    - Evidence: PR 970 for the record, PR 971 for the entry body, and PR 973 for `required_checks`.
      `TestCheckResultBytes`, `TestCheckResultLimits`, `TestCheckResultValues`, `TestCheckResultStateTruncated` and `TestCheckResultRefused` in `internal/reviewindex` cover the record.
      `TestReportCheck`, `TestReportCheckRefused` and `TestReportCheckStored` in `internal/wal` cover the entry body.
      `TestRefPolicyHash` and `TestRefPolicyHashChecksDiffer` in `internal/wal` cover the hash, with the vectors from before the field for rules without checks.
      `TestCheckRefPolicy`, `TestCheckRefPolicyInvalid` and `TestCheckRefPolicySize` in `internal/manifest` cover the limits on pairs and on the size.
      `TestRefPolicyCheckCount` in `internal/manifest` and `TestSetRefPolicyCheckLimit` in `internal/wal` cover the limit on the stored bytes.
      `FuzzDecodeCheckResult` in `internal/reviewindex` fuzzes the record decoder.
      `TestWALReportCheck`, `TestVerifyReportCheckCorrupt` and `TestVerifyRefPolicyHash` in `internal/transport/storageapi` cover the body in WAL read and `verify`.
      `TestRefPolicyStoredBytes` in `internal/manifest` covers a stored version 4 manifest with a required check.
      `TestCheckRefs` in `internal/admission/policy` and `TestPushRefPolicy` in `internal/transport/smarthttp` cover the refusal of pushes to a branch with required checks.
      Merges check the results from C3.
- [x] **C3. Enforce required checks.** A branch with required checks moves only through a merge, which needs `success` from the named reporter for the exact source commit.
    - Evidence: the pull request from branch `feat/merge-required-checks`.
      Except for the browser test, the tests write the results and the policy as fixtures, because C2 and C5 come in a later release.
        - Results that block a merge: `TestMergeRequiredChecks` in `internal/usecases/decide` covers a missing, pending, skipped, failed and errored result, and a success from another account, commit or repository.
          `TestCheckMerge` in `internal/admission/policy` covers several checks together with approvals.
        - Unreadable index: `TestMergeUnreadableCheck` in `internal/usecases/decide` loses or damages only the leaf that holds the result.
        - Races: `TestMergeChecksLostCAS` there loses the CAS to a `failure`, a new run and a policy change, and expects the retry to be refused.
        - Pushes: `TestCheckRefs` in `internal/admission/policy`, and `TestPushAfterCheckSuccess` in `internal/transport/smarthttp`, which pushes a commit with a success to an existing and a missing branch at 0 approvals.
        - Route: `TestMergePolicy` in `internal/transport/storageapi`.
        - `TestBrowserMergeRequiredCheck` in `cmd/margit-store` covers the merge in the browser, and sets the rule and reports the results through the Storage API.
          The rule also requires one approval, and the opener of the pull request merges it.
          Without a result, after a success for another commit, and after the success for the source commit but without an approval, storage's page shows no form and a POST of the form from before the rule gets 409.
          Another account, which introduced no commit, then approves the registered version on storage's page.
          After that, a new sign-in of the opener leads to a page with the form.
          Neither the sign-in nor the page moves the branch, and the POST of that form commits the merge.
- [x] **C2. Report a check.** The scope `check`, and the Storage API routes that commit a result and read the results of a commit.
    - Needs C4 and R8.
    - Evidence: PR 1227 for the scope, PR 1243 for the commit and the reads, PR 1246 for the Storage API routes, PR 1260 for the measurement, PR 1293 for the test with two pods, and the pull request that checks this box for the client in `pkg/client`.
        - Scope: `TestCheckReport`, `TestCheckScope`, `TestCheckGroupScope` and `FuzzCheckScope` in `internal/authz/builtin`.
          `TestSessionCreateRefused` in `internal/authn/token` and `TestOIDCFiles` in `cmd/margit-store` refuse it for a browser session and in the group map.
        - Order and states: `TestReportCheckOrder` and `TestReportCheckCommit` in `internal/wal`.
        - Limits: `TestReportCheckOptionalLimit`, `TestReportCheckLimitAfterPolicyChange`, `TestReportCheckManifestSize`, `TestReportCheckManifestSizeRequired` and `TestReportCheckRacesRefPolicyAtManifestSize` there.
        - Marker: `TestReportCheckRefusedBeforeUpload` there.
        - Bounded reads: `TestCheckReadsBounded` and `TestCheckResultsSnapshot` there.
        - Races, crashes and lost replies: `TestReportCheckLinearizable`, `TestReportCheckCrash` and `TestReportCheckLostReply` there, and `TestReportCheckLostCAS` and `TestReportCheckUnknownOutcome` in `internal/usecases/decide`.
        - Two pods against a real store: `TestReportCheckAcrossPods` in `cmd/margit-store` kills a pod after the store applied its `pending`, and the other pod answers the same report from the record.
          An older run's `success` then loses the CAS to a newer run's `pending`, and both pods refuse it.
          It kills no pod before the CAS, which `TestReportCheckCrash` does against the fake store.
        - Routes: `TestCheckRoutes` in `internal/transport/storageapi` covers every state, an old run's late `success` and a lost reply retried on another pod.
          `TestCheckPermissions` and `TestReportCheckReauthorized` there cover the scope, also a `check` token that reads a private repository's marker.
          `TestReportCheckBody`, `TestReportCheckRefused`, `TestReportCheckTooMany`, `TestReportCheckManifestTooLarge`, `TestReportCheckConflict`, `TestReportCheckUnknownOutcome`, `TestReportCheckTakesReadSlot` and `FuzzCheckReportBody` there cover the values, the limits and the outcomes.
          `TestListChecksPages`, `TestListChecksRequest`, `TestListChecksUnavailable` and `FuzzCheckCursor` there cover the list.
          `TestMergeChecksReported` there merges only after the newest run's `success`, under a rule set through the API.
        - Client: `TestReportCheck`, `TestReportCheckNotSent`, `TestReportCheckOutcomes`, `TestReportCheckMalformed`, `TestReportCheckLostReply`, `TestReportCheckBrokenAnswer`, `TestReportCheckTransportError`, `TestReportCheckRequestID` and `TestReportCheckValuesCopied` in `pkg/client` cover a report, and `TestListChecks`, `TestListChecksLink`, `TestListChecksRefused`, `TestListChecksErrors`, `TestCheckListDecodeLimit` and `FuzzCheckList` there the list.
          `TestClientChecks` and `TestClientCheckForms` in `internal/transport/storageapi` run it against the routes and compare its checks of the values with storage's.
    - Measurement: [`TestPerfCheckReports`](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/performance.md#check-report-cost) is the `just perf` run with 20 reports per push that ADR [0098] requires before M+1.
      In one run, all 200 updates were accepted and all 4,000 reports recorded.
      The update p95 was 8,781 ms with reports and 9,301 ms without, and the pods sent 297.1 store requests per update instead of 46.3.
      One client sent the reports one at a time and recorded 2.60 per second.
      Each scenario ran once and only 40 reports overlapped a push, so the run doesn't show whether reports make pushes slower.
      It doesn't measure reports at a steady rate or from several clients at once, and [#1249] tracks the contention.
    - Run `just perf '^TestPerfConcurrentCheckReports$'` against a local test store to compare one and four reporters without pushes.
      Each row starts from the same seed in a fresh bucket and sends 20 pending reports, each followed by success only if storage acknowledged the pending report.
      The first two rows stop on `check_busy`.
      The last repeats the four-reporter run with [ADR 0137](adr/0137-check-report-contention.md) retries, at most twice per report within five minutes, waiting 250 to 500 ms and then 500 to 1,000 ms with jitter.
      Latency includes retries and covers only recorded reports.
      Compare it with the counts of refused, unknown and unsent reports and total store requests.
      The test checks the final results against the acknowledgements.
- [x] **C5. Set required checks.** PUT of a policy accepts `required_checks`.
    - Evidence: the pull request that checks this box.
      `TestRefPolicyChecks` in `internal/transport/storageapi` covers the stored order, a retry in another order and the removal of checks, and `TestRefPolicyRefused` there covers invalid checks and the limits on them.
      `TestRefPolicyRoundTrip` there sends the GET result of the largest policy back, with 100 distinct checks.
      `TestRefPolicyReviewEnded` there sets checks before review is enabled and after it has ended.
      `TestMergeChecksFromAPI` and `TestMergeChecksReviewUnavailable` there refuse merges under rules set through the route, with results written as fixtures.
      `TestMergeChecksReported` there sets the rule, reports the results and merges through the routes, each on a pod of its own.

### Forge and browser

- [x] **B1. Registration in the Forge API.** Open and refresh commit a pending registration, register in storage and then publish.
  [#50], [#51], ADRs [0076], [0090] and [0102](adr/0102-registration-manifest-cap.md).
    - Evidence: PRs 1019, 1020, 1057, 1060, 1062, 1064, 1067, 1069, 1071, 1072, 1082 and 1084, and the pull request from branch `test/overlap372`.
      The tests use fixtures for the review state, because nothing can enable review before S9.
        - Eligibility: `TestHandlerEligible` and `TestDocumentedGrants` in `internal/forge/pulls`.
        - Where storage can't register: `TestHandlerRegistersNothing` there, and `TestServeRegisters` in `cmd/margit-forge`, which runs the forge with and without the credential.
          Accepted exception: with the credential, opening a pull request can be 422 where it succeeded before.
          The comparison then has a field for the marker, even a null one, which can push an answer just below the client's 16 MiB limit over it ([original registration limits](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/deployment.md#register-pull-requests-in-storage)).
        - Exact match and publication: `TestPublishMismatch`, `TestPublishRacesChange` and `TestPublishLostReply` in `internal/forge/pulls`.
        - Outcome of each send: `TestSendRefused`, `TestDispatchOutcomes`, `TestSends` and `TestSendRacesRefusal` there.

      These forge tests of ADR 0102 run for a first and a later version.
      Those named `TestForgeRegistration` are in `internal/transport/storageapi`, and run on PostgreSQL against storage's own routes and WAL, with an object store in memory.
        - A refusal ends the attempt, but not after an unknown outcome: `TestForgeRegistrationManifestTooLarge`.
        - The first of two sends is refused after the second registered, in both orders, with room from a deleted branch and from a compaction: `TestForgeRegistrationRefusedAfterOther`.
        - The first send is refused while the second is held before its CAS, and the second then registers or is refused: `TestForgeRegistrationRefusedBeforeHeld`.
          `TestForgeRegistrationRefusedWhileHeld` holds the first send and refuses the second.
        - A lost reply is looked up and published with one entry: `TestForgeRegistrationLostReply`.
        - An attempt ends before another pod records its send, which never reaches storage: `TestDispatchEndedBeforeSend` in `internal/forge/pulls`.
- [x] **B2. Close form.** POST `/{org}/{repo}/pulls/{id}/close` behind `-browser-pull-requests`.
  [#51], [#53], ADR [0090].
    - Evidence: the pull request from branch `feat/browser-close`.
      `TestCloseRetry`, `TestCloseRetryStaleToken`, `TestCloseStale`, `TestPostClose` and `TestServeComment`.
- [x] **B3. Open and refresh forms.** They register through the session routes.
  [#51], [#53], ADR [0090].
    - Needs B1, B2 and S13.
    - Evidence: PRs 1074, 1078, 1080, 1081, 1084, 1087, 1102 and 1110.
      The tests use fixtures for the review state, because nothing can enable review before S9.
      The tests of ADR 0090, which also cover the comment and close forms:
        - Lost replies, on another pod, after a new sign-in and after a rotation of the CSRF key: `TestBrowserRegistrationRetry` in `cmd/margit-store`, against storage's own session routes and WAL, also after a branch moved.
          `TestRegisterRetryStaleToken`, `TestCommentRetryStaleToken` and `TestCloseRetryStaleToken` in `internal/transport/webui` cover each form.
        - A retry as another account after a lost reply gets 403 without the handle and changes nothing: `TestRegisterRetryOtherAccount` for open and refresh, `TestCloseRetryOtherAccount` and `TestCommentRetryOtherForm` there.
          The first two then retry as the first account, which still gets its result.
        - Another account or repository on other submissions: `TestOpenOtherAccount`, `TestRegisterRefused`, `TestCommentRetryOtherForm` and `TestCloseRefused` there.
        - A retry returns the first result after another user refreshed: `TestBrowserRefreshRetryAfterOther` in `cmd/margit-store` for a refresh, and `TestPostComment` in `internal/forge/pulls` for a comment.
          A closed pull request can't be refreshed, so `TestPostClose` there retries only the close.
        - Close or refresh before the publication: `TestPostRefreshSuperseded` and `TestPublishRacesChange` there.
        - Access and credentials before each CAS: `TestSessionRegistration` in `cmd/margit-store`, and `TestSessionRegisterRefused` and `TestSessionRegisterReauthorized` in `internal/transport/storageapi`.
          `TestSessionAuthentication` in `internal/authn/oidc` covers the forge's secret on every session route.
        - No input on error pages, no form after a failed origin check, denied `ReadSelf` and 9,000 double quotes: `TestRegisterRefused`, `TestOpenFieldsRefused`, `TestRegisterOriginAndPath`, `TestCommentRefused`, `TestCommentOrigin`, `TestCloseRefused` and `TestCloseOrigin` in `internal/transport/webui`.
        - Storage pods without the routes, and sessions without `writable`: `TestCommentFormHidden` there, and `TestPostRegisterNotStarted` and `TestPostCommentRefused` in `internal/forge/pulls`.
          `TestPostRegisterUnknown` there covers a pod that answers the write check but lacks the registration routes.
        - Overlapping scopes: `TestSessionWritable` and `TestSessionPrincipal` in `internal/authn/token`.
        - Approval by another account, and refusal of the opener: `TestBrowserOpenedPullApproval` in `cmd/margit-store`.

      `TestServeRegistrationForms` in `cmd/margit-forge` covers the wiring with both flags, and `TestServeRegistrationFormsWithoutDatabase` there that the routes don't exist with only one of them.
- [x] **B4. Approval page.** Storage serves `/-/review/approve` and `/-/review/confirm`, and the forge links to them.
  The forge's approval link ([#53]) is built.
  [#39] tracks approvals and B13 records the independent verification of ADR [0091].
    - Needs S13 and B1.
    - Off without `-review-forge-url`:
        - The messages `LoginState` version 2 and `ReviewConfirmation`.
        - Sealing and opening the values of both cookies in `internal/authn/token`.
        - `StartApproval` in `internal/authn/oidc`, which starts the sign-in for one version.
        - `BrowserAccess` in `internal/usecases/decide`, which checks access and looks up the latest withdrawal.
        - `Decider.ApprovalPage` there, which loads the registered values and the patch, and decides whether the person may approve.
        - The callback in `internal/authn/oidc`, behind `HandlerConfig.Approvals`, and `IssueConfirmation` in `internal/authn/token`, which writes the `ReviewGrant` event.
        - `Write` in `internal/transport/reviewpage`, which renders the page with its form.
        - `NewHandler` there, which serves both GET routes and the POST route, with `Decider.RequirePatch` for its approvals.
        - `-review-forge-url` in `cmd/margit-store`, which wires the routes and the callback and needs OIDC, accounts and a host of its own for the forge.

      `TestLoginKindsNotInterchangeable` in `internal/authn/token` and `TestBrowserApprovalState` in `internal/authn/oidc` check that the ordinary login refuses version 2.
      `TestBrowserAccessRefused`, `TestBrowserAccessLostBeforeRetry`, `TestBrowserAccessExpiresDuringPreparation`, `TestBrowserAccessClockBehind`, `TestBrowserAccessCanceled`, `TestLatestWithdrawal`, `TestLatestWithdrawalCutoff` and `TestLatestWithdrawalUnknown` in `internal/usecases/decide` cover the access check.
      `TestApprovalPage`, `TestApprovalPageRefused`, `TestApprovalPageAfterReactivation`, `TestApprovalPageAccess`, `TestApprovalPageOtherAccount` and `TestApprovalPageUnknown` there cover the data of the page.
      `TestApprovalPatch`, `TestApprovalPatchNoContent`, `TestApprovalPatchNotShown`, `TestApprovalPatchEndless`, `TestApprovalPatchFails`, `TestBinaryFiles` and `FuzzBinaryFiles` there cover its patch.
      `TestWrite`, `TestWriteHostileText`, `TestWriteNames`, `TestWritePatchLines`, `TestWritePatchSpace`, `TestWriteRefused`, `TestWriteEmptyPatch` and `TestWriteFails` in `internal/transport/reviewpage` cover the HTML.
      `TestApprove`, `TestApproveRefused`, `TestConfirm`, `TestConfirmCookie`, `TestConfirmRefused`, `TestConfirmNoAccessSame`, `TestConfirmAccountRefusedSame`, `TestConfirmBusy`, `TestConfirmClientLeft` and `FuzzParseVersion` there cover the GET routes.
      `TestSubmit`, `TestSubmitUnknownOutcome`, `TestSubmitOrigin`, `TestSubmitForm`, `TestSubmitCookie`, `TestSubmitAccess`, `TestSubmitPatchNotShown`, `TestSubmitStalledBody`, `TestSubmitSlowAccess`, `TestSubmitAccessDeadline` and `FuzzParseForm` there, and `TestApproveRequirePatch` and `TestApproveRequirePatchReadsOnce` in `internal/usecases/decide`, cover the POST route.
      `TestApprovalCallback`, `TestApprovalCallbackRefused`, `TestApprovalCallbackAuditReplyLost`, `TestOrdinaryLoginBesideApprovals` and `TestSignInAccountsFail` in `internal/authn/oidc` cover the callback.
      `TestBrowserNoRedeem`, `TestBrowserMalformedQuery`, `TestBrowserExchangeNoLeaks` and `TestBrowserExchangeTimeout` there run for both kinds of sign-in.
      `TestReviewForgeURLFlag`, `TestReviewOwnOrigin`, `TestWithReview`, `TestApprovalError`, `TestReviewSignIn`, `TestReviewSignInRefused`, `TestReviewSignInDeadline`, `TestReviewOff` and `TestReviewAccountsClosed` in `cmd/margit-store` cover the flag and the wiring, and the tests in `internal/origin` the form of the URLs.
      `TestReviewApproval` there takes one approval through storage's handlers on several pods, from the link to the entry in the log, with an outcome that the first pod doesn't learn and a revocation of the ID in the `ReviewGrant`.
      `TestReviewFirstSignIn` there covers the audit events of a first sign-in in `automatic` mode, also after a lost race and with an email address as `sub`.
      `TestReviewApprovalOnlyOnSubmit` there checks that a registration, a sign-in to the forge, a sign-in to storage and the page record no approval, and that the form on the page then records one.
      It sends no request with a credential that the route doesn't accept.
    - `TestSignInAcrossUpgrade` in `internal/compat` is the test of ADR 0091 that finishes a sign-in on an older pod.
      It runs pods of `c610b2b0`, before `LoginState` version 2, and of the current code on one bucket, and starts each sign-in on the current one.
      The older pod completes an ordinary sign-in.
      It answers one for an approval with 400 and logs the reason `login schema version 2`, without redeeming the code, writing an audit event or setting the confirmation cookie, and the page holds no token.
      The current code completes a new sign-in for the same approval.
      The test is skipped by default, and [Releasing](releasing.md#previous-release) has the command.
      It passed on 2026-12-29 with the current code at `5cb077f9`.
      `TestReviewOff` and `TestBrowserApprovalState` run the current code with approvals off.
    - The `ReviewGrant` audit event of [ADR 0109](adr/0109-review-grant-event.md) and its body in the Storage API.
      `TestReviewGrantAudit` in `internal/transport/storageapi` covers it.
      The callback writes it for an approval, and B4 and B6 own the ADR's tests of their sign-ins.
    - On the forge: `margit-forge serve -storage-public-url` links the current version of an open pull request to `/-/review/approve`, if that version is registered and not outdated.
      `TestApprovalLink` in `internal/transport/webui`, and `TestParseOrigin`, `TestParseOriginRefused`, `FuzzParseOrigin`, `TestOriginSameHost`, `TestStoragePublicURLFlag`, `TestStoragePublicURLNeedsComparableHost`, `TestStoragePublicURL`, `TestServePullPages` and `TestServeRegistrationForms` in `cmd/margit-forge` cover the link, the flag and that it doesn't change where the forge sends requests.
    - `TestBrowserOpenedPullApproval` in `cmd/margit-store` covers the whole flow on PostgreSQL, from the open form and the forge's link through storage's sign-in and page to the entry in the log.
      It uses one pod of each server, and storage has an object store in memory.
    - `TestChangedForgeDatabaseApproval` there is the changed forge database test of ADR 0086, also on PostgreSQL.
      It changes each ref, each tip and the merge base of a registered version in the forge's database, and then gets all three diffs from the Forge API's handler, which are the comparison, the patch and the patch of one file.
      The forge refuses the comparison if the target tip or the merge base was changed, and the patch of one file if the source tip or the merge base was.
      Every other diff names the changed values in its headers, the plain patch in all five cases, and the Storage API refuses an approval that repeats them.
      With the registered values back, an approval from the headers of each diff is accepted.
      Storage's page never reads the forge's values, so the link on the forge's page, which shows the diff through `ReadReview`, still leads to an approval of the registered version, as ADR 0091 decides.
      The test wires both forge handlers itself, because it can't import `cmd/margit-forge`.
      `TestDecisionBody` in `internal/transport/storageapi` and `TestApproveRefused` in `internal/usecases/decide` cover requests that omit a value.
    - The following tests cover the other checks in ADR 0091.
        - `Read`, `Write` and `ReadSelf` denied in turn: `TestReviewSignInNoAccessSame` in `cmd/margit-store` at the callback (PR 1111), `TestConfirmRefused` for a GET, and `TestSubmitAccess` for a POST and a CAS retry.
          Each expects the 404 for a missing repository without the account ID or subject.
          Each also expects no approval, for a version that the person could approve with all three.
          `TestReviewSignInNoAccessSame` reads the log and the manifest version after each refused sign-in, and then approves with access restored.
          `TestConfirmRefused` and `TestSubmitAccess` compare the manifest version, which every committed entry changes.
        - Another origin, an old tab, no form token and each value changed: `TestSubmitOrigin` and `TestSubmitForm`.
        - Two versions with the same commits: `TestReviewApprovalSameCommits` in `cmd/margit-store` opens both pages and submits one form, for the older and the newer version in turn.
          Only the submitted version gets the approval.
        - Another account than the forge session: `TestBrowserOpenedPullApproval`.
        - Suspension and revocation before a CAS attempt: `TestSubmitAccess`.
          Moved refs and a withdrawal before a CAS retry: `TestLostCAS` in `internal/usecases/decide`, below the page.
        - Lost replies: `TestApprovalCallbackAuditReplyLost`, `TestSubmitUnknownOutcome` and `TestReviewApproval`.
        - Hostile text, a binary file and a patch on each side of 1 MiB: `TestWriteHostileText`, `TestApprovalPatch` and `TestApprovalPatchNotShown`.
        - A sign-in that ends on a pod of the current build with approvals off: `TestReviewOff`, and `TestBrowserApprovalState` for the login state.
        - An internal `-storage-url`: `TestServeRegistrationForms`.
    - Evidence: #1087, #1090 and #1113 cover the browser flow, explicit submission and the changed forge database.
      On `e359bf09`, `TestBrowserOpenedPullApproval`, `TestReviewApprovalOnlyOnSubmit` and `TestReviewApprovalSameCommits` passed with the race detector and PostgreSQL available.
      These tests establish the normal workflow only.
- [x] **B13. Independent verification of browser approval.** [#1427], [#39], [#51], ADR [0091].
    - Needs B4.
    - Evidence: the maintainer signed off on the [test report](https://github.com/KimNorgaard/margit/issues/1427#issuecomment-8250722137) of browser approval at `e359bf09`.
      The report records the independent coverage review and maintainer sign-off separately.
      [#1436](https://github.com/KimNorgaard/margit/pull/1436) fixed the reported read deadline problem.
      `TestRefusedFormDeadline` in `internal/transport/reviewpage` failed before the fix and passed afterwards on both confirmation routes.
    - On 1 January 2027 the maintainer accepted the report and regression test as evidence for ADR 0091.
      The report covers browser approval with a compromised forge.
      The assessment used an external test that cannot be rerun from this repository.
      The regression covers only the deadline finding.
      See the [threat model](reference/threat-model.md#b9-b10-and-b12-browser-and-api-clients-to-margit-forge).
      Browser merge requires separate verification under B14.
- [x] **B12. Approve through the Forge API.** The reviewer supplies the comparison and the forge reserves an operation ID for every [approval](spec/14-forge-api.md#625-approving-a-version).
  [#50], [#51], ADRs [0076], [0078], [0086] and [0087].
    - Needs B1 and S13.
    - `TestHandlerApprove`, `TestHandlerApprovalAccess`, `TestHandlerApprovalRetry`, `TestHandlerApprovalRace`, `TestHandlerApprovalRefused` and `TestHandlerApprovalRecheck` in `internal/forge/pulls` cover the route.
- [x] **B10. Intent value for Forge API writes.** GET `{repo}/write-intent`, and the `Margit-Write-Intent` header on the open, refresh, comment and close routes.
  [#50], [#51], ADR [0099].
    - Evidence: the pull request from branch `feat/forge-write-intent`.
      `TestHandlerIntent`, `TestIntentAfterRestore`, `TestIntentLostReply` and `TestIntentCommentFromOlderBuild` in `internal/forge/pulls`, `TestHandlerSelfConsent` in `internal/forge/reviewers`, and `TestServePullsWithoutDatabase` and `TestServeComment` in `cmd/margit-forge`.
      [recovery.md](how-to/recovery.md#order-of-a-manifest-bucket-or-database-restore) has the restore steps.
      `TestHandlerCheckedIntent` and `TestCheckedIntentClient` cover the checked GET of ADR [0127].
      [D10](#review-tooling) covers the clients that send writes with an intent value.
      D1 owns the tests for assignments, and B5 those for merges.
- [x] **B5. Merge reservation and recovery.** `merge_operations`, the state `merging`, the merge route of the Forge API and recovery on every pod.
  [#50], [#51], ADRs [0076], [0078], [0092], [0099], [0107](adr/0107-merge-manifest-cap.md) and [0108](adr/0108-merge-receipt-credentials.md).
    - Needs B1, B10 and S14.
    - Evidence: PRs 1045, 1076, 1084, 1085, 1088, 1089, 1091 to 1101, 1104, 1106 and 1169, PR 1201, this pull request, and the tests named below.
      The flag's pull request adds `-api-merges`, `TestServeAPIMergeLostReply` and `TestForgeMergeLostReply`.
      This one adds `TestMergeStoppedBeforeNewCSRFKey` and the cancelled case of `TestMergeLosesRead`.
      The tests use fixtures for the review state and the policy, because nothing can enable review before S9 or set a policy before P3.
    - `pkg/client` gets and lists merge receipts.
      `TestMergeReceiptRequests`, `TestMergeReceiptsNoCallerCredentials`, `TestMergeReceiptsCustomTransport`, `TestMergeReceiptsNotSent`, `TestMergeReceiptsMalformed`, `TestMergeReceiptsDecodeLimit`, `TestMergeReceiptsCancelled`, `TestMergeReceiptMismatch`, `TestListMergeReceiptsLink`, `TestMergeReceiptsErrors`, `TestMergeReceiptsRequestID`, `TestMergeReceiptsMalformedLocation` and `FuzzMergeReceipts` in `pkg/client`.
      `TestClientMergeReceipts` in `internal/transport/storageapi` runs it against the real routes, over two pages and after a restore.
    - `CancelMerge` in `pkg/client` cancels a merge and returns the receipt that storage then holds.
      `TestCancelMerge`, `TestCancelMergeRefused` and `FuzzMergeReceipt` in `pkg/client` cover it, with the tests above that also run it.
      `TestClientCancelMerge` in `internal/transport/storageapi` runs it against the real route, with a lost reply, after a merge, after a restore and at the manifest cap.
      Its caller has to check the deadline and get no receipt first, as `RecoverMerge` does.
    - `SubmitMerge` in `pkg/client` sends a merge once with the person's token and the forge credential, and returns the receipt that storage then holds.
      `TestSubmitMerge`, `TestSubmitMergeNotSent`, `TestSubmitMergeOutcomes`, `TestSubmitMergeLostReply` and `TestSubmitMergeRefsCopied` in `pkg/client` cover it, with the tests above that take a whole binding.
      `TestClientSubmitMerge` and `TestClientSubmitMergeFull` in `internal/transport/storageapi` run it against the real route, with a lost reply, after a cancellation, after a restore and at the manifest cap.
    - Schema version 12 of the forge database adds `merge_operations`, the key column that names an operation, and the states `merging` and `merged` (`TestUpgradeKeepsRegistrations`, `TestMergeOperationConstraints`, `TestMergeStates` and `TestMergeKeyConstraints` in `internal/forge/collabdb`).
    - Close, refresh and the publication of a pending refresh require `open` and say that a merge is pending or done.
      A pending merge leaves a registration pending, and only a close, a finished merge or another refresh supersedes it.
      `TestMergeRacesChange`, `TestMergeCanceledBeforeReason`, `TestMergeCanceledSameKey`, `TestStartRefreshMergeCanceled`, `TestMergeStatesRefuse`, `TestDispatchMerging`, `TestDispatchMergingDuringSend`, `TestDispatchMergingDuringFailure`, `TestDispatchMergingDuringLookup` and `TestHandlerMergeStates` in `internal/forge/pulls` cover this.
      They settle a merge directly in the database, and `TestSettleMergeThenChange` repeats the changes after a receipt.
    - `ReserveMerge` in `internal/forge/pulls` is the transaction that reserves a merge.
      `TestReserveMerge`, `TestReserveMergeReplay`, `TestReserveMergeRefused`, `TestReserveMergeKeyScope`, `TestReserveMergeInvalid`, `TestConcurrentReserveMerge`, `TestReserveMergeRetryDuringCancel`, `TestReserveMergeRacesKey`, `TestReserveMergeRacesFirstPublication`, `TestReserveMergeWithoutKey`, `TestReserveMergeLostReply`, `TestMergeDigest` and `TestCheckBinding` cover it, and `TestMergeRacesChange` races it against a close, a refresh and a publication.
    - The steps of the merge route before the reservation are in `internal/forge/pulls/preflight.go`.
      `reserveMerge` checks access and then the intent value on every request, before any lookup.
      `call.merge` then calls `ReplayMerge`, and gets the registration from storage again only if that finds no operation for the key (`TestReplayMerge`).
      `TestMergeIntent` and `TestConfirmRegistration` run without a database.
      `TestMergePreflight`, `TestMergePreflightLaterVersion`, `TestMergePreflightRefused`, `TestMergePreflightRaces` and `TestMergePreflightLosesRead` cover the order, the refusals and the races.
      `TestMergePreflightAutomatic` and `TestInconsistentAutomaticVersion` cover the refusals for an automatic version, and the first also covers a reservation and its retry.
      `TestConfirmAutomaticRegistration` runs without a database.
      `TestMergePreflightRaces` runs for a version that a person registered and for an automatic one.
      In each case another request reserves a merge with the same or another key, closes or refreshes the pull request, or takes away write access, while storage looks up the registration.
      `TestMergeAfterRestore`, `TestMergeHeldOldKey` and `TestMergeReservedBeforeRestore` cover the merge cases of ADR 0099 up to the reservation, against a storage stand-in.
      `TestMergeNotServed` checks that a handler doesn't have the route by default.
    - The merge route is in `internal/forge/pulls/submit.go`, with the statuses in [Spec 14](spec/14-forge-api.md#623-merging).
      It sends a merge once, in the request that reserved it, and a retry only reads the operation.
      `TestSubmitMergeAnswers` and `TestMergeRefusal` cover the statuses without a database.
      `TestMerge`, `TestMergeLostReply`, `TestMergeRefused`, `TestMergeCommitsAfterRefusal`, `TestMergeCanceledFirst`, `TestMergeStoppedBeforeSend`, `TestMergeNotRecorded`, `TestMergeLosesRead`, `TestConcurrentMerge`, `TestMergeNotReserved` and `TestMergeStoppedBeforeNewCSRFKey` run it on PostgreSQL against a storage stand-in.
      `TestMergeLosesRead` takes away read access before the answer about a committed and about a cancelled merge.
      `TestMergeStoppedBeforeNewCSRFKey` stops after the reservation, replaces the CSRF key and retries with a new intent value.
      It expects a pending answer and one reservation, and then the recorded cancellation once recovery has settled the merge.
    - `margit-forge serve -api-merges` serves the route, and refuses to start without `-recover-merges`.
      `TestAPIMergesFlag` and `TestServeMergeRoute` in `cmd/margit-forge` check this, and that `serve` answers 404 without the flag, also with the forge credential, the browser forms and `-recover-merges` on.
      `TestServeAPIMergeLostReply` there loses the reply to a merge with both flags on, and expects `serve` to settle it in the background.
      [The forge deployment guide](how-to/deploy-forge.md#merge-recovery-and-api-merges) says what has to hold before an operator sets the flag.
      Every storage pod has to enforce required checks, which C3 built and R8 released, and the forge can't check that.
    - Tests in `internal/transport/storageapi` send merges through the route's handler, on PostgreSQL and storage's real routes, for a branch that needs an approval.
      `TestForgeMerge` covers a merge that storage refuses and recovery cancels, and then one with a new key that commits.
      `TestForgeMergeLostReply` loses the reply to a commit, and recovery on another pod records the receipt.
      Both check that no retry sends a merge again, on the same pod or another.
      `TestForgeMergeNotReserved` covers a stale intent value and a registration that storage doesn't confirm.
    - `SettleMerge` in `internal/forge/pulls` is the transaction that ends a reserved merge with storage's receipt.
      `TestSettleMerge`, `TestSettleMergeReplay`, `TestSettleMergeMismatch`, `TestSettleMergeInconsistent`, `TestSettleMergeRaces`, `TestSettleMergeThenChange`, `TestSettleMergeLostReply` and `TestSettleMergeStopped` cover it.
    - `PendingMerges` in `internal/forge/pulls` lists the pending operations page by page and moves on whether or not they could be settled.
      `TestPendingMerges`, `TestPendingMergesProgress`, `TestPendingMergesArrivals`, `TestPendingMergesIndex` and `TestPendingMergesError` cover it.
    - `RecoverMerge` in `internal/forge/pulls` makes one attempt to end one pending operation from its row.
      It gets the receipt, cancels only if storage has none after the deadline, and passes the receipt to `SettleMerge`.
      `TestStoredReceipt` covers each answer of storage and `TestReceiptTimeouts` the time limits of the two requests, both without a database, and `TestRecoverMerge` the deadline, the rows, a restore with and without the receipt, a later merge and a second pod.
    - `MergeRecovery` in `internal/forge/pulls` is the loop that every pod runs over the pages of `PendingMerges`.
      It calls `RecoverMerge`, which limits the time of each step, and retries with a backoff.
      `TestRecoveryBackoff`, `TestRecoveryProgress`, `TestRecoveryBounds`, `TestRecoveryOverflow`, `TestRecoveryForgets`, `TestRecoveryListFails`, `TestRecoveryStops`, `TestRecoveryPodsSpread` and `TestRecoveryLog` cover the schedule and the log without a database.
      `TestMergeRecoveryPods` runs three pods on one database and holds each merge until all three have asked for its receipt, and `TestMergeRecoveryRestart` stops a pod during a cancellation.
    - `margit-forge serve -recover-merges` runs that loop until the process stops, and [the forge deployment guide](how-to/deploy-forge.md#merge-recovery-and-api-merges) has the grants that it needs, which can't reserve a merge.
      `TestRecoverMergesFlag` and `TestServeRecoveryLifecycle` in `cmd/margit-forge` cover the flag, a forge without it, a stop during a query and the log without a database.
      `TestServeRecoversMerges` there runs it with only the documented grants, and stops it during a cancellation.
      It also checks that the documented query lists each missing grant and that the blocks named for it restore the grant.
      While the merge is pending, it gives the role all the grants to merge and follows the steps that leave only those to recover, and the documented queries then find none missing and none in excess.
      Both `-browser-merge` and `-api-merges` require recovery, which runs even when both flags are off.
    - [recovery.md](how-to/recovery.md#finish-a-merge-at-the-manifest-cap) says how to make room at the manifest cap and confirm the receipt.
      `TestMergeRecoveryAtManifestCap` in `cmd/margit-store` runs the forge's recovery on PostgreSQL against storage's real routes.
      Storage refuses a merge and its cancellation at the cap, recovery restarts, and after one push makes room, the receipt of the cancellation or of a late merge ends the operation.
      The test reserves the merge and sends it to storage itself.
    - [The forge deployment guide](how-to/deploy-forge.md#merge-recovery-and-api-merges) has the additional grants for a role that merges, with the lines for the check query and the upgrade order.
      `TestMergeWithDocumentedGrants` in `internal/forge/pulls` reserves, retries, reads and settles merges with only the documented grants, still registers a version, and checks what the role can't do.
      `TestDocumentedGrants` there checks that a role without them can't use the table, and `TestServeRegisters` in `cmd/margit-forge` runs the check query.
      `TestUpgradeKeepsRegisteringRole` in `internal/forge/collabdb` upgrades a populated version 11 whose role registers, runs the block of grants to register again for `org` and `repo`, and then adds the grants to merge.
      `TestTakeBackMergeGrants` in `internal/forge/pulls` takes the grants back with a merge pending, and then still registers a version.
      `TestServeRegisters` runs the check query after each step.
    - The page after a refused close or refresh in the browser names a pending or finished merge.
      While the merge is pending, the page keeps the form and its key (`TestCloseMerging` and `TestRefreshMerging` in `internal/transport/webui`, `TestFormError`, `TestServeComment` and `TestServeRegistrationForms` in `cmd/margit-forge`).
    - The web UI shows `merging` and `merged` as such, and [Spec 14](spec/14-forge-api.md#63-the-pull-request-body) describes every `state` (`TestPullStates`, `TestClose` and `TestRegisterFormsHidden` in `internal/transport/webui`, `TestServeComment` in `cmd/margit-forge`, `TestHandlerMergeStates` and `TestHandlerList` in `internal/forge/pulls`).
    - Assigning and removing reviewers, in the API and in the browser, say that a merge is pending or done, and not that the pull request is closed.
      While the merge is pending, the page keeps the form and its key (`TestAssignRefused`, `TestAssignAfterWait`, `TestRemoveRefused`, `TestRemoveAfterWait`, `TestHandlerAssignmentMergeStates` and `TestPostAssignmentMergeStates` in `internal/forge/reviewers`, `TestReviewerFormMerging` in `internal/transport/webui`, `TestFormError` and `TestServeAssignment` in `cmd/margit-forge`).
    - The code keeps the rules that the tables don't ([the migration rules at the time](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/architecture.md#forge-database-migrations)), which a route needs before it reserves a merge.
      These tests in `internal/forge/pulls` cover the rules for merges:
        - The refs, commits and marker of a binding are those of the current version and of its own registration, and the forge computes the digest (`TestReserveMerge`, `TestReserveMergeLaterVersion` and `TestReserveMergeRefused`).
        - The 15 minutes to the deadline start after any wait for the lock on the pull request (`TestReserveMerge` and `TestReserveMergeDeadlineAfterWait`).
        - The operation, its key and the state of the pull request change in one transaction (`TestReserveMergeRacesKey`, `TestReserveMergeWithoutKey`, `TestSettleMergeInconsistent` and `TestSettleMergeStopped`).
        - Only a pending operation is settled, and a settled one never changes (`TestSettleMergeReplay` and `TestSettleMergeRaces`).

      The versions and registrations that a merge copies from have tests of their own:
        - A branch name has no NUL (`TestOpenInvalid`).
        - A refresh keeps the refs (`TestRefresh`, `TestStartRefreshRegistration` and `TestPublishRefusesOtherRefs`).
        - A registration starts with its key, and each send and its result count once (`TestConcurrentRegistrationStart`, `TestSends`, `TestCopiedSend` and `TestSendRacesRefusal`).
- [x] **B6. Browser merge implementation.** Tickets, storage's confirmation page and the merge form.
  [#51], ADRs [0092], [0110](adr/0110-merge-ticket-credential.md) and [0113](adr/0113-browser-merge-handoff.md).
    - Needs B4 and B5.
    - Evidence: the message `MergeTicket`, and the code that seals and opens a ticket under the token keys ([Spec 9](spec/09-auth.md#appendix-b-mergeticket)).
      `TestMergeTicket`, `TestMergeTicketDeadline`, `TestMergeTicketFormat`, `TestMergeTicketFields`, `TestOpenMergeTicketRefused` and `TestMergeTicketNotInterchangeable` in `internal/authn/token` cover them.
      The code also seals and opens the `LoginState` of a sign-in for a merge, schema version 3, which holds the ticket ([Spec 9](spec/09-auth.md#74-browser-login-and-loginstate-cookie)).
      `TestMergeLogin`, `TestMergeLoginDeadline`, `TestMergeLoginLifetime`, `TestMergeLoginFields`, `TestLoginWithMergeTicket`, `TestLoginFormat` and `TestLoginKindsNotInterchangeable` there cover it, and `TestMergeCallbackOff` in `internal/authn/oidc` checks that the callback refuses it while merges are off.
      The message `MergeConfirmation`, and the code that seals and opens the value of its cookie, are built too ([Spec 9](spec/09-auth.md#appendix-c-mergeconfirmation)).
      `TestMergeConfirmation`, `TestMergeConfirmationTime`, `TestMergeConfirmationDeadline`, `TestMergeConfirmationFormat`, `TestMergeConfirmationFields`, `TestOpenMergeConfirmationRefused` and `TestMergeConfirmationNotInterchangeable` in `internal/authn/token` cover them.
      `GET /-/review/merge` checks a ticket and starts the sign-in ([Spec 9](spec/09-auth.md#89-starting-a-sign-in-for-a-merge)).
      `TestMerge`, `TestMergeDeadline`, `TestMergeRefused`, `TestMergeMethod`, `TestMergeOff` and `FuzzParseTicket` in `internal/transport/reviewpage`, `TestStartMerge` and `TestStartMergeRefused` in `internal/authn/oidc`, and `TestReviewMergeOff` in `cmd/margit-store` cover it.
      The callback checks access, the forge client and the deadline, writes the `ReviewGrant` and sets the confirmation cookie ([Spec 9](spec/09-auth.md#742-callback-of-a-sign-in-for-a-merge)).
      `TestMergeCallback`, `TestMergeCallbackRefused`, `TestMergeCallbackDeadline`, `TestMergeCallbackAuditReplyLost` and `TestOtherLoginsBesideMerges` in `internal/authn/oidc`, `TestIssueMergeConfirmation` and `TestIssueMergeConfirmationFails` in `internal/authn/token`, `TestCheckSignIn` in `internal/usecases/decide`, `TestCovers` in `internal/authn/forgeclient`, and `TestReviewMergeSignIn` in `cmd/margit-store` cover it.
      `Merger.MergePage` in `internal/usecases/decide` decides whether the page may have a form ([Spec 9](spec/09-auth.md#810-data-of-the-merge-page)).
      It checks the forge client, the person, the deadline, the request digest, the receipt and every merge rule, and reads the patch.
      `TestMergePage`, `TestMergePageAnyone`, `TestMergePageRefused`, `TestMergePageOtherMerge`, `TestMergePageCanceled`, `TestMergePageOperationReused`, `TestMergePageAdmission`, `TestMergePagePatchNotShown`, `TestMergePageAccess`, `TestMergePageDeadline` and `TestMergePageUnknown` there cover it.
      `WriteMerge` in `internal/transport/reviewpage` renders the page with its form, or with the reason for a refusal ([Spec 9](spec/09-auth.md#811-the-merge-page)).
      `TestWriteMerge`, `TestWriteMergeRefused` and `TestWriteMergeFails` there cover it.
      `GET /-/review/merge/confirm` reads the confirmation and serves that page ([Spec 9](spec/09-auth.md#812-route-of-the-merge-page)).
      `TestConfirmMerge`, `TestConfirmMergeNoForm`, `TestConfirmMergeCookie`, `TestConfirmMergeRefused`, `TestConfirmMergeSame`, `TestConfirmMergeBusy` and `TestConfirmMergeMethod` there, and `TestReviewMergeConfirm` and `TestReviewMergeOff` in `cmd/margit-store` cover it.
      `Merger.ConfirmMerge` in `internal/usecases/decide` commits the confirmed merge, and repeats every check of the page in each attempt ([Spec 9](spec/09-auth.md#813-committing-a-confirmed-merge)).
      `TestConfirmMerge`, `TestConfirmMergeRefused`, `TestConfirmMergePatch`, `TestConfirmMergeAccess`, `TestConfirmMergeLostCAS`, `TestConfirmMergeEndedWithoutReceipt`, `TestConfirmMergeFrozen`, `TestConfirmMergeUnknownOutcome` and `TestConfirmMergeReadsNodesOnce` there cover it.
      `TestConfirmMergeInFlightAtDeadline` advances the browser clock past the deadline inside the fake store's manifest write.
      It lets either the merge or cancellation land first and checks that cancellation returns the winning receipt, the manifest advances once and only a committed merge moves the branch.
      `POST /-/review/merge/confirm` checks the origin, the confirmation and the form, calls `ConfirmMerge`, and tells a committed merge, a cancelled one and an unknown outcome apart ([Spec 9](spec/09-auth.md#8121-submitting-the-merge-form)).
      `TestSubmitMerge`, `TestSubmitMergeCanceled`, `TestSubmitMergeUnknownOutcome`, `TestSubmitMergeRequest`, `TestSubmitMergeForm`, `TestSubmitMergeAccess`, `TestSubmitMergeRefused`, `TestSubmitMergePatchNotShown` and `FuzzParseMergeForm` in `internal/transport/reviewpage`, and `TestReviewMergeFlow` in `cmd/margit-store` cover it.
      Storage's route that issues a ticket to a forge client is built too, with the credential and the errors of ADR 0110 ([Spec 13](spec/13-storage-api.md#472-merge-tickets)).
      `TestMergeTicketRoute`, `TestMergeTicketDisabled`, `TestMergeTicketPermissions`, `TestMergeTicketDeadline`, `TestMergeTicketRefused`, `TestMergeTicketReviewUnavailable`, `TestMergeTicketLookupFails` and `FuzzMergeTicketBody` in `internal/transport/storageapi`, and `TestReviewMergeTicketDeadline` and `TestReviewMergeFlow` in `cmd/margit-store` cover it.
      Storage's `-browser-merge` turns on both routes and the confirmation page.
      `TestBrowserMergeFlag`, `TestServeBrowserMerge` and `TestReviewMergeOff` cover the prerequisites and the default.
      `TestReviewMergeRequiredCheck` and `TestBrowserMergeRequiredCheck` cover a policy change while the page is open.
      `IssueMergeTicket` in `pkg/client` asks for a ticket once with only the forge credential.
      `TestIssueMergeTicket`, `TestIssueMergeTicketNotSent`, `TestIssueMergeTicketMalformed`, `TestIssueMergeTicketRefused` and `FuzzIssueMergeTicket` in `pkg/client` cover it, with the tests of the receipt methods for credentials, transports and errors.
      `TestClientIssueMergeTicket` in `internal/transport/storageapi` runs it against the real route, with a lost reply, after a restore and with browser merges off.
    - Built so far: `PostMerge` in `internal/forge/pulls` reserves a merge for the web UI under the kind `browser-merge`, and sends no merge and asks for no ticket.
      It reserves nothing for a version that isn't a fast-forward.
      `PendingBrowserMerge` there finds the operation that a visitor can still confirm.
      `TestPostMerge`, `TestPostMergeOtherKind`, `TestPostMergeRecovered`, `TestPostMergeNotReserved`, `TestPostMergeNotFastForward`, `TestPostMergeReplayNotFastForward`, `TestPostMergeRefused`, `TestPendingBrowserMergeScope` and `TestPendingBrowserMergeWaitsPastDeadline` cover them, and `TestMergeWithDocumentedGrants` runs the lookup with only the documented grants.
    - Built so far: POST `/{org}/{repo}/pulls/{id}/merge` in `internal/transport/webui`, which checks the form, reserves the merge through `Auth.MergePull` and redirects to the pull request ([Spec 14](spec/14-forge-api.md#6241-the-merge-form)).
      `TestMerge`, `TestMergeConflict`, `TestMergeRetry`, `TestMergeStaleToken`, `TestMergeRefused`, `TestMergeOrigin`, `TestMergeMalformedPath` and `TestMergeOff` there cover it.
    - Built so far: GET `/{org}/{repo}/pulls/{id}/merge/{continuation}` in `internal/transport/webui`, which redirects to storage with a ticket from `MergeTicket` in `internal/forge/pulls` ([Spec 14](spec/14-forge-api.md#6242-continuing-to-storage)).
      `TestContinueMerge`, `TestContinueMergeSite`, `TestContinueMergeMalformed`, `TestContinueMergeRefused` and `TestContinueMergeOff` in `internal/transport/webui`, and `TestMergeTicket`, `TestMergeTicketOtherLink`, `TestMergeTicketEnded`, `TestMergeTicketAPIMerge`, `TestMergeTicketAccess`, `TestMergeTicketNotIssued` and `TestMergeTicketWaitsPastDeadline` in `internal/forge/pulls` cover it.
    - Built so far: the form and the "Confirm merge" link on the page of the pull request, in `internal/transport/webui`, with the continuation from `MergeLink` in `internal/forge/pulls` ([Spec 14](spec/14-forge-api.md#6242-continuing-to-storage)).
      `TestMergeForm`, `TestMergeOrRefresh`, `TestConfirmMergeLink`, `TestConfirmMergeLinkLosesAccess`, `TestConfirmMergeLinkLeavesTime`, `TestConfirmMergeLinkCheckFails`, `TestMergeControlsOff` and `TestMergeVersionPage` in `internal/transport/webui`, and `TestMergeLink`, `TestMergeLinkAPIMerge` and `TestMergeTicketAccess` in `internal/forge/pulls` cover them.
    - Built so far: `TestBrowserMergeRoundTrip` in `cmd/margit-store` covers the whole flow on PostgreSQL, from the merge form and the link on the forge through the ticket, storage's sign-in and its page to the entry in the log.
      Nothing before the last form moves the target branch, and one attempt of recovery then settles the merge from storage's receipt.
      It runs the handlers of both servers in one process with the merge routes turned on by the test, and storage has an object store in memory.
      It checks the policy headers and the redirects, but no browser enforces them there.
    - Built so far: `TestBrowserMergeRestoredWithoutReceipt` in `cmd/margit-store` is the restore test of ADR 0113, on PostgreSQL.
      It reserves a merge with the form, puts back the bytes of an earlier manifest that has no receipt, and starts a storage pod with a `restored-` marker and a forge pod with another CSRF key.
      The restore drops a later tag, which shows that it took effect.
      Storage then refuses a ticket for the new link, and the cancellation that recovery sends after the deadline, both because review is unavailable.
      The pull request stays `merging`, the operation stays pending, and the manifest and the target branch stay as restored.
      The test restores one manifest in an object store in memory, and moves the deadline in the database.
      It doesn't cover a restore of the bucket or the database, a merge that committed before the restore, a ticket or a confirmation page from before it, or the provider's confirmation.
    - Built so far: `TestReviewMergeByReviewer` in `cmd/margit-store` is the test of ADR 0092 that merges as a reviewer whose approval counts.
      It requires one approval on the target branch through the Storage API, approves in the browser and counts that one approval.
      The same account then merges with a ticket, a sign-in and the form on storage's page.
      It starts at storage's ticket route and doesn't cover the forge's merge form.
    - A local trial of ADR 0113 at `ba4b5bca` used Chrome 159.0.8154.113, Firefox 162.0.2 and Safari 27.3.1.
      A temporary test served the forge and storage handlers over HTTPS with a synthetic identity provider on a third origin.
      In each browser, the opener pressed "Reserve merge", followed "Confirm merge", signed in to storage and reached "Merge this version".
      The trial stopped before submitting that form.
      The target branch and manifest version were unchanged on arrival and ten seconds later.
    - Built so far: the forge's `-browser-merge` turns on the form, the continuation link and the request for a ticket.
      The flag is off by default.
      `TestBrowserMergeFlag`, `TestServeMergeRoute` and `TestServeBrowserMerge` in `cmd/margit-forge` cover the prerequisites and both routes.
      `TestServeBrowserMerge` also restarts the forge with recovery on and both merge flags off.
      The forge settles the earlier reservation from a cancellation receipt and refuses a form opened before the restart with 405.
      The database still holds just the canceled operation and an open pull request.
    - In an isolated Compose deployment with both flags enabled, Chrome and PostgreSQL 17, Alice pushed a branch and opened a pull request.
      Bob approved it and Alice reserved the merge and opened storage's confirmation page.
      Git reported different source and target commits before Alice submitted the form and the same commit afterwards.
      The forge showed the pull request as merging until recovery read the receipt and marked it merged.
      This trial covers the normal handoff only.
    - Two [recovery trials recorded in #51](https://github.com/KimNorgaard/margit/issues/51) used Chrome, Dex, PostgreSQL 19 and VersityGW on the full Compose stack at `84f1be3b`.
      With the forge down past the 15-minute deadline, a replacement cancelled the abandoned reservation and reopened the pull request without moving the branch.
      On the next reservation, storage committed the merge while the forge was down.
      The replacement settled it from the receipt, and a fresh clone had the expected commit and passed `git fsck --full`.
      The second trial closed Chrome and killed the forge after opening the form, reserving, reaching the identity provider, reaching storage's confirmation page and submitting it.
      No operation existed before reservation.
      The operation ID and deadline stayed the same across replacements after reservation.
      These trials kept storage and PostgreSQL running and interrupted the forge between requests.
    - [#1439](https://github.com/KimNorgaard/margit/pull/1439) wires the storage confirmation route.
      `TestCheckMergeRules` covers the refusal to start without ref policy enforcement.
      `TestServeBrowserMerge` in `cmd/margit-store` checks that valid flags reach the bucket probe.
      The Compose trial in #1439 covers a successful start.
      On 1 January 2027 the maintainer separated functional acceptance from [mandatory verification in B14](https://github.com/KimNorgaard/margit/issues/1510).
- [ ] **B14. Verify browser merge confirmation before production.** [#1510](https://github.com/KimNorgaard/margit/issues/1510), ADR [0092].
    - Needs B6.
    - The [coverage review](https://github.com/KimNorgaard/margit/issues/51#issuecomment-8279538118) records the available evidence and its limits.
      The review predates the split.
      Its outstanding B6 requirement is now B14.
      B13 covers browser approval only.
    - Done when the remaining ADR 0092 verification establishes that storage requires explicit confirmation on its own page even with a compromised forge.
      Record the evidence, resolution of any findings and maintainer decision in #1510 and link them in the [threat model](reference/threat-model.md#b9-b10-and-b12-browser-and-api-clients-to-margit-forge).
      R6 waits for this evidence.
- [x] **D1. Reviewer search and assignment API.** Opt-in listings, search and assignment by exact handle in the Forge API, with the two reviewer tables.
  [#721], ADRs [0084], [0097] and [0099].
    - Needs B10, only for the two assignment routes.
    - Merged so far: storage's active accounts route (PRs 790 and 807), the tables (PRs 906 and 921), listings with the consent value (PRs 908, 917 and 923), search (PR 919), storing, removing and reading assignments (PRs 925, 930 and 934), and the handlers that assign and remove with the intent value (PR 936).
      The pull request from branch `feat/serve-reviewers` serves all seven routes with the pull request API, and gives the database role its grants and [recovery.md](how-to/recovery.md#order-of-a-manifest-bucket-or-database-restore) the restore steps.
    - Evidence: `TestServeReviewers`, `TestServeReviewersWithoutDatabase` and `TestWithAPI` in `cmd/margit-forge`, and in `internal/forge/reviewers` `TestListingAfterRestore`, `TestAssignmentAfterRestore`, `TestReplayAfterReplacement`, `TestSearchPagesPastSuspended`, `TestSearchPrefix`, `TestHandlerAssignRefused`, `TestHandlerAssignRefusedAlike`, `TestHandlerAssignmentAccess`, `TestHandlerAssignmentIntent`, `TestHandlerSelfConsent`, `TestAssignAfterWait`, `TestAssignLostReply` and `TestLostReply`.
      The rehearsal of a database-only restore that stops without the provider's confirmation passed in the [local drill of 2026-12-29](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/recovery.md#what-is-tested).
      What a client reports and sends after a stale value, a lost reply or a delayed GET is tested through the CLI, in the pull request from branch `feat/pr-reviewer-command`.
      Its tests are `TestReviewerDelayedConsent`, `TestReviewerPrefilledAnswer`, `TestReviewerStaleFirstSend`, `TestReviewerLostReply` and `TestReviewerUnknown` in `cmd/margit`.
      `TestReviewerTwoLogins` in `cmd/margit-store` assigns and approves through two browser logins of one account, and expects one assignment and one counted reviewer, as ADR 0084 asks.
      It needs PostgreSQL, sends no merge and calls the functions that count approvals for one directly, so the same check in the end-to-end run is left to B7.
      [recovery.md](how-to/recovery.md#order-of-a-manifest-bucket-or-database-restore) has the [restore steps of ADR 0097](adr/0097-reviewer-consent-after-restore.md#restore) for the database, the bucket and one manifest.
    - Gate: no production build serves `POST` or `DELETE {repo}/reviewers/self` without the [consent value of ADR 0097](adr/0097-reviewer-consent-after-restore.md#api).
      Without it, a delayed opt-in request can bring back a listing that the person has withdrawn.
      It also serves neither assignment route without the [intent value of ADR 0099](adr/0099-forge-writes-after-restore.md#api), because a delayed request can assign a reviewer who was removed.
- [x] **B8. ADR for reviewer assignment in the browser.** Decide how a browser session may use the reviewer routes.
  [#53], [#721], ADR [0095].
    - Evidence: PR 907 at `1132d00`, which was merged to accept the ADR.
      A decision has no tests of its own, and B9 and B11 own those that the ADR lists.
- [x] **B11. Active accounts for browser sessions.** Storage serves POST `/-/sessions/active-accounts`.
  [#53], [#721], ADR [0095].
    - Evidence: PRs 790, 807 and 948, and the pull request from branch `feat/session-active-accounts`.
      `TestSessionActiveAccounts`, `TestSessionWriteAccessTimeout` and `TestReviewerSecretFiles` in `cmd/margit-store`, and `TestSessionActiveAccounts`, `TestSessionReviewerSecret`, `TestSessionAuthentication`, `TestSessionMalformed` and `FuzzSessionActiveAccountsRequest` in `internal/authn/oidc`.
      The client method is `Sessions.ActiveAccounts`, with `TestSessionActiveAccounts`, `TestSessionActiveAccountsNotSent`, `TestSessionActiveAccountsSecretStays` and `FuzzSessionActiveAccounts` in `pkg/client`.
      `margit-forge` calls the route for the reviewers page of B9.
- [x] **B9. Reviewer assignment in the browser.** Build the pages, forms and remaining routes of ADR 0095.
  [#53], [#721], ADR [0095].
    - Needs B8, B11 and the server API of D1.
      That part is merged when production code serves the reviewer routes of the Forge API with the consent and intent values that D1's gate requires.
      The start doesn't wait for D1's tests that need a client of the API or a restore rehearsal.
      Check D1 before this item, so that B7 and R6 still wait for all of D1.
    - Evidence: the listing page with the forms to list oneself, renew and withdraw, in the pull request from branch `feat/browser-reviewer-client`.
      The pull request from branch `feat/browser-assignment` adds the reviewers page of a pull request with its search, and the link to it for writers.
      The pull request from branch `feat/browser-reviewer-forms` adds the forms to assign and remove on that page.
      The pull request from branch `docs/reviewer-evidence` adds `TestListingRetryStaleToken` and the browser run below.
    - Tests: `TestListingPage`, `TestListingPageRefused`, `TestListingPageDeadline`, `TestListingRetry`, `TestListingRetryAfterNewDecision`, `TestListingStaleToken`, `TestListingRetryStaleToken`, `TestListingFormRefused`, `TestListingOriginAndPath` and `FuzzReadListingForm` in `internal/transport/webui`, `TestPostListing` and `TestPostListingRefused` in `internal/forge/reviewers`, and `TestServeListing` in `cmd/margit-forge`.
      For the reviewers page, `TestReviewersPage`, `TestReviewersPaging`, `TestReviewersPageRefused`, `TestReviewersLink` and `FuzzReadReviewerQuery` in `internal/transport/webui`, `TestReadSessionPage`, `TestReadSessionPageRefused` and `TestSearchWithoutAccountStates` in `internal/forge/reviewers`, and `TestServeReviewersPage` in `cmd/margit-forge`.
      For its forms, `TestReviewerForms`, `TestReviewerFormRetry`, `TestReviewerFormRetryStaleToken`, `TestReviewerFormStaleToken`, `TestReviewerFormRefused`, `TestReviewerFormOriginAndPath` and `FuzzReadReviewerForm` in `internal/transport/webui`, `TestPostAssignmentAndRemoval`, `TestPostAssignmentRefusedAlike`, `TestPostAssignmentAccessLost` and `TestPostAssignmentRefused` in `internal/forge/reviewers`, and `TestServeAssignment` in `cmd/margit-forge`.
      For the API route that reads the assigned reviewers, `TestHandlerAssigned` and `TestHandlerAssignedRefused` in `internal/forge/reviewers`.
      B11 has the tests of the session route.
      They passed with `-race` and PostgreSQL, without skips, in `cmd/margit-forge`, `internal/forge/reviewers`, `internal/transport/webui`, `cmd/margit-store`, `internal/authn/oidc`, `pkg/client` and `cmd/margit`.
      The rehearsal of a database-only restore that stops without the provider's confirmation passed in the [local drill of 2026-12-29](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/recovery.md#what-is-tested).
    - Browser run: every form works without JavaScript and with the keyboard alone, in headless Google Chrome 159.0.8154.113, driven by Playwright.
      Playwright isn't a dependency of margit, and the script isn't in this repository.
      To repeat the run:
        1. Save the HTML that the fixtures `newListingEnv` and `newReviewersEnv` in `internal/transport/webui` render for the listing page, the assigned reviewers and a search.
           Save the 503 page of each of the four POST forms too, with `after` set to an error as in `TestListingRetry` and `TestReviewerFormRetry`.
        1. Turn JavaScript off in the browser, and intercept every request.
           Answer page requests with the saved HTML and `/-/assets/style.css` with the real file.
        1. Reach each control with Tab, type where a field needs text, and send the form with Enter.
           Don't use the mouse.
        1. Compare the method, the path and the fields of each intercepted request with the table.

      | Form | Request | Fields |
      |---|---|---|
      | Search | GET `/{org}/{repo}/pulls/{id}/reviewers` | `q`, typed |
      | List oneself, and its retry | POST `/{org}/{repo}/reviewers` | `csrf`, `idempotency_key`, `context` |
      | Withdraw, and its retry | POST `/{org}/{repo}/reviewers/withdraw` | The same |
      | Assign | POST `/{org}/{repo}/pulls/{id}/reviewers` | The same and `handle` |
      | Remove | POST `/{org}/{repo}/pulls/{id}/reviewers/remove` | The same and `handle` |
      | Retry of assign or remove | As the first attempt | The same and `handle`, typed again |

      All nine sent the expected request.
      The run had no forge process or database, so it shows only what the browser sends.
      The tests above cover how the forge answers.
- [x] **B7. End-to-end run.** Show the result that the [Reviewed changes milestone](../README.md#status) describes.
  [#51], [#721], ADRs [0076] and [0084].
    - Needs B2, B3, B6, B9, C2, C3, C5, P3 and S9.
    - Evidence: [#1466](https://github.com/KimNorgaard/margit/pull/1466) keeps the two-approval rule through the final clone.
      `TestReviewWorkflow` in `cmd/margit-store` takes one pull request through the whole workflow, on PostgreSQL and the real handlers.
        - An account other than the opener and both reviewers pushes the initial commits of `main` and `dev` with `git`, then pushes a file to `dev` after the admin protects `main`.
        - A rule on `main` requires two approvals and a check, and the opener's direct `git push` to `main` is refused.
        - The opener opens the pull request with the form, at the pushed commit, and can approve it neither on storage's page nor through the Storage API.
        - The first sign-in assigns the reviewer's handle.
        - The opener's search finds that handle only after the reviewer has listed themselves.
        - The reviewer assigns themselves and approves in two logins, which leaves one assignment and one counted reviewer.
        - Without the check, storage's page shows the reason and no form to merge.
          After CI succeeds for the source commit, storage reports one of two required approvals and still withholds the form.
          A second reviewer approves the same version and the form appears.
          CI starts another run before the user submits it, and storage refuses the merge with 409 and leaves the manifest unchanged.
          Once the new run succeeds, the merge commits and the forge's recovery loop finds the pending operation and settles it from storage's receipt.
        - After that, a new `git clone` of `main` from the same Git server has the pushed commit and its file.
    - The test wires the handlers directly. It doesn't start both commands with their merge flags.
      Its limits are:
        - The fixture serves Git separately and keeps objects in memory.
        - It sends the requests of a browser but runs none, so nothing enforces the policy headers.
    - On 2026-12-31 a [single browser trial](https://github.com/KimNorgaard/margit/pull/1439) ran both commands with their merge flags on.
      Both binaries came from local revision `2c716d3c` with the form fix in `96018d1c`.
      The isolated Compose stack used PostgreSQL 19, VersityGW and Dex.
      The driver ran Chrome 159.0.8154.113 and was temporary.
        - Git refused Alice's direct push to `main`.
          She pushed a topic branch and opened a pull request.
          Storage refused her own approval.
        - Alice found Bob in the reviewer search only after he listed himself.
          Both of Bob's logins assigned him and approved the same version.
          The forge showed one assignment.
        - Storage first refused the merge for the missing `ci/build` check.
          After the check passed, storage reported one counted approval against a requirement of two.
        - Alice set the trial rule to one approval and kept the required check.
          A CI rerun started after she opened the merge form.
          Storage refused her submission with 409 and neither ref moved.
        - After the rerun passed, Alice confirmed the merge on storage.
          A fresh clone had the expected commit and file, and the forge showed Merged.
    - The trial covered the direct push and self-approval refusals, reviewer search and assignment, two logins counted once, refusal without the check and confirmation in the browser.
      [`TestReviewWorkflow`](https://github.com/KimNorgaard/margit/issues/51) passed again locally under the race detector with PostgreSQL 17 at `49dfc624`.
      Neither the trial nor the test establishes B14.

## Production rollout

ADRs [0087] and [0093] each use N for the first release that reads their format.
ADRs [0112] and [0114] use N for the first release that reads manifest version 5.
All of them, and release M of ADR [0098], are `v0.1.0-rc.2`.
Before `v0.1.0`, upgrades also follow the [release candidate rules](adr/0070-release-candidates-for-v0.1.0.md#release-candidates).

- [x] **R1. Release N.** The first release that reads, writes and enforces versions 3 and 4, and can't turn on either.
  [#36], [#39], ADRs [0087], [0093] and [0094].
    - Needs S6, S7, S8, S10, P1 and P2.
    - Evidence: `v0.1.0-rc.2`, published from `a122debf` by release run 52318374785.
      The signed provenance of its Linux archive and its image was verified after publication.
      The release can't enable review or set a policy.
      Release run 52935934638 rebuilt the same commit as `v0.1.0-rc.3` for a security update.
      The Darwin arm64 archive and the image index passed provenance verification against the new tag.
      This rebuild becomes [`previousRelease`](releasing.md#previous-release) for compatibility tests while R5 stays open.
    - The tests of S8 also pass on version 4 manifests with `review`, and these are the ones that cover them.
      A manifest has a checksum but no signature ([ADR 0052](adr/0052-signed-state-hash.md)).
      The tests that store one in a bucket also store its head entry, which signs the hashes of `review` and the policy.
        - Version: `TestRefPolicyStoredBytes` and `TestRefPolicyAccepted` in `internal/manifest`, and `TestGuardRefusesDowngrade` in `internal/wal`.
          The last one removes the review state alone or together with the policy.
        - Commits: `TestReviewRecordsPush` and `TestReintroducedLimit` in `internal/usecases/push`, and `TestWriterKeepsRefPolicy`, `TestSettingsAdvanceReview` and `TestPushReadBackSnapshot` in `internal/wal`.
          `TestSettingsAdvanceReview` expects a settings change on a complete index to be refused when the pod's marker is missing, malformed or another `initial-` marker.
          With a valid `restored-` marker, or with a gap in the index, even without a marker, the change commits and leaves `review` as it is.
        - Compaction, `verify` and maintenance: `TestCompactKeepsReview` in `internal/compact`, `TestVerifyStoredReview` in `internal/transport/storageapi` and `TestMaintainerReviewNodes` in `cmd/margit-store`.
          `TestCompactKeepsReview` also loses the race to a push on a manifest with a gap.
          `TestApplyKeepsReview` in `internal/compact` covers the same case without storing the manifest.
        - Crashes and lost replies, against a real store: the `policy` cases of `TestCrash` in `cmd/margit-store` repeat every `review` case with a policy that has rules.
          They check the version, the policy with its revision, the hash that every entry signs and the review index.
          A restarted pod must also refuse a push that the policy refuses, without changing the manifest.
        - Gap after a restore: `TestReviewGapStays` in `internal/compact`, and `TestRestoreGapS3` in `internal/wal` against a real store.
          `TestRestoreGapS3` also loses a later policy change in the restore, and expects every write and compaction to keep the rules, revision and signed hash of the backup.
          It restores a version 4 manifest from before enabling too, which has no `review`.
    - Refusal: `TestOlderReleaseRefuses` in `internal/compat` runs `v0.1.0-rc.1` on stored manifests of version 3, of version 4 and of version 4 with `review`, each with a valid checksum and a signed head entry.
      PR 1213 added a fourth case, for R8.
      All four passed against `v0.1.0-rc.1` with the exact binary built from `a122debf` in place of the current code.
      A Go overlay that changed only the test selected that binary.
    - Golden files: for a `previousRelease` after `v0.1.0-rc.1`, `just golden` also writes a browser session, its logout, an account directory and signer keys.
      `TestGolden` then requires all four, and checks the directory against the pin that `account init` printed.
      `TestGoldenAccounts` runs that part of `just golden` with the current code.
    - Version 5, for [#1122] and ADRs [0112] and [0114]: release N reads, commits to and compacts a manifest that already has it.
      It never raises a manifest to version 5 and never registers an automatic version.
        - Existing manifests: `TestVersion5RoundTrip` in `internal/manifest`, `TestCommitsKeepVersion5` and `TestPushRetryAcrossVersion5` in `internal/wal`, and the version 5 cases of `TestCompactKeepsReview`, `TestVerifyStoredReview` and `TestMaintainerReviewNodes`.
        - No registration in release N: [`TestRegisterAutomatic`](https://github.com/KimNorgaard/margit/blob/a122debf/internal/wal/automatic_test.go) checks the signing refusal in that release, and [`TestServeBadForgeClients`](https://github.com/KimNorgaard/margit/blob/a122debf/cmd/margit-store/forgeclients_test.go) checks that the same release refuses a client file with `automatic_versions`.
        - Version 5 stored as version 3 or 4: `TestGuardRefusesVersion5StoredLower` in `internal/wal` covers the current code.
          `TestPreviousReviewReader` passed all six cases against commit `5e569068`, which knows only versions up to 4.
          It runs [by hand](releasing.md#previous-release), and that commit isn't a release.
- [x] **R2. Performance gates.** Run them before release N+1.
  [#39], [#51], ADRs [0087], [0089] and [0094].
    - Needs S7 and S14.
    - Evidence from `just perf`, including [#1412](https://github.com/KimNorgaard/margit/pull/1412) for the burst and merge.
      The measurement links below point to the [benchmark log before the documentation restructure](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/performance.md).
        - Pushes from 20 writers, and a push, an approval and a merge of 1,000 commits, with 100,000 introducers, 1,000 pull requests and 20 ms of store latency.
          The [release gate](releasing.md#review-performance-gate) applies to the whole update, including retries.
          [Two runs with Git 2.56.1 on Alpine](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/performance.md#burst-on-alpine-with-git-2561) measured update p95s of 6,889 and 7,079 ms.
          Both exceeded the former six-second limit and meet the eight-second limit adopted on 1 January 2027.
          Neither run abandoned an update, and the slowest of 20 merges took 2,319 ms.
          The maintainer accepted this latency for the pilot so that production measurements can guide further tuning.
          [#1254](https://github.com/KimNorgaard/margit/issues/1254) tracks further improvements.
        - Pushes of 5,000 refs without commits, and of 1,000 commits into full leaves.
          [TestPerfReviewRefs](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/performance.md#creating-5000-branches) measured the first in 2,519 ms.
          [TestPerfReviewFullLeaves](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/performance.md#splitting-1000-full-leaves) measured the second in 19,118 ms.
        - A GC pass with 1.1 million live nodes, a day's dead nodes, 20 ms of store latency, 1 push per second and a pod restart during the pass.
          Record the pass time, the garbage left, the memory and the push p95.
          [One local run](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/performance.md#review-gc-cost) of `TestPerfReviewGC` on SeaweedFS took 15,467 seconds from the start of the first pass to the end of the second, restart included.
          It left none of the 432,000 seeded unreachable nodes.
          Another 139,351 nodes outside the current index remained, which the retention rules still keep.
          The sampled peak was 121.8 MiB of Go heap objects, and 227 MiB resident for a pod with its git processes.
          At 1 update per second, the p95 from due to accepted was 1,394 ms.
          Other local work overlapped part of the first pass, and no cloud store was measured.
          `BenchmarkWalk` in `internal/reviewindex` covers only a small tree in memory and doesn't replace this run.
        - The heap under concurrent pushes, and the cost of index hashing and repeated history walks (left open by PRs 892 and 888).
          [One local run](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/performance.md#heap-during-the-burst) of `TestPerfReview` with 20 writers sampled at most 9.3 MiB of Go heap objects per pod.
          That excludes other memory of the pod and its git processes.
          In the same run the p95 of an update was 12,061 ms, fetch, local commit and retries included, which misses the push criterion.
          The run didn't report how long `git push` itself took.
          [A later local run](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/performance.md#stages-during-the-burst) with 20 writers timed the stages at the client.
          The p95 was 6,343 ms for `git fetch`, 7,550 ms for an accepted `git push` and 12,083 ms for a whole update, which also misses the criterion.
          Its highest heap sample was 11.0 MiB.
          [Local benchmarks](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/performance.md#introduced-commit-cost), separate from `just perf`, measured the pack index check and repeated history walks.
          The check includes reading the indexes as well as hashing them, so its time isn't the cost of hashing alone.
          The benchmarks run one attempt at a time without server traffic and don't measure the heap, so they don't cover the full concurrent burst.
          [Three probed runs](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/performance.md#introduced-commits-during-the-burst) of `TestPerfReview` on Linux timed the pack index check and the history walks during the burst.
          The whole search took 59 to 65 ms per push attempt on average, retries included, and no call repeated its history walk.
          Retry calls hashed 5.16 to 5.22 GB of indexes per run, and those runs missed the former six-second limit.
- [x] **R3. Failure tests and formal model.** Cover the paths that cross several items.
  [#36], [#39], [#51], ADRs [0086], [0087], [0093] and [0094].
    - Needs S9, S14 and P3.
    - Evidence: PRs 1264, 1282, 1286, 1289, 1301 and 1302 for the tests, PRs 935, 1034, 1263 and 1303 and the pull request from branch `test/model-review-restores` for the formal model, and the tests below.
      Other items own the restore of a single review node (R4), the forge's pending operations after a restore (B5) and reconciliation (D7).
    - Held CAS: the `policy merge database restore` cases of `TestCrash` in `cmd/margit-store`, against a real store.
      The `undrained` case releases the CAS of a merge after a pod has started with a `restored-` marker, and expects it to commit.
      The `drained` case drops the CAS first, and expects an unchanged manifest.
      Both expect the new pod to refuse a delayed request for the merge.
      The restore of the database is simulated, because it changes nothing in the bucket.
    - Kills and lost replies of `review enable`: S9.
    - Kills and lost replies of a policy PUT, against a real store: the `policy put` cases of `TestCrash` that stop at the entry or the manifest CAS.
      The admin sends the same request again, and the rules commit once.
      After another change of the rules, the same request gets 409, also after a restart.
      The repository already has a policy, so they don't cover its first one, which raises the manifest version.
    - A policy PUT that races a merge, against a real store: the `policy put overtakes merge` and `policy merge overtakes put` cases of `TestCrash`.
      They hold the CAS of one pod until the other pod has committed.
      The merge then follows the new policy, or the PUT gets 409 and leaves the merge in place.
      PR 1264 has the races of a PUT with a push, a merge and another PUT against the fake store.
    - Signed hashes: `TestAttemptSignsRefPolicy` and `TestCommitSetRefPolicy` in `internal/wal` cover both hashes on every entry type that a writer signs.
    - Restores, against a real store: `TestReviewRestore` in `cmd/margit-store` restores a manifest or a bucket, each from before and after enabling, and starts a pod with a `restored-` marker.
      The pod refuses a delayed registration, approval, withdrawal, merge and cancellation without reading a review node, and `review enable` is refused too.
      None of them writes anything, also after a push and after a restart.
      Pushes work and leave the review state as it was.
      The `policy decide restore` cases of `TestCrash` also restore a manifest from after enabling and check registrations, approvals and withdrawals on two pods.
      The delayed requests are sent after the restore, so only the held CAS above covers a write that was already on its way.
      No test here rehearses the provider's confirmation.
    - Runs, with `-race` against an isolated VersityGW:
        - All 344 cases of `TestCrash`, and `TestReportCheckAcrossPods`, passed without a skip, with the final policy tests.
        - `TestReviewRestore` and the check that a refused merge reads no review node were added after that run.
          The 9 restore cases they affect then passed, which are the 4 of `TestReviewRestore`, the 3 `policy decide restore` cases and the 2 `policy merge database restore` cases.
          The other cases of `TestCrash` didn't run again.
        - No run used AWS S3 or GCS.
    - Mixed release test: `TestReviewAcrossReleases` in `internal/compat` runs release N, `v0.1.0-rc.2`, and the current code on one bucket, once with each of them doing the maintenance.
        - The current code enables review, sets a policy with an approval and a check, registers a pull request and reports the check.
        - `v0.1.0-rc.2` has to refuse a push to the protected branch, and a merge before the check and the approval are there.
          It then has to record the approval and commit the merge, and the current code has to return the same receipt.
        - After pushes through both, each has to clone and verify the compacted repository, and the review index has to be complete.
        - A pod of `v0.1.0-rc.2` must refuse to start with the new client file.
          The test checks this in the run where a different pod of the same release does the maintenance.
          Only the current build gets the grant and registers the first automatic version.
          The older pod pushes and compacts, then the current one reads the registration again and pushes.
          The test checks manifest version 5, the signed head and the complete review index after each push and after compaction.
        - The test stays on `v0.1.0-rc.2`, so it doesn't cover later pairs of adjacent releases, a manifest of version 3 or the published release N+1.
    - Formal model of review state and node GC: `just model`, which also runs the variants that have to violate a property.
        - Node GC, also after an abandoned `review enable`: `review/nodes`, `review/two-gcs` and `review/enable` ([bounds](../model/README.md#review-node-collection)).
        - A merge that races its cancellation, pushes or check reports: `review/merge`, `review/cancel` and `review/checks` (bounds of [merges](../model/README.md#merges-and-cancellations) and [checks](../model/README.md#required-checks)).
        - Approvals and withdrawals, and policy writes that race a merge: `review/approvals`, `review/policy` and `review/withdrawals` ([bounds](../model/README.md#approvals-and-the-ref-policy)).
        - Markers, restores and the gap in `through_seq`: `review/restore` and `review/restore-enable` ([bounds](../model/README.md#restores)).
          The variant `noDrain` commits a CAS that was sent before the restore, as the `undrained` case does.
        - Limits: each configuration has only some of these parts, so none combines node GC, a merge and a restore.
          Required approvals and a required check are modeled separately, so no configuration has a merge that needs both.
          The model leaves out who introduced a commit, which accounts may approve, and account suspension.
          A registration appears only as an operation that a restore stops.
          No variant breaks the check of the review hash or the ref policy hash on its own, which `TestGuardRead` and `TestGuardChecksRefPolicy` in `internal/wal` test.
          `just conformance` doesn't compare the Go code with the review parts.
- [x] **R4. Restore runbook.** Update [recovery.md](how-to/recovery.md), [the forge deployment guide](how-to/deploy-forge.md) and [the threat model](reference/threat-model.md), and rehearse the restore.
  [#36], [#39], ADRs [0086], [0087], [0093], [0094] and [0097].
    - Needs S9, S14 and P3.
    - Evidence: the pull request that checks this box, with three [local drills on 2026-12-29](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/recovery.md#what-is-tested).
        - A restore of only the database stopped without the confirmation, as ADR [0097] requires.
        - A restore of the database and two manifests gave both repositories a `restored-` marker and renewed both policies.
          Review stayed refused in the one that had it enabled, also after a restart.
        - A live review leaf was restored with the [procedure of ADR 0094](adr/0094-review-node-retention.md#repairs-and-backups), which [Restore a write-once object](how-to/recovery.md#restore-a-write-once-object) gives, and stayed, with maintenance held off.
    - Tests for unreferenced nodes: `TestReviewNodesRestoredWhileStopped` in `internal/gc` and the `review gc review restore drained` case of `TestCrash` in `cmd/margit-store` restore a node and expect it to stay.
      The `review gc review restore undrained` case holds a GC `DELETE` in the fault proxy across a restore, and expects the node to be lost.
    - Provider confirmation: whether AWS S3 and GCS give it is unverified, and [Stop storage for a restore](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/recovery.md#stop-storage-for-a-restore) says what their documentation covers.
      Without it, the operator doesn't restore.
    - Risk: [the rollout guidance at the time](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/deployment.md#review-markers) warned that a marker doesn't stop a write that was already sent, and [T3.18](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/threat-model.md#b3-pod-to-object-store) recorded that risk.
    - Limits: the drills ran on a local store, without a forge process or Kubernetes, and not in the whole order.
- [ ] **R5. Release N+1.** The first release with `review enable` and PUT of a policy.
  [#36], [#39], ADRs [0087] and [0093].
    - Needs R1, R2, R3, R4, S9, S14 and P3.
    - Done when the release is published, and its notes tell the operator to run every pod on N or later before enabling review or setting a policy.
      They also say that a repository with review or a policy can't go back to a release before N.
      This includes a repository that has only a policy, even an empty one, and so every repository after the [restore steps of ADR 0093](adr/0093-ref-policy.md#restore).
    - Automatic versions ([#1122]) can start in this release or a later one, which is then N+1 in ADRs [0112] and [0114].
      Before that release, the [mixed release test of ADR 0114](adr/0114-version-five-review-hash.md#consequences) has to pass with releases N and N+1 on one bucket.
      On 2026-12-30 both cases of `TestReviewAcrossReleases` passed locally with `v0.1.0-rc.2` and the current build on VersityGW.
      The run with a published N+1 is outstanding.
- [ ] **R6. Browser rollout.** Turn on the flags in the order of ADRs [0090], [0091] and [0092], and the reviewer routes of ADR [0084].
  [#51], [#721].
    - Needs R5, B3, B4, B6, B9, B13 and B14.
    - Done when [the forge deployment guide](how-to/deploy-forge.md) has the order, the ingress routes and how to turn merging off, and one deployment has followed it.
      Storage pods come before the forge, also for the reviewer routes, and approval before merge.
      The forge client keeps its credential and repositories while an operation is pending.
- [x] **R8. Release M.** The first release that reads and enforces required checks, and accepts neither a report nor a PUT with checks.
  [#40], ADR [0098].
    - Needs C3 and C4, and what R1 needs.
    - Evidence: M is release N, `v0.1.0-rc.2`, and R1 has the evidence of its publication.
      It accepts neither a report nor a PUT with checks.
    - Refusal: PR 1213, with the required checks case of `TestOlderReleaseRefuses` in `internal/compat`, which passed with the binary from `a122debf` that R1 describes.
      It runs `v0.1.0-rc.1` on a stored version 4 manifest with `review`, whose rule for `main` requires one check and no approvals.
      The source commit has a `success` from the named reporter, so the refusal doesn't come from a missing result.
        - Push: `v0.1.0-rc.1` answers 500 to `git push` and to the request that names `main`, and logs the manifest version as the reason.
          The ref policy of the current code refuses the same push.
          Both accept the request that names `main` in a repository with the same two branches and no policy.
        - Merge: `v0.1.0-rc.1` has no merge route, so it answers 404.
          The request is for a registered version, with the credentials of a person with an account and of the forge client.
          The current code commits the same request afterwards, and the test checks its receipt and `main`.
        - Bucket: after `v0.1.0-rc.1` stops, every object of the repository and every name, organization and audit event has the same content as before.
          The test doesn't detect a write that was undone or that repeated the same bytes.
          `v0.1.0-rc.1` still serves another repository in the bucket, and the current code then clones and verifies the protected one.
        - The result is only for `v0.1.0-rc.1`, not for a release before M that knows version 4 or has a merge route.
- [ ] **R7. Release M+1.** The first release that accepts reports and a PUT with checks.
  [#40], ADR [0098].
    - Needs C2, C5, R2, R3, R4, R8 and S9.
      M is N, so this is the same release as R5.
    - Evidence so far, for the restore test of ADR 0098: `TestRequiredChecksRestore` in `internal/transport/storageapi`, with an object store in memory.
      It restores a manifest with the largest policy and gives the repository a `restored-` marker.
      It then sends the GET result back, and expects a delayed `success` to be refused before and after that.
      A fast-forward push with a git client to the release branch is refused although every check required by that branch has a `success`, and works after an admin removes the checks.
      R4 owns the rehearsal of the runbook.
    - Done when the release is published, and its notes tell the operator to run every pod on M or later before using checks, and never to go back to before M.
      Before that, the [recorded `just perf` run](https://github.com/KimNorgaard/margit/blob/c409a4a0f1fe1c7180d3f567eb2893f9f17206be/docs/performance.md#check-report-cost) must cover 20 reports per push, the [formal model](../model/README.md) covers checks, and [the threat model](reference/threat-model.md) covers a leaked reporter token.
      [recovery.md](how-to/recovery.md) says that a restored branch with checks can't move until an admin removes them, and the restore test of ADR 0098 passes.
    - Formal model: `review/checks` races a merge with a delayed success and a newer pending ([model bounds](../model/README.md#required-checks)).

## Review tooling

- [x] **D10. CLI for status, approve and pull requests.** [#44], [#52], ADRs [0099], [0124], [0125], [0126], [0127] and [0128].
    - Evidence in `cmd/margit` for status and approval (PRs 1292 and 1308): `TestStatusChecks` and `TestApproveRetry`.
    - Reviewer listings and pull request reads (PRs 1288 and 1313): `TestReviewerCommands`, `TestPRList` and `TestPRView`.
    - `TestPRCommentIdentity`, `TestPRAssignmentRetry`, `TestPRClose`, `TestPREditStale`, `TestPROpenRetry`, `TestPRRefresh`, `TestPRMergeRetry`, `TestPRMergeStale`, `TestPRMergeCanceled` and `TestPRMergeRefused` cover writes with checked intent.
      [Spec 14 traceability](traceability/14-forge-api.md) lists the client tests for each refusal (FORGE-247).

## Deferred

The CLI work formerly listed here is complete ([D10](#review-tooling)).
The [WAL projector](how-to/deploy-forge.md#replay-repository-activity) (D4, [#49]) can rebuild repository activity without changing collaboration records.

[features.md](features.md) names protected refs, approvals and CI checks as what the first review workflow needs.
This checklist also includes reviewer search and assignment (D1, B8, B9 and B11).
The work below isn't needed for either.

| ID | Work | Milestone | State |
|---|---|---|---|
| D2 | Host baseline policy, [#35] | Reviewed changes | Needs its own decision (ADR [0093]) |
| D6 | [Withdrawal in the browser](https://github.com/KimNorgaard/margit/issues/1327) | None | Listed under [Later](features.md#later). The Storage API has a route for it ([#39], S13). No accepted ADR covers browser withdrawal |
| D7 | Review after a restore, [#39] | Reviewed changes | Refused until a new ADR defines reconciliation (ADR [0087]) |
| D8 | Rules for tags and commit signatures, [#36], [#37], [#47] | Reviewed changes, Git compatibility | [ADR 0134](adr/0134-required-ssh-signatures.md) covers SSH signer pins. Adding pins waits for N+1. Tags and other signatures need separate decisions |
| D9 | OpenFGA, teams, CODEOWNERS and admission webhooks, [#31], [#32], [#42], [#43] | Relationship-based access and policy | Scoped tokens are enough for the first workflow |
| D11 | Server-created merge commits, merge queue, reviewer-signed approvals and forks | None | Listed under [Later](features.md#later) |

[#31]: https://github.com/KimNorgaard/margit/issues/31
[#32]: https://github.com/KimNorgaard/margit/issues/32
[#35]: https://github.com/KimNorgaard/margit/issues/35
[#36]: https://github.com/KimNorgaard/margit/issues/36
[#37]: https://github.com/KimNorgaard/margit/issues/37
[#39]: https://github.com/KimNorgaard/margit/issues/39
[#40]: https://github.com/KimNorgaard/margit/issues/40
[#41]: https://github.com/KimNorgaard/margit/issues/41
[#42]: https://github.com/KimNorgaard/margit/issues/42
[#43]: https://github.com/KimNorgaard/margit/issues/43
[#44]: https://github.com/KimNorgaard/margit/issues/44
[#47]: https://github.com/KimNorgaard/margit/issues/47
[#49]: https://github.com/KimNorgaard/margit/issues/49
[#50]: https://github.com/KimNorgaard/margit/issues/50
[#51]: https://github.com/KimNorgaard/margit/issues/51
[#52]: https://github.com/KimNorgaard/margit/issues/52
[#53]: https://github.com/KimNorgaard/margit/issues/53
[#715]: https://github.com/KimNorgaard/margit/issues/715
[#717]: https://github.com/KimNorgaard/margit/issues/717
[#718]: https://github.com/KimNorgaard/margit/issues/718
[#719]: https://github.com/KimNorgaard/margit/issues/719
[#720]: https://github.com/KimNorgaard/margit/issues/720
[#721]: https://github.com/KimNorgaard/margit/issues/721
[#1122]: https://github.com/KimNorgaard/margit/issues/1122
[#1249]: https://github.com/KimNorgaard/margit/issues/1249
[#1427]: https://github.com/KimNorgaard/margit/issues/1427
[0074]: adr/0074-web-ui-architecture.md
[0076]: adr/0076-pull-request-versions.md
[0077]: adr/0077-storage-accounts.md
[0078]: adr/0078-forge-persistence.md
[0081]: adr/0081-caller-identity.md
[0082]: adr/0082-forge-profiles.md
[0083]: adr/0083-account-suspension.md
[0084]: adr/0084-reviewer-search-and-assignment.md
[0086]: adr/0086-approval-attestations.md
[0087]: adr/0087-review-storage.md
[0088]: adr/0088-checked-account.md
[0089]: adr/0089-review-index.md
[0090]: adr/0090-browser-review-actions.md
[0091]: adr/0091-browser-approval.md
[0092]: adr/0092-browser-merge.md
[0093]: adr/0093-ref-policy.md
[0094]: adr/0094-review-node-retention.md
[0095]: adr/0095-browser-reviewer-assignment.md
[0097]: adr/0097-reviewer-consent-after-restore.md
[0098]: adr/0098-required-status-checks.md
[0099]: adr/0099-forge-writes-after-restore.md
[0112]: adr/0112-automatic-pull-request-versions.md
[0114]: adr/0114-version-five-review-hash.md
[0124]: adr/0124-cli-forge-destination.md
[0125]: adr/0125-cli-approval-retry.md
[0126]: adr/0126-cli-pull-request-reads.md
[0127]: adr/0127-cli-write-destinations.md
[0128]: adr/0128-cli-write-retries.md
[0131]: adr/0131-gitea-commit-statuses.md
