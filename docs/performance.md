# Performance

Scale targets, how margit was measured against them, and the limits operators should plan for.
The measurements answer [#209](https://github.com/KimNorgaard/margit/issues/209) and the load part of "Availability" in [storage-audit.md](storage-audit.md#availability).

## Scale targets

The targets come from the GitOps case: many pipeline bots writing to one repository that Flux polls.

| Dimension | Target |
|---|---|
| Repository size | 1 GiB pack set, typically 50 MiB |
| Refs per repository | 10,000 |
| Pushes on one repository | 1 per second sustained across pods, bursts of 20 concurrent writers |
| Fetches on one repository | 10 per second, and 50 concurrent clones |
| Pods | 3 typical, 10 at most, all 10 restarting at once |
| Repositories | 1,000 |
| Soak | 24 hours |
| Pod resources | 2 GiB memory, 20 GiB cache disk |

A run against these targets passes when:

- push p95 is under 6 seconds at the burst target of 20 concurrent writers, each on its own branch,
- goroutines and open file descriptors stay flat after the first hour,
- `/readyz` answers 200 within 60 seconds of a pod's start with an empty cache.

The 24-hour soak, the pod resources and the pass criteria were set on 2026-12-15 as estimates, before any measurement against them.
The push criterion was 5 seconds until 2026-12-18.
In 16 repeated runs the p95 ranged from 4.96 to 5.45 seconds, and 15 of them missed 5 seconds.
The push rate one repository takes sets that latency (see [Pushes on one repository](#pushes-on-one-repository)), so the criterion was raised to 6 seconds.
Goroutines and open files stayed flat in the 24-hour soak of 2026-12-18 (see [Soak](#soak)).
The soak runs 3 bots on one branch, not the burst target, so the push criterion rests on the burst runs in [Pushes on one repository](#pushes-on-one-repository).
Pods answer `/readyz` well within 60 seconds (see [Cold cache](#cold-cache)).
Run the soak with `MARGIT_PERF_SOAK=24h`.

## Setup

- Server code at commit `4e79f71`, Go 1.27.5, git 2.54.0.
- Apple M3 Pro, 12 cores, 36 GiB, macOS.
- versitygw 1.12.0 from `just up`, on the same machine.
- A proxy in the test adds 20 ms before every store request, standing in for S3's first-byte latency.
  It doesn't limit bandwidth, so every download is as fast as the local disk.
  Real S3 or GCS throughput per stream wasn't measured, so the cold-start and compaction times below are lower bounds.
- Each pod is a process of its own on one bucket, with `GOMEMLIMIT=2GiB` and a cache budget of 20 GiB.
  The memory limit covers the Go heap of margit-store, not its git processes.
  The pods share the machine's CPU and disk.
- Results without a note of their own come from before that, when the pods ran inside the test process without limits.
  Goroutines, heap and open files were then counted together.
- Bots and pollers are real `git` processes.
  A bot fetches its branch, commits a change to its own file and pushes, and retries a rejected push up to 10 times with exponential backoff and full jitter from 250 ms up to 8 s.
  An update that fails 10 times counts as given up.
- Repositories with data hold files of random bytes, which git can't compress or delta.

## Running the measurements

`just up`, then `just perf`, which runs every `TestPerf*` test in `cmd/margit-store`.
`just perf '^TestPerfPush$'` runs one.
The tests have the `e2e` and `perf` build tags, so `just race`, `just e2e` and CI skip them.
They run without `-race`, which would distort the timings.
`MARGIT_PERF_STORE_DELAY` sets the injected latency, `MARGIT_PERF_DURATION` the length of each measured run (default 1 minute), and `MARGIT_PERF_SOAK` the soak (default 1 hour).
Each test prints its results as the Markdown tables below.
With `go test -artifacts -outputdir DIR`, every pod writes a heap profile at start and every hour under `DIR/_artifacts`, and the soak logs each pod's `runtime/metrics` memory classes every hour.
Run the soak with `-timeout 25h` to pass `just perf` its own timeout of 4 hours.

After its table of updates, `TestPerfPush` prints a second table with the time that the bots spent in each stage of their attempts:

- `git fetch`.
- Local preparation, from `git reset` through `git commit`.
- `git push`, with accepted and failed pushes in separate rows.
  A failed push is any that `git push` reports as an error, such as a stale ref, a CAS conflict or a 429.
- The backoff between two attempts.

The stages of one bot don't overlap, but those of different bots do, so a total can exceed the length of the run.
The totals include updates that gave up and those that finished after the deadline, which "Updates/s" leaves out.
The bot measures each stage from outside git, so the `git fetch` and `git push` times contain both client and server work.

### Review storage

`just perf '^TestPerfReview$'` measures a repository with a [review index](adr/0089-review-index.md), as [ADR 0087](adr/0087-review-storage.md#consequences) requires.
[Results](#review-storage-under-load) has seventeen runs of it, two without and fifteen with [#1048](https://github.com/KimNorgaard/margit/pull/1048).

The test writes the review state and the ref policy to the bucket itself.
Every other record comes from a real push or API request to a pod without the injected latency:

- 1,000 pull requests, which all propose the same commit.
- 100,000 introducer records, from pushes of 1,000 commits each by one account, and one more for the proposed commit.
  `MARGIT_PERF_INTRODUCERS` sets another number, for example 2000 for a quick check of the test itself.

The test holds the maintenance lease while it writes these records, so no pod compacts meanwhile.
A repack that commits during a push to a repository with a review index makes the push fail with `fetch and push again` ([ADR 0087](adr/0087-review-storage.md)).
The test then compacts the repository once and releases the lease.

`just perf '^TestPerfReviewRefs$'` measures a push of 5,000 refs without commits, which [ADR 0089](adr/0089-review-index.md#consequences) requires.
See [one run](#creating-5000-branches).
It starts from the same repository, always with 100,001 introducer records, and doesn't run the workloads of `TestPerfReview`.
One new pod serves the repository with the injected latency, and the test clones it once from that pod.
A single `git push` over smart HTTP then creates 5,000 branches at the tip of `main`, a commit that the repository already has.

- The test prints how long the `git push` command took and how many store requests the pod sent meanwhile.
  It holds the maintenance lease, so compaction and GC add none, but the pod's other background requests count.
- It fails unless the push is one commit, and the manifest has exactly the old refs and the 5,000 new ones.
- The signed WAL entry must create exactly these 5,000 refs and have no pack.
- The index must have a ref record with the `seq` of the push for each new ref, and otherwise the same records as before.
- It compares the time with no limit, because the ADR sets none.

For `TestPerfReview`, three new pods then serve the repository with the injected latency and run their normal maintenance.
The test clones it once from each pod before the first table, and again before the burst, which starts after 3 idle seconds.
The test prints four tables:

- A push of 1,000 new commits, their approval and their merge into a branch that requires one approval, 10 times in a row through one pod.
  The registration between the push and the approval isn't timed.
  The merge has to finish within 60 seconds.
- 20 bots, each on its own branch, as in the last row of `TestPerfPush`.
  The [push criterion](#scale-targets) applies to this table.
  The test fails if no update succeeds.
- The time that these bots spent in each stage of their attempts, with the same stages and limits as the [second table of `TestPerfPush`](#running-the-measurements).
  The first six runs in [Results](#review-storage-under-load) predate this table.
- The Go heap of each pod during that burst.

After the second table, the test prints how much `margit_push_retries_total` grew during the burst, summed over the three pods.
This is a separate number from "CAS conflicts" in the table:

- A push retry happens inside a pod.
  The pod lost the manifest CAS to another write and checks the push again on the newer manifest ([ADR 0043](adr/0043-disjoint-cas-retry.md)).
  The client doesn't see it.
- A CAS conflict is a push that the pod refused, so the client has to fetch and push again.

One push can add several retries and still end as a conflict, and the last CAS that it loses may not lead to a retry.
The two numbers therefore don't add up to the number of lost CASes.
The test fails if a pod doesn't report the counter, so a printed 0 means that no push was retried.

The fourth table has the memory of the Go heap objects of each pod, the `heap/objects` class of `runtime/metrics`.
Each pod reads it about once a second, and the test collects the samples with their times.

- The baseline is the last sample from the 3 idle seconds between the clones and the burst.
- The peak is the highest sample from the start of the first bot until the last bot has ended.
  That includes the updates that end after the deadline, but not the metric reads before and after the bots.
- "Samples" counts the samples in that time, and "Longest gap" is the longest part of it without one.
  The heap can rise and fall between two samples, so the real peak can be higher, and more so with a long gap.
- After the burst, the test waits up to 30 seconds for a later sample from each pod, so that a slow write can't hide the last one of the burst.
- The test fails if a pod has no baseline, no sample during the burst or none after it.

Both values include dead objects that the garbage collector hasn't freed yet, such as those the clones left in the baseline.
They aren't the live heap after a collection, and the difference between them isn't the memory that the pushes need.
They also leave out the rest of the memory of margit-store and all memory of its git processes, so they don't show the resident memory of a pod.
The pods' background maintenance counts.

The first table's runs and the bots' branches add to the index, so by default the burst starts with 110,002 introducer records and 1,010 pull requests.
Before the first table and before the burst, the test counts the records in the stored index, prints the numbers and fails if they aren't the expected ones.

The test prints the times and doesn't compare them with these limits.
The store requests include those of the pods' background maintenance.

`TestPerfReview` doesn't control how full the leaves are that a push changes, so its results don't cover pushes into full leaves.

`just perf '^TestPerfReviewFullLeaves$'` measures a push of 1,000 commits into full leaves, which [ADR 0089](adr/0089-review-index.md#consequences) also requires.
See [one run](#splitting-1000-full-leaves).
Each commit's introducer record goes into a different leaf that has no room for it, so the push splits 1,000 leaves.

The test starts from the setup above, with 180,000 introducer records from pushes and one for the proposed commit.
Then it prepares the leaves:

1. It reads the stored index and picks 1,000 leaves that hold only introducer records.
1. It creates commits whose IDs fall in the ranges of these leaves, as many as each has room for.
   It can't choose an ID, so it tries commit messages until the ID fits.
1. It pushes these commits to `refs/heads/full` over smart HTTP, up to 1,000 at a time, through a pod without the injected latency.
   Storage writes every record itself, as for any other push.
1. It compacts the repository again and reads the index back.
   It fails unless 1,000 leaves would exceed 16 KiB with one more introducer record of the same account.

It makes the 1,000 commits of the measured push in the same way, one for each of these leaves, and each changes a file.
One new pod serves the repository with the injected latency, and the test clones it once from that pod.
A single `git push` over smart HTTP then moves `refs/heads/full` to the last of the 1,000 commits.

- The test prints how long the `git push` command took, how many store requests the pod sent meanwhile, and the leaves and branches before and after.
  It holds the maintenance lease, as `TestPerfReviewRefs` does.
- It fails unless the push is one commit that moves only this branch.
- The WAL entry must have a valid signature, name the account, have a pack and sign the new index root.
- The index must have an introducer record with the `seq` of the push for each new commit, the new `seq` for the branch, and otherwise the same records as before.
- Each of the 1,000 leaves must have become two, and every other leaf must still be one.
  The first and last record of each new leaf must be in the range of the same old leaf.
- It compares the time with no limit, because the ADR sets none.

The fixture has these limits:

- Real commit IDs are random, so a push seldom meets this many full leaves.
  The test measures the worst case for leaf splits, not a typical push.
- The commits that fill the leaves all have the same tree, so they add little pack data.
- The index is larger than in the other tests, about 240,000 introducer records.
- It is one push through one pod, so it gives no percentile and doesn't cover contention or retries.

`TestReviewLeafPlan` checks how the test picks leaves and commits, on a small index in memory.
It needs no servers, and measures nothing.

[ADR 0094](adr/0094-review-node-retention.md#consequences) requires a GC run with pushes and a pod restart.
[Results](#review-gc-cost) has one run of it.
Its fixture stores a review index, unreachable nodes and an observation whose ULIDs are 8 to 20 days old.
GC takes the age of an object from the `LastModified` in a listing, which an S3 client can't set, so the proxy that injects the latency also replaces it.

- The proxy changes only listings of the seeded repository, and in them only the `LastModified` of the seeded nodes and the seeded observation, to the time in their ULIDs.
  Objects that pods write keep their real dates.
- GC runs with its production window and clock.
- If the proxy can't date a listing, the pod gets a 502 and the test fails.
  It also refuses a page above 4 MiB and a node with a seeded tag that the seed didn't store.

`just perf '^TestReviewGCSeedAged$'` checks the fixture with 500 live and 200 unreachable nodes, and measures nothing.
GC keeps every node without the proxy, and with it deletes exactly the unreachable ones.

`TestPerfReviewGC` is that run, with 1.1 million live and 432,000 unreachable nodes and a fixed store latency of 20 ms.
It takes hours and tens of gigabytes, so it skips unless `MARGIT_PERF_REVIEW_GC=full`.
It needs an empty, disposable S3 store of its own on this machine, with the access key `margit` and the secret key `margit-secret`.
The test refuses an endpoint that isn't a loopback address and a store that has a bucket.
It leaves its own bucket behind, so delete the store after the run.

```sh
MARGIT_PERF_REVIEW_GC=full MARGIT_TEST_S3_ENDPOINT=http://127.0.0.1:<port> \
  just perf '^TestPerfReviewGC$' -timeout 12h -artifacts -outputdir <dir>
```

After the setup, the test waits at most 10 hours for GC to start, delete the first nodes and finish the pass after the restart.
The limit doesn't cover the setup, or the work after that pass, when the bots finish their last pushes, the pods stop and the test reads the indexes.
Only the `-timeout` of `go test` bounds those, and the test refuses to start if less than 11 hours of it are left.
`MARGIT_PERF_STORE_DELAY` and `MARGIT_PERF_DURATION` don't change this test.

1. Three pods serve the repository and run their normal maintenance.
1. Once one of them starts GC, four bots push through the other two, with one update due per second in total until GC is done.
1. When GC has deleted 1,000 of the unreachable nodes, the test stops its pod and starts a new one with an empty cache.
   Any of the three pods can then take over GC, also one that serves bots.
1. When the next pass finishes, the test stops the bots and the pods, lists the nodes that are left and reads both the observed and the current index whole.

The test prints:

- For each pass, its pod, its time and how many of the unreachable nodes it deleted.
- The time from the start of the first pass to the end of the last, which includes the restart.
- The updates due and accepted, their rate, retries and 429s, and the time that the bots spent in each stage.
  The p95 counts from when an update was due to its accepted push, over all due updates.
- The sampled peak of the Go heap objects of each pod, and the resident memory of the largest pod with and without its git processes.
- How many nodes are left that the current index doesn't name, and how many of them the fixture stored as unreachable.

It fails unless all of these hold:

- There are exactly two passes, the restart interrupts the first during its deletes, and the second starts after the restart, deletes nodes and finishes.
- No unreachable node of the fixture is left, and every node of the observed and the current index can be read.
- The bots started before the first pass, at least 0.95 updates per second were accepted before the bots were stopped, and more than 95% of the due updates were accepted in the end, so that there is a p95.

It compares the pass time, the memory and the p95 with no limit, because the ADR sets none.
With `-artifacts`, the test copies the whole log of each pod to `<dir>/_artifacts` after the second pass has finished and the pods have stopped.
If it fails before that, it copies no logs, and its output has only the last 4 KiB of each.
If `go test` reaches its `-timeout` first, the output doesn't have those either.

`just perf '^TestReviewGCRestart$'` does the same with 500 live and 1,000 unreachable nodes, a restart after 20 deletes and a limit of 5 minutes on the same wait for GC.
It runs against the store from `just up` and doesn't check when the bots started, their rate or whether there is a p95.
It checks the test itself, and its times aren't results for the ADR.

The [performance gate](review-workflow.md#production-rollout) (R2) stays open until every workload it lists has been measured.

### Check reports

`just perf '^TestPerfCheckReports$'` measures what check reports cost the pushes to the same repository, as [ADR 0098](adr/0098-required-status-checks.md#consequences) requires.
See [one run on macOS](#check-report-cost) and [two on Linux](#check-reports-on-linux).

The test makes two runs, one without reports and one with 20 reports for each push.
Both start from copies of the same objects in a fresh bucket, with one compacted repository that has review enabled and about 1,000 branches.
Each has three new pods with the injected store latency and their normal maintenance.

A run has one round that isn't measured and 10 that are.
In each round, 20 bots make one update each, all at once and each to its own branch, with real `git` processes and the retries in [Setup](#setup).
Each bot starts with an empty clone, so the latency includes the fetch of its branch.
Both runs therefore attempt the same 200 updates, and the second plans 4,000 reports.

With reports, the commits that the round before pushed get theirs while the bots push:

- A service account sends the reports over HTTP to the route of [Spec 13](spec/13-storage-api.md#491-reporting), spread over the three pods.
- Each commit has 10 checks.
  A check sends `pending` and, once that is recorded, `success` with the `seq` it got.
- One client sends all reports, one at a time.
  Storage retries a report at most five times after a lost compare-and-swap, so reports sent at the same time would refuse each other.
- The round ends when every report has ended.
  The pushes of a round can finish long before its reports, so many reports compete with no push.
- After a 429, a 503, `manifest_too_large` or no answer, the client sends the identical report again, up to 10 requests in all, with the backoff of a bot.
  The baseline stops on all other 409s, including `check_busy` and unknown codes.
  For comparison, [ADR 0137](adr/0137-check-report-contention.md) allows a reporter to resend the identical report up to twice for `check_busy`, with increasing randomized backoff within the original deadline.
  Both stop on `check_conflict`, even with an older server that uses it for contention.

A run is complete only if:

- All 200 updates were accepted.
- With reports, all 4,000 were recorded.
- With reports, every `git push` ran while the only request of a recorded report was in flight.
  A report that was sent again doesn't count, because its last request can return what an earlier one recorded, without a write.
  The fetch and the commit of a bot don't count as part of its push.

Otherwise the test fails with "incomplete measurement" and what is missing, and the row of the run says "incomplete".
A run without an accepted update has a row too, with "-" for each latency and each number per update.
Don't use such a run as the result for 20 reports per push.

The first table has one row per run, named after the reports recorded per accepted update.
"CAS conflicts" and "Push retries in pods" are the two counters that [Review storage](#review-storage) explains, and neither counts a report.
The store requests include those of the reports and of the pods' maintenance.

The second table counts every planned report as one of these:

- "Recorded" had a 200 with the result.
  The latencies cover only these reports, resent requests included.
- "Refused" ended with proof that nothing was recorded, which is a 409 with one of the route's codes and no earlier request in doubt.
- "Unknown" ended without that proof, so storage may have recorded it.
- "Not sent" is a `success` whose `pending` wasn't recorded.

"Overlapped a push" counts the reports recorded by their first request while a `git push` ran, and the column after it the pushes that such a request overlapped.
Both leave out every report that was sent again, so they can be too low.

Below the table, the test prints how often each answer without a result came.
Afterwards it lists the results of the commits, and fails if storage doesn't have the last recorded result of a check whose reports all have a known outcome.
It also fails on an answer that isn't a 200, 409, 429 or 503.
A lost reply doesn't fail it if a later request returns the result.
It compares no latency with a limit, because ADR 0098 sets none.

The test has these limits:

- The checks do no work between `pending` and `success`, but real ones do.
- Reports never compete with each other, but those of several CI jobs can.
- The client doesn't list the results before its first report, as a CI run has to.
- The review index is much smaller than in `TestPerfReview`, so don't compare the two.
- No rule requires the checks, so each first report also counts the commit's optional results.

`TestCheckReporter` checks how the client counts and resends reports, with a small HTTP server in the test, `TestCheckWorkload` checks when a run is complete, and `TestUpdateRow` checks the row of an incomplete one.
None of them needs another server.

### Concurrent check reports

`just perf '^TestPerfConcurrentCheckReports$'` measures check reports that compete with each other for the manifest ([#1249](https://github.com/KimNorgaard/margit/issues/1249)).
Add `-count=5` after the pattern to repeat it, with new buckets and pods each time.
[Results](#concurrent-check-report-cost) has three repetitions of it.

The test makes two runs, one with one reporter and then one with four.
Both start from copies of the same objects in a fresh bucket, set up as for [Check reports](#check-reports), with three new pods.
The test clones the repository once from each pod before it measures, and nothing pushes meanwhile.

- Every reporter uses the same service account, and all report on the same commit.
- The commit has 20 checks, each with a name of its own, so the runs plan 40 reports each.
  A check sends `pending` and, once that is recorded, `success` with the `seq` it got.
- The checks are split evenly, 20 for the one reporter or 5 for each of the four.
  A reporter sends one request at a time, without a pause between checks.
- Each check uses the same pod in both runs.
- A reporter resends and stops as in [Check reports](#check-reports).

The table has one row per run.
It counts each report as recorded, refused, unknown or not sent, and the latencies cover only recorded reports, as in [Check reports](#check-reports).

- "HTTP requests" are all requests that the reporters sent, and "Resent requests" are those after the first one of a report.
  Retries inside storage aren't in either.
- A proxy between the pods and the store counts the conditional writes of a manifest.
  "Manifest write attempts" are all that it received, also those that it couldn't forward.
  "Manifest writes answered 200" and "Manifest precondition failures" count the store's answers, the latter a 409 or 412.
- A precondition failure is a write that didn't replace the manifest.
  It isn't a count of retries, because storage doesn't try again after the last one of a report that it refuses.
- The manifest writes and the store requests include those of the pods' maintenance.

Below the table, the test prints how often each answer without a result came.
Refused, unknown and unsent reports are part of the result and don't fail the test, and it compares no time with a limit.

After each run, the test lists the results of the commit.
It fails if:

- A check has another result than its last acknowledged one, or none although one was acknowledged.
  If a later report of that check is unknown, its result is also accepted, but only with the state, reporter and `after` of that report.
- A check without an acknowledged result has one, unless its `pending` is unknown.
- Storage lists a result that isn't from one of the 20 checks, or two for one check.
- No report was recorded, or an answer wasn't a 200, 409, 429 or 503.

A run is one short burst, so repeat it before you compare the two rows.
The run with one reporter always comes first.

`TestReportConcurrently` checks how the checks are split, `TestReportPair` which outcome a check has, `TestCheckProblems` what the listing may contain, and `TestCountManifestWrites` which writes and answers count.
None of them needs another server.

### Branch movement lookups

`just perf '^TestPerfMovements$'` measures how storage looks up whether the branches of registered versions have moved ([Spec 5](spec/05-wal.md#344-reading-branch-movement)).
The results are input for the list limit of `moved-versions` in [ADR 0112](adr/0112-automatic-pull-request-versions.md).
[Results](#branch-movement-lookup-cost) has one run of it.
The test needs no servers, because it calls the lookup in its own process on an in-memory store.

The test builds the manifest's refs and the [review index](adr/0089-review-index.md) itself, as this history leaves them:

1. One push to a new repository creates 1,000 source branches and one target branch, `refs/heads/main`.
1. Review is enabled, which writes no introducer records.
1. 100 pushes bring 1,000 commits each to the target, which is the most that one push can introduce.
1. A person registers a first version of 1,000 pull requests, each with its own source branch.
1. One push moves the target and every second source by one commit each, and those 500 pull requests get an automatic version.
1. A last push moves every fourth source by another commit.

This gives 100,751 introducer records.
They add leaves and branches to the tree, but its root is at level 2 with or without them.
Nodes are about half full, as a split leaves them.
The refs are in the order that [Spec 4](spec/04-formats.md#3-manifest) requires, so the target comes after all 1,000 sources, and a lookup that needs its tip compares every name.

It looks up the current version of every pull request, in order of pull request ID, with 1, 10, 25, 50, 100, 250, 500 and 1,000 versions per request.
The requests run one after the other, and none keeps nodes for the next.
Each row of the table is one such pass, and the test fails if any answer is wrong.

- "Node GETs" counts the reads of index nodes.
  It is the same in every run.
- "Store wait" is simulated.
  Every GET advances a simulated clock by the store delay, 20 ms unless `MARGIT_PERF_STORE_DELAY` sets another, and nothing else does.
- "Processing" is the measured time of one more pass without the delay, so it depends on the machine.

The test doesn't cover the rest of a request, such as reading the manifest and authenticating the forge, which every request repeats.
It also doesn't cover concurrent requests.
[Source poll rounds](#source-poll-rounds) has a test of the forge's polling loop and of the comparison of each page in it.
ADR 0112 needs results for both before the interval and the limit are set.
Pull requests whose IDs are far apart share fewer nodes, so a request for them can need more GETs than the table shows.

### Source poll rounds

`just perf '^TestPerfAutomaticRound$'` measures full rounds of the forge's source poll ([ADR 0112](adr/0112-automatic-pull-request-versions.md#forge)) over 1,000 open pull requests of one repository.
It needs `MARGIT_TEST_POSTGRES_DSN`, as in [CONTRIBUTING.md](../CONTRIBUTING.md), and is skipped without it.
It needs no other server, so `just up` isn't necessary.

What is real and what isn't:

- PostgreSQL is real.
  The test creates a database of its own there and drops it at the end.
- The forge's part of a round is the real code, with its reads and writes in PostgreSQL.
- The answers about moved branches come from the real lookups on the index of [Branch movement lookups](#branch-movement-lookups), in the test's own process and on an in-memory store.
- No request goes over HTTP, and nothing authenticates the forge or reads a manifest.
  A real round repeats all of that for every question.

The index has 1,334 pull requests, because its history moves every fourth source again after the current version.
Those 334 are closed in PostgreSQL, so no source of the 1,000 open ones has moved.
The current version of 333 of the open ones is automatic.
The test writes these rows itself, with the IDs from the index, and then runs `ANALYZE`.

The rounds without a change have 10, 25, 50, 100, 250, 500 and 1,000 versions per page.
Each size gets one round that isn't measured and 10 that are, one after the other.

- "Questions" and "Node GETs" count the questions to storage and the reads of index nodes in one round.
  They are the same in every round of a row.
- "Round" is the measured time of the whole round.
- "Branch lookups" is the part of it spent answering the questions, without any store latency.
- "PostgreSQL and forge" is the rest, which is mostly the reads of the pages.
  Every size divides 1,000, so each round also reads an empty last page, and then an empty page of pending requests.
- "Store wait per round" is calculated, not measured.
  It is the number of GETs times `MARGIT_PERF_STORE_DELAY` (default 20 ms), because a round makes them one after the other.
  A round has no time limit of its own, so this number alone doesn't show whether its questions succeed.
- "Store wait per question, max" is the same calculation for the question with the most GETs.
- "Questions over their time limit" counts the questions whose calculated store wait reaches the time limit that the forge gave them.
  Those questions would fail, so don't choose a page size from a row where this isn't 0.
  Its store wait per round is only the number of GETs times the delay, not the time of a round that can succeed.
  A 0 doesn't show that every question succeeds, because the calculation leaves out HTTP, authentication, the read of the manifest, processing and any shorter limit in storage.

`go test -count=1 -tags e2e,perf -run '^TestRoundStoreWait$' ./cmd/margit-store/` checks this calculation without PostgreSQL.
It asks the same questions on a simulated clock with delays of 20 ms and 1 s, and fails unless exactly the questions counted as over a limit of 90 seconds time out.
It also fails unless each page comparison takes its number of node GETs times the delay.

The last row of that table is one round with 100 versions per page after 10 of the closed pull requests, whose sources have moved, are opened again.
Its registrations are synthetic, because a function in the test answers with fixed commits and registers nothing.
The row covers the forge's writes and the two further questions for each request, but no commit in storage.
It is a single run, so don't compare its times closely with the other rows.

A second table has the comparison of each page in the rounds without a change.
A page comparison is one question to storage, which looks up in the index whether the branches of every version in the page have moved.
The test times and counts each one separately, in the same rounds as the first table.

- "Page comparisons" is the number of measured ones, which is the questions of one round times 10.
- "Page comparison p50" and "max" are the measured times over all of them.
  They include the lookups in memory and the test's conversion of the question and the answer.
  They leave out store latency, HTTP, authentication, the read of the manifest, and the forge's read of the page from PostgreSQL and its check of the answer.
- "Node GETs per page, mean" is the node GETs of one round divided by its pages, and "max" is the most that one page needs.
  Both are the same in every round.

This isn't the comparison of two branches with git that a pull request's own page shows, which the test doesn't run.

A third table has the time that a round without a change waits for storage that never answers.
It is calculated from the time limit that each question gets, and leaves out the time in PostgreSQL.
The test doesn't wait for those limits.

The test fails if:

- a round without a change doesn't ask about each open version exactly once, in the expected order, or gets a wrong answer,
- the round with moves doesn't ask about each moved version exactly three times (in its page, before the send and before the publication) and about each other open version once, or gets a wrong answer,
- a round without a change records or sends a request,
- the round with moves doesn't publish exactly 10 versions,
- a round in which every question runs out of time doesn't still ask about each open version exactly once, in the expected order, or doesn't report the failures,
- a round that is canceled during a question starts anything more or records a request.

It doesn't cover several pods or repositories, other work in PostgreSQL, a long history of requests or a network between the forge and PostgreSQL.

#### Round results

One run on 2026-12-28 with PostgreSQL 17.12 on the same machine.
Race tests ran at the same time, so the round times include their load and small differences between rows mean nothing.

Rounds without a change, 10 measured per row:

| Versions per page | Questions | Node GETs per round | Round p50 ms, measured | Node GETs per question, max | Store wait per question at 1 s per GET, max s, calculated |
|---|---|---|---|---|---|
| 10 | 100 | 1427 | 1669 | 17 | 17 |
| 25 | 40 | 721 | 718 | 20 | 20 |
| 50 | 20 | 414 | 591 | 22 | 22 |
| 100 | 10 | 251 | 563 | 26 | 26 |
| 250 | 4 | 154 | 806 | 40 | 40 |
| 500 | 2 | 120 | 440 | 61 | 61 |
| 1000 | 1 | 101 | 520 | 101 | 101 |

| Versions per page | Page comparisons | Page comparison p50 ms | Page comparison max ms | Node GETs per page, mean | Node GETs per page, max |
|---|---|---|---|---|---|
| 10 | 1000 | 4.8 | 32.4 | 14.3 | 17 |
| 25 | 400 | 10.6 | 20.4 | 18.0 | 20 |
| 50 | 200 | 20.7 | 33.2 | 20.7 | 22 |
| 100 | 100 | 44.3 | 66.4 | 25.1 | 26 |
| 250 | 40 | 159.3 | 431.1 | 38.5 | 40 |
| 500 | 20 | 201.5 | 248.2 | 60.0 | 61 |
| 1000 | 10 | 484.3 | 613.7 | 101.0 | 101 |

The single round with 10 moves and synthetic registrations, at 100 versions per page, asked 31 questions with 443 node GETs and took 2,576 ms.

The forge gives each question 90 seconds.
At 1 second per GET, the slowest question waits 26 seconds with 100 versions per page and 101 seconds with 1,000, which is over that limit.
Larger pages need fewer GETs per round, but more in their slowest question.
These counts are the reason for an initial list limit of 100, with a target of 30 seconds for storage's own read deadline.
At 1 second per GET that leaves 4 seconds for everything the calculation leaves out, so it doesn't guarantee that a question succeeds in production.
The results don't choose an interval between rounds.

Storage that never answers is a different case, because then every question uses its whole time limit.
With 100 versions per page, a round without a change waits for 10 timeouts of 90 seconds one after the other, which is 900 seconds (calculated).

### Finding introduced commits

These benchmarks measure the local work of one commit attempt that finds the commits a push introduces ([Spec 4](spec/04-formats.md#356-changing-records)).
They run real git through the sandbox on a local cache and need no servers.

```sh
go test -run '^$' -bench '^BenchmarkIntroduced' -count 10 -timeout 1h ./internal/usecases/push
```

- `BenchmarkIntroducedPacks` has 128,000 commits in 1, 16 or 64 packs, and prints the total size of the pack indexes.
  `check` compares the local packs and indexes with the manifest.
  It looks up the type and size of every pack and index file, and opens, reads and hashes every index, so its time isn't the cost of hashing alone.
  `attempt` is a whole attempt for a push of one commit, `check` included.
- `BenchmarkIntroducedWalks` has 20,016 shared commits in 1, 4 or 16 unrelated histories, each with a branch that ends in 20 more commits.
  Only the number of shared commits is fixed, so the total grows from 20,036 commits with 1 history to 20,336 with 16.
  Compare `backdated=true` and `backdated=false` at the same number of histories.
  The push adds one commit to each history.
  With `backdated=true`, the 20 commits are far older than the rest, so git lists commits that the branch already reaches.
  Each history is long enough to fill the list of 1,001 commits, so the walks start over once per history.

Every timed attempt must return exactly the new commits, but the benchmarks don't count its git commands.
Before the timing starts, one untimed attempt runs through a script that counts git commands, and the benchmark fails if the number doesn't match the expected rounds.
`git-commands/op` is the count from that attempt.
`check` has no such count of its own.
The benchmarks repeat each attempt on the same files, so they don't cover reads from a cold disk.

## Results

### Pushes on one repository

`TestPerfPush`, one minute per row, with a fresh bucket and pods per row.
Measured at commit `a9e5e0c` with git 2.56.1, otherwise as in [Setup](#setup).
"Updates/s" counts the updates done within the minute.

| Scenario | Bots | Updates/s | Attempts per update | p50 ms | p95 ms | max ms | Gave up | 429 | CAS conflicts | Store requests per update |
|---|---|---|---|---|---|---|---|---|---|---|
| 1 pod, one branch | 1 | 0.90 | 1.00 | 1105 | 1182 | 1226 | 0 | 0 | 0 | 24.1 |
| 1 pod, one branch | 2 | 0.98 | 1.31 | 1025 | 1164 | 28001 | 1 | 0 | 9 | 30.8 |
| 1 pod, one branch | 5 | 1.08 | 2.39 | 937 | 15393 | 28045 | 4 | 0 | 43 | 51.0 |
| 1 pod, one branch | 10 | 0.98 | 3.82 | 1082 | 25559 | 30304 | 9 | 0 | 73 | 78.3 |
| 1 pod, one branch | 20 | 0.55 | 7.22 | 14313 | 49127 | 56029 | 13 | 0 | 193 | 151.0 |
| 3 pods, one branch | 1 | 0.90 | 1.00 | 1101 | 1147 | 1247 | 0 | 0 | 0 | 25.0 |
| 3 pods, one branch | 2 | 0.95 | 1.39 | 1036 | 1168 | 4707 | 2 | 0 | 8 | 35.3 |
| 3 pods, one branch | 5 | 1.10 | 2.33 | 909 | 18475 | 30376 | 5 | 0 | 45 | 55.9 |
| 3 pods, one branch | 10 | 1.17 | 3.71 | 876 | 26115 | 32034 | 10 | 0 | 101 | 82.0 |
| 3 pods, one branch | 20 | 1.08 | 6.78 | 2573 | 30266 | 39003 | 25 | 0 | 165 | 139.0 |
| 3 pods, own branch | 1 | 0.88 | 1.00 | 1125 | 1182 | 1282 | 0 | 0 | 0 | 25.0 |
| 3 pods, own branch | 2 | 1.95 | 1.00 | 1007 | 1147 | 1235 | 0 | 0 | 0 | 27.1 |
| 3 pods, own branch | 5 | 3.97 | 1.00 | 1222 | 1608 | 2193 | 0 | 0 | 0 | 30.3 |
| 3 pods, own branch | 10 | 3.87 | 1.00 | 2385 | 3873 | 5897 | 0 | 0 | 0 | 31.4 |
| 3 pods, own branch | 20 | 4.97 | 1.00 | 3908 | 4923 | 5565 | 0 | 0 | 0 | 31.8 |

The burst target row was run 16 more times, with pods in processes of their own, on three commits: `4f4307a`, `7904648` and `5acf063`.
Every run took 4.3 to 4.4 updates per second with one attempt per update, and the p95 ranged from 4.96 to 5.45 seconds, with no difference between the commits.
The 4.9 seconds above came at a higher rate than any of those runs.

Latency runs from a bot's first attempt at an update to the accepted push, fetch and commit included.
"CAS conflicts" counts pushes that `pre-receive` refused because the manifest changed after the push read it (`margit_pushes_total{result="conflict"}`).
No push got a 429.

- One branch takes about one update per second, whatever the number of pods.
  Each update needs a fetch, a commit and a push, and only one of the bots that started from the same tip can win.
- Two bots on one branch already need 1.3 to 1.4 attempts per update, an occasional update gives up, and the slowest accepted one took 28 seconds.
- With 5 or more bots on one branch, p95 latency exceeds 15 seconds and more updates give up.
- One pod still has conflicts.
  `git push` reads the ref advertisement before the push takes the repository lock, so another push can land in between.
- From 5 bots on their own branches, they reach about 4 to 5 updates per second on 3 pods, with one attempt per update and no CAS conflicts.
  Every push writes the one manifest, so that rate is the repository's limit, and more bots add latency, not updates.
  Each update then waits about the number of bots divided by the rate, 4.5 seconds for 20 bots.
  A push that loses the manifest CAS to a push on another ref commits again on the newer manifest, up to 5 times within 10 seconds ([ADR 0043](adr/0043-disjoint-cas-retry.md)).
  Before that retry, at commit `4e79f71`, they reached about 2.6 updates per second, and from 5 bots on a third to 60% of their attempts failed on the manifest CAS.
- Single-bot rows are about 15% faster than at `4e79f71`, where no retry can happen, so part of the other differences comes from git 2.56.1 or run-to-run variance (not separated).
- A bot without jitter in its retries can lose every attempt to a bot that retries at the same moment.

### Refs

`TestPerfRefs`, one pod.

| Refs | Manifest KiB | Push of one ref ms, p50 | ls-remote ms, p50 |
|---|---|---|---|
| 100 | 10 | 515 | 368 |
| 1,000 | 65 | 525 | 371 |
| 10,000 | 609 | 572 | 406 |

Every push reads, writes and reads back the whole manifest, which holds every ref.
At 10,000 refs that adds about 60 ms to a push.

### Cold cache

`TestPerfCold`.
A repository is pushed through one pod, then cloned twice from a pod that has just started.

| Size MiB | Push s | Cold clone s | Warm clone s | Server git peak RSS MiB | Store GETs, cold |
|---|---|---|---|---|---|
| 50 | 3.5 | 0.9 | 0.8 | 47 | 16 |
| 200 | 7.5 | 2.2 | 1.7 | 191 | 15 |
| 1024 | 47.1 | 8.6 | 6.7 | 1018 | 15 |

"Server git peak RSS" sums `git upload-pack` and `git pack-objects` on the pod.
It grows with the repository, because `pack-objects` maps the pack files it serves.

Then 10 new pods start on the same bucket at once, and one client clones from each as soon as it is ready.
Measured at commit `e715c45` with each pod in its own process, otherwise as in [Setup](#setup).
"All served" counts from the start of the first pod.

| Size MiB | Pods | Ready s, max | Clone s, p50 | Clone s, max | All served s |
|---|---|---|---|---|---|
| 50 | 10 | 0.4 | 2.4 | 2.5 | 2.8 |
| 200 | 10 | 0.4 | 7.9 | 7.9 | 8.3 |
| 1024 | 10 | 0.4 | 41.3 | 41.4 | 41.8 |

Every pod was ready within 0.4 seconds of the start, against the target of 60 seconds.
A pod is ready before it has any repository, and its downloads begin with the first requests.
Ten cold pods then download the repository in parallel, and each clone takes three to five times as long as one cold clone.
The pods share one machine's disk and CPU here, so the slowdown on separate machines is unverified.

A pod with an empty cache downloads the whole pack set before it serves the first request, under the repository's exclusive lock.
Without a bandwidth limit, the download adds about 20% to a clone.
On a real store, it adds the repository's size divided by the store's throughput per stream, which wasn't measured.

### Fetches

`TestPerfFetch`, a 50 MiB repository, warm pods.
Measured with git 2.54.0, otherwise as in [Setup](#setup), at commit `e8cc761` and with the changes of [ADR 0045](adr/0045-fetch-store-reads.md) (#292), in one session.

| Clients | Clone s, p50 | Clone s, p95 | All served s |
|---|---|---|---|
| 10 on 1 pod | 1.3 | 1.3 | 1.3 |
| 50 on 1 pod | 5.2 | 5.3 | 5.3 |

| Code | Pollers on 3 pods | Bot | Fetches/s | p50 ms | p95 ms | max ms | Store requests per fetch |
|---|---|---|---|---|---|---|---|
| `e8cc761` | 10 | none | 33.8 | 291 | 333 | 480 | 8.02 |
| ADR 0045 | 10 | none | 41.5 | 229 | 318 | 895 | 4.02 |
| `e8cc761` | 50 | none | 48.2 | 1011 | 1460 | 2240 | 8.02 |
| ADR 0045 | 50 | none | 48.5 | 996 | 1564 | 2447 | 4.02 |
| `e8cc761` | 50 | 12 updates | 40.3 | 973 | 3256 | 10377 | 8.90 |
| ADR 0045 | 50 | 11 updates | 44.9 | 877 | 2680 | 15371 | 4.53 |

Pollers fetch in a loop without a pause.

- `git fetch` sends three HTTP requests, because git sends the credentials in a remote URL only after a 401.
  A fetch that finds nothing new now reads the manifest once per request, and once more after the upload-pack body, so it costs 4 store GETs.
  Before, each request also read the name claim, and the two authorized requests read the manifest a second time.
- With 10 pollers, the p50 fell by about 60 ms, three GETs of 20 ms.
- With 50 pollers, throughput didn't change, so store reads aren't what limits it.
  The limit wasn't traced.
  Pods, git processes and the store share one machine here.
- A push makes the next fetch on each pod reconcile under the exclusive lock, so fetches queue behind it.

#### Read slots

`TestPerfFetch` with `MARGIT_PERF_FETCH_MIB` and `MARGIT_PERF_MAX_READS`, on commit `babd070` with the read slots of [ADR 0050](adr/0050-read-and-request-limits.md), in one session.
1000 slots stand in for no limit.

| Repository | `-max-reads` | Clients on 1 pod | Clone s, p50 | Clone s, p95 | All served s | Refused with 429 |
|---|---|---|---|---|---|---|
| 50 MiB | 16 | 10 | 1.1 | 1.1 | 1.1 | 0 |
| 50 MiB | 1000 | 10 | 1.0 | 1.0 | 1.0 | 0 |
| 50 MiB | 16 | 50 | 4.3 | 5.3 | 5.4 | 0 |
| 50 MiB | 1000 | 50 | 4.5 | 4.7 | 4.7 | 0 |
| 1 GiB | 16 | 10 | 13.0 | 13.2 | 13.2 | 0 |
| 1 GiB | 1000 | 10 | 11.5 | 11.7 | 11.7 | 0 |
| 1 GiB | 16 | 50 | 41.3 | 55.4 | 55.6 | 7 |
| 1 GiB | 1000 | 50 | 59.0 | 59.8 | 59.9 | 0 |

The percentiles count the clones that succeeded.

- At 50 MiB the slots cost under a second for 50 clients, and none waits long enough to be refused.
- At 1 GiB the pod is CPU-bound either way and serves about the same bytes per second.
  Without a limit every clone shares the CPU and takes about 59 seconds.
  With 16 slots, 43 clones finish sooner, and 7 wait past 30 seconds and get 429.
  git fails a refused fetch `POST` with exit 128 and doesn't retry it.
- The default stays 16, sized for the typical 50 MiB repository.
  A deployment that expects bursts of concurrent clones of 1 GiB repositories on one pod raises `-max-reads` or adds pods.

### Compaction under load

`TestPerfCompact`.
A repository holds one large pack, and a bot pushes to it about once a second for 5 minutes while maintenance compacts the bot's packs ([ADR 0042](adr/0042-geometric-repacking.md)).
Measured at commit `bf2af0a` with git 2.56.1, otherwise as in [Setup](#setup).

| Size MiB | Compactions | Compaction mean s | Bot updates | Push p50 ms | Push p95 ms | Push max ms | CAS conflicts | Gave up | Live packs after |
|---|---|---|---|---|---|---|---|---|---|
| 200 | 5 | 3.8 | 312 | 940 | 1084 | 3440 | 0 | 0 | 16 |
| 1024 | 4 | 3.5 | 261 | 1120 | 1196 | 9773 | 1 | 0 | 56 |

- Compaction took about the same time at 200 MiB and 1 GiB, which fits merging only the bot's packs.
  The test doesn't check the pack set after each compaction.
- Compaction downloads the merged packs one at a time, with one GET for each pack's data and one for its index.
  About 60 packs need about 120 GETs, which at 20 ms each is about 2.4 of the 3.5 seconds.
  The two GETs of a pack have since been made to overlap, and these numbers weren't measured again.
- After a compaction, the pod downloads only the merged pack.
  Before geometric repacking, at commit `4e79f71`, each compaction rewrote the whole repository, and the worst push at 1 GiB took 21 seconds while the pod downloaded it.
- The worst push at 1 GiB, 9.8 seconds, wasn't traced.
- The live pack count at the end depends on when the last sweep ran, between 16 and about 60.
- Objects from lost races reach GC by the rules of [ADR 0029](adr/0029-compaction-and-gc.md), which the GC tests cover.
  The 7-day retention window is longer than any run here, so these measurements don't show them deleted.

### Review storage under load

`TestPerfReview`, four runs on 2026-12-27 with the default sizes and one minute per burst ([what it measures](#review-storage)).
Runs 1 and 2 are the baseline.
Runs 3 and 4 include [#1048](https://github.com/KimNorgaard/margit/pull/1048), which lets a push that lost the manifest CAS download the packs it lacks and retry.
All four use the same fixture and settings.

- Runs 1 and 2: production code at commit `9694308a`, which wasn't merged then.
  Its push code is identical to that of [#1043](https://github.com/KimNorgaard/margit/pull/1043).
- Run 3: an earlier version of #1048, before it refused manifests that list a pack twice.
- Run 4: the final implementation of #1048, at its branch head `7006c582`.
  The squash commit on `main` has a different tree, because it also contains [#1047](https://github.com/KimNorgaard/margit/pull/1047).
  The branch head also has other changes that the code of runs 1 and 2 lacks, whose effect wasn't measured separately.
- Go 1.27.5, git 2.98.0, macOS on arm64, Apple M3 Pro.
- versitygw 1.12.0, on Docker with 4 CPUs and 8,309,272,576 bytes of memory.
- 20 ms of injected store latency.
- A local race test run overlapped the preparation of the repository in run 1.
  No other local test suite ran during run 2, and no race test run during runs 3 and 4.

The test compacted the repository to 1 pack and no WAL entries before it measured.
Pods that start cold with a compaction backlog weren't measured.

A push, an approval and a merge of 1,000 commits, each 10 times per run:

| Run | Step | p50 ms | max ms | Store requests, mean |
|---|---|---|---|---|
| 1 | Push | 2805 | 8121 | 1097.6 |
| 1 | Approval | 1936 | 2009 | 561.7 |
| 1 | Merge | 2254 | 2331 | 563.6 |
| 2 | Push | 2777 | 3077 | 1116.0 |
| 2 | Approval | 1957 | 2007 | 571.0 |
| 2 | Merge | 2231 | 2284 | 573.1 |
| 3 | Push | 2790 | 2942 | 1133.5 |
| 3 | Approval | 1948 | 2014 | 579.5 |
| 3 | Merge | 2237 | 2362 | 581.2 |
| 4 | Push | 2783 | 2875 | 1116.9 |
| 4 | Approval | 1905 | 1959 | 570.8 |
| 4 | Merge | 2223 | 2281 | 572.9 |

20 bots on 3 pods, each on its own branch:

| Run | Updates/s | Attempts per update | p50 ms | p95 ms | max ms | Gave up | 429 | CAS conflicts | Store requests per update |
|---|---|---|---|---|---|---|---|---|---|
| 1 | 1.53 | 2.55 | 6171 | 31691 | 51740 | 3 | 0 | 171 | 80.4 |
| 2 | 1.57 | 2.50 | 7695 | 27750 | 48382 | 1 | 0 | 170 | 78.3 |
| 3 | 2.38 | 1.01 | 7839 | 12736 | 17866 | 0 | 0 | 2 | 55.3 |
| 4 | 2.38 | 1.01 | 7662 | 12987 | 17902 | 0 | 0 | 2 | 55.2 |

- **The burst fails the [push criterion](#scale-targets) in all four runs.**
  The p95 was 31.7 and 27.8 seconds in the baseline and 12.7 and 13.0 seconds with #1048, against the limit of 6 seconds.
- "CAS conflicts" counts only the pushes that were refused with a conflict, which the client sees and has to fetch and push again.
  A lost CAS that the pod retries itself with success isn't in that column.
  `margit_push_retries_total` counts those retries, but the test didn't report it yet in these four runs, so their number is unknown.
  The drop from about 170 to 2 therefore doesn't show that fewer writes lost the CAS.
- The latencies cover only updates that succeeded, retries included.
  The updates that gave up after 10 attempts, 3 in run 1 and 1 in run 2, aren't in the percentiles.
  No update gave up in runs 3 and 4.
- The p50 of the burst didn't improve.
  It was 6.2 and 7.7 seconds in the baseline and 7.8 and 7.7 seconds with #1048.
- The merge meets its limit of 60 seconds.
  The slowest of the 40 merges took 2.4 seconds.
- The slowest push of 1,000 commits took 8.1 seconds in run 1 and 2.9 to 3.1 seconds in the others.
  The push criterion applies to the burst, not to these pushes.
- The cause of the remaining latency isn't known yet.
  The rows in [Pushes on one repository](#pushes-on-one-repository) come from older code and another git version, so the difference from them doesn't show what the review index costs.

#### Retries inside storage

A fifth run on 2026-12-28 used the default sizes and 20 ms of delay per store request, with the retry counter reported for the first time.
It ran on an Apple M3 Pro at `6f0e7123` with the test changes here, Go 1.27.5, git 2.98.0 and versitygw 1.12.0.
A local race suite overlapped the setup, and finished before the burst.

| 1,000 commits | Runs | p50 ms | Max ms | Store requests, mean |
|---|---|---|---|---|
| Push | 10 | 2808 | 2891 | 1128.8 |
| Approval | 10 | 1962 | 1991 | 577.3 |
| Merge | 10 | 2241 | 2348 | 579.4 |

In the one-minute burst, 20 writers on separate branches across three pods completed 2.32 updates per second.
The median update took 7,973 ms, the p95 took 12,691 ms and the slowest took 16,704 ms.
There were 1.02 attempts and 55.5 store requests per update, no 429 responses and no writer gave up.

The pods retried pushes 291 times and returned 3 CAS conflicts to clients.
The conflict count alone misses most of the contention.
The test doesn't time the retries separately, so it can't say how much they contribute to the p95.

The [performance gate](review-workflow.md#production-rollout) (R2) stays open.
The burst misses its criterion.

#### Heap during the burst

A sixth run on 2026-12-29 used the default sizes and 20 ms of delay per store request, and sampled the heap of each pod for the first time ([what it measures](#review-storage)).
It ran on an Apple M3 Pro with Go 1.27.5, git 2.98.0 and an isolated local versitygw.
The code was `40f7229b` with the changes of [#1270](https://github.com/KimNorgaard/margit/pull/1270) and the heap sampling, without the cache fix in [#1271](https://github.com/KimNorgaard/margit/pull/1271).
Local model and race suites overlapped the setup, and finished before the burst.

| 1,000 commits | Runs | p50 ms | Max ms | Store requests, mean |
|---|---|---|---|---|
| Push | 10 | 2789 | 2849 | 1127.6 |
| Approval | 10 | 1937 | 2008 | 576.3 |
| Merge | 10 | 2222 | 2310 | 578.1 |

The burst started with 110,002 introducer records and 1,010 pull requests.
In one minute, 20 writers on separate branches across three pods completed 2.35 updates per second.
The median update took 8,104 ms, the p95 took 12,061 ms and the slowest took 14,788 ms.
There were 1.01 attempts and 54.9 store requests per update, no 429 responses and no writer gave up.
The pods retried pushes 283 times and returned 2 CAS conflicts to clients.

These are update latencies, from the start of a bot's first `git fetch` to its accepted push.
They include the local commit and any retries with their backoff.
The run didn't report how long `git push` itself took, so it can't say how much of the p95 is the push.

The Go heap objects of each pod, over the 68.7 seconds until the last update ended:

| Pod | Baseline MiB | Sampled peak MiB | Samples | Longest gap s |
|---|---|---|---|---|
| 0 | 6.0 | 8.7 | 68 | 1.0 |
| 1 | 4.6 | 9.3 | 69 | 1.0 |
| 2 | 4.9 | 8.5 | 68 | 1.0 |

- The highest sample of any pod was 9.3 MiB.
  A higher peak between two samples would not show.
- The samples cover only Go heap objects, so they don't show the resident memory of a pod or the memory of its git processes.
- One run doesn't show how much the heap varies between runs, or how it grows with more writers or a larger index.
- The run doesn't measure the cost of index hashing or of repeated history walks.

The [performance gate](review-workflow.md#production-rollout) (R2) stays open.
The p95 of the burst is above the limit of 6 seconds in this run too.

#### Stages during the burst

A seventh run on 2026-12-29 used the default sizes, a one-minute burst and 20 ms of delay per store request, and reported the stages of the bots' attempts for the first time ([what it measures](#review-storage)).
It ran on an Apple M3 Pro against a dedicated local versitygw 1.12.0.
The code was `52c3a3e0`, with only the stage output added to the test.
No heavy local test suite ran at the same time.

| 1,000 commits | Runs | p50 ms | Max ms | Store requests, mean |
|---|---|---|---|---|
| Push | 10 | 2788 | 2865 | 1115.2 |
| Approval | 10 | 1906 | 1989 | 570.8 |
| Merge | 10 | 2231 | 2280 | 573.0 |

The burst started with 110,002 introducer records and 1,010 pull requests.
In one minute, 20 writers on separate branches across three pods completed 2.43 updates per second.
The median update took 7,722 ms, the p95 took 12,083 ms and the slowest took 13,688 ms.
There were 1.01 attempts and 53.4 store requests per update, no 429 responses and no writer gave up.
The pods retried pushes 314 times and returned 2 CAS conflicts to clients.

The 166 accepted updates took 168 attempts, including those that ended after the deadline:

| Stage | Count | Total ms | p50 ms | p95 ms | Max ms |
|---|---|---|---|---|---|
| `git fetch` | 168 | 489868 | 2634 | 6343 | 7562 |
| Local preparation | 168 | 14867 | 71 | 233 | 318 |
| `git push`, accepted | 166 | 764461 | 4766 | 7550 | 8547 |
| `git push`, failed | 2 | 10251 | 5365 | 5365 | 5365 |
| Backoff | 2 | 198 | 155 | 155 | 155 |

- The bots measure the stages from outside git, so the `git fetch` and `git push` times contain both client and server work.
  Retries inside a pod happen during `git push`, and the run doesn't time them separately.
- Each percentile is taken over its own stage, so the p95s don't add up to the p95 of an update.
- The failed pushes and backoffs have only two samples each, so their percentiles say little.
- It is one run of this workload on one machine with a local store.
  It doesn't show why a stage takes as long as it does.

The sampled Go heap objects of each pod, over the 68.5 seconds until the last update ended, with the same limits as in the [sixth run](#heap-during-the-burst):

| Pod | Baseline MiB | Sampled peak MiB | Samples | Longest gap s |
|---|---|---|---|---|
| 0 | 5.8 | 9.7 | 68 | 1.0 |
| 1 | 4.7 | 11.0 | 68 | 1.0 |
| 2 | 4.0 | 9.5 | 68 | 1.0 |

The [performance gate](review-workflow.md#production-rollout) (R2) stays open.
The p95 of an update is above the limit of 6 seconds in this run too.

#### Overlapping pack and index downloads

Four more runs compare commit `45e38f1e` with the same commit plus the change that downloads a pack's data and index at the same time.
Each used the default sizes, a one-minute burst and 20 ms of delay per store request, all on one Mac against an isolated versitygw:

```sh
MARGIT_PERF_DURATION=1m MARGIT_PERF_STORE_DELAY=20ms just perf '^TestPerfReview$'
```

The burst has 20 writers on separate branches across three pods.
The rows are in the order of the runs:

| Variant | Updates/s | Update p95 ms | Accepted `git push` p95 ms | Store requests per update | Retries inside the pods |
|---|---|---|---|---|---|
| Base | 2.35 | 12393 | 7560 | 53.8 | 309 |
| Overlapping | 2.60 | 11046 | 6925 | 53.2 | 330 |
| Overlapping | 2.60 | 10255 | 6524 | 54.1 | 346 |
| Base | 2.45 | 12071 | 7737 | 52.8 | 316 |

- Both runs with the change had more updates per second and lower p95s than both base runs.
  The store requests per update stayed about the same.
- Two runs per variant are too few to say how large the effect is.
  Other local activity overlapped the setup, and the load on the machine varied between runs.
- The runs don't show latency or cost in production.

The [performance gate](review-workflow.md#production-rollout) (R2) stays open.
The p95 of an update is above the limit of 6 seconds in all four runs.

#### Overlapping root read and commit search

On 2026-12-29, four more runs compared commit `1c636ec4` with the same commit plus the change that reads the root of the review index while the pod searches for the introduced commits.
Every push that changes the index needs that root.
The runs used the same command and burst as the [pack and index comparison](#overlapping-pack-and-index-downloads), each against a fresh local versitygw instance.
The table lists the runs in order.

| Variant | Updates/s | Update p95 ms | Accepted `git push` p95 ms | Store requests per update | Retries inside the pods |
|---|---|---|---|---|---|
| Base | 2.58 | 10922 | 6855 | 53.7 | 340 |
| Overlapping | 2.78 | 10161 | 6412 | 53.6 | 354 |
| Overlapping | 2.80 | 10022 | 6152 | 53.2 | 355 |
| Base | 2.60 | 10398 | 6732 | 53.3 | 333 |

- Both runs with the change had more updates per second and lower p95s than both base runs, but also more retries inside the pods.
  The store requests per update stayed about the same.
- Two runs per variant are too few to say how large the effect is.
- Earlier measurements that overlapped a heavy race suite are excluded.

The [performance gate](review-workflow.md#production-rollout) (R2) stays open.
The p95 of an update is above the limit of 6 seconds in all four runs.

#### Burst on Linux

On 2026-12-29, two runs of `TestPerfReview` at `5a1febf5` ran the test binary on Linux arm64.
Both used the default sizes, a one-minute burst and 20 ms of delay per store request, each against a fresh local versitygw instance.
The burst had 20 bots on separate branches across three pods.

The test binary was cross-compiled with Go 1.27.5.

```sh
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go test -c -tags e2e,perf ./cmd/margit-store
```

It ran in a `golang:1.27.5` container with git 2.47.3, on Docker with 4 CPUs.
The container shared the network namespace of versitygw, so the pods reached the store over loopback.

| Run | Updates/s | Update p50 ms | Update p95 ms | Update max ms | `git fetch` p95 ms | Accepted `git push` p95 ms | 429 | CAS conflicts | Retries inside the pods | Store requests per update |
|---|---|---|---|---|---|---|---|---|---|---|
| 1 | 4.57 | 4316 | 6521 | 10016 | 3872 | 4419 | 1 | 2 | 558 | 53.4 |
| 2 | 4.48 | 4263 | 7259 | 11832 | 3754 | 4381 | 0 | 3 | 562 | 53.8 |

No update gave up in either run.

Each run timed 10 pushes, 10 approvals and 10 merges of 1,000 commits each.
The table shows the slowest of each operation.

| Run | Push max ms | Approval max ms | Merge max ms |
|---|---|---|---|
| 1 | 2392 | 1854 | 2129 |
| 2 | 2312 | 1812 | 2166 |

- The merges meet their limit of 60 seconds.
- These runs aren't a controlled comparison of operating systems, so they don't show how much Linux changes the results.

The [performance gate](review-workflow.md#production-rollout) (R2) for [#39](https://github.com/KimNorgaard/margit/issues/39) and [#51](https://github.com/KimNorgaard/margit/issues/51) stays open.
The p95 of an update is above the limit of 6 seconds in both runs.

#### Burst on Alpine with Git 2.56.1

On 2026-12-30 two runs of `TestPerfReview` at `1e5bf413` repeated the [Linux burst](#burst-on-linux) on Alpine 3.25.1 as UID 65532.
Both clients and servers used Git 2.56.1, the version pinned in the Dockerfile.
The image and user also changed, so the runs don't isolate the effect of the Git version.

Each run used a fresh VersityGW with 20 ms of added delay per store request.
Ten pushes, approvals and merges of 1,000 commits each brought the index to 110,002 introducer records and 1,010 pull requests.
The slowest merge took 2,319 ms across both runs, within the 60-second limit.

Then 20 writers pushed to separate branches across three pods for one minute.
The rate counts updates completed by the deadline.
The counts and latencies include updates that finished after it.

| Run | Updates | Updates/s | Fetch p95 ms | Accepted push p95 ms | Update p95 ms | Store requests/update | Highest sampled Go heap per pod MiB |
|---|---|---|---|---|---|---|---|
| 1 | 289 | 4.48 | 3796 | 4387 | 6889 | 53.6 | 10.1 |
| 2 | 290 | 4.50 | 3782 | 4450 | 7079 | 53.3 | 10.5 |

Both runs had two push conflicts, no HTTP 429 responses and no abandoned updates.
The six-second criterion applies to a whole update, including fetch, local preparation and retries.
Both runs missed it.
[#1254](https://github.com/KimNorgaard/margit/issues/1254) records separate measurements of cache and queue waits during slow updates.

#### Retries on shared and separate branches

On 2026-12-30 [#1254](https://github.com/KimNorgaard/margit/issues/1254) repeated the [Linux burst](#burst-on-linux) at `14b4a819` with one writer, 20 on separate branches and 20 on `bot-0`.
Each bot edited its own file.
A temporary test change selected the writers and branches and collected the pod counters before and after each run.
The single writer used one of the three pods.

| Writers | Updates/s by 60 s | Completed including drain | Gave up after 10 attempts | Successful update p95 ms | Accepted push p95 ms | Store requests per completed update |
|---|---|---|---|---|---|---|
| 1 | 1.78 | 108 | 0 | 594 | 356 | 27.3 |
| 20 separate | 4.48 | 289 | 0 | 6846 | 4363 | 53.6 |
| 20 shared | 2.18 | 148 | 35 | 17153 | 326 | 84.7 |

An accepted push on the shared branch took 326 ms at p95, but this excludes failed attempts, fetching and backoff.
Even the 17,153 ms p95 for a whole update excludes the 35 updates that never landed.
Store requests include failed attempts and maintenance.

A second shared-branch run used the change in [#1388](https://github.com/KimNorgaard/margit/pull/1388) and a temporary build that distinguished stale refs before publication from those found after a lost manifest write.
Of 105 updates, 81 succeeded and 24 exhausted all ten attempts.
The client classified all 401 failed pushes.

| Reason | Failed attempts | Of these, in the 24 abandoned updates |
|---|---|---|
| Git reported `fetch first` | 211 | 131 |
| Storage found a stale ref before publication | 98 | 57 |
| Storage lost the manifest write and found a stale ref on retry | 92 | 52 |

The two storage rows account for all 190 conflicts the pods reported.
A bot can start from an old tip even if it never waits for a write on the server.
The first run didn't record individual errors, so these counts describe the second run only.

On separate branches, [#1388](https://github.com/KimNorgaard/margit/pull/1388) ran twice between two baseline runs at `e8835656`.
All updates completed in all four runs.
The p95 of an update was 6,756 and 6,998 ms without the change and 6,199 and 6,519 ms with it.
Store requests per update ranged from 53.8 to 54.3 across the four runs.
Neither run with the change met the six-second target.

#### Splitting 1,000 full leaves

On 2026-12-28, one run of `TestPerfReviewFullLeaves` took 19,118 ms for the push of 1,000 commits.
The pod sent 3,058 store requests with a delay of 20 ms per request.
The index grew from 1,178 leaves to 2,178 and from 18 branch nodes to 32.
All 1,000 selected leaves split in two.

The [fixture](#review-storage) took 61,774 commits to fill the leaves before the timed push, leaving 241,775 introducer records and 1,000 pull requests.
The run used an Apple M3 Pro, Go 1.27.5, git 2.98.0 and versitygw 1.12.0 with the fixture at `fe93aeb6` plus the benchmark changes.
Other race tests shared the machine, so the elapsed time includes contention for local resources.

#### Creating 5,000 branches

On 2026-12-28, one run of `TestPerfReviewRefs` created 5,000 branches without new commits in 2,519 ms.
The pod sent 51 store requests with 20 ms of injected delay per request, and the repository ended with 6,002 refs.
It ran on an Apple M3 Pro with Go 1.27.5, git 2.98.0 and versitygw 1.12.0, with the [review storage setup](#review-storage) at `fe93aeb6` and the benchmark changes.
This measures one push through one pod, so it doesn't establish a latency percentile or cover contention.

### Introduced commit cost

`BenchmarkIntroducedWalks` and `BenchmarkIntroducedPacks`, 10 runs per case on 2026-12-29 ([what they measure](#finding-introduced-commits)).
They ran at `0e361919` with the benchmark changes, on macOS with an Apple M3 Pro, Go 1.27.5 and git 2.98.0.
Each run reports its mean time per attempt, and the tables show the median, lowest and highest of the 10 means.

An attempt with 20,016 shared commits, split over unrelated histories:

| Histories | Backdated | Git commands | Median ms | Min ms | Max ms |
|---|---|---|---|---|---|
| 1 | No | 2 | 53.7 | 51.2 | 58.1 |
| 4 | No | 2 | 54.8 | 48.5 | 59.2 |
| 16 | No | 2 | 54.5 | 49.4 | 55.7 |
| 1 | Yes | 5 | 272.1 | 263.6 | 277.0 |
| 4 | Yes | 14 | 918.1 | 894.3 | 932.8 |
| 16 | Yes | 50 | 3237.1 | 3127.1 | 3313.0 |

The pack checks, and a whole attempt that includes them, with 128,000 commits:

| Packs | Index bytes, total | Check median ms | Check min to max ms | Attempt median ms | Attempt min to max ms |
|---|---|---|---|---|---|
| 1 | 3,585,100 | 2.21 | 2.20 to 2.22 | 48.3 | 47.5 to 50.3 |
| 16 | 3,601,180 | 3.77 | 3.71 to 3.85 | 58.0 | 52.4 to 60.1 |
| 64 | 3,652,636 | 8.86 | 8.60 to 9.41 | 63.9 | 59.0 to 66.9 |

- **Repeated walks.**
  Without backdated commits, the number of histories made little difference.
  With them, the walks start over for each history, and the median attempt with 16 histories took 3.2 seconds.
- **Pack checks.**
  From 1 to 64 packs, the median check took 4.0 times as long, while the index bytes to hash grew by 1.9%.
  Most of that growth therefore comes from the number of files, not from hashing more bytes (inferred).

The results have these limits:

- They cover only the local work of finding introduced commits.
  They leave out all server traffic, such as HTTP and store requests, and the other steps of a push.
- Attempts run one at a time, so the results don't cover concurrent pushes, and the benchmarks don't measure the heap.
- The case with 16 backdated histories is one push that updates 16 unrelated histories, built to make the walks start over.
  It doesn't describe the [benchmark with 20 writers](#review-storage-under-load), so its 3.2 seconds don't explain the latency there.
- Each of the 10 runs of that case timed a single attempt.
- The attempts read the same files again and again, so a cold disk can take longer.
- They ran on one machine, and its other load wasn't recorded.

The [performance gate](review-workflow.md#production-rollout) (R2) stays open.

#### Introduced commits during the burst

On 2026-12-30, three probed runs of `TestPerfReview` at `b904b2f4` timed `introducedCommits`, the search for introduced commits, under [concurrent pushes](#review-storage).
One unmodified run is the baseline for the burst only and didn't time the search.
All four runs used the [Linux setup](#burst-on-linux) with the same burst and store delay.
The probes were temporary, added with `go test -overlay`, and aren't in the repository.
They counted the calls and the history walks, and timed the search and its parts.
For each pack index, they timed reading and hashing together, from after the file was opened until its digest was compared.

| Run | Updates/s | Update p50 ms | Update p95 ms | Accepted `git push` p50 ms | Accepted `git push` p95 ms | Retries inside the pods |
|---|---|---|---|---|---|---|
| Unmodified | 4.50 | 4314 | 6674 | 2422 | 4268 | 567 |
| Probed 1 | 4.50 | 4304 | 6951 | 2424 | 4323 | 554 |
| Probed 2 | 4.40 | 4377 | 6386 | 2478 | 4216 | 561 |
| Probed 3 | 4.53 | 4182 | 6948 | 2402 | 4320 | 556 |

The search runs once per push attempt and again in full on each retry that gets that far.
The totals below are summed wall times of overlapping calls, not CPU time.
The search can also [overlap the read of the index root](#overlapping-root-read-and-commit-search), so the totals aren't the time that a faster search would save.
The hashed bytes are the input to the hash, not measured disk traffic.

| Probed run | First calls | Retry calls | Call p50 ms | Call p95 ms | All calls, s | Pack check, s | `rev-list`, s | `cat-file`, s | Hashed, all calls, GB | Hashed, retry calls, GB |
|---|---|---|---|---|---|---|---|---|---|---|
| 1 | 292 | 552 | 20.5 | 27.0 | 17.6 | 8.2 | 5.1 | 4.1 | 7.89 | 5.16 |
| 2 | 286 | 559 | 21.5 | 29.1 | 18.5 | 8.7 | 5.4 | 4.3 | 7.90 | 5.22 |
| 3 | 294 | 554 | 20.0 | 27.4 | 17.5 | 8.2 | 5.1 | 4.0 | 7.93 | 5.18 |

- The search took 59 to 65 ms per push attempt on average, retries included, so it is a small part of a push.
- Retry calls did about two thirds of the hashing, because each one checks every pack again.
  Reading and hashing the indexes took 83 to 84% of the pack check.
- No call repeated its history walk, so the slow case of the [backdated histories](#introduced-commit-cost) didn't occur.
- The third run also timed the steps before the search in all 556 retries.
  The recheck of the push took 0.07 s in total and never failed.
  `AddPacks`, which downloads the packs that the newer manifest adds, took 12.2 s, with a p50 of 21.7 ms and a p95 of 23.6 ms.
- Two `AddPacks` calls in that run returned `cache.ErrAddPacks`, which accounts for its 2 retries without a search.
  The error has several causes, and the run didn't record which one applied.
- The runs don't show what causes the rest of the latency, and they are too few to measure the overhead of the probes.

The [performance gate](review-workflow.md#production-rollout) (R2) stays open.
The p95 of an update is above the limit of 6 seconds in all four runs.

### Review GC cost

One full run of `TestPerfReviewGC` on 2026-12-29 passed all its checks ([what it measures](#review-storage)).
The measured tree is identical to `3b7a6660`, the branch head of [#1279](https://github.com/KimNorgaard/margit/pull/1279), and the machine was an Apple M3 Pro.
The store was an isolated local SeaweedFS 4.58 with the settings and the pinned image of `compose.yaml`, on a random loopback port.
The proxies added 20 ms to every store request of the pods.
The seeding and the final check of the nodes and indexes accessed the store directly, without that delay.

The setup stored 1,100,000 live and 432,000 unreachable nodes in 11 minutes and 11 seconds.
Before that, the repository was compacted to 1 pack and no WAL entries, and its index had 1,000 pull requests and 2 introducer records.
These aren't the counts at the start of GC, because the setup then committed a ref policy and the bots' branches, and the seeded index added 160 introducer records for almost every leaf.

| Pass | Pod | Seconds | Seeded unreachable nodes deleted | Finished |
|---|---|---|---|---|
| 1 | 0 | 1873.6 | 1,027 | No, stopped by the restart |
| 2 | 1 | 13530.9 | 430,973 | Yes, in 2 batches |

- From the start of the first pass to the end of the second, GC took 15,467.4 seconds, about 4 hours and 18 minutes.
- Pod 0 exited within 0.1 seconds of the signal, and pod 1 started the second pass 62.9 seconds after the signal.
  Pod 1 also served bots.
- **Garbage left.**
  None of the 432,000 seeded unreachable nodes was left.
  Another 139,351 stored nodes weren't in the current index, which had 1,100,000 nodes, as did the observed one.
  They include nodes that the pushes of this run replaced.
  GC has to keep them until the [retention rules](adr/0094-review-node-retention.md#deletion) allow their deletion, so they aren't garbage that this pass missed.

Four bots pushed through the two pods that didn't run the first pass:

| Updates due | Accepted before the stop | Updates/s | Not started | Retries | Gave up | 429 | Due to accepted p95 ms |
|---|---|---|---|---|---|---|---|
| 15,529 | 15,527 | 1.000 | 0 | 112 | 0 | 0 | 1394 |

The other 2 updates were accepted after the bots were told to stop, so every due update was accepted.
Every update started less than 7 ms after it was due.

| Stage | Count | p50 ms | p95 ms | Max ms |
|---|---|---|---|---|
| `git fetch` | 15,641 | 468 | 607 | 1232 |
| Local preparation | 15,641 | 65 | 78 | 4472 |
| `git push`, accepted | 15,529 | 706 | 839 | 1249 |
| `git push`, failed | 112 | 736 | 844 | 889 |
| Backoff | 112 | 137 | 224 | 244 |

The sampled Go heap objects of each pod:

| Pod | Role | Sampled peak MiB | Samples | Longest gap s |
|---|---|---|---|---|
| 0 | First pass, until the restart | 121.7 | 1,941 | 1.0 |
| 1 | Bots, and the second pass | 121.8 | 15,510 | 1.1 |
| 2 | Bots | 7.9 | 15,508 | 1.1 |
| 3 | Started after the restart | 5.0 | 13,567 | 1.0 |

The largest resident memory sampled was 179 MiB for a pod alone and 227 MiB for a pod with its git processes.
Higher peaks between two samples would not show.

The results have these limits:

- Other local builds and small relay tests overlapped part of the first pass.
  The times and latencies therefore aren't a baseline for an otherwise idle machine.
- It is one run on one machine with a local store, so it doesn't show the variation between runs or the cost on a cloud store.
- The p95 is for 1 update per second from 4 bots.
  It says nothing about the [burst of 20 writers](#review-storage-under-load), which still misses the push criterion.

The [performance gate](review-workflow.md#production-rollout) (R2) stays open because of that burst.

### Check report cost

`TestPerfCheckReports`, one run on 2026-12-28 with the default sizes ([what it measures](#check-reports)).
The storage code was that of [#1246](https://github.com/KimNorgaard/margit/pull/1246), with the benchmark changes.

- Go 1.27.5, git 2.98.0, macOS on arm64, Apple M3 Pro.
- versitygw 1.12.0 in a container of its own with new volumes, on Docker with 4 CPUs and 8,309,272,576 bytes of memory.
- 20 ms of injected store latency.

Both parts were complete.
20 bots on 3 pods, each on its own branch, for 10 rounds:

| Scenario | Updates | Attempts per update | p50 ms | p95 ms | max ms | Gave up | 429 | CAS conflicts | Push retries in pods | Store requests | Store requests per update | Total s |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| No reports | 200 of 200 | 1.01 | 5774 | 9301 | 10234 | 0 | 0 | 2 | 349 | 9258 | 46.3 | 97.9 |
| 20 reports per push | 200 of 200 | 1.00 | 5402 | 8781 | 10331 | 0 | 0 | 0 | 362 | 59420 | 297.1 | 1538.3 |

The reports of the second row, sent one at a time by one client:

| Reports planned | Recorded | Refused | Unknown | Not sent | Resent requests | Overlapped a push | Pushes that overlapped a report | p50 ms | p95 ms | max ms | Recorded per s |
|---|---|---|---|---|---|---|---|---|---|---|---|
| 4000 | 4000 | 0 | 0 | 0 | 0 | 40 | 200 of 200 | 371 | 416 | 8092 | 2.60 |

- **Store requests.**
  With 20 reports per push, the pods sent 251 more store requests per update, about 12.5 per report.
  This includes the pods' maintenance during the 1,440 seconds that the second part took longer.
- **Report throughput.**
  One client recorded 2.60 reports per second.
  At that rate, the 20 reports of one push take 7.7 seconds, so one serial client keeps up with about 0.13 pushes per second.
  The rate covers the whole second part, including the bursts of pushes.
- **Update latency.**
  The latencies in the first table run from just before the first `git fetch` of an update to its accepted push.
  They include the reset to the fetched branch, the local commit, the push, and any retries with their backoff.
  With reports, the p50 was 372 ms lower, the p95 520 ms lower and the maximum 97 ms higher.
  These differences don't show whether reports make updates slower or faster, because each scenario ran once and always in the same order.
- **Overlap.**
  Every push overlapped a report, but only 40 of the 4,000 reports overlapped a push, about 4 per burst of 20 pushes.
  The other 3,960 ran while no `git push` did, most of them after the pushes of their round (inferred from the times).
  The test doesn't count the reports that ran during the fetch or the commit of an update.
  The update latencies therefore don't show the effect of 20 reports competing with each push.

The run has these limits, besides those of [the test](#check-reports):

- It doesn't show what pushes cost while reports arrive at a steady rate, or from several clients at once.
- The report p50 and p95 cover all 4,000 reports, including the 40 that overlapped a push.
  The test doesn't report separate percentiles for reports with and without a competing push.
- The test counts no compare-and-swap that a report lost inside storage.
- The pods, the bots and versitygw shared one machine.
  A real object store wasn't measured.

#### Check reports on Linux

On 2026-12-29, two runs of `TestPerfCheckReports` compared the code before and after two changes, for [#1254](https://github.com/KimNorgaard/margit/issues/1254) and [#40](https://github.com/KimNorgaard/margit/issues/40).
[#1309](https://github.com/KimNorgaard/margit/pull/1309) downloads a pack and its index at the same time.
[#1314](https://github.com/KimNorgaard/margit/pull/1314) reads the root of the review index during the search for introduced commits.
Commit `d7028357` has neither change and `240b21a8` has both.

Each revision ran once, `d7028357` first, with the default sizes, 20 ms of delay per store request and a fresh local versitygw.
The setup was that of [Burst on Linux](#burst-on-linux), with `TestPerfCheckReports` as the test to run.

All 200 updates finished in each scenario.

| Code | Scenario | Updates | Attempts per update | p50 ms | p95 ms | max ms | Gave up | 429 | CAS conflicts | Push retries in pods | Store requests | Store requests per update | Total s |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| Before | No reports | 200 of 200 | 1.00 | 2941 | 5071 | 5364 | 0 | 0 | 0 | 350 | 8841 | 44.2 | 53.2 |
| Before | 20 reports per push | 200 of 200 | 1.00 | 3003 | 5184 | 5516 | 0 | 0 | 0 | 380 | 59091 | 295.5 | 1325.3 |
| After | No reports | 200 of 200 | 1.00 | 2465 | 4256 | 4649 | 0 | 0 | 0 | 354 | 8816 | 44.1 | 44.6 |
| After | 20 reports per push | 200 of 200 | 1.00 | 2458 | 4331 | 4552 | 0 | 0 | 0 | 370 | 58968 | 294.8 | 1317.4 |

One client sent the reports one at a time.

| Code | Reports planned | Recorded | Refused | Unknown | Not sent | Resent requests | Overlapped a push | Pushes that overlapped a report | p50 ms | p95 ms | max ms | Recorded per s |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| Before | 4000 | 4000 | 0 | 0 | 0 | 0 | 19 | 200 of 200 | 320 | 350 | 5535 | 3.02 |
| After | 4000 | 4000 | 0 | 0 | 0 | 0 | 17 | 200 of 200 | 321 | 351 | 4787 | 3.04 |

- The update p95 was lower after the changes, by 815 ms without reports and by 853 ms with them.
  One run per revision, always in this order, doesn't show how much of that comes from the changes.
  Other pull requests merged between the two commits.
- The runs with reports sent about 12.5 more store requests per report than those without, before and after the changes.
  That includes the pods' maintenance during the roughly 1,272 seconds that the part with reports took longer.
  Neither comparison establishes a repeatable saving in store requests.
- One client recorded about 3 reports per second in both runs.
- Every push overlapped a report, but only 19 and 17 of the 4,000 reports overlapped a push.
  The update latencies therefore don't show the effect of 20 reports competing with each push.

These runs don't replace the burst of the [performance gate](review-workflow.md#production-rollout) (R2), which stays open.
Here each of the 20 bots makes one update per round, and the next round waits for all reports.
In the [R2 burst](#burst-on-linux), the bots push continuously for one minute to a repository with a much larger review index.

### Concurrent check report cost

`TestPerfConcurrentCheckReports` with `-count=3` on 2026-12-28, for [#1249](https://github.com/KimNorgaard/margit/issues/1249) ([what it measures](#concurrent-check-reports)).
The store was a fresh, isolated versitygw on the same machine, with 20 ms added before every store request.
It ran on an Apple M3 Pro with Go 1.27.5 and git 2.98.0.

All three repetitions passed:

| Repetition | Reporters | Reports planned | Recorded | Refused | Unknown | Not sent | HTTP requests | Resent requests | p50 ms | p95 ms | max ms | Manifest write attempts | Manifest writes answered 200 | Manifest precondition failures | Store requests | Store requests per recorded report | Total s |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 1 | 1 | 40 | 40 | 0 | 0 | 0 | 40 | 0 | 364 | 404 | 451 | 40 | 40 | 0 | 487 | 12.2 | 14.4 |
| 1 | 4 | 40 | 29 | 7 | 0 | 4 | 36 | 0 | 556 | 1293 | 1302 | 101 | 29 | 72 | 1194 | 41.2 | 9.3 |
| 2 | 1 | 40 | 40 | 0 | 0 | 0 | 40 | 0 | 344 | 411 | 413 | 40 | 40 | 0 | 487 | 12.2 | 13.8 |
| 2 | 4 | 40 | 32 | 5 | 0 | 3 | 37 | 0 | 658 | 1858 | 1907 | 106 | 32 | 74 | 1235 | 38.6 | 10.5 |
| 3 | 1 | 40 | 40 | 0 | 0 | 0 | 40 | 0 | 329 | 388 | 398 | 40 | 40 | 0 | 487 | 12.2 | 13.4 |
| 3 | 4 | 40 | 28 | 7 | 0 | 5 | 35 | 0 | 593 | 1283 | 1551 | 93 | 28 | 65 | 1102 | 39.4 | 9.4 |

All 19 refusals were a 409 `check_conflict` with the message "other writes kept changing the repository during the request".

- One reporter had every report recorded, without a failed manifest write.
- Four reporters had 28 to 32 of 40 reports recorded.
  The others were refused, or not sent because their `pending` was refused.
- With four reporters, 65 to 74 manifest writes per run failed their precondition, and total store requests per recorded report, including those of refused reports and maintenance, more than tripled.
- The runs with four reporters were shorter, but they also recorded fewer reports, so their total times don't show a higher throughput.

These are three short bursts on one machine.
They show that reports sent at the same time for one repository can refuse each other, not how many reports a server or a real object store can take.

#### CI reports during a push burst

On 2026-12-30 [#1249](https://github.com/KimNorgaard/margit/issues/1249) combined `TestPerfReview` and `reportConcurrently` in a temporary test build at `919e6ecc`.
Each run used a fresh store and the [Linux burst](#burst-on-linux) with ten bots on each of pods 0 and 1, all on separate branches.
After five seconds one reporter started 20 checks on the bots' common starting commit.
It sent `pending` then `success` for each check in turn.
It skipped `success` if storage refused `pending`.
The reporter used either pod 0, which also served Git, or pod 2, which served no bot.
The manifest write counters confirmed the placement.

| Reporter pod in run order | Reports accepted by 60 s | Accepted including drain | Refused | Skipped | Checks successful out of 20 | Checks left pending | Report manifest conflicts / attempts | Git updates/s | Update p95 ms |
|---|---|---|---|---|---|---|---|---|---|
| 0 | 0 | 30 | 5 | 5 | 15 | 0 | 30 / 60 | 3.42 | 8283 |
| 2 | 18 | 18 | 12 | 10 | 8 | 2 | 115 / 133 | 3.05 | 10066 |
| 2 | 22 | 22 | 12 | 6 | 8 | 6 | 118 / 140 | 3.32 | 8386 |
| 0 | 0 | 30 | 5 | 5 | 15 | 0 | 32 / 62 | 3.87 | 7422 |

Every Git update eventually succeeded.
Every refused report received HTTP 409 `check_conflict` after competing writes.
No report had an unknown outcome and the final read agreed with the acknowledgements.
The separate pod recorded reports sooner, but still competed with pushes for the same manifest.
Measure completed checks as well as push latency when evaluating [write scheduling](https://github.com/KimNorgaard/margit/issues/1396).
These runs cover one batch on one commit and no pod failures.

### Branch movement lookup cost

`TestPerfMovements`, one run on 2026-12-28 with the default delay ([what it measures](#branch-movement-lookups)).
The index was in an in-memory store, and the 20 ms per GET were simulated, so no time here comes from a network or a real object store.
It had 104,752 records in 971 nodes, with its root at level 2.
Go 1.27.5 on macOS, Apple M3 Pro, with other programs running.

Each row looks up all 1,000 versions once:

| Versions per request | Requests | Node GETs | Node GETs per request, max | Store wait ms, simulated | Store wait per request, max ms, simulated | Processing ms, measured |
|---|---|---|---|---|---|---|
| 1 | 1000 | 7847 | 8 | 156940 | 160 | 408 |
| 10 | 100 | 1229 | 15 | 24580 | 300 | 435 |
| 25 | 40 | 578 | 16 | 11560 | 320 | 375 |
| 50 | 20 | 321 | 17 | 6420 | 340 | 353 |
| 100 | 10 | 193 | 20 | 3860 | 400 | 364 |
| 250 | 4 | 116 | 30 | 2320 | 600 | 400 |
| 500 | 2 | 90 | 45 | 1800 | 900 | 390 |
| 1000 | 1 | 76 | 76 | 1520 | 1520 | 399 |

### Many repositories

`TestPerfRepos`, idle repositories, one pod.
The maintenance sweep is timed by the burst of manifest GETs that starts when the pod takes the lease.
The event bridge sweep is the mean of `margit_eventbridge_sweep_duration_seconds` over its first three sweeps, with a webhook that matches every repository.

Both sweeps handle 16 repositories at once, the default of `-sweep-workers` ([ADR 0039](adr/0039-concurrent-sweeps.md)).
Webhook deliveries run beside the sweep and aren't part of its time ([ADR 0057](adr/0057-webhook-queues.md)).
Measured once on 2026-12-15 with the change that implements ADR 0057, otherwise as in [Setup](#setup).

| Repositories | Maintenance sweep s | Event bridge sweep s | Manifest GETs per minute, both |
|---|---|---|---|
| 1,000 | 3.3 | 5.7 | 12,471 |

With deliveries inside the sweep, two runs gave 6.9 and 7.4 seconds for the event bridge.
The run also aimed at 10,000 repositories, but about 3,200 creations failed and the pod's store requests failed to connect, because the test machine ran out of ephemeral ports.
Docker on that machine reaches versitygw through an ssh port forward, and the busier sweeps open more connections through it.
So the 10,000 row isn't reported.
At the per-repository cost measured at 1,000, a sweep of 10,000 repositories would take about 33 seconds for maintenance and 57 for the event bridge (unverified).

- Maintenance spends about 3.3 ms on each repository and the event bridge about 5.7 ms, 17 to 19 times less than sequential sweeps.
- The event bridge sweep stays within its 10-second interval up to about 1,700 repositories, and the maintenance sweep within 1 minute up to about 18,000, estimated from the cost per repository.
- The GET rate is measured over the bridge's first three sweeps, which include one maintenance sweep, so it overstates the steady rate.
  Six bridge sweeps and one maintenance sweep a minute read about 7,000 manifests at 1,000 repositories, and the bridge reads as many cursors as manifests.
- Compaction runs outside the sweep, so a long one delays neither the sweep nor more than the queued repositories behind it.

Before ADR 0039, the sweeps handled one repository at a time:

| Repositories | Maintenance sweep s | Event bridge sweep s | Manifest GETs per minute, both |
|---|---|---|---|
| 1,000 | 56.4 | 106.1 | 1,319 |
| 9,857 | 524.6 | 1,106.4 | 1,832 |

### Soak

`TestPerfSoak`, 3 pods with webhooks on, 100 idle repositories and one busy repository of 50 MiB.
Three bots push to one branch, one per pod, and ten pollers fetch once a second.

Measured for 24 hours from 2026-12-18 18:56 CET at commit `7ea860e`, whose code matches `92d9dd2`, with pods in processes of their own as in [Setup](#setup), git 2.54.0 and colima with 4 CPUs, 8 GiB and a 200 GiB disk for versitygw.
Only `just up`'s containers ran on the Docker VM, apart from a dagger engine that started with the VM and was stopped 6 seconds into the run.
Each row covers one hour and shows the highest 5-minute value, apart from the updates and give-ups, which are the hour's totals, and free memory, which is the lowest.
"Pod MiB" is the largest resident memory of one pod's margit-store, "With git MiB" adds its git processes, and "CPU cores" is the busiest pod's use.
"Load" is the machine's 1-minute load average, and "Free %" the share of memory macOS counts as available (`kern.memorystatus_level`).

| Hour | Updates | Push p95 ms | Fetch p95 ms | Max live packs | Gave up | Goroutines | Open files | Heap MiB | Pod MiB | With git MiB | CPU cores | Cache MiB | Load | Free % |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 1 | 4379 | 994 | 765 | 86 | 217 | 50 | 31 | 6 | 53 | 88 | 0.45 | 155 | 12.1 | 79 |
| 2 | 4221 | 1045 | 775 | 82 | 218 | 62 | 38 | 7 | 59 | 96 | 0.49 | 159 | 12.9 | 82 |
| 3 | 4266 | 1021 | 770 | 83 | 226 | 61 | 35 | 7 | 67 | 103 | 0.45 | 163 | 14.6 | 86 |
| 4 | 4272 | 1031 | 767 | 84 | 222 | 51 | 31 | 7 | 70 | 107 | 0.45 | 166 | 12.6 | 86 |
| 5 | 4194 | 1023 | 766 | 82 | 220 | 61 | 35 | 8 | 76 | 112 | 0.51 | 170 | 11.7 | 86 |
| 6 | 4261 | 1475 | 767 | 84 | 217 | 50 | 32 | 9 | 78 | 114 | 0.44 | 175 | 12.6 | 86 |
| 7 | 4171 | 1041 | 774 | 82 | 210 | 53 | 33 | 9 | 80 | 116 | 0.47 | 179 | 12.4 | 87 |
| 8 | 4179 | 1308 | 782 | 80 | 210 | 61 | 39 | 10 | 88 | 127 | 0.44 | 182 | 13.5 | 86 |
| 9 | 4219 | 1067 | 779 | 82 | 213 | 52 | 31 | 10 | 91 | 129 | 0.45 | 186 | 11.0 | 86 |
| 10 | 4143 | 1152 | 776 | 83 | 209 | 61 | 35 | 10 | 91 | 129 | 0.48 | 190 | 17.8 | 85 |
| 11 | 4194 | 1027 | 774 | 82 | 219 | 52 | 32 | 13 | 91 | 129 | 0.46 | 195 | 12.1 | 85 |
| 12 | 4157 | 4498 | 769 | 83 | 203 | 54 | 32 | 12 | 91 | 125 | 0.44 | 198 | 11.6 | 85 |
| 13 | 4207 | 3114 | 783 | 84 | 210 | 58 | 40 | 13 | 91 | 128 | 0.46 | 202 | 10.8 | 85 |
| 14 | 4212 | 1176 | 757 | 85 | 218 | 56 | 34 | 13 | 93 | 127 | 0.43 | 206 | 11.0 | 81 |
| 15 | 4166 | 1138 | 773 | 82 | 213 | 52 | 32 | 14 | 95 | 130 | 0.45 | 210 | 13.2 | 82 |
| 16 | 4280 | 1037 | 773 | 84 | 224 | 54 | 38 | 15 | 93 | 132 | 0.46 | 214 | 13.5 | 83 |
| 17 | 4205 | 1038 | 764 | 85 | 218 | 67 | 38 | 15 | 93 | 132 | 0.52 | 218 | 11.0 | 76 |
| 18 | 4120 | 1058 | 774 | 81 | 209 | 61 | 35 | 15 | 95 | 133 | 0.45 | 222 | 12.3 | 83 |
| 19 | 4104 | 3284 | 774 | 81 | 210 | 60 | 35 | 16 | 95 | 133 | 0.45 | 226 | 16.3 | 77 |
| 20 | 4117 | 1053 | 779 | 82 | 209 | 51 | 31 | 16 | 95 | 131 | 0.49 | 230 | 11.4 | 77 |
| 21 | 4186 | 1056 | 767 | 84 | 217 | 62 | 37 | 17 | 96 | 130 | 0.47 | 235 | 10.4 | 76 |
| 22 | 4175 | 1252 | 766 | 83 | 215 | 53 | 32 | 37 | 97 | 136 | 0.45 | 238 | 11.3 | 77 |
| 23 | 4097 | 1138 | 797 | 82 | 212 | 54 | 33 | 28 | 98 | 257 | 0.46 | 242 | 15.7 | 83 |
| 24 | 4226 | 1024 | 775 | 84 | 219 | 50 | 31 | 37 | 99 | 138 | 0.45 | 245 | 11.5 | 78 |

- The run passed, with no failed fetch or bot step.
  It meets the criterion for goroutines and open files.
  It doesn't measure the push criterion at the burst target or `/readyz` after a cold start, which [Pushes on one repository](#pushes-on-one-repository) and [Cold cache](#cold-cache) cover.
- Goroutines stayed between 35 and 67 and open files between 22 and 40 after the first hour, with no upward trend.
- Compaction keeps up.
  Max live packs stayed between 74 and 86 in every 5-minute row.
- With the test running, the load had a median of 9.6 over the 5-minute rows, and 90% of them stayed under 12.1, on 12 cores.
  The highest loads, 17.8 in hour 10, 16.3 in hour 19 and 15.7 in hour 23, came in rows whose push p95 stayed at about 1 second.
- The push p95 rose to 4.5 seconds in one row of hour 12, and to about 3 seconds in hours 13 and 19, in rows with a load of 7.9 to 11.5.
  Three bots share one branch, and 5% of their 100,751 updates gave up after 10 attempts, as in earlier runs.
- The busiest pod used at most 0.52 cores, and at most 99 MiB, or 138 MiB with its git processes.
  One row in hour 23 reached 257 MiB with git processes.

The pods' memory, from the hourly memory classes and heap profiles:

- The two pods without the maintenance lease grew from 26 to 31 MiB of runtime memory.
  Most of that, 3.3 to 9.0 MiB, is the runtime's memory profile buckets, one for each allocation stack seen, which grew more slowly each hour.
  Their runtime memory grew by less than 1 MiB in the last 6 hours, so it levels off.
- The pod with the lease grew from 30 to 71 MiB of runtime memory.
  Its live heap objects grew from 4 to 13 MiB, about 90 bytes per push.
  The heap profiles put about half of the growth they sample in the sets GC builds of every object history references, and the rest in other stacks too small to tell apart ([#659](https://github.com/KimNorgaard/margit/issues/659)).
  19 MiB more is heap memory released to the OS, which macOS still counts as resident (inferred from the totals).
- The largest pod's resident memory grew about 0.5 MiB an hour after hour 9, against 5 MiB an hour before.

The first 24-hour soak, at commit `d26ed6a`, counts as failed.
The test store reset connections for about 2 minutes in hour 18 while other containers started on the same Docker VM, and three fetches got a 500.
Other test runs shared the machine in hours 12 to 14 and 19 to 23, when the push p95 reached about 30 seconds.
It ran before the fix for [#537](https://github.com/KimNorgaard/margit/issues/537), and the pod with the lease grew to 382 MiB.

### Request tracing

On 2026-12-30 a temporary end-to-end test measured [request tracing](deployment.md#request-tracing) on Colima with four CPUs ([#1330](https://github.com/KimNorgaard/margit/issues/1330)).
One container ran the stock Linux arm64 storage binary from [PR #1405](https://github.com/KimNorgaard/margit/pull/1405) at `0b8cb022` (Go 1.27.5, `GOMAXPROCS=2`), Git 2.56.1, a test identity provider and a test archive.
Two others ran VersityGW 1.12.0 and an OTLP collector requiring mutual TLS.
Storage contacted VersityGW directly with no injected delay.
An internal Docker bridge with no gateway or default route isolated the trial from the internet.

At 100% sampling the collector checked the allowed fields and counted 39 spans for `push.advertise`, 23 for `push`, 23 for `approval` and 26 for `merge`.
Each of the three writes reported `committed` with one `wal.publish` and one `manifest.cas`.
The merge receipt, WAL and final refs agreed.

All storage timings came from Docker.
The baseline excluded storage tracing code.
It started at `76cb0b2c` and reversed the Go changes from #1403, #1402, #1399 and #1391 in that order to keep the cache change in #1400.
Off used `0b8cb022` without tracing flags, and 1% used the same binary with a collector at the default sampling rate.
Each of 240 rounds ran all three configurations, 40 rounds per ordering.
Each run used the same seed repository, a fresh bucket, process and cache, and no concurrent maintenance.
Push time includes the Git command and advertisement, and merge time covers the API round trip through the response body.
Both exclude registration and approval.

| Storage configuration | Push median, ms | Push p95, ms | Merge median, ms | Merge p95, ms |
|---|---:|---:|---:|---:|
| Baseline | 67.86 | 82.36 | 27.22 | 33.43 |
| Off | 66.16 | 76.98 | 26.54 | 33.01 |
| 1% | 66.62 | 77.27 | 26.46 | 30.59 |

All 720 runs ended at the same commit and sequence 25.
We paired times within each round and used ranks 105 and 136 of the 240 sorted differences for each median’s two-sided 95% confidence interval.
From baseline to off the median change was −1.621 ms per push [−2.424, −0.605] and −0.510 ms per merge [−0.770, −0.300].
From off to 1% it was +0.558 ms per push [−0.145, +1.205] and −0.119 ms per merge [−0.290, +0.091].
Both intervals for the change from off to 1% include zero.
The larger differences between baseline and off are unexplained and give no evidence that tracing speeds up requests.

At 1% the collector received 10 traces from 960 eligible requests, covering four pushes, one advertisement, three merges and two approvals.
There were no reported drops or export warnings.
The trial measured neither the added latency of an individual sampled request nor contention.

A separate export check on kind 0.33.0 (Kubernetes v1.37.0) used the same storage binary, verified by SHA-256.
Before starting the three trial pods we preloaded the images, disabled image pulls and removed the only node’s IPv4 default route.
The node had no IPv6 default route and CoreDNS had no upstream forwarding.
The pods ran storage with the test driver, VersityGW and the mutual TLS collector.
At 100% sampling the four trace summaries matched the Docker run, the merge receipt agreed with the final refs and storage reported zero drops.
This check did not test NetworkPolicy enforcement.

A separate [forge benchmark](https://github.com/KimNorgaard/margit/pull/1387) on 2026-12-30 rendered the anonymous `/acme` page over loopback on an Apple M3 Pro with one synthetic storage reply per request and no PostgreSQL.
Six fresh processes per configuration served 10,000 requests each (Go 1.27.5, `GOMAXPROCS=2`).
Both the off and 1% runs used `86b9746e`.
Median time per request was 91.38 µs before tracing (`e8835656`), 90.19 µs with tracing off and 90.83 µs at 1%.
The ranges overlapped.
At 1% the process allocated about 2 KiB more per request including the local collector, which received 615 traces without reported drops.

## Limits for operators

These hold on the setup above and are lower bounds for a real store.

- **One branch takes about 1 update per second.**
  In the [earlier benchmark](#pushes-on-one-repository), without a review index, one bot per branch never retried.
  Two bots on one branch add retries and an occasional failed pipeline step.
  From 5 on, expect p95 latency above 15 seconds and regular failed steps.
  Give each bot its own repository, or batch updates in one pipeline step.
- **One repository without a review index took about 4 to 5 pushes per second on 3 pods** in the same benchmark, when 5 or more writers each had their own branch.
  More writers added latency, about 0.23 seconds per writer at that rate.
  Don't plan with these numbers for a repository with a review index.
  With 20 writers on their own branches, the [review runs](#review-storage-under-load) with #1048 reached 2.32 to 2.45 updates per second and a p95 of 12 to 13 seconds before pack and index downloads overlapped.
  The two runs with [overlapping downloads](#overlapping-pack-and-index-downloads) reached 2.60 updates per second and a p95 of 10.3 and 11.0 seconds, too few runs to plan with the difference.
  The five runs with #1048 that report attempts had 1.01 to 1.02 per update.
  The two runs without #1048 reached 1.53 to 1.57 updates per second with 2.50 to 2.55 attempts, and some updates gave up.
- **Pod resources.**
  In the 24-hour soak, the busiest pod used at most 0.52 cores and 99 MiB, or 138 MiB with its git processes apart from one 5-minute row at 257 MiB.
  Since [ADR 0072](adr/0072-gc-memory.md), the pod with the maintenance lease holds about 90 bytes for each push of the last 7 days, measured in a unit test, and at most 14 MB for each year that a repository compacts every minute (estimated).
  The soak ran before that change.
  Start with requests of 0.5 CPU and 512 MiB per pod and the 2 GiB limit of the targets, with `GOMEMLIMIT` below the limit to leave room for git processes.
  Raise them for repositories larger than 50 MiB or for more writers.
- **On GCS, plan for 1 push per second on one repository.**
  GCS documents a limit of one write per second to the same object name, and every push writes the manifest.
  On a real bucket, one writer that offered 4 manifest-style writes per second got 2.64 per second accepted, with 32 replies of 429 for 120 writes ([Spec 2](spec/02-object-store.md#a4-write-rate-per-object)).
  That measured the store alone.
  Real pushes on GCS, and the target of 20 concurrent writers in a burst, weren't measured.
- **Bots must retry with jitter.**
  A rejected push needs a fetch and a new commit, and bots that retry in step starve each other.
- **10,000 refs per repository** are fine.
- **A cold pod downloads the whole repository before its first answer.**
  Plan for the repository size divided by the store's throughput on each pod start and on each eviction.
  A compaction costs a pod only the merged pack, unless it takes in the repository's largest pack.
- **Repositories per deployment.**
  With the default 16 sweep workers, the event bridge sweep stays within its 10-second interval up to about 1,700 repositories, and webhook delivery that relies on the sweep is delayed by the sweep's length beyond that.
  Idle repositories cost about 7 manifest GETs a minute each, and the event bridge reads as many cursors.

## Design changes

Each changes an accepted decision and requires a new ADR.

- Retry the manifest write when pushed refs don't overlap ([#290](https://github.com/KimNorgaard/margit/issues/290)), done in [ADR 0043](adr/0043-disjoint-cas-retry.md).
- Repack busy repositories geometrically ([#291](https://github.com/KimNorgaard/margit/issues/291)), done in [ADR 0042](adr/0042-geometric-repacking.md).
- Cut store reads on a fetch ([#292](https://github.com/KimNorgaard/margit/issues/292)).
- Sweep repositories concurrently ([#293](https://github.com/KimNorgaard/margit/issues/293)), done in [ADR 0039](adr/0039-concurrent-sweeps.md).

## Open questions

- Throughput per stream on S3 and GCS, which sets the cold-start and compaction download times.
- GC deleting orphans after the retention window, which a 24-hour soak doesn't reach.
- Pods on separate machines, with their own CPU and network.
- Memory per pod in a real deployment, which shares no machine with other pods or the store.
- Push latency at the burst target on a real store, where each manifest write takes longer than the 20 ms here.
