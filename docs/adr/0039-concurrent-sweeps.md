# 0039. Concurrent sweeps

- Status: accepted, delivery inside the sweep and nudges on the `Run` goroutine superseded by [0057](0057-webhook-queues.md), GC after a sweep in "Maintenance" superseded by [0066](0066-compaction-failures-and-gc-timing.md)
- Date: 2026-12-14
- Feature: Webhooks from WAL and Compaction, retention and GC (phase 1), upkeep in [#293](https://github.com/KimNorgaard/margit/issues/293)
- Supersedes: the sequential sweep in "Event bridge" and the scale claim under "Shard repositories across pods" in [0024](0024-webhooks.md), compaction inside the sweep in "Maintenance" in [0029](0029-compaction-and-gc.md), and the compaction term of the `sizeLimit` rule in "Budget" in [0037](0037-cache-eviction.md)

## Context

The event bridge sweep ([ADR 0024](0024-webhooks.md)) and the maintenance sweep ([ADR 0029](0029-compaction-and-gc.md)) each handle one repository at a time.
At the [target scale](../performance.md#scale-targets) of 1,000 repositories and 20 ms per store request, the bridge sweep takes 106 seconds against its 10-second interval, and the maintenance sweep 56 seconds against 1 minute ([performance.md](../performance.md#many-repositories)).
So a push whose nudge is lost reaches its webhooks up to about 2 minutes late, and ADR 0024's claim that one pod sweeps the target scale in well under the interval doesn't hold.
Maintenance also compacts inside the sweep, so a 10-second repack delays every repository after it.

## Decision

Each sweep handles repositories on a bounded pool of workers, and compaction runs outside the maintenance sweep with its own limit.

### Flags

| `serve` flag | Default | Effect |
|---|---|---|
| `-sweep-workers` | 16 | Repositories that each sweep handles at once |
| `-max-compactions` | 2 | Compactions that run at once on the maintenance lease holder |

`serve` refuses a value below 1 for either flag.

### Event bridge

- `Bridge.sweep` lists `names/` on one goroutine and hands each repository to one of `Config.Workers` goroutines.
  A worker reads the name claim when it isn't cached and runs `deliver` for the repository.
- One worker runs a repository's whole pass, from one manifest snapshot, so each webhook still gets each repository's events in sequence order.
  A receiver can get up to `-sweep-workers` requests at once, for different repositories.
- A mutex guards the name claim cache, the retry state and the backlog counts, and never covers store I/O.
- A second mutex covers the whole of `keep`, so only one worker reads or renews the lease at a time.
  `keep` still renews when `lease.RenewEvery / 2` has passed since the last successful renew, so a failed renew is retried by the next call.
  While a renew hangs, the other workers wait in `keep`, and the lease deadline bounds the wait.
- The sweep waits for every worker before it sets the backlog and records its duration.
  A worker that finds the lease lost or the pod shutting down stops, and the listing stops handing out repositories.
- Nudges are still handled on the `Run` goroutine between sweeps.

### Maintenance

- `Maintainer.sweep` lists `names/` on one goroutine and hands each repository to one of `Config.Workers` goroutines.
  A worker reads the name claim when it isn't cached, reads the manifest, records the reading for the fold rule and decides whether the repository is due.
  A mutex guards the name claim cache and the readings.
- A worker adds a due repository to a first-in, first-out queue, unless the repository is already queued or compacting, and moves on.
  A repository can join the queue again only after its compaction ends, so a busy repository gets one turn per pass through the queue and every due repository is compacted.
- While it holds the lease, `hold` runs `Config.MaxCompactions` goroutines that take repositories from the queue and compact them under the lease's work context.
  Each takes `foldTo` from the readings when the compaction starts.
  Readings only age, so a later start never folds an entry younger than `FoldAge`.
- The sweep doesn't wait for compactions.
  `hold` waits for the compaction goroutines before it returns, so `Run` writes the lease free only after they stop.
  A pod that takes the lease starts with an empty queue.
  A lost lease cancels the work context, which cancels running compactions as before.
- GC runs after a sweep, as before, and can overlap running compactions.
  ADR 0029 already allows this, because correctness doesn't depend on the lease and its tests run pushes, compactions and GC at once.

### Expected sweep times

Estimated from the measured per-repository cost at 20 ms per store request, divided by 16 workers (unverified until `TestPerfRepos` runs again).

| Repositories | Maintenance s | Event bridge s |
|---|---|---|
| 1,000 | 3.5 | 6.6 |
| 10,000 | 33 | 69 |

## Alternatives

- **A change feed in the bucket.**
  Pushes would append to a feed, and sweeps would stop reading every manifest.
  It needs a new format, a write on the push path and spec changes.
  It stays the upgrade path for deployments beyond the target scale ([architecture.md](../architecture.md#event-delivery)).
- **A store request rate limiter.**
  The interval and the repository count set the average request rate, and the worker count bounds the peak.
  A limiter would add a second knob that has the same effect as fewer workers.
- **Compaction inline in each worker, behind a semaphore.**
  A long repack holds a worker, and when every slot is busy, workers block and the sweep stretches again.
- **Skip a due repository when every slot is busy.**
  A sweep takes seconds and a repack longer, so the slots fill with the first due repositories in the listing and then sit idle until the next sweep.
  Busy repositories early in the listing would take every slot on every sweep, and later ones would never compact.
- **One flag per sweep.**
  At the target scale 16 workers bring both sweeps under their intervals.
  A second flag can come when a deployment needs to tune them apart.
- **Shard repositories across pods.**
  ADR 0024 rejected this, because pods would need to learn about each other.
  Workers in one pod reach the target scale without it.

## Consequences

- No format, bucket key, protocol or delivery guarantee changes.
  The change isn't breaking.
- The bridge reads every matching repository's manifest and cursor every 10 seconds, as ADR 0024 specified.
  The sequential sweep stretched that interval and hid the cost.
  At 1,000 repositories that a webhook matches, both sweeps read about 7,000 manifests and 6,000 cursors a minute.
  The sequential sweeps read about 1,300 manifests a minute.
- When compactions can't keep up, the queue grows to at most one entry per repository, and each due repository waits for those ahead of it.
- Up to `-max-compactions` repacks run at once.
  The operator sets the cache volume's `sizeLimit` to at least the budget, plus `-max-pushes` times 4 GiB, plus `-max-compactions` times twice the largest repository.
  Memory per repack wasn't measured.
- `docs/architecture.md` changes in the implementation, in "Event delivery" and the maintenance description.
- The implementation updates Spec 5 section 8.4 and Spec 10 section 5.2 with the `spec` skill, to say the holder handles repositories concurrently and compacts in the background.
- Tests:
    - With a fake store that adds latency, a sweep of many repositories finishes faster with more workers.
    - `serve` passes `-sweep-workers` and `-max-compactions` to both loops, and refuses 0 and negative values.
    - A compaction that blocks delays neither the sweep nor another repository's compaction.
    - No more than `MaxCompactions` compactions run at once, and no repository is queued or compacting twice.
    - With every slot busy on one repository that is always due, a repository later in the listing is still compacted.
    - `hold` returns only after its compactions stop when the lease is lost.
    - Each webhook gets each repository's events in order with several workers, under `-race`.
    - `TestPerfRepos` runs again, and its rows go into `docs/performance.md` and the "Very many repositories" row of `docs/limitations.md`.
