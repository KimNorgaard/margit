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

- push p95 is under 5 seconds at the burst target of 20 concurrent writers, each on its own branch,
- goroutines and open file descriptors stay flat after the first hour,
- `/readyz` answers 200 within 60 seconds of a pod's start with an empty cache.

The 24-hour soak, the pod resources and the pass criteria were set on 2026-12-15 as estimates, before any measurement against them.
The results below predate them and ran for at most 1 hour with no memory or disk limit.
In those results, 20 bots with a branch each on 3 pods had a push p95 of 4.9 seconds, and 20 bots on one branch had 30 to 49 seconds.
The 24-hour soak will also record CPU and memory use, which have no pass criterion, as a basis for recommending pod requests and limits.
Run it with `MARGIT_PERF_SOAK=24h`.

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

`just up`, then `just perf`, which runs every `TestPerf*` test in `cmd/margit-store/perf_test.go`.
`just perf '^TestPerfPush$'` runs one.
The tests have the `e2e` and `perf` build tags, so `just race`, `just e2e` and CI skip them.
They run without `-race`, which would distort the timings.
`MARGIT_PERF_STORE_DELAY` sets the injected latency, `MARGIT_PERF_DURATION` the length of each measured run (default 1 minute), and `MARGIT_PERF_SOAK` the soak (default 1 hour).
Each test prints its results as the Markdown tables below.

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
- After a compaction, the pod downloads only the merged pack.
  Before geometric repacking, at commit `4e79f71`, each compaction rewrote the whole repository, and the worst push at 1 GiB took 21 seconds while the pod downloaded it.
- The worst push at 1 GiB, 9.8 seconds, wasn't traced.
- The live pack count at the end depends on when the last sweep ran, between 16 and about 60.
- Objects from lost races reach GC by the rules of [ADR 0029](adr/0029-compaction-and-gc.md), which the GC tests cover.
  The 7-day retention window is longer than any run here, so these measurements don't show them deleted.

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

`TestPerfSoak`, 1 hour, 3 pods with webhooks on, 100 idle repositories and one busy repository of 50 MiB.
Three bots push to one branch, one per pod, and ten pollers fetch once a second.
Each row covers 5 minutes.

Measured at commit `bf2af0a` with git 2.56.1, otherwise as in [Setup](#setup).

| Minute | Updates | Push p95 ms | Fetch p95 ms | Max live packs | Gave up | Goroutines | Heap MiB | Open files | Cache MiB |
|---|---|---|---|---|---|---|---|---|---|
| 5 | 367 | 1081 | 708 | 80 | 15 | 131 | 7 | 68 | 150 |
| 10 | 358 | 3195 | 702 | 83 | 15 | 159 | 8 | 83 | 151 |
| 15 | 331 | 3304 | 852 | 82 | 14 | 144 | 7 | 77 | 151 |
| 20 | 366 | 3410 | 686 | 83 | 13 | 141 | 7 | 74 | 151 |
| 25 | 345 | 1080 | 732 | 80 | 14 | 125 | 7 | 66 | 152 |
| 30 | 366 | 1046 | 692 | 83 | 15 | 156 | 8 | 79 | 152 |
| 35 | 363 | 996 | 704 | 82 | 15 | 159 | 7 | 84 | 152 |
| 40 | 348 | 3355 | 724 | 82 | 14 | 139 | 7 | 74 | 152 |
| 45 | 360 | 926 | 693 | 82 | 20 | 170 | 8 | 85 | 153 |
| 50 | 346 | 4543 | 710 | 81 | 10 | 162 | 7 | 83 | 154 |
| 55 | 335 | 5378 | 760 | 77 | 12 | 176 | 7 | 90 | 154 |
| 60 | 333 | 3035 | 746 | 80 | 14 | 103 | 6 | 62 | 154 |

Goroutines ranged from 103 to 176 and open files from 62 to 90, with no upward trend.
The cache stayed between 150 and 154 MiB, and the heap between 6 and 8 MiB.
The run at commit `4e79f71`, whose heap rose to about 20 MiB, also held the test proxy's record of every manifest GET's time, which the test no longer keeps.
About 4% of the bots' updates gave up, as before geometric repacking.
Three bots on one branch retry each other's conflicts, and those retries set the push p95, which ranged from 0.9 to 5.4 seconds against 1.2 to 8.6 seconds at `4e79f71`.
The live pack count stayed between 77 and 83, against 82 and 91 at `4e79f71`, so reads still see dozens of packs just before each sweep.

## Limits for operators

These hold on the setup above and are lower bounds for a real store.

- **One branch takes about 1 update per second.**
  One bot per branch never retries.
  Two bots add retries and an occasional failed pipeline step.
  From 5 on, expect p95 latency above 15 seconds and regular failed steps.
  Give each bot its own repository, or batch updates in one pipeline step.
- **One repository takes about 4 to 5 pushes per second on 3 pods** when 5 or more writers each have their own branch.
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

Each changes an accepted ADR, so each is likely to need a new one.

- Retry the manifest write when pushed refs don't overlap ([#290](https://github.com/KimNorgaard/margit/issues/290)), done in [ADR 0043](adr/0043-disjoint-cas-retry.md).
- Repack busy repositories geometrically ([#291](https://github.com/KimNorgaard/margit/issues/291)), done in [ADR 0042](adr/0042-geometric-repacking.md).
- Cut store reads on a fetch ([#292](https://github.com/KimNorgaard/margit/issues/292)).
- Sweep repositories concurrently ([#293](https://github.com/KimNorgaard/margit/issues/293)), done in [ADR 0039](adr/0039-concurrent-sweeps.md).

## Open questions

- Throughput per stream on S3 and GCS, which sets the cold-start and compaction download times.
- Soak runs longer than 1 hour, which would cover GC deleting orphans after the retention window.
- Pods on separate machines, with their own CPU and network.
- Memory per pod in a real deployment, since these pods shared one process.
- Whether pod memory grows slowly over many hours.
