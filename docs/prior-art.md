# Prior art

margit is written in Go, so it reuses no code from these projects.
It does reuse their designs, and their bug reports tell us what to avoid.

Sources reviewed (December 2026):

- [tobi/walgit](https://github.com/tobi/walgit): README, open issues and PRs
- [Zabaca walgit](https://github.com/Zabaca/zbc/tree/main/packages/cli/templates/apps/walgit): README, `CONTEXT.md`, push path
- [HN discussion](https://news.ycombinator.com/item?id=49420598)
- [tigrisdata/objgit](https://github.com/tigrisdata/objgit): README, storage backend reference, issues and PRs
- Cursor's [Git at any scale](https://cursor.com/blog/git-at-any-scale), which both implementations follow

All three implementations were largely generated with AI tools.
Treat their design documents as claims, not as verified behavior.

## The implementations

| | tobi/walgit | Zabaca walgit | objgit |
|---|---|---|---|
| Language | Rust | TypeScript (Bun) | Go |
| Runtime | Single binary, any host | Cloudflare Worker + Container + Durable Objects | Single binary, Kubernetes manifests |
| Git protocol | Own receive-pack (gix), upstream `git` for upload-pack | `git http-backend` for both, push path in hooks | go-git with its own index-pack and a forked upload-pack |
| Commit point | CAS on `manifest.pb` | CAS on `index.json` | Ref writes after pack uploads finish. Readers find packs by LIST |
| Log entry keys | `log/<seq>.pb`, one key per sequence slot | Content-addressed by sha256, ULID in key | No WAL. Packs content-addressed (`packs/<sha256>.bin` + `.cue`) |
| Failed CAS | Deletes its log segment inline | Leaves the pack, GC finds orphans by diffing the prefix | Leaves sealed packs, no ref points at them |
| Events | WAL-tailing bridge with durable cursor | Fired from `post-receive`, dropped on restart | Signed webhooks from hooks, protobuf schema |
| Push policy | Per-repo `policy.json` | Size caps, signer lists | Sandboxed hook scripts (WASM shell), push concurrency limit |
| Provenance | Log history | Push certificates, latest signer per ref | None |
| Large repos | Remote reader, history pack, packfile URIs | Not addressed | Own pack format, one ranged GET per object, bounded-memory ingest |
| Formal model | TLA+ specs (CI broken, #71) | None | None |
| Authentication | Static tokens, OIDC | Scoped tokens | None |

### What margit takes

- From Zabaca: running pushes through the `git` binary with hooks, orphan GC by diffing, a grace period before deletion, and push certificates.
  margit does the whole push in `pre-receive` instead of splitting it across two hooks (see [below](#one-hook-not-two)).
- From tobi: the WAL-tailing event bridge with a durable cursor, checkpoints for cold start, leases for maintenance, the conditional-GET read path, and a fault-injecting store in tests.
- From objgit: LFS transfers through presigned URLs, a protobuf schema for events, a push concurrency limit, and gated tests that use the real AWS SDK and real git clients against a real store.

## Lessons from open issues and PRs

### A 412 does not mean you lost

The S3 and GCS SDKs retry conditional PUTs.
When a CAS lands but its reply is lost, the retry gets a 412 from the writer's own successful write. tobi/walgit treated every 412 as a lost race and deleted the log segment that the committed manifest pointed at.
That corrupted the repository for every later reader ([#103](https://github.com/tobi/walgit/pull/103), [#104](https://github.com/tobi/walgit/pull/104)).
The same bug made a pod give up a lease it actually held ([#114](https://github.com/tobi/walgit/pull/114)).

margit rules:

- Disable SDK retries on conditional writes.
  margit retries them itself.
- Treat a 412 or a timeout as unknown, not as lost.
  Read the object back and look for this writer's unique token.
- Never delete an uploaded object because a CAS failed.
  GC removes it later.

### Never reuse an object key

After a committed segment was deleted, a stale writer could write its own uncommitted entry under the freed `log/<seq>.pb` key.
A later replay applied it, and a checkpoint made it permanent ([#113](https://github.com/tobi/walgit/pull/113)).

margit rules:

- Every uploaded object gets a fresh ULID in its key and is never overwritten.
  A pure content hash isn't enough: a retry of the same pack would reuse an orphan's key, and GC could delete it after the retry commits.
- The manifest records each object's size and hash, and readers verify both.

### Compaction must not outrun consumers

A checkpoint folded log entries before the event bridge had read them, so webhooks for those pushes were never sent ([#107](https://github.com/tobi/walgit/pull/107), [#109](https://github.com/tobi/walgit/pull/109), [#112](https://github.com/tobi/walgit/pull/112)).
One of the bugs was a check-then-use race.
The bridge took its bounds from one manifest and then read the log through a newer one.

margit rules:

- Compaction deletes nothing.
  GC deletes only objects older than the retention window, so a consumer can read every entry inside it through the checkpoint chain.
- A consumer that lags beyond the retention window resyncs by diffing ref snapshots and emits synthetic events.
- Every margit operation reads through one manifest snapshot.

### Check connectivity on every push

An empty pack with a ref update pointing at a missing object was accepted, because tobi/walgit's own receive-pack skipped the connectivity check when no objects were ingested ([#37](https://github.com/tobi/walgit/issues/37)).
Upstream `git receive-pack` always checks.
This supports keeping the `git` binary on the push path.

### Prove the backend supports CAS

- One S3-compatible store compares entity tags strictly, so unquoted ETags would fail every CAS ([#106](https://github.com/tobi/walgit/pull/106)).
- Alibaba OSS rejects conditional `PutObject` entirely ([#67](https://github.com/tobi/walgit/issues/67)).
- tobi/walgit released leases on S3 with HEAD, compare, then DELETE, so a stale owner could delete a lease that another pod had just acquired ([#8](https://github.com/tobi/walgit/pull/8)).
  Its code claimed S3 has no conditional deletes, but S3 has supported `If-Match` on `DeleteObject` since September 2025.
  The tests passed because the in-memory store made conditional deletes atomic, which the S3 code path did not.

margit rules:

- Run a CAS probe at startup and refuse to start if the store fails it.
- Run a contract test suite against every supported backend.
- Don't support stores without conditional writes.
- Make every mutation of a contended object a conditional write, and never delete contended objects.
  A lease is released by a conditional write that marks it free.
  This needs no conditional delete, which not every S3-compatible store supports.
- Never check and then act.
- Keep the in-memory test store no stronger than the weakest supported backend, and run the same contract tests against it and against real stores.

### Configuration that does nothing

Nine open issues report configuration keys that are parsed and then ignored ([#75](https://github.com/tobi/walgit/issues/75)–[#83](https://github.com/tobi/walgit/issues/83)).
One PR adds failing on unknown overrides ([#100](https://github.com/tobi/walgit/pull/100)).

margit rule: reject unknown keys, and give every key a test that shows it changes behavior.

### Per-repo policy alone is not enough

A new repository has no policy until someone writes one, so it allows everything, and writing that policy races the first push ([#98](https://github.com/tobi/walgit/pull/98)).

margit rule: a host baseline policy applies to every repository.
Repository policy can add restrictions but never remove the baseline's.

### Operators want to put a proxy in front

Kubernetes users already authenticate and authorize at an Envoy/Istio edge and want the Git server to trust it ([#94](https://github.com/tobi/walgit/issues/94), [#96](https://github.com/tobi/walgit/pull/96)).
The review thread shows the risks: a mode that trusts headers turns into "everyone is admin" if anything else can reach the port.

margit rule: trusted-proxy authentication is a later `authn` implementation.
It requires mTLS or a shared secret, and it never grants more than the proxy asserts.

### go-git is not enough for pack work

objgit is the one Go implementation, and it shows what building on go-git costs:

- Pushing golang/go used more than 21 GiB of heap and never finished, because go-git keeps every inflated base and resolved delta until a pack parse ends ([#22](https://github.com/tigrisdata/objgit/issues/22)).
  The fix was objgit's own index-pack ([#25](https://github.com/tigrisdata/objgit/pull/25)).
- A stored delta chain of exactly 50 links didn't read back, and git creates such chains by default (#25).
- Shallow fetches over HTTP needed a fork of go-git's upload-pack ([#29](https://github.com/tigrisdata/objgit/pull/29)).
- go-git's storers trust the hash an object claims and store it without checking. objgit recomputes it on every write.

This is the strongest argument for keeping the `git` binary on the pack path.
In Go, the alternative means maintaining your own index-pack and upload-pack.

### Readers must not discover objects by listing

A push updated a ref, but fresh readers then failed to fetch its commit with "object not found", over both HTTP and SSH ([#28](https://github.com/tigrisdata/objgit/issues/28)).
Readers built their pack index by listing `packs/*.cue`.
The fix re-lists on a miss with a backoff, and the root cause is still unknown.
A review comment adds that the index (`.cue`) could become visible before the pack data (`.bin`).

margit rules:

- Readers find packs only through the manifest.
  Only GC uses LIST.
- Uploads finish in order: pack data, then its index, then the manifest CAS.

### aws-sdk-go-v2 defaults break some S3-compatible stores

aws-sdk-go-v2 sends aws-chunked uploads with a trailing CRC32 by default, and some S3-compatible stores mishandle them ([#5](https://github.com/tigrisdata/objgit/pull/5)).

margit rule: set `RequestChecksumCalculation` to `when_required`, and cover it in the backend contract tests.

### What margit leaves out from objgit

- Hook scripts running in a sandbox on the server.
  External admission webhooks and event webhooks cover the same needs without an execution environment inside margit.
- One bucket per repository, keyed by the client's credential.
  It runs into bucket quotas and ties authentication to storage credentials.
- LFS deduplication across repositories.
  Shared objects need GC that counts references, the same problem forks have.

### One hook, not two

This lesson comes from a design review of margit, not from an issue tracker.
Zabaca's walgit uploads the pack in `pre-receive` and does the manifest CAS in `reference-transaction`, and margit's first design copied that.
It doesn't hold:

- git moves the quarantined objects into the repository right after `pre-receive` succeeds, before any ref transaction.
  A push that then loses the CAS leaves its objects in the pod's cache but not in the bucket, and a later push can pass git's connectivity check against them.
- Without `--atomic`, git runs one ref transaction per ref, so `reference-transaction` fires once per ref and one push becomes several CAS writes.
- Pushes under `receive.unpackLimit` (100 objects by default) arrive as loose objects, not as a pack.

margit rules:

- Do the CAS in `pre-receive`, for all ref updates at once, while the objects are still in quarantine.
- Set `receive.unpackLimit=1` and allow WAL entries that only move refs.
- Remove `receive.deny*` rules, so git never rejects an update that is already durable.

### Smaller gotchas from Zabaca

- Push certificates over Smart HTTP need `receive.certNonceSlop`, and with stateless pods, a `receive.certNonceSeed` shared by every pod and the same cache path for each repository.
  A push is two HTTP requests, so with git's default of zero, almost every signed push reports a stale nonce.
- A read of a repository with no refs has to be answered by margit, not by `git upload-pack`.
  With `push.negotiate`, the first push to an empty repository otherwise prints `fatal:` before succeeding.
- Raw file content is served as `text/plain` with `nosniff`, or as an attachment.
  A pushed `index.html` served as HTML from margit's own origin is stored XSS.

### Claims in documentation

HN commenters went after "consensus" (it is a CAS), "no database" (S3 is one) and "no state that matters". margit's docs state the mechanism plainly.

## Scope this rules out

tobi/walgit and objgit spend much of their complexity on repositories larger than the machine (remote reader, history pack, packfile URIs, a custom pack format).
margit targets many small and medium repositories, so a repository must fit on a pod's disk.
That cuts the largest part of tobi's design.
