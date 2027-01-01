# Monitor metrics, logs, and traces

Both `margit-store` and `margit-forge` emit Prometheus metrics with bounded label cardinality (no repository names, organization names, user subjects, or URLs ever appear in metric labels), write structured JSON logs to standard error, and optionally export sampled OpenTelemetry traces over mutual TLS.

Exact metric definitions, label sets, and histogram buckets are specified in [Spec 12, Operations](../spec/12-operations.md).

## Storage Prometheus metrics

`margit-store` serves `/metrics` on `-admin-listen` (default `:8081`).

| Metric | Type | What to watch |
|---|---|---|
| `margit_store_request_duration_seconds{method,code}` | histogram | `code="error"` and `5xx` during object store outages; `PUT` `412` on S3 indicates manifest CAS contention |
| `margit_push_duration_seconds{result}` | histogram | End-to-end push time (including client upload); watch `conflict`, `busy`, `unknown_outcome`, and `error` |
| `margit_fetch_duration_seconds{request,result}` | histogram | End-to-end `fetch` and protocol-v2 `ls_refs` durations (including client download) |
| `margit_pushes_total{result}` / `margit_push_retries_total` | counter | Rising `margit_push_retries_total` indicates disjoint-branch CAS retries before `conflict` failures appear |
| `margit_queue_depth{queue}` / `margit_queue_wait_seconds{queue,result}` | gauge / histogram | `result="timeout"` corresponds to HTTP `429` returned to Git or API clients |
| `margit_cache_size_bytes` / `margit_cache_evictions_total` | gauge / counter | Evictions rising near the request rate mean `-cache-max-bytes` is smaller than active working repositories |
| `margit_cache_corrupt_total` | counter | **Alert on any increase:** a cached pack on local disk failed SHA-384 re-verification (inspect the node's disk) |
| `margit_manifest_refused_total` | counter | **Alert on any increase:** `wal.Guard` rejected a corrupt, tampered, or improperly restored manifest |
| `margit_webhook_backlog_entries{webhook}` | gauge | Reported by the pod holding `events/lease` (take `max` across pods); sustained growth means a receiver is down or slow |
| `margit_eventbridge_sweep_duration_seconds` | histogram | Sweeps exceeding the 10-second interval delay fallback webhook redelivery |
| `margit_compaction_duration_seconds` | histogram | Long compactions occupying `-max-compactions` slots |
| `margit_review_request_duration_seconds{operation,result}` | histogram | Latency and outcomes (`committed`, `replayed`, `denied`, `unknown_outcome`, `error`) for approvals and merges |
| `margit_trace_spans_dropped_total{reason}` | counter | Spans dropped due to `active_limit`, `span_limit`, `sealed`, or `queue_full` |

### Pinpointing slow pushes or fetches

Sub-step durations overlap rather than summing (`receive-pack` spans hook publication, and `upload-pack` spans client download), so compare p95 durations side by side:

```promql
# Overall p95 push and fetch durations
histogram_quantile(0.95, sum by (le) (rate(margit_push_duration_seconds_bucket[5m])))
histogram_quantile(0.95, sum by (le, request) (rate(margit_fetch_duration_seconds_bucket[5m])))

# Queue waits (push_turn = single-repo serialization; push_slot / read_slot = pod concurrency limit)
histogram_quantile(0.95, sum by (le, queue) (rate(margit_queue_wait_seconds_bucket[5m])))

# Per-repository cache lock contention and pack downloads
histogram_quantile(0.95, sum by (le, mode) (rate(margit_cache_lock_wait_seconds_bucket[5m])))
sum by (result) (rate(margit_cache_reconcile_duration_seconds_sum[5m]))

# WAL upload + manifest CAS vs raw object store latency
histogram_quantile(0.95, sum by (le) (rate(margit_wal_publish_duration_seconds_bucket[5m])))
histogram_quantile(0.95, sum by (le, method) (rate(margit_store_request_duration_seconds_bucket[5m])))
```

- High `push_turn` wait means multiple writers are targeting the **same** repository; raising `-max-pushes` will not speed it up.
- High `push_slot` or `read_slot` wait means concurrent requests across **different** repositories saturated the pod; raise `-max-pushes` / `-max-reads` or scale out replicas.

### Alerting on rare histogram/counter outcomes

Because label combinations on histograms appear on their first observation, `increase(metric[1h])` misses the transition from absent to `1`.
Include `unless ... offset` when alerting on rare outcomes such as `unknown_outcome`, `error`, or `timeout`:

```promql
sum by (operation, result) (
  (margit_review_request_duration_seconds_count unless margit_review_request_duration_seconds_count offset 1h)
  or increase(margit_review_request_duration_seconds_count[1h])
)
```

## Forge Prometheus metrics

Pass `-admin-listen=:8091` on `margit-forge serve` (protected by a `NetworkPolicy` allowing only your scraper) to expose `/metrics`:

| Metric | Type | What to watch |
|---|---|---|
| `margit_forge_merge_request_duration_seconds{result}` | histogram | Immediate API merge request outcomes (`committed`, `pending`, `error`) |
| `margit_forge_merge_duration_seconds{result}` | histogram | Settled merge outcomes (`committed` vs `canceled` after the 15-minute deadline) |
| `margit_forge_db_transaction_duration_seconds{operation,result}` | histogram | `error` and `timeout` (`rolled_back` is normal for 4xx domain refusals) |
| `margit_forge_db_connections_in_use` / `_max` | gauge | Sustained saturation at `10` connections per pod |
| `margit_forge_db_connection_waits_total` / `_wait_seconds_total` | counter | Divide the rate of wait seconds by waits to distinguish pool exhaustion from slow PostgreSQL queries |

When `margit_forge_merge_request_duration_seconds` records `pending`, cross-check `margit_review_request_duration_seconds{operation="merge"}` on `margit-store`: `denied` or `conflict` on storage means storage rejected the merge (for example, missing approvals or checks), whereas zero storage observations means `margit-forge` could not reach `margit-store`.

## Structured JSON logs

Both servers write JSON log lines to `stderr` and never log `Authorization` headers, bearer tokens, cookies, signing keys, or database DSNs:

- On `margit-store`, `credentials refused` and `request denied` include `route` and, for verified credentials, `subject` and `token_id`.
  HTTP logs use the route pattern and include `request_id`.
  SSH credential refusals use `route=SSH` and have no HTTP request ID.
  The first entry after a rate limit reports the number of `suppressed` lines.
- Alert on `SSH login registry disabled until restart` and `SSH listener stopped` at `ERROR` level.
  `/readyz` can still return 200 while SSH is down.
  Check the logged cause and [repair the registry if needed](recovery.md#restore-the-ssh-login-registry) before restarting the pod.
- Watch for `ERROR`-level lines starting with `gc:` (indicating corrupt claims or skipped repositories) and `account directory refused until a restart` (indicating a missing or tampered account archive object).

## Mutual-TLS request tracing

Optional OpenTelemetry trace export is off by default and ignores ambient `OTEL_*` or `HTTPS_PROXY` environment variables.
Setting any `-trace-*` flag on `margit-store serve` or `margit-forge serve` requires all four collector flags:

```sh
margit-store serve ... \
  -trace-collector=https://collector.monitoring.svc:4318 \
  -trace-ca-file=/run/secrets/trace/ca.pem \
  -trace-cert-file=/run/secrets/trace/client.pem \
  -trace-key-file=/run/secrets/trace/client-key.pem \
  -trace-percent=1
```

Operational rules:

- Deploy an in-cluster OTLP/HTTP collector (`POST /v1/traces`) configured to require mutual TLS client certificates, and restrict pod egress to the collector namespace and port (`4318`) with `NetworkPolicy`.
- Keep `-trace-percent=1` in production; spans contain timings and result codes (`margit.result`), never repository names, ref names, user identities, or SQL text.
- Note that a Git push whose pack committed before the HTTP response stream broke carries span status `ERROR` alongside `margit.result=committed`; always trust `margit.result` (or the repository WAL) for durability.
- If the collector goes down, both servers keep serving traffic without blocking and log `trace delivery unconfirmed` at most once per minute.
