# Recovery

This runbook covers damaged objects, going back to an earlier state, and the loss of a pod, a bucket or the [forge database](#forge-database).
For the deployment itself see [deployment.md](deployment.md), and for the object keys [Spec 3](spec/03-bucket-layout.md).

The bucket holds all repositories, so most of this is about restoring objects.
margit has no restore command yet ([#34](https://github.com/KimNorgaard/margit/issues/34)), so the steps use the AWS CLI.
The examples use the buckets `margit` and `margit-backup`, the organization `acme` and the repository `widgets`.

## What needs a restore

| Problem | What to do |
|---|---|
| A pod or its cache volume is lost | Nothing. A new pod downloads each repository again when it is first used. |
| A pod dies during a push | Push again. The push either landed completely or not at all, and git reports `Everything up-to-date` if it landed. |
| The cache directory is deleted under a running pod | Restart the pod. |
| A file in the cache is damaged | Nothing. Each pod checks its cache once an hour and downloads damaged files again. |
| `verify` reports a pack, index, WAL entry or checkpoint | [Restore the object](#restore-a-write-once-object) |
| A manifest is damaged, or a repository must go back | [Restore the manifest](#restore-a-manifest) |
| Clones of a repository fail with missing or corrupt objects after a push | [Restore the manifest](#restore-a-manifest) from before that push, before GC deletes the packs that compaction replaced ([ADR 0068](adr/0068-compromised-git-during-a-push.md)). `verify` doesn't detect this yet ([#652](https://github.com/KimNorgaard/margit/issues/652)). |
| A name claim is damaged | [Repair the claim](#repair-a-name-claim) |
| The bucket is lost | [Restore the bucket](#restore-a-bucket) |

## Prepare

### Keys

The private signing keys and the token keys are not in the bucket.
Back up both, and the list in `-trusted-key-ids`.

- Without the private signing keys, rotate to a new pair ([Signing keys](deployment.md#signing-keys)).
  Old entries stay valid as long as their key IDs are trusted.
- Without the token keys, every access token is invalid and must be issued again.

### Versioning

**Never turn on versioning or object lock for margit's bucket on Ceph RGW.**
With either, concurrent pushes to a repository all succeed there and all but one are lost ([#543](https://github.com/KimNorgaard/margit/issues/543)).
The startup probe usually detects it, and the pod then refuses to start.
Pods that were running when it was turned on don't notice.
Without versioning, an earlier manifest can come only from a [backup](#backup).

On other stores, turn on bucket versioning, because a manifest is overwritten by every push and only an old version of it can bring back an earlier state.
Concurrent pushes to a versioned bucket were tested on SeaweedFS 4.57 and RustFS 1.0.7, and not on AWS S3 or GCS.

Don't set a default object lock retention on the bucket:

- Some stores, such as versitygw, then refuse writes without a checksum, and margit sends none.
  The pod fails its startup probe.
- On stores that accept the writes, every object version is kept until its retention ends.
  That includes each version of the manifests and leases, and everything GC deletes.
  With webhooks on, `events/lease` alone gets a new version about every 5 seconds.

To protect the audit log, turn on object lock without a default retention, and set the retention on each object under `audit/` from a job outside margit:

```sh
aws s3api put-object-retention --bucket margit --key "audit/<ulid>" \
  --retention Mode=COMPLIANCE,RetainUntilDate=<time>
```

An event can be deleted until the job has run.
The same API call was tested on versitygw 1.12.0 only.

Expire noncurrent versions, for example after 7 days, so that objects GC deletes don't stay forever.

```sh
aws s3api put-bucket-versioning --bucket margit --versioning-configuration Status=Enabled
```

### Backup

Versioning doesn't protect against the loss of the bucket, so copy it to another one.
Turn on versioning there too, and keep its noncurrent versions.
A damaged object in `margit` overwrites the intact copy at the next backup, and then only the older version is good.

Copy the name claims and manifests first and everything else after them.
A manifest then never names an object that the copy lacks, and pushes can go on.

```sh
at=$(date -u +%Y%m%dT%H%M%SZ)
aws s3 cp --recursive s3://margit/names/ "s3://margit-backup/$at/names/"
aws s3 cp --recursive s3://margit/repos/ "s3://margit-backup/$at/repos/" --exclude '*' --include '*/manifest'
aws s3 sync s3://margit s3://margit-backup/objects \
  --exclude 'names/*' --exclude 'repos/*/manifest' \
  --exclude 'events/*' --exclude 'maintenance/*' --exclude 'probe/*' --exclude 'sessions/*'
```

- In the other order, a push during the copy leaves a manifest that names a missing pack.
  margit refuses that repository after a restore.
- Finish within 6 days.
  GC deletes replaced objects after 7, and an older manifest may still name them.
- `objects/` is shared by all backups and only grows.
  Don't use `--delete`, because older backups need objects that GC has deleted from `margit`.
- Leave out `sessions/` on backup and restore.
  A backup can contain a session record without a later logout marker.
  Restoring that record with the same token keys could let a signed-out user back in.
- `events/`, `maintenance/` and `probe/` hold state of running pods.
  margit creates what it needs of them again.

### Check the bucket

margit doesn't scan the bucket for damage on its own.
Schedule `margit admin verify` for every repository, so you find damage while an intact copy still exists.
It reads every object of the repository.
Add `--git` to also find git objects that are missing from intact packs, and pack indexes that don't match their pack.
That check needs free space on the pod's cache volume for the whole repository ([Sizing](deployment.md#sizing)).

The token needs `host:admin` to verify, and read access to see the repositories, because `host:admin` alone lists none.
Issue it with `-scope=host:admin -scope='acme/*:read'`, as [Commands in a pod](deployment.md#commands-in-a-pod) shows.

```sh
for org in acme; do
  repos=$(margit repo list "$org" --json | jq -r '.[] | .org + "/" + .name')
  [ -n "$repos" ] || echo "no repositories found in $org"
  for repo in $repos; do
    margit admin verify "$repo" || echo "$repo has problems"
  done
done
```

Alert on these too:

- `margit_manifest_refused_total` rises when a pod refuses a damaged or restored manifest.
- `margit_cache_corrupt_total` rises when a file in a pod's cache was damaged.
- A log line that starts with `gc:` at level `ERROR` names a damaged claim, or a repository that GC skipped.

## Find the repository ID

Objects are stored under the repository's ID, and the name claim holds it.

```sh
aws s3 cp s3://margit/names/acme/widgets - | LC_ALL=C grep -aoE '[0-9A-HJKMNP-TV-Z]{26}'
```

If the claim is damaged, read it from a backup.
Without one, look for the name in the first WAL entry of every repository:

```sh
mkdir first
aws s3 cp --recursive s3://margit/repos/ first/ --exclude '*' --include '*/wal/00000000000000000001-*'
find first -type f -exec perl -0777 -ne '
  BEGIN { $m = "\n" . pack("C/a*", shift) . "\x12" . pack("C/a*", shift) . "\x1a" }
  print "$ARGV\n" if index($_, $m) >= 0' acme widgets {} +
```

The ID is the directory below `first/`.
Two IDs mean that one creation failed partway, and the one to use is the one that has packs.

## Restore a write-once object

Packs, indexes, WAL entries and checkpoints are written once, so any intact copy is the right one.
`verify` prints the key.
If the copy in the backup is damaged too, take an older version of it.

```sh
key=repos/01JF.../packs/01JG....pack
aws s3 cp "s3://margit-backup/objects/$key" "s3://margit/$key"
margit admin verify acme/widgets
```

Pods need no restart.
GC keeps a restored pack for at least 7 days after the restore, even one that compaction had replaced.
If the object was deleted and the bucket has versioning, copy the last version back, as [Restore a manifest](#restore-a-manifest) shows.

Without a copy, the repository can't be repaired.
Create a new repository and push to it from a clone.

## Restore a manifest

This takes the repository back to the push that wrote the old manifest.
Later pushes are lost, default branch and visibility changes included, so tell its users to push again.

A manifest can be restored for about 7 days after it was replaced.
After that, GC may have deleted packs that only it names.

1. List the versions and pick one:

   ```sh
   id=01JF...
   aws s3api list-object-versions --bucket margit --prefix "repos/$id/manifest" \
     --query 'Versions[].[VersionId,LastModified,IsLatest]' --output text
   ```

1. Copy the whole repository as it is now:

   ```sh
   aws s3 sync "s3://margit/repos/$id" "s3://margit-backup/before-restore/$id"
   ```

   Once the old manifest is in place, the next GC run deletes packs and entries that only the newer one names, if they are more than 7 days old.
   GC runs once an hour, so without this copy you may not be able to undo a wrong choice.

1. Copy the old version over it:

   ```sh
   aws s3api copy-object --bucket margit --key "repos/$id/manifest" \
     --copy-source "margit/repos/$id/manifest?versionId=<version>"
   ```

   Without versioning, copy the manifest from a backup instead:

   ```sh
   aws s3 cp "s3://margit-backup/<backup>/repos/$id/manifest" "s3://margit/repos/$id/manifest"
   ```

1. Restart every pod:

   ```sh
   kubectl rollout restart deploy/margit && kubectl rollout status deploy/margit
   ```

   A running pod refuses the older manifest, because it has seen a newer one ([ADR 0052](adr/0052-signed-state-hash.md)).
   Until its restart the repository is unavailable on that pod, and other repositories are not affected.

1. Run `margit admin verify --git acme/widgets`.
   If it reports missing objects, the version is too old.
   Pick a newer one, or restore the missing objects from a backup.

1. If webhooks are on, and only once `verify` reports no problem, delete the repository's cursor:

   ```sh
   aws s3 rm "s3://margit/events/cursors/$id"
   ```

   The cursor is ahead of the restored manifest, so margit sends no events for new pushes until they pass it.
   Until then, the pod that sweeps logs `webhook cursor is ahead of the manifest` for each webhook, every 10 seconds.
   Without a cursor, margit sends events for the pushes of the last hour, some of them perhaps again.
   Do this within an hour of the rollout, or events of the first pushes after it are lost.

To undo the restore, copy `before-restore/$id` back, the manifest last, and restart every pod again.

Event IDs repeat after a restore, because they come from the repository ID, the sequence number and the ref.
A receiver that drops IDs it has already seen can therefore drop events of new pushes.
Clear its list of seen IDs, or start its work by hand.

## Repair a name claim

A damaged claim makes the repository unavailable or not found.
While it exists, GC also deletes no unnamed repository in the bucket.
The log of the pod that runs GC names the claim's key.

**Never delete a damaged claim.**
Overwrite it.
Without a claim, GC takes the repository for an abandoned one and deletes it, at once if its last push is more than 7 days old.
If a claim is missing, stop all pods until you have written it again.

1. Copy the claim from a backup:

   ```sh
   aws s3 cp "s3://margit-backup/<backup>/names/acme/widgets" s3://margit/names/acme/widgets
   ```

   Without a backup, [find the repository ID](#find-the-repository-id) and write a new claim:

   ```sh
   { printf '\010\001\022\020'; head -c 16 /dev/urandom; printf '\032\032%s' "$id"; } > claim
   aws s3 cp claim s3://margit/names/acme/widgets
   ```

1. Restart every pod, because a pod keeps each claim it has read in memory.
1. Run `margit admin verify acme/widgets`.

Writing the wrong ID gives readers of `acme/widgets` another repository, so compare its content before you tell anyone.

## Restore a bucket

Restore to a new, empty bucket, so nothing of the old state mixes in.

1. Stop all pods.
1. Pick a backup and copy it:

   ```sh
   at=20261217T120000Z
   aws s3 sync s3://margit-backup/objects s3://margit-restored --exclude 'sessions/*'
   aws s3 cp --recursive "s3://margit-backup/$at/repos/" s3://margit-restored/repos/
   aws s3 cp --recursive "s3://margit-backup/$at/names/" s3://margit-restored/names/
   ```

1. Check that the new bucket has no objects under `sessions/`, even if you keep the token keys.
   Browser users sign in again after recovery.
1. Replace the token keys, which makes every access token invalid.
   `auth/revocations` is as old as the last backup, so a token revoked after it would work again.
   If you know every token revoked since then, you can keep the keys and revoke those tokens with `margit-store token revoke` on the new bucket, before any pod serves it.
1. Point `-bucket` at the new bucket, and start the pods with the same signing keys and `-trusted-key-ids`.
1. Verify every repository, as in [Check the bucket](#check-the-bucket).
1. Set up [versioning](#versioning), where the store allows it, and the backup for the new bucket.

Pushes after the backup are lost, and their event IDs repeat, as in [Restore a manifest](#restore-a-manifest).

## Forge database

This section applies only if you created the optional [forge database](deployment.md#forge-database).
Git and the repository browser run without it.

The database holds the migration ledger and, from schema version 2, the `profiles` table.
[ADR 0078](adr/0078-forge-persistence.md) makes PostgreSQL the only owner of profiles, pull requests, versions and comments.
The forge writes only profiles so far, and only with [handle assignment](deployment.md#profiles) on.
Neither the bucket nor a projection rebuild can recreate them.

The commands use three [libpq services](https://www.postgresql.org/docs/17/libpq-pgservice.html) that you manage outside margit:

- `forge` is the production database.
- `forge-restore` is the database `forge_restore` on a separate drill server, with the role `migrator`.
- `forge-restore-admin` is the maintenance database on the drill server, with a role that can create databases owned by `migrator`.

Write a second DSN file for `forge_restore`, here `/run/secrets/forge-restore-db`.
Leave `PGSERVICE` unset, because `margit-forge` refuses to run with it.
Use `pg_dump` and `pg_restore` of the server's major version.

### Back up the database

Back up on a schedule and before the first `margit-forge database migrate` of each upgrade.
Use the old build for the pre-upgrade check.
If a migration stops between steps, keep that backup and follow the retry instructions below.
Neither build may recognize the intermediate ledger as current.
Don't run a migration during the backup, or the saved ledger may not match the dump.

```sh
umask 077
at=$(date -u +%Y%m%dT%H%M%SZ)
cat > ledger.sql <<'SQL'
SELECT version, name, checksum, extract(epoch FROM applied_at)
FROM margit_collaboration.schema_migrations ORDER BY version;
SQL
margit-forge database check -database-dsn-file /run/secrets/forge-db &&
  pg_dump -Fc --file="forge-$at.dump" service=forge &&
  psql -XAt -v ON_ERROR_STOP=1 -d service=forge -f ledger.sql > "forge-$at.ledger"
```

- If any command fails, delete the files and run the backup again.
- Store the dump and the ledger encrypted, away from the database server, and note which margit build made them.
- Roles, passwords and grants on the database itself are not in the dump.
  Keep their definitions with the server's configuration.
- Everything written after the dump is lost in a restore.

### Restore the database

Run these steps on the drill server on a schedule, and with the first backup after each migration.
For a real restore, stop all `margit-forge database` jobs and point the `forge-restore` services and DSN file at a new database on the production server.
Restore only dumps you made, because a dump can run any SQL as the restoring role.

1. Create the `migrator` role if the server lacks it, and then an empty database:

   ```sh
   psql -X -v ON_ERROR_STOP=1 -d service=forge-restore-admin \
     -c 'CREATE DATABASE forge_restore OWNER migrator TEMPLATE template0'
   ```

   If the name is taken, stop.
   Choose a new name and update the creation command, restore service and DSN file together.
   Record the server and database you actually created.
   Never restore over an existing database.

1. Restore the dump:

   ```sh
   at=20261217T120000Z
   pg_restore --no-owner --no-acl --exit-on-error --single-transaction \
     --dbname=service=forge-restore "forge-$at.dump"
   ```

1. Compare the ledger with the backup, and check it with the build that made the backup:

   ```sh
   psql -XAt -v ON_ERROR_STOP=1 -d service=forge-restore -f ledger.sql > restored.ledger &&
     diff "forge-$at.ledger" restored.ledger &&
     margit-forge database check -database-dsn-file /run/secrets/forge-restore-db
   ```

   `diff` must print nothing, and `check` must print `collaboration schema matches this build`.

1. If the ledger has version 2, check that the `profiles` table accepts a new row, without keeping it:

   ```sh
   psql -X -v ON_ERROR_STOP=1 -d service=forge-restore <<'SQL'
   BEGIN;
   INSERT INTO margit_collaboration.profiles (account_id, handle)
   VALUES ('00000000000000000000000000', 'user-aaaaaaaaaaaaaaaa');
   ROLLBACK;
   SQL
   ```

   `psql` must print `INSERT 0 1` and then `ROLLBACK`.

1. Keep the destination isolated until you restore and verify grants and revocations on the database and its objects.
   Check `PUBLIC` privileges including `CONNECT` and `TEMPORARY`.
   The dump omits database privileges and `--no-acl` skips object privileges.
1. After a drill, verify the recorded server and database name and drop only the copy created for that drill.
   After a real restore, run `migrate` if the deployed build is newer.
   Disable handle assignment on all pods and [restore missing handles](#restore-missing-handles) before cutover.
   Point the production DSN files, including the one of `margit-forge serve`, and the `forge` service at the new database.
   Restart every forge pod, because `serve` reads its DSN file only at startup, and take a new backup.
   Keep assignment off until the missing handles are restored and every forge pod uses the new database.
   Keep the damaged database until you have finished investigating.

If a step fails, leave production on its current database:

- After a failed `pg_restore`, verify the recorded server and database name before dropping only the new copy and starting again.
  The transaction normally leaves it empty, but a lost connection can hide a commit.
- After a failed `migrate`, run `check`.
  Completed steps stay committed, so fix the cause and run `migrate` again if `check` reports `needs a migration`.
- If `check` reports `incompatible collaboration schema`, use the build that last migrated the database, or restore.
  Never edit the ledger.
- If `check` reports `no collaboration schema` on an existing installation, check the DSN file, then restore.
  **Never run `bootstrap` to repair it.**
  It creates an empty schema that passes `check` and hides the loss.
- To go back to an older build, restore the backup from before the migration, because that build refuses a newer schema.

### Reconcile with storage

A dump and a [bucket backup](#backup) represent different points in time.
If you never turned on [handle assignment](deployment.md#profiles), you can restore either one alone, because the forge then has no record that refers to storage.
With it, a profile names a storage account.
A restored database then also needs the steps in [Restore missing handles](#restore-missing-handles).
Turn assignment off before you restore the bucket too, and leave it off until the storage accounts are reconciled and production uses the restored bucket.

Before the forge accepts collaboration writes, ADR 0078 requires a restore of either store, even of one manifest, to follow this order:

1. Stop the affected collaboration writes and drain operations in flight.
1. Restore, then start a new operation epoch so that storage rejects delayed requests.
1. Reconcile accounts, repositories, version commits and operation outcomes with storage.
1. Rebuild the projection from the verified WAL.
1. Reopen the records that match, and keep disputed ones blocked.

The epoch, the outcome lookup and the [projector](https://github.com/KimNorgaard/margit/issues/49) are not built, and editing rows by hand can't replace them.

### Restore missing handles

This section applies if you ever ran `margit-forge serve` with `-profile-assign-handles`, or plan to.

A handle belongs to one account forever, and only the `profiles` table records which.
A restore loses the handles assigned after the dump, and another account could then take one.
[ADR 0082](adr/0082-forge-profiles.md) therefore blocks new handles after a restore until the lost ones are back.
margit can't detect that a database was restored, so the operator has to keep assignment off.

Before you turn on assignment, set up a history of the `profiles` table that covers the time between dumps and survives the loss of the database server.
For example, configure a [synchronous standby](https://www.postgresql.org/docs/17/warm-standby.html#SYNCHRONOUS-REPLICATION) in a separate failure domain and require it to flush every acknowledged assignment.
Keep that requirement in place during failover or stop assignments.
A standby also replays accidental deletions.
Keep a protected physical base backup and a complete WAL history for point-in-time recovery to before any destructive change.
A [PostgreSQL WAL archive](https://www.postgresql.org/docs/17/continuous-archiving.html) needs a physical base backup for replay.
A logical dump cannot serve as that base, and asynchronous archiving can miss the latest commits.
If you cannot prove the history is complete, leave assignment disabled.
The dumps alone aren't enough, and neither the bucket nor margit's logs hold any handles.

After a restore:

1. Before any forge pod uses the restored database, remove `-profile-assign-handles` from every pod and stop the pods that still run with it.
   Existing profiles are kept, and people can sign in.
   The [profile page](deployment.md#profile-page) tells a person whose handle was lost that they have no profile, and doesn't create one.
1. Get every `account_id`, `handle` and `created_at` from the history, up to the last commit before the loss.
   If the damaged database can still be read, compare it with the history too.
1. Insert the missing rows in one transaction, without changing existing rows.
   Stop if an account has two handles or a handle has two accounts, and find out which row is right.
1. Compare the whole table with the history again, and take a new backup.
1. Finish the production cutover in [Restore the database](#restore-the-database) with assignment still off.
1. Set `-profile-assign-handles` again only when every forge pod uses the reconciled database.

If the history has a gap, or you can't tell whether it has one, keep assignment off.

## What is tested

`TestRecovery` in `cmd/margit-store` runs the manifest, claim and bucket restores against real pods.
`TestRestoredManifest` in `internal/eventbridge` shows that deleting the cursor brings webhook events back.
It also shows that margit refuses a backup in the wrong order and a manifest that is too old.
`TestCorruptBucket` covers the repair of every kind of object, and `TestCrash` a pod that dies during a push.

The AWS CLI commands were run against RustFS 1.0.7 with versioning on.
They were not run against AWS S3.
The `kubectl` commands were not run.
On GCS the same steps apply, but the commands differ and were not tested.

The tests in `internal/forge/collabdb` and `cmd/margit-forge` cover the upgrade from version 1, the constraints of `profiles`, interrupted migrations, concurrent migrators, damaged ledgers and the messages of `check`.
The backup and restore drill passed on PostgreSQL 17.12 with separate databases on one test server.
That drill used schema version 1, so the insert into `profiles` was not part of it.
