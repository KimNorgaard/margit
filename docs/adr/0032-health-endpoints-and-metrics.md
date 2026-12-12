# 0032. Health endpoints and metrics

- Status: proposed
- Date: 2026-12-12
- Feature: Health endpoints and metrics (phase 1), [#28](https://github.com/KimNorgaard/margit/issues/28)

## Context

A pod reports ready through a TCP probe on its Git port, which opens only after the CAS probe, key publishing and the token revocations ([ADR 0014](0014-server-startup.md)).
Nothing reports what the pod does after that.
Earlier ADRs left measurements to this feature: refused pushes ([ADR 0030](0030-push-concurrency-limit.md)), cache size before eviction ([ADR 0016](0016-local-cache.md)), the sweep duration ([ADR 0024](0024-webhooks.md)) and the cost of compaction ([ADR 0029](0029-compaction-and-gc.md)).
The feature row adds CAS conflicts, store latency and webhook backlog.
[storage-audit.md](../storage-audit.md#logs-and-metrics) requires that metrics never carry secrets and asks whether private repository names may appear.

## Decision

### Admin listener

- A new `serve` flag `-admin-listen`, with the default `:8081`, opens a second HTTP listener.
  It serves `/livez`, `/readyz` and `/metrics`, and answers 404 to every other path and 405 to methods other than GET and HEAD.
- It needs no authentication.
  An operator restricts the port with a NetworkPolicy, and the Git port behind the ingress never serves these paths.
- `serve` opens it right after the flags are valid, before any startup step, and closes it after the Git listener has shut down.

### Probes

| Path | 200 when | 503 when |
|---|---|---|
| `/livez` | The process answers | Never |
| `/readyz` | Startup has finished and the Git listener is open | Before that |

- The body is `ok` or `starting`, in plain text.
  Probes use only the status code.
- Neither probe calls the object store.
  The store is shared by every pod, so a store outage would make every pod unready at once, and Kubernetes would remove every endpoint.
  Requests then fail with 5xx and show up in the store metrics instead.
- Liveness fails only when the process can't answer, as Kubernetes recommends for liveness.
- The admin listener opens before startup, so `/livez` passes from the start and a startup probe isn't needed.
- `/readyz` doesn't change on SIGTERM.
  Kubernetes marks a terminating pod's endpoints not ready on its own, and `serve` closes the Git listener at SIGTERM, so a 503 couldn't drain a load balancer.
  An operator who needs the Git listener open until proxies drop the pod adds a `preStop` sleep.
- The TCP readiness probe of ADR 0014 is replaced by `/readyz`.

### Metrics

New package `internal/metrics` writes the Prometheus text format 0.0.4 with the standard library.
It has counters, gauges, gauges read at scrape time and histograms with fixed buckets.
Label names are fixed when a metric is created, and label values come from fixed sets in code or from operator configuration.
A nil metric records nothing, so tests that don't check metrics build no registry.
`/metrics` answers with `Content-Type: text/plain; version=0.0.4; charset=utf-8`.

| Name | Type | Labels | Recorded |
|---|---|---|---|
| `margit_store_request_duration_seconds` | histogram | `method`, `code` | Each HTTP request to the object store, by an `http.RoundTripper` around the S3 and GCS clients |
| `margit_pushes_total` | counter | `result` | Each push that reaches the commit or is refused a slot |
| `margit_cache_size_bytes` | gauge, at scrape | none | Sum of file sizes under `-cache-dir`, spooled push bodies included |
| `margit_webhook_backlog_entries` | gauge | `webhook` | Entries above the cursor, summed over matching repositories, after each full sweep |
| `margit_eventbridge_sweep_duration_seconds` | histogram | none | Each sweep that finished while the lease was held |
| `margit_compaction_duration_seconds` | histogram | none | Each repository compaction that committed |

- `method` is the HTTP method.
  `code` is the status code, or `error` when no response arrived.
  An SDK retry is a separate request.
- `result` is one of `committed`, `conflict` (`wal.ErrStale`, `wal.ErrConflict`), `denied` (admission or a push refusal), `busy` (no slot, [ADR 0030](0030-push-concurrency-limit.md)), `unknown_outcome` and `error`.
  CAS conflicts are `result="conflict"`.
- Only the pod that holds `events/lease` exports the backlog, and it drops the series when it loses the lease.
  A webhook name comes from the `-webhooks` file, so the operator bounds the label.
- The store histogram uses the Prometheus default buckets, 5 ms to 10 s.
  The sweep uses 0.1 s to 60 s, and compaction uses 1 s to 600 s.
- No label holds a repository name or ID, a principal, a token, a key or a URL.
  That bounds cardinality to a few hundred series, and private repository names stay out of metrics.
  Gitea and GitLab don't label metrics by repository either.

### Other servers

| Server | Liveness | Readiness | Metrics |
|---|---|---|---|
| Kubernetes API server | `/livez`, no dependencies | `/readyz`, fails from shutdown on | Main port, authorized (unverified) |
| GitLab | `/-/liveness`, no dependencies | `/-/readiness`, dependencies only with `?all=1` | `/-/metrics`, IP allowlist, `127.0.0.0/8` by default |
| Gitaly | gRPC health service, always serving | Same | Separate `prometheus_listen_addr`, off when unset |
| Gitea | Helm chart uses `tcpSocket` | Same, and `/api/healthz` checks the database and cache (424 on failure) | `/metrics`, off by default, optional bearer token |

Sources, checked on 2026-12-12:
Kubernetes "Liveness, Readiness, and Startup Probes", "Pod Lifecycle" and "Kubernetes API health endpoints", and `apiserver/pkg/server/healthz/healthz.go`.
GitLab "Health check" and "IP allowlist".
Gitaly `internal/gitaly/service/setup/register.go` and `internal/cli/gitaly/serve.go`.
Gitea `routers/web/healthcheck/check.go`, `routers/web/metrics.go` and the helm-gitea `values.yaml`.
Prometheus "Metric and label naming", "Instrumentation" and "Exposition formats".

## Alternatives

- **`prometheus/client_golang`.**
  It links seven modules: `client_golang`, `client_model`, `common`, `procfs`, `perks`, `xxhash` and `goautoneg`.
  The text format for the metrics above is about 200 lines.
  Its Go runtime and process collectors are the part the standard library lacks, and `runtime/metrics` can supply them later.
- **OpenTelemetry metrics.**
  More modules than `client_golang`, and tracing is a later feature.
- **Readiness that checks the store.**
  A store blip would remove every pod from every Service at once.
- **`/readyz` answers 503 from SIGTERM on, with a shutdown delay before the Git listener closes, as the API server does.**
  Kubernetes already stops routing to a terminating pod, and the delay would need a flag that a `preStop` sleep already covers.
- **`/-/metrics` on the Git port.**
  The ingress would expose it, so it would need a token or an IP allowlist.
- **A repository label.**
  Cardinality grows with the number of repositories, and private names would reach the metrics backend.
- **Time calls on the `objectstore` interface.**
  One `List` iterates over many requests, its duration includes the caller's work, and SDK retries stay hidden.
- **Track the cache size as files are written and deleted.**
  Every writer would have to report, and a walk at scrape time also counts spooled bodies.
- **A counter of events lost in a resync.**
  History is kept and no webhook needs a resync ([ADR 0029](0029-compaction-and-gc.md)).

## Consequences

- New flag `-admin-listen`, with a test that it changes behavior.
- Operators switch the readiness probe from TCP to `httpGet /readyz` on the admin port, and add a liveness probe on `/livez`.
- The paths, the status codes and the metric names, types and labels become a contract for operators.
  A new Spec 12, Operations, describes them, written with the `spec` skill and added to the series table in Spec 1.
  Renaming a metric or a label is a breaking change.
- No storage format, bucket key or storage invariant changes.
  `docs/architecture.md` doesn't change.
- No new dependencies.
- The `ponytail:` comment in `smarthttp.acquire` goes.
- Three implementation pull requests:
    1. `internal/metrics`, the admin listener, the probes, the store histogram and `margit_pushes_total`.
    1. The cache size, the webhook backlog, the sweep duration and Spec 12.
    1. The compaction duration, after #21 is merged.
- Tests:
    - `internal/metrics` output parses with a test parser for the text format, including label value escaping and histogram bucket order.
    - `/readyz` answers 503 before the Git listener opens and 200 after.
      `/livez` answers 200 while startup waits on a store that doesn't answer.
    - Each `result` of `margit_pushes_total` is counted by a real `git push` against the handler over the fake store, with faults for `conflict` and `unknown_outcome`.
    - The store histogram counts requests with their method and code through an `httptest` server.
    - The backlog falls to 0 once a receiver has accepted every event, and the series is dropped when the lease is lost.
    - No metric output contains a repository name, a webhook URL, a token or a secret, checked after an e2e run with webhooks.
