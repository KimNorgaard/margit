# Line-by-line review checklist

This checklist is for reading whole packages during the [storage audit](storage-audit.md#code-assurance).
The [review skill](../.agents/skills/review/SKILL.md) has the shorter checklists for reviewing a diff.

Each item is a question about the code.
The link after it is the rule, threat or past bug that the question comes from.

## Method

1. Read every line of the area's production code against [Common](#common) and the area's own section.
1. Have a second reviewer with a fresh context read the same code, without the first reviewer's findings.
1. Check each finding against the code, and reproduce it with a test where possible.
1. File each finding as an issue with a severity before fixing it.
   Serving torn, stale or corrupt state, losing an acknowledged write, and a check that fails open are at least high.
1. For each question, find the test that fails when the answer changes.
   A missing test is a gap to fill, and needs no issue unless the code is wrong too.

## Areas

| Area | Packages |
|---|---|
| [Object store backends](#object-store-backends) | `internal/objectstore`, `objectstore/s3`, `objectstore/gcs`, `createonly` |
| [Commit](#commit) | `internal/wal`, `manifest`, `reviewindex`, `usecases/push`, `usecases/register`, `usecases/createrepo`, `usecases/setdefaultbranch`, `usecases/setvisibility` |
| [Leases](#leases) | `internal/lease` |
| [Cache](#cache) | `internal/cache` |
| [Compaction and GC](#compaction-and-gc) | `internal/compact`, `checkpoint`, `gc`, `maintenance` |
| [Signing](#signing) | `internal/signing` |
| [Authentication](#authentication) | `internal/authn`, `authn/token`, `authn/oidc` |
| [Authorization and admission](#authorization-and-admission) | `internal/authz`, `authz/builtin`, `admission`, `admission/policy` |
| [Git subprocess boundary](#git-subprocess-boundary) | `internal/gitexec`, `transport/hook` |
| [Webhooks](#webhooks) | `internal/eventbridge` |

Other packages, such as `transport/smarthttp` and `transport/storageapi`, are read only where a question leads into them.
The CLI's credential handling, request slots and response limits have no section here.
The [threat model](threat-model.md#threats) lists their controls.

## Common

Errors:

- Does every error path leave the caller unable to mistake the failure for success, an empty result or "not found"?
- Does a check that can't run refuse? ([Storage invariants](architecture.md#storage-invariants))
- Does an empty input to a check make the check pass? ([#560](https://github.com/KimNorgaard/margit/issues/560))
- Does wrapping keep `ErrUnknownOutcome`, `ErrPreconditionFailed` and `ErrNotFound` apart, and can one of them reach a caller that reads it as belonging to another request?
- Is an error from `Close`, `Sync` or `Rename` on a written file returned?

Contexts and time:

- Does every store request, subprocess and wait have a deadline, or a caller that sets one?
- Does work that must finish after the client disconnects use its own context?
- Is each duration measured on the monotonic clock, and does the code also hold when that clock stops during a suspend? ([Spec 5, section 4](spec/05-wal.md#4-time-bounds))
- Does a comparison between two clocks allow for skew, and which way does it fail?
- What does a zero or missing time mean to the code that compares it? ([#561](https://github.com/KimNorgaard/margit/issues/561))

Concurrency:

- What does each lock protect, and is every access to it under the lock?
- Is any lock held across a store request or a subprocess, and is that intended?
- Can two goroutines, two pods or a pod and its own retry run this code at the same time?
- Does every goroutine end, and does its owner wait for it?

Input and bounds:

- Who controls each input: a client, the bucket, the `git` subprocess, the identity provider or the operator? ([Trust boundaries](threat-model.md#trust-boundaries))
- Is every size, count, depth and loop from that input bounded before memory or disk is allocated?
- Can a conversion between integer types wrap or change sign?
- Can any input, or an operator's path, be read as a pattern, an option, a path outside its directory or a symlink?
- Does a decoder refuse an organization or repository ID that isn't a ULID?
- Does a reader skip WAL entry types it doesn't know?
- Does a reader take an empty `actor_account_id` as unknown, without looking up the subject? ([Spec 4, section 4.2](spec/04-formats.md#42-entry))
- Does a decoder refuse a schema version of 0 or above the one it knows, and keep unknown fields on a rewrite? ([Spec 4, section 2.1](spec/04-formats.md#21-schema-version))
- Does every consumer of a review index record decode `UncheckedValue` as the message type for the record's kind, and validate it, before any use? ([FMT-103](traceability/04-formats.md), [Spec 4, section 3.5.2](spec/04-formats.md#352-index-nodes))

Logging:

- Can a secret, token, signed URL or private key reach a log line or an error that a client sees?
- Is client-controlled text logged only as a structured value?

Tests:

- Does each test fail when the control it covers is removed?
- Is every branch that decides whether to commit, retry, delete or serve run by a test?

## Object store backends

- Is exactly one request sent for each `PUT`, with SDK and HTTP transport retries both off? ([Spec 2, section 5.1](spec/02-object-store.md#51-no-automatic-retries-on-put))
- Does every `PUT` carry a condition, and is a missing condition refused before anything is sent? ([Spec 2, section 5.5](spec/02-object-store.md#55-known-body-length-and-mandatory-conditions))
- Is only a reply that proves the write failed its condition reported as precondition failed, and everything else as unknown? ([Spec 2, section 4](spec/02-object-store.md#4-outcomes-of-a-write))
- Is a 2xx reply without a usable version an unknown outcome?
- Can a missing bucket be reported as a missing object? ([Spec 2, section 5.2](spec/02-object-store.md#52-classify-s3-errors-by-error-code))
- Is the version passed back exactly as the store sent it? ([Spec 2, section 3.4](spec/02-object-store.md#34-opaque-versions))
- Does a `GET` return the length and version of the same object revision as its body?
- Does a body that is shorter or longer than its declared size fail, for reads and writes?
- Is every page of a listing followed, and does a reply that can't be complete fail the listing? ([Spec 2, section 2.5](spec/02-object-store.md#25-list))
- Does every listed object carry a time from the store?
- Are keys checked before use, and does the GCS store refuse the keys `.` and `..`? ([Spec 2, section 5.4](spec/02-object-store.md#54-key-validation))
- Does each probe step fail when the store breaks the rule that the step tests, and can the probe pass without running a step? ([Spec 2, section 6](spec/02-object-store.md#6-the-startup-probe))
- Does a create-only upload that finds its key taken check that the object is its own before it counts as success?
- Are all response bodies closed, on error paths too?

## Commit

- Are the pack, its index and the entry each stored before the next upload starts, and all before the manifest CAS? ([Spec 5, section 3.2](spec/05-wal.md#32-manifest-construction-and-upload-order))
- Does every attempt use a new ULID in every key it uploads? ([Never reuse an object key](prior-art.md#never-reuse-an-object-key))
- Does every 412 and every unknown outcome of the manifest CAS lead to a read-back before anything is reported or sent again? ([A 412 does not mean you lost](prior-art.md#a-412-does-not-mean-you-lost))
- Does a 412 or an unknown outcome of an upload before the CAS stop the commit, without a retry? ([Spec 5, section 3.2](spec/05-wal.md#32-manifest-construction-and-upload-order))
- Does the read-back look for this writer's own entry key, and for nothing weaker such as the sequence number?
- Is the same manifest sent again only while the read-back shows the version it replaces?
- When the read-back can't decide, does the caller get an unknown outcome, and does each caller report it as one? ([Spec 5, section 6](spec/05-wal.md#6-outcomes-reported-to-the-caller))
- Does an unknown outcome from an upload stay distinct from an unknown outcome of the CAS?
- Do the entry upload, the CAS and the read-back share one `CommitTimeout`?
- Is `MaxCommitDelay` checked on both clocks right before each commit point is sent? ([Spec 5, section 4](spec/05-wal.md#4-time-bounds))
- Does a retry on a newer manifest repeat every check that depends on the manifest? ([Spec 5, section 6.1](spec/05-wal.md#61-retrying-on-the-newer-manifest))
- Does the retry compare each ref's old OID with the newer manifest, and stop when the visibility changed?
- Is the new manifest built from a copy of the one read, with unknown fields kept and a new checksum and writer token?
- Is every manifest that is served, authorized on or committed on read through `wal.Guard`? ([Spec 5, section 2.1](spec/05-wal.md#21-checking-a-manifest))
- Does every reader, with or without the guard, refuse a manifest whose checksum doesn't match or that holds refs git can't hold? ([Spec 4, section 3.4](spec/04-formats.md#34-checksum))
- Does every reader find packs, entries and checkpoints through the manifest, and never through LIST? ([Readers must not discover objects by listing](prior-art.md#readers-must-not-discover-objects-by-listing))
- Can the guard's high-water `seq` be lowered, or raised by a manifest that failed its checks?
- Does an entry get its hash, both signatures, repository ID and sequence number checked before any field is used?
- Is the size cap checked on the encoded manifest before each CAS of a push that grows it? ([Spec 5, section 3.3](spec/05-wal.md#33-manifest-size-cap))
- Does a failed commit delete nothing?
- Is everything that Git would refuse after `pre-receive` refused before the commit? ([Spec 8, section 6.2](spec/08-git-http.md#62-the-pre-receive-callback-and-pre-commit-checks))
- Are the ref names, connectivity, object types and quarantine contents checked for every update, and on the same objects that are uploaded? ([Check connectivity on every push](prior-art.md#check-connectivity-on-every-push))
- Does creating a repository write the manifest before the name claim, and can it claim a name twice? ([Spec 6](spec/06-names.md))

## Leases

- Does the observer's wait start at its own first read of a version, on its monotonic clock? ([Spec 4, section 5.5](spec/04-formats.md#55-lease))
- Does every new version restart the wait?
- Does the holder's deadline count from before the send of its last write that landed?
- Does the holder check the deadline before each piece of work, and after each wait?
- After a 412 or an unknown outcome, does the read-back compare writer tokens?
- Is the covered work still safe when two holders run at once?
- Is a lease with an unknown schema version left alone?
- Does release write a free lease with a condition, and never delete?

## Cache

- Does every manifest in use come from a read made under the exclusive lock, or from a snapshot at or above the high-water `seq`? ([Spec 8, section 4.2](spec/08-git-http.md#42-reconciliation))
- Is the snapshot forgotten before the first change on disk, and recorded only after the last?
- Can a failure at any step leave files that a later request serves?
- Is every key from the manifest checked before it becomes a path?
- Are size and SHA-384 checked before the rename into place, and is the pack renamed before its index? ([Spec 4, section 2.3](spec/04-formats.md#23-objectref))
- Is everything outside the layout removed, and can that removal reach outside the repository's directory?
- Does any git process start before `config`, `packed-refs` and `HEAD` match the snapshot?
- Is the shared lock held until every process of the git group has ended? ([Git child processes need a reaper](prior-art.md#git-child-processes-need-a-reaper))
- Are packs kept while a reader may have them open? ([Readers keep working while packs are replaced](prior-art.md#readers-keep-working-while-packs-are-replaced))
- Does the background check compare with the digests of the snapshot on disk, and does a failed comparison stop the file from being served? ([Spec 8, section 4.4](spec/08-git-http.md#44-checking-cached-files))
- Does a full disk fail the request without damage, and are the reserved bytes released on every path?

## Compaction and GC

Compaction:

- Does the merged pack hold every object of every pack it replaces, reachable or not? ([Compaction keeps every object](prior-art.md#compaction-keeps-every-object))
- Does the code prove that it compared with all of the replaced packs?
- Does every path that drops a pack from the manifest name it in a checkpoint that is already stored?
- Are only entries folded that this process saw at least `FoldAge` ago, measured on its own clock? ([Spec 5, section 8.2](spec/05-wal.md#82-fold-age))
- Does the checkpoint hold exactly the folded entries, joined to the previous checkpoint without a gap or a repeat?
- After a lost CAS, does the retry check that the newer manifest still starts with the folded entries, still holds the replaced packs and still has the checkpoint that the new one names as `previous`? ([Spec 5, section 8.3](spec/05-wal.md#83-resolving-the-compare-and-swap))
- Do `seq`, refs, default branch and visibility stay the same?
- Does compaction keep to the limits of every writer, including `MaxCommitDelay`?

Garbage collection:

- Is the clock read once, before any claim or manifest?
- Is the manifest read before the repository's objects are listed, and every checkpoint on its chain before anything there is deleted? ([Spec 3, section 7](spec/03-bucket-layout.md#7-garbage-collection))
- Does an entry at or below the manifest's `seq` stay unless the manifest or the chain names another one at that `seq`?
- Is each object of a named repository listed again right before its delete, and kept if it is no longer old?
- Does any failed, partial or unreadable read stop the deletions that depend on it?
- Is an unnamed repository deleted only when all of these hold? ([A repository is unnamed only when nothing names it](prior-art.md#a-repository-is-unnamed-only-when-nothing-names-it))
    - The listing of `names/` is complete and every claim can be read.
    - `repos/` is listed to the end, after the claims are read.
    - Every claimed ID is in that listing.
    - No two claims name one ID.
- Is a repository whose manifest has no checksum skipped?
- Does a checkpoint that is missing from the listing count as young?
- Is age the store's `LastModified` compared with the pod's clock, and can an object without a time be deleted?
- Is the retention window longer than the slowest writer's `MaxCommitDelay` plus clock differences? ([Garbage needs a grace period from its last possible use](prior-art.md#garbage-needs-a-grace-period-from-its-last-possible-use))
- Is the age of a replaced pack counted from its replacement?
- Is a key that the code doesn't recognize left alone? ([Cleanup deletes only what it recognizes](prior-art.md#cleanup-deletes-only-what-it-recognizes))
- Can GC delete under `names/`, `orgs/`, `auth/`, `audit/`, `events/`, `maintenance/` or `compat/`, or delete the manifest of a named repository?
- In what order are an unnamed repository's objects deleted, and is a run that stops partway safe?

Maintenance:

- Does one repository's failure or slowness keep the others from being maintained?
- Does losing the lease cancel the work in progress? ([Spec 5, section 8.4](spec/05-wal.md#84-scheduling))
- Does a repository that keeps failing get retried at a bounded cost?

## Signing

- Are the signed bytes built from the domain prefix and the raw stored bytes, and never from a re-encoded message? ([Spec 7, section 3](spec/07-signatures.md#3-the-signed-message))
- Does every message type have its own prefix?
- Must both algorithms verify, and does one bad signature by a known key fail the whole message? ([Spec 7, section 7](spec/07-signatures.md#7-verification))
- Is the algorithm taken from the key as well as from the signature, and do the two have to match?
- Is trust decided only by the configured lists, and never by presence in the bucket? ([Spec 7, section 6](spec/07-signatures.md#6-trust))
- Does a key in both lists, or a pod key missing from the trusted list, stop the start?
- Does a revoked key count only through a verified endorsement for the right key and scope, with a bounded chain? ([Spec 7, section 9](spec/07-signatures.md#9-revocation))
- Is a missing endorsement never cached?
- Does rewriting the key set keep every key and field, including unknown ones?
- Can an attacker's entry trigger an unbounded number of key set reads?
- Is every private key file checked for its algorithm and parameter set?

## Authentication

- Can credentials that fail verification ever become the anonymous principal? ([Spec 9, section 3](spec/09-auth.md#3-principals))
- Is the MAC checked in constant time before the token is decoded, and are the steps in the specified order? ([Spec 9, section 4.3](spec/09-auth.md#43-verification-order-and-clock-skew))
- Does each MAC use its own domain prefix?
- Does a missing, unreadable or unknown revocation list refuse every token? ([Spec 9, section 6.2](spec/09-auth.md#62-pod-cache-and-revalidation))
- Is the age of the revocation cache reset only by a successful read?
- Does a subject's cut-off apply to every token and ID token issued before it? ([Disabling must survive a new login](prior-art.md#disabling-must-survive-a-new-login))
- Does a write to the revocations only add entries, move a cut-off forward or drop entries older than 367 days? ([Spec 9, section 6.1](spec/09-auth.md#61-format-and-writes))
- Are the issuer, audience, algorithm, key use, nonce and times of an ID token all checked, against configuration and never against the token itself? ([Spec 9, section 7.2](spec/09-auth.md#72-id-token-verification))
- Can a CLI ID token be used at the browser endpoint, or the other way round?
- Are JWKS fetches limited in rate, and do keys fetched more than 15 minutes ago stop verifying when fetches fail?
- Do all requests to the identity provider use `https` and refuse redirects?
- Does a subject always name its issuer? ([A subject names its issuer](prior-art.md#a-subject-names-its-issuer))
- Is the login cookie bound to the state, the nonce and the PKCE verifier, and cleared once the state matches? ([Spec 9, section 7.4](spec/09-auth.md#74-browser-login-and-loginstate-cookie))
- Does an audit event precede each token, and does a failed audit write stop the issue?
- Do the login pages set the security headers and cookie attributes that the spec lists?
- Do responses avoid telling a caller which check failed?

## Authorization and admission

- Does every route reach the authorizer, with the right action and target? ([Every route goes through one check](prior-art.md#every-route-goes-through-one-check))
- Does an error, an unknown action or a malformed scope deny? ([Spec 9, section 8.3](spec/09-auth.md#83-built-in-authorizer))
- Is every visibility other than public treated as private? ([Spec 9, section 8.1](spec/09-auth.md#81-visibility))
- Can a caller without access tell a missing repository from a private one, by status, body or header? ([Spec 9, section 8.4](spec/09-auth.md#84-git-over-http-check-order))
- Are names compared verbatim, after one normalization that every caller shares?
- Is the decision made on the same repository ID that the request then uses?
- Does admission see every ref update as the client sent it, and the visibility of the snapshot the push commits on? ([Spec 9, section 9](spec/09-auth.md#9-admission))
- Does admission run before any check whose result tells the client about existing refs?
- Is each ref update judged on its own, and does one denial refuse the push? ([Judge each ref update on its own](prior-art.md#judge-each-ref-update-on-its-own))
- Is a read authorized again when the repository's visibility changes during the request?
- Can the API issue a token with `host:admin`, and are scopes on the anonymous principal ignored?
- Does each entry and audit event record the actor that was authenticated, and can a client set its own request ID?
- Does only an explicit denial send its text to the client?

## Git subprocess boundary

- Is the environment built from scratch, without credentials? ([Spec 8, section 4.3](spec/08-git-http.md#43-locking-and-process-isolation))
- Can client input become an option, a configuration value, a path or a protocol version that was not validated?
- Does every git process run in the sandbox, and does a sandbox that can't be set up stop the process? ([ADR 0049](adr/0049-git-sandbox.md))
- Does the sandbox give each command only the access it needs, so that only a push's `receive-pack` can write the cached repository or run hooks, including a hook named in the repository's `config`? ([ADR 0071](adr/0071-git-read-paths-and-process-groups.md))
- Are CPU time, memory and open files limited, and does git inherit no other file descriptor?
- Is every file git wrote opened without following symlinks, and checked to be a regular file?
- Is git's output treated as untrusted, with bounds on its length?
- Is the whole process group killed before the lock is released, whether git exits, fails or is cancelled? ([Git child processes need a reaper](prior-art.md#git-child-processes-need-a-reaper))
- Does a missing or broken `pre-receive` hook refuse the push, and are `receive.fsckObjects`, `receive.unpackLimit` and the other required settings always passed? ([Spec 8, section 6.1](spec/08-git-http.md#61-spooling-and-receive-pack-configuration))
- Is a push ID unguessable and accepted once, and is the quarantine path checked against the push's own repository? ([Spec 8, section 6.2](spec/08-git-http.md#62-the-pre-receive-callback-and-pre-commit-checks))
- Who can connect to the hook socket?
- Does git's exit status reach the client as a failure when the response has already started?

## Webhooks

- Does the cursor move only after a 2xx reply to every event of every entry up to the new value? ([Spec 10, section 5.1](spec/10-webhooks.md#51-cursors))
- Can a cursor value be lowered, or an entry be skipped, by a race, a restart or damage in the bucket?
- Are entries verified before anything from them is sent?
- Is a start value stored before the first event goes out?
- Does one slow or failing receiver leave the others, the sweep and pushes alone? ([Spec 10, section 5.2](spec/10-webhooks.md#52-sweep))
- Does a sender stop at its lease deadline?
- Are redirects refused and certificates checked, and which addresses can a webhook URL reach? ([Outbound HTTP](prior-art.md#outbound-http))
- Is the HMAC computed over the exact bytes that are sent? ([Spec 10, section 3](spec/10-webhooks.md#3-request))
- Are the request time, the response size and the queue length bounded?
- Can a panic while building or sending an event stop the pod?
