# 0010. WAL write path and manifest CAS

- Status: accepted, the "Retry a lost CAS on the newer manifest" alternative and the sentence "A push that loses the CAS isn't retried on the newer manifest" superseded by [0043](0043-disjoint-cas-retry.md)
- Date: 2026-12-10
- Feature: Object storage backend (phase 1), [#12](https://github.com/KimNorgaard/margit/issues/12)

## Context

A push becomes durable when a conditional write on the manifest names its WAL entry ([write path](../architecture.md#write-path)).
ADR 0008 defines the manifest and entry formats, and `internal/manifest` and `internal/wal` encode them.
The [storage invariants](../architecture.md#storage-invariants) and [prior art](../prior-art.md#a-412-does-not-mean-you-lost) fix the upload order, fresh ULID keys, and a read-back after a 412 or an unknown outcome.
No transport exists yet, so this ADR builds the commit operation and its tests, and push (#11) calls it later.
GCS is the next ADR.

## Decision

### Keys

| Object | Key |
|---|---|
| Manifest | `repos/<id>/manifest` |
| Pack data | `repos/<id>/packs/<ulid>.pack` |
| Pack index | `repos/<id>/packs/<ulid>.idx`, same ULID as its data |
| WAL entry | `repos/<id>/wal/<seq>-<ulid>`, `<seq>` zero-padded to 20 digits |

- Padding makes the lexical order of WAL keys the numeric order, for GC's LIST.
- A new package `internal/ulid` has `New(t time.Time) string`.
  It writes 48 bits of milliseconds and 80 bits from `crypto/rand` in Crockford base32.
  Nothing relies on ULIDs from one millisecond being ordered.

### API

```go
// internal/manifest
type Snapshot struct {
	Manifest *margitv1.Manifest
	Version  objectstore.Version
}
func Read(ctx context.Context, g objectstore.Getter, repoID string) (Snapshot, error)

// internal/wal
type Pack struct{ Data, Index io.ReadSeeker }

func NewWriter(s interface{ objectstore.Getter; objectstore.Putter }, now func() time.Time) *Writer
func (w *Writer) Push(ctx context.Context, repoID string, snap manifest.Snapshot,
	updates []*margitv1.RefUpdate, pack *Pack) (manifest.Snapshot, error)
func Read(ctx context.Context, g objectstore.Getter, ref *margitv1.ObjectRef) (*margitv1.SignedEntry, *margitv1.Entry, error)
```

`wal.Read` checks the size and SHA-384 hash before it decodes, and returns `ErrCorrupt` on a mismatch.
Repository creation (#25) writes the first manifest, so `Push` needs an existing one.

### Push

1. Check each update's old OID against the snapshot, where empty means absent.
   On a mismatch or a duplicate ref, return `ErrStale` before any write.
1. Build the next manifest from a clone of the snapshot, so unknown fields survive.
   It gets `seq + 1`, the new refs, the pack, the entry descriptor and a fresh writer token.
1. Upload the pack data, then the index, then the `SignedEntry`, each with `CreateOnly()`.
   Size and hash are computed from the body before each `Put`.
   Any upload error fails the push before the CAS, and nothing is retried.
   The entry upload, the CAS and the resolution run under a deadline of `wal.CommitTimeout`, one minute.
   The entry upload has its own 10 second timeout, like each manifest request below.
   Pack uploads use the caller's context, because large packs take longer.
1. Put the manifest with `IfMatch(snap.Version)`.
   Success returns the manifest from step 2 with the version from `Put`.
1. On `objectstore.ErrPreconditionFailed` or `objectstore.ErrUnknownOutcome`, read the manifest back.
   The first matching row decides:

   | Manifest read back | Result |
   |---|---|
   | `entries` holds this push's entry key | Durable, return the read-back snapshot, whose `seq` may be past `snap.seq + 1` |
   | Version is still `snap.Version` | Send the same CAS again, up to three times, then `ErrUnknownOutcome` |
   | `seq` is still `snap.seq`, version changed | `ErrConflict` |
   | `entries` holds a different key at `snap.seq + 1` | `ErrConflict` |
   | Anything else | `ErrUnknownOutcome` |

   A changed version means a write with `IfMatch(snap.Version)` can never land, because writer tokens make versions unique.
   The last row covers an entry that compaction has already folded out of `entries`.
   A failed read is retried with a short backoff until the deadline.
   `manifest.ErrSchemaVersion` isn't retried, and `Push` returns `ErrUnknownOutcome` at once.

Each manifest `Put` and `Get` has its own 10 second timeout, so a hung request leaves time for the read-back.
When the deadline passes, `Push` returns `ErrUnknownOutcome`, wrapping the last error.

`wal.ErrUnknownOutcome` is its own error, distinct from `objectstore.ErrUnknownOutcome`.
`Push` returns it only after it has sent a manifest CAS.
Every error before that, including a lost reply on an upload, means the push didn't commit.

A failed push deletes nothing.
GC removes the unreferenced uploads ([#21](https://github.com/KimNorgaard/margit/issues/21)).
A push that loses the CAS isn't retried on the newer manifest, and the client pushes again.

A write still in flight when `ErrUnknownOutcome` is returned can land later.
The manifest stays consistent, but the client sees a failed push that is durable.
This can't be ruled out over a network that loses replies.

Compaction (#21) must not fold an entry whose object is younger than twice `CommitTimeout` by its store `LastModified`.
The margin covers clock skew and S3's one-second `LastModified` granularity, so the read-back finds the entry.

### Tests

- Unit tests run every step against the fake, with faults from `fake.Rule`.
- Crash tests stop `Push` at each step: after the pack data, after the index, after the entry, and after the CAS landed with its reply dropped.
  A fresh `manifest.Read` and `wal.Read` of every entry must show every acknowledged push and any subset of the unacknowledged ones, each applied whole.
- A concurrency test runs 8 writers against the fake and, under `e2e`, through `faultproxy` against versitygw.
  Faults drop replies and return 5xx on a share of manifest writes.
  The test records each `Push` with its start, end and result.
  An unknown result is recorded as ending when the history ends.
  [porcupine](https://github.com/anishathalye/porcupine) checks the history against a model of a ref map with compare-and-set updates.

## Alternatives

- **Retry a lost CAS on the newer manifest.**
  Fewer rejections when pushes to different refs race.
  Admission ran against the older snapshot, and the retry needs a new entry key, because the key holds the sequence.
  It can come later behind the same API.
- **Retry failed uploads.**
  A create-only retry of a lost reply gets a 412 from its own write.
  Failing the push is simpler, and the client retries.
- **A ULID library.**
  The format needs about 20 lines of standard library code.
- **Our own linearizability checker.**
  porcupine is the standard checker in Go, has no dependencies of its own, and handles operations with unknown outcomes.
  It is a test-only dependency.
- **A separate writer token per entry descriptor.**
  Rejected in ADR 0008.

## Consequences

- No format changes.
  The keys follow the [bucket layout](../architecture.md#bucket-layout).
- `docs/architecture.md` adds the key padding and `CommitTimeout` to the storage invariants, in the implementation change.
- New test dependency `github.com/anishathalye/porcupine`.
- The compaction ADR (#21) has to honor the twice-`CommitTimeout` margin.
  `objectstore.Object` has no `LastModified`, so #21 also decides how compaction learns an entry's age.
