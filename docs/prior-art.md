# Prior art

margit is written in Go, so it reuses no code from these projects.
It does reuse their designs, and their bug reports tell us what to avoid.

Sources reviewed (December 2026):

- [tobi/walgit](https://github.com/tobi/walgit): README, open issues and PRs
- [Zabaca walgit](https://github.com/Zabaca/zbc/tree/main/packages/cli/templates/apps/walgit): README, `CONTEXT.md`, push path
- [HN discussion](https://news.ycombinator.com/item?id=49420598)
- [tigrisdata/objgit](https://github.com/tigrisdata/objgit): README, storage backend reference, issues and PRs
- Cursor's [Git at any scale](https://cursor.com/blog/git-at-any-scale), which both implementations follow
- [go-gitea/gitea](https://github.com/go-gitea/gitea): merged bug and security fix PRs that change git, authentication, webhook or raw-serving code, and its security advisories
- [gogs/gogs](https://github.com/gogs/gogs): security advisories
- [gitlab-org/gitaly](https://gitlab.com/gitlab-org/gitaly), including Praefect: the 573 of 1,856 commits to housekeeping, object pool, repository removal, Praefect cleanup and storage manager code whose messages read as bug fixes
- [eclipse-jgit/jgit](https://github.com/eclipse-jgit/jgit): the 269 of 657 commits to the DFS backend and file GC whose messages read as bug fixes. Neither project has a GitHub advisory that concerns GC

tobi/walgit, Zabaca walgit and objgit were largely generated with AI tools.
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

## Lessons from Gitea and Gogs

Gitea and Gogs have run Git hosting in production for about ten years.
Their storage is a plain filesystem, so their lessons apply to margit's transports, authentication and serving, not to the WAL.
The sections below come from Gitea's merged fix PRs and the two projects' security advisories, filtered to the code margit has or plans.

### Every route goes through one check

Gitea's most common security fix adds a check that the main route had and a sibling route lacked.
Token scopes were enforced on the API but not on raw, media and attachment downloads ([#37698](https://github.com/go-gitea/gitea/pull/37698)), the archive download ([GHSA-cr4g-f395-h25h](https://github.com/advisories/GHSA-cr4g-f395-h25h)) or the repository home page ([GHSA-cp3q-vrj2-ghhh](https://github.com/advisories/GHSA-cp3q-vrj2-ghhh)).
Gogs served attachments without an authorization check ([GHSA-p9f5-h3rx-j5qw](https://github.com/advisories/GHSA-p9f5-h3rx-j5qw)).
Tokens limited to public resources returned private data from list and search routes ([#32204](https://github.com/go-gitea/gitea/pull/32204), [#37118](https://github.com/go-gitea/gitea/pull/37118)).

margit rules:

- Every HTTP route passes through one authenticate-then-authorize wrapper and declares the action and resource it checks.
  A route that takes no credentials, such as the login endpoints of [ADR 0023](adr/0023-oidc-login.md), is declared anonymous in the same place.
- A test enumerates the router and fails for any route that is neither wrapped nor declared anonymous.
- A list or search route checks `Read` on every item it returns, with the caller's principal and token scopes.

### Disabling must survive a new login

Gitea's OAuth2 callback set an account active whenever the identity provider accepted the login, which undid an administrator's disable ([GHSA-g9g6-qhrc-p3qc](https://github.com/advisories/GHSA-g9g6-qhrc-p3qc), [#38009](https://github.com/go-gitea/gitea/pull/38009)).
Deleting a user left their OAuth grants valid ([#19677](https://github.com/go-gitea/gitea/pull/19677)).
The pre-receive hook cached a per-branch permission result, so a narrowed grant kept allowing pushes ([GHSA-649p-mmhf-85c7](https://github.com/advisories/GHSA-649p-mmhf-85c7)).

`margit-store token revoke -subject` refuses tokens and ID tokens issued before it.
A login through the identity provider a minute later issues a fresh token, so the revocation is a cut-off, not a disable.

margit rules:

- A subject revocation either holds against later logins, or the documentation says that only the identity provider can disable a human.
- No authorization result is cached across requests or across the ref updates of one push.

### A subject names its issuer

Gitea resolved a stale OIDC link to an organization account ([#37875](https://github.com/go-gitea/gitea/pull/37875)).
In margit, a human's subject was `oidc:<sub>` with one configured issuer.
If an operator changed `-oidc-issuer`, a different person with the same `sub` inherited the old subject's revocations and, later, its relationships in OpenFGA.
[ADR 0025](adr/0025-oidc-subject-issuer.md) puts a hash of the issuer in the subject.

margit rule: a subject is bound to its issuer, or `serve` refuses an issuer change until every old subject is revoked ([#173](https://github.com/KimNorgaard/margit/issues/173)).

### Renames keep the authorization of the target

Gitea's redirect from an old user name skipped the visibility check of the renamed target ([#36148](https://github.com/go-gitea/gitea/pull/36148)).

margit rules, for repository rename and transfer (#33):

- A request that follows a rename redirect is authorized against the repository's current org and name.
- A redirect from a name the caller can't read answers exactly as a missing name does.
- Token scopes name `<org>/<repo>`, so a decision is needed on whether a repository renamed into an old name inherits the scopes of tokens issued for that name.

### Git child processes need a reaper

Gitea leaked zombie processes until it set `Setpgid` on git children and reaped the whole process group on cancel ([#16314](https://github.com/go-gitea/gitea/pull/16314), [#19865](https://github.com/go-gitea/gitea/pull/19865), [#39143](https://github.com/go-gitea/gitea/pull/39143)).
Killing the group ends `pack-objects` and the hook process, but they are grandchildren of the server.
Their parent dies first, so they are reparented to PID 1, and Go's `Wait` reaps only direct children.

margit rules:

- Run an init process in the container that reaps orphans.
  The image runs `margit-store` under `tini` ([#172](https://github.com/KimNorgaard/margit/issues/172)).
  A `wait(-1)` loop inside `margit-store` would race with `os/exec`, because it reaps children that `Wait` waits for.
- Every git command sets `WaitDelay`, so `Wait` can't block on a pipe that a surviving child still holds.
- `serve` resolves the `git` binary once at startup and checks its version.

### Judge each ref update on its own

A push that mixes protected and ordinary refs must not let a decision made for one ref apply to another ([GHSA-649p-mmhf-85c7](https://github.com/advisories/GHSA-649p-mmhf-85c7), [#38103](https://github.com/go-gitea/gitea/pull/38103)).

margit rule: admission evaluates every ref update in a push, and one denied update refuses the whole push.

### Raw content

Gitea and Gogs served stored files that ran script on the server's origin, through inline SVG and PDF ([GHSA-ff28-f46g-r9g8](https://github.com/advisories/GHSA-ff28-f46g-r9g8)), missing `nosniff` ([GHSA-px5r-fqj6-r2f8](https://github.com/advisories/GHSA-px5r-fqj6-r2f8)), and a content type taken from client-supplied upload headers ([#39855](https://github.com/go-gitea/gitea/pull/39855)).
Headers set after the body started were silently dropped ([#21833](https://github.com/go-gitea/gitea/pull/21833)).

margit rules, extending the rule under [Smaller gotchas from Zabaca](#smaller-gotchas-from-zabaca):

- margit chooses the content type of raw content, never the file name, sniffing or a client header.
- Raw responses carry `X-Content-Type-Options: nosniff` and `Content-Security-Policy: sandbox`, and anything but `text/plain` is an attachment.
- Security headers are set by middleware before the handler runs, and tests assert them on error responses too.

### Storage API paths and names

- A branch name with a slash made `{ref}/{path}` URLs resolve a different ref than the one requested ([#2096](https://github.com/go-gitea/gitea/pull/2096)).
  margit rule: no Storage API URL puts a ref and a file path in adjacent path segments.
- One crafted file name broke the tree listing for every visitor ([GHSA-3qq3-668m-v9mj](https://github.com/advisories/GHSA-3qq3-668m-v9mj)).
  margit rule: tree entry names are bytes, and one bad name never fails a whole listing.
- CORS handling diverged across routes ([#28587](https://github.com/go-gitea/gitea/pull/28587)).
  margit rule: the Storage API sends no CORS headers unless configured, and never reflects `Origin`.

### Outbound HTTP

Webhooks are operator configuration ([ADR 0024](adr/0024-webhooks.md)), so internal addresses are allowed and server-side request forgery is not a threat yet.
A recurring Gitea bug class will matter once users manage webhooks through the Storage API:

- The private-address check missed ranges such as CGNAT `100.64.0.0/10` ([GHSA-2fcr-jfvc-vgg2](https://github.com/advisories/GHSA-2fcr-jfvc-vgg2), [#38039](https://github.com/go-gitea/gitea/pull/38039)).
- Redirects bypassed the destination check ([#17605](https://github.com/go-gitea/gitea/pull/17605)).
- Configuring a proxy bypassed the check, or applied it to the proxy host ([#20798](https://github.com/go-gitea/gitea/pull/20798), [#32025](https://github.com/go-gitea/gitea/pull/32025)).
- Gogs checked the address once instead of on every delivery ([GHSA-w689-557m-2cvq](https://github.com/advisories/GHSA-w689-557m-2cvq)).

margit rules for user-managed webhooks:

- Check the destination in a `net.Dialer` `Control` hook, against the resolved IP, on every attempt.
- Deny an explicit list of ranges, not only what `net.IP.IsPrivate` returns.
- Follow no redirect, and apply the check to the target address when a proxy is in use.

A panic in a Gitea background goroutine stopped delivery or crashed the process ([#11291](https://github.com/go-gitea/gitea/pull/11291)).
In margit, delivery runs inside the process that serves Git, so a payload that panics the sender would crash-loop every pod that takes its lease.

margit rule: each webhook's delivery loop recovers from a panic, logs it and retries with backoff.

### Rules margit already follows

These Gitea and Gogs fixes match rules margit already has.
Keep them.

- Client-supplied refs and object IDs never reach git's argument list, so a value starting with `-` can't become an option ([#21464](https://github.com/go-gitea/gitea/pull/21464), [GHSA-2grc-qr7q-6m36](https://github.com/advisories/GHSA-2grc-qr7q-6m36), [GHSA-m27m-h5gj-wwmg](https://github.com/advisories/GHSA-m27m-h5gj-wwmg)).
- Every git child runs with `GIT_NO_REPLACE_OBJECTS=1`, so a pushed `refs/replace/` ref can't change what policy reads ([#18979](https://github.com/go-gitea/gitea/pull/18979)).
- `pre-receive` reads its whole input and refuses a malformed line, so input that is too long can't skip the policy check ([GHSA-vhq7-fwwh-7hjf](https://github.com/advisories/GHSA-vhq7-fwwh-7hjf)).
- Git commands run during `pre-receive` see the quarantined objects ([#31778](https://github.com/go-gitea/gitea/pull/31778)).
- Push options are not advertised and change no setting ([GHSA-8p9h-49rc-qgxj](https://github.com/advisories/GHSA-8p9h-49rc-qgxj)).
- One parsed service name decides both the authorization check and the git command that runs, so a read check can't admit receive-pack ([GHSA-wmfg-5p4h-5fw3](https://github.com/advisories/GHSA-wmfg-5p4h-5fw3)).
- The hook process writes nothing to stdout, which carries the Git protocol ([#25537](https://github.com/go-gitea/gitea/pull/25537)).
- Tokens are never read from the query string ([#28390](https://github.com/go-gitea/gitea/pull/28390)).
- External URLs come from `-public-url`, never from `X-Forwarded-*` headers ([GHSA-v8f2-2ghq-9whv](https://github.com/advisories/GHSA-v8f2-2ghq-9whv)).

## Lessons from Gitaly and JGit

Gitaly is GitLab's Git storage service, and Praefect replicates it.
JGit's DFS backend stores packs in a distributed file system.
Both repack and delete objects while other processes push and fetch, which is what margit's compaction and GC do (#21).
The sections below come from their commits that fix housekeeping, repository removal and GC, filtered to mechanisms that margit's bucket layout can hit.

### Garbage needs a grace period from its last possible use

git writes objects first and makes them reachable with a later ref update.
Gitaly ran `git prune` without git's two-week grace period and deleted objects that a running push had written but not yet referenced ([a58c4be9](https://gitlab.com/gitlab-org/gitaly/-/commit/a58c4be99317)).
JGit deleted young pack files and packs that a push was still inserting ([6b65adca](https://github.com/eclipse-jgit/jgit/commit/6b65adca2d50), [fde7a271](https://github.com/eclipse-jgit/jgit/commit/fde7a271a4f9)).
It also built its delete list first, and a push referenced an object on the list before the delete ran ([4ddd4a3d](https://github.com/eclipse-jgit/jgit/commit/4ddd4a3d1b38)).
Praefect's cleaner removed repositories that were still being created, until it waited a day ([e842c0b3](https://gitlab.com/gitlab-org/gitaly/-/commit/e842c0b37ca6)).

margit rules:

- GC deletes an object only when it has been unreferenced for longer than the retention window, counted from the last moment a writer could still reference it.
- An orphan upload's clock starts at its upload.
  Every writer that uploads before its commit point (push, compaction, repository create) refuses to send the commit point once a fixed time, well below the window, has passed since its first upload.
  A writer that stalls past that time can't make an old orphan live again.
- A pack that compaction replaced was live until the replacing manifest landed, so its clock starts at that compaction, not at the pack's own upload.
  Compaction records the replaced packs in an object it uploads, and GC judges them by that object's `LastModified`.

### Compaction keeps every object

JGit skipped storing an object that already existed in a garbage pack, then deleted that pack, and the ref that pointed at the object broke ([c4d73fb7](https://github.com/eclipse-jgit/jgit/commit/c4d73fb7cc2b)).
Gitaly's repack left unreachable loose objects outside the new pack, with no guarantee that the objects they depend on still existed ([9e7d55da](https://gitlab.com/gitlab-org/gitaly/-/commit/9e7d55da1c63)).
Unreachable objects that Gitaly moved into cruft packs were then never pruned ([bd98b50c](https://gitlab.com/gitlab-org/gitaly/-/commit/bd98b50cd249)).

margit rules:

- A push checks connectivity only against the packs the manifest names, because the cache holds nothing else.
- Compaction writes every object of every live pack into its new pack, reachable or not.
- Unreachable objects stay until purge (#147) removes them, so a repository never shrinks below what was pushed to it.

### Maintenance publishes through the same CAS as pushes

Gitaly's housekeeping published its result without the publish lock that pushes take, and failed whenever a push moved the pointer first ([936fb81c](https://gitlab.com/gitlab-org/gitaly/-/commit/936fb81c0954)).
Two housekeeping runs on one repository deleted objects incorrectly, until a lock serialized them ([c83f0005](https://gitlab.com/gitlab-org/gitaly/-/commit/c83f00059e68)).

margit rules:

- Compaction CASes the manifest it read.
  When a push wins first, compaction reads the new manifest and, if every pack it repacked is still live, replaces only those packs and CASes again, a bounded number of times.
  A compaction that always lost to pushes would never run on a busy repository.
- Correctness never depends on the maintenance lease.
  The manifest CAS picks one compaction, and GC deletes only by the rules in this file, so two runs at once waste work but lose no data.

### Readers keep working while packs are replaced

JGit deleted packs that its in-memory pack list still named, and readers failed on missing files ([ac8d7838](https://github.com/eclipse-jgit/jgit/commit/ac8d7838f0ca)).
A transient I/O error dropped a pack from that list until the process restarted ([27ee3342](https://github.com/eclipse-jgit/jgit/commit/27ee3342136a)).
A reader that listed the pack directory took a repack's temporary file for a live pack ([f026c19a](https://github.com/eclipse-jgit/jgit/commit/f026c19a054a)).

margit rules:

- A pack the previous manifest named stays in the bucket for the whole retention window, so a pod that reconciles to that manifest can still download it.
- A failed reconcile leaves the cache with no snapshot, and the next request starts again from the manifest.
- Compaction builds its repository under `<cache-dir>/.run/`, never inside a cached repository.
  `serve` recreates `.run/` at startup, so a crash leaves nothing behind.

### Cleanup deletes only what it recognizes

Gitaly deleted every file named `tmp_*` under the repository, including a loose ref named `tmp_branch` ([e26441b5](https://gitlab.com/gitlab-org/gitaly/-/commit/e26441b5b0ab)).
A later cleanup matched the wrong prefix and never deleted its temporary directories ([21471143](https://gitlab.com/gitlab-org/gitaly/-/commit/21471143ce80)).
JGit deleted a pack's index, failed to delete the pack, and never tried again ([8da93922](https://github.com/eclipse-jgit/jgit/commit/8da939221c2e)).

margit rules:

- GC parses every listed key against the exact [bucket layout](spec/03-bucket-layout.md), with `ulid.Valid` for IDs and upload names and 32 lowercase hex characters for probe IDs, and leaves every other key alone.
- GC judges each key on its own on every run, so a `.pack` without its `.idx` is still found, and a failed delete is retried on the next run.

### A repository is unnamed only when nothing names it

Praefect renamed a repository on disk before it renamed its metadata, and a background verifier that ran in between deleted the live repository's record ([7462739f](https://gitlab.com/gitlab-org/gitaly/-/commit/7462739f477a)).

margit rules:

- GC removes `repos/<id>/` only when its newest object is older than the retention window, no name claim or redirect names `<id>`, and its manifest holds no pending rename.
- Rename and transfer (#33) keep `<id>` named at every step.

### Rules margit already follows

- A commit record is written only after the objects it names are durable ([6637de38](https://gitlab.com/gitlab-org/gitaly/-/commit/6637de3889fe)).
- Ref updates check the old value, so concurrent writers can't overwrite each other ([6ca7f686](https://gitlab.com/gitlab-org/gitaly/-/commit/6ca7f686f684)).
- A directory is removed only after every process that uses it has finished, so a cache is rewritten only under its exclusive lock ([c0de8f75](https://gitlab.com/gitlab-org/gitaly/-/commit/c0de8f75a95a)).

## Adding lessons

Collect lessons for one subsystem just before its ADR is written.
A lesson can then change the design cheaply, before an accepted ADR or shipped code has to change.
The table lists the subsystems whose lessons are still to be collected.

| Subsystem | Sources |
|---|---|
| Repository rename and transfer (#33) | Gitea |
| Ref policy, signatures, CODEOWNERS, status checks (phase 3) | Gitea |
| SSH transport (#45), Git LFS (#48) | Gitea, Gogs and Forgejo security advisories |

Forgejo's tracker mostly repeats Gitea's, so use only its advisories.

1. Fetch the source's merged bug-fix and security PRs with their changed file paths, and its security advisories.
   Merged fixes are confirmed bugs, and open issues are not.
1. Keep the PRs that change code paths of the subsystem.
1. Triage with a small model.
   Keep an item only if its mechanism could happen in margit, and describe that mechanism in one sentence.
1. Group the kept items into classes by mechanism.
   Classify against a fixed list instead of comparing items with each other, so the cost grows linearly.
1. Check each class against the ADRs, specs and code with a larger model, with a verdict of covered, partly, not covered or n/a, and file:line evidence.
1. Have a human review the classes that aren't covered.
   Add a section to this file with the rules they imply, and file issues for gaps in shipped code.
1. Remove the subsystem's row from the table above in the same pull request.

The scripts for these steps are not kept in the repository.

## Scope this rules out

tobi/walgit and objgit spend much of their complexity on repositories larger than the machine (remote reader, history pack, packfile URIs, a custom pack format).
margit targets many small and medium repositories, so a repository must fit on a pod's disk.
That cuts the largest part of tobi's design.
