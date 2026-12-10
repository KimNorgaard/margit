# 0004. Object store seam

- Status: accepted, weekly backend run superseded by [0006](0006-backend-matrix.md)
- Date: 2026-12-10
- Feature: Project foundations (phase 0), [#7](https://github.com/KimNorgaard/margit/issues/7)

## Context

All repository state lives in an object store, and the commit point is a conditional write on the manifest ([storage invariants](../architecture.md#storage-invariants)).
The object store is a seam with an S3 implementation, a fake, and GCS later ([principles](../principles.md#abstractions-at-known-seams)).
The fake and every real backend must pass the same contract tests, and the fake guarantees no more than the weakest backend.
Tests need a local S3-compatible server that enforces conditional writes.

## Decision

### Interface

Package `internal/objectstore` defines four small interfaces:

```go
type Getter interface {
	Get(ctx context.Context, key string, ifNoneMatch Version) (*Object, error)
}

type Putter interface {
	Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond Condition) (Version, error)
}

type Lister interface {
	List(ctx context.Context, prefix, delimiter string) iter.Seq2[Entry, error]
}

type Deleter interface {
	Delete(ctx context.Context, key string) error
}

type Object struct {
	Body    io.ReadCloser
	Size    int64
	Version Version
}

type Entry struct {
	Key          string
	Size         int64
	Version      Version
	LastModified time.Time // store clock
	IsPrefix     bool      // a common prefix when delimiter is set
}
```

- Consumers take the smallest interface they need.
  There is no exported interface that combines them, so only code that takes a `Deleter` can delete.
- `Version` is opaque: the ETag on S3, the generation on GCS.
- Every `Put` is conditional.
  `CreateOnly()` sends `If-None-Match: *`, and `IfMatch(v)` sends `If-Match`.
  The zero `Condition` and `IfMatch` with an empty version return `ErrInvalidCondition` without a request.
  A reused key fails instead of overwriting.
- The body is an `io.ReadSeeker`, because aws-sdk-go-v2 must seek to sign the payload when checksums are `when_required`.
  A non-seekable body fails over plain HTTP (tested with versitygw).
  Packs are uploaded from files, and small objects from byte slices.
- S3 ETags repeat when the content repeats.
  So every write to a contended object (manifest, lease, cursor, name claim) carries a fresh writer token in its body.
  Its version then never repeats, and an A to B to A change can't pass an `If-Match` or a conditional `Get`.
- `Get` with a version returns `ErrNotModified` when the object hasn't changed.
- `List` returns entries in lexicographic order and pages internally.
  With delimiter `/` it returns common prefixes, so listing `repos/` costs one entry per repository.
- GC judges an object's age by `LastModified` from the store, not by the time in its ULID.
- `Delete` is unconditional and only GC calls it.
  Deleting a missing key succeeds, so a retried delete is safe.

Errors:

| Error | Meaning |
|---|---|
| `ErrNotFound` | `Get` on a missing key. |
| `ErrNotModified` | The version in a conditional `Get` is current. |
| `ErrPreconditionFailed` | The store rejected the condition, including `If-Match` on a missing key and S3's 409 on concurrent conditional writes. |
| `ErrUnknownOutcome` | Any other `Put` failure, including timeouts, context cancellation, lost connections and 5xx. The write may or may not have happened. |
| `ErrInvalidCondition` | The condition is empty. No request is sent. |

A proxy or gateway that retries a `Put` can turn a successful write into a 412.
So callers resolve both `ErrPreconditionFailed` and `ErrUnknownOutcome` on a contended object by reading it back and looking for their writer token ([prior art](../prior-art.md#a-412-does-not-mean-you-lost)).

### Implementations

- `internal/objectstore/s3` uses aws-sdk-go-v2 with `RequestChecksumCalculation` set to `when_required`.
  SDK retries are off for `Put` and on for the other calls.
- `internal/objectstore/fake` keeps objects in memory.
  Its versions are a hash of the content, so they repeat like S3 ETags.
  It injects the same faults as the fault proxy in ADR 0005.
  Tests can set the clock it uses for `LastModified`.
- GCS comes with the "Object storage backend" feature.
  Mapping its generation preconditions and errors onto this contract is unverified.

### Contract tests

Package `internal/objectstore/objectstoretest` exports `Run(t, newStore)`.
It checks:

- create-only on a new key and on an existing key
- `If-Match` with the current version, a stale version and on a missing key
- `ErrInvalidCondition` for the zero condition and an empty version
- read after write returns the new body and version
- conditional `Get`, and `Get` on a missing key
- 32 concurrent `If-Match` writers, and 32 concurrent create-only writers, each with exactly one winner
- `List` order, prefixes, delimiter and paging
- `Delete`, including a missing key
- empty and multi-megabyte bodies, and a body shorter than `size`

The fake runs `Run` in every `just test`.
The S3 implementation runs it in `just e2e`, against a local server.

### Local server

versitygw runs from `compose.yaml`, pinned by digest.
`just up` starts it with `docker compose up --wait`, and `just down` stops it.
CI runs the same recipes in the `e2e` job.

A weekly CI job, which can also be started by hand, runs `Run` against SeaweedFS and RustFS too.
They are distributed stores that people deploy on Kubernetes, and versitygw is a gateway over one filesystem.
versitygw never returns S3's 409 for concurrent conditional writes, so the weekly run is where differences like that show up.

## Alternatives

- **MinIO.**
  Its community edition was archived in 2026 and no longer publishes images.
- **LocalStack.**
  The current image quits at startup without a license (tested 2026-12-10).
- **SeaweedFS 4.57 or RustFS 1.0.7 for every pull request.**
  Both passed the same probe as versitygw v1.12.0.
  Their images are 783 MB and 308 MB against 78.5 MB, and SeaweedFS needs volume settings to hold more than one bucket.
  They run weekly instead.
- **AWS S3 in the weekly run.**
  It is the reference for these semantics, but it needs an AWS account and an OIDC role.
  It can be added later.
- **Garage and Ceph RGW.**
  Public reports say they ignore some conditional headers (unverified).
- **Unconditional puts for immutable objects.**
  Create-only costs nothing extra and also catches key reuse.
- **gocloud.dev/blob.**
  It has no `If-Match` precondition (unverified).
- **One `Store` interface with all four methods.**
  The principles ask for interfaces of one to three methods, and it would give every consumer `Delete`.
- **`io.Reader` bodies.**
  aws-sdk-go-v2 can't sign a non-seekable body over plain HTTP with `when_required` checksums.
  Buffering whole packs in memory to make them seekable doesn't scale.

## Consequences

- The object store contract is defined in Go and checked by one test suite.
- A backend that fails `Run` isn't supported.
- `objectstoretest` defines its own interface combining all four, for `Run` only.
- `compose.yaml` and the `up`, `down` and `e2e` recipes are added.
  The `e2e` tag covers all tests against real servers, as ADR 0001 defines it.
- Writer tokens in contended objects become a storage invariant in `docs/architecture.md`, in the change that implements them.
- No bucket format changes.
