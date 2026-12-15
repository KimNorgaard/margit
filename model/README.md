# Model of the commit protocol

`Margit.tla` is a TLA+ model of one repository: pushes, compaction, garbage collection and cache reads, with and without a bucket writer.
[ADR 0056](../docs/adr/0056-formal-model.md) lists what it contains, what it leaves out and the properties it checks.
It models the rules in [Spec 5](../docs/spec/05-wal.md) and [Spec 3, section 7](../docs/spec/03-bucket-layout.md#7-garbage-collection), not the Go code.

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

## Changing it

- A new rule needs a property that fails without it, and a line in `broken.txt` that shows so.
- When TLC reports a violation, it prints the steps that lead to it.
  Check them against the spec and the code first, because the model can be wrong too.
- More pushes, pods or retries multiply the states.
  Keep `just model` under 30 minutes in CI.
