# 0024. Webhooks from the WAL

- Status: accepted, the sequential sweep and the scale claim under "Shard repositories across pods" superseded by [0039](0039-concurrent-sweeps.md), the nudge rule in "Event bridge" superseded by [0057](0057-webhook-queues.md)
- Date: 2026-12-12
- Feature: Webhooks from WAL (phase 1), [#20](https://github.com/KimNorgaard/margit/issues/20)

## Context

Flux and Tekton start work when a push lands, and they learn about it from a webhook ([event delivery](../architecture.md#event-delivery)).
Deliveries are signed and at least once, and every event has an ID that receivers dedupe on.
Nothing on the server reads WAL entries yet, and `serve` doesn't build the verifier that [ADR 0014](0014-server-startup.md) lists as startup step 6.
The design must avoid three bugs from [prior art](../prior-art.md): compaction that outruns consumers, a 412 read as a lost race, and reused keys.
Compaction and GC (#21) come next and reuse the lease defined here.

## Decision

### Configuration

Webhooks are host configuration, set by the operator.
`serve` gains `-webhooks <file>`, a JSON file mounted from a Secret.
Without it, `serve` delivers nothing.

```json
{"webhooks": [{
  "name": "tekton",
  "url": "http://el-push.ci.svc:8080",
  "repos": ["acme/*", "infra/fleet"],
  "secret_file": "/etc/margit/webhooks/tekton"
}]}
```

- Decoding rejects unknown keys, duplicate keys, `null` and trailing data.
- `name` matches `^[a-z0-9-]{1,63}$` and is unique.
  It keys the webhook's cursor, so a renamed webhook starts as a new one.
- `url` is `http` or `https`, with a host and no user, query or fragment.
  In-cluster `http` receivers are the common Tekton and Flux setup, so internal addresses are allowed.
- Each `repos` pattern is `<org>/<repo>` or `<org>/*`, with names valid by [ADR 0013](0013-orgs-and-repositories.md).
- The secret file must be readable and non-empty after trailing whitespace is trimmed.
  Secrets never go in the bucket.
  `serve` reads them at startup, so rotating a secret means updating the Secret and the receiver, then restarting the pods.
- `-webhooks` requires `-public-url`, and a missing `-public-url` is a usage error that exits 2.
  This changes one rule of [ADR 0023](0023-oidc-login.md).
  `-public-url` needs `-oidc-issuer` or `-webhooks`, and without either it is still a usage error.
  An error in the file exits 1 before the listener opens.

The operator controls the file, so delivery calls no authorizer.
Webhooks that users manage through the Storage API (#29) need their own ADR, which covers authorization, server-side request forgery checks and an owner who loses access.

### Payload

Each delivery is a GitHub push event.
Tekton's GitHub interceptor and Flux's `github` and `generic-hmac` receivers accept it unmodified.

| Header | Value |
|---|---|
| `Content-Type` | `application/json` |
| `X-GitHub-Event` | `push` |
| `X-GitHub-Delivery` | The event ID |
| `X-Hub-Signature-256` | `sha256=` and the lowercase hex HMAC-SHA256 of the body, keyed with the secret |
| `X-Signature` | The same value, for Flux `generic-hmac` |
| `User-Agent` | `margit-store/<version>` |

```json
{
  "ref": "refs/heads/main",
  "before": "<40 hex, zeros when created>",
  "after": "<40 hex, zeros when deleted>",
  "created": false,
  "deleted": false,
  "repository": {
    "id": "<repository ULID>",
    "name": "<repo>",
    "full_name": "<org>/<repo>",
    "clone_url": "<public-url>/<org>/<repo>.git",
    "default_branch": "main",
    "private": true
  },
  "head_commit": {"id": "<after>"},
  "commits": []
}
```

- One push entry produces one event per ref update, in the entry's order.
  GitHub's push payload describes a single ref.
- `head_commit` is `null` for a delete.
- `forced`, `pusher` and commit details are left out.
  `forced` needs the git objects, and push entries don't record the pusher.
- Other entry types produce no event.
- The event ID is a UUID version 8 (RFC 9562).
  It is the first 16 bytes of SHA-256 over `margit-event`, the repository ID, the sequence number in decimal ASCII and the ref name, each followed by a zero byte.
  The top four bits of byte 6 are set to `1000` and the top two bits of byte 8 to `10`.
  Every retry from every pod sends the same ID.

### Delivery

- `serve` builds `signing.NewVerifier(store, trusted)` after it publishes the keys, as ADR 0014 requires.
  Every entry goes through `wal.Read` with it.
  An entry that fails to read or verify is retried and never skipped.
- One `http.Client` with a 10-second timeout, the system TLS roots and no redirects.
  A 3xx counts as a failure, so a receiver can't send margit to another address.
- A 2xx is success.
  Anything else, and any error, is retried with backoff from 1 second, doubling to at most 5 minutes.
  A failing receiver is never given up on, and it delays only its own queue.
- Each webhook gets each repository's events in sequence order.
- The response body is read up to 64 KiB and discarded.
- Logs name the webhook and its URL, never the secret or the body.

### Cursors

Each repository has one cursor at `events/cursors/<repo-id>`.

```proto
// cursor.proto
message Cursor {
  uint32 schema_version = 1;      // 1
  bytes writer_token = 2;         // 16 random bytes, new on every write
  map<string, uint64> delivered = 3; // webhook name → last delivered seq
}
```

- A cursor is a contended object.
  It is created with `CreateOnly()` and rewritten with `IfMatch`, and it is never deleted.
- A write only raises values.
  On `ErrPreconditionFailed` or `ErrUnknownOutcome` the writer reads the cursor back, keeps the higher value per webhook, and writes again.
  Its own writer token in the read-back means the write landed.
- The cursor makes delivery state safe on its own.
  The lease only stops pods from doing the same work twice.
- A cursor or lease with an unknown schema version stops delivery for that repository or lease, and the error is logged.
- A webhook missing from the cursor gets a start value when a pod first sees it on that repository.
  The start is the newest entry in the snapshot whose signed time is more than one hour old, or 0 if there is none.
  The pod writes the start to the cursor before it delivers anything, so a failed first delivery is retried and never skipped.
- The hour bounds both sides.
  A webhook added to the configuration replays at most the last hour of pushes.
  A new repository loses pushes only when no pod sees it for an hour, which needs the whole bridge to be down, because lease failover takes 30 seconds.
  Pod clocks that differ by minutes don't change either case.
- A repository can't fall behind the retention window before GC exists.
  The GC ADR (#21) must keep every entry above every cursor or define the resync from [event delivery](../architecture.md#event-delivery).

### Leases

New package `internal/lease`, used by the event bridge and later by compaction (#21).

```proto
// lease.proto
message Lease {
  uint32 schema_version = 1; // 1
  bytes writer_token = 2;    // 16 random bytes, new on every write
  bytes holder = 3;          // 16 random bytes per process, empty when free
}
```

```go
func New(s store, key string, holder []byte, now func() time.Time) *Lease
func (l *Lease) TryAcquire(ctx context.Context) (bool, error)
func (l *Lease) Renew(ctx context.Context) error // ErrLost
func (l *Lease) Release(ctx context.Context) error
```

- `TTL` is 30 seconds.
  The holder renews every 10 seconds by rewriting the lease with `IfMatch`.
- A lease is expired when a pod has seen the same version for `TTL`, measured on its own monotonic clock from its first read of that version.
  No wall clock is compared, so clock skew can't expire a lease early.
- The holder notes its monotonic time before it sends each acquire or renew.
  It may work only until 20 seconds after the last such send whose write landed.
  An observer can't see a version before it is written, so it can't take the lease over before 30 seconds after the send, and the two never overlap.
  A holder that can't reach the store stops at its deadline, with or without `ErrLost`.
- `TryAcquire` writes a free or expired lease with `IfMatch` on the version it saw, or creates a missing one with `CreateOnly()`.
- Every write resolves `ErrPreconditionFailed` and `ErrUnknownOutcome` by reading back its writer token.
  A lost reply never makes a pod give up a lease it holds.
  A read-back that finds the holder's previous writer token means the renew didn't land, and the holder renews again before its deadline.
- `Renew` returns `ErrLost` when another holder or a free lease is read back, and the pod stops the work the lease covers.
- `Release`, on shutdown, writes the lease free with `IfMatch`.
  A lease is never deleted.

### Event bridge

New package `internal/eventbridge`, started by `serve` when `-webhooks` is set.

- One lease, `events/lease`, picks the pod that sweeps.
  Every pod tries to acquire it every 10 seconds, and the holder sweeps every 10 seconds.
- The sweep lists `names/` ([ADR 0013](0013-orgs-and-repositories.md)) and reads each new name claim once.
  A claim's repository ID never changes, so the pod keeps the mapping in memory.
- For each repository that a webhook matches, it reads the manifest with a plain GET.
  When the manifest's `seq` is above a webhook's cursor value, it reads the entries above it from that manifest's descriptors and delivers them.
  One manifest snapshot bounds and names every entry read in one pass.
- After a push commits, the HTTP handler calls `Bridge.Nudge(repoID, org, repo)` in process, which never blocks.
  The pushing pod then delivers the new entry itself when every matching webhook's cursor value is one below the new `seq`, with or without the lease.
  Otherwise the lease holder delivers it on its next sweep.
  The sweep is 10 seconds, so the worst case is about 10 seconds after a missed nudge.

## Alternatives

- **Webhooks in the bucket, per repository.**
  Bucket read access would expose the secrets, and nothing can manage them before the Storage API (#29).
- **A conditional GET of each manifest in the sweep.**
  A 304 saves only the bytes of a small manifest, and the request is still made.
  ADR 0016 rejected it for the same reason.
  The cost of a 304 on S3 and GCS is unverified.
- **Shard repositories across pods, one lease per shard.**
  Spreading shards evenly needs pods to learn about each other, or a pod that starts last never gets a shard.
  One pod sweeps the target scale's repositories in well under the interval (unverified until #28 measures it).
  Shards can come later without changing the cursor format.
- **One cursor object per shard.**
  Every delivery would rewrite the state of every repository in the shard.
- **A `post-receive` hook for the nudge.**
  The commit already runs in the server process, so the handler knows when a push is durable without a second hook.
- **Lease expiry from a timestamp in the lease.**
  A pod whose clock runs ahead would take leases early.
- **GitLab's `X-Gitlab-Token`.**
  It sends the secret itself in every request.
  Tekton and Flux both accept the GitHub format.
- **The Standard Webhooks headers.**
  Flux has no receiver for them, and Tekton supports them only in its GitLab interceptor.
- **A protobuf `Event` message, as [ADR 0008](0008-protobuf-formats.md) planned.**
  Receivers get GitHub JSON, and nothing in phase 1 reads a margit event format.
  A later consumer, such as notifications, adds it.
- **Give up on a receiver after a deadline.**
  A receiver that returns after an outage would miss pushes without any sign of it.

## Consequences

- New formats: `Cursor` and `Lease` with schema version 1.
  Nothing breaks, because released buckets hold no cursors or leases.
- New bucket keys `events/cursors/<repo-id>` and `events/lease`.
- Receivers see the GitHub push event contract named above.
  Changing a field is a breaking change for them.
- `docs/architecture.md` changes in the implementation:
  the bucket layout keys, one sweeping pod instead of shards, the in-process nudge instead of `post-receive`, the plain GET in the sweep, leases and cursors among the contended objects, `Cursor` and `Lease` among the versioned formats, and `-public-url` without OIDC.
- The implementation pull requests update the specs with the `spec` skill:
    - A new Spec 9, Webhooks, covers delivery, the payload, headers, event ID, signature and cursors.
    - Spec 4 gains `Cursor` and `Lease`.
      Spec 3 gains `events/cursors/<repo-id>` and `events/lease`, which replace the reserved `events/cursors/<shard>`.
    - Spec 2 says the sweep reads manifests with a plain GET and enumerates repositories by listing `names/`.
    - The "not specified yet" lines on events, webhooks and leases in Specs 1, 2, 3, 4 and 8 go.
- No new dependencies.
- Sources, checked on 2026-12-12:
    - [Tekton GitHub interceptor](https://github.com/tektoncd/triggers/blob/main/pkg/interceptors/github/github.go) reads only `X-Hub-Signature-256` and filters on `X-GitHub-Event`.
    - [Flux receiver handlers](https://github.com/fluxcd/notification-controller/blob/main/internal/server/receiver_handlers.go) validate `github` with go-github's `ValidatePayload`, which needs a JSON content type, and `generic-hmac` with `X-Signature`.
      Neither reads fields from the body.
    - [GitHub push payload](https://docs.github.com/en/webhooks/webhook-events-and-payloads) defines `ref`, `before`, `after`, `created`, `deleted` and `head_commit`.
      The `repository` field names above and one event per ref are unverified.
    - [GitHub](https://docs.github.com/en/webhooks/using-webhooks/handling-failed-webhook-deliveries) doesn't retry failed deliveries, and [Gitea](https://docs.gitea.com/usage/webhooks) documents no retry.
      margit retries, because the architecture promises at-least-once delivery.
- Tests:
    - Each file error exits 1: unknown and duplicate keys, a bad name, URL or pattern, a repeated name and an empty secret file.
    - `-webhooks` without `-public-url`, and `-public-url` without `-oidc-issuer` or `-webhooks`, exit 2.
    - Event IDs are valid RFC 9562 version 8 UUIDs.
    - The payload and headers match golden files, and the signature verifies with go-github's `ValidatePayload`, as Flux and Tekton call it.
    - Event IDs are stable across calls and differ for each repository, sequence and ref.
    - Lease contract tests run against the fake and, under `e2e`, through `faultproxy`.
      A dropped reply on acquire and renew keeps the lease.
      A paused holder loses it after `TTL`.
      A holder whose renew replies are dropped and whose read-backs are slow stops at its deadline, before any other pod acquires the lease.
      A lease that changes version within every `TTL` is never taken over.
    - Many pods contend for the leases through `faultproxy`, and a linearizability check shows at most one holder per lease at any time.
    - Cursor writes from two pods with dropped replies never lower a value.
    - A webhook whose first delivery fails still gets that event after the pod restarts more than an hour later.
      A webhook added to the configuration gets only the last hour of an older repository's pushes.
    - Under `e2e`, `git push` to `serve` reaches a test receiver, which checks the signature.
      A receiver that fails and then recovers gets every event in order, and a second pod's sweep delivers when the pushing pod's nudge is lost.
    - An entry with a bad signature is never delivered.
    - A receiver that answers with a redirect is never followed.
    - A fuzz test covers `Cursor` and `Lease` decoding and the config decoder.
