# 12. Operations

- Status: draft
- Updated: 2027-01-01

## Abstract

This document specifies what a margit storage pod tells the system that runs it.
Each pod serves two probes for Kubernetes and a Prometheus metrics endpoint on a listener of their own.
The probes never ask the object store anything, because every pod shares the store and a shared failure must not empty a Service.
The metrics carry no repository names and no secrets, so a monitoring system can hold them without learning anything about the data.
A forge has an optional metrics listener.
Both servers can send request traces to a collector in the cluster.
This document also specifies the files that give a pod its review markers and its forge clients.

## 1. Introduction

A pod is useful to its operator in two ways.
It must say whether it can take traffic, and it must say how its work is going.
Kubernetes asks the first question through probes, and Prometheus asks the second by scraping metrics.

Both answers are a contract.
Operators write probe settings, dashboards and alerts against the paths, status codes, metric names and labels below.
Renaming any of them breaks those, and is a breaking change.

The design follows [ADR 0032](../adr/0032-health-endpoints-and-metrics.md), and [ADR 0129](../adr/0129-forge-metrics-listener.md) for the forge.
In this document, a pod is a storage pod unless the text says that it is a forge pod.

## 2. Requirements language

The key words "MUST", "MUST NOT", "SHOULD", "SHOULD NOT" and "MAY" in this document are to be interpreted as described in BCP 14 (RFC 2119, RFC 8174) when, and only when, they appear in all capitals.

## 3. The admin listener

A pod serves the probes and metrics on a second HTTP listener, the admin listener, apart from the listener that serves Git.
In this document the Git listener means the HTTP listener behind the ingress.
[Spec 15, Git over SSH](15-git-ssh.md#7-startup-and-shutdown) describes the optional TCP listener.
The admin listener is not meant to be, so it needs no authentication, and an operator restricts who reaches it, for example with a Kubernetes NetworkPolicy.

The admin listener listens on `:8081` unless the operator configures another address.

| Path | Methods | Answer |
| --- | --- | --- |
| `/livez` | `GET`, `HEAD` | Section 4. |
| `/readyz` | `GET`, `HEAD` | Section 4. |
| `/metrics` | `GET`, `HEAD` | Section 5. |

Any other path MUST be answered with `404 Not Found`.
Any other method on these paths MUST be answered with `405 Method Not Allowed`.
The Git listener MUST NOT serve these paths.

The admin listener MUST open before the pod starts its startup steps, and MUST stay open until the Git listener has shut down and its running requests have finished.
A probe therefore always reaches a process that is starting, serving or draining, never a closed port.

### 3.1. The forge's metrics listener

The forge has one public listener for browsers and API clients.
It can serve metrics on a second one, which takes no authentication and is meant only for the scraper.
An upgrade must not open such a port behind the back of an existing network policy, so the operator has to ask for it by giving its address.

`/metrics` answers `GET` and `HEAD` there, in the format of Section 5.
The listener has no probes.

- A forge MUST NOT open the metrics listener unless the operator configures its address.
- The metrics listener MUST answer every path but `/metrics` with `404 Not Found`, and every method but `GET` and `HEAD` on `/metrics` with `405 Method Not Allowed`.
- The forge's public listener MUST NOT serve metrics, whether the metrics listener is open or not.
  `/metrics` there is the page of an organization with that name.
- If the address of the metrics listener can't be opened, the forge MUST exit before it opens the public listener.
  An operator who asked for metrics then finds out at the rollout and not during the first outage.
- If the metrics listener fails later, the forge MUST keep serving its users.
- The metrics listener MUST stay open until the public listener has shut down and the recovery of pending merges has stopped.
  A scrape can then still read their last results.
- A scrape of the forge MUST NOT open a database connection, send a query or call storage.
  The metrics are needed most while one of those is down.

## 4. Probes

Each probe answers with a status code and a one-word plain-text body.
A client MUST rely on the status code only.

| Path | `200 OK`, body `ok` | `503 Service Unavailable`, body `starting` |
| --- | --- | --- |
| `/livez` | Always. | Never. |
| `/readyz` | After the Git listener opens, including while it drains on SIGTERM. | Before startup finishes or after an unexpected Git listener failure. |

Readiness does not depend on the SSH login registry.
Startup is the sequence in which the pod checks its keys, probes the store for conditional writes, publishes its signing keys and creates the token revocations.
A pod that fails startup exits, so `/readyz` never turns to `200` on a pod that cannot serve.

A probe MUST NOT read from or write to the object store.
Every pod uses the same bucket.
If readiness depended on it, an outage of the store would make every pod unready at the same moment, Kubernetes would remove every endpoint from the Service, and clients would get connection errors instead of error responses.
A pod that cannot reach the store stays ready and answers Git requests with errors, and the store metrics in section 5 show why.

`/livez` reports that the process can answer, and nothing more.
A failing liveness probe restarts the container, and a restart fixes only problems inside the process.
Because the admin listener opens before startup, `/livez` passes while startup is still waiting on the store, and no startup probe is needed.

`/readyz` does not change when the pod receives SIGTERM.
Kubernetes stops routing to a terminating pod on its own, and the pod stops accepting Git connections at SIGTERM.
An operator who needs the Git listener to stay open until every proxy has dropped the pod adds a `preStop` sleep.

## 5. Metrics

`/metrics` answers with the Prometheus text exposition format, version 0.0.4, and the header `Content-Type: text/plain; version=0.0.4; charset=utf-8`.

### 5.1. Labels

A label value MUST come from a fixed set named in this document or from the operator's configuration.
A label MUST NOT carry a repository or organization name or ID, a pull request, an account or other principal, a token, a key, a secret, a URL, SQL text, the host or user of a database, or the text of an error.
That keeps the number of series small and fixed, and it keeps the names of private repositories out of whatever system stores the metrics.

A counter's series for a fixed label value SHOULD exist with the value 0 before its first event, so that rates over it are defined from the start.

### 5.2. Metric list

A storage pod has these metrics.
Those of a forge pod are in Section 5.17.

| Name | Type | Labels |
| --- | --- | --- |
| `margit_store_request_duration_seconds` | histogram | `method`, `code` |
| `margit_pushes_total` | counter | `result` |
| `margit_push_retries_total` | counter | none |
| `margit_cache_size_bytes` | gauge | none |
| `margit_cache_evictions_total` | counter | none |
| `margit_cache_evicted_bytes_total` | counter | none |
| `margit_cache_corrupt_total` | counter | none |
| `margit_webhook_backlog_entries` | gauge | `webhook` |
| `margit_eventbridge_sweep_duration_seconds` | histogram | none |
| `margit_compaction_duration_seconds` | histogram | none |
| `margit_manifest_refused_total` | counter | none |
| `margit_push_duration_seconds` | histogram | `result` |
| `margit_fetch_duration_seconds` | histogram | `request`, `result` |
| `margit_queue_wait_seconds` | histogram | `queue`, `result` |
| `margit_queue_depth` | gauge | `queue` |
| `margit_cache_lock_wait_seconds` | histogram | `mode`, `result` |
| `margit_cache_lock_hold_seconds` | histogram | `mode` |
| `margit_cache_reconcile_duration_seconds` | histogram | `result` |
| `margit_git_process_duration_seconds` | histogram | `command` |
| `margit_wal_publish_duration_seconds` | histogram | `result` |
| `margit_manifest_cas_attempts_total` | counter | `operation`, `result` |
| `margit_store_operations_total` | counter | `operation`, `workload` |
| `margit_review_request_duration_seconds` | histogram | `operation`, `result` |
| [`margit_trace_spans_dropped_total`](#81-limits-and-loss) | counter | `reason` |

Every histogram from `margit_push_duration_seconds` on has the buckets 0.005, 0.025, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60 and 300 seconds.
A histogram has no series for a label value until its first observation.

Recording a metric MUST NOT send a request to the object store.
A pod that measured the store by asking it would add to the traffic it reports.

### 5.3. Store requests

`margit_store_request_duration_seconds` records every HTTP request the pod sends to the object store, from the moment it is sent until its response headers arrive.
Reading a large response body is not included.
A retry is a separate request, and so is each page of a listing.

`method` is the HTTP method.
`code` is the HTTP status code in decimal, or `error` when no response arrived.
A conditional write that loses its precondition shows up as `method="PUT"` with `code="412"` on S3.
The buckets are 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5 and 10 seconds.

### 5.4. Pushes

`margit_pushes_total` counts pushes that reached the commit step of [Spec 8, Git over HTTP](08-git-http.md), plus pushes refused because no push slot was free.
A push refused earlier, for example for authentication, is not counted.
For [Git over SSH](15-git-ssh.md#6-pushes), a change since the advertisement counts as `conflict` at the hook.
Waiting too long for the turn or slot counts as `busy` even though SSH has no HTTP status code.

| `result` | The push |
| --- | --- |
| `committed` | committed. |
| `conflict` | lost to another write, either because a ref's old value no longer matched or because the manifest compare-and-swap failed and no retry on the newer manifest committed ([Spec 5, The write-ahead log and commit protocol](05-wal.md)). |
| `denied` | was refused by admission, by a [push certificate check](09-auth.md#93-push-certificates) in the hook on the first attempt, by a rule on the ref updates, or by the manifest size cap of [Spec 5, The write-ahead log and commit protocol](05-wal.md). |
| `busy` | waited for a push slot and got `429 Too Many Requests`. |
| `unknown_outcome` | sent a manifest compare-and-swap and could not learn whether it landed. |
| `error` | failed for any other reason. |

`margit_push_retries_total` counts the times a push lost the manifest compare-and-swap and checked its ref updates again against the newer manifest.
A push that touches refs the winner didn't change retries under Section 6.1 of [Spec 5, The write-ahead log and commit protocol](05-wal.md) and may still commit.
So contention shows up here first, and in `conflict` only once the retries run out.

### 5.5. Cache size and evictions

`margit_cache_size_bytes` is the total size of the regular files under the pod's cache directory, read at each scrape.
Push bodies spooled to disk are included, because they use the same volume.
A file that is removed during the count adds nothing.

An operator can give a pod a budget for the repositories it caches.
When the cached repositories grow past it, the pod removes whole repositories until they fit again.
A repository larger than the whole budget goes first, then the least recently used.
A repository that a request is using is never removed ([ADR 0037](../adr/0037-cache-eviction.md)).
Removal loses nothing, because the bucket holds every repository, but the next request for it downloads it again.

`margit_cache_evictions_total` counts the repositories removed to stay under the budget.
`margit_cache_evicted_bytes_total` adds the size of each removed repository, counted in regular files as above.
A pod without a budget reports both as 0.
An eviction rate close to the request rate means most requests download their repository, and the budget is too small for the repositories this pod serves.

The budget counts only repositories in the shared cache.
Spooled push bodies, private SSH directories and the repository a compaction builds cannot be evicted, so `margit_cache_size_bytes` can exceed the budget.

`margit_cache_corrupt_total` counts the cached files that no longer matched the manifest when the pod checked them ([Spec 8, Git over HTTP](08-git-http.md), section 4.4).
The pod fetches such a file again, but any increase means that the node's disk or filesystem returned changed data.

### 5.6. Webhook backlog and sweeps

The event bridge sweeps every repository from one pod, the holder of `events/lease` ([Spec 10, Webhooks](10-webhooks.md)).
Only that pod knows the backlog, so only that pod reports it.

`margit_webhook_backlog_entries` is, for each configured webhook, the number of WAL entries above its stored cursor, summed over every repository it matches, as read by the last sweep that reached the end while the pod held the lease.
The sweep counts before it delivers, so an entry committed shortly before the sweep counts even when its delivery is seconds away.
It counts entries, and an entry that produces no event, such as a repository's first entry, counts until the cursor passes it.
A repository whose manifest or cursor could not be read during the sweep adds nothing.
A webhook that matches no repository reports 0.
A pod that does not hold the lease MUST NOT report the metric, and a pod that loses or releases the lease MUST drop the series it reported.
A dashboard therefore takes the maximum over pods.

`margit_eventbridge_sweep_duration_seconds` records the duration of each sweep that reached the end while the pod held the lease.
It does not include deliveries, which run beside the sweep.
A sweep cut short by a lost lease or by shutdown is not recorded.
The buckets are 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 25 and 60 seconds.
A sweep that takes longer than the 10-second interval delays delivery, so the upper buckets are the ones to alert on.

### 5.7. Compaction

The holder of `maintenance/lease` compacts repositories ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 8).
`margit_compaction_duration_seconds` records how long each repository compaction that committed took.
A compaction that failed or lost to another write is not recorded.
The buckets are 1, 2.5, 5, 10, 25, 60, 120, 300 and 600 seconds.

### 5.8. Refused manifests

`margit_manifest_refused_total` counts the manifests a pod refused under [Spec 5, The write-ahead log and commit protocol](05-wal.md), section 2.1.
A pod refuses a manifest that is corrupt, whose `seq` is below one it accepted or committed, or whose state differs from the one the entry at its `seq` signs.
Each refusal is also logged as an error with the repository ID and both `seq` values, which a label can't carry.
A corrupt manifest has no `seq` to log.

margit never writes a manifest that a pod refuses.
Any increase means something other than margit wrote the manifest, the store returned damaged bytes, or an operator restored it from a backup, which lowers its `seq` until the pods restart.

### 5.9. Push and fetch time

`margit_push_duration_seconds` records each push request, from the moment the client is authorized until the pod has written its answer.
`margit_fetch_duration_seconds` does the same for each `git-upload-pack` request.
Both include the transfer from and to the client, so a slow client makes them longer although the pod does no more work.
Over HTTP neither includes the separate request for a ref advertisement.
Over SSH the duration and trace cover a whole command including its advertisement.
An SSH upload-pack command counts as one `fetch`, even if it only lists refs.
A timeout waiting for a fetch directory or read slot counts as `busy`.

An SSH client can send input EOF and still wait for a reply.
If Git exits unsuccessfully after EOF while the channel stays open, the transfer counts as `error`.
A disconnect or stall timeout that interrupts the transfer counts as `canceled`.
A push keeps its hook result in either case.

A push gets one of these results.

| `result` | The push |
| --- | --- |
| `committed`, `conflict`, `denied`, `unknown_outcome`, `error` | ended as described in Section 5.4. `error` also covers a push that failed before the commit step. |
| `busy` | got `429 Too Many Requests`, or its client left while it waited for its turn or a push slot. |
| `rejected` | exceeded the body size limit, had malformed command framing, sent an unsolicited certificate or one while certificates were disabled, used an invalid nonce (including an expired HTTP nonce), or had every ref update refused by Git before the hook. |
| `canceled` | had a client that left, or whose HTTP body stalled or ended early, before the commit step. |

git sends an empty request ahead of a large push to test its credentials.
That request is no push, and it is not recorded unless it fails.

`request` is `ls_refs` for a protocol version 2 request that lists refs, and `fetch` for any other request.
A request whose body the pod refused is always `fetch`, because the body says which one it is.

| `result` | The fetch |
| --- | --- |
| `ok` | was answered. |
| `busy` | got `429 Too Many Requests` because no read slot was free. |
| `rejected` | had a body that the pod refuses, or lost its access while the body arrived. |
| `canceled` | had a client that left, or whose HTTP body stalled or ended early. |
| `error` | failed for any other reason. |

### 5.10. Queues

The pod measures waits in three shared queues.
Pushes to one repository take turns, and a push whose turn it is then waits for one of the pod's push slots.
Fetches, their ref advertisements and the requests of [Spec 13, Storage API](13-storage-api.md) that run git wait for a read slot, and so do the approval and merge pages.

An SSH fetch first waits up to 30 seconds for a private directory, separately from its read slot wait.
This wait counts toward fetch duration but has no queue metric.
The pod logs which wait timed out.

`queue` is `push_turn`, `push_slot` or `read_slot`.
`margit_queue_depth` is the number of requests that wait in a queue at the time of the scrape.
A request that waits leaves the count however its wait ends.
`margit_queue_wait_seconds` records each wait, also one that found a free slot at once.

| `result` | The wait |
| --- | --- |
| `acquired` | ended with the turn or the slot. |
| `timeout` | ran out of time, and the request was refused. |
| `canceled` | ended because the client left. |

The wait for a turn and the wait for a push slot share one limit.
A push that spent most of it on its turn can time out in `push_slot` soon after.

### 5.11. Cache locks and reconciles

These histograms cover the shared cache.
Each cached repository has one lock.
Reads hold it shared, and a push, a reconcile or an eviction holds it exclusive.
`mode` is `shared` or `exclusive`.

`margit_cache_lock_wait_seconds` records each wait for the lock, also one that got it at once.
Its `result` is `acquired`, or `canceled` when the client left or the request ran out of time.
`margit_cache_lock_hold_seconds` records how long each holder kept the lock.
An eviction takes only a lock that is free, so it adds a hold and no wait.

Two holds are longer than the work on the files.
A fetch keeps the shared lock while it waits for a read slot and while git sends the pack to the client.
A push keeps the exclusive lock from its reconcile until git has answered, commit included.

`margit_cache_reconcile_duration_seconds` records each time a pod, under the exclusive lock, compared a cached repository with the manifest.

| `result` | The reconcile |
| --- | --- |
| `current` | found nothing to change. |
| `updated` | downloaded packs or rewrote the refs. |
| `canceled` | ended because the client left or the request ran out of time. |
| `error` | failed for any other reason. |

A read of a repository that is current takes only the shared lock and records no reconcile.

### 5.12. Git processes

`margit_git_process_duration_seconds` records how long each git process ran, from its start until its exit, whether it succeeded or not.
`command` is `cat-file`, `diff`, `for-each-ref`, `fsck`, `index-pack`, `last-modified`, `log`, `ls-tree`, `merge-base`, `pack-objects`, `receive-pack`, `rev-list`, `rev-parse`, `upload-pack` or `other`.
The value never comes from another argument, because those name refs and paths.

Processes that git starts itself, such as the `pack-objects` of a fetch, count as part of their parent.
`upload-pack` streams to the client, so its time includes that transfer.
`receive-pack` waits for the commit, so its time includes the other git processes of the push and the publication of its entry.
Both commands also run for ref advertisements.

### 5.13. Publications and manifest writes

`margit_wal_publish_duration_seconds` records each commit to the write-ahead log, from its first upload until the pod knows the outcome or gives up on learning it.
A commit that was refused before it uploaded anything is not recorded.
Compaction writes no entry and is not recorded here.

| `result` | The commit |
| --- | --- |
| `committed` | landed. |
| `conflict` | lost to another write. |
| `denied` | would have grown the manifest past the size cap of [Spec 5, The write-ahead log and commit protocol](05-wal.md). |
| `unknown_outcome` | sent a manifest compare-and-swap and could not learn whether it landed. |
| `error` | failed for any other reason. |

A push is recorded once, with its retries under Section 6.1 of [Spec 5, The write-ahead log and commit protocol](05-wal.md).
An approval, a withdrawal, a merge, a merge cancellation or a check report that loses to another write starts over, and each round is recorded.

`margit_manifest_cas_attempts_total` counts each conditional write of a manifest that a pod sent.
`operation` is `create_repository`, `push`, `merge`, `merge_cancellation`, `registration`, `approval`, `withdrawal`, `check_report`, `settings` or `compaction`.
`settings` covers the default branch, the visibility, the ref policy and the start of review.

| `result` | The store |
| --- | --- |
| `committed` | wrote the manifest. |
| `conflict` | refused the write because the manifest had changed. |
| `unknown_outcome` | gave no answer that says whether it wrote the manifest. |
| `error` | failed in a way that rules out a write. |

This counts what the store answered, and the pod can learn more afterwards by reading the manifest back.
A write whose reply was lost counts as `unknown_outcome` here, and its publication as `committed` once the pod finds it.
A resend after such an answer is another attempt.

### 5.14. Store operations by workload

`margit_store_operations_total` counts the reads, writes, listings and deletes that a pod asked of its store client, whether they succeeded or not.
`operation` is `get`, `put`, `list` or `delete`.
The client can send several HTTP requests for one of them, because it retries and because a listing has pages.
Those requests are in `margit_store_request_duration_seconds`, so the two counts can differ.
There is no duration here, because one per HTTP request already exists.

`workload` says what the pod was doing.

| `workload` | The work |
| --- | --- |
| `push` | Push requests and their ref advertisements. |
| `fetch` | Fetch requests and their ref advertisements. |
| `check_report` | Requests that report a check result. A pipeline's own clones and pushes count as `fetch` and `push`. |
| `webhooks` | The event bridge, its sweeps and deliveries. |
| `maintenance` | Compaction and garbage collection. |
| `other` | Everything else, such as startup, sign-in, browsing, approvals and merges. |

Authentication and authorization of a request count under its workload.
The pod reads the account directory through a store client of its own, and neither metric covers those requests.

### 5.15. Approvals and merges

`margit_review_request_duration_seconds` records each approval, withdrawal, merge and merge cancellation, from the moment its request has been read and authenticated until its result is known.
It includes every retry, the waits for the cache lock and a read slot, and git.
A request with bad credentials or a malformed body is refused earlier and not recorded.

`operation` is `approval`, `withdrawal`, `merge` or `merge_cancellation`.

| `result` | The request |
| --- | --- |
| `committed` | committed its operation. |
| `replayed` | found that its operation already had a result, and returned that. |
| `denied` | was refused by a rule, by missing access, because the pull request no longer matches the request, or because the repository takes no review operations. |
| `conflict` | lost to other writes until its retries ran out. |
| `unknown_outcome` | sent a manifest compare-and-swap and could not learn whether it landed. |
| `error` | failed for any other reason, such as no free read slot or a client that left. |

A request that finds an earlier result of its operation MUST NOT count as `committed`.
Clients repeat a request when they lose the reply, and each repeat would otherwise look like another merge.
When the store's reply to a merge is lost, the pod reads the manifest back, and the merge counts as `committed` if the pod finds it there.
If the pod can't learn the outcome, the request counts as `unknown_outcome`.
When that merge did land, a repeated request finds its result and counts as `replayed`, so no request for it counts as `committed`.
A cancellation that finds the merge already committed is `replayed` too.

A forge sends each merge once, and later asks only for its receipt, which is not recorded here.
If it finds no receipt after the merge's deadline, it sends a cancellation, which counts under `merge_cancellation`.
Section 5.17.2 says how the forge's own count of merges relates to this one.

### 5.16. Durations that overlap

The durations of a push nest, and adding them up counts the same seconds several times.

- The push contains its wait for a turn, its wait for a slot, the transfer of its body, its wait for the exclusive lock, and its hold of that lock.
- The hold contains the reconcile and the `receive-pack` process.
- `receive-pack` contains the other git processes of the push and its publication.
- The reconcile and the publication contain store requests.

The durations of a fetch nest the same way.

- The fetch contains the transfer of its request, its wait for the shared lock, any reconcile, and its hold of the shared lock.
- The hold contains the wait for a read slot and the `upload-pack` process.
- `upload-pack` contains the transfer of the pack to the client.

The waits for a turn, for a slot and for the lock follow each other in a push, so those three can be added.
Averages over the same period can be compared, but no metric ties them to one request.

### 5.17. Forge metrics

Storage decides about a merge, and the forge records in PostgreSQL what became of it.
A person who uses the forge waits for both, so the forge measures what storage can't see.

| Name | Type | Labels |
| --- | --- | --- |
| `margit_forge_merge_request_duration_seconds` | histogram | `result` |
| `margit_forge_merge_duration_seconds` | histogram | `result` |
| `margit_forge_db_transaction_duration_seconds` | histogram | `operation`, `result` |
| `margit_forge_db_connections_max` | gauge | none |
| `margit_forge_db_connections_open` | gauge | none |
| `margit_forge_db_connections_in_use` | gauge | none |
| `margit_forge_db_connections_idle` | gauge | none |
| `margit_forge_db_connection_waits_total` | counter | none |
| `margit_forge_db_connection_wait_seconds_total` | counter | none |
| [`margit_trace_spans_dropped_total`](#81-limits-and-loss) | counter | `reason` |

A forge without a database has none of the metrics whose names start with `margit_forge_db_`.
As in a storage pod, a histogram has no series for a label value until its first observation.
Approvals are given on a page of storage, so the forge doesn't count them.

#### 5.17.1. Merge requests and merges

`margit_forge_merge_request_duration_seconds` records each request to the merge route of [Spec 14, Forge API](14-forge-api.md), from the moment the forge handles it until its answer is ready.
That includes the last read of the pull request and the last check that the caller may read it, after the outcome of the merge is recorded.
A request without a token, or one that the forge refuses because it is busy, is not recorded.
The buckets are 0.005, 0.025, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60 and 300 seconds.

| `result` | The request |
| --- | --- |
| `committed` | sent the merge and recorded that storage committed it. |
| `canceled` | sent the merge and recorded that storage had already cancelled it. |
| `pending` | sent the merge and recorded no outcome. |
| `replayed` | repeated a request whose merge the forge had already reserved, and got the state of that merge. |
| `denied` | was malformed, came from a caller without access, or named a version that can't be merged. |
| `conflict` | got `409 Conflict`, for example because the pull request is closed, merged, merging or at another version. |
| `error` | failed for any other reason, such as a database or a storage pod that didn't answer, a client that left, or a caller who lost access during the merge. |

`denied` and `conflict` mean that the forge refused the request before it sent anything.
`error` doesn't.
The merge can have landed, and the forge then failed to answer with it.
The result says what the caller got, and `margit_forge_merge_duration_seconds` says what became of the merge.
A merge that storage refuses is `pending`, because the refusal proves only that this one request committed nothing.
A request that finds a merge that the forge reserved earlier MUST NOT count as `committed`, `canceled` or `pending`.

`margit_forge_merge_duration_seconds` records each merge when the forge records its outcome, `committed` or `canceled`, whoever learned it, a request or the recovery in the background.
The time runs from the reservation, by the database's clock.
If that clock went back in between and the time would be negative, it is recorded as 0, because a negative value would decrease the sum of the histogram.
The buckets are 0.1, 0.5, 1, 5, 10, 30, 60, 300, 900, 1200 and 3600 seconds.
A merge MUST NOT count more than once here, over all forge pods.
One transaction changes a merge from pending to its outcome, and only the pod whose transaction did that records it.
If that pod loses the reply to its commit or stops before it records the merge, no pod counts it.

#### 5.17.2. Merges in the forge and in storage

Each count belongs to the process that knows the result.
Storage counts requests that reached it ([Section 5.15](#515-approvals-and-merges)), and the forge counts what its users got.

| Forge | Storage | What happened |
| --- | --- | --- |
| request `committed`, merge `committed` | `merge`, `committed` | The merge landed. |
| request `pending` | `merge`, `denied` or `conflict` | Storage refused the merge. The forge cancels it after its deadline of 15 minutes. |
| request `pending` | `merge`, `unknown_outcome` or `error` | Storage couldn't finish the merge or couldn't tell. |
| request `pending` | `merge`, `committed` | The reply was lost, or the forge couldn't record it. |
| request `pending` | nothing | The merge didn't reach a storage pod. |
| merge `canceled` | `merge_cancellation`, `committed` | The forge gave up on the merge, and it can't land anymore. |
| merge `committed` after a request `pending` | anything above | The forge found the receipt later. |
| request `denied`, `conflict` or `error` | nothing | The forge sent no merge. |
| request `error`, merge `committed` or `canceled` | `merge`, any result | The forge recorded the outcome, but couldn't answer the caller with it. |

`committed` merges in the forge therefore count the merges that landed, and those in storage can be fewer, because storage counts a merge whose outcome it couldn't learn as `unknown_outcome`.

#### 5.17.3. Database

`margit_forge_db_transaction_duration_seconds` records each transaction that a forge pod runs while it serves, from before it asks for a connection until it has ended.
`operation` is `read` for a transaction that can't change data and `write` for any other.
The buckets are 0.001, 0.005, 0.025, 0.1, 0.25, 0.5, 1, 2.5, 5, 10 and 30 seconds.

| `result` | The transaction |
| --- | --- |
| `ok` | committed. |
| `rolled_back` | ended without a change because of what it found, such as no such pull request. The database worked. |
| `timeout` | ran out of time, waiting for a connection or for an answer. |
| `canceled` | ended because the client left or the pod stopped. |
| `error` | failed for any other reason, such as a lost connection, a missing privilege, a schema of another version, or records that contradict each other or what storage has. |

After `timeout`, `canceled` or `error`, a write can still have committed, because the reply to a commit can be lost.

The other metrics describe the pod's pool of connections at the time of the scrape, and all of them come from the same moment.
`margit_forge_db_connections_open` is the sum of those in use and those idle, and never exceeds `margit_forge_db_connections_max`.
`margit_forge_db_connection_waits_total` counts how often a transaction found every connection in use and had to wait.
`margit_forge_db_connection_wait_seconds_total` is the time of those waits that have ended, also of those that ended in a timeout.

## 6. The review marker file

A restore can bring back a manifest from before a push or a withdrawn approval, and nothing in the bucket shows that it happened.
The operator therefore gives each repository a marker that is kept outside the bucket, and changes it at every restore ([ADR 0087](../adr/0087-review-storage.md#marker)).
[Spec 4, Data formats](04-formats.md), section 3.5.6, says how a writer uses the marker it holds.

The marker file is optional, and having one does not enable review.
An operator does that for one repository at a time (Section 6.1).
Garbage collection also uses the markers, to decide in which repositories it may delete review nodes ([Spec 3, Bucket layout](03-bucket-layout.md), section 7).
A pod without the file holds no markers.

The file is one JSON object of at most 1 MiB (1,048,576 bytes).
Each member name is a repository ID, and its value is that repository's marker, `initial-<ulid>` or `restored-<ulid>`.
Both ULIDs are 26 characters of uppercase Crockford base32.

The size limit is also a limit on recovery.
A restore of the bucket needs a new `restored-` marker for every repository in it, including those where review was never enabled.
Without whitespace or escapes, such a member takes 66 bytes and a comma, so N of them take 67N + 1 bytes with the braces, and the file holds at most 15,650.
Whitespace and escapes count towards the limit and lower that number.

A pod reads the file once, at startup, so a change takes effect when the pod restarts.
A wrong marker could hide a restore, so a pod never guesses what a damaged file meant.

- If the operator configures a marker file, a pod MUST refuse to start when the path is empty, or when the file is missing, unreadable or larger than 1 MiB.
- A pod MUST refuse to start if the marker file is not exactly one JSON object with at least one member.
  An empty object more likely lost its content than was meant.
- A pod MUST refuse to start if a repository ID appears twice in the marker file, also when the two are escaped differently.
  Many JSON parsers keep the last of two equal members, which would silently pick one of two markers.
- A pod MUST refuse to start if a repository ID or a marker in the marker file is malformed.
- A pod MUST NOT put a member name or a value from the marker file in an error or a log line.
  The operator can name the wrong file, and that file can hold credentials.
  The pod gives the position of the member instead.
- A pod MUST check the marker file before it sends any request to the object store.

A pod does not check that the repositories in the file exist.

### 6.1. Enabling review

Review starts with a command that an operator runs for one repository.
It reads the same marker file as the pods, takes the repository's marker from it, and commits an `EnableReview` entry whose actor is `operator` ([Spec 4, Data formats](04-formats.md), section 4.7).
Nothing turns review off again.

Two things decide whether the reviews mean anything, and the bucket shows neither of them.
A restored repository can lack introducers and withdrawals, and an old manifest looks like any other.
An approval counts for the account of a person, so a deployment without accounts could never count one.

- The command MUST refuse to run unless the operator confirms that the repository was never restored.
- The command MUST refuse a repository unless the marker file has an `initial-` marker for it.
- Before it accesses the account directory, the command MUST refuse a repository whose manifest has `review`.
  An operator who runs it again after an unknown outcome then learns that review is enabled, even if the archive is down.
- If the command refuses a repository because its manifest has `review`, it MUST say whether a pod with the same marker file would accept review operations there.
  A pod refuses them if its marker differs from the one in `review` or if `through_seq` differs from `seq` ([Spec 5, The write-ahead log and commit protocol](05-wal.md), section 3.4.1), so `review` alone doesn't show that review works.
- Before it writes to the repository, the command MUST load the account directory that the operator's pin names and check it against its archive, and MUST stop if either fails.

Loading the directory can add a missing record to the archive, as it does when a pod starts ([Spec 3, Bucket layout](03-bucket-layout.md), section 4.5).
A command that then refuses has written that record and nothing in the repository.
The command can't see how the pods are configured, so it doesn't show that they have accounts on or hold the same marker.

If the load fails, the command may have found a record that has disappeared since.
Another load would write that record again and hide the loss, so the operator first checks both buckets against evidence kept outside them.
If anything fails after the load, the error names the generation that the command confirmed and its digest, so that the operator can check that both are still there.
That includes a failure to print the result after the commit, and the error then says that review is enabled.

If the command can't tell whether its commit landed, the operator runs it again after that check.
It then either enables review or refuses, because the repository has review state.
Any other error describes only the run that returned it.
Review can still be enabled, by an earlier run or by one at the same time.

## 7. The forge client file

A forge proves that a review request comes from it with a credential of its own, next to the token of the person it acts for if there is one ([ADR 0087](../adr/0087-review-storage.md#forge-credential)).
The client file lists the forges that a pod accepts and the repositories that each may act on.
[Spec 13, Storage API](13-storage-api.md), section 4.4, specifies the credential.

The client file is optional.
A pod without it accepts no forge credential.
Only the routes for registrations, moved versions, automatic versions, merges, merge cancellations, merge receipts and merge tickets take the credential so far ([Spec 13, Storage API](13-storage-api.md), sections 4.5, 4.7 and 14.3).

The file is one JSON object of at most 1 MiB (1,048,576 bytes).
Its only member is `clients`, a list of objects with these members.

| Member | Value |
|---|---|
| `id` | The client ID, 1 to 64 characters of `a-z`, `0-9` and `-` |
| `secret_sha384` | One or two SHA-384 digests of the client's secrets, each 96 lowercase hexadecimal characters |
| `repositories` | The IDs of the repositories that the client may act on, at least one |
| `automatic_versions` | Optional list of IDs from this client's `repositories` for which it may check branch movement and register automatic versions (Spec 13, sections 4.5.2 and 4.5.3) |

An absent `automatic_versions` or an empty list grants neither permission on any repository.

A digest is taken over the 32 bytes of the secret, before they are encoded.
The secret is random, so nobody can find it by guessing from its digest, and the file needs no protection from readers.
Whoever can change the file can add a client.

A client has two digests only while its secret rotates.
The operator adds the digest of the new secret, switches the forge, and then removes the old digest.
The client ID stays the same, because records of the client's operations name it.
The signed entry of a cancelled merge names it too, and is kept forever ([Spec 4, Data formats](04-formats.md), section 4.11).
A pod reads the file once, at startup, so each change takes effect when the pod restarts.

- If the operator configures a client file, a pod MUST refuse to start when the path is empty, or when the file is missing, unreadable or larger than 1 MiB.
- A pod MUST refuse to start if the client file is not exactly one JSON object of the form above, has an unknown or repeated member, or names no client.
- A pod MUST refuse to start if a client ID, a digest or a repository ID in the client file is malformed, or if a client has no digest, more than two digests or no repository.
- A pod MUST refuse to start if a client ID or a digest appears twice in the client file, or a repository ID twice in the same list of one client.
  Two clients with one secret could act as each other.
- A pod MUST refuse to start if a client's `automatic_versions` is null or lists an ID outside that client's `repositories`.
- A pod MUST refuse to start if a digest in the client file is that of a session secret, a reviewer secret or the OIDC client secret that the pod holds.
  Each secret then opens only the routes it was made for.
- A pod MUST NOT put a member name or a value from the client file in an error or a log line.
  For an invalid or repeated ID or digest, the pod gives the position of the client, and of the value in its list, instead.
  For a file that is not of the form above, such as one with a syntax error, an unknown or repeated member or a value of the wrong type, it reports only that, without a position.
- A pod MUST check the client file before it sends any request to the object store.
- An operator MUST NOT give a client ID to another forge, even after the first one is gone.
  Old entries would then seem to come from the new forge.

<a name="8-forge-request-tracing"></a>

## 8. Request tracing

A trace shows which calls took time in one request ([ADR 0130](../adr/0130-optional-request-tracing.md)).
It can be incomplete or lost, so a trace can't establish whether a push or merge committed.
The forge can trace without a metrics listener or a database.

Without tracing flags a server MUST NOT start an exporter or contact a collector.
With any tracing flag it requires an HTTPS origin in `-trace-collector` and three PEM files, `-trace-ca-file`, `-trace-cert-file` and `-trace-key-file`.
The origin is `https://host[:port]` without a trailing slash.
The optional `-trace-percent` is an integer from 1 to 100 and defaults to 1.
A server MUST reject incomplete or malformed settings at startup.
It reads the files once.
The peers check certificate lifetimes at the TLS handshake.

Each server samples independently at random at the configured percentage and chooses fresh random trace and span IDs.
A server MUST ignore incoming trace context and baggage and MUST NOT forward either.
A caller can otherwise force sampling or put data into a trace.
Every child names the root as its parent, even when intervals overlap.

Storage starts Git traces after authentication, name lookup, the first manifest read and authorization.
A push refused for its content type or encoding starts no trace.

| Storage span | Kind | Interval |
| --- | --- | --- |
| `push`, `fetch`, `ls_refs` | server | The transfer in [Section 5.9](#59-push-and-fetch-time), including queue waits. |
| `push.advertise`, `fetch.advertise` | server | The separate `info/refs` request after authorization, including any reconcile. |
| `approval`, `merge` | server | After the server reads and authenticates the request until it knows the result, including retries ([Section 5.15](#515-approvals-and-merges)). Withdrawals and cancellations start no trace. |
| `queue.<queue>`, `cache.wait`, `reconcile` | internal | One queue wait, cache lock wait or reconcile (Sections 5.10 and 5.11). |
| `git.<command>` | internal | One git process (Section 5.12). |
| `store.request` | client | One object store request through response headers or transport failure. Account directory requests are excluded. |
| `wal.publish` | internal | One publication across push retries or one per publishing round of an approval or merge (Section 5.13). |
| `manifest.cas` | internal | The first conditional write of a round through all resends and read-backs. |

Storage uses the `queue` and `command` values of Sections 5.10 and 5.12.
The root carries `margit.result` from Section 5.9 or 5.15, except on advertisements.
For a refused push or a failed Git transfer, storage MUST set the root's status to `ERROR` even after HTTP 200 and preserve the push result, if any.
A push can have `margit.result=committed` and `ERROR` if its reply failed.
An advertisement gets `ERROR` on refusal, failure to get a read slot, a cache or git failure, or failure of either response write.
An approval or merge gets `ERROR` unless it committed or replayed a receipt.

The forge samples public requests except paths under `/-/assets/`.

| Forge span | Kind | Interval |
| --- | --- | --- |
| `forge.request` | server | From the start of public request handling until it ends. |
| `forge.merge` | server | The same root, renamed for a merge request counted by [Section 5.17.1](#5171-merge-requests-and-merges), even with metrics off. |
| `storage.call` | client | One Storage API or session request through response headers or transport failure. |
| `postgres.transaction` | internal | One transaction in the request, including the wait for a connection as in [Section 5.17.3](#5173-database). |

A browser merge reservation stays `forge.request`.
Background recovery and polling have no request trace.

The resource's only attribute is `service.name`, either `margit-store` or `margit-forge`.
A server MUST limit span fields to the names, kinds, results and status above, trace, span and parent IDs, start and end times and the sampled flag.
There are no events, links, status text, paths, credentials, SQL statements or error messages.

### 8.1. Limits and loss

Each process holds up to 64 active traces, 64 queued traces and one export in progress.
A trace holds a root and up to 127 children.
Storage claims each slot when the span starts.
Storage MUST reserve slots for six `wal.publish` and six `manifest.cas` spans even when other spans reach their limits.
Ending the root seals the trace without waiting for unfinished children.
A server MUST drop a trace that finds the queue full without waiting for space.

The metrics listener MUST report lost spans in `margit_trace_spans_dropped_total`, with all four series at zero when tracing is off.
The counter excludes unsampled requests, shutdown and export failures.
Storage MUST discard successful empty push probes without exporting them or counting their spans.
A refusal at the active limit counts because it precedes identification of the probe.

| `reason` | Count |
| --- | --- |
| `active_limit` | One per sampled root refused at the active limit. |
| `span_limit` | One per child over the limit. |
| `sealed` | One per child unfinished at the seal or started afterwards. |
| `queue_full` | The root and each finished child of a dropped trace. |

### 8.2. Export

The operator MUST keep the collector and traces inside the cluster.
A server MUST verify the collector's hostname against the supplied CAs and send no trace unless the collector requests the client certificate.
It ignores proxy and OpenTelemetry environment settings.
Each trace gets one HTTP/1.1 POST to `/v1/traces` on a fresh connection, without compression, redirects or retries.
The two-second limit includes the connection and TLS handshake.

The request and reply use [OTLP](https://opentelemetry.io/docs/specs/otlp/#otlphttp-request) protobuf (`application/x-protobuf`), `ExportTraceServiceRequest` and `ExportTraceServiceResponse`.
The request body limit is 64 KiB.
Reply headers, including informational responses, and the decoded reply body have separate limits of 16 KiB.
A valid 200 reply without trailers confirms delivery of all spans except the count in `partial_success.rejected_spans`.
Zero means success even with a warning.
A negative count, a count above the number sent, any other reply or a transport failure leaves delivery unconfirmed.

Collector failures affect neither request results nor readiness.
A server MUST NOT log the collector's diagnostic text.
It reports unconfirmed delivery and rejected spans separately, at most once per minute each.
On shutdown a server MUST stop recording and allow at most two seconds for export alongside server shutdown.
On timeout it discards any remaining traces and tries to log a warning.
A blocked log writer can prevent the warning from appearing.

## References

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- Prometheus, "Exposition formats", <https://prometheus.io/docs/instrumenting/exposition_formats/>.
- Prometheus, "Metric and label naming", <https://prometheus.io/docs/practices/naming/>.
- Kubernetes, "Liveness, Readiness, and Startup Probes", <https://kubernetes.io/docs/concepts/configuration/liveness-readiness-startup-probes/>.
- [Spec 3, Bucket layout](03-bucket-layout.md).
- [Spec 4, Data formats](04-formats.md).
- [Spec 5, The write-ahead log and commit protocol](05-wal.md).
- [Spec 8, Git over HTTP](08-git-http.md).
- [Spec 10, Webhooks](10-webhooks.md).
- [Spec 13, Storage API](13-storage-api.md).
- [Spec 14, Forge API](14-forge-api.md).
