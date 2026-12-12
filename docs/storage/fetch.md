# Clone and fetch

A clone or fetch is two Smart HTTP requests, the ref advertisement and the `upload-pack` negotiation.
Both resolve the name to a repository ID, bring the pod's local cache up to the current manifest, and run `git upload-pack` on the cache.

## Request path

```mermaid
sequenceDiagram
  participant client as git client
  participant h as smarthttp handler
  participant authz as Authorize
  participant bucket as Bucket
  participant cache as cache.Cache
  participant git as git upload-pack
  client->>h: GET /{org}/{repo}/info/refs?service=git-upload-pack
  h->>h: route, names.CheckOrg, names.CheckRepo
  h->>authz: Authorize(r, org, repo, Read)
  authz-->>h: DenyAll returns ErrUnauthenticated
  Note over h: 401 today, the rest runs only in tests
  h->>bucket: names.Read: Get names/<org>/<repo>
  h->>cache: Cache.Read(repoID, fn)
  cache->>bucket: manifest.Read, then reconcile if needed
  cache->>git: fn: --stateless-rpc --advertise-refs
  git-->>h: advertisement, buffered
  h-->>client: advertisement, with a service header unless v2
  client->>h: POST /{org}/{repo}/git-upload-pack
  Note over h,cache: same route, Authorize, names.Read and Cache.Read
  h->>git: --stateless-rpc, body as stdin
  git-->>client: pack, streamed
```

- Authorization runs before `names.Read`, so a refused client can't tell whether a repository exists.
  A missing claim gives 404.
- The advertisement is sent only after git exits 0.
  A failed `upload-pack` gives 500, never an empty advertisement.
- A POST body must be `application/x-git-upload-pack-request`, may be gzip, and may hold 10 MiB before and after decompression.
- `gitexec.Command` builds git's environment from scratch, runs git in its own process group, and kills the group when the request context ends.
- Once the response has started, a git failure aborts the connection with `http.ErrAbortHandler`.

## Cache.Read and reconcile

```mermaid
flowchart TD
  target["manifest.Read: target"] --> rlock["RLock"]
  rlock --> cur{"cached snap has target's version<br/>or a higher seq?"}
  cur -->|yes| run["run fn, RUnlock"]
  cur -->|no| lock["RUnlock, Lock"]
  lock --> read["manifest.Read"]
  read --> same{"same version as cached snap?"}
  same -->|no| dl["download missing packs,<br/>.pack then .idx"]
  dl --> prune["prune, write config,<br/>packed-refs, HEAD"]
  prune --> unlock["Unlock"]
  same -->|yes| unlock
  unlock --> rlock
```

- The cache holds one bare repository per ID at `<cache-dir>/<id>.git`, and one `sync.RWMutex` per ID in a map that only grows.
- Reconcile reads the manifest itself under the exclusive lock, so a request that read an older manifest can't move the cache backward.
- Reconcile forgets the cached snapshot before it changes files, so a failure leaves the cache marked as matching nothing.
- Each pack file is written to a temporary file, checked against the manifest's size and SHA-384, and renamed into place as `objects/pack/pack-<ulid>.pack` or `.idx`.
  A mismatch returns `cache.ErrCorrupt`.
- `prune` deletes everything outside the layout, such as packs the manifest no longer names, loose refs and quarantine directories a killed `receive-pack` left.
- `packed-refs` and `HEAD` come from `Manifest.refs` and `Manifest.default_branch`.
- Fetch reads the manifest, the claim and the packs.
  It doesn't read WAL entries or check signatures.

## Related

- [ADR 0016](../adr/0016-local-cache.md) and [ADR 0017](../adr/0017-clone-and-fetch.md).
- [architecture.md, local cache](../architecture.md#local-cache).
