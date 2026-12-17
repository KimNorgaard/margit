# 0063. Missing buckets on GCS and two gaps in the startup probe

- Status: accepted
- Date: 2026-12-17
- Feature: none, storage audit findings [#571](https://github.com/KimNorgaard/margit/issues/571) and [#572](https://github.com/KimNorgaard/margit/issues/572)

## Context

The GCS store maps every 404 to `ErrNotFound` ([ADR 0011](0011-gcs-store.md)).
A missing bucket then makes every repository look missing, and clients get a 404 instead of a server error.
The S3 store tells a missing bucket from a missing object by the error code ([Spec 2, section 5.2](../spec/02-object-store.md#52-classify-s3-errors-by-error-code)).

The startup probe ([ADR 0007](0007-cas-probe.md), [ADR 0062](0062-probe-concurrent-writers.md)) misses two faults.

- Step 1 sends `If-Match` with a made-up version that isn't a GCS generation.
  The GCS store refuses it without a request, so the probe never tests `If-Match` on a missing key there.
- Step 9 counts the replies of concurrent writers and never reads the object.
  A store that acknowledges the winner and drops its write passes.

## Decision

### Missing buckets on GCS

This replaces the 404 rows for `Get` and `Delete` in ADR 0011.

| Reply to `Get` or `Delete` | Result |
|---|---|
| 404 with the message `The specified bucket does not exist.` | An error that isn't `ErrNotFound` |
| Any other 404 | `ErrNotFound` from `Get`, success from `Delete`, as today |

GCS sends the same `reason`, `notFound`, in both cases, so only the message differs.
The store already reads the message from JSON and from plain text.
Real GCS sent these replies on 2026-12-17:

| Request | Message |
|---|---|
| `GET` of an object in a missing bucket | `The specified bucket does not exist.` |
| `GET` of a missing object | `No such object: <bucket>/<name>` |

The reply to a `DELETE` in a missing bucket is unverified.
If its message differs, `Delete` reports success, as today.

### Probe

Steps 1 to 8 don't change.
Each race of step 9 gains a read, and two steps follow it.
This replaces these parts of ADR 0062, and the rest stands:

- A race passes when one write succeeds and at least one is refused.
  The read must now match too.
- The 30 second deadline covers nine steps.
  It now covers all eleven.

| Step | Call | Expected result |
|---|---|---|
| 9 | As in ADR 0062, then `Get` of each race's key | The winner's body and version |
| 10 | `Put` with `IfMatch(vC)` on a fresh key `probe/<id>` | `ErrPreconditionFailed` |
| 11 | `Get` of the key of step 10 | `ErrNotFound` |

- vC is the version from step 4, so every store accepts its form and step 10 always sends a request.
- Step 11 shows that the refused write in step 10 created nothing.
- Any other result of the new calls fails the probe, including `ErrUnknownOutcome`.

## Alternatives

- **Treat a 404 as `ErrNotFound` only when its message starts with `No such object`.**
  If Google changed that text, every lookup of a missing object would fail, and nobody could create a repository.
  With the chosen rule, a changed text brings back today's behavior.
- **Ask for the bucket after each 404.**
  Reading a bucket needs a permission that margit doesn't ask for.
  Listing one object needs none, but any client can cause a 404 and would then cost two requests.
- **Check the bucket only at startup.**
  The probe already fails on a missing bucket.
  It doesn't help when the bucket is deleted while pods run.
- **A made-up version in step 1 for each store.**
  The probe would need a new method on the store, only for this step.
- **A made-up version that is also a GCS generation, such as `1`.**
  On S3 it would be an `If-Match` without quotes, and how the S3 stores answer that is unverified.
- **Replace step 1 with step 10.**
  It would save one request and renumber the steps in two ADRs, Spec 2 and the tests.

## Consequences

- A deleted bucket gives clients a 500 on GCS, as it does on S3.
- A pod start costs 28 store calls instead of 23, and writes no more objects.
  On GCS, step 1 still sends no request.
- A pod no longer starts on a store that fails the new checks.
  This isn't breaking for a supported store, because the contract suite already tests both behaviors.
- The store contract in Spec 2 changes in the probe steps and the GCS mapping.
  No format or bucket key changes.
- The implementation updates Specs 2 and 3, the traceability matrix, `docs/architecture.md` and `docs/deployment.md`.
- Tests:
    - In `just race`, the GCS store gets both 404 messages as JSON and as plain text.
      A wrapper around the fake that drops the winner's write makes step 9 fail, and wrappers that create the object make steps 10 and 11 fail.
    - In `just e2e`, the probe passes on every store in the backend matrix.
    - By hand, the probe passes on real GCS.
