# 0067. Tight write deadlines and the socket send buffer

- Status: accepted
- Date: 2026-12-18
- Feature: none, storage audit finding [#602](https://github.com/KimNorgaard/margit/issues/602)
- Supersedes: the 250-millisecond deadline per 64 KiB chunk, the sentence "A client that reads more slowly than 256 KiB per second fails a write" and the 250 milliseconds that `Tighten` moves a blocked write's deadline to in "Slow clients while a writer waits" in [0065](0065-cache-lock-waits.md), and the bound on how long a slow client blocks other requests in its "Consequences"

## Context

[ADR 0065](0065-cache-lock-waits.md) fails a response under a repository's shared lock when a writer waits and a 64 KiB chunk takes longer than 250 milliseconds to reach the connection.
It assumes a blocked write returns once the client has read about 64 KiB.
On Linux, a blocked socket write is woken only when the kernel's send queue has fallen to about two thirds of the send buffer (`sk_stream_is_writeable` in the kernel source, not measured directly).
Linux grows the send buffer up to the maximum in `net.ipv4.tcp_wmem` (4 MiB by default), so one 64 KiB write can wait for more than a megabyte to drain.
In CI, and in a Linux container, a clone that reads at 4 MiB per second lost its connection under the 250-millisecond rule, and passed with the send buffer capped at 128 KiB.

## Decision

- `writedeadline` gets `ConnContext(ctx context.Context, c net.Conn) context.Context`, and `serve` sets it as the `http.Server`'s `ConnContext`.
  `Handler` finds the connection in the request's context.
- Once a response is tightened, `Tighten` and each later write use this deadline:
    - the time to send a third of the socket's send buffer plus 64 KiB at 256 KiB per second,
    - at least 250 milliseconds,
    - and never more than the deadline before tightening.
- The writer reads the send buffer size with `getsockopt(SO_SNDBUF)` before each tightened write, because Linux changes it while the connection runs.
- A connection that isn't a `syscall.Conn`, or whose size can't be read, keeps the 250-millisecond deadline of ADR 0065.
- Everything else in ADR 0065 stays: when `Tighten` runs, that only blocked time counts, and that stop restores the earlier deadline.

With a 4 MiB send buffer a tightened write gets about 5.5 seconds.
A client that reads at 256 KiB per second or faster keeps its response.
The rate below which a client loses it depends on the send buffer: about 245 KiB per second at 4 MiB, and as low as about 128 KiB per second near 192 KiB.

## Alternatives

- **Shrink the connection's send buffer when tightening.**
  The 250-millisecond rule then holds as written, but the reader's throughput is capped at the buffer size per round trip while a writer waits, and the data already queued still needs its own allowance.
- **Write smaller chunks.**
  The write still blocks until the kernel wakes it, which depends on the send buffer and not on the chunk size.
- **Measure progress with `SIOCOUTQ`.**
  It reports the bytes the peer hasn't acknowledged, but it needs a polling loop and is Linux-specific.
- **One fixed deadline from the `tcp_wmem` maximum.**
  A connection with a small buffer would get seconds per 64 KiB, so a client at a few KiB per second could hold the lock again.

## Consequences

- A client at 256 KiB per second or faster keeps its clone on Linux while a push waits.
- After a push, a slow client blocks other requests for the repository on that pod for at most its remaining bytes at about 128 KiB per second, plus the time git takes to produce them and what the socket buffers hold.
  For a 40 MiB repository that is under 6 minutes.
  For 1 GiB it is up to about 2.3 hours.
- How macOS and other systems wake a blocked write is unverified.
  They get at least the 250 milliseconds of ADR 0065.
- No format, bucket key or protocol changes, and the change isn't breaking.
- The implementation updates Spec 8 section 4.3, the traceability row HTTP-79, the threat model's T1.19a, `docs/architecture.md` "Local cache" and `docs/limitations.md`.
- Tests:
    - In CI on Linux, a clone at 4 MiB per second finishes while a push waits.
    - A clone at 64 KiB per second loses its connection, so the push lands within one tightened deadline plus the push's own time.
    - The deadline follows the send buffer reported by `SO_SNDBUF`, stays within the deadline before tightening, and is 250 milliseconds without a connection.
