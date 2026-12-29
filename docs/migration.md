# Move a repository to another Git server

This procedure retires the whole margit host.
The freeze affects every repository because margit has no read-only switch.
Verify and copy every repository in its own directory before cutting over any of them.
The example uses `acme/widgets`.

## With margit running

Inventory all repositories before the freeze.
For each one, compare its configured default branch with `git ls-remote --symref "$src"`, where `src` is the repository URL.
The copy script requires an existing default branch.
For repositories with no refs, plan to recreate them by hand with the configured branch name and record their empty state.
If a repository has refs but its default branch is missing, agree on a separate migration with its owner before freezing the host.

### Freeze writes

1. Pause automation and stop `margit-store` commands that write to the bucket.
   Close the forge to clients, settle pending operations and stop the forge.
1. [Close storage on the network](recovery.md#close-storage-for-a-restore), including in-cluster access, and end existing client connections.
   Keep the storage pods running and allow only the migration administrator to reach them.
   While that administrator can still fetch, request `/acme/widgets.git/info/refs?service=git-receive-pack` with GET from outside the cluster and from each previously allowed namespace.
   This asks for a ref advertisement without sending a push.
   Stop if any probe gets a response from storage, even a refusal.
1. Drain in-flight requests and account for every write with an unknown outcome.
   A matching request in the [signed log](spec/13-storage-api.md#9-write-ahead-log) can confirm a commit.
   Absence from the log or unchanged refs cannot exclude a late write.
   If a write could still land, stop the migration.
1. Repeat the inventory and default branch checks under the freeze.
   Stop if any repository lacks a migration plan.
1. Run [`margit admin verify --git acme/widgets`](recovery.md#check-the-bucket) as a host administrator and stop on any error or reported problem.
   With signed-in read access, save the response to `GET /-/api/v1/repos/acme/widgets/wal?limit=1` outside the bucket with the configured trusted and revoked key IDs.
   Check that the newest entry has `repository_id`, `seq` and `entry_id`, and that its sequence matches the verification report.
   Keep this record private for the [offline check](#with-only-the-bucket).

### Copy and compare

As the migration administrator, run the following in Bash on the new server, in an empty private directory on a case-sensitive filesystem.
Set `src` to the repository URL over the administrator's private connection and use a credential helper.
This creates a new bare repository that nobody else can write to yet.

```bash
set -euo pipefail
umask 077
export LC_ALL=C GIT_NO_REPLACE_OBJECTS=1
src=https://git.example.org/acme/widgets.git
dst="$PWD/widgets.git"
mkdir "$dst"
git init --bare --object-format=sha1 "$dst"
git ls-remote --symref "$src" | sort >before
git clone --mirror --no-local "$src" source.git
head=$(git --git-dir=source.git symbolic-ref HEAD)
git --git-dir=source.git rev-parse --verify HEAD
git --git-dir=source.git push --atomic "$dst" 'refs/*:refs/*'
git --git-dir="$dst" symbolic-ref HEAD "$head"
git --git-dir="$dst" fsck --full
git --git-dir=source.git rev-list --objects --all --no-object-names | sort >source.objects
git --git-dir="$dst" rev-list --objects --all --no-object-names | sort >destination.objects
diff -u source.objects destination.objects
git ls-remote --symref "$src" | sort >after
git ls-remote --symref "$dst" | sort >destination
diff -u before after
diff -u after destination
```

All three comparisons must be empty.
They cover reachable object IDs, changes to the advertised refs, the target of `HEAD`, annotated tag objects and their peeled targets.
Keep the results and record the time from the freeze to the last comparison.
Stop on any error or difference and keep both repositories closed to writers.

### Rehearse the copy

Use a disposable, empty `acme/widgets` and set `src` to its URL.
Point the CLI at the same host.
Prepare the source in a separate directory before the freeze.

```sh
set -eu
mkdir seed
cd seed
git init --object-format=sha1 -b stable
echo a >payload
git add payload
git commit -m first
git branch next
git tag -a v1 -m first
echo b >payload
git commit -am second
git switch next
echo c >payload
git commit -am other
git push "$src" stable next refs/tags/v1
margit repo edit acme/widgets --default-branch refs/heads/stable
```

Follow the [freeze](#freeze-writes) and [copy](#copy-and-compare) steps above.

On `8137e527` the Smart HTTP and Storage API handlers ran on loopback with the in-memory object store and a test authorizer that refused Git writes during the freeze.
Git 2.98.0 received HTTP 403 when it tried to create a branch in the disposable repository.
`margit admin verify --git` checked one pack at sequence 3 and reported no problems.
All three comparisons and `fsck` passed for ten reachable objects, including three commits, three trees, three blobs and the annotated tag.
Changing only the destination default branch to `next` made the last comparison fail.
The freeze through the last successful comparison took 3.60 seconds, including 2.76 seconds for the Bash block.
The test used Go helpers to seed the repository and the WAL writer to set the default branch.
It ran the Bash copy block and skipped the seed script, including `margit repo edit`.
The rehearsal excluded the network freeze, saving the log entry, concurrent writers and a real object store.

## Cut over or roll back

- Save the [ref policy](spec/13-storage-api.md#63-ref-policy) and record the visibility, access grants and webhook configuration before shutting down margit.
  Recreate these on the destination, including required checks and their reporters.
- Check account bindings and [suspensions](deployment.md#account-suspension-in-production) against current records before granting access.
  Keep suspended accounts disabled and issue new service-account tokens for automation.
- Git preserves signatures.
  The destination decides which ones it can verify.
  Have users register their current [SSH signer keys](deployment.md#signer-keys) on the destination.
- After the freeze, [back up the bucket](recovery.md#backup) for the signed log, host audit events, review evidence and unreachable objects.
  Old approvals and check results do not count on the new host.
  If the forge uses PostgreSQL, [dump the database](recovery.md#back-up-the-database) to keep profiles, pull requests and comments.
  Verify the fresh backups before retiring the originals.
- Test access and protection on every repository before opening the destination to writers.
  Switch users and automation to the new URLs and keep the old host closed.

To roll back, first close the destination to clients and drain pending writes.
For every repository, use Bash with `set -o pipefail` to compare `git ls-remote --symref "$dst" | LC_ALL=C sort` with the saved `destination` file or the recorded empty state.
Check the destination's history and audit logs for intervening writes, including pull requests and access changes.
If any check fails, anything changed or the outcome is uncertain, keep both hosts closed and reconcile before reopening either.
Only when all writes are accounted for can you switch clients back and reopen margit.

## With only the bucket

margit has no offline export command.
Starting a storage pod needs write access for the [startup probe](architecture.md#storage-invariants).
A reader needs Git, code that understands the [stored formats](spec/04-formats.md), space for a private copy and permission to read and decrypt the objects.

1. Stop all writers and drain outstanding writes.
   [Find the repository ID](recovery.md#find-the-repository-id) and read one `repos/<id>/manifest`.
   Follow its entries and checkpoint chain for the entire [signed log](spec/05-wal.md#2-the-log).
   Never select entries or packs by listing the bucket.
1. Check every sequence from 1 through the manifest's `seq` and verify the [signatures](spec/07-signatures.md) with `auth/signing-keys`, independently retained trusted and revoked key IDs and any required endorsements.
   The name claim is unsigned.
   Check the organization and repository name in the signed [`CreateRepository` entry](spec/04-formats.md#44-createrepository) at sequence 1.
   Check the [manifest against the signed head](spec/05-wal.md#21-checking-a-manifest).
   Stop if the head lacks a signed state hash or any check fails.
1. Match the repository ID, sequence and [head entry ID](spec/13-storage-api.md#91-entry-ids) to the independent record from the [freeze](#freeze-writes).
   An older snapshot can pass every signature check.
   After an unplanned loss, earlier log samples and clones can show missing changes but cannot prove the final state.
   If the record differs or no independent evidence establishes the final committed head, keep the copy isolated and do not cut over.
1. Build a fresh [bare repository](spec/08-git-http.md#41-repository-layout) from this manifest's refs, default branch and live packs and indexes.
   Check the size and SHA-384 of each pack and index before using it.
   Replaced packs can be gone after compaction and GC.
   Run `git verify-pack` on each index and `git fsck --full --strict`.
   Compare every ref name and object ID with the checked manifest and verify that symbolic `HEAD` names its default branch.
1. For a repository with an existing default branch, run the entire [copy and compare block](#copy-and-compare) with `src=file:///absolute/path/to/the/rebuilt.git` pointing to the rebuilt repository.
   This pushes to a new destination and compares its advertised refs and reachable object IDs with the rebuilt source.
1. For [cutover](#cut-over-or-roll-back), take `ref_policy` and `visibility` from the checked manifest.
   Keep the repository private unless visibility is explicitly public.
   The OIDC scope map and webhook configuration need separate copies from the deployment.

### Offline rehearsal

At `8137e527` a temporary test in `internal/compact` used the in-memory object store.
It pushed 15 commits to `main` and added `stable` and an annotated tag `v1` at `main~1`.
It made `stable` the default and compacted 16 packs into one, folding all 18 log entries into a checkpoint.
It removed the source checkout and gave the reader only GET access, with all replaced packs unavailable.

With Go 1.27.5 under `-race` and Git 2.98.0 the checks and rebuild took 0.63 seconds, excluding setup and compaction.
The reader used `wal.Guard.Read`, `checkpoint.Read` and `wal.Read`, then `cache.Fetch` and `cache.WriteMeta`.
The Git checks passed and both branches, `HEAD`, the tag and its peeled target and all 46 reachable object IDs matched.
The test used a known repository ID and compared the rebuild with refs and object IDs saved before deleting the checkout.
It skipped the name lookup, the signed creation name check, copying to a second repository, remote storage, encryption and key revocation.

To repeat the separate repack and checkpoint tests in the checkout, run `go test -race -count=1 -run '^(TestRepack|TestFold)$' ./internal/compact`.
