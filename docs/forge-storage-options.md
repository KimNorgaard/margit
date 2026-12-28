# Could margit recover collaboration history from object storage alone?

**Exploratory note, December 2026.**
This is a question to revisit after the first production pilot.
[ADR 0078](adr/0078-forge-persistence.md) remains in force.
Operators still need a separate PostgreSQL backup to recover forge data.

Imagine losing every forge pod, its local disk and the PostgreSQL cluster.
With the bucket intact, the deployment configuration, keys and external identity services available, could an operator recover every acknowledged comment, pull request version and profile?
Could they also establish which merges succeeded and safely resume work?

That is the experiment worth running.
Keep PostgreSQL authoritative for now.
First measure a restore and see how far we can improve recovery with the current ownership.
If that still leaves an unacceptable outage or loss of review, compare it with a durable collaboration log in object storage and a PostgreSQL database that can be rebuilt.
If the problem is moving repositories between hosts, try an export first.

## Three independent goals

| Goal | Evidence that would demonstrate it |
|---|---|
| Take a repository elsewhere | A user can inspect its discussions, revisions and review history offline after the original host disappears. |
| Recover without a forge database backup | A fresh deployment reconstructs the acknowledged state and reconciles every pending operation from durable records. |
| Run without a separate SQL service | Several forge replicas serve the required queries, including during restarts, using only disposable local indexes. |

A PostgreSQL projection could meet the second goal while still requiring a PostgreSQL service.
A Git export could meet the first while leaving recovery unchanged.
An asynchronous export can lag behind an acknowledged write.
It cannot establish the second goal by itself.

## What a database restore costs today

An outage and a rollback have different consequences.
During an outage, [core operations](principles.md#keep-core-operations-independent-of-postgresql) can continue and affected collaboration requests fail.
If the pull request API has ever been enabled, [promoting a standby that lacks commits](recovery.md#restore-with-the-pull-request-api) counts as a database restore, even with an intact bucket.

Consider a merge whose conditional write is in flight when the database loses the row reserving it.
If the forge simply resumed from the backup, it could accept a close before the old merge moves the branch.
The storage manifest may be unchanged, so the conditional write can still succeed.
An empty list of receipts at the time of the restore cannot rule this out.

Under [ADR 0087](adr/0087-review-storage.md#restore), even a database-only restore requires stopping every storage writer and obtaining confirmation from the object store operator that no earlier write can still land.
Every repository with review enabled gets a new `restored-` marker.
Under the current protocol this [ends review permanently](recovery.md#give-up-a-review-index) in those repositories.
Git can resume, but a branch requiring approvals can remain blocked.

Run the pilot drill on a disposable deployment.
Measure time to resume Git writes and time to recover discussions.
Verify whether a new pull request can collect approvals and merge into a protected branch.
Find out whether the provider can give the required confirmation and how long it takes.
Compare a lossless failover with a restore that loses a pending merge.
Investigate whether a coordinated restore can preserve review while proving that delayed operations cannot take effect and accounting for every merge outcome.
Keep the existing restore procedure until a replacement has an accepted decision and tests.

With a projection, the goal is to rebuild a lost query database while Git keeps running.
Every decision, including reservations, retry results and handle claims, would have to survive outside the query database.
Restoring the bucket to an earlier point would still need a separate recovery protocol.

## What would have to move?

Today [Git and repository browsing](architecture.md#storage) work without PostgreSQL.
Storage owns Git refs and objects, account bindings and access decisions.
The [review design](adr/0087-review-storage.md) also assigns enforceable approvals, checks and committed merge evidence to storage.
Those decisions stay there under every option below.

The [forge](planned-design.md#forge) has a different responsibility.
PostgreSQL owns profiles and unique handles, pull requests, immutable comparison versions and discussions.
The design also depends on durable request identities, results and pending operations.
The existing Git log cannot reconstruct those facts.
For example, the same source and target commits could have been reviewed in two different pull requests with unrelated discussions.

Moving the discussions alone would leave a database backup requirement.
Two users can claim the same handle in different repositories, so a repository-local log cannot decide who owns it.
Any replacement needs a host-wide authority for that decision.
External services such as an identity provider or OpenFGA would still need their own recovery plans.

## What GitSocial and Gerrit demonstrate

[GitMsg](https://gitsocial.org/f/specs/GITMSG.html) represents a message as a Git commit with structured trailers.
Extensions keep their history on branches.
An edit points to the original message and supplies its replacement content.
Retraction hides a message from ordinary views while its earlier contents can remain in history.
The [GitReview extension](https://gitsocial.org/f/specs/GITREVIEW.html) describes pull requests, inline feedback and review state.
GitSocial also uses a [SQLite cache](https://gitsocial.org/f/documentation/ARCHITECTURE.html) for queries.

[Gerrit NoteDb](https://gerrit-review.googlesource.com/Documentation/note-db.html) keeps metadata in Git with a separate ref per change, for example `refs/changes/45/12345/meta`.
This lets two unrelated reviews advance different ref tips.
It also gives a repository snapshot a natural way to carry the review history and the commits under review together.

Both designs give users a way to inspect their history with ordinary Git tools.
An export would need explicit fetch instructions for any refs outside the usual clone configuration.
It would also need to retain the actual commits needed to reconstruct each diff after source branches move or disappear.
An object ID in a commit message alone does not keep the referenced object reachable.

### Where the models differ

GitReview groups reviews by email and orders them by timestamps, with a hash tie-breaker.
Its tip references can be abbreviated to 12 characters.
Margit binds review decisions to authenticated account IDs, immutable versions and full object IDs.
An imported approval could be useful historical evidence for a reader.
It could never by itself authorize a merge.
Storage would still evaluate the current policy and its own evidence.

Before exposing metadata refs, decide who may fetch them, which fields can leave the host and whether an ordinary repository reader may see every historical revision.
Test a retracted comment containing sensitive information.
An export that includes the original bytes distributes a copy that the operator cannot later recall.
Keep private operational records and credentials out of portable history.

## What would limit scale?

**History size and write contention are separate questions.**
For illustration, 10,000 pull requests with 30 events each give 300,000 commits if every event becomes one commit.
At 1 KiB of message data per event that is about 293 MiB before Git headers, signatures, indexes, packing or compression.
This is arithmetic, not a measured storage cost.
Metadata commits can reuse a tree, but each still has a distinct identity and history to traverse during a rebuild.

The more important case for margit is a busy GitOps repository.
Suppose two reviewers comment on unrelated pull requests while Tekton pushes a new artifact digest.

- On a shared review branch, both comments try to advance the same tip.
  The losing writer has to append against the new parent and preserve the original request's identity across retries.
- With a ref per pull request the comments touch distinct tips.
  Margit still publishes all three changes through one repository manifest compare-and-swap (CAS).
  A competing write can force a retry even when the refs are disjoint.
  Measure the extra object uploads, abandoned objects, compaction work and effect on Git push latency.
- With a separate collaboration manifest, comments can proceed independently of the Git push.
  Two writers to that collaboration manifest can still conflict, and a merge spans two commit points.
  Putting both manifests in one bucket does not make their updates atomic.

Ref count also matters.
The [manifest](../pkg/api/margit/v1/manifest.proto) contains each ref name and its hex object ID.
The [push size check](../internal/wal/push.go) refuses growth above 2 MiB.
At an illustrative 80 to 100 encoded bytes per ref, 10,000 additional refs cost about 0.76 to 0.95 MiB in every manifest.
At 20,000 they cost about 1.53 to 1.91 MiB before normal branches, tags, packs and WAL entries.
One ref per revision would reach that constraint sooner.
Measure actual encoded manifests before adopting a layout.

## Options to compare

| Approach | Main benefit | Cost to establish |
|---|---|---|
| Keep authoritative PostgreSQL | Transactions, uniqueness constraints and indexed queries already exist. Comments do not contend with Git pushes. | Back up and reconcile two stores after a restore. |
| Improve coordinated recovery with PostgreSQL still authoritative | Preserve the current write path and query performance. | Prove delayed writes harmless, reconcile pending operations and establish when review can safely resume. |
| Store GitMsg commits on a review branch | History travels through Git and other implementations can read it. | Serialize appends, resolve edits, enforce access and rebuild query indexes. |
| Store metadata under a ref per change | Independent ref tips and direct access to one review's history. | Bound manifest growth and repository-wide CAS contention. |
| Store native collaboration events in object storage and project them into PostgreSQL | Recover records without a PostgreSQL backup while retaining indexed queries and joins. | Supply ordering, uniqueness, concurrency control, compaction and recovery. Measure how far queries fall behind. |
| Replace the shared projection with disposable SQLite indexes | Run the forge without a separate SQL service. | Rebuild and maintain an index on every replica and handle reads across replicas at different points in history. |
| Export GitMsg from either authoritative store | Improve portability independently of the write path. | Define a versioned mapping, report omissions and test import fidelity. |

### Why start with one collaboration log per repository?

The current [comment transaction](../internal/forge/pulls/comments.go) claims a key scoped to `(repository_id, account_id, idempotency_key)`.
Opening, closing and refreshing a pull request share that key space with comments.
Suppose two pods receive the same account's key, one for a comment on pull request A and one for a close on pull request B in the same repository.
Only one request may succeed.
Independent logs for A and B could both accept the key before a projector sees either event.
Detecting the conflict during replay is too late.

Try a separate collaboration manifest per repository first.
Its conditional update would commit the event, the key claim and the result together, independently of Git pushes.
On a conflict, recheck the key and operation preconditions against the new head.
Measure contention between unrelated reviews before considering finer partitions.
Splitting by pull request would need another way to coordinate key claims or a change to the API contract.
Unique profile handles still need a separate instance-wide authority.

### A candidate for a small experiment

Start with one operation, adding a comment to an immutable pull request version.
Run it first against the current PostgreSQL implementation as a baseline.
Then try a separate collaboration log using the same storage primitives as the Git WAL.
Keep the forge behind the Storage API as required by the [design principles](principles.md#loose-coupling).
Do not give it direct bucket credentials.

1. Authenticate the caller and authorize the operation against the repository and version.
1. Prepare an immutable event with stable repository, pull request, version, thread, comment and actor IDs.
   Include enough information to recognize a retry and distinguish it from a different request using the same key.
1. Publish the event and its idempotency result together by conditionally advancing one durable head.
   An uploaded event that no committed head reaches has no effect.
1. Lose the reply deliberately and retry on another replica.
   Recheck access and return the original comment ID.
   Verify that the discussion contains exactly one copy of the comment.
1. Race two comments with the same account and key on different pull requests in one repository.
   Expect one success and one conflict, with the same outcome after replay.
1. Discard the experiment's projection and rebuild it using only committed data.
   Compare the reconstructed discussion, ordering, identifiers and retry result with the original.

This tests the smallest useful part of the idea.
It leaves two harder problems for a second experiment.

- **A merge whose reply was lost.** Commit a reservation in the collaboration log before asking storage to move the ref.
  Crash after storage moves the ref but before the forge records the result.
  Rebuild with the reservation still pending and prevent a competing close, refresh or merge.
  Resolve it only if [storage's receipt](adr/0092-browser-merge.md#recovery) matches the full reservation, including the marker and expected tips.
  A timeout or missing receipt must leave the reservation in place.
  Repeat with a restore to an earlier point and a delayed request from before the restore.
- **A global identity conflict.** Have two replicas concurrently assign the same handle to different accounts.
  Rebuild from scratch and verify that exactly one account owns it and that existing comments still identify the right author.

Checkpoints would have to retain everything promised to survive log compaction, including operation results needed for safe retries.
Repeat the rebuild after garbage collection.
If the experiment requires a second general-purpose transaction engine, count that maintenance burden in the comparison.

### Queries and replica consistency

Start with a shared PostgreSQL projection.
The forge would submit mutations through the Storage API and acknowledge them only after the authoritative commit.
A projector would read committed events through that API and update the query rows and cursor in one SQL transaction.
Keep a separate cursor for each history, including the repository ID, sequence and event identity where applicable.
If a sequence reappears with a different identity, stop and reconcile the history before serving its projection.

| Operation | Consistency to test |
|---|---|
| Search, pull request lists and reviewer dashboard | Allow bounded lag in displayed activity. Check current access before returning anything. |
| Read a comment immediately after posting it on another replica | Carry the committed event identity to the read. Wait for the projection to include it or read from the authority. |
| Reply to a comment, edit a description or close a pull request | Validate the parent, expected revision or current version against authoritative state at commit time. |
| Reserve a merge | Exclude competing transitions in the collaboration log. Storage still checks admission and commits the Git result. |

Pause the projector between a successful write and the next read.
Measure the wait and the cost of a direct read.
If neither can deliver the promised result within the request deadline, return an explicit failure instead of an apparently complete discussion missing the comment.
Compare this with waiting for projection before replying to the write, including a lost reply after the event committed.

Exercise open pull request lists, thread pagination, comment search and a reviewer's dashboard across private repositories.
Revoke access while a replica is behind.
No cached result may grant access, satisfy admission or disclose a discussion after authorization fails.
Measure the object store load when several empty replicas rebuild at once.

## A benchmark that could change the decision

Count sequential object store requests on the path to acknowledging a write.
For example, reading a head, uploading an event and conditionally replacing the head would take three serial requests.
At 1, 10 or 30 ms per request, those requests alone would take 3, 30 or 90 ms respectively.
This is an illustrative budget, not a measured latency or a claim that three requests suffice.
Account separately for authorization, loading state to validate the write, retries and any wait for projection.

Start with a representative pilot repository and reproduce its event sizes and burst patterns.
Use the same object store, hardware, durability settings and client workload for each candidate.
Vary one dimension at a time before combining the worst cases.
The following are proposed test inputs.

| Dimension | Values to try |
|---|---|
| Repositories | 1, 100, 1,000 |
| Pull requests in the busiest repository | 1,000, 10,000, 100,000 |
| Comments per pull request | 5, 20, 100 |
| Concurrent collaboration writers | 1, 10, 50, 100 |
| Concurrent Git pushes | 0, 5, 20 |
| Object store latency per request | 1, 10, 30 ms |
| Forge replicas | 1, 3, 10 |

Run the same total write rate against one active review, unrelated reviews in one repository and separate repositories.
Include a Git-only control and a run where multiple pipelines update one deployment branch while reviewers comment.
Track the deployed digest through [Tekton](https://github.com/KimNorgaard/margit/issues/629) and [Flux](https://github.com/KimNorgaard/margit/issues/630).

- Record p50, p95 and p99 latency for writes, queries and Git pushes, along with completed operations per second, conflicts, retries and failures.
- Measure time from authoritative commit to visibility on another replica, the age of the oldest unapplied event and time to catch up after a burst of automatic versions.
- Count GETs, PUTs, bytes transferred, manifest size, packed size, maintenance traffic and abandoned objects per successful operation.
- Measure cold start, time to the first consistent page, full rebuild time and the cost of rebuilding every replica.
- Compare recovered state with an independent record of acknowledged operations.
  Resolve ambiguous outcomes by operation ID and check for lost comments, duplicates, incorrect attribution and unconfirmed merges.

## When to reopen the question

Revisit this after a pilot restore drill, a migration request or evidence that operating PostgreSQL blocks a deployment.
Record the acceptable recovery time, push latency budget and operating cost before running the comparison.
Reject any candidate that loses acknowledged data during a query database rebuild, weakens authorization or changes approval semantics.

If portability is the main problem, test a read-only GitMsg export and document which facts cannot round-trip.
If improved recovery with authoritative PostgreSQL meets the pilot's goals, keep the current ownership.
Otherwise, test the native log with a shared PostgreSQL projection against the same drill.
Require a rebuild from an intact bucket to preserve review, allow Git traffic throughout and restore collaboration within the operator's recovery window.
Evaluate disposable per-replica indexes only if operating the SQL service itself remains a deployment obstacle.

Changing ownership would require a new ADR that supersedes the relevant parts of ADR 0078.
It would need a migration and rollback plan for existing PostgreSQL data, a single authority during cutover and a tested procedure for reconciling pending operations.
Until then, keep the current ownership and backup rules.
