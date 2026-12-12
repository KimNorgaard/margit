# Object store seam

`internal/objectstore` defines the only way margit code reaches the bucket.
It has four one-method interfaces, a `Condition` that every `Put` carries, and a fixed set of errors that every implementation maps its failures onto.

## Interfaces and implementations

```mermaid
flowchart LR
  subgraph seam ["internal/objectstore"]
    ifaces["Getter, Putter,<br/>Lister, Deleter"]
    probe["Probe()"]
  end
  s3["s3.Store"] -->|implements| ifaces
  gcs["gcs.Store"] -->|implements| ifaces
  fake["fake.Store"] -->|implements| ifaces
  s3 --> s3api["S3-compatible store"]
  gcs --> gcsapi["GCS JSON API"]
  run["objectstoretest.Run"] -.->|contract| s3 & gcs & fake
  s3 -.->|"tests only"| proxy["faultproxy.Proxy"]
  proxy -.-> s3api
  probe -->|"Get, Put"| ifaces
```

- `Getter.Get(ctx, key, ifNoneMatch)` returns `ErrNotModified` when `ifNoneMatch` is the current version, and `ErrNotFound` for a missing key.
- `Putter.Put(ctx, key, body, size, cond)` takes an `io.ReadSeeker` and returns the new `Version`.
- `Lister.List` returns an `iter.Seq2[Entry, error]` in lexicographic order, and `Entry.IsPrefix` marks a common prefix.
- `Deleter.Delete` succeeds on a missing key.
- `Version` is the ETag on S3, the generation on GCS and a SHA-256 of the content in the fake.
  ETags and fake versions repeat when the content repeats, so contended objects carry a `writer_token` ([bucket.md](bucket.md)).

## Conditions and errors

`CreateOnly()` and `IfMatch(v)` are the only valid conditions.
The diagram shows how a `Put` ends.

```mermaid
flowchart TD
  put["Put(key, body, size, cond)"] --> key{"ValidateKey"}
  key -->|fails| invkey["ErrInvalidKey<br/>no request"]
  key --> cond{"cond.Validate()"}
  cond -->|"zero or IfMatch(empty)"| invcond["ErrInvalidCondition<br/>no request"]
  cond --> send["one request, no retry"]
  send -->|2xx| ver["new Version"]
  send -->|"condition rejected"| pf["ErrPreconditionFailed"]
  send -->|"timeout, 5xx, lost reply,<br/>any other failure"| unk["ErrUnknownOutcome"]
```

- `ValidateKey` refuses an empty key, a key over `MaxKeyLen` (1024 bytes) and invalid UTF-8.
  `gcs.Store` also refuses the keys `.` and `..`.
- `s3.Store` maps 412, 409 and `NoSuchKey` on an `IfMatch` to `ErrPreconditionFailed`.
  It turns SDK retries off for `Put` with `aws.NopRetryer`.
- `gcs.Store` maps 412 to `ErrPreconditionFailed`.
  It returns `ErrPreconditionFailed` without a request for an `IfMatch` version that isn't a generation.
  It retries `Get`, `List` and `Delete` on 429, 5xx and connection errors, and never retries `Put`.
- Both stores check that `body` holds `size` bytes before they send, and a mismatch returns `ErrUnknownOutcome`.
- `ErrPreconditionFailed` doesn't prove the write lost, because a proxy that retries a successful `Put` also produces it.
  Callers on contended objects read the object back, as [push.md](push.md), [create.md](create.md) and [signing.md](signing.md) show.

## Probe

`objectstore.Probe` checks at startup that the store supports the conditions above.
It runs eight steps on one fresh key, `probe/<32 hex chars>`, within 30 seconds:

1. `IfMatch` on the missing key fails with `ErrPreconditionFailed`.
1. `CreateOnly` succeeds and returns version vA.
1. `CreateOnly` again fails with `ErrPreconditionFailed`.
1. `IfMatch(vA)` succeeds and returns a different version vC.
1. `IfMatch(vA)` again fails with `ErrPreconditionFailed`.
1. `Get` returns body C and vC.
1. `Get` with vC returns `ErrNotModified`.
1. `Get` with vA returns body C and vC.

`Probe` never deletes its object and doesn't retry.

## Test tooling

- `objectstoretest.Run(t, newStore)` is the contract suite.
  Its `ConcurrentIfMatch` and `ConcurrentCreateOnly` subtests run 32 writers each.
  The fake runs it in unit tests.
  `s3.Store` and `gcs.Store` run it under the `e2e` build tag, against a local server.
- `fake.New(now)` returns an in-memory store whose clock sets `Entry.LastModified`.
  `fake.Store.Add(fake.Rule{...})` injects faults by `Op`, `Key` (a `path.Match` pattern), `Cond`, `Skip` and `Times`.
  The faults are `DropResponse`, `DelayReply`, `FailAfter`, `Fail`, `Delay`, `Truncate` and `Corrupt`.
- `faultproxy.New(t, backend, bucket)` starts an HTTP proxy in front of a real S3-compatible store and injects the same faults at the HTTP level.
  Tests point the S3 client at `Proxy.URL()` and read the request log with `Proxy.Log()`.
  The `s3` tests, the `wal` linearizability test and the `createrepo` end-to-end test use it.
  It speaks S3 only, so `gcs.Store` isn't tested through it.

## Related

- [ADR 0004](../adr/0004-object-store.md), [ADR 0005](../adr/0005-fault-proxy.md), [ADR 0007](../adr/0007-cas-probe.md) and [ADR 0011](../adr/0011-gcs-store.md).
- [architecture.md, storage invariants](../architecture.md#storage-invariants).
- [prior-art.md, a 412 does not mean you lost](../prior-art.md#a-412-does-not-mean-you-lost).
