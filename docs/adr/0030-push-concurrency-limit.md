# 0030. Push concurrency limit

- Status: proposed
- Date: 2026-12-12
- Feature: Push concurrency limit (phase 1), [#27](https://github.com/KimNorgaard/margit/issues/27)

## Context

A push spools up to 2 GiB to local disk, then runs `receive-pack`, `index-pack`, fsck, the connectivity check and the bucket uploads ([ADR 0019](0019-push.md)).
Nothing bounds how many of these run at once on a pod, so a burst of pushes can exhaust its CPU, memory or disk.
The per-repository lock serializes pushes to one repository, but not pushes to different repositories ([local cache](../architecture.md#local-cache)).
`serve` sets no `ReadTimeout`, so a client that stops sending its body holds the request open for as long as the connection lives.
[storage-audit.md](../storage-audit.md#denial-of-service) asks for a limit on many concurrent pushes and on slow clients that hold a push open.

## Decision

### The limit

- `POST /{org}/{repo}/git-receive-pack` takes a slot from a per-pod semaphore, a `chan struct{}` in `internal/transport/smarthttp`.
  The `info/refs` advertisement and every fetch route take no slot.
- The new `serve` flag `-max-pushes` sets the number of slots, with the default 4.
  `smarthttp.Config` gains `MaxPushes int`.
  `serve` rejects a value below 1 and `New` panics on one, because a channel without capacity would refuse every push.
- Before it waits for a slot, a push waits for its repository's turn on the pod.
  The turns are a channel with capacity 1 per repository ID, in a map that only grows, as the cache's locks are.
  A push holds its slot while it waits for the repository lock in `cache.Write`, so without turns, pushes to one busy repository could hold every slot on the pod while only one of them runs.
- The handler takes the turn and then the slot after the content type check, before it spools the body.
  It releases both when `cache.Write` returns, after `receive-pack` exits.
  The slot therefore covers spooling, reconcile, `receive-pack` and the commit.
- The check order of [Spec 8](../spec/08-git-http.md#3-authorization) puts this after authentication, authorization and the name lookup.
  An anonymous or unauthorized client can't take a slot.
- The 4-byte probe that git sends before a large push takes a slot like any other POST.
  A refused probe means git never uploads the large body.

### When all slots are taken

- The request waits up to 30 seconds in all for its turn and a slot.
- After 30 seconds the handler answers `429 Too Many Requests` with `Retry-After: 10`, `Connection: close` and a plain-text body.
  Without `Connection: close`, `net/http` reads up to 256 KiB of the unread body before it answers, and that read blocks on a client that stopped sending.
- `net/http` notices a closed HTTP/1.1 connection only after the handler has read the whole body, so a client that disconnects while it waits keeps its place.
  It leaves after the wait, or when it gets a slot and the body read fails.
  The refusal is logged, and #28 counts refusals there.
- git 2.54 shows a refused POST as `error: RPC failed; HTTP 429 curl 22 The requested URL returned error: 429`, then `fatal: the remote end hung up unexpectedly`, and exits 1 (checked by hand).
  It prints neither the body nor `Retry-After`, and it doesn't retry a POST.
  `http.maxRetries` and `Retry-After` apply only to GET requests (`http.c`, `http_request_recoverable`).
  An answer of 503 looks the same to git.

### Slow clients

While it spools, the handler sets a read deadline 60 seconds ahead with `http.ResponseController.SetReadDeadline` and moves it forward after each read.
A body that makes no progress for 60 seconds fails the request with `408 Request Timeout` and `Connection: close`, and frees the slot.
Once the body is spooled, the handler clears the deadline.
A deadline left on the connection would expire during `receive-pack`, and `net/http` would cancel the request's context in the middle of the commit.
A client that keeps sending a few bytes per minute still holds its slot.
The per-principal limits listed under "Quotas and limits" in [features.md](../features.md) cover that later.

### Out of scope

- Limits on fetches and clones, which [storage-audit.md](../storage-audit.md#denial-of-service) also lists.
  The feature covers pushes only.
- A per-repository limit above one.
  The repository lock runs one push per repository at a time on a pod.
- A limit across pods, which needs coordination through the bucket.
  A deployment scales pods instead.
- The SSH transport (#45) takes the same semaphore when it is built.

### Other servers

| Server | Scope | Full | Reply |
|---|---|---|---|
| objgit | Per process, `-max-concurrent-pushes` 4 | Waits up to 2 minutes (`-push-queue-timeout`) | Status report `unpack objgitd: too many concurrent pushes`, HTTP 200 |
| Gitaly | Per RPC and repository, plus an optional per-node limit. Off by default, and receive-pack isn't in the example config | Queues up to `max_queue_size`, with an optional `max_queue_wait` | Workhorse sends `unpack server is busy` in band. HTTP 200 (inferred from code, unverified) |
| Gitea | Per process QoS for all routes, off by default | Waits with a 250 ms target, up to 100 queued | 503 without `Retry-After` |
| Gerrit | Thread pools for all git requests (`sshd.threads`, `httpd.maxThreads`) | Queues up to `httpd.maxQueued` for `httpd.maxWait` | Unverified |
| GitHub | Recommends at most 6 pushes a minute per repository | Unverified | Unverified |

Sources are objgit `cmd/objgitd/pushlimit.go` and `receivepack.go`, Gitaly `internal/grpc/middleware/limithandler/middleware.go` and `doc/backpressure.md`, GitLab `workhorse/internal/git/error.go`, Gitea `routers/common/qos.go`, Gerrit's `config-gerrit.html` and GitHub's "Repository limits" page.
objgit and Gitaly also hold a slot while a slow client uploads.
margit's 30-second wait is shorter than objgit's, because a proxy in front of the pod may time out a request that waits longer.

## Alternatives

- **Take the slot after spooling.**
  A slow client would hold no slot, but the number of spool files, each up to 2 GiB, would have no bound.
  A refused push would also have uploaded its whole body first.
- **Refuse at once.**
  git doesn't retry a POST, so every push in a short burst would fail.
- **Answer in band with a status report, as objgit and Gitaly do.**
  git would show the reason as `remote unpack failed`.
  margit would have to read the command list for the client's capabilities and write `receive-pack` output itself, and the probe has no command list to answer.
- **Answer 503.**
  git shows the same error, and a proxy may retry a 503 on another pod.
- **Refuse at the `info/refs` GET, where git honors `Retry-After` when `http.maxRetries` is set.**
  The GET reserves nothing, and the POST may reach another pod.
- **No repository turns.**
  Four pushes to one repository could hold every slot while three of them wait for its lock.
  With turns, a slow upload to a repository delays the next push to it on the pod, which the lock would have delayed after spooling.
- **A flag for the wait and the read deadline.**
  Nothing yet shows a deployment needs other values.

## Consequences

- No format or storage contract changes.
  Spec 8 gains the limit, the 429 answer and the 408 answer in the implementation.
- New flag `-max-pushes`, with a test that it changes behavior.
- A push may now wait up to 30 seconds, or fail with 429, where it ran before.
- Tests run real git against an `httptest` server running the handler over the fake store:
    - With one slot held, a push waits and then succeeds when the slot frees.
    - With one slot held for longer than the wait, which a test shortens, `git push` exits 1 and the server answered 429 with `Retry-After`.
    - A large push refused at its probe uploads no body.
    - While a push to one repository holds its slot, a second push to it waits for its turn without a slot, and a push to another repository runs.
    - A body that stalls past the read deadline, which a test shortens, gets 408 and frees its slot.
    - A push whose `receive-pack` runs longer than the read deadline commits, so the deadline was cleared.
    - A stalled body refused with 429 doesn't block the handler.
    - An unauthorized push and a fetch take no slot while every slot is held.
