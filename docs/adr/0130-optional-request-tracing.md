# 0130. Optional request tracing

- Status: accepted
- Date: 2026-12-30
- Feature: Tracing, [#1330](https://github.com/KimNorgaard/margit/issues/1330)
- Supersedes the bans on shared internals and forge imports of storage internals in [0001](0001-project-layout.md#packages) and [0074](0074-web-ui-architecture.md#process-and-credentials) only for imports of `internal/tracing` by `cmd/margit-forge`.

## Context

[Metrics](0032-health-endpoints-and-metrics.md) show how often a step is slow, but operators also need to see which steps delayed one [push](../architecture.md#write-path) or merge.
The [two servers](../principles.md#loose-coupling) deploy independently and must run without a collector.
[Prior failures](../prior-art.md#lessons-for-tracing) include leaking credentials in spans and hiding Git flush errors.

## Decision

- Both `serve` commands add `-trace-collector` for one in-cluster HTTPS origin and `-trace-ca-file`, `-trace-cert-file` and `-trace-key-file` for dedicated mutual TLS.
  With no tracing flags, create no exporter or collector connection.
  Read files once at startup and reject incomplete or malformed settings locally.
  Certificate expiry affects only export, and rotation requires restart.
  Verify the collector hostname against the supplied CA, ignore proxy and OpenTelemetry environment settings and follow no redirects.
  The operator restricts traffic to the collector with a NetworkPolicy and keeps traces in the cluster.
- Each server samples independently at random with fresh random trace and span IDs.
  Neither accepts nor sends trace context or baggage.
  The new `-trace-percent` takes an integer from 1 (default) to 100 (for isolated trials under the same limits).
- The new package `internal/tracing` records every step as a direct child of the request root, even when intervals overlap.

  | Root | Interval | Child spans |
  |---|---|---|
  | `push`, `fetch`, `ls_refs`, `approval`, `merge` | [Spec 12](../spec/12-operations.md) sections 5.9 and 5.15, excluding successful empty push probes, withdrawals and merge cancellations | `queue.<queue>`, `cache.wait`, `reconcile`, `git.<command>`, `store.request`, `wal.publish`, `manifest.cas` |
  | `push.advertise`, `fetch.advertise` | The `info/refs` handler after authorization, including cold cache reconciliation | Same storage steps except publication and CAS |
  | `forge.request` | Public handler except `/-/assets/`, renamed `forge.merge` when `pulls.MergeObserver.Request` fires | `storage.call`, `postgres.transaction` |

  Use only the queue and command values in Spec 12 sections 5.10 and 5.12.
  The only attributes are resource `service.name` (`margit-store` or `margit-forge`) and, on the first row's roots only, the operation's Spec 12 `result` as `margit.result`.
  Omit events, links, status text and request data.
  Mark failed Git transfers with span status `ERROR` even after HTTP 200, preserving the commit result.
  An advertisement root gets `ERROR` on refusal, a failed wait for a read slot, a cache or git failure, or an error returned by either response write.
  Tracing adds no response writer wrapper.
  In `cmd/margit-forge`, combine merge and transaction observers per request and time the `client.New` and `client.NewSessions` transports without changing credentials or repeating requests.
  Both `storage.call` and `store.request` end at response headers or transport failure.
- Each process allows 64 active traces, 64 queued traces and one export at a time.
  Each trace holds up to 128 fixed-size spans, and storage claims each slot when the span starts.
  Reserve the root and all `wal.publish` and `manifest.cas` spans even if individual store requests exceed their limit.
  [Spec 5](../spec/05-wal.md) sections 3.5.2, 3.7.2 and 6.1 allow up to six rounds.
  A push has one `wal.publish` across retries and an approval or merge has one per publishing round.
  One `manifest.cas` per round runs from the first CAS through all resends and read-backs (Spec 5 section 5).
  The Spec 12 section 5.13 attempts counter counts each resend separately.
  Document the slot split in `docs/architecture.md` and keep room for commit requests after cold reads, git processes and review node uploads.
  Ending the root seals the trace and queues it without waiting.
- The existing metrics listener, when enabled, exposes `margit_trace_spans_dropped_total` with one label, `reason`.
  Count one per refused root (`active_limit`), excess span (`span_limit`), late span (`sealed`) or span lost to a full queue (`queue_full`).
  Exclude unsampled requests, shutdown and export failures.
  Discard successful empty push probes without export or counting, except that `active_limit` counts refusals before identification.
- Use `ExportTraceServiceRequest` and `ExportTraceServiceResponse` from `go.opentelemetry.io/proto/slim/otlp/collector/trace/v1` with `application/x-protobuf`.
  POST each trace once to [`/v1/traces`](https://opentelemetry.io/docs/specs/otlp/#otlphttp-request) within two seconds, skipping [recommended retries](https://opentelemetry.io/docs/specs/otlp/#retryable-response-codes) to keep the queue moving.
  Limit requests to 64 KiB and reply headers and bodies to 16 KiB each, without compression.
  For protobuf 200 replies, accept zero rejected spans even with a warning and report positive counts up to the batch size as rejections.
  Other replies and failures leave delivery unconfirmed.
  Discard diagnostic text and report problems with rate-limited fixed messages.
- Requests never wait for export, and collector failures change neither results nor readiness.
  At termination stop recording, give the worker two seconds to drain alongside server shutdown and report any timeout or shutdown error with a fixed message.

## Alternatives

- **SDK and HTTP exporter v1.48.0.** These add 20 modules to storage and 19 to the forge.
  Even the regular generated collector package adds 7 and 6 through gRPC and its gateway.
- **Handwritten JSON or `protowire`.** Both duplicate the schema, encoder and decoder.
  JSON also needs hexadecimal IDs, numeric enums and 64-bit integer conversions.
- **Vendored OTLP schemas.** We would have to track upstream changes and regenerate the Go types ourselves.
- **Forward trace headers.** Only some routes authenticate the forge, so this needs trust rules per route.

## Consequences

- Servers cannot correlate their traces, and storage omits account directory requests as in Spec 12.
  Git traces start after authentication, name lookup, the first manifest read and authorization.
  Browser merge reservations stay `forge.request` because only the API reports merge requests to the observer.
  A trace can be incomplete or lost, including during shutdown.
- On Linux amd64 at `2967244d`, `go list -deps` adds four packages in one module (`go.opentelemetry.io/proto/slim/otlp` v1.12.0) per server.
  Generated types replace hand-written request encoding and response decoding, use `unsafe` and `init` for descriptors and add no cgo, process execution or startup network access.
  [Vetting](../dependencies.md#adding-a-dependency) on 2026-12-30 found Apache-2.0, a 2026-12-09 release, three active maintainers, no published GitHub advisories and no Go vulnerability database entry for the module.
  OpenSSF Scorecard reported 8.7 on 2026-12-25.
  Recheck when adding the module.
- Depguard enforces the import exception above and limits `internal/tracing` to the standard library, the four OTLP packages and protobuf encoding.
  [0129](0129-forge-metrics-listener.md) stays unchanged.
- The flags, traces and counter extend the operator contract without breaking changes to APIs or stored data.
  Update the principles, architecture, dependency inventory, collector key and rotation in `docs/cryptography.md`, threat model, deployment guide, Spec 12 and traceability.
- Race-test disabled mode, late spans, cold advertisements and pushes, 100 protected branches, many review nodes, six attempts, broken streams, hostile headers, saturation and shutdown.
  Check spans and diagnostics against the allowlist on success and failure.
  Test conflicting `OTEL_*` and `HTTPS_PROXY` settings, TLS, redirects, collector failures, bounded replies and partial success.
  Verify a push and merge in a collector without internet access and measure overhead off and at 1%.
