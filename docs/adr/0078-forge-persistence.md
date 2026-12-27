# 0078. PostgreSQL owns forge collaboration data

- Status: accepted, PostgreSQL's ownership of the approval operation ID for browser approval superseded by [0091](0091-browser-approval.md), the rule in "Migration and restore" that storage rejects pre-restore requests, only for browser reviewer assignment, superseded by [0095](0095-browser-reviewer-assignment.md), and only for `POST` and `DELETE {repo}/reviewers/self`, superseded by [0097](0097-reviewer-consent-after-restore.md), and only for the routes that need an intent value, except for merges, superseded by [0099](0099-forge-writes-after-restore.md), the result that a retry returns, only for the description fields and the state of an edited pull request, and the rule in "Migration and restore" that storage rejects pre-restore requests, only for edits of a description, superseded by [0105](0105-pull-request-description.md), who requests, authors and resends a version, only for automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md)
- Date: 2026-12-22
- Feature: [PostgreSQL persistence for forge collaboration #719](https://github.com/KimNorgaard/margit/issues/719)

## Context

The [planned forge](../planned-design.md#forge) rebuilds PostgreSQL from the storage WAL.
Git history cannot tell us what a reviewer wrote or which username a user chose.
[Restoring the bucket](../prior-art.md#reconcile-different-restore-points) can also put a different entry at a sequence the forge has already processed.
We need one owner for each fact and a recovery procedure that works when either store is ahead.

## Decision

Accept this decision only after [ADR 0077](0077-storage-accounts.md).

### Ownership and availability

| Owner | Durable facts |
|---|---|
| Storage | Git objects and refs, accounts and bindings, access decisions, enforceable approvals, required check results and committed ref updates |
| Forge PostgreSQL | Profiles and handles, pull requests, immutable comparison versions, discussion threads, comments, operation IDs and pending requests |

- Only `cmd/margit-forge` uses PostgreSQL.
  The new `internal/forge` packages reach storage through `pkg/client`.
  [Git and repository browsing](../architecture.md) start and run without a database.
  When configured collaboration loses its database, return 503 for affected operations.
  Never start with an empty replacement or fall back to anonymous access.
- Key profiles by storage account ID.
  Scope pull requests by immutable repository ID.
  Use forge-generated ULIDs for requests and versions, independent of WAL sequences.
  Store the author account ID and acting subject, full refs, both tip OIDs and merge base with each version.
  Storage authenticates the caller and authorizes access before the forge exposes or changes repository data.
- The [projector #49](https://github.com/KimNorgaard/margit/issues/49) owns only derived indexes and cursors.
  Isolate them in a separate schema with no projector write access to collaboration tables.
  No cached row grants access or satisfies admission.
- For independent review, storage records the authenticated opener at creation and binds each reviewable version to that opener, repository, pull request, refs and OIDs.
  Storage verifies the tips and account itself.
  Reject conflicting registrations and refuse approvals and merges until registration succeeds.
  These immutable admission facts survive database loss.
  PostgreSQL owns the discussion and which version the forge presents.

### Writes and retries

- Commit a collaboration change, its caller-scoped idempotency key, request digest and result in one PostgreSQL transaction.
  Enforce uniqueness in the database.
  Acknowledge only after durable commit.
  After a lost reply, check access again and retry with the same key.
  Reject a different payload under that key.
- For a merge, commit a pending operation against one open version first.
  Block competing merges, close and refresh while pending.
  Send its stable operation ID and expected tips to storage outside the transaction.
  Storage alone checks admission and commits the ref update with evidence of that operation.
- On timeout or database loss, keep the operation pending.
  Recovery asks storage to resolve or cancel the ID atomically with respect to merge.
  Return the committed result or persist a terminal refusal even if the request has yet to arrive.
  Never release the pending version on absence or timeout alone.
  Bind each result to repository, pull request, version, actor and expected tips.
  Expose results by ID and by repository so recovery can find operations missing from an older database backup.
  [The workflow proposal](https://github.com/KimNorgaard/margit/pull/714) must define durable deduplication, outcome lookup and caller authority before merge ships.
  Never replay an approval or check from a database row.

### Migration and restore

- Apply versioned SQL migrations under a single migrator lock.
  Commit each transactional step and its schema version together.
  Refuse collaboration on an incompatible schema.
  Test interrupted upgrades and simultaneous starts on populated supported versions.
- Back up the collaboration schema, migration history, constraints and sequences separately from the bucket.
  Restore into an empty database, stop on any error and verify relationships and new inserts.
  A missing backup loses collaboration history even with an intact bucket.
- Before restoring either store, including a single manifest, operators stop affected collaboration writes and drain in-flight operations.
  Keep them blocked until storage rejects pre-restore requests, including delayed requests whose cancellation records were rolled back.
  The storage protocol needs a new, non-reused operation epoch after restore.
  Reconcile account and repository IDs, version commits and operation outcomes before reopening affected records.
  Preserve unmatched discussions and withhold them when ownership or access is uncertain.
  Mark missing comparisons unavailable.
  Report orphaned storage operations and keep disputed results blocked for operator reconciliation.
- Rebuild projections from verified WAL history.
  Store repository ID, sequence and entry identity with each cursor in the same transaction as the derived changes.
  On rewind or identity mismatch, block that repository's collaboration operations, reconcile recorded merges and registrations, then rebuild its projection.
  Do not present an unconfirmed merge as successful.
  Test replacement at the same sequence and two complete rebuilds without changing collaboration records.

## Alternatives

- Recording discussions in the storage WAL couples every comment to the Git write path.
- Reconstructing discussions from Git loses user-authored data.
- A transaction spanning both stores would make storage depend on the forge database.

## Consequences

- This narrows the bucket durability rule in [One source of truth](../principles.md#one-source-of-truth) to storage writes.
  Update the principles and planned design before implementing writes.
  Revise #714 to remove WAL-owned pull requests, versions and comments.
- The [WAL API](../spec/13-storage-api.md) needs a stable entry identifier for replay.
  Registration, operation evidence, cancellation and recovery need additive storage formats and API contracts before implementation.
  Deploy compatible readers before writers and refuse operations on pods without enforcement support.
  Collaboration adds a database and backup requirement only for operators enabling it.
- Test database loss before and after commit, a storage success followed by a forge crash, and restores in both orders.
  Race cancellation against delayed delivery and restore a database missing a pending operation.
  Verify Git and lightweight browsing during a database outage.
