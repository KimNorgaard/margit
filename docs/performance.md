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
| Soak | 1 hour |

## Setup

- Server code at commit `4e79f71`, Go 1.27.5, git 2.54.0.
- Apple M3 Pro, 12 cores, 36 GiB, macOS.
- versitygw 1.12.0 from `just up`, on the same machine.
- A proxy in the test adds 20 ms before every store request, standing in for S3's first-byte latency.
  It doesn't limit bandwidth, so every download is as fast as the local disk.
  Real S3 or GCS throughput per stream wasn't measured, so the cold-start and compaction times below are lower bounds.
- Pods run inside the test process, as several `serve` instances on one bucket.
  They share the machine's CPU, and their goroutines, heap and open files are counted together.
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
"Updates/s" counts the updates done within the minute.

| Scenario | Bots | Updates/s | Attempts per update | p50 ms | p95 ms | max ms | Gave up | CAS conflicts | Store requests per update |
|---|---|---|---|---|---|---|---|---|---|
| 1 pod, one branch | 1 | 0.78 | 1.00 | 1273 | 1337 | 1388 | 0 | 0 | 24.2 |
| 1 pod, one branch | 2 | 0.88 | 1.40 | 1133 | 3632 | 19457 | 1 | 11 | 32.5 |
| 1 pod, one branch | 5 | 1.00 | 2.32 | 1047 | 27407 | 37292 | 2 | 31 | 49.2 |
| 1 pod, one branch | 10 | 0.98 | 3.91 | 1096 | 27474 | 40240 | 9 | 74 | 80.0 |
| 1 pod, one branch | 20 | 0.38 | 8.74 | 20544 | 41241 | 49854 | 14 | 218 | 186.7 |
| 3 pods, one branch | 1 | 0.78 | 1.00 | 1276 | 1341 | 1356 | 0 | 0 | 25.7 |
| 3 pods, one branch | 2 | 0.88 | 1.51 | 1138 | 6013 | 11922 | 1 | 15 | 38.0 |
| 3 pods, one branch | 5 | 1.05 | 2.43 | 962 | 16990 | 21272 | 5 | 43 | 57.5 |
| 3 pods, one branch | 10 | 1.15 | 3.79 | 906 | 24526 | 33679 | 10 | 108 | 83.6 |
| 3 pods, one branch | 20 | 1.12 | 6.43 | 2393 | 30016 | 31852 | 25 | 162 | 132.0 |
| 3 pods, own branch | 1 | 0.78 | 1.00 | 1280 | 1333 | 1379 | 0 | 0 | 25.7 |
| 3 pods, own branch | 2 | 1.78 | 1.03 | 1077 | 1131 | 4656 | 0 | 3 | 27.9 |
| 3 pods, own branch | 5 | 2.67 | 1.47 | 1144 | 3772 | 18729 | 0 | 77 | 39.2 |
| 3 pods, own branch | 10 | 2.63 | 2.22 | 2094 | 12473 | 28616 | 0 | 205 | 57.5 |
| 3 pods, own branch | 20 | 2.63 | 2.52 | 4930 | 23554 | 35870 | 0 | 270 | 66.3 |

Latency runs from a bot's first attempt at an update to the accepted push, fetch and commit included.
"CAS conflicts" counts pushes that `pre-receive` refused because the manifest changed after the push read it (`margit_pushes_total{result="conflict"}`).
No push got a 429.

- One branch takes about one update per second, whatever the number of pods.
  Each update needs a fetch, a commit and a push, and only one of the bots that started from the same tip can win.
- Two bots on one branch already need 1.4 to 1.5 attempts per update, with p95 latency of 4 to 6 seconds and an occasional update that gives up.
- With 5 or more bots on one branch, p95 latency exceeds 15 seconds and more updates give up.
- One pod still has conflicts.
  `git push` reads the ref advertisement before the push takes the repository lock, so another push can land in between.
- Bots on their own branches reach about 2.6 updates per second on 3 pods.
  Their refs never overlap, yet from 5 bots on, a third to 60% of their attempts fail on the manifest CAS, because any write to the repository moves the manifest.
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

Then 10 new pods start on the same bucket, one after another, and one client clones from each, all at once.

| Size MiB | Pods | Pod start s, max | Clone s, p50 | Clone s, max | All served s |
|---|---|---|---|---|---|
| 50 | 10 | 0.3 | 2.5 | 2.5 | 2.5 |
| 200 | 10 | 0.3 | 7.3 | 7.3 | 7.3 |

Each pod answered within 0.3 seconds of its start, and its downloads begin with the first requests.
Pods that start at the same moment weren't measured.
Ten cold pods then download the repository in parallel, and each clone takes about three times as long as one cold clone.
The pods share one machine's disk and CPU here, so the slowdown on separate machines is unverified.

A pod with an empty cache downloads the whole pack set before it serves the first request, under the repository's exclusive lock.
Without a bandwidth limit, the download adds about 20% to a clone.
On a real store, it adds the repository's size divided by the store's throughput per stream, which wasn't measured.

### Fetches

`TestPerfFetch`, a 50 MiB repository, warm pods.

| Clients | Clone s, p50 | Clone s, p95 | All served s |
|---|---|---|---|
| 10 on 1 pod | 1.5 | 1.5 | 1.5 |
| 50 on 1 pod | 5.1 | 5.2 | 5.2 |

| Pollers on 3 pods | Bot | Fetches/s | p50 ms | p95 ms | max ms | Store requests per fetch |
|---|---|---|---|---|---|---|
| 10 | none | 35.0 | 281 | 309 | 482 | 8.02 |
| 50 | none | 50.5 | 965 | 1399 | 2225 | 8.02 |
| 50 | 13 updates | 43.8 | 911 | 3048 | 9252 | 8.92 |

Pollers fetch in a loop without a pause.

- A fetch that finds nothing new costs 8 store GETs, one after another.
  Each of its two HTTP requests reads the name claim and the manifest to authorize the request, and the cache then reads the manifest again.
  The fourth GET of each request wasn't traced.
- A push makes the next fetch on each pod reconcile under the exclusive lock, so fetches queue behind it.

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
Measured with git 2.56.1, otherwise as in [Setup](#setup).

| Repositories | Maintenance sweep s | Event bridge sweep s | Manifest GETs per minute, both |
|---|---|---|---|
| 1,000 | 3.6 | 7.4 | 9,976 |

A first run gave 3.3 and 6.9 seconds.
The run also aimed at 10,000 repositories, but about 3,700 creations failed and the pod's store requests failed to connect, because the test machine ran out of ephemeral ports.
Docker on that machine reaches versitygw through an ssh port forward, and the busier sweeps open more connections through it.
So the 10,000 row isn't reported.
At the per-repository cost measured at 1,000, a sweep of 10,000 repositories would take about 36 seconds for maintenance and 74 for the event bridge (unverified).

- Maintenance spends about 3.6 ms on each repository and the event bridge about 7.4 ms, 14 to 16 times less than sequential sweeps.
- The event bridge sweep stays within its 10-second interval up to about 1,300 repositories, and the maintenance sweep within 1 minute up to about 16,000.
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
  Two bots add retries, p95 latency of several seconds and an occasional failed pipeline step.
  From 5 on, expect p95 latency above 15 seconds and regular failed steps.
  Give each bot its own repository, or batch updates in one pipeline step.
- **One repository takes about 2.6 pushes per second across pods**, even when every writer has its own branch.
  More pods don't raise it.
- **Bots must retry with jitter.**
  A rejected push needs a fetch and a new commit, and bots that retry in step starve each other.
- **10,000 refs per repository** are fine.
- **A cold pod downloads the whole repository before its first answer.**
  Plan for the repository size divided by the store's throughput on each pod start and on each eviction.
  A compaction costs a pod only the merged pack, unless it takes in the repository's largest pack.
- **Repositories per deployment.**
  With the default 16 sweep workers, the event bridge sweep stays within its 10-second interval up to about 1,300 repositories, and webhook delivery that relies on the sweep is delayed by the sweep's length beyond that.
  Idle repositories cost about 7 manifest GETs a minute each, and the event bridge reads as many cursors.

## Design changes

Each changes an accepted ADR, so each is likely to need a new one.

- Retry the manifest write when pushed refs don't overlap ([#290](https://github.com/KimNorgaard/margit/issues/290)).
- Repack busy repositories geometrically ([#291](https://github.com/KimNorgaard/margit/issues/291)), done in [ADR 0042](adr/0042-geometric-repacking.md).
- Cut store reads on a fetch ([#292](https://github.com/KimNorgaard/margit/issues/292)).
- Sweep repositories concurrently ([#293](https://github.com/KimNorgaard/margit/issues/293)), done in [ADR 0039](adr/0039-concurrent-sweeps.md).

## Open questions

- Throughput per stream on S3 and GCS, which sets the cold-start and compaction download times.
- Soak runs longer than 1 hour, which would cover GC deleting orphans after the retention window.
- Pods on separate machines, with their own CPU and network.
- Memory per pod in a real deployment, since these pods shared one process.
- Whether pod memory grows slowly over many hours.
