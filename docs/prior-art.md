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
- Merged SSH fixes and security advisories from [gogs/gogs](https://github.com/gogs/gogs) and [Forgejo security announcements](https://codeberg.org/forgejo/security-announcements)
- [gitlab-org/gitaly](https://gitlab.com/gitlab-org/gitaly), including Praefect: the 573 of 1,856 commits to housekeeping, object pool, repository removal, Praefect cleanup and storage manager code whose messages read as bug fixes
- [eclipse-jgit/jgit](https://github.com/eclipse-jgit/jgit): the 269 of 657 commits to the DFS backend and file GC whose messages read as bug fixes. Neither project has a GitHub advisory that concerns GC
- [cli/cli](https://github.com/cli/cli) (`gh`), [gitlab-org/cli](https://gitlab.com/gitlab-org/cli) (`glab`) and [gitea/tea](https://gitea.com/gitea/tea): fixes to authentication, configuration, host and HTTP client code, and `gh`'s security advisories
- [git-ecosystem/git-credential-manager](https://github.com/git-ecosystem/git-credential-manager): fixes to its core library and its security advisories
- [git/git](https://github.com/git/git): security advisories that concern credential helpers
- Merged fixes and security advisory titles from the [OpenTelemetry Go SDK and exporters](https://github.com/open-telemetry/opentelemetry-go) and [Go contrib](https://github.com/open-telemetry/opentelemetry-go-contrib)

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

- Compaction deletes nothing, and GC never deletes a committed entry or a checkpoint on the chain ([ADR 0029](adr/0029-compaction-and-gc.md)).
  A consumer however far behind reads every entry through the checkpoint chain.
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
With accounts on, a [suspension](adr/0083-account-suspension.md) also refuses later logins.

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
  The web UI's image route is the exception: it picks from five image types by signature, or by the extension for SVG ([ADR 0111](adr/0111-repository-images.md)).
  Its raw route follows this rule ([ADR 0116](adr/0116-raw-files.md)).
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
- A review index node was live until the commit that replaced it landed, so its clock starts at the first observation whose tree doesn't name it ([ADR 0094](adr/0094-review-node-retention.md)).
  GC deletes an observation only after a pass that judged every node by it or by a newer one, and deletes the one it used last.
  A node of an abandoned enable was never live, so its clock starts at its upload like that of any orphan.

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
- GC judges a `.pack` and its `.idx` each on its own on every run, so one without the other is still found, and a failed delete is retried on the next run.

### A repository is unnamed only when nothing names it

Praefect renamed a repository on disk before it renamed its metadata, and a background verifier that ran in between deleted the live repository's record ([7462739f](https://gitlab.com/gitlab-org/gitaly/-/commit/7462739f477a)).

margit rules:

- GC removes `repos/<id>/` only when its newest object is older than the retention window, no name claim or redirect names `<id>`, and its manifest holds no pending rename.
- Rename and transfer (#33) keep `<id>` named at every step.

### Rules margit already follows

- A commit record is written only after the objects it names are durable ([6637de38](https://gitlab.com/gitlab-org/gitaly/-/commit/6637de3889fe)).
- Ref updates check the old value, so concurrent writers can't overwrite each other ([6ca7f686](https://gitlab.com/gitlab-org/gitaly/-/commit/6ca7f686f684)).
- A directory is removed only after every process that uses it has finished, so a cache is rewritten only under its exclusive lock ([c0de8f75](https://gitlab.com/gitlab-org/gitaly/-/commit/c0de8f75a95a)).

## Lessons from Git CLIs and credential helpers

`gh`, `glab` and `tea` log in to a server, store tokens, refresh them and act as git credential helpers, as `margit` does ([ADR 0040](adr/0040-cli-commands-and-client.md), #30).
Git Credential Manager is a credential helper used by many Git clients.
The sections below come from their fixes to authentication, configuration and credential code, and from `gh`'s and git's security advisories, filtered to mechanisms the margit CLI can hit.

### A token goes only to its own host

`gh` used one HTTP client for every host, so the token for github.com reached other hosts ([1f927320](https://github.com/cli/cli/commit/1f927320c)).
It also sent the token to TUF mirrors, a CDN and blob storage ([GHSA-8xvp-7hj6-mcj9](https://github.com/advisories/GHSA-8xvp-7hj6-mcj9)).
`gh` told git to ask its helper for any host, and the helper answered unknown hosts with the token from an environment variable, so a submodule on another host received it ([GHSA-jwcm-9g39-pmcw](https://github.com/advisories/GHSA-jwcm-9g39-pmcw)).
`glab` attached an environment token to whichever host the client was set to ([!3896](https://gitlab.com/gitlab-org/cli/-/merge_requests/3896)).
Credential lookups matched through more than one pattern ([1fe14c95](https://github.com/cli/cli/commit/1fe14c956)), matched entries without the required namespace prefix ([GCM #1328](https://github.com/git-ecosystem/git-credential-manager/pull/1328)), or dropped the port ([GCM #825](https://github.com/git-ecosystem/git-credential-manager/pull/825)).
A host in another case was stored under another key ([gh #6999](https://github.com/cli/cli/pull/6999)), and `glab auth login` ignored `--host` ([!3829](https://gitlab.com/gitlab-org/cli/-/merge_requests/3829)).
The helper and `auth status` ignored the environment token and used the stored one ([gh #3009](https://github.com/cli/cli/pull/3009), [gh #2521](https://github.com/cli/cli/pull/2521)), and `glab` ran its refresh logic on an environment token.

margit rules:

- One normalizer turns every host value into `scheme://host[:port]`.
  It lowercases the host, drops a default port, and refuses userinfo, a path, a query and a fragment with exit 2.
  It accepts `http` only for a loopback address, as [ADR 0040](adr/0040-cli-commands-and-client.md) requires.
  The token store, the credential helper and `credential.<url>.helper` all use that key, and match it exactly.
- Requests to the IdP use their own HTTP client, which never carries a margit token.
- One resolver gives the token for a host to API calls, `auth status` and the credential helper.
  `MARGIT_TOKEN` wins in all three, applies only to the targeted host, and is never refreshed or stored.

### The credential helper parses like git

A carriage return in a remote URL split one credential-protocol line in two, and Git Credential Manager returned the credential of another host ([GHSA-86c2-4x57-wc8g](https://github.com/advisories/GHSA-86c2-4x57-wc8g)).
git fixed the same class for newlines and carriage returns ([GHSA-qm7j-c969-7j4q](https://github.com/advisories/GHSA-qm7j-c969-7j4q), [GHSA-r5ph-xg7q-xfrp](https://github.com/advisories/GHSA-r5ph-xg7q-xfrp)).
A request without a host made helpers that matched loosely return any stored credential ([GHSA-hjc9-x69f-jqj7](https://github.com/advisories/GHSA-hjc9-x69f-jqj7)).
`gh` didn't handle `erase`, so a token the server had rejected stayed stored ([gh #6805](https://github.com/cli/cli/pull/6805)), and `glab` failed on `store` and `erase` instead of ignoring them ([!2458](https://gitlab.com/gitlab-org/cli/-/merge_requests/2458)).
`glab` returned an expired token without refreshing it ([!2485](https://gitlab.com/gitlab-org/cli/-/merge_requests/2485)), and printed a credential other than the one it had resolved.
`gh` configured itself by bare name, so git found the helper through `PATH` ([gh #3075](https://github.com/cli/cli/pull/3075)), and `glab`'s setup replaced other tools' helper entries ([!3688](https://gitlab.com/gitlab-org/cli/-/merge_requests/3688)).

margit rules:

- The helper splits its input on `\n` only, and refuses input with a carriage return, a NUL or another control character.
- A request without both `protocol` and `host` gets no answer.
- `get` refreshes a token near expiry before it answers, and prints the token it resolved to git on stdout.
- `erase` drops the access token of that host and keeps the refresh token, so the next `get` refreshes.
  The refresh token is never sent to git, so it isn't one of the credentials git asks the helper to erase.
  A subject revocation doesn't depend on `erase`, because a revoked human gets a new token through the IdP either way ([Disabling must survive a new login](#disabling-must-survive-a-new-login)).
  `store` does nothing and exits 0.
- `auth setup-git` writes the absolute path of `margit` and replaces only the entry for its own host.

### A refresh never loses the login

An IdP that rotates refresh tokens spends the old one on use.
`gh` and `glab` refreshed before they knew they could store the result, so a failed write lost the login ([gh #15310](https://github.com/cli/cli/pull/15310), [gh #14845](https://github.com/cli/cli/pull/14845), [!3759](https://gitlab.com/gitlab-org/cli/-/merge_requests/3759)).
`gh` swallowed a storage error after a refresh ([gh #15178](https://github.com/cli/cli/pull/15178)), and Git Credential Manager stored the old refresh token instead of the new one ([GCM #1838](https://github.com/git-ecosystem/git-credential-manager/pull/1838)).
A re-login in `glab` dropped the refresh token ([!3612](https://gitlab.com/gitlab-org/cli/-/merge_requests/3612)) or kept fields of the previous method.
When two processes refreshed at once, `gh` discarded the login the other process had just saved ([gh #15159](https://github.com/cli/cli/pull/15159)).
`glab` kept sending a refresh token the IdP had rejected ([!4242](https://gitlab.com/gitlab-org/cli/-/merge_requests/4242)), refreshed only after expiry ([!3908](https://gitlab.com/gitlab-org/cli/-/merge_requests/3908)), and misread expiry times with a numeric offset.

margit rules:

- The CLI checks that it can write the store before it spends a refresh token.
- It stores a new refresh token whenever the IdP returns one, and never swallows a storage error.
- A login replaces the whole entry of its host.
- A refresh runs a fixed margin before expiry, and expiry is stored as RFC 3339 in UTC.
- When the IdP rejects a refresh, the CLI reloads the store first, because another process may have refreshed.
  If the refresh token is still the rejected one, it clears it and tells the user to run `margit auth login`.

### The token file is written whole and kept private

`glab` and `tea` read, changed and wrote their config without a lock, so one process overwrote another's refreshed token ([!3678](https://gitlab.com/gitlab-org/cli/-/merge_requests/3678), [!3679](https://gitlab.com/gitlab-org/cli/-/merge_requests/3679), [tea #881](https://gitea.com/gitea/tea/pulls/881)).
`gh` ignored the error from `Close`, which hid a failed write ([gh #7199](https://github.com/cli/cli/pull/7199)).
`glab` treated a failed read as an empty config and overwrote the file, and on Windows it fell back to a write that wasn't atomic.
`tea` wrote its config before the secret store, so a failed secret write left an entry with no token ([tea #1044](https://gitea.com/gitea/tea/pulls/1044)).
`glab` accepted a config file readable by others ([!1546](https://gitlab.com/gitlab-org/cli/-/merge_requests/1546)) and inverted its own permission check, and `tea` created its config group-writable ([tea #856](https://gitea.com/gitea/tea/pulls/856)).
`gh auth status` masked a token by its shape, and printed part of tokens whose shape it didn't expect ([GHSA-cg6r-mpgc-h9mm](https://github.com/advisories/GHSA-cg6r-mpgc-h9mm)).

margit rules:

- Every change to the token file holds an advisory lock for the whole read, change and write.
- A write goes to a temporary file in the same directory with mode 0600, is synced, closed with its error checked, and renamed into place.
- A read or parse error other than a missing file fails the command and never leads to an overwrite.
- With a Docker credential helper, the secret is written before the file that names it.
- The directory is created with mode 0700.
  The CLI refuses to read a token file with any group or other permission bit set.
- No command prints a token or part of one, except `margit admin token issue` and the credential helper's answer to git.
  `logout` deletes the entry from the store that holds it.

### Server text is not trusted on the terminal

`gh` printed escape sequences from server responses, Actions logs and port labels to the terminal ([GHSA-3m3g-3wcr-px46](https://github.com/advisories/GHSA-3m3g-3wcr-px46)), and its debug log skipped the filter its normal output applied ([GHSA-4946-22jg-pg7m](https://github.com/advisories/GHSA-4946-22jg-pg7m)).
git printed control sequences from user names in URLs when it prompted for a credential ([GHSA-hmg8-h7qf-7cxr](https://github.com/advisories/GHSA-hmg8-h7qf-7cxr)).

margit rules:

- Human output, errors and debug logs remove C0 and C1 control characters and escape sequences from every string that comes from the server or the IdP.
- The device flow's `verification_uri` must be an `https` URL without control characters before the CLI prints it.

### Smaller gotchas

- `gh auth status` exited 0 when authentication failed ([gh #9240](https://github.com/cli/cli/pull/9240)).
  margit rule: every authentication failure exits 1.
- `gh` aborted the device flow on an error code it didn't handle ([gh #1583](https://github.com/cli/cli/pull/1583)).
  margit rule: `authorization_pending` keeps polling, `slow_down` adds 5 seconds to the interval, and `access_denied`, `expired_token` and any other error end the login with exit 1 ([RFC 8628, section 3.5](https://www.rfc-editor.org/rfc/rfc8628#section-3.5)).
- `tea`'s HTTP client had no transport timeouts and hung on a stalled server ([tea #1020](https://gitea.com/gitea/tea/pulls/1020)).
  margit rule: the transport sets dial and TLS handshake timeouts, and every request except `margit admin verify` sets a response header timeout.
  Verify answers only when it has read the whole repository, so it gets the connection timeouts and no header timeout.
- `gh` on Windows ran a `git.exe` from the current directory ([GHSA-fqfh-778m-2v32](https://github.com/advisories/GHSA-fqfh-778m-2v32)).
  Go's `exec.LookPath` refuses such a path since Go 1.19 (`exec.ErrDot`), so margit needs no rule of its own.

## Lessons for the web UI

This review covers selected fixes and advisories from Gitea, templ and htmx for the [repository browser](https://github.com/KimNorgaard/margit/issues/53).
The web UI uses neither templ ([dependencies](dependencies.md#rejected-templ)) nor htmx ([ADR 0117](adr/0117-page-updates.md)).
Verdicts and line references are for commit 15321e6.

### Template contexts

templ escaped a sanitized style value twice and broke it ([#1479](https://github.com/a-h/templ/pull/1479)).
Its URL sanitization missed some attributes and name cases ([GHSA-94c2-xg24-pwhv](https://github.com/a-h/templ/security/advisories/GHSA-94c2-xg24-pwhv)), and JavaScript template literals needed `${` escaped ([GHSA-jq3r-rjqp-mwgj](https://github.com/a-h/templ/security/advisories/GHSA-jq3r-rjqp-mwgj)).
Gitea had to fix escaping in several templates ([#29336](https://github.com/go-gitea/gitea/pull/29336)).

margit rules:

- Escape each value once, for its output context, and test hostile names in every template that shows them.
- Build links from trusted routes and encoded path components.
  Validate URL schemes separately from HTML escaping.
- Keep repository data out of inline scripts, event handlers and raw HTML helpers.
- If templ is chosen, pin its generator and runtime to the same version, regenerate on every upgrade, and fail CI on stale output.

**Partly covered.**
The login page uses `html/template` (`internal/authn/oidc/browser.go:27`), but no UI templates exist.
`go.mod:10` and `go.mod:26` pin the protobuf generator and runtime together, and `justfile:251` checks for stale output, but nothing covers templ.

### HTML fragments

A Gitea popup treated a linked raw file as issue markup ([GHSA-wmr3-xg9x-vc55](https://github.com/go-gitea/gitea/security/advisories/GHSA-wmr3-xg9x-vc55)).

margit rules:

- Insert only fragments that margit's UI templates rendered.
  Show repository content as escaped text, or as HTML that `internal/markup` filtered ([ADR 0103](adr/0103-rendered-repository-text.md)).
- Build fragment URLs from trusted routes.
  Authorize every fragment request, even when the parent page already checked access.

**Partly covered.**
Raw files are plain text or attachments (`internal/transport/storageapi/tree.go:129`) with `nosniff` and a CSP sandbox (`internal/transport/storageapi/storageapi.go:257-259`).
Those headers apply to the raw response.
A script that inserts the response into another page loses that protection.
The one script that inserts content, the search for files, takes it only from a full page that the templates rendered and the forge authorized (`internal/transport/webui/assets/menus.js` `find`).
The forge puts repository content into a page as HTML in one place, `internal/transport/webui/format.go`, and only the HTML that `internal/markup` returned.

### Session lifecycle

Gitea chose the logout flow from the account's login type, so password sign-ins on OAuth-linked accounts went to the OIDC end-session endpoint ([#38439](https://github.com/go-gitea/gitea/pull/38439)).

margit rules:

- Keep the login transaction separate from the authenticated session.
  Choose any provider logout from the sign-in method recorded for that session.
- For cookie-authenticated changes, check [CSRF protection](https://cheatsheetseries.owasp.org/cheatsheets/Cross-Site_Request_Forgery_Prevention_Cheat_Sheet.html) on both full-page and fragment requests.
  Test that a logged-out session can no longer fetch a private fragment.

**Not covered.**
`docs/ui.md:4` leaves browser sessions to an ADR.
[ADR 0023](adr/0023-oidc-login.md) and [Spec 9](spec/09-auth.md) cover the login exchange.
The existing cookie holds only login state for 10 minutes (`internal/authn/oidc/browser.go:23`), and the callback shows an access token without starting a session (`internal/authn/oidc/browser.go:132`).

### Browser history

htmx changed history state on page load and interfered with reloads after a POST ([#4067](https://github.com/bigskysoftware/htmx/pull/4067)).

Leave `history.state` alone on page load.
Test reload after a POST and back navigation after logout with a private repository open.
Keep private fragments out of persistent client-side history caches.

**Not applicable yet.**
The only browser script on a page (`internal/transport/webui/assets/menus.js`) leaves history alone, and the login page's CSP blocks scripts (`internal/authn/oidc/browser.go:150`).
The rule applies once the UI has its own history code.

## Lessons for pull requests and reviews

These cases inform the [Forge API](https://github.com/KimNorgaard/margit/issues/50) and [pull requests](https://github.com/KimNorgaard/margit/issues/51).
They come from selected merged Gitea fixes and published advisories.
Verdicts describe commit `dd65b6f`.
The [planned design](planned-design.md) describes intent.
The rules below are cases for the ADR and its tests.

### What an approval covers

Gitea kept an approval after a push undid a later fix on the target branch ([GHSA-55cc-42g6-4gp4](https://github.com/go-gitea/gitea/security/advisories/GHSA-55cc-42g6-4gp4)).
Retargeting a pull request to a protected branch could preserve the review's `official` flag even when the reviewer no longer qualified ([GHSA-w5pg-649r-p6gg](https://github.com/go-gitea/gitea/security/advisories/GHSA-w5pg-649r-p6gg)).

- Bind each approval to the repository ID, full target ref, reviewed head OID and authenticated reviewer.
  Reject a submission from a stale review page instead of applying it to the latest head.
- Test a force push that removes a file from the original change and a retarget that keeps the head unchanged.
  Any future exception for rebases needs to account for changes on both sides of the comparison.

**Partly covered.**
Storage checks the recorded comparison and refuses stale versions ([ADR 0086](adr/0086-approval-attestations.md#approval)).
The [Forge API](spec/14-forge-api.md#625-approving-a-version) requires the reviewer's own comparison on every attempt.
`TestHandlerApprovalAccess` in `internal/forge/pulls` checks a mismatched commit.

### Who can approve

A team and a service account shared a numeric ID in Gitea.
Removing a team review request made the account's approval count as a human review ([GHSA-74jf-6hjp-549c](https://github.com/go-gitea/gitea/security/advisories/GHSA-74jf-6hjp-549c)).

- Keep users, teams and services distinct when checking reviewer eligibility.
  A review request grants no authority.
- Test that an author cannot satisfy an independent review requirement through a second token, a team membership or a repeated submission.
  Count distinct eligible reviewers again at admission.

**Partly covered.**
Only a human account can approve, with its own bearer token through the API or on [storage's page](adr/0091-browser-approval.md) in a browser.
Storage counts [distinct eligible accounts](adr/0086-approval-attestations.md#what-counts-at-merge).
`TestHandlerApprovalAccess` and `TestHandlerApprovalRetry` in `internal/forge/pulls` cover a service caller and a second login.

### Private review data

A reply in Gitea could quote a diff from another repository by naming its review ID ([GHSA-wgx7-537g-xfrg](https://github.com/go-gitea/gitea/security/advisories/GHSA-wgx7-537g-xfrg)).
Draft reviews also appeared in feeds before submission ([GHSA-859w-9wv7-c5x9](https://github.com/go-gitea/gitea/security/advisories/GHSA-859w-9wv7-c5x9)).

- Resolve each review, thread and reply under its repository and pull request before reading or copying any content.
  Test a foreign review ID in a public pull request.
- Apply the same visibility rules to diffs, events and lists.
  If drafts exist, test every read path before publication.

**Partly covered.**
Storage checks repository access (`internal/transport/storageapi/storageapi.go:333-343`).
That check cannot establish which pull request owns a comment in the forge.

### Diff positions

Expanding a Gitea diff twice changed its line numbers ([#31431](https://github.com/go-gitea/gitea/pull/31431)).
Commenting on an outdated file also failed ([#13041](https://github.com/go-gitea/gitea/pull/13041)).

- Resolve the base and head first and pass both commit IDs to Compare.
  Save them with the returned merge base for that version.
  Anchor a comment to the reviewed version, raw path, side and line.
  Test repeated expansion, a rename and a force push that puts unrelated text at the same line.
- Keep the original anchor when the line disappears.
  Show when the original diff is unavailable or incomplete.

**Covered for version diffs.**
Compare reports the resolved tips, the merge base, raw paths and truncation ([Spec 13](spec/13-storage-api.md#86-compare)).
The forge checks [line positions](spec/14-forge-api.md#66-comments) against the recorded diff and keeps them when the commits disappear.
`TestHandlerLineComment` in `internal/forge/pulls` covers repeated reads, a rename and a force push.
`TestChangesOnePatch` and `TestChangesRefused` in `internal/transport/webui` cover an incomplete or unavailable diff.

### Conditions at merge time

Gitea checked the queued head but lost that condition at the final merge ([#39235](https://github.com/go-gitea/gitea/pull/39235)).
A new head could also appear ready before review and check results caught up ([#40697](https://github.com/go-gitea/gitea/pull/40697)).
On a pull request from a fork, a skipped workflow could satisfy a required check ([GHSA-5xp7-r6cr-39ff](https://github.com/go-gitea/gitea/security/advisories/GHSA-5xp7-r6cr-39ff)).

- Carry the reviewed head and expected target tip to the write.
  Use full branch refs even when a tag has the same name ([#13882](https://github.com/go-gitea/gitea/pull/13882)).
- Race a source push and a target push separately against merge.
  Never substitute a newer source commit.
  Recheck admission on the snapshot used for each conditional write.
- Require success from the expected check producer for the reviewed head.
  Test missing, pending and skipped results while the forge projection lags.

**Partly covered.**
Storage checks the old OID of an updated ref (`internal/wal/push.go:366-367`).
A fast-forward updates only the target.
That check alone cannot tell whether the source moved or the required checks passed.

[ADR 0043](adr/0043-disjoint-cas-retry.md) lets a push retry without repeating admission because its inputs stay the same (`internal/usecases/push/push.go:114-129`).
An approval withdrawal could change the decision without moving the target.
Before adding attestations, revisit that assumption in the policy ADR.
Test a withdrawal that wins the manifest write just before the merge retries.

### Merge retries and recovery

Gitea recorded a merge commit that a failed push never delivered ([#39831](https://github.com/go-gitea/gitea/pull/39831)).
An empty pull request could also look merged because its head was already an ancestor of the target ([#39807](https://github.com/go-gitea/gitea/pull/39807)).

- Distinguish an attempted merge from a committed ref update.
  Correlate retries with durable evidence of the update before reporting success.
  Ancestry alone cannot identify who moved a ref or which request succeeded.
- Test two simultaneous merge clicks, a failed push, a lost success reply followed by another push, and a forge restart before projection.
  Expect one ref transition and no duplicate merge event for the same operation.

**Partly covered.**
Storage reads back an uncertain manifest write (`docs/architecture.md:154-156`).
Matching refs cannot identify the writer (`docs/spec/05-wal.md:373-374`).
The planned projector can lag (`docs/planned-design.md:187-191`).
The ADR needs to explain how the forge recovers the result after losing the storage response.

## Lessons for forge persistence

These cases inform [forge persistence #719](https://github.com/KimNorgaard/margit/issues/719) and the [WAL projector #49](https://github.com/KimNorgaard/margit/issues/49).
Verdicts describe commit `465249c`.
They cover selected Gitea fixes and an installer advisory.
The [roadmap](features.md#accounts-and-collaboration) leaves the ownership of collaboration data open.

### Migrate from a populated database

A Gitea migration expected a repository column that older installations lacked ([#6387](https://github.com/go-gitea/gitea/pull/6387)).
Another fix changed how a migration quoted identifiers on PostgreSQL 16 ([#31209](https://github.com/go-gitea/gitea/pull/31209)).

- Read the columns present at that migration step.
  A later change to the application's model must not change an earlier migration.
- Test upgrades from populated supported releases on each supported PostgreSQL major version.
  Start two pods together, interrupt the migrator and retry.
  Check that only one migrator advances the schema and that incompatible pods refuse collaboration writes.

**Not covered.**
`docs/features.md:51` calls for migrations.
The version checks in `docs/spec/04-formats.md:543-544` apply to bucket objects.

### Restore and then write

Gitea fixed table names in its database dump ([#6394](https://github.com/go-gitea/gitea/pull/6394)).
Recreating a table also left PostgreSQL sequences out of step with existing IDs ([#15015](https://github.com/go-gitea/gitea/pull/15015)).

- Identify which tables need backups and which can be rebuilt.
  Replaying Git events cannot recover a comment stored only in PostgreSQL.
- Restore into an empty database and stop on the first error ([pg_restore](https://www.postgresql.org/docs/current/app-pgrestore.html)).
  Compare IDs, ownership and links between records.
  Insert a new record in each table that generates IDs and check for collisions.
- Rebuild derived tables twice.
  Verify that both passes preserve profiles, versions and discussion history if the database owns them.

**Partly covered.**
`docs/recovery.md:265-285` covers bucket recovery.
[Back up and restore the forge database](how-to/recovery.md#back-up-and-restore-the-forge-database) covers a restore into an empty database and compares the migration ledger.
It also checks new inserts into `profiles` and into the linked pull request tables, none of which use a PostgreSQL sequence.
`pg_restore` checks existing links when it adds the foreign keys.

### Reconcile different restore points

Gitea found release rows whose tags no longer existed in Git ([#6387](https://github.com/go-gitea/gitea/pull/6387)).
A [consistent database dump](https://www.postgresql.org/docs/current/app-pgdump.html) covers one database.
The bucket can represent a different point in time.

- Test restoring either side behind the other.
  Resolve repositories by immutable ID and review versions by their recorded commits.
  Keep a comment whose commit is unavailable and mark the comparison unavailable.
  Never attach it to the latest branch tip.
- Restore a manifest before sequence N, then make a different push at N.
  Check that the projector detects the changed history even when the sequence equals its cursor.
  Rebuild affected indexes without replaying collaboration writes or creating approvals.
- Lose the database connection after storage commits a merge.
  Reconcile against durable storage evidence before reporting success or retrying the operation.

**Partly covered.**
`docs/recovery.md:219-232` describes repeated event IDs after restore.
The planned replay in `docs/planned-design.md:187-191` needs a way to distinguish different entries at the same sequence.

### Bootstrap after a restore

Rerunning Gitea's installer against a populated database could grant a session for an existing administrator ([GHSA-9h7g-h754-c8x2](https://github.com/go-gitea/gitea/security/advisories/GHSA-9h7g-h754-c8x2)).

- Start a fresh forge pod against a restored database with an existing administrator profile.
  Neither schema setup nor a matching username may authenticate a caller or grant a role.

**Not applicable to storage's current bootstrap.**
An operator issues the first administrator token with bucket access and signing keys (`docs/deployment.md:829-838`).
The forge needs to preserve that boundary if it stores profiles.

## Lessons for ref policy

These cases inform [ref policy](https://github.com/KimNorgaard/margit/issues/36), [approvals](https://github.com/KimNorgaard/margit/issues/39), [status checks](https://github.com/KimNorgaard/margit/issues/40), [CODEOWNERS](https://github.com/KimNorgaard/margit/issues/42), [commit signatures](https://github.com/KimNorgaard/margit/issues/37) and [pull requests](https://github.com/KimNorgaard/margit/issues/51).
They extend the [pull request and review lessons](#lessons-for-pull-requests-and-reviews), which cover stale approvals, reviewer identity and conditions at merge time.
The primary advisory summaries, merged changes and changed file paths were obtained and checked through GitHub.
Verdicts describe commit `242d1f8`.
The rules are cases for the ADR and its tests.

### Overlapping and invalid rules

In Gitea, protection for a specific branch didn't always override a wildcard rule ([#24045](https://github.com/go-gitea/gitea/pull/24045)).
Another fix made the pull request view match an invalid glob among the required status contexts as literal text ([#28582](https://github.com/go-gitea/gitea/pull/28582)).
Other, valid patterns are still evaluated.

- Test a ref that matches both an exact and a wildcard rule, with the rules in either order.
  Expect the same result.
- Test an invalid pattern next to a valid one.
  The invalid pattern must neither disable the valid requirement nor allow the update.

**Not covered.**
Admission checks only write access (`internal/admission/policy/policy.go:25-46`).
`docs/planned-design.md:117-118` says repository policy can only add to the host baseline.
It doesn't say how two matching rules combine or what an invalid pattern does.

### Operations that skip a rule

Gitea's approval gate for workflows from forks missed several review events, for example `pull_request_review_comment` ([GHSA-7w2r-xwp6-mh6c](https://github.com/go-gitea/gitea/security/advisories/GHSA-7w2r-xwp6-mh6c)).

- Test each rule on every operation that can move a ref or change which rules apply.
  Include push, merge, ref creation, ref deletion and a change of default branch.

**Partly covered.**
Every push passes admission (`internal/usecases/push/push.go:73`).
A change of default branch needs the `admin` action (`internal/transport/storageapi/storageapi.go:240`) but doesn't pass admission (`internal/usecases/setdefaultbranch/setdefaultbranch.go:37`).
`docs/planned-design.md:132` reads `CODEOWNERS` for a new ref from the default branch, so that change can also change who owns new refs.

### Paths changed by a push

Names that git prints in quoted form bypassed Gitea's protected file patterns on push and merge ([GHSA-w87g-xmrp-86v2](https://github.com/go-gitea/gitea/security/advisories/GHSA-w87g-xmrp-86v2)).
A push that creates a branch has no old commit to compare with, which broke the detection of changed protected files ([#31778](https://github.com/go-gitea/gitea/pull/31778)).

- Match patterns against raw path bytes.
  Test names with quotes, backslashes, newlines and non-ASCII bytes.
- Test a new ref, and a rename into and out of a protected path.
- Refuse the update when the list of changed paths is incomplete.

**Partly covered.**
Compare reads NUL-terminated names and keeps the raw bytes of both paths of a rename (`internal/transport/storageapi/compare.go:153`, `internal/transport/storageapi/compare.go:206-213`).
It returns at most 300 files and marks the rest as truncated (`internal/transport/storageapi/compare.go:22`, `internal/transport/storageapi/compare.go:175-176`), so its result can't serve as a complete list.
Admission receives no paths or objects (`pkg/api/margit/v1/admission.proto:12-23`).
The [planned design](planned-design.md#codeowners) doesn't say which commit a new ref is compared with.

### CODEOWNERS matching

Matching a `CODEOWNERS` pattern could take long enough to deny service ([GHSA-v96j-25gv-g2w9](https://github.com/go-gitea/gitea/security/advisories/GHSA-v96j-25gv-g2w9)).
Patterns that start with `/` never matched, because git returns paths without a leading slash ([#37244](https://github.com/go-gitea/gitea/pull/37244)).
Gitea also compared with the base branch instead of the merge base when it looked for owners ([#29783](https://github.com/go-gitea/gitea/pull/29783)).

- Bound the file size, the number of patterns and the total matching time.
  Go's [`regexp`](https://pkg.go.dev/regexp) takes time linear in the input, but the work still grows with patterns times paths.
- Test a pattern with a leading slash, and a target branch that moves after the pull request opens.
- Test a file that can't be parsed.
  It must not remove an ownership requirement.

**Partly covered.**
`docs/planned-design.md:130-135` says which commit supplies the file and who approves a change to it.
It defines no pattern syntax, limits or handling of an invalid file.
Compare lists files from the merge base (`internal/transport/storageapi/compare.go:50`, `internal/transport/storageapi/compare.go:142`).

### The person a rule judges

Gitea's approval gate for workflows from forks checked who triggered the event instead of who wrote the pull request ([GHSA-xh39-mxw9-34pp](https://github.com/go-gitea/gitea/security/advisories/GHSA-xh39-mxw9-34pp)).
When several teams could approve, Gitea might count the same user more than once, and the fix groups the reviews by user ID ([#7757](https://github.com/go-gitea/gitea/pull/7757)).
[Who can approve](#who-can-approve) covers reviewer eligibility.

- Test one account that is eligible through two teams.
  Its approval must count once.
- Test a merge by someone other than the opener.
  The rule must still exclude the opener and everyone who introduced a commit.
- Test a reviewer who pushes a commit to the source branch and then approves.
- Test commits whose pusher has no known account.
  They must not count as independently reviewed.

**Partly covered.**
[ADR 0076](adr/0076-pull-request-versions.md) counts each account once, excludes the opener and everyone who introduced a commit, and refuses when a required account is unknown (`docs/adr/0076-pull-request-versions.md:71-73`).
It leaves the attribution of pushes to #39 (`docs/adr/0076-pull-request-versions.md:74`).
Admission sees only the principal that sent the push (`pkg/api/margit/v1/admission.proto:17-18`).
A WAL entry records the pusher's subject and the account ID that authentication found (`actor_account_id` in `pkg/api/margit/v1/wal.proto`), and older entries have no account ID.
[ADR 0077](adr/0077-storage-accounts.md) forbids inferring an old actor's account from a later binding (`docs/adr/0077-storage-accounts.md:25`), so [ADR 0086](adr/0086-approval-attestations.md) refuses independent review of commits from pushes without one.

### Who reports a check

A skipped workflow could satisfy a required check, as [Conditions at merge time](#conditions-at-merge-time) describes.
A check name alone doesn't show who reported it.

- Test a required check posted by the author of the change with an ordinary write token.
- Test two reporters that post different results under one name.

**Partly covered.**
[ADR 0098](adr/0098-required-status-checks.md) lets only a service account with the scope `check` report a result, and a rule names the reporter of each check.
Two reporters that use one name therefore have separate results.
A branch with required checks refuses direct pushes, and a merge into it needs a `success` from the named reporter for the exact source commit (`internal/admission/policy/refs.go`, `internal/usecases/decide/merge.go`).
The key of a stored result includes the reporter (`internal/reviewindex/check.go`), and a WAL entry must name its actor as the reporter (`internal/wal/check.go`).
`internal/usecases/decide/check.go` refuses a report from anyone but a service account, and `TestReportCheckOrder` in `internal/wal` has two reporters under one name.
`TestCheckRoutes` and `TestCheckPermissions` in `internal/transport/storageapi` check both through the route.
Only the scope `check` of a service account allows a report, and `write` and `admin` don't include it (`internal/authz/builtin/builtin.go`).

### Signature trust

A Gitea Actions token could add a GPG key and make commits look signed by the instance ([GHSA-mf6p-vqpw-3r7x](https://github.com/go-gitea/gitea/security/advisories/GHSA-mf6p-vqpw-3r7x)).
SSH-signed commits skipped the check that the signer is a trusted collaborator ([GHSA-549q-98gr-wv73](https://github.com/go-gitea/gitea/security/advisories/GHSA-549q-98gr-wv73)).

- Run the same trust check after every signature format.
  Test a valid signature by a key that isn't trusted for the repository, once per format.
- Test that a CI or service token can't add a trusted key.
- Keep user keys apart from margit's own signing keys.
- Test a rule that requires signatures while no verifier for the format exists.
  It must refuse the update.

**Covered for SSH signatures on commits and tags.**
Only a key that an account registered counts, and a valid signature by another key is `unknown_key` (`internal/transport/storageapi/signatures.go` `result`, `TestCommitSignatures`).
[Signer rules](concepts/identity-and-policy.md#required-ssh-signatures) also check the exact key and its active owner on pushes and merges (`internal/admission/policy/signatures_test.go` `TestSignerAdmission`).

**Covered for margit's own signatures.**
The WAL verifier accepts only key IDs from its configuration (`internal/signing/verifier.go:43-52`, `internal/signing/verifier.go:86`).

### Approval of CI runs

In Gitea, a later approval revived cancelled jobs from a fork ([GHSA-93pj-3x56-5gc2](https://github.com/go-gitea/gitea/security/advisories/GHSA-93pj-3x56-5gc2)).
Cancelling and rerunning a workflow avoided the approval ([GHSA-pvjf-7jrm-6w9g](https://github.com/go-gitea/gitea/security/advisories/GHSA-pvjf-7jrm-6w9g)), and so did cancelling a job through its concurrency group ([GHSA-v2w8-m4gr-qj65](https://github.com/go-gitea/gitea/security/advisories/GHSA-v2w8-m4gr-qj65)).

- Test that a retry never reinstates a withdrawn approval or runs a cancelled merge.

**Not applicable to CI runs.**
margit runs no CI (`docs/features.md:131`).
ADR 0076 decides the same question for approvals and merges (`docs/adr/0076-pull-request-versions.md:69`, `docs/adr/0076-pull-request-versions.md:95`), but neither is built.

## Lessons for tracing

[ADR 0032](adr/0032-health-endpoints-and-metrics.md) left tracing for later, and the roadmap requires an ADR for [#1330](https://github.com/KimNorgaard/margit/issues/1330) (`docs/features.md:72`).
The verdicts describe safeguards at `2967244d`, where margit has no trace exporter.

### Who controls sampling

The Go SDK used the parent context for sampling even when the caller asked for a new root span ([#2032](https://github.com/open-telemetry/opentelemetry-go/pull/2032)).

- Test a request with the sampled flag set and a value in `baggage`.
  An untrusted client must be unable to force sampling or choose recorded attributes.

**Not covered.**
Storage ignores the client's request ID (`cmd/margit-store/serve.go:358`, `internal/requestid/requestid.go:19-26`).
The forge has no equivalent middleware (`cmd/margit-forge/main.go:149-160`), and neither server has a rule for trusting trace context.

### Secrets in spans and logs

`otelhttp` recorded signed URL query values in `url.full` ([#9950](https://github.com/open-telemetry/opentelemetry-go-contrib/pull/9950)).
Logging the exporter configuration could also disclose endpoint URLs ([GHSA-8wmf-6v46-5gfg](https://github.com/open-telemetry/opentelemetry-go/security/advisories/GHSA-8wmf-6v46-5gfg)).

- On success and failure, check exported spans and events against the full allowlist of names and attributes.
  Look for leaks in both exports and diagnostic logs, including signed URLs, credentials, raw error text, reviewer handles in paths and merge operation IDs in paths and queries.

**Partly covered.**
Tracing wrappers must redact every value the client contract forbids logging or exporting (`pkg/client/client.go:121-152`, `docs/architecture.md:848-858`).
Spec 12 limits metric labels (`docs/spec/12-operations.md:106-108`), leaving server spans, span events and exporter diagnostics without an allowlist.

### Memory limits on export

The Go OTLP HTTP exporters read response bodies without a size limit ([GHSA-w8rr-5gcm-pp58](https://github.com/open-telemetry/opentelemetry-go/security/advisories/GHSA-w8rr-5gcm-pp58)).

- Bound collector replies, spans per trace and the export queue.
  Test an oversized reply and a stalled collector.
  A full queue must drop and count spans without blocking requests.

**Not covered.**
The webhook sender drains at most 64 KiB of a reply (`internal/eventbridge/send.go:18`, `internal/eventbridge/send.go:64`).

### Retry and shutdown deadlines

The OTLP HTTP exporters could retry past the configured timeout ([#9080](https://github.com/open-telemetry/opentelemetry-go/pull/9080)).
The batch span processor failed to return the exporter's shutdown error ([#8197](https://github.com/open-telemetry/opentelemetry-go/pull/8197)).

- Include waits between attempts in the export deadline.
  Test that the exporter reports shutdown errors within a fixed time.

**Not covered.**
The forge gives its metrics listener five seconds to shut down (`cmd/margit-forge/metrics.go:103-109`).
Both main listeners wait without a shutdown deadline, so a later flush could have little of the pod's grace period left (`cmd/margit-store/serve.go:746-757`, `cmd/margit-forge/main.go:253`).

### Git errors after HTTP 200

The `otelhttp` response wrapper hid errors from `http.ResponseController.Flush` ([#9798](https://github.com/open-telemetry/opentelemetry-go-contrib/pull/9798)).

- Test a flush failure through the tracing wrapper after the client receives 200.
  Check that git stops and the trace records the failed transfer.

**Partly covered.**
The deadline wrapper provides `FlushError` and `Unwrap` (`internal/writedeadline/writedeadline.go:183-194`).
`flushWriter` cancels git on a flush error (`internal/transport/smarthttp/smarthttp.go:898-907`).
The handler aborts a response already in progress (`internal/transport/smarthttp/smarthttp.go:814-826`).

### The collector address and TLS

An environment variable could make the Go OTLP trace exporter send plain HTTP to an HTTPS endpoint ([#9273](https://github.com/open-telemetry/opentelemetry-go/pull/9273)).

- Check the destination and transport with conflicting endpoint, TLS and proxy settings.
  Verify that collector credentials reach only the intended endpoint.
  With tracing off, check that the process opens no collector connection.

**Not covered.**
The deployment guide covers proxy settings for storage pods (`docs/deployment.md:533-554`) and lists the forge's HTTPS destinations without describing its proxy behavior (`docs/deployment.md:2416`).

## Lessons for SSH transport

These lessons inform [#45](https://github.com/KimNorgaard/margit/issues/45).
The verdicts describe margit on 2026-12-31 at `2f82d5f0`, before the SSH transport decision (`docs/spec/08-git-http.md:587-588`).

### Login key ownership

Gitea's [case-insensitive lookup](https://github.com/go-gitea/gitea/security/advisories/GHSA-8pwg-hcgm-54cp) could match the wrong key.
The fix looks up the fingerprint ([#39423](https://github.com/go-gitea/gitea/pull/39423)).
Gitea's API also [exposed other users' keys](https://github.com/go-gitea/gitea/security/advisories/GHSA-wwmh-7r9x-fg49).
Forgejo's standard Docker image [disables password authentication](https://codeberg.org/forgejo/security-announcements/issues/63).

- Require public key authentication and match the canonical key exactly to one account.
  Keep login and commit signing registrations separate.
- Let people list, add and revoke only their own login keys on the web.
  Show the fingerprint and require the owner's confirmation for changes.

**Partly covered.**
Signer keys use exact fingerprints (`internal/signerkeys/signerkeys.go:210-217`).
Login keys need separate storage and the forge's browser token only grants reads (`docs/adr/0104-ssh-commit-signatures.md:82`, `docs/adr/0104-ssh-commit-signatures.md:114`).

### Revocation on an open connection

Gogs left deleted deploy keys in `authorized_keys` ([#8648](https://github.com/gogs/gogs/pull/8648)) and [deactivated accounts retained Git access](https://github.com/gogs/gogs/security/advisories/GHSA-f9cv-gfvg-3464).

- Check key revocation and account suspension on every command.
  After the cutoff defined for each change in SSH, test refusal on an open connection and on a new connection to another pod.

**Partly covered.**
With accounts enabled, HTTP checks human tokens for account suspension (`internal/authn/token/authenticator.go:72-95`).
Every pod must refuse the account's tokens within 10 seconds of confirmed suspension (`docs/adr/0083-account-suspension.md:62`).
A suspended account can still have a verified commit signature (`docs/adr/0104-ssh-commit-signatures.md:38`).

### Git commands and permissions

Gitea missed access checks for restricted users over SSH ([#17370](https://github.com/go-gitea/gitea/pull/17370)) and panicked on malformed commands ([#32076](https://github.com/go-gitea/gitea/pull/32076)).

- Accept only `git-upload-pack` and `git-receive-pack` with one valid repository name.
  Run without a shell and reuse HTTP's repository authorization, hooks and ref admission.

**Partly covered.**
HTTP checks the service, name and action (`internal/transport/smarthttp/smarthttp.go:381-392`, `internal/transport/smarthttp/smarthttp.go:223-230`).
The SSH decision needs a source of permissions for the built-in authorizer, which checks scopes (`internal/authz/builtin/builtin.go:60-64`).

### Slow clients

Gogs added a deadline for stalled handshakes ([#8335](https://github.com/gogs/gogs/pull/8335)).
Gitea reported [excessive work parsing SSH keys](https://github.com/go-gitea/gitea/security/advisories/GHSA-4xjf-493q-98p3).

- Bound unauthenticated connections, handshake time and key input before parsing.
  Test that a slow upload leaves the repository lock free for readers.

**Partly covered.**
SSH must share the push limit (`docs/adr/0030-push-concurrency-limit.md:65`).
HTTP spools the upload before taking the exclusive lock (`docs/spec/08-git-http.md:350-355`).

### Protocol output and disconnects

Gogs wrote startup warnings to stdout and clones hung ([#8135](https://github.com/gogs/gogs/pull/8135)).
An early client disconnect interrupted Gitea's post-receive work ([#40105](https://github.com/go-gitea/gitea/pull/40105)).

- Reserve stdout for Git protocol bytes from startup.
  Test disconnects during and after the manifest write.

**Partly covered.**
Git diagnostics use a separate stream (`internal/gitexec/gitexec.go:163-174`).
Losing a reply can leave the outcome unknown (`internal/wal/push.go:759-763`).
A push stays committed once the manifest compare-and-swap succeeds, even if Git then fails (`docs/spec/08-git-http.md:389`, `docs/spec/08-git-http.md:444`).

### Host identity and signature algorithms

Gitea added RSA SHA-2 signatures ([#17281](https://github.com/go-gitea/gitea/pull/17281)) and removed SHA-1 from its SSH server defaults ([#41086](https://github.com/go-gitea/gitea/pull/41086)).

- Check that clients see the same host key across pods.
  Test clone and push with real clients using Ed25519, 3072-bit RSA and 4096-bit RSA.
  Require SHA-2 for RSA.
  Reject SHA-1 signatures.
- Test `ssh-mldsa44-ed25519` and `ssh-mldsa87-p384` with interoperable implementations.
  Require both halves to verify and refuse classical fallback when policy requires a composite.

**Not covered for transport.**
The plan calls for a shared host key (`docs/planned-design.md:66`).
At `2f82d5f0` the signer algorithm list includes `ssh-mldsa44-ed25519` and lacks `ssh-mldsa87-p384` (`internal/sshsig/sshsig.go:46-55`).
It covers signer key registration, proofs of possession and signatures on commits and tags (`internal/transport/storageapi/signerkeys.go:121`, `internal/transport/storageapi/signerkeys.go:138`).

## Adding lessons

Collect lessons for one subsystem just before its ADR is written.
A lesson can then change the design cheaply, before an accepted ADR or shipped code has to change.
The table lists the subsystems whose lessons are still to be collected.

| Subsystem | Sources |
|---|---|
| Repository rename and transfer (#33) | Gitea |
| Git LFS (#48) | Gitea, Gogs and Forgejo security advisories |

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
