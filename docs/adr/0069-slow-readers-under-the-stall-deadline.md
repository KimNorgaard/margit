# 0069. Slow readers under the stall deadline

- Status: accepted
- Date: 2026-12-19
- Feature: none, storage audit finding [#636](https://github.com/KimNorgaard/margit/issues/636)
- Supersedes: "A client that accepts no bytes for 60 seconds fails the write", "A clone over a slow link keeps moving, so it never reaches the deadline" and "A slow client that keeps reading completes a clone that lasts longer than the write deadline" in [0050](0050-read-and-request-limits.md), and "a client may read about 64 KiB a minute" and "It would fail slow clones that block nobody, and the threat model allows clones that take hours" in [0065](0065-cache-lock-waits.md)

## Context

[ADR 0050](0050-read-and-request-limits.md) sets a 60-second write deadline before each write of up to 64 KiB, and says a clone over a slow link never reaches it.
That holds only while a blocked write returns as soon as the client reads a little.
On Linux, a write blocked on a full send buffer is woken only when about a third of the buffer is free ([ADR 0067](0067-tight-deadline-and-send-buffer.md)).
On Linux 6.8 the send buffer of a slow reader grew to 2.5 MiB, and each wake came after the reader had drained about 960 KiB, 37% of the buffer ([#636](https://github.com/KimNorgaard/margit/issues/636)).
A reader at 16 KiB per second blocked one write for 60 seconds, so a reader at that rate or slower loses its connection although it keeps reading.

## Decision

- The 60-second deadline before each 64 KiB stays as it is.
  Only comments change in the code.
- margit guarantees a response only to a reader that drains 37% of the pod's send buffer within 60 seconds.
  That is about 16 KiB per second with the 2.5 MiB buffer measured, and about 25 KiB per second with the 4 MiB `tcp_wmem` maximum.
  A slower reader loses its connection, and git stops as it does for a client that stops reading.
- Spec 8 section 8.2 states the rule by the write that doesn't complete within 60 seconds, instead of by a client that accepts no bytes.

## Alternatives

- **Scale the deadline with the bytes in the send buffer**, as ADR 0067 does for the tight deadline.
  A push still cuts a slow reader, because `Tighten` runs as soon as a writer waits.
  But a clone at 1 KiB per second would hold a read slot and an `upload-pack` process for as long as it reads, so 16 such clients take every read slot on a pod and other fetches there get 429.
- **Cap the send buffer** with `SO_SNDBUF`.
  It lowers throughput for every client on a high-latency link to protect very slow ones.

## Consequences

- A clone over a link slower than about 16 to 25 KiB per second fails.
  git doesn't resume a clone, so it fails again when the user or CI retries it (not tested).
  A 100 MiB clone at 32 KiB per second takes about 53 minutes and completes.
- Unverified: behind an ingress that buffers responses, the pod's peer is the ingress, and the client's own rate may not reach the pod at all.
- No format, bucket key or protocol changes, and the change isn't breaking.
- The implementation updates:
    - Spec 8 section 8.2 and its traceability rows.
    - Threat-model rows T1.19a and T2.7.
    - `docs/limitations.md` and the stall deadline in `docs/deployment.md`.
    - The comments on `Handler` and `chunk` in `internal/writedeadline/writedeadline.go`, and the comments of `TestSlowClient` and `TestSlowClone`.
- Tests: none new.
  `TestSlowClone` keeps covering a reader above the rate, and the measurement in #636 covers the rate itself, because a test of it runs for minutes.
