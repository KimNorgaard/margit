# 0045. Reuse the lookup snapshot and cache name claims

- Status: accepted, the sentence "Steps 2 and 3 of `Read` in ADR 0016 don't change", only for step 3, superseded by [0123](0123-queued-cache-reads.md)
- Date: 2026-12-14
- Feature: Stateless pods, disposable cache (phase 1), upkeep in [#292](https://github.com/KimNorgaard/margit/issues/292)
- Supersedes: the `Read` signature and step 1 of `Read` in [0016](0016-local-cache.md)

## Context

A fetch that finds nothing new costs 8 store GETs, one after another ([performance](../performance.md#fetches)).
At 20 ms per GET they take about 160 ms of a 281 ms fetch.
`git fetch` sends three HTTP requests, because git sends the credentials in a remote URL only after a 401.
The first request is anonymous, `GET info/refs` with credentials follows, and `POST git-upload-pack` runs `ls-refs`.
Each request reads the name claim and the manifest in `lookup` before it authorizes ([Spec 8](../spec/08-git-http.md), section 3), and the two authorized requests read the manifest again in `cache.Read` ([ADR 0016](0016-local-cache.md)).
That makes 3 claim GETs and 5 manifest GETs.
The count comes from logging store keys in `TestPerfFetch` at commit `7f239ce`, which read claims and manifests in a ratio of about 3 to 5.
The order of the first requests also matched an anonymous request followed by an authenticated one.
No `GIT_TRACE_CURL` capture was taken.

## Decision

### The cache reads at the caller's snapshot

`Cache.Read` takes the target snapshot from its caller and no longer reads the manifest before it takes the lock:

```go
func (c *Cache) Read(ctx context.Context, repoID string, target manifest.Snapshot, fn func(gitDir string, snap manifest.Snapshot) error) error
```

- `Read` runs `fn` once the files match `target` or a snapshot with a higher `seq`.
  Steps 2 and 3 of `Read` in ADR 0016 don't change.
- `Read` returns an error when `target.Manifest` is nil.
  A zero snapshot would otherwise count as `seq` 0 and match any cached files.
- Reconcile still reads the manifest itself under the exclusive lock, so an old `target` never moves the cache backward.
- Requests without a body pass the snapshot their `lookup` read.
  These are the Smart HTTP advertisements and the storage API reads.
- `POST git-upload-pack` reads the manifest after it has read the request body, and passes that snapshot.
  The client decides when the body ends, so a snapshot read before the body could be served long after the repository turned private ([Spec 8](../spec/08-git-http.md), section 3).
- The served snapshot is never older than the one authorization saw.
  The Smart HTTP recheck still runs on the snapshot `fn` gets ([architecture](../architecture.md#visibility)).

### Pods cache name claims

A new `names.Cache` in `internal/names` maps `<org>/<repo>` to a repository ID:

```go
func NewCache(g objectstore.Getter) *Cache
func (c *Cache) Resolve(ctx context.Context, org, repo string) (repoID string, err error)
```

- `Resolve` returns a cached ID, or calls `names.Read` and caches the ID it returns.
- A missing claim, a read error and a decode error aren't cached.
  A repository created on another pod resolves on its next request.
- Entries never expire, and the map holds only names that exist.
- The Smart HTTP and storage API `lookup` call `Resolve`.
  Code that enumerates or changes repositories (GC, maintenance, the event bridge, create, visibility, default branch, key revocation, storage API verify) keeps reading the claim from the store.

This is correct because a claim is written once at create and never changed or deleted ([Spec 3](../spec/03-bucket-layout.md), section 2).
A feature that changes or deletes a claim must first let a pod detect a stale cached claim from the manifest, which every request already reads.
Until it does, the feature can't ship with the claim cache on.
The requirement covers these cases:

- Rename and transfer ([#33](https://github.com/KimNorgaard/margit/issues/33)).
  A pending name in the manifest isn't enough, because the last step of a rename clears it ([architecture](../architecture.md#organizations-and-repositories)).
  One way is to record the repository's current `<org>/<repo>` in the manifest, and drop a cached claim whose name doesn't match.
- Soft delete (phase 4).
  GC can delete the manifest of a deleted repository, so a cached claim whose manifest read returns not found must be dropped.

A fetch that finds nothing new then costs 4 GETs, once each pod has cached the claim.
Each request reads the manifest once, and the upload-pack `POST` reads it a second time after its body.

## Alternatives

- Revalidate the claim with a conditional GET, as `auth/revocations` does.
  A 304 is still a round trip, and the cost here is latency, not bytes.
- Cache claims with a TTL.
  A transferred name would keep resolving to the repository on every pod until the TTL ran out, and authorization checks the requested `<org>/<repo>`.
  Members of the old organization could read the repository in that window.
- Skip the lookup on the anonymous request.
  An anonymous fetch of a public repository must succeed, so the server needs the visibility before it can answer 401.
- Keep reading the manifest in `cache.Read` and only cache claims.
  A fetch would still cost 5 GETs.
- Reuse the `lookup` snapshot for the upload-pack `POST` too, for 3 GETs.
  A client that stalls its body would be served the public state after the repository turned private.
- Reuse it only when the body arrives within a time bound.
  It adds a setting, and the bound becomes how long a private repository stays readable.
- Cache manifests per pod.
  A fetch could then miss a push that committed before it started.

## Consequences

- The `Cache.Read` contract changes from "a manifest at least as new as the one current when Read was called" to "at least as new as `target`".
  Clients see the same freshness, because every `target` is read in the same request, after the request arrived.
  A push that committed before the request started is still served.
- No storage format or protocol changes.
  The change isn't breaking.
- Spec 3 section 5 and Spec 8 sections 3 and 4.3 change to say that a pod may serve a claim it read earlier while claims are immutable, and that the cache reads at the lookup snapshot.
  `docs/architecture.md` gains the same rule under "Organizations and repositories".
- #33 and soft delete (phase 4) must make stale cached claims detectable from the manifest.
- Tests:
    - a `names.Cache` test against the `objectstore/fake` store that counts GETs
    - a test that it doesn't cache a missing claim
    - a cache test that an older `target` serves the newer files without a reconcile
    - a cache test that a zero `target` is refused
    - a `TestTurnedPrivate` case where the repository turns private, with no push after, while an upload-pack body is in flight
    - the existing Smart HTTP recheck tests
    - a `TestPerfFetch` rerun with new rows in `docs/performance.md`
