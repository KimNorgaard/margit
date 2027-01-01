# 0138. Replay repository activity after a restore

- Status: proposed
- Date: 2027-01-01
- Feature: [WAL projector #49](https://github.com/KimNorgaard/margit/issues/49) and [forge persistence #719](https://github.com/KimNorgaard/margit/issues/719)

## Context

[ADR 0078](0078-forge-persistence.md) separates rebuildable indexes from collaboration records.
[ADR 0115](0115-wal-entry-id.md) identifies one entry at the cursor.
A [restore](../prior-art.md#reconcile-different-restore-points) between that check and the next read can mix two histories.
A rebuild must preserve the [ownership of collaboration records](../principles.md#one-source-of-truth) and any outstanding block on them.

## Decision

`margit-forge project` runs once for one configured repository ID and name.
It uses a dedicated PostgreSQL role and a repository-scoped read token for the [Storage API](../spec/13-storage-api.md#9-write-ahead-log).
It never reads the bucket or writes collaboration tables.
Git and [lightweight browsing](../concepts/architecture.md#why-storage-and-the-forge-are-split) have no dependency on it.

### State in PostgreSQL

- In `margit_projection`, key ref updates by repository ID, sequence and position in the entry.
  Store raw ref bytes and old and new object IDs.
  The index can lag and never decides access, admission or merge outcomes.
- A control row per repository holds a generation, state, replay target and applied cursor.
  Both positions use the repository ID, unsigned sequence and entry ID of ADR 0115.
  Reserve `enroll`, `block`, `rebuild`, `open` and `remove` for the `forge_operator` role.
  Enrollment, blocking and rebuild each assign a never reused ULID as generation.
  Each transition locks the row and checks its expected state and generation.
  Restrict projector updates to database functions that enforce the transitions below.
  The serving role can only read.
- Before enrollment upgrade every storage pod to serve entry IDs and every forge pod to check the block.
  Drain collaboration and list enrolled IDs on every forge pod independently of PostgreSQL.
  Enroll in `rebuilding` with a fresh generation and no positions.
- Deny collaboration if enrollment configuration and row presence disagree.
  Enrolled repositories admit collaboration requests and jobs only in `open` with both positions.
  On missing state or failed checks return 503 or defer the job.
  Omit unavailable repositories from cross-repository results and indicate incomplete results.
  A database failure disables only the affected section of the front page.
  Already admitted work can finish.

### Replay

1. In `internal/forge/projector`, use `pkg/client` and `CheckCursor` to validate each present position at startup.
   Stop on `blocked`.
   Persist the WAL head as target before reading windows, replacing a target only after reaching and rechecking it.
   Never regress the target.
1. Read ascending windows of up to 100 entries with the newest-first WAL list.
   Below the target send the window's last sequence plus one as `cursor`.
   Halve short windows and retry from the same start down to one entry.
   Fetch the target separately by sequence.
   Require the configured repository ID, contiguous sequences and valid entry IDs.
1. Recheck each present position after each fetch, including a 404 or 422.
   On an ambiguous answer report failure and apply nothing from the window.
   On `Mismatch`, `Rewind`, a different valid target ID or a lost position in `open`, stop replay and call the projector’s conditional block function.
   It blocks if the generation still matches, even if the cursor advanced.
   Alert on failure to persist the block and retry until durable or superseded.
1. Lock the row and discard work if any field changed since reading it.
   Apply the window in sequence order and advance the cursor in one synchronous transaction, even for entries without ref updates.
   Use the same lock and comparison to set targets.
   After a lost reply restart from the durable state.

### Restore

- Equal IDs cannot prove the whole prefix.
  For both planned restores and detected history changes stop and drain collaboration and projector runs.
  Follow the [full restore procedure](../how-to/recovery.md#order-of-a-manifest-bucket-or-database-restore), including provider confirmation, fresh markers, reviewer and CSRF reset and policy renewal.
  Block affected repositories with fresh generations before restarting workers.
- After reconciliation the operator replaces the generation, clears only derived rows and positions and sets `rebuilding` in one transaction.
  Replay from one with collaboration still blocked.
  The operator confirms reconciliation before opening.
  The open function requires `rebuilding` with equal, present target and cursor in that generation.
- To unenroll, drain collaboration and projector runs and finish any outstanding restore and reconciliation.
  Require operator confirmation and remove the ID from all pods before removing the control and derived rows together.
  Keep collaboration stopped until all pods agree.

## Alternatives

- A cursor alone cannot distinguish an empty index from one cleared during recovery.
- Replaying into collaboration tables could overwrite discussions that storage cannot reconstruct.

## Consequences

- The opt-in schema and command are additive.
  Enrolled repositories require a control read and cannot roll back to an unaware forge.
  No bucket format or Storage API changes.
- Test races, lost replies, rewind and same-sequence replacement, including a restore followed by a crash or 404 between reads.
  Verify restore fences before reopening.
- Each page walks checkpoints from the head, so rebuild cost can grow quadratically.
  Before enrollment measure a full replay against the recovery time budget, including byte-limited pages.
  Repeat periodically and alert before the budget is exhausted.
  Leave repositories outside the budget unenrolled.
  Run two complete rebuilds and compare the index and all collaboration rows.
  Verify grants, blocked requests and workers, and Git and browsing during database loss.
