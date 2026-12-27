# 0035. Storage API WAL and audit read

- Status: accepted, the `storageapi.proto` messages and times as `google.protobuf.Timestamp` superseded by [0038](0038-storage-api-openapi.md), WAL read returning `actor` unchanged, only for merge cancellations, superseded by [0101](0101-forge-cancellation-actor.md), and only for the registration of automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md)
- Date: 2026-12-13
- Feature: Storage API (phase 1), [#29](https://github.com/KimNorgaard/margit/issues/29)

## Context

Every repository change is a signed WAL entry, and every host action is a signed audit event ([Spec 5](../spec/05-wal.md), [Spec 11](../spec/11-audit-log.md)).
Today only a holder of bucket credentials can read either.
Spec 11 lists the API that lists and reads audit events as not specified yet.
[ADR 0033](0033-storage-api-foundation.md) fixed the API's conventions and wrapper, and #29 decided that WAL read needs an authenticated principal with `Read`, even on a public repository, and that audit read needs `host:admin`.

Three facts shape the design.

- A repository's entries are found through the manifest and the checkpoint chain, never by listing ([Spec 5](../spec/05-wal.md#2-the-log)).
  The event bridge already walks that chain and verifies each entry with `wal.Read` ([ADR 0024](0024-webhooks.md)), and compaction keeps every committed entry on it ([ADR 0029](0029-compaction-and-gc.md)).
- Audit events are found only by listing `audit/` ([Spec 11](../spec/11-audit-log.md#8-listing-and-retention)), and they are never deleted.
  `objectstore.Lister` lists a prefix from its start, so a page deep in a large log would list everything before it.
- Anyone with write access to the bucket can put a junk object under `audit/`.
  A WAL entry is reached through a manifest that records its size and hash, so a bad entry means damage, not an injected object.

## Decision

### Endpoints

| Method and path | Check | Returns |
|---|---|---|
| `GET /-/api/v1/repos/{org}/{repo}/wal` | Authenticated, `Read` on the repository | A page of entries, newest first |
| `GET /-/api/v1/repos/{org}/{repo}/wal/{seq}` | Authenticated, `Read` on the repository | One entry |
| `GET /-/api/v1/audit?since=` | `HostAdmin` on the host | A page of events, oldest first |
| `GET /-/api/v1/audit/{id}` | `HostAdmin` on the host | One event |

- A route gains an `authenticated` flag in the route table.
  The wrapper answers an anonymous request to such a route with 401 right after authentication, before the lookup, so the answer doesn't depend on the repository.
  WAL entries name subjects, token IDs and request IDs, which a public repository's readers need not see.
- Audit routes use the host resource kind of ADR 0033.

### WAL entries

- The list starts at the manifest the wrapper read and walks `Manifest.entries`, then the checkpoint chain, newest first.
- `limit` and `cursor` work as in ADR 0033.
  The cursor is the sequence number to continue below, as decimal, and the server walks the chain from the manifest to find it.
  A cursor that isn't an integer from 1 to the manifest's `seq` is 422.
- `{seq}` is a decimal from 1 to the manifest's `seq`, and is otherwise 404.
- Every entry is read with `wal.Read`, which checks the size and hash its descriptor records, both signatures and the repository ID and sequence number.
  A failed check, or a gap in the chain, fails the request with 500 and is logged, as the event bridge treats it.
- `storageapi.Config` gains `Verifier`, the `signing.Verifier` that serve gives the event bridge.

### Audit events

- The list returns the objects under `audit/` in key order.
  For events, that is ULID order, which is time order, oldest first.
- `since`, an RFC 3339 time, starts the list at the first event in its millisecond or later, because a ULID holds milliseconds.
  So a page can begin with events from earlier in that millisecond.
  A `since` before 1970 starts at the beginning, and one that doesn't parse is 422.
- The cursor is the key, without `audit/`, of the last object returned, whatever that key is, and the next page lists from just after it.
  A cursor takes precedence over `since`, and `Link` carries only the cursor.
- Every object is read with `audit.Read`, which checks the size, both signatures and the ID ([Spec 11](../spec/11-audit-log.md#7-reading-an-event)).
- An object that fails one of those checks, which `audit.Read` reports as `audit.ErrCorrupt` or `signing.ErrSignature`, appears in the list as an entry with its key, without `audit/`, as `id`, `corrupt: true` and nothing else.
  So a junk object, at any key, can't stop audit reads, and an operator sees that it is there.
- Any other error, such as a store error while reading the object or the key set, fails the request with 500, so a valid event is never shown as corrupt.
  An object that disappears between the list and the read also fails the request, because events are never deleted.
- `GET /-/api/v1/audit/{id}` answers a corrupt object the same way, with 200 and `corrupt: true`.
  `{id}` must be a ULID, and is otherwise 404, so a corrupt object at a key that isn't a ULID shows only in the list.
  A ULID with no object is 404.

### Listing from a key

`objectstore.Lister` gains a start key.

```go
// ListAfter is List without a delimiter, starting after the key after.
ListAfter(ctx context.Context, prefix, after string) iter.Seq2[Entry, error]
```

- S3 passes `StartAfter`, and GCS passes `StartOffset` and skips a key equal to `after`.
- The fake store and the fault proxy implement it, and the conformance suite tests it on every backend.
- Spec 2 gains the requirement.
- The repository list of ADR 0033 keeps listing from the start.
  Moving it onto `ListAfter` is a separate change.

### Responses

```proto
// storageapi.proto, margit.storageapi.v1
message WALEntry {
  uint64 seq = 1;
  google.protobuf.Timestamp time = 2;
  string actor = 3;
  string actor_token_id = 4;
  string request_id = 5;
  repeated string key_ids = 6;   // the keys that signed the entry
  oneof body {
    WALPush push = 16;
    WALCreateRepository create_repository = 17;
    WALSetDefaultBranch set_default_branch = 18;
    WALSetVisibility set_visibility = 19;
  }
}

message WALRefUpdate {
  string ref = 1;
  bytes ref_raw = 2;
  string old_oid = 3;   // empty for a new ref
  string new_oid = 4;   // empty for a deleted ref
}

message WALPush { repeated WALRefUpdate updates = 1; }
message WALCreateRepository { string org = 1; string name = 2; string default_branch = 3; }
message WALSetDefaultBranch { string old = 1; string new = 2; }
message WALSetVisibility { string old = 1; string new = 2; }   // "public" or "private"

message WALEntryList { repeated WALEntry entries = 1; }

message AuditEvent {
  string id = 1;
  google.protobuf.Timestamp time = 2;
  string actor = 3;
  string actor_token_id = 4;
  string request_id = 5;
  repeated string key_ids = 6;
  bool corrupt = 7;
  oneof body {
    AuditTokenIssued token_issued = 16;
    AuditTokenRevoked token_revoked = 17;
    AuditSigningKeyAdded signing_key_added = 18;
    AuditOrganizationCreated organization_created = 19;
    AuditSigningKeyRevoked signing_key_revoked = 20;
  }
}

message AuditEventList { repeated AuditEvent events = 1; }
```

- Each `Audit*` body mirrors the fields of its bucket message in `margit.v1`, with times as `google.protobuf.Timestamp`.
- A body this server doesn't know leaves `body` unset, so a client sees an entry or event without one.
- Bucket messages are mapped field by field and never embedded, so a change to a bucket format never changes the API ([ADR 0033](0033-storage-api-foundation.md)).
- Times are pod clocks, which protojson can encode.
- Ref names and branch names that aren't UTF-8 follow ADR 0034: a lossy `ref` with the exact `ref_raw`, and lossy strings for the branch names.

### Practice in other servers

| | GitHub | GitLab | Gitea 1.22 |
|---|---|---|---|
| Repository history API | `GET /repos/{o}/{r}/events`, newest first, recent events only | `GET /projects/:id/events` | `GET /repos/{o}/{r}/activities/feeds` |
| Audit API | `GET /enterprises/{e}/audit-log`, cursor with `after` | `GET /audit_events`, `created_after`, admins only | None |
| Who may read audit | Enterprise owners | Administrators | |

The table is from memory and unverified.
margit's WAL is a complete signed history rather than a feed of recent activity, so it pages the whole log and verifies each entry before showing it.

## Alternatives

- **Return the raw `SignedEntry` and `SignedAuditEvent` bytes so clients verify signatures.**
  A client would also need the published public keys and the endorsements of revoked keys, which the API doesn't serve yet.
  A later revision can add a protobuf representation next to the JSON.
- **An opaque cursor that names the checkpoint to resume from.**
  It saves a walk down the chain per page.
  But the cursor would have to carry the checkpoint's size and hash, and compaction folds at 256 entries, so a chain stays short next to the pages a client reads.
  Adding it later doesn't change the API.
- **Fail the audit page on a corrupt object.**
  One object written with bucket access would stop audit reads for good.
- **Show corrupt WAL entries the same way.**
  A WAL entry is reached by its recorded hash, so a failure is damage that a client must not paper over, and the event bridge stops on it too.
- **Audit newest first.**
  S3 and GCS list in ascending key order only, so newest first would list the whole log.
  `since` covers "what happened lately".
- **Let anonymous callers read a public repository's WAL.**
  Rejected in #29, because entries name the actors.

## Consequences

- New messages and routes in `margit.storageapi.v1`, none breaking.
  Spec 13 gains WAL and audit sections, and Spec 11 drops the API from "not specified yet".
- The `authenticated` flag adds a step to the wrapper of ADR 0033, between authentication and the lookup, and Spec 13's section on authorization records it.
- `objectstore.Lister` grows a method, which breaks every implementation of the interface inside margit, so every backend and wrapper implements it in the same change, and Spec 2 records it.
- No bucket format changes.
- The Storage API now verifies signatures, so serve wires the verifier into it.
- Tests:
    - The WAL list across a compaction, with entries in the manifest and in two checkpoints, returns every entry once, newest first, with each body type.
    - An anonymous request to a public repository's WAL is 401, and a reader without `Read` is 403.
    - A WAL entry whose signature, hash or sequence number doesn't match, and a gap in the chain, fail the request with 500.
    - The audit list with `since`, cursor pages and every body type.
    - Junk objects under `audit/`, at a ULID key and at keys that aren't ULIDs before and after the events, listed as corrupt among valid events, with pages that continue past them.
    - A store error while reading an event fails the request, and is never shown as corrupt.
    - `since` before 1970, within a millisecond, and malformed.
    - A caller without `host:admin` is 403 on both audit routes.
    - `ListAfter` in the conformance suite on every backend, including a start key that isn't present and one equal to an existing key.
    - The route test of ADR 0033 covers the new routes and the `authenticated` flag.
