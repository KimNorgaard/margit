# 0007. Store CAS probe at startup

- Status: accepted
- Date: 2026-12-10
- Feature: Store CAS probe at startup (phase 1), [#14](https://github.com/KimNorgaard/margit/issues/14)

## Context

margit commits every push with a conditional write on the manifest, and it doesn't support stores without conditional writes ([non-goals](../architecture.md#non-goals)).
Some S3-compatible stores accept the conditional headers and get them wrong.
One compared ETags strictly and failed every CAS, and Alibaba OSS rejects conditional `PutObject` ([prior art](../prior-art.md#prove-the-backend-supports-cas)).
The contract suite from [ADR 0004](0004-object-store.md) checks the backends margit tests against, but an operator can point a pod at any endpoint.
A [storage invariant](../architecture.md#storage-invariants) says a pod probes the store at startup and refuses to start if the probe fails.

## Decision

`internal/objectstore` gains one function:

```go
func Probe(ctx context.Context, s interface {
	Getter
	Putter
}) error
```

The parameter is an anonymous interface, so the package still exports no interface that combines the four.

### Checks

`Probe` writes to one fresh key, `probe/<id>`, where `<id>` is 128 random bits in hex.
The bodies A to D differ in content and have the same length, so a store that derives versions from size or time alone fails.
It runs these steps in order and stops at the first one that fails:

| Step | Call | Expected result |
|---|---|---|
| 1 | `Put` with `IfMatch` of a made-up version, body A | `ErrPreconditionFailed` |
| 2 | `Put` with `CreateOnly()`, body A | Success, non-empty version vA |
| 3 | `Put` with `CreateOnly()`, body B | `ErrPreconditionFailed` |
| 4 | `Put` with `IfMatch(vA)`, body C | Success, non-empty version vC, different from vA |
| 5 | `Put` with `IfMatch(vA)`, body D | `ErrPreconditionFailed` |
| 6 | `Get` with no version | Body C and version vC |
| 7 | `Get` with `vC` | `ErrNotModified` |
| 8 | `Get` with `vA` | Body C and version vC |

Step 1 shows that `If-Match` on a missing key doesn't create it, and step 2 shows the key is still free.
Step 4 uses the version exactly as the store returned it, so a store that compares ETags strictly fails there.
Step 6 shows that the write in step 4 landed and the writes in steps 3 and 5 didn't.
Step 8 shows that a conditional `Get` with a stale version returns the object, which the event bridge sweep relies on.

`Probe` doesn't check concurrent writers.
A few racers at startup would rarely catch a store whose conditional writes aren't atomic.
The 32-writer checks stay in the contract suite.

### Keys and cleanup

- Each probe uses a new key, so pods that start at the same time never write the same key, and no key is reused.
- `Probe` never deletes.
  GC deletes `probe/` objects older than the retention window, under the same rule as every other object.
  Until GC exists, each pod start leaves one object of a few dozen bytes.
- A probe object is rewritten by step 4, so it is an exception to the invariant that keys are never overwritten.
  It isn't contended, because only one pod writes each key, and GC may delete it.
- The id is random, not a ULID.
  Nothing sorts probe keys, and GC judges age by `LastModified`.

### Failure

- `Probe` sets a 30 second deadline on its context.
  The deadline is a constant.
- `Probe` doesn't retry.
  The error names the step, the expected result and what the store returned, wrapping the store's error.
- The caller logs the error and exits non-zero.
  Kubernetes restarts the pod with backoff, and the next probe uses a new key.
  A lost reply during the probe therefore needs no read-back.
- An unexpected `ErrUnknownOutcome` fails the probe like any other error.
  `s3.Store.Put` maps permanent 4xx rejections to it too, so retrying it could not tell an outage from an unsupported store.

### Wiring

`margit-store` has no server yet.
The feature that first starts a server calls `Probe` after it builds the store and before it accepts connections or reports ready.
This feature adds only `Probe` and its tests.

## Alternatives

- **32 concurrent writers on every start, as in the phase 0 research probe.**
  About 70 requests per pod start, for a check the contract suite already runs on every supported backend.
- **A few concurrent writers.**
  Adds requests and a weak signal.
  A non-atomic store can pass a small race by chance.
- **The probe deletes its key.**
  Breaks the rule that only GC deletes, and gives the startup path a `Deleter`.
- **One fixed probe key.**
  Concurrent pod starts would race on it, and a key would be reused.
- **Retry transient errors before exiting.**
  Kubernetes already restarts the pod with backoff.
  A retry loop needs its own classification of store errors, on a fail-closed path.
- **A `margit-store probe` command.**
  It needs store configuration (endpoint, bucket, region) that no feature has defined yet.
  The server feature defines that configuration and calls `Probe`.

## Consequences

- `docs/architecture.md` adds `probe/<id>` to the bucket layout and states the exception to the no-overwrite invariant, in the implementation change.
- The GC feature ([#21](https://github.com/KimNorgaard/margit/issues/21)) covers `probe/`.
- Each pod start costs eight requests and one small object.
- No format or contract changes, and nothing breaking.
- Tests:
    - Against the fake in `just test`.
      Fake faults make each step fail in turn, and a test-only wrapper that drops conditions stands in for a store that ignores them.
    - Against versitygw in `just e2e`, directly and through `faultproxy`.
      The proxy fails each step that expects success with a lost reply or a 5xx after the store applied the write.
      Rules on `Get` steps fire on every attempt, because SDK retries are on for `Get`.
    - The backend matrix from [ADR 0006](0006-backend-matrix.md) runs the e2e tests against SeaweedFS and RustFS.
