# Model of the commit protocol

`Margit.tla` is a TLA+ model of one repository: pushes, compaction, garbage collection and cache reads, with and without a bucket writer.
[ADR 0056](../docs/adr/0056-formal-model.md) lists what it contains, what it leaves out and the properties it checks.
It models the rules in [Spec 5](../docs/spec/05-wal.md) and [Spec 3, section 7](../docs/spec/03-bucket-layout.md#7-garbage-collection), not the Go code.
[Conformance](#conformance) checks the Go code against it.

## Running it

TLC, the model checker, needs Java 8 or later.
The recipe downloads TLC on the first run and checks its checksum.

```sh
just model             # every configuration and broken variant, about 7 minutes
just model commit read # only these configurations
```

## Files

- `Margit.tla` is the model.
- Each `.cfg` file is a configuration.
  It sets the bounds and names the properties to check.
- `broken.txt` lists variants that break one rule or bound.
  TLC has to find a violation of the named property in each, which shows that the property can fail.

- `conformance/` has the module that checks a recorded history, and its configuration.

## Conformance

`just conformance` runs pushes, compactions, cache reads and pod restarts through the Go code against a real store with injected faults.
It uses `wal.Writer`, `wal.Guard`, `compact.Compactor` and `cache.Cache`.
It records every store request and asks TLC whether the model's transitions can produce that history.
It needs Java and the servers that `just up` starts, and CI runs it in the `e2e` job.

- `internal/wal/conformance_histories_e2e_test.go` has the histories, and `conformance_e2e_test.go` records them.
  The recorder fails on a request the model doesn't have.
- `conformance/MargitTrace.tla` maps each request to a step of the model.
  A request can take effect only after every request that ended before it started, and overlapping requests can take effect in any order.
- TLC also compares the refs, packs, entries, checkpoint and `seq` of every manifest, and the content of every checkpoint, with the model's.
  The test checks that the entry at that `seq` signs the manifest's state.
- `TestConformanceRejects` alters one step of a recorded history at a time, and the model has to reject each result.

The check has these limits:

- GC and a bucket writer are not covered yet.
- A restart is a new guard, writer and cache in the same process, and only pushes die with it.
  A dead compaction or read is not covered.
- A compaction with nothing to do only reads the manifest.
  It is left out, because the model has no step for it.
- It has no history with a failed pack or entry upload, because the model has no step for one.
- It doesn't compare what an entry says about its push, such as its ref updates and pack, or the manifest's default branch.
- The model counts resends and retries but has no clock.
  It rejects a correct push that stops early because of the 10-second retry window or the 60-second commit deadline, so the injected faults have to be short.
- The high-water `seq`, the accepted manifest, the state of the cache and the point where a client read its ref aren't recorded.
  TLC derives them from the model, so a wrong value shows only if it changes a request or a result.
- It doesn't require the checkpoint reads that lead a guard to the head entry.
- It accepts a request that skips the guard's check if another request on the pod checked the same version.
- A passing history shows that this run matches the model, not that every run does.

`just conformance` keeps every history in `histories/`, and CI uploads that directory when the check fails.
The failure message names the directory of the rejected history.
`History.tla` in it is the history, and TLC runs on `MargitTrace.tla` next to it.

## Changing it

- A new rule needs a property that fails without it, and a line in `broken.txt` that shows so.
- When TLC reports a violation, it prints the steps that lead to it.
  Check them against the spec and the code first, because the model can be wrong too.
- More pushes, pods or retries multiply the states.
  Keep `just model` under 30 minutes in CI.
