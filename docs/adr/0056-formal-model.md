# 0056. Formal model of the commit protocol

- Status: proposed
- Date: 2026-12-15
- Feature: Formal model of the commit protocol (phase 2), [#447](https://github.com/KimNorgaard/margit/issues/447)

## Context

The [storage audit](../storage-audit.md#consistency-and-durability) asks whether an acknowledged write can be lost and whether two writers can both win.
The Porcupine test in `internal/wal` checks the interleavings a test run happens to produce.
A model checker visits every interleaving within fixed bounds.
The protocol is in [Spec 5](../spec/05-wal.md), GC is in [Spec 3](../spec/03-bucket-layout.md#7-garbage-collection), the cache is in [ADR 0016](0016-local-cache.md) and the manifest check is in [ADR 0052](0052-signed-state-hash.md).
A throwaway prototype of this design gave the measurements below.

## Decision

The model is one TLA+ module in a new directory, `model/`, checked with TLC.

### Tool

- TLC v1.7.4, MIT, one 2 MB jar that needs a Java runtime.
- `just model` downloads the jar from the `tlaplus/tlaplus` GitHub release into a directory that `.gitignore` lists, and refuses it unless its SHA-256 is `936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88`.
  GitHub publishes no digest for this release, so the value was computed from the download.
- Java stays out of `go.mod`, the build and the image.
  Only people who run `just model` and one CI job need it.

### What the model contains

| Part | Modeled as |
|---|---|
| Push | The client's old OID, snapshot and stale check, pack upload, entry upload, CAS, read-back, resend, and rebase on a newer manifest |
| Compaction | Any fold length, a repack of all packs or none, checkpoint upload, CAS, and merge on a newer manifest |
| GC | Clock read, manifest and chain read, LIST, then one DELETE at a time, repeated |
| Guard | High-water `seq` noted with the GET, then the checks and the accept as a separate step, for pushes and reads alike |
| Cache read | Guarded read of the target, the high-water `seq` noted, then the cached snapshot or a reconcile under the lock |
| Pod restart | Loses the high-water `seq`, the accepted version and the cache, and stops the pod's pushes and reads |
| Store | Atomic conditional writes. A CAS can be delayed, applied with its reply lost, or applied after its writer gave up |
| Version | The manifest's content, as an S3 ETag is |
| Time | Whole ticks of the store's clock. GC's clock is off by at most a fixed skew |
| Bucket writer | Restores any earlier manifest, or writes one with any refs, a `seq` up to one past the current, no entry or any uploaded one, and no checkpoint, any uploaded one or a missing one |

The pack and its index are one object.
A reconcile downloads its packs in one step.
Pushes run without the cache's per-repository lock, which allows more interleavings than the code does.
Every push moves one existing ref and uploads a pack.

The model leaves out:

- Pushes that create or delete refs, update several refs or carry no pack.
- Default branch and visibility changes, and the visibility and ref name checks of a rebase.
- Repository creation and GC of unnamed repositories.
- Pack contents, signature cryptography, the manifest size cap, webhooks and eviction.
- Leases, because no safety rule depends on them.

Compaction may fold an entry of any age, although the code waits 120 seconds.
The properties must hold without the wait, which only keeps a landed commit from being reported as an unknown outcome.

### Properties

With an honest store:

- An acknowledged push stays in the manifest's entries or its checkpoint chain.
- A push reported as stale, conflict or failed is never there, and no push is there twice.
- The log holds exactly one entry for each `seq` from 1 to the manifest's.
- Each push in the log changed only its own ref, from the old OID its client sent.
- Every object the manifest and its chain name exists.
- The manifest's state is the one its head entry signs.
- GC deletes no object that a manifest named within the retention window, less the delays defined below.
- A reconcile that finishes within that window finds every pack it needs.
- A pod never serves a cached snapshot whose `seq` is below the high-water `seq` it noted just before.
  Another request can raise the high-water `seq` between the two steps, in the code as in the model.

With a bucket writer, for every manifest a push or a read accepts:

- Its `seq` is at or above every `seq` the pod had accepted or committed before the read started.
- Its state is one that a signed entry at that `seq` produced.
  Every entry in the model has a state hash.

### Assumption on delivery

Spec 5 bounds when a writer sends a CAS, at 1 day after its first upload.
It doesn't bound when the store applies it.
The model adds a delivery delay `F`, the longest time between sending a CAS and the store applying it.
A live manifest never names a deleted object when retention is at least the commit bound, `F` and the clock skew together.
With 7 days and 1 day, `F` and the skew together must stay within 6 days.
The prototype finds a manifest that names a deleted pack when any of them is one tick larger.

GC ages a replaced pack from the checkpoint that replaced it.
The pack can stay in the manifest after that upload for the 60-second commit deadline and `F`.
The window in which a replaced pack stays readable is therefore 7 days less the skew, `F` and 60 seconds.
The implementation adds the delivery assumption and this window to Spec 3, section 7.

### Configurations and bounds

| Configuration | Bounds | Distinct states | Time |
|---|---|---|---|
| `commit` | 2 pods, 2 pushes to different refs, 1 compaction, 1 resend, 1 rebase | 1,934,984 | 79 s |
| `same-ref` | As `commit`, with both pushes to one ref | 1,302,960 | 18 s |
| `compact` | 1 pod, 1 push, 2 compactions, 1 resend, 1 rebase | 157,076 | 3 s |
| `read` | 1 pod, 2 pushes, 1 reader, 1 restart, 1 resend, 1 rebase | 203,364 | 3 s |
| `read-compact` | 1 pod, 1 push, 1 compaction, 2 readers, 1 rebase | 189,003 | 4 s |
| `gc` | 1 push, 1 compaction, repeated GC runs, 1 resend, 1 rebase, 5 ticks, retention 3, commit bound, `F` and skew 1 each | 21,921,839 | 182 s |
| `gc-checkpoint` | As `gc`, with 6 ticks, retention 4, 1 tick from checkpoint to CAS, no resend or rebase | 7,249,063 | 56 s |
| `gc-read` | As `gc`, with 1 reader, 2 packs at the start, no push and no resend | 485,954 | 4 s |
| `bucket-writer` | 1 pod, 2 pushes to one ref, 1 reader, 1 rebase, 1 forged write | 3,290,108 | 32 s |
| `bucket-writer-compact` | 1 pod, 1 push, 1 compaction, 1 reader, 1 rebase, 1 forged write | 1,691,766 | 16 s |

The times are from the prototype with 8 workers on a 12-core arm64 Mac.
TLC visited every state within these bounds and found no violation.
One configuration with every actor doesn't finish in minutes, so the actors are split over several.
A push, a compaction, GC and a reader together didn't finish in 15 minutes, so no configuration has all four.
The bounds are below the code's limits of 3 resends and 5 rebases.
The implementation may change a bound while every actor and rule above stays covered and the CI job stays under 30 minutes.

### Broken variants

A property that can't fail proves nothing.
`just model` therefore also runs variants that break one rule each, and fails unless TLC finds a violation of the property the variant names.
Each variant checks only that property, because one broken rule can violate several and TLC reports the first it finds.

- A 412 counts as a lost race and deletes the push's uploads.
- A folded entry counts as a conflict.
- A push skips the old OID check, on its snapshot or on a rebase.
- Compaction merges over another compaction's checkpoint.
- A writer ignores the 1-day bound.
- GC reads its clock after the manifest.
- GC ages a replaced pack from its own upload.
- A pod ignores its high-water `seq` when it reads a manifest, or when it serves its cache.
- A pod skips the state hash, or accepts a manifest without a head entry.
- Retention is one tick too short, or the commit bound, `F` or the skew is one tick too long.

The prototype caught all of them.
Dropping `writer_token` isn't on the list because the model passes without it.
Every commit and compaction adds a key with a fresh ULID to the manifest, which already makes its content unique.

### Where it runs

- `just model` runs every configuration and variant.
- A new workflow, `.github/workflows/model.yml`, runs it on pull requests that change `model/`, the `justfile` or the workflow.
  It has `contents: read` and uses the runner's Java (unverified that `ubuntu-latest` has a version TLC accepts).
- TLC reads neither the specs nor the Go code, so a run on their changes would repeat the last result.
  Instead, the `spec` skill gains a step that updates the model when a change alters a rule the model contains.

A violated property is first checked against the spec and the code.
If the protocol is wrong, it becomes an issue with a severity.

### Conformance

This ADR doesn't check the Go code against the model.
That needs histories from the fault-testing harness ([#448](https://github.com/KimNorgaard/margit/issues/448)).
The model keeps apart the requests that another actor can change, such as a manifest GET and the CAS after it.
It merges reads of immutable objects, such as a checkpoint chain, into the step that uses them, so a trace check has to group those requests.
TLC can check a recorded trace against a specification ([Cirstea et al., 2024](https://arxiv.org/abs/2404.16075)).

## Alternatives

- **P.**
  Its state machines read more like Go.
  `p check` samples schedules by default, and its exhaustive mode wasn't evaluated.
  PObserve checks logs against P's monitors, not against the model's transitions, which #447 asks for.
  It needs .NET and Java.
- **Apalache on the same TLA+ module.**
  It checks executions up to a fixed length, 10 steps by default, and the prototype's configurations are 31 to 47 steps deep.
  Its documentation calls it experimental.
- **A state explorer written in Go.**
  It needs no Java and could share types with the code.
  margit would then have to show that its own checker is correct, and TLC is an established tool.
- **TLC v1.8.0.**
  It was released on the day of this ADR, and [dependencies.md](../dependencies.md#updating-a-dependency) asks for versions at least 7 days old.

## Consequences

- Contributors who change the protocol need to read and edit TLA+.
- A pass holds only within the bounds and for the model, not for the Go code.
- The model checks safety only.
  It doesn't show that a push or a compaction finishes.
- No storage format, protocol or API changes, and nothing is breaking.
  Spec 3 gains the delivery assumption and the exact window, which describe today's behavior.
- The TLC jar gets a row in the [tool inventory](../dependencies.md#tools).
- Tests are the configurations and the broken variants.
