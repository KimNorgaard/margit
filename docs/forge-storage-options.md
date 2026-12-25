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
If recovery across two stores proves costly, compare the present design with a durable collaboration log in object storage and a query database that can be rebuilt.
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
| Store GitMsg commits on a review branch | History travels through Git and other implementations can read it. | Serialize appends, resolve edits, enforce access and rebuild query indexes. |
| Store metadata under a ref per change | Independent ref tips and direct access to one review's history. | Bound manifest growth and repository-wide CAS contention. |
| Store native collaboration events in object storage | Recover records without a PostgreSQL backup and preserve margit's identity and operation semantics. | Supply ordering, uniqueness, concurrency control, indexing, compaction and recovery that SQL currently provides. |
| Export GitMsg from either authoritative store | Improve portability independently of the write path. | Define a versioned mapping, report omissions and test import fidelity. |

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
1. Delete the query database and rebuild it using only committed data.
   Compare the reconstructed discussion, ordering, identifiers and retry result with the original.

This tests the smallest useful part of the idea.
It leaves two harder problems for a second experiment.

- **A merge whose reply was lost.** Crash after storage moves the ref but before the forge records the result.
  Recover the pending request, resolve it against storage's operation receipt and prevent a competing close, refresh or merge until the outcome is known.
  Repeat with a restore to an earlier point and a delayed request from before the restore.
- **A global identity conflict.** Have two replicas concurrently assign the same handle to different accounts.
  Rebuild from scratch and verify that exactly one account owns it and that existing comments still identify the right author.

Checkpoints would have to retain everything promised to survive log compaction, including operation results needed for safe retries.
Repeat the rebuild after garbage collection.
If the experiment requires a second general-purpose transaction engine, count that maintenance burden in the comparison.

### Queries and replica consistency

Compare a shared PostgreSQL projection with disposable SQLite indexes on each forge replica.
Use a repository cursor that records both sequence and event identity so a restore that reuses a sequence cannot silently continue the wrong history.
Test a comment written on one replica and immediately read on another.
Measure the cost of waiting for the second replica to catch up or serving the result from authoritative storage.

Exercise open pull request lists, thread pagination, comment search and a reviewer's dashboard across private repositories.
Revoke access while a replica is behind.
No cached result may grant access, satisfy admission or disclose a discussion after authorization fails.
Measure the object store load when several empty replicas rebuild at once.

## A benchmark that could change the decision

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
- Count GETs, PUTs, bytes transferred, manifest size, packed size, maintenance traffic and abandoned objects per successful operation.
- Measure cold start, time to the first consistent page, full rebuild time and the cost of rebuilding every replica.
- Compare recovered state with an independent record of acknowledged operations.
  Resolve ambiguous outcomes by operation ID and check for lost comments, duplicates, incorrect attribution and unconfirmed merges.

## When to reopen the question

Revisit this after a pilot restore drill, a migration request or evidence that operating PostgreSQL blocks a deployment.
Record the acceptable recovery time, push latency budget and operating cost before running the comparison.
Reject any candidate that loses acknowledged data during a query database rebuild, weakens authorization or changes approval semantics.

If portability is the main problem, test a read-only GitMsg export and document which facts cannot round-trip.
If recovery is the problem, first show that a native log can restore collaboration without a database backup within the operator's recovery window.
Only then evaluate whether removing the SQL service itself is worth the cost of per-replica indexes.

Changing ownership would require a new ADR that supersedes the relevant parts of ADR 0078.
It would need a migration and rollback plan for existing PostgreSQL data, a single authority during cutover and a tested procedure for reconciling pending operations.
Until then, keep the current ownership and backup rules.
