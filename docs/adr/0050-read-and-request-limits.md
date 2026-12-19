# 0050. Read slots, stall deadlines and a manifest size cap

- Status: accepted, "A client that accepts no bytes for 60 seconds fails the write", "A clone over a slow link keeps moving, so it never reaches the deadline" and "A slow client that keeps reading completes a clone that lasts longer than the write deadline" superseded by [0069](0069-slow-readers-under-the-stall-deadline.md)
- Date: 2026-12-14
- Feature: none, a storage audit finding ([#344](https://github.com/KimNorgaard/margit/issues/344), T1.19 and T2.9 in [threat-model.md](../threat-model.md))

## Context

[ADR 0030](0030-push-concurrency-limit.md) limits pushes per pod, but nothing limits the git processes that reads start, whose memory grows with the repository ([performance.md](../performance.md#cold-cache)).
A client that stops reading a response holds its git process and the repository's shared lock, which blocks pushes to that repository on the pod.
`serveHTTP` in `cmd/margit-store/serve.go` sets only `ReadHeaderTimeout`, so an idle keep-alive connection never closes.
A push can add refs without bound, and every pod reads the whole manifest on each request.
[storage-audit.md](../storage-audit.md#denial-of-service) asks for a limit and a test for each of these.

## Decision

Every limit is per pod.
Pods share only the bucket, and a counter in the bucket would cost a conditional write per request.

### Read slots

- A request takes a read slot from a per-pod semaphore while it runs one of these git commands inside `cache.Read`:
    - `git upload-pack --advertise-refs` for `GET info/refs?service=git-upload-pack`,
    - `git upload-pack` for `POST git-upload-pack`,
    - the git commands of the Storage API routes that call `browse` in `internal/transport/storageapi`.
- `GET info/refs?service=git-receive-pack` takes no read slot.
  It is the first request of every push, and only a principal with write access reaches it.
- The slot covers the git process only.
  The request takes it inside the `cache.Read` callback, under the shared lock, and releases it when git exits.
  Waiting for the repository lock and the reconcile hold no slot, so requests queued behind one repository's push or cold download leave the slots to other repositories.
  The upload-pack body is read before `cache.Read`, so a client that sends its body slowly holds no slot.
  The body costs memory only for the bytes the client has sent, at most 10 MiB.
- The new `serve` flag `-max-reads` sets the number of slots, with the default 16.
  `main` creates one `chan struct{}` and passes it to `smarthttp.Config` and `storageapi.Config` as the new field `ReadSlots`.
  `serve` rejects a value below 1, and both `New` functions panic on a channel without capacity, as `smarthttp.New` does for `MaxPushes`.
- A request waits up to 30 seconds for a slot.
  Then it gets `429 Too Many Requests` with `Retry-After: 10`, `Connection: close` and a plain-text body, as a refused push does.
  git retries the `GET` when `http.maxRetries` is set, and fails the `POST` with exit 1.
  While a request waits, it holds the shared lock, so a push to the same repository on the pod waits too.
- The default is sized for the typical 50 MiB repository.
  `TestPerfFetch` served 50 clients of one 12-core pod in 5.3 seconds, CPU-bound, so a queue above 16 should cost little throughput (unverified).
  A 1 GiB clone takes about 7 seconds, so 50 concurrent ones on one pod may exceed the 30-second wait.
  The implementation reruns `TestPerfFetch` with 50 clients at 50 MiB and at 1 GiB, records the results in `performance.md`, and changes the default if they show it is wrong.
- Read slots bound how many git processes run.
  [#342](https://github.com/KimNorgaard/margit/issues/342) bounds the memory of each one with rlimits.

### Stall deadlines

- `serveHTTP` wraps every response writer of the main listener.
  Before each `Write` the wrapper sets a write deadline 60 seconds ahead with `http.ResponseController.SetWriteDeadline`.
  It clears the deadline when the handler returns, because a deadline left on a keep-alive connection would fail a later response.
- A client that accepts no bytes for 60 seconds fails the write.
  This covers fetches, advertisements, push results and Storage API responses.
- A failed write in Smart HTTP's `flushWriter` cancels the context of the request's git command, so git exits even while it writes nothing.
  Advertisements buffer git's output, so git has exited before they write, and Storage API git commands run under `gitTimeout`.
- A clone over a slow link keeps moving, so it never reaches the deadline.
  The deadline is set before each write, so time that `pack-objects` spends without output doesn't count.
- The Storage API reads request bodies with its own copy of Smart HTTP's `idleReader`, with the 60-second read deadline, and answers `408` with `Connection: close`.
- `serveHTTP` sets `IdleTimeout` to 120 seconds, so idle keep-alive connections close.
  It sets no `ReadTimeout` or `WriteTimeout`, because those bound the whole request and would cut long clones and pushes.
  `MaxHeaderBytes` stays at the `net/http` default of 1 MiB.

### Manifest size cap

- `wal.Writer.Push` checks the manifest it is about to commit, with the new pack, before each CAS attempt, including the attempts on a newer manifest after `rebase`.
  It refuses the push when that manifest encodes to more than 2 MiB and is larger than the current one.
  A push that shrinks a manifest already above the cap, such as one that deletes refs, still commits.
- `Push` returns the new error `wal.ErrManifestTooLarge` as is, not wrapped in `ErrConflict`, so the client isn't told to fetch and push again.
  The hook answers `margit: the push would grow the repository's manifest past 2 MiB`, and git reports the push as rejected.
  A pack uploaded before the refusal is an orphan that GC removes, as after a lost CAS.
- 10,000 refs encode to 609 KiB ([performance.md](../performance.md#refs)), so the cap allows about 33,000 refs of that length.
  A byte cap also bounds long ref names, which a ref count doesn't.
- The check runs in storage, not in admission.
  Admission is optional policy, and the cap protects every pod's manifest reads.

### Limits left to the deployer and to later work

- Limits per client address belong at the ingress.
  Behind an ingress the pod sees the proxy's address, and margit trusts no forwarded address until trusted-proxy authentication (#46).
- Authentication failures cost one HMAC or one JWT signature check, and the ingress limits them per address.
  The unlimited JWKS refetch is [#348](https://github.com/KimNorgaard/margit/issues/348).
- Fairness between principals is left to "Quotas and limits" in [features.md](../features.md#later), and the row stays.
  One principal can fill a pod's read slots, but it can't exhaust the pod's memory or processes.
- Cache thrashing between tenants (T2.9) is accepted.
  An evicted repository costs a download and leaves the data correct.
  A principal can only evict repositories it can read.
  A per-principal limit would need per-principal accounting in the cache.

### Other servers

| Server | Fetch limit | Slow reader | Ref limit |
|---|---|---|---|
| Gitaly and Workhorse | Per RPC and repository, off by default. `pack_objects_limiting` per client IP, 200. Refusal is an in-band `ERR` pkt-line with HTTP 200 | Workhorse bounds only the request body read, 10 minutes | None found |
| Gitea | QoS per process for all routes, off by default, 4 × CPUs in flight. 503 without `Retry-After` | Write deadline extended on each write, 30 seconds plus 10 seconds per KiB | None found |
| Gerrit | `httpd.maxThreads` 25, queued up to `httpd.maxWait` 5 minutes, then 503 | `httpd.idleTimeout` 30 seconds, `transfer.timeout` 1 minute per read or write | `receive.maxBatchCommits` 10,000, no ref count limit |
| GitHub | Recommends at most 15 reads a second per repository. Enforcement unverified | Unverified | Recommends at most 5,000 branches, not enforced |
| git | `git daemon --max-connections` 32 | `upload-pack --timeout`, off by default and protocol v0 only | None |

Sources are Gitaly `doc/backpressure.md` and `internal/gitaly/config/config.go`, GitLab `workhorse/internal/git/error.go` and `upload-pack.go`, Gitea `routers/common/qos.go`, `modules/setting/server.go` and `service.go`, Gerrit's `config-gerrit.html`, GitHub's "Repository limits" page, and git's `daemon.c` and `upload-pack.c`.
margit's write deadline is a stall timeout like Gitea's and Gerrit's.
margit answers 429 with `Retry-After` where Gitea and Gerrit answer 503, for the reasons in ADR 0030.
None of these servers caps the ref list in bytes.

## Alternatives

- **Per-principal limits across pods.**
  The bucket is the only shared store, and a counter there costs a conditional write per request.
- **A per-pod cap on in-flight requests per principal.**
  CI bots often share one service-account token, and the scale target has 20 concurrent writers.
  All anonymous clients would share one key, so one anonymous client could block every anonymous fetch on a pod.
- **A slot taken before the body read and held through `cache.Read`, as for pushes.**
  A client that sends its body one byte a minute would hold a slot, and requests waiting for one repository's lock would hold every slot on the pod.
- **`ReadTimeout` and `WriteTimeout` on the server.**
  They bound the whole request, so a clone of a large repository over a slow link fails.
- **A ref count cap.**
  Long ref names still grow the manifest without bound.
- **The manifest cap in admission.**
  External admission is optional, so the cap would depend on a deployment's policy.
- **A size limit in `manifest.Read`.**
  Only a bucket writer can store a manifest above the push cap, and T3.9 accepts that risk.

## Consequences

- No storage format changes.
  The manifest cap is a new push rule, which [Spec 5](../spec/05-wal.md) and [architecture.md](../architecture.md#write-path) gain in the implementation.
  [Spec 8](../spec/08-git-http.md) gains read slots, the 429 answer and the stall deadlines, and its "not specified yet" lines on fetch limits change.
- A push that would grow the manifest past 2 MiB now fails.
  No repository near the 10,000-ref target reaches it.
- A fetch may now wait up to 30 seconds, or fail with 429, where it ran before.
- New flag `-max-reads`, with a test that it changes behavior.
- `threat-model.md` splits T1.19.
  Concurrent fetches, slow clients and ref growth become controlled.
  Floods from one principal become accepted until "Quotas and limits", and the ingress limits join the deployer requirements.
  T2.9's thrashing becomes accepted.
- Tests run real git against an `httptest` server running the handlers over the fake store:
    - With every read slot held, a fetch waits and then succeeds when a slot frees.
    - With every slot held past the wait, which a test shortens, the fetch fails and the server answered 429 with `Retry-After`.
    - An upload-pack advertisement and a Storage API browse take a read slot, and a push, its advertisement included, doesn't.
    - A fetch waiting for a repository's exclusive lock holds no slot.
    - A client that stops reading a clone fails after the write deadline, which a test shortens, and git exits and the slot and shared lock are released.
    - A slow client that keeps reading completes a clone that lasts longer than the write deadline.
    - A client that stops reading an advertisement or a Storage API response fails after the write deadline.
    - A stalled Storage API body gets 408.
    - An idle keep-alive connection closes after `IdleTimeout`.
    - `wal.Writer.Push` refuses a push whose manifest, with its pack, grows past the cap, accepts one that shrinks a manifest above it, applies the cap after `rebase`, and returns `ErrManifestTooLarge` unwrapped.
