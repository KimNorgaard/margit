# 0065. Waiting for the cache lock

- Status: accepted, the 250-millisecond deadline per 64 KiB chunk, the 256 KiB per second sentence and the 250 milliseconds for a blocked write in "Slow clients while a writer waits", and the slow-client bound in "Consequences" superseded by [0067](0067-tight-deadline-and-send-buffer.md), "a client may read about 64 KiB a minute" and "It would fail slow clones that block nobody, and the threat model allows clones that take hours" superseded by [0069](0069-slow-readers-under-the-stall-deadline.md)
- Date: 2026-12-18
- Feature: none, storage audit findings [#601](https://github.com/KimNorgaard/margit/issues/601), [#602](https://github.com/KimNorgaard/margit/issues/602) and [#603](https://github.com/KimNorgaard/margit/issues/603)
- Supersedes: the `sync.RWMutex` in "Package" in [0016](0016-local-cache.md), and the read error rule in "What happens on a mismatch" in [0061](0061-cache-checks.md)

## Context

Each cached repository has a lock that fetches share and that pushes, reconciles and cache checks hold alone ([ADR 0016](0016-local-cache.md), [local cache](../architecture.md#local-cache)).
It is a `sync.RWMutex`, so a request whose client left or whose deadline passed keeps waiting, with its push slot and its spooled body (#601).
A fetch holds the shared lock until its client has read the whole response, and a client may read about 64 KiB a minute ([threat model](../threat-model.md) T1.19a).
After a push, the next read of the repository on that pod needs the exclusive lock, so one slow clone blocks every later request for the repository there (#602).
The cache check counts any open or read error as a mismatch ([ADR 0061](0061-cache-checks.md)), so with no free file descriptors it deletes intact packs (#603).

## Decision

### A lock that gives up

`internal/cache` gets a lock type with these methods, in place of `sync.RWMutex`:

```go
func (l *rwLock) Lock(ctx context.Context) error
func (l *rwLock) RLock(ctx context.Context) error
func (l *rwLock) TryLock() bool
func (l *rwLock) Unlock()
func (l *rwLock) RUnlock()
func (l *rwLock) Waiting() <-chan struct{}
```

- It wraps `golang.org/x/sync/semaphore.Weighted`.
  `RLock` takes 1 unit and `Lock` takes all of them.
  The semaphore serves waiters in order, so a waiting `Lock` holds back later `RLock` calls, as `sync.RWMutex` does.
- `Lock` and `RLock` return the context's error when the context ends first, and then hold nothing.
- `TryLock` takes all units only if they are free, for eviction ([ADR 0037](0037-cache-eviction.md)).
- `Read`, `Write` and `reconcile` pass the request's context.
  `Check` passes its own.
- `Waiting` returns a channel that the first `Lock` call to wait closes.
  When no `Lock` call waits any more, because each got the lock or gave up, the next call to wait gets a new channel.
- `Read` hands `Waiting`'s channel to its callback through the context, with a new function `cache.Waiting(ctx) <-chan struct{}`.

### Slow clients while a writer waits

While a reconcile, push or cache check waits for a repository's lock, the clients of every response written under its shared lock must keep reading.

- `internal/writedeadline` gets a new function `Tighten(w http.ResponseWriter)`.
  From then on, each 64 KiB chunk of the response must reach the connection within 250 milliseconds instead of 60 seconds.
  A client that reads more slowly than 256 KiB per second fails a write.
- `Tighten` also moves the deadline of a write that is already blocked to 250 milliseconds from the call.
- The deadline runs only while a write is blocked, so time that git spends before it writes, or a wait for a read slot, doesn't count.
- The Smart HTTP and Storage API handlers call `Tighten` when the channel from `cache.Waiting` closes.
  A response stays tightened until it ends.
- A failed write stops git, as for a stalled client today.
- With no writer waiting, only the 60-second stall rule of [ADR 0050](0050-read-and-request-limits.md) applies.
  A clone over a slow link can still take hours when nothing is pushed.

### Errors that say nothing about a file

When opening or reading a cached file fails with `EMFILE`, `ENFILE` or `ENOMEM`, `Check` ends the pass.
It deletes nothing, counts nothing and returns the error, and `serve` logs it as a warning.
The next pass, an hour later, starts over.
Every other open or read error is still a mismatch.

## Alternatives

- **Let a reconcile that only adds files run beside readers, and delete dropped packs later.**
  A reconcile also rewrites `packed-refs` and `HEAD`, and Spec 8 section 4.3 keeps refs stable for a git process's lifetime.
  Whether `upload-pack` copes with refs that change while it runs is unverified.
- **Accept the risk and document it.**
  An anonymous client can stop every read of a public repository on a pod for as long as it reads slowly.
- **A minimum rate for every response.**
  It would fail slow clones that block nobody, and the threat model allows clones that take hours.
- **Count the rate from the start of the wait, as bytes sent per second.**
  It counts time that git or a read slot takes, so it fails fast clients when the server is slow.
- **Cancel fetches that still hold the lock a fixed time after a writer starts waiting.**
  It bounds the wait for any repository size, but an honest large clone fails whenever someone pushes during it.
- **Spool the response to disk and release the lock when git exits.**
  Git responses have no size limit, so 16 read slots could fill the cache volume with copies of large repositories.
  The client also gets no bytes until git finishes.
- **Per-request ref views that share one object directory.**
  This removes the wait altogether, and [architecture.md](../architecture.md#local-cache) names it as the upgrade path.
  It changes reconcile, eviction and the cache check.
- **A context-aware lock written from channels.**
  `semaphore.Weighted` already orders waiters and gives up on a context, and `golang.org/x/sync` is in `go.mod`.
- **Skip only the file that failed in `Check`.**
  The next file fails for the same reason.

## Consequences

- A canceled request stops waiting at once, frees its push slot and its spool, and returns its context's error.
  The Storage API's 30-second limit then includes the wait for the lock, as its comment says.
- After a push, a slow client blocks other requests for the repository on that pod for at most its remaining bytes at 256 KiB per second, plus the time git takes to produce them and what the socket buffer holds.
  For a 40 MiB repository that is under 3 minutes.
  For 1 GiB it is up to about 70 minutes, so very large repositories still need per-request views.
- A client below 256 KiB per second loses its clone when a push lands during it, and git starts the clone again.
  On links with a long round trip, a faster client may also miss a 250-millisecond deadline now and then (unverified).
- A Storage API stream to a slow client no longer holds the lock for minutes after its 30-second limit.
- `golang.org/x/sync` moves from an indirect to a direct dependency.
- No format, bucket key or protocol changes, and the change isn't breaking.
- The implementation updates `docs/architecture.md` "Local cache", the threat model (T1.19a and T2.7), Spec 8 section 4 and `docs/limitations.md`.
- Tests:
    - With the lock held, a `Read` and a `Write` with 100 ms deadlines return `context.DeadlineExceeded` within a second.
    - A Storage API request with a 500 ms limit gets its 503 within a second while the lock is held.
    - A fetch that reads at 64 KiB per second keeps its connection while nobody waits, and loses it within a second after a push starts to wait.
      A fetch at 4 MiB per second finishes.
    - A fetch whose git process writes nothing for 20 seconds after a push starts to wait still finishes.
    - `Tighten` ends a write that is already blocked.
    - `Check` with a fake open that returns `EMFILE` deletes nothing and reports nothing.
