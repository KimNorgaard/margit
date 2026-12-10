# 0005. Fault-injecting proxy

- Status: accepted
- Date: 2026-12-10
- Feature: Project foundations (phase 0), [#7](https://github.com/KimNorgaard/margit/issues/7)

## Context

walgit lost data when a conditional write succeeded but its reply was lost ([prior art](../prior-art.md#a-412-does-not-mean-you-lost)).
Real object stores can't produce that failure on demand.
The fake from ADR 0004 injects faults, but it doesn't exercise the SDK, HTTP or a real store's semantics.
The principles call for a proxy between margit and a real store that injects these faults ([testing](../principles.md#faults)).

## Decision

Package `internal/faultproxy` runs an HTTP reverse proxy in front of a real S3 endpoint, inside the test process.

```go
p := faultproxy.New(t, backendURL, bucket)
p.Add(faultproxy.Rule{
	Op:    faultproxy.OpPut,
	Key:   "repos/*/manifest",
	Cond:  faultproxy.CondIfMatch,
	Fault: faultproxy.FailAfter(http.StatusPreconditionFailed, "PreconditionFailed"),
})
client := newS3Client(p.URL())
```

- `New` starts the proxy on `httptest.Server` and stops it when the test ends.
- Requests are path-style, `/<bucket>/<key>`.
  The proxy strips the bucket to get the key.
- The proxy forwards the client's `Host` header unchanged, so SigV4 signatures stay valid (to be verified in the first test).
- The proxy classifies each request as `OpGet`, `OpPut`, `OpList`, `OpDelete` or `OpOther` from its method and query.
  `ListObjectsV2` is a `GET` with `list-type=2`, so it counts as `OpList`, and its key is the `prefix` parameter.

Rules:

- A rule matches on `Op`, `Key` and `Cond`.
  A zero field matches anything.
- `Key` is a `path.Match` pattern, so `*` doesn't cross `/`.
- `Cond` is `CondNone`, `CondCreateOnly` (`If-None-Match: *`) or `CondIfMatch`.
- `Skip` lets the first n matches through.
  `Times` limits how often the rule fires, and zero means no limit.
- The first matching rule wins.
- Faults are deterministic.
  There is no random mode.

Faults:

| Fault | What happens | What the client sees |
|---|---|---|
| `DropResponse` | Forwards, then closes the connection without replying | Connection error, write applied |
| `DelayReply(d)` | Forwards, then holds the reply for `d` | A timeout, write applied |
| `FailAfter(status, code)` | Forwards, then replaces the reply | Any status, such as 500, 409 or 412, write applied |
| `Fail(status, code)` | Replies without forwarding | Any status, write not applied |
| `Delay(d)` | Waits `d`, then forwards only if the client is still connected | A slow request, or a timeout with the write not applied |
| `Truncate(n)` | Forwards a `GET` and returns the first `n` bytes with `Content-Length: n` | A clean short body |
| `Corrupt` | Forwards a `GET` and flips one byte, keeping the length | A wrong body of the right size |

- Injected errors carry an S3 XML error body with `code`, so the SDK classifies them as it would a real error.
- `DropResponse`, `DelayReply` and `FailAfter` fire only when the store replied 2xx.
  Otherwise the store's reply passes through and the rule doesn't count as fired.

The proxy keeps a log of every request: operation, key, query, conditional headers, the store's status and the status the client saw.
Tests use it to check invariants, such as "the read path sends no `OpList`".
They don't use it to assert call order.

The fake from ADR 0004 injects the same faults, so unit tests can produce the same failures without a server.

Only test files import `faultproxy`.
A depguard rule enforces that.

## Alternatives

- **Toxiproxy.**
  It works at the TCP level, so it can't target one object key or drop a reply after the store has applied the write.
  It also runs as a separate process.
- **Faults in the fake only.**
  The fake doesn't run the SDK or HTTP, so it can't catch a client that retries or misreads a status code.
- **Random faults.**
  A failure that depends on a random draw is hard to reproduce.
  A seeded mode can be added later.

## Consequences

- Tests can produce the lost-reply case against a real store.
- The proxy's own tests run against an `httptest` backend in `just test`, and against versitygw through the S3 client in `just e2e`.
- ADR 0004's fake gains the faults in this table.
- No format or contract changes.
