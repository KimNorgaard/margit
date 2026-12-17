# 0062. Concurrent writers in the startup probe

- Status: proposed
- Date: 2026-12-17
- Feature: none, storage audit finding [#543](https://github.com/KimNorgaard/margit/issues/543)

## Context

At startup a pod probes the store for conditional writes and refuses to start if the probe fails ([ADR 0007](0007-cas-probe.md)).
The probe sends one request at a time.
Ceph RGW 20.2.5 passes it on a bucket with versioning or object lock, but lets several concurrent `If-Match` writers succeed there.
The pod then acknowledges pushes that another push overwrites, which breaks a [storage invariant](../architecture.md#storage-invariants).
ADR 0007 left concurrent writers out because a few of them would rarely catch such a store.
The measurements below show that four writers catch RGW in almost every race.

## Decision

This ADR replaces these parts of ADR 0007, and the rest stands:

- `Probe` doesn't check concurrent writers.
- A probe uses one key, which isn't contended.
- Every unexpected `ErrUnknownOutcome` fails the probe.
  That still holds for steps 1 to 8 and for the creates in step 9.

`objectstore.Probe` gains step 9, which runs after step 8.
Its signature doesn't change.

Step 9 runs three races in parallel.
Each race does the following:

1. Create a fresh key `probe/<id>` with `CreateOnly()`.
   `<id>` is 128 random bits in hex, as for the key of steps 1 to 8.
1. Start four concurrent `Put` calls with `IfMatch` of the version the create returned.
   These four bodies and the created one all differ and have the same length.
   A repeated body can bring back the created version on a store that derives versions from content, and a second writer would then rightly succeed.
1. Wait for all four and count the results.

| Result of a race | Probe |
|---|---|
| One write succeeds and at least one returns `ErrPreconditionFailed` | Passes |
| Two or more writes succeed | Fails. The error says that the store let several concurrent writers win |
| Anything else | Fails. The error wraps the errors of the create or the writers |

- The other two writers may return any error.
  GCS answers some losing writers with 429, which `Put` maps to `ErrUnknownOutcome`.
- At least one `ErrPreconditionFailed` shows that the store refused a concurrent writer.
- The probe fails if its context ended during step 9, whatever the races returned.
- The 30 second deadline covers all nine steps.
- The probe still doesn't retry or delete.

### Measurements

Each start ran three parallel races of four writers.
All stores ran on one machine, except GCS.

| Store | Bucket | Starts | Starts where a race had several winners | Slowest start |
|---|---|---|---|---|
| Ceph RGW 20.2.5 | Versioned | 200 | 200 | 0.06 s |
| Ceph RGW 20.2.5 | Unversioned | 200 | 0 | 0.10 s |
| versitygw 1.12.0 | Both kinds | 200 | 0 | 0.02 s |
| RustFS 1.0.7 | Both kinds | 200 | 0 | 0.04 s |
| SeaweedFS 4.57 | Both kinds | 10 | 0 | 3.0 s |
| GCS | Unversioned | 10 | 0 | 2.1 s |

No race ended without a winner.
AWS S3, a Ceph cluster with several nodes, and this step on an object-locked RGW bucket are unverified.

## Alternatives

- **One race of 32 writers, as in the contract suite.**
  SeaweedFS runs writers to one key of a versioned bucket about one per second, so the race took 30 seconds there.
  That is past the probe's deadline, so a pod would refuse to start on a store that works.
- **One race of four writers.**
  In separate runs, 2 of 40 such races on versioned RGW had a single winner.
  Three races make a miss less likely.
- **Three races one after the other.**
  They took 9 seconds on SeaweedFS instead of 3, and caught RGW equally often.
- **Require `ErrPreconditionFailed` from every losing writer.**
  A 429 from GCS would stop a pod from starting.
- **Race create-only writes too.**
  RGW fails both kinds, and the manifest commit uses `If-Match`.
- **Refuse buckets with versioning or object lock.**
  Other stores work with versioning, and operators need it for recovery.
  The check would also need bucket permissions that margit doesn't ask for.
- **Documentation only.**
  `docs/deployment.md` already warns about RGW.
  A pod on such a bucket still starts and loses pushes.

## Consequences

- A pod on a versioned RGW bucket refuses to start.
  This is breaking for a deployment that runs on one today, which already loses concurrent pushes.
- A race can still pass by chance, or when a second winner's reply is lost, so the probe lowers the risk and doesn't remove it.
  The contract suite stays the check for supported stores, and the warning in `docs/deployment.md` stays.
- A pod start costs 23 requests and four small objects instead of eight and one.
  Startup takes up to about 3 seconds longer on the stores measured.
- The exception to the no-overwrite invariant covers all `probe/<id>` keys.
  Race keys are also an exception to the rule that contended objects are never deleted.
  Only the writers of one probe write a race key, within 30 seconds, and GC deletes it after 7 days.
- No format or bucket key changes.
  GC already deletes `probe/` objects by age.
- The implementation updates `docs/architecture.md`, `docs/deployment.md`, `docs/limitations.md`, Specs 1 to 3 and the traceability matrix.
- Tests:
    - In `just race`, a wrapper around the fake that lets several writers win makes step 9 fail.
      Other wrappers cover no winner, a failed create, one and three losing writers that return `ErrUnknownOutcome`, and a context that ends during the races.
    - In `just e2e`, the probe passes on versioned and unversioned buckets, and the backend matrix runs it on SeaweedFS and RustFS.
    - By hand, the probe fails on versioned and object-locked RGW buckets and passes on an unversioned one, and passes on real GCS.
