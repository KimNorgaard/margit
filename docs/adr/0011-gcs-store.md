# 0011. GCS object store

- Status: accepted
- Date: 2026-12-10
- Feature: Object storage backend (phase 1), [#12](https://github.com/KimNorgaard/margit/issues/12)

## Context

The object store is a seam with S3 as its first implementation and GCS planned ([principles](../principles.md#abstractions-at-known-seams)).
ADR 0004 left the mapping of GCS generation preconditions onto the `objectstore` contract unverified.
GCS conditional writes use `ifGenerationMatch`, where 0 means the object must not exist, and a mismatch returns 412 ([request preconditions](https://cloud.google.com/storage/docs/request-preconditions)).
Client libraries retry generation-match writes as idempotent, which [prior art](../prior-art.md#a-412-does-not-mean-you-lost) rules out.
margit runs on GKE with Workload Identity, so the store needs Google credentials, not HMAC keys.

## Decision

Package `internal/objectstore/gcs` implements the four `objectstore` interfaces against the GCS JSON API, with `net/http`.

```go
func New(client *http.Client, endpoint, bucket string) *Store
```

- `main` builds `client` with `google.DefaultClient` from `golang.org/x/oauth2/google`, with the scope `https://www.googleapis.com/auth/devstorage.read_write`.
  That covers Application Default Credentials, including Workload Identity.
- `endpoint` is `https://storage.googleapis.com` in production and the local test server in tests.

### Requests

| Method | Request | Result |
|---|---|---|
| `Get` | `GET /storage/v1/b/<bucket>/o/<name>?alt=media`, plus `ifGenerationNotMatch=<v>` with a version | `Version` from `x-goog-generation`. 404 is `ErrNotFound`, 304 is `ErrNotModified` |
| `Put` | `POST /upload/storage/v1/b/<bucket>/o?uploadType=media&name=<name>&ifGenerationMatch=<g>` | `<g>` is 0 for `CreateOnly()` and `v` for `IfMatch(v)`. `Version` is the new generation |
| `List` | `GET /storage/v1/b/<bucket>/o?prefix=&delimiter=&pageToken=` | `LastModified` from `updated`, common prefixes from `prefixes` |
| `Delete` | `DELETE /storage/v1/b/<bucket>/o/<name>` | 404 is success |

- `Version` is the generation as a decimal string.
  Generations never repeat for a key, which is stricter than S3 ETags.
- `Get` also returns `ErrNotModified` when the object's generation equals the requested version.
  The local test server ignores `ifGenerationNotMatch` on reads, and the check is also correct against GCS.
- Object names are escaped with `url.PathEscape` in URL paths.
  Every query value, including `name` and `prefix`, goes through `url.Values`, so `+`, `&` and `=` in a key can't change the request.
- A generation is a positive 64-bit integer.
  `Put` with `IfMatch(v)` returns `ErrPreconditionFailed` without a request when `v` isn't one, because no object can have that generation.
  Without this check, `IfMatch("0")` would become a create-only write.
  `Get` with such a version sends no `ifGenerationNotMatch` and returns the object.
- A `Put` uses a single-request media upload with `Content-Length` set to `size`.
  Single-request uploads aren't resumable, so a failed pack upload starts over.

### Errors and retries

- `Put` is never retried.
  412 is `ErrPreconditionFailed`.
  Every other failure is `ErrUnknownOutcome`, including 4xx, 5xx, timeouts and lost connections.
- `Get`, `List` and `Delete` retry 429, 5xx and connection errors three times, with exponential backoff from 100 ms.
  They are reads or idempotent deletes, so a retry is safe.

### Tests

- `objectstoretest.Run` runs against [fake-gcs-server](https://github.com/fsouza/fake-gcs-server) in `just e2e`.
  It becomes a default service in `compose.yaml`, pinned by digest, with the in-memory backend.
  v1.56.1 checks `ifGenerationMatch` on uploads under the same lock as the write, so concurrent conditional writes are atomic.
- Unit tests run the store against an `httptest` server that returns each status and drops replies, to check the error mapping and that `Put` sends one request.
- `faultproxy` speaks S3, so the GCS store isn't tested through it.
- Real GCS isn't tested in CI, because it needs a Google Cloud project.
  Behavior beyond fake-gcs-server is unverified.

## Alternatives

- **`cloud.google.com/go/storage`.**
  Less code, but it adds about 106 modules (gRPC, OpenTelemetry), and conditional writes need retries turned off on every call.
- **The S3 store against GCS's XML API with HMAC keys.**
  No new code, but GCS's conditional header is `x-goog-if-generation-match`, and whether the XML API honours S3's `If-Match` on `PUT` is unverified.
  HMAC keys also bypass Workload Identity.
- **Resumable uploads for packs.**
  More code and requests per pack.
  It can come later behind the same `Put`.

## Consequences

- New dependency `golang.org/x/oauth2`, which brings `cloud.google.com/go/compute/metadata`.
- `compose.yaml` adds `fake-gcs-server`, so `just up` starts two servers and the required `e2e` job covers GCS.
- No format or contract changes.
  The `objectstore` contract is unchanged, and GCS follows it.
- Store configuration (which backend, bucket and credentials) comes with the first server feature, as for S3.
