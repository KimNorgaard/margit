# 0087. Review storage

- Status: accepted, the registration path and caller credential for first and later versions for browser pull request forms superseded by [0090](0090-browser-review-actions.md), the caller's token for browser approval superseded by [0091](0091-browser-approval.md), the caller's token and forge credential on the merge request for browser merges superseded by [0092](0092-browser-merge.md), schema version 3 for a manifest with `review` and version 2 for one without it, in a repository with a ref policy, superseded by [0093](0093-ref-policy.md), the rules in "Index" that GC deletes nodes that the current tree doesn't name once they are older than 7 days, and no nodes of a repository whose whole tree it can't read, superseded by [0094](0094-review-node-retention.md), the rule in "Operations" that a request names the marker, only for reading check results, superseded by [0098](0098-required-status-checks.md), the caller's token being optional in "Operations", only for merge cancellations, superseded by [0101](0101-forge-cancellation-actor.md), and only for get and list of merge receipts, superseded by [0108](0108-merge-receipt-credentials.md), who requests, authors and resends a later version, and the lookup of the registration after a lost reply, in "Operations", only for automatic versions, the contents of the client file in "Forge credential", only for the list `automatic_versions`, and schema version 3 for a manifest with `review`, in a repository with an automatic version, superseded by [0112](0112-automatic-pull-request-versions.md)
- Date: 2026-12-23
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39), [Forge API #50](https://github.com/KimNorgaard/margit/issues/50) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)

## Context

[ADR 0076](0076-pull-request-versions.md) requires a storage decision before any pod writes a registration, an approval or a merge.
[ADR 0086](0086-approval-attestations.md) adds that storage must find introducers, approvals and ref movements without walking the WAL.
The manifest is capped at 2 MiB, so it can't hold these records, and WAL entries name no account.
A restore can drop introducers and withdrawals, and a restarted pod can't tell that it happened.

## Decision

Everything below is new unless it links to an existing document.
Review storage is off by default and enabled per repository.
A restore ends review in the affected repositories, and this release has no way to turn it on again.

### Formats

- `Manifest.review` holds the repository's marker, `through_seq` and one `ObjectRef` to the root of an index.
  `through_seq` is the last `seq` up to which the index is complete.
- `margit-store review enable` sets `through_seq` to the `seq` of its own commit.
  Every later commit, whatever its type, updates the index and sets `through_seq` to the new `seq` only if both of these hold.
    - `through_seq` equals `seq` in the manifest that the commit replaces.
    - The pod's [marker](#marker) for the repository isn't a `restored-` marker.
- Any other commit leaves `Manifest.review` as it is.
  The gap between `through_seq` and `seq` then stays forever, because no later commit meets the first condition.
- A manifest with `review` has `schema_version` 3.
  Older pods refuse it, so none can push without recording introducers.
  Other repositories stay at version 2.
- `Entry` gains the actor's account ID and `review_sha384`, a hash of `Manifest.review` in a fixed byte form like the [state hash](0052-signed-state-hash.md#state-hash).
  `wal.Guard` refuses a version 3 manifest whose head entry has no matching hash.
  The existing signatures therefore cover the whole index.
- `Entry` gains the bodies `RegisterPullRequest`, `RegisterVersion`, `Approve`, `Withdraw` and `CancelMerge`.
- A merge is a `Push` body with a new `merge` field, so existing readers still see the ref update.

`Push.merge`, `CancelMerge` and the receipt of either hold the full binding.
It consists of the operation ID, request digest, marker, forge client ID, repository ID, pull request ID, version ID, both full refs, both expected tips, merge base, and the actor's account ID and subject.
`Approve`, `Withdraw` and their receipts also name the pull request ID and the version ID, because a version ID is unique only within its pull request.

### Index

The index is a copy-on-write B-tree of immutable nodes of at most 16 KiB, stored under `repos/<id>/review/<ulid>`.
Records are sorted by kind and key.

| Kind | Key | Value |
|---|---|---|
| Introducer | Commit OID, account ID or `unattributed` | `seq` of the first push that recorded it |
| Ref | SHA-384 of the full ref name | `seq` of its last update or deletion |
| Pull request | Pull request ID | Opener's account ID and subject, both full refs, first version ID |
| Version | Pull request ID, version ID | Author's account ID and subject, both tips, merge base, `seq` |
| Approval | Pull request ID, version ID, reviewer's account ID | Subject, token ID, credential issue time, `seq` |
| Withdrawal | Pull request ID, version ID, reviewer's account ID | Who withdrew it, `seq` of the latest one |
| Operation | Forge client ID or caller's account ID, operation ID | Full binding, or approval or withdrawal values with the pull request ID and version ID, outcome, `seq` and entry key |

The operation key leaves out the pull request ID, so reusing an operation ID for another pull request is a conflict.

- A commit uploads the changed nodes under fresh ULIDs, then the WAL entry, then sends the manifest CAS.
  One CAS therefore commits the ref update, the records and the receipt.
- Each CAS attempt computes introducers and the index again from the manifest it replaces.
  It downloads packs it lacks or returns `ErrConflict`.
- A push records its account for each commit it introduces.
  It records `unattributed` if it has no human account, or if the repository already had the commit without a record.
  Compaction keeps unreachable commits, so this also finds commits from before enabling.
- Storage refuses a push that introduces more than 1,000 commits before it sends the CAS.
  The count includes commits that already have a record, because their new introducer must be recorded too.
  Each CAS attempt counts again, because a concurrent branch deletion can raise the number, and a retry over the limit returns `ErrConflict`.
  The limit doesn't apply to a push that leaves `Manifest.review` as it is.
- A version is stale if either ref has a later `seq` than the version.
- A lookup reads one path in the tree or a bounded range.
  A version has at most 1,000 proposed commits, 2,000 introducer records and 100 approvals.
  Storage refuses the registration, approval or merge that exceeds a limit, but never a withdrawal.
- A missing record, a missing or damaged node, or a `through_seq` other than `Manifest.seq` means refusal.
  Only [reads of merge receipts](#operations) ignore `through_seq`.
- A push fails if it can't read a node it must change.
  [Restore the node](../recovery.md#restore-a-write-once-object) from a backup, or give the repository a `restored-` marker.
- GC deletes nodes that the current tree doesn't name once they are older than 7 days.
  If it can't read the whole tree, it deletes no nodes of that repository.
  `margit admin verify` checks every node.

### Operations

The routes are under `/-/api/v1/repos/{org}/{repo}/review/`.
Every request names the repository ID, and storage compares it.
Every request except get and list of merges also names the marker, which must equal both the pod's marker and the one in the manifest.
Get and list of merges return receipts from before a restore too, each with the marker that its operation committed under.

| Operation | Caller's token | Forge credential |
|---|---|---|
| Register a pull request with its first version | Human account with `Write` | Required |
| Register a later version | Human account with `Write` | Required |
| Approve or withdraw | As in ADR 0086 | Not needed |
| Merge | `Write` | Required |
| Get a registration | `Read` | Required |
| Get, list or cancel this client's merges | Not needed | Required |

- Registering a pull request refuses an ID that exists with other values and takes the opener from the caller's token.
  The forge calls it only for a pull request that it created with a pending registration.
- Registering a later version refuses an unknown pull request, so a refresh never makes an unregistered one eligible.
  It can't change the opener or the refs.
- Both check the tips and the merge base against the manifest they replace.
- After a lost reply, the forge gets the registration by its exact IDs and continues only if every value matches.
  Only the same account can send it again.
- Approve, withdraw, merge and cancel carry an operation ID that the client persisted first.
  The same ID and digest return the recorded receipt and change nothing, after storage has checked the caller and the marker again.
  Another digest is a conflict.
- A merge receipt returns the full binding, the outcome, the `seq` and the entry key.
  The forge completes a merge only if all values match its pending operation.
- Cancel names the full binding and commits a `cancelled` receipt.
  If the merge committed first, cancel returns that receipt.
  A merge that arrives after the cancel gets `cancelled`.
- A refused merge leaves no receipt, so the forge cancels it before it releases the reservation.
- After a lost CAS, storage evaluates every rule again on the newer manifest.

### Forge credential

- `serve -forge-clients-file` lists each client's ID, one or two SHA-384 digests of its random 32-byte secret, and its repository IDs.
- The forge sends its ID and secret in the `Margit-Forge-Client` header.
  The secret must differ from every other forge secret.
- To rotate, add the new digest, switch the forge and remove the old digest, with a rollout of storage for each change to the file.
  After a leak, replace the digest at once.
  The client ID stays, so earlier receipts stay readable.

### Marker

- `serve -review-markers-file` maps repository IDs to markers.
  The operator keeps the file outside the bucket and the forge database, with the deployment configuration.
- A marker is `initial-<ulid>` or `restored-<ulid>`, and it is the operation epoch of ADR 0076.
- `margit-store review enable` copies an `initial-` marker from the file to the manifest.
  It refuses a `restored-` marker and a repository that already has `review`.
  It needs [accounts](0079-storage-account-directory.md) and `-confirm-never-restored`, because margit can't detect an earlier restore.
- Before every CAS of a review operation, storage compares the marker it read at startup with the one in the manifest.
  If either is missing or they differ, it refuses registrations, approvals, withdrawals, merges and cancels.
  This needs no request to another service.

### Restore

This applies to a restore of one manifest, the bucket or the forge database.
A bucket restore affects every repository in it, and a database restore affects every enabled repository.

1. Stop the affected collaboration writes and drain them ([ADR 0078](0078-forge-persistence.md#migration-and-restore)).
1. Stop every storage pod and every other writer to the bucket, such as `margit-store` commands, and wait until all have exited.
1. Get confirmation from the object store's provider, or from whoever runs the store, that no write sent before then can still land.
   This also applies when only the database is restored.
   Exited pods, elapsed time, an unchanged manifest and revoked credentials don't prove it.
   Without the confirmation, don't restore, and keep every pod stopped.
1. Give every affected repository a new `restored-` marker in the file, even if review was never enabled there.
   Never use a marker again or go back to an earlier one.
1. Restore, and don't edit the restored manifest.
1. Start every pod with the new file.

- The marker can't stop a CAS that was already sent, because storage compares markers before it sends one.
  A merge CAS can land after its pod exits ([ADR 0010](0010-wal-write-path.md#push)), and a database restore leaves the manifest version that it expects.
- No command writes a `restored-` marker to a manifest, so the markers never match again.
  Every approval from before the restore is stale, and storage refuses delayed requests that reach it.
- Clones, fetches and direct pushes keep working.
  Under a `restored-` marker, no commit reads or changes the index, so the first one leaves a [gap](#formats) that no later commit closes.
  Review then stays refused even if someone puts the old marker back.
- The forge can still get and list merge receipts, because those reads compare no marker and ignore the gap.
  It compares the marker in a receipt with that of its pending operation, never with the current one.
  Sending the merge again is refused, even if it has a receipt.
- A committed receipt proves its merge, but a missing one proves nothing, so that operation stays blocked.
- The refusal in [ADR 0086](0086-approval-attestations.md#after-a-restore) stays until a new ADR defines reconciliation.
- A rollback without these steps is unsupported.
  A restarted pod can accept it unnoticed ([ADR 0052](0052-signed-state-hash.md#what-stays-undetected)) and then count a withdrawn approval or miss an introducer.

### Rollout

Release N reads and writes version 3 but can't enable it.
Release N+1 adds `review enable`, which the operator runs only when every pod is on N or later.
An enabled repository can't go back to a release before N.

## Alternatives

- Records in the manifest or in checkpoints grow without a bound or need a walk of the chain.
- One object per record at a fixed key can't commit together with the manifest CAS.
- A database adds a dependency and a second place that can disagree with the WAL.
- A record of every commit in a second bucket could support reconciliation, but every push would then depend on that bucket.
- A marker in the bucket is rewound by a bucket restore.

## Consequences

- The manifest, WAL, bucket layout and Storage API change.
  Only enabled repositories break older pods.
- An enabled repository refuses pushes that introduce more than 1,000 commits.
  Import a large history before enabling review, or push it in parts.
- A restore stops all Git access until the provider confirms the drain, and can't proceed on a store whose provider never does.
  Whether AWS S3 and GCS give this confirmation is unverified.
- After a restore, a ref that requires independent review can't move while that rule applies.
  [Ref policy #36](https://github.com/KimNorgaard/margit/issues/36) must take this into account.
- Pushes to an enabled repository send more store requests, and a retry can download packs.
  The cost is unmeasured.
- Update the specs, architecture, threat model, formal model and [restore runbook](../recovery.md#restore-a-manifest) with the implementation.
- Before release N+1, add a `just perf` test with 100,000 introducer records, 1,000 pull requests and 20 ms of store latency.
  Measure pushes from 20 concurrent writers, a push, an approval and a merge of 1,000 commits, and a GC run.
  Pushes must meet the [push criterion](../performance.md#scale-targets), and the merge must finish within the 60-second commit bound.
- Test the cases in ADR 0076 and ADR 0086, except reconciliation, and add these.
    - Kill a pod before and after each upload and the CAS, and lose the reply to each operation.
    - Change each value of a merge binding, and expect a conflict on retry.
    - Refresh an unregistered pull request, and register an existing one as another account.
    - Race cancel against merge, and deliver a merge after its cancellation.
    - Use a forge credential for another repository, another client's merge, a Git request and an approval.
    - Restore a manifest from before and after enabling, the bucket and the database, and expect pushes to work and review to stay refused.
      Deliver a delayed operation and run `review enable`.
    - After a restore, commit a push, a visibility change and a default branch change, each as the first commit in its own run.
      Put the old marker back, commit each type again and compact.
      Expect `through_seq` to stay unchanged and review to stay refused.
    - Hold a merge CAS in the fault proxy until its pod has exited, restore only the database and release the CAS.
      Expect it to commit despite the new marker, which shows that the drain is needed.
      Repeat with the CAS drained before the restore, and expect a delayed merge request to be refused.
      Rehearse the runbook without the provider's confirmation, and expect it to stop before the restore with every pod stopped.
    - Get and list a merge receipt after a restore, before and after the first commit, and expect it with its original marker.
      Send that merge again and expect a refusal, and expect an operation without a receipt to stay blocked.
    - Introduce a commit as Alice and delete its branch, then push it as Bob with 1,000 other new commits.
      Expect a refusal before the CAS and an unchanged manifest.
      Push it as Bob with 999 others, open a pull request with only that commit, and expect both accounts to be excluded.
    - Race a push that introduces 1,000 commits against a branch deletion that raises the number, and expect the retry to be refused.
    - Register the same version ID in two pull requests, then approve and withdraw in one, and expect no effect on the other.
      Reuse an operation ID across the two, and expect a conflict.
    - Exceed each limit of a version, and expect withdrawals to succeed.
    - Run a release before N against an enabled repository, and expect a refusal.
    - Run GC during commits and reads, and fuzz the node decoder.
