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
Goroutines and open files stayed flat in the 24-hour soak, but the run counts as failed because the test store dropped out (see [Soak](#soak)).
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

`TestPerfSoak`, 3 pods with webhooks on, 100 idle repositories and one busy repository of 50 MiB.
Three bots push to one branch, one per pod, and ten pollers fetch once a second.

Measured for 24 hours at commit `d26ed6a`, with pods in processes of their own as in [Setup](#setup).
Each row covers one hour and shows the highest 5-minute value, apart from the updates, which are the hour's total.
"Pod MiB" is the largest resident memory of one pod's margit-store, "With git MiB" adds its git processes, and "CPU cores" is the busiest pod's use.

| Hour | Updates | Push p95 ms | Fetch p95 ms | Max live packs | Gave up | Goroutines | Open files | Heap MiB | Pod MiB | With git MiB | CPU cores | Cache MiB |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 1 | 4291 | 1721 | 882 | 88 | 22 | 50 | 38 | 6 | 55 | 89 | 0.54 | 155 |
| 2 | 4102 | 2569 | 1284 | 97 | 19 | 55 | 34 | 12 | 66 | 106 | 0.48 | 158 |
| 3 | 4259 | 1104 | 793 | 91 | 20 | 54 | 34 | 18 | 83 | 124 | 0.47 | 162 |
| 4 | 4230 | 1030 | 782 | 94 | 20 | 52 | 34 | 24 | 100 | 138 | 0.49 | 168 |
| 5 | 4284 | 1044 | 782 | 100 | 21 | 48 | 33 | 32 | 120 | 158 | 0.50 | 170 |
| 6 | 4307 | 1016 | 783 | 96 | 20 | 51 | 32 | 37 | 130 | 169 | 0.51 | 175 |
| 7 | 4283 | 1010 | 775 | 101 | 20 | 49 | 33 | 45 | 148 | 185 | 0.52 | 178 |
| 8 | 4069 | 1061 | 805 | 101 | 21 | 48 | 31 | 51 | 160 | 199 | 0.50 | 182 |
| 9 | 4143 | 1078 | 777 | 104 | 21 | 48 | 33 | 59 | 175 | 211 | 0.47 | 186 |
| 10 | 4284 | 1057 | 766 | 110 | 20 | 58 | 38 | 63 | 184 | 222 | 0.47 | 191 |
| 11 | 4154 | 1053 | 780 | 110 | 20 | 46 | 31 | 68 | 211 | 245 | 0.46 | 194 |
| 12 | 3614 | 6811 | 1761 | 110 | 19 | 49 | 31 | 125 | 220 | 251 | 0.47 | 198 |
| 13 | 4072 | 2315 | 1205 | 110 | 20 | 53 | 33 | 81 | 223 | 262 | 0.49 | 201 |
| 14 | 4007 | 2420 | 1246 | 120 | 22 | 53 | 33 | 87 | 248 | 286 | 0.51 | 205 |
| 15 | 4001 | 1164 | 796 | 123 | 21 | 50 | 34 | 90 | 262 | 294 | 0.53 | 209 |
| 16 | 4007 | 3474 | 798 | 117 | 20 | 49 | 31 | 100 | 290 | 328 | 0.50 | 213 |
| 17 | 4070 | 1110 | 790 | 129 | 20 | 43 | 28 | 88 | 291 | 325 | 0.53 | 217 |
| 18 | 3905 | 1166 | 858 | 164 | 19 | 61 | 31 | 232 | 338 | 367 | 0.48 | 220 |
| 19 | 3767 | 3067 | 1578 | 131 | 20 | 52 | 34 | 113 | 314 | 344 | 0.48 | 224 |
| 20 | 3867 | 3654 | 1912 | 145 | 19 | 64 | 30 | 115 | 338 | 375 | 0.51 | 227 |
| 21 | 2510 | 30028 | 4411 | 80 | 20 | 48 | 44 | 126 | 340 | 363 | 0.46 | 230 |
| 22 | 2584 | 5055 | 2848 | 144 | 18 | 49 | 47 | 133 | 345 | 380 | 0.44 | 232 |
| 23 | 3087 | 31878 | 4223 | 103 | 18 | 48 | 47 | 172 | 360 | 393 | 0.45 | 235 |
| 24 | 3906 | 2700 | 1248 | 157 | 20 | 57 | 31 | 226 | 382 | 421 | 0.44 | 239 |

- Goroutines stayed between 34 and 64 and open files between 22 and 47 after the first hour, with no upward trend.
- About 5% of the bots' updates gave up, as in earlier runs.
- The pod with the maintenance lease grew in steps at each hourly GC run, because GC kept every checkpoint it had read.
  At hour 11.5, `ps` showed that pod at 209 MiB and the other two at 64 MiB.
  [#537](https://github.com/KimNorgaard/margit/issues/537) fixed that growth.
- The busiest pod used at most 0.54 cores.
- Hours 12 to 14 and 19 to 23 shared the machine with other test runs, which slowed pushes and fetches.
  The worst push p95 rows, at about 30 seconds, came in hours 21 and 23, and the cause wasn't separated from that load.
- In hour 18 the test store reset connections twice, for about 2 minutes in all, while other containers started on the same Docker VM.
  Three fetches got a 500 and the run counts as failed, and every pod served again once the store did.
- Max live packs stayed between 88 and 104 in the first 9 hours, and reached 110 to 164 in most later hours.
  Whether compaction falls behind over a longer run wasn't checked.

A 3-hour run at commit `5acf063`, after the fix, kept the heap at 4 to 7 MiB, against 5 to 18 MiB in the first 3 hours above.
Its pods still grew from 45 to 73 MiB of resident memory, against 83 MiB above, and the cause of that growth wasn't found.

## Limits for operators

These hold on the setup above and are lower bounds for a real store.

- **One branch takes about 1 update per second.**
  One bot per branch never retries.
  Two bots add retries and an occasional failed pipeline step.
  From 5 on, expect p95 latency above 15 seconds and regular failed steps.
  Give each bot its own repository, or batch updates in one pipeline step.
- **One repository takes about 4 to 5 pushes per second on 3 pods** when 5 or more writers each have their own branch.
  More writers add latency, about 0.23 seconds per writer at that rate.
- **Pod resources.**
  In the 24-hour soak, before the fix for [#537](https://github.com/KimNorgaard/margit/issues/537), one pod used at most 0.54 cores and 421 MiB with its git processes.
  The pods without the GC work used about 64 MiB.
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

Each changes an accepted ADR, so each is likely to need a new one.

- Retry the manifest write when pushed refs don't overlap ([#290](https://github.com/KimNorgaard/margit/issues/290)), done in [ADR 0043](adr/0043-disjoint-cas-retry.md).
- Repack busy repositories geometrically ([#291](https://github.com/KimNorgaard/margit/issues/291)), done in [ADR 0042](adr/0042-geometric-repacking.md).
- Cut store reads on a fetch ([#292](https://github.com/KimNorgaard/margit/issues/292)).
- Sweep repositories concurrently ([#293](https://github.com/KimNorgaard/margit/issues/293)), done in [ADR 0039](adr/0039-concurrent-sweeps.md).

## Open questions

- Throughput per stream on S3 and GCS, which sets the cold-start and compaction download times.
- GC deleting orphans after the retention window, which a 24-hour soak doesn't reach.
- Pods on separate machines, with their own CPU and network.
- Memory per pod in a real deployment, which shares no machine with other pods or the store.
- What makes pod memory grow by about 9 MiB an hour while the heap stays flat, and whether it levels off.
- Push latency at the burst target on a real store, where each manifest write takes longer than the 20 ms here.
