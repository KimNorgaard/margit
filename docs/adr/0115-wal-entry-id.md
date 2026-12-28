# 0115. WAL entry ID for projection cursors

- Status: proposed
- Date: 2026-12-28
- Feature: [WAL projector to Postgres #49](https://github.com/KimNorgaard/margit/issues/49) and [PostgreSQL persistence for forge collaboration #719](https://github.com/KimNorgaard/margit/issues/719)

## Context

After a [restore](../prior-art.md#reconcile-different-restore-points), the sequence number in a projector's cursor can name a different entry.
[ADR 0078](0078-forge-persistence.md#migration-and-restore) therefore stores an entry identity with the cursor and requires a stable identifier from the WAL API.
The [WAL routes](../spec/13-storage-api.md#9-write-ahead-log) return none, and they hide some signed fields, so the identifier must not be computed from those.

## Decision

`WALEntry` gains two strings on both existing WAL routes, `entry_id` and `repository_id`, the signed `repo_id` of the entry.
The server fills both from the `SignedEntry` that `wal.Read` accepted, and verification and authorization don't change.

- `entry_id` is `v1:` and the lowercase hex SHA-384 of the `value` of every signature in the `SignedEntry`, in stored order.
  Each value follows its length as 4 big-endian bytes.
- All signatures count, including those that `Verify` skips, so every entry the API returns has an ID and trusted keys don't affect it.
- The input has no payload, and the server neither returns nor logs a signature value.
- Compaction, key rotation and endorsements don't change the stored entry, so they keep the ID.
- Any change to the sequence of values gives another ID, even if the payload is the same.
  The projector treats that as an identity mismatch, so even reordered signatures block the repository's collaboration operations and require reconciling its recorded merges and registrations before the projection is rebuilt.
- The bytes behind `v1` never change, and another derivation needs a new version and an ADR.

The projector stores `repository_id`, `seq` and `entry_id` in the transaction that ADR 0078 requires.
It reads the entry at its cursor before it applies newer ones.

| Answer | Projector |
|---|---|
| Same repository ID and entry ID | Continues |
| Same repository ID, different `v1` entry ID | Handles an identity mismatch as ADR 0078 requires |
| 404, then `GET {repo}/wal?limit=1` returns the same repository ID and a `seq` below the cursor | Handles a rewind as ADR 0078 requires |
| Anything else, such as only a 404, another repository ID, a missing field or an unknown version | Keeps the cursor, applies nothing and reports the failure |

A 404 alone proves nothing, because a missing repository gives one too.
The list starts at the head, so its first entry shows the repository and its head sequence in one answer.

## Alternatives

- **A hash of the `SignedEntry` or the signed message** covers the hidden fields.
- **The object key or its ULID** isn't signed, so nothing ties the ULID to the entry.
- **Only the signatures that `Verify` accepted** would tie the ID to the trusted keys and the release.
- **A random ID in `Entry`** changes the signed format, and existing entries would have none.

## Consequences

- The API change is additive, no bucket format changes, and existing entries need no migration.
- Every storage pod must run a release with both fields before the projector is turned on.
- An equal ID says nothing about other entries, and a restore can happen between two requests, which the projector's design must handle.
- The implementation updates `openapi.json`, Spec 13, its traceability rows, the architecture and the planned design.
- Tests cover a fixed vector, reordered and extra signatures, and equal IDs on both routes, across compaction, key rotation and endorsed revocation.
  They also cover replay past an entry with extra signatures, a different entry at the same `seq`, hidden fields and every row of the table.
