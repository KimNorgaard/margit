# Recovery

This runbook covers damaged objects, going back to an earlier state, and the loss of a pod, a bucket or the [forge database](#forge-database).
For the deployment itself see [deployment.md](deployment.md), and for the object keys [Spec 3](spec/03-bucket-layout.md).
To move Git history to another server, see [Move a repository](migration.md).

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
| `verify` reports a pack, index, WAL entry, checkpoint or review index node, except as in the next two rows | [Restore the object](#restore-a-write-once-object) |
| `verify` reports `the entry signs review state, and the manifest has none`, `the entry signs no review state, and the manifest has some` or `the entry signs other review state` for a WAL entry | Don't restore the WAL entry, because it is intact. The review state in the manifest isn't what the entry signs, and pods refuse the manifest. Keep a copy of the manifest and find out who changed it. If you then [restore an older manifest](#restore-a-manifest), review ends in the repository for good, and that procedure was [not rehearsed as a whole](#what-is-tested). |
| `verify` reports `the entry signs a ref policy, and the manifest has none`, `the entry signs no ref policy, and the manifest has one` or `the entry signs another ref policy` for a WAL entry | Don't restore the WAL entry, because it is intact. The ref policy in the manifest isn't what the entry signs, and pods refuse the manifest. Keep a copy of the manifest and find out who changed it. To go back to an older manifest, follow [Restore a manifest](#restore-a-manifest). |
| A manifest is damaged, or a repository must go back | [Restore the manifest](#restore-a-manifest) |
| Clones of a repository fail with missing or corrupt objects after a push | [Restore the manifest](#restore-a-manifest) from before that push, before GC deletes the packs that compaction replaced ([ADR 0068](adr/0068-compromised-git-during-a-push.md)). `verify` doesn't detect this yet ([#652](https://github.com/KimNorgaard/margit/issues/652)). |
| A name claim is damaged | [Repair the claim](#repair-a-name-claim) |
| The bucket is lost | [Restore the bucket](#restore-a-bucket) |
| The account directory must move to a new epoch or to version 2 | [Recover the account directory](#recover-the-account-directory), which needs an intact live directory |
| A pull request stays `merging` and the forge logs `code manifest_too_large` | Nothing to restore. [Make room in the manifest](#finish-a-merge-at-the-manifest-cap). |
| Setting a ref policy gives a 409 with the code `manifest_too_large` | Nothing to restore. [Make room in the manifest](#make-room-for-a-ref-policy). |
| A CI system's `pending` was refused with `manifest_too_large`, and the commit still has an earlier `success` | Nothing to restore. [Clear the earlier success](#clear-an-earlier-check-success). |
| `auth/signer-keys` is lost, damaged, or may have been written with a stolen signing key | [Restore the signer keys](#restore-the-signer-keys) |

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
  --exclude 'events/*' --exclude 'maintenance/*' --exclude 'probe/*' --exclude 'sessions/*' \
  --exclude 'repos/*/review-observations/*'
```

If you use [signer keys](deployment.md#signer-keys), also keep a copy for each backup, and store its digest outside both buckets:

```sh
aws s3 cp s3://margit/auth/signer-keys signer-keys
sha256sum signer-keys
aws s3 cp signer-keys "s3://margit-backup/$at/auth/signer-keys"
```

- In the other order, a push during the copy leaves a manifest that names a missing pack.
  margit refuses that repository after a restore.
- Finish within 6 days.
  GC deletes replaced objects after 7, and an older manifest may still name them.
- `objects/` is shared by all backups and only grows.
  Don't use `--delete`, because older backups need objects that GC has deleted from `margit`.
- `objects/` includes the unsigned [Gitea statuses](deployment.md#gitea-commit-statuses) under `compat/statuses/`.
  They can rewind on restore or be newer than the dated manifests, even for commits missing from the restored repository.
  Keep `-gitea-status` off if the restored repository's readers should not see those rows.
- Leave out `sessions/` on backup and restore.
  A backup can contain a session record without a later logout marker.
  Restoring that record with the same token keys could let a signed-out user back in.
- Leave out `repos/<id>/review-observations/` on backup and restore ([ADR 0094](adr/0094-review-node-retention.md)).
  They say which review nodes the live bucket named and when, which isn't true of a restored one.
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

Packs, indexes, WAL entries, checkpoints and review index nodes are written once, so any intact copy is the right one.
`verify` prints the key.
It names only the first bad node of a review index, so run it again after each restored node.
If it reports a missing review index node, run it again before you restore anything.
GC deletes a node at the earliest about 7 days after a commit replaced it, so a run that takes longer than that can miss one.
No release can enable review yet, but a build of `main` can.
Where review isn't enabled, GC deletes only nodes that an abandoned enable left, which no manifest names.
It does so once they are older than 7 days, in a repository with an `initial-` [marker](deployment.md#review-markers).
The new run checks the index that the manifest names now.
If it reports a missing node too, that is the one to restore.
Never dismiss a missing node without a new run that finishes and reports no problem with the review index.
If the copy in the backup is damaged too, take an older version of it.

**Never restore a review index node while pods run**, whether it is missing or damaged.
A delete that GC sent earlier can still land and remove the restored copy ([ADR 0094](adr/0094-review-node-retention.md#repairs-and-backups)).

1. Stop every storage pod and every other writer to the bucket, such as `margit-store` commands, and wait until all have exited.
   This stops all Git access.
1. Get confirmation from the object store's provider, or from whoever runs the store, that no request sent before then can still land.
   Without it, don't restore the node, and keep every pod stopped.
1. Copy the node back as below, start the pods and run `verify`.

For any other object, the pods can keep running.

```sh
key=repos/01JF.../packs/01JG....pack
aws s3 cp "s3://margit-backup/objects/$key" "s3://margit/$key"
margit admin verify acme/widgets
```

GC keeps a restored pack for at least 7 days after the restore, even one that compaction had replaced.
If the object was deleted and the bucket has versioning, copy the last version back, as [Restore a manifest](#restore-a-manifest) shows.

Without a copy of a review index node, [give up the review index](#give-up-a-review-index).
Without a copy of any other object, the repository can't be repaired.
Create a new repository and push to it from a clone.

### Give up a review index

This applies only to a repository with review enabled, which no release can do yet, but a build of `main` can.

Clones and fetches don't read the review index, but a push fails if it needs the lost node.
If neither the bucket nor any backup has an intact version of the node, a new `restored-` marker keeps the repository usable for Git ([ADR 0087](adr/0087-review-storage.md)).

**This ends review in the repository for good.**

- Pushes work again, but no commit reads or changes the index.
  The first one leaves a gap that never closes, so putting the old marker or the node back later doesn't bring review back.
- Storage refuses every registration, approval, withdrawal, merge and cancel, and earlier approvals no longer count.
  The forge can still read the receipts of earlier merges, unless the lost node is on the path to them.
- A branch whose rule requires approvals or checks can't move until an admin lowers the number to 0 and removes the checks ([ADR 0093](adr/0093-ref-policy.md#restore), [ADR 0098](adr/0098-required-status-checks.md#consequences)).
- `verify` keeps reporting the node, because the marker repairs nothing.

1. Stop collaboration writes in the forge for this repository, and let the running ones finish.
1. Give the repository a new `restored-` marker in the [marker file](deployment.md#review-markers).
   Leave the entries of other repositories as they are.
1. Stop every storage pod and every `margit-store` command that writes to the bucket, and wait until all have exited.
   Don't use a rolling restart, because a pod with the old marker still accepts reviews and merges.
1. Start every pod with the new file, and check that a push works.
1. Look up the receipt of every merge that was pending in the forge.
   A merge sent before the stop can still commit after it, so a missing receipt doesn't prove that the merge failed.

These steps restore nothing.
If you also restore the manifest, the bucket or the forge database, follow the steps for that restore instead, which also need the store provider's confirmation that no earlier write can still land.

## Restore a manifest

This takes the repository back to the push that wrote the old manifest.
Later pushes are lost, default branch and visibility changes included, so tell its users to push again.
If the forge's [pull request API](deployment.md#pull-request-api) was ever on, even if it is off now, follow [Restore with the pull request API](#restore-with-the-pull-request-api), which includes the steps below.
The steps follow the [order of a restore](#order-of-a-restore).

A manifest can be restored for about 7 days after it was replaced.
After that, GC may have deleted packs that only it names.

1. List the versions and pick one:

   ```sh
   id=01JF...
   aws s3api list-object-versions --bucket margit --prefix "repos/$id/manifest" \
     --query 'Versions[].[VersionId,LastModified,IsLatest]' --output text
   ```

   Without versioning, pick a backup.

1. [Close storage](#close-storage-for-a-restore) to everyone but an admin, and go on only when its check passes.
   The old manifest brings back older branch rules, or none, so a writer could otherwise push to a branch that was protected.

1. [Stop storage](#stop-storage-for-a-restore), and go on only with the provider's confirmation and a new `restored-` marker for every affected repository.
   A push that was sent earlier could otherwise still commit on top of the restored manifest.

1. Copy the whole repository as it is now:

   ```sh
   aws s3 sync "s3://margit/repos/$id" "s3://margit-backup/before-restore/$id" \
     --exclude 'review-observations/*'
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

1. [Start storage closed](#start-storage-closed).

1. Run `margit admin verify --git acme/widgets`.
   If it reports missing objects, the version is too old.
   Restore the missing objects from a backup, or pick a newer version.
   The pods are running again, so before you copy another manifest, repeat the check of [closed storage](#close-storage-for-a-restore) and [stop storage](#stop-storage-for-a-restore) again, with a new confirmation and another new marker.

1. If webhooks are on, and only once `verify` reports no problem, delete the repository's cursor:

   ```sh
   aws s3 rm "s3://margit/events/cursors/$id"
   ```

   The cursor is ahead of the restored manifest, so margit sends no events for new pushes until they pass it.
   Until then, the pod that sweeps logs `webhook cursor is ahead of the manifest` for each webhook, every 10 seconds.
   Without a cursor, margit sends events for the pushes of the last hour, some of them perhaps again.
   Do this within an hour of the rollout, or events of the first pushes after it are lost.

1. [Renew the ref policy](#renew-the-ref-policy), and only then [open storage](#open-storage-after-a-restore).

Undoing the restore is a restore too.
[Close storage](#close-storage-for-a-restore) if it is open again, and repeat the check in any case.
Then [stop it](#stop-storage-for-a-restore) with a new confirmation from the provider and another new `restored-` marker for every repository that the undo affects.
Never put the marker from before the restore back, because undoing the restore doesn't bring review back.
Then copy `before-restore/$id` back, the manifest last, [start storage closed](#start-storage-closed) and [renew the ref policy](#renew-the-ref-policy) before you open storage.
Leave out `review-observations/` here too, for the reason given under [Backup](#backup).

```sh
aws s3 sync "s3://margit-backup/before-restore/$id" "s3://margit/repos/$id" \
  --exclude manifest --exclude 'review-observations/*'
aws s3 cp "s3://margit-backup/before-restore/$id/manifest" "s3://margit/repos/$id/manifest"
```

Event IDs repeat after a restore, because they come from the repository ID, the sequence number and the ref.
A receiver that drops IDs it has already seen can therefore drop events of new pushes.
Clear its list of seen IDs, or start its work by hand.

### Order of a restore

Every real restore of a manifest, the bucket or the forge database takes these steps in this order ([ADR 0087](adr/0087-review-storage.md#restore), [ADR 0093](adr/0093-ref-policy.md#restore)).
If the [pull request API](deployment.md#pull-request-api) was ever on, a failover to a standby that lacks commits counts as a restore of only the database ([ADR 0097](adr/0097-reviewer-consent-after-restore.md#restore)).
A restore of only the database brings back no ref policy, so it needs no closed storage and skips the steps marked below.
A drill on a separate server needs none of them.

1. Choose the manifest version, the backup or the dump.
   The choice decides which repositories need a new marker, so make it before you stop anything.
1. Stop the forge's collaboration writes.
   If the [pull request API](deployment.md#pull-request-api) was ever on, take the first step of [Restore with the pull request API](#restore-with-the-pull-request-api).
   Otherwise, before a restore of the database or the bucket, remove `-profile-assign-handles`, where set, from every forge pod, and wait until the old pods have stopped.
1. [Close storage](#close-storage-for-a-restore), and check that it is closed.
   Skip this step if you restore only the database.
1. [Stop storage](#stop-storage-for-a-restore), get the provider's confirmation and deploy the new markers.
1. Restore everything you want to restore, while every storage pod stays stopped.
1. [Start storage closed](#start-storage-closed).
   After a restore of only the database, start every storage pod with the current marker file instead, and skip the next two steps.
1. [Renew the ref policy](#renew-the-ref-policy) of every restored repository.
1. [Open storage](#open-storage-after-a-restore).

### Close storage for a restore

Until the ref policy of every restored repository is renewed, only the admin who does it may reach storage ([ADR 0093](adr/0093-ref-policy.md#restore)).
margit has no switch for this, so close it on the network, for all repositories.

Close it and check it **before you stop storage**.
Once no pod runs, every request fails whatever the network allows, so a check then proves nothing.

1. Check that at least one storage pod is Ready.
   Pods stay Ready during an outage of the store, so this usually holds even if the bucket is lost.
   If none is Ready, don't start a storage pod for the check.
   Run a stand-in pod in its place, which is a small HTTP server that answers every request on port 8080 with a fixed text.

    - Give it the namespace and all labels of the storage Deployment's pod template, so that the same Service and NetworkPolicies select it.
    - Give it no credentials, keys or volumes of storage, and don't let it log request headers, because clients may send it tokens.
    - Check that the pod is Ready and that the EndpointSlices of storage's Service list its address.

1. Remove storage from the ingress or gateway, and remove every rule that lets clients in the cluster reach port 8080, such as the forge and Flux ([Networking](deployment.md#networking)).
   Leave the rules for probes.
   Make sure that nothing puts them back before you open storage, such as a GitOps controller.
1. Forward a port from the admin's machine to the Ready pod, and check that `http://localhost:8080` answers:

   ```sh
   kubectl port-forward pod/<pod> 8080:8080
   ```

   Whether your NetworkPolicy lets this through depends on the network plugin.
   If it doesn't, allow it for the admin only, because the steps after the restore need it.
1. While that pod still answers, send new requests from outside the cluster, from the forge's namespace and from every other namespace that had a rule.
   None may get an answer from the pod.
   An error from storage, such as a 401 or 503, is an answer too, but an error from the ingress itself isn't.
   If one gets through, correct the network and repeat the check.
   **Don't go on until the check passes.**
1. Stop the forward.
   If you ran a stand-in, delete it and wait until it is gone, because the Service would also send requests to it later.

The forward needs a running pod, and so do [commands in a pod](deployment.md#commands-in-a-pod).
Neither works between the stop and the start of storage.
A step in between that needs a `margit-store` command runs it in a pod that doesn't serve.

### Stop storage for a restore

Closing storage stops new requests, but not a write that a pod has already sent.
Such a write can land after its pod has exited.
It names the version of the manifest it replaces, which is an ETag on S3 and a generation on GCS.
On S3 a restored manifest with the same bytes can have the same ETag, [depending on how it was created and encrypted](https://docs.aws.amazon.com/AmazonS3/latest/API/API_Object.html).
If it does, the write succeeds and moves a ref after the restore, and renewing the ref policy keeps that change.
On GCS a restored manifest gets a new generation, but a restore of only the forge database leaves the manifest and its version unchanged on both stores.
A different ETag or generation doesn't replace the confirmation below.
[ADR 0087](adr/0087-review-storage.md#restore) therefore requires these steps before every restore of a manifest or bucket, also if review was never enabled and the forge's pull request API was never on.
It requires them before every restore of only the forge database too, even if no repository has review enabled, because such a restore leaves the manifest that an earlier write expects.

Unless you restore only the database, [close storage](#close-storage-for-a-restore) and pass its check first.

1. Note the number of replicas, and stop every storage pod:

   ```sh
   kubectl get deploy/margit -o jsonpath='{.spec.replicas}{"\n"}'
   kubectl scale deploy/margit --replicas=0
   ```

   Make sure that nothing starts them again, such as an autoscaler or a GitOps controller.
   Do this also if storage is down, because a pod that keeps restarting can come up during the restore.
1. Stop every other writer to the bucket, such as `margit-store` commands and replication jobs.
1. Wait until all pods and writers have exited.
1. Get confirmation from the object store's provider, or from whoever runs the store, that no write sent before then can still land.
   Exited pods, elapsed time, an unchanged manifest and revoked credentials don't prove it.
   **Without the confirmation, don't restore**, and keep every storage pod stopped.

   Whether AWS S3 and GCS give this confirmation is unverified.
   The [Amazon S3 data consistency model](https://docs.aws.amazon.com/AmazonS3/latest/userguide/Welcome.html) and [Cloud Storage consistency](https://docs.cloud.google.com/storage/docs/consistency), both checked on 2026-12-29, explain when a successful write becomes visible.
   Neither page gives a procedure to confirm that no earlier request can still land.
1. Give every affected repository a new `restored-` marker in the [marker file](deployment.md#review-markers), and deploy the file and `-review-markers-file` while the number of replicas stays 0.
   Pods read the file only at startup.

    - A restore of one manifest affects that repository.
    - A restore of the bucket affects every ID under `repos/` in the backup you restore, also where review was never enabled.
    - A restore of the forge database affects every repository with review enabled, even if it already has a `restored-` marker.
      No release can enable it yet, but a build of `main` can.
      If you restore only the database and no repository has it enabled, no marker changes, but every other step here still applies.

   If you restore more than one of these together, every repository that at least one of them affects needs a new marker.
   For example, the database and the manifest of `acme/widgets` together affect `acme/widgets` and every repository with review enabled.
   Make one list of their IDs, and check that they all [fit in the file](deployment.md#size-of-the-marker-file).

   Every restore needs a new marker for each affected repository, also a second attempt.
   An undo is a restore of everything that it puts back, so make its list by the same rules.
   Never use a marker again or go back to an earlier one.

Don't edit the restored manifest, not even to change its marker.
Clones, fetches and pushes work under a `restored-` marker, but it ends review in the repository [for good](#give-up-a-review-index).
Where review was never enabled, it can't be enabled afterwards.

### Start storage closed

Start storage only after the restore is complete, and only if the check of [closed storage](#close-storage-for-a-restore) passed before the stop.

1. Check that the routes and rules you removed are still gone, and that no stand-in pod is left.
1. Start the pods, all with the current marker file and with the number of replicas from before:

   ```sh
   kubectl scale deploy/margit --replicas=<number> && kubectl rollout status deploy/margit
   ```

1. Start the forward again, now to a storage pod, and start it once more whenever its pod exits:

   ```sh
   kubectl port-forward deploy/margit 8080:8080
   ```

1. Issue the tokens for the next steps with [a command in a pod](deployment.md#commands-in-a-pod), because a login needs the ingress.
   Tokens from before the restore are invalid if you replaced the token keys.
   For the `margit` commands, set `MARGIT_HOST=http://localhost:8080` and `MARGIT_TOKEN`.

If you give up the restore after you deployed new markers, start storage in the same way and keep those markers.

### Open storage after a restore

Put the routes and rules back only when the [ref policy](#renew-the-ref-policy) of every restored repository is renewed.

### Renew the ref policy

A restored manifest brings back its older [ref policy](architecture.md#ref-policy) and revision, or none.
A request to set a policy from before the restore can then still succeed and undo a newer change.
Set the policy of every restored repository once, also if its rules are already right or you want none ([ADR 0093](adr/0093-ref-policy.md#restore)).
Keep [storage closed](#close-storage-for-a-restore) until the last step has succeeded for every one of them, because until then the restored rules apply to pushes too.
The restore [ended review](#stop-storage-for-a-restore), so a branch whose rule requires approvals or checks can't move until you remove both requirements.

The file `auth-header` holds a token with `acme/widgets:admin` as `Authorization: Bearer <token>`.

1. Read the policy and note its revision, which is empty if there is none:

   ```sh
   url=http://localhost:8080/-/api/v1/repos/acme/widgets/ref-policy
   curl --fail-with-body -H @auth-header "$url" > policy.json
   jq . policy.json
   ```

1. Edit the rules in `policy.json` if they aren't the ones you want, keep the `revision`, and send the file:

   ```sh
   curl --fail-with-body -X PUT -H @auth-header -H 'Content-Type: application/json' \
     -d @policy.json "$url"
   ```

   Without a reply, or after a 503, send the same file again.
   After a 409 with the code `manifest_too_large`, [make room](#make-room-for-a-ref-policy) and start again from the first step, because an older request can use that room first.
   After any other 409, start again from the first step too.
   Storage accepts every policy as it returned it, also the largest one and one with `required_checks`.
   Don't indent the JSON of a large policy, because a body over 64 KiB is refused with 413.

1. Read the policy again.
   The repository is done only if it has the rules you want and another revision than the one you noted.
   Otherwise start again from the first step.

A `PUT` from before the restore can't change the rules after that.
The repository now has a policy, even if it is empty, so it [can't go back](deployment.md#roll-back-storage-after-review-or-merging) to a release before `v0.1.0-rc.2`.

### Make room for a ref policy

Storage refuses a change of the ref policy that would grow the repository's manifest past 2 MiB, also one with equal rules, because each change adds an entry ([ADR 0119](adr/0119-check-and-policy-manifest-cap.md)).
The stored rules still apply.
Above the cap, only a change that doesn't make the manifest larger goes through, such as one that removes long rules.

1. Read the size of the manifest and check whether compaction is due, as in [Finish a merge at the manifest cap](#finish-a-merge-at-the-manifest-cap).
   If it is due, wait for it, and fix it if it fails.
1. If that doesn't make enough room, [delete unused, unprotected refs](#delete-refs-to-make-room).
   Free at least the size of the manifest minus 2,097,152, plus 150 bytes for the entry of the deletion and 150 for each write that follows, plus the bytes that the new rules add.

**After a restore, keep storage closed until there is room and the policy is renewed.**
An admin deletes the refs then, because nobody else can push.
Outside a restore, you can send the refused request again unchanged, with the revision it had.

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
If the forge's [pull request API](deployment.md#pull-request-api) was ever on, even if it is off now, follow [Restore with the pull request API](#restore-with-the-pull-request-api), which includes the steps below.
If you ever initialized accounts, a copy of `auth/accounts` can verify even when it lacks a binding or suspension.
Use the account steps below even if you intend to restore both buckets to the same point ([ADR 0079](adr/0079-storage-account-directory.md)).
The steps follow the [order of a restore](#order-of-a-restore), which also says what to turn off in the forge first.

1. Pick a backup, and list the IDs of its repositories, which all need a new marker:

   ```sh
   at=20261217T120000Z
   aws s3 ls "s3://margit-backup/$at/repos/"
   ```

1. If you initialized accounts, [fence account writers](#run-the-recovery) and set `-account-provisioning=disabled` before restoring either bucket.
   Drain sign-ins, stop account commands and replication jobs, revoke old archive credentials and rule out delayed writes to either bucket.
   Keep the fence through account recovery.
1. [Close storage](#close-storage-for-a-restore) to everyone but an admin, and go on only when its check passes.
   The restored manifests bring back older branch rules, or none, so a writer could otherwise push to a branch that was protected.
1. [Stop storage](#stop-storage-for-a-restore), and go on only with the provider's confirmation and a new `restored-` marker for every affected repository.
   If you initialized accounts, the confirmation must cover the bucket of the account archive too.
1. Copy the backup:

   ```sh
   aws s3 sync s3://margit-backup/objects s3://margit-restored \
     --exclude 'sessions/*' --exclude 'repos/*/review-observations/*' --exclude 'auth/signer-keys'
   aws s3 cp --recursive "s3://margit-backup/$at/repos/" s3://margit-restored/repos/
   aws s3 cp --recursive "s3://margit-backup/$at/names/" s3://margit-restored/names/
   ```

1. Check that the new bucket has no objects under `sessions/`, even if you keep the token keys.
   Browser users sign in again after recovery.
1. Replace the token keys, which makes every access token invalid.
   `auth/revocations` is as old as the last backup, so a token revoked after it would work again.
   If you know every token revoked since then, you can keep the keys and revoke those tokens with `margit-store token revoke` on the new bucket, before any pod serves it.
   Run the command in a pod that doesn't serve, because no storage pod runs now.
1. Point `-bucket` at the new bucket and keep the signing keys, the trust settings and the new marker file.
   Start no pod yet.
1. If you initialized accounts, [recover the account directory](#recover-the-account-directory) on the new bucket, up to the step that starts new pods.

    - Reconcile the restored directory and its signed audit intent with the archive and the [last generation proved outside both buckets](#before-you-start).
      Review any suspension intent without a matching generation.
    - Keep accounts closed and provisioning disabled if the directory is missing or stale, the evidence is incomplete or a discrepancy remains.
      Never run `account init` or omit the account flags to reopen access.
    - Save the new pin outside both buckets before you let `account recover` publish a fresh epoch.
      Once the command confirms the first archive record, save the new evidence outside both buckets.
      Give the new pin to every pod.

1. [Start storage closed](#start-storage-closed).
   After an account recovery, wait for every pod to confirm the new generation, and then end the fence.
   No closed pods are left to serve service accounts, and the step that sends traffic to the new pods waits until you open storage.
1. If you use [signer keys](deployment.md#signer-keys), [restore them](#restore-the-signer-keys) from the same backup.
   Until then pods treat every signer key as unavailable, and nothing else depends on them.
   The copy above leaves the object out, because a plain copy brings back every key that was removed since the backup.
   That procedure stops and starts the pods once more.
   Keep storage closed meanwhile, and start the forward again afterwards.
   It restores no manifest, so it needs no other marker.
1. Verify every repository, as in [Check the bucket](#check-the-bucket).
1. [Renew the ref policy](#renew-the-ref-policy) of every repository in the bucket, also of those that never had one.
   Compare your list of repositories with the names under `names/` in the bucket, so that you miss none.
1. [Open storage](#open-storage-after-a-restore) only when all of them are done, and after an account recovery only when its steps allow traffic too.
1. Set up [versioning](#versioning), where the store allows it, and the backup for the new bucket.

Pushes after the backup are lost, and their event IDs repeat, as in [Restore a manifest](#restore-a-manifest).

## Recover the account directory

`margit-store account recover` continues an intact [account directory](deployment.md#initialize-the-account-directory) in a new epoch with directory version 2.
It accepts a version 2 epoch from `account init` or an earlier `account recover`, or a version 1 epoch from the `account init` of an older build.
Every binding, suspension and client ID stays the same.

The live directory never returns to version 1.
Pods with [accounts on](deployment.md#enable-accounts) load only version 2, and only the epoch in their pin.

The recovery starts with a [fence](#run-the-recovery) that shuts every person out of every pod.
Nobody can sign in or use a human token or a browser session until pods with the new pin take over.
Service accounts and anonymous reads keep working.

### What the command refuses

Stop and keep both buckets as they are in these cases, because the command has no way to handle them:

- `auth/accounts` is missing, damaged or older than your evidence.
- The directory or one of its archive records is signed by a key that is revoked or no longer trusted.
- You have no evidence of the last generation from before the recovery.
  Don't compute it from the buckets now.
  Two buckets that were rolled back together agree with each other, and the command can't tell where your values came from.
  An interrupted `account init` has no evidence yet, so [confirm it](deployment.md#confirm-an-interrupted-initialization) under the fence and record the evidence of generation 1 before you continue.
  For version 1, follow the order in [Move a version 1 directory to version 2](deployment.md#move-a-version-1-directory-to-version-2).
- The issuer or a client ID has to change.
- A record in the backup bucket differs, has no COMPLIANCE retention or is hidden by a delete marker.
- A record in the backup bucket is missing, except in the one case below.

The live directory can be exactly one generation ahead of the last archive record, because a writer can stop between the live write and the export.
The command accepts this if the live directory matches your evidence, its signatures and audit intent verify, and it directly follows the last record.
It then exports the missing record before it publishes the new epoch.
The first record of the epoch and every other record before the live generation must exist.
If the first record is missing after `account init`, follow [Confirm an interrupted initialization](deployment.md#confirm-an-interrupted-initialization) instead, which has the same condition for writing the record.

The command can't tell a record that was never exported from one that was lost.
If the record of the live generation is missing, run the command only if evidence kept outside both buckets positively shows that the record never existed.
The evidence must cover every attempt that could have exported the record until you last checked the archive, including earlier runs of `account recover`.
An empty archive listing or a log without an entry for the record doesn't show that.
Without such evidence, stop and investigate, because the command would write the record again and hide a loss.

### Keep the evidence current

A recovery needs evidence of the last generation, and every change of the directory makes a new one.

| Mode or command | When the evidence goes stale |
|---|---|
| Sign-in in `restricted` or `disabled` mode | No change to the directory |
| Sign-in in `automatic` mode | With every new binding, and the pod doesn't report the new evidence |
| [`account add`](deployment.md#add-an-account-before-its-first-sign-in) | With every new binding, even in `restricted` mode. Save the evidence it prints only on exit status 0. |
| [Suspension or reactivation](deployment.md#suspend-an-account) | With every change in any mode, and the answer doesn't hold the new evidence |
| `account recover` | With the new epoch, and the command prints the new evidence |

An administrator who can't write to either bucket keeps the evidence.
Store it outside both buckets, where entries can be added but not changed or deleted.
If `account add` fails, follow its [failure procedure](deployment.md#add-an-account-before-its-first-sign-in) before restarting any pod that can export a record.
Record a new entry after every suspension or reactivation, after every switch away from `automatic`, and on a schedule while the mode is `automatic`:

1. Compute the digest of `auth/accounts` with the [commands for generation 1](deployment.md#initialize-the-account-directory), and read-only credentials.
1. Restart one pod that has accounts on, and wait until it logs `account directory confirmed`.
   The log line has the number of the generation.
1. Compute the digest again.
   If it changed, the number may belong to another generation, so start over.
1. Compare the result with the last entry of the same epoch.
   A lower number, or the same number with another digest, means that the directory was rolled back or replaced.
   Record nothing, close accounts and investigate.
1. Add an entry with the epoch from the pin, the number, the digest and the time, and keep every earlier entry.

These steps were not run against a real store.

An entry is complete only until the next change.
In `automatic` mode there can be later accounts that no entry shows, however short the schedule is.
In any mode there can be a later suspension that nobody recorded.
If the buckets are lost or rolled back in that state, nothing outside them proves which generation was the last.
Then don't recover and don't allow new accounts, even if a value read from the buckets now would make the command run.
The comparison with the last entry can also miss a rollback of both buckets if new accounts or suspensions have since passed the old number.

To keep that period short, use `automatic` only while people enroll, then [switch to `restricted`](deployment.md#change-the-provisioning-mode) and record an entry.
Before a planned recovery, switch to `disabled`, stop suspending and reactivating accounts, and record an entry while the directory is healthy.

### Before you start

You need these items, and the first three must come from a place outside both buckets:

- The pin of the current epoch, here `parent.pin`, as `account init` or `account recover` printed it.
- The evidence of the last generation, which is its epoch, its number and the SHA-384 of the whole `auth/accounts` object.
  [Initialize the account directory](deployment.md#initialize-the-account-directory) shows how to record it after an initialization, and `account add` and `account recover` print it.
  After any use of `automatic` mode, a suspension or a reactivation you need a [later entry](#keep-the-evidence-current).
- The history of client ID changes, if the client IDs changed within the current epoch.
  No command changes them yet, so there is normally none.
- The signing private keys, the trust settings and the OIDC flags of the pods.
- The credentials files and the default COMPLIANCE retention that `account init` needs.
  The credentials must stay valid for the whole run, which reads every archive record of the current epoch.

The command line holds no secrets.
The signing keys and the archive credentials are read from files, and the live credentials come from the usual AWS or Google settings.

### Run the recovery

This example continues a version 2 directory that `account init` created.
For a [version 1 directory](deployment.md#move-a-version-1-directory-to-version-2) from an older build, use `-parent-schema-version=1` in step 2.
That section also has the capacity checks to run before the fence and again under it.

1. Fence every writer of the account directory and its archive, and shut every person out.
   Keep the whole fence until the step that ends it:

    - [Close accounts](deployment.md#close-accounts) on every pod, or stop the pod.
      A closed pod can't write the directory or its archive, and refuses every human credential.
      If accounts have never been enabled, use the pin from `account init` to close them.
    - Never turn accounts off instead.
      A pod without the account flags accepts the tokens and sessions of suspended people, and those from before an account's cutoff.
    - Stop every other `margit-store account` command.
    - Stop every job that can change `auth/accounts`, the account events under `audit/` or the account archive.
      A restore, replication or sync job counts if its scope includes any of them.
      Other jobs can keep running, such as the one that sets [retention on audit events](#versioning).
    - Revoke archive credentials other than the ones for this run, including those of the pods.
    - Make sure that every old pod has exited, and that no delayed request of a stopped pod or command can still land.

1. Set the flags that both steps share, with your evidence in the three `-parent-` values:

    ```sh
    umask 077
    set -C
    set -- -store=s3 -bucket=live \
      -signing-key-dir=/run/secrets/signing -trusted-key-ids="$TRUSTED_IDS" \
      -oidc-issuer=https://id.example.org -oidc-client-id=storage \
      -oidc-cli-client-id=cli -oidc-forge-client-id=forge \
      -archive-bucket=account-backup -archive-region=eu-north-1 \
      -archive-endpoint=https://backup.example.org \
      -archive-credentials-file=/run/secrets/archive \
      -parent-pin-file=parent.pin -parent-schema-version=2 \
      -parent-epoch=<epoch> -parent-generation=<number> -parent-sha384=<digest>
    ```

    Leave out `-archive-endpoint` for AWS, and add `-revoked-key-ids` if the pods have it.

1. Print a new pin:

    ```sh
    margit-store account recover "$@" > new.pin
    ```

    This step checks the flags and files, and contacts no bucket.
    If it fails, delete the empty or incomplete `new.pin` before you run it again.

1. Copy `new.pin` unchanged to a place outside both buckets, and read the copy back.
   Without the pin, nobody can finish a recovery whose outcome is unknown.

1. Publish the new epoch with the saved pin:

    ```sh
    margit-store account recover "$@" -new-pin-file=new.pin \
      -confirm-fenced-writers -confirm-independent-evidence -confirm-new-pin-saved \
      > new.evidence
    ```

    The command reports success only once the new directory is live and its archive record is under retention.
    If it exits with an error, don't use `new.evidence`, and follow [If the recovery fails](#if-the-recovery-fails).

1. Check the retention end date in the message against your recovery requirements.
1. Save `new.evidence` outside both buckets, next to the pin.
   It holds the epoch, the generation and the digest of the last generation, until the directory changes again.
   [Keep it current](#keep-the-evidence-current) from here on.
1. Keep the old pin and its evidence, the client history, and every key that signed a record.
1. Start new pods with `new.pin` as `-account-pin-file`, new archive credentials and the real OIDC client IDs.
   Give all of them the same flags, and send them no traffic yet.
   Leave the closed pods running for the service accounts.
1. Wait until every new pod logs `account directory confirmed` with the generation in `new.evidence`.
1. End the fence, which allows the stopped jobs to run again.
1. Send the traffic to the new pods, and stop the closed ones.
   Make sure that no pod without the new pin is left or can come back, such as from an old ReplicaSet.

For a later recovery, use `new.pin` as `-parent-pin-file`, the values of the last evidence entry and `-parent-schema-version=2`.
Print another new pin for it.

If the client IDs changed within the current epoch, pass all changes in order with `-client-changes-file`, except in the case below.
The OIDC flags must name the last set, and `forge` is an empty string for a set without a forge client:

```json
[{"generation": 7, "browser": "storage-2", "cli": "cli", "forge": "forge"}]
```

Each listed change says that its archive record was written, so the command never writes a missing one again.
Leave out a change by the last generation only if independent evidence positively shows that its record was never exported.
If you aren't sure, list the change, and the command refuses to continue if the record is missing.
The OIDC flags must still name the new client IDs exactly, because the command compares them with the verified live directory.
The first step can't check this, so it warns that the client IDs differ from the last ones in the pin and the file.
Discard that pin if you didn't expect the warning, and correct the flags or the file.
Once an attempt has exported the record, you can add the change to the file.

### If the recovery fails

Keep the fence, both pins and the evidence.
The new directory may be live even if the command fails.

| Result | What to do |
|---|---|
| Usage error, or an error about a flag or file | Nothing was written. Correct it and run the step again. |
| `this attempt wrote nothing` | Correct the signing keys or the backup bucket. Run the same command again only if no earlier attempt got further, and otherwise make the checks below first. |
| `an archive record existed and is now missing` | Don't run the command again, because it can write the record again and hide the loss. Keep the fence and investigate. |
| Any other `account recover did not succeed`, or a crash without a message | Make the checks below, and run it again only if they allow it. |
| `parent generation differs from the independent evidence` in that message | Don't copy the digest from the message into the flags. Find out whether the evidence is old, a bucket was rolled back or another recovery ran. |
| `the recovery succeeded, but its evidence wasn't printed` | Don't run the command again. Save the epoch, the generation and the digest from the message outside both buckets, and discard the incomplete `new.evidence`. |

No error shows that an archive record never existed, not even a timeout or an unavailable backup bucket.
The backup bucket can refuse a record because it exists, and if the read after that fails, the message has only the read error.
If the record is then lost, another attempt writes it again and hides the loss.
This applies to the last record of the old epoch and to the first one of the new epoch.

Check these before another attempt, and don't delete anything:

1. Read `auth/accounts` and both archive objects that the message names, with their versions and delete markers.
   After a crash, take the key of the old epoch's record from `parent.pin` and `-parent-generation`, and the other one from `new.pin`.
   The keys have the form `accounts/<directory_id>/<epoch>/<generation>`, with the generation padded to 20 digits.
1. Compare them with records kept outside both buckets, such as the pins, the evidence, the output of earlier attempts and the access logs of the backup bucket.
   A log entry for a successful write of a record, or for one refused with a 412, shows that the record existed.
   A log without such an entry shows nothing, because stores deliver access logs on a best-effort basis and can drop or delay entries.
1. If a record is missing, run the command again only if independent evidence positively shows that it never existed.
   The evidence must cover every attempt until this check, including the one that failed last.
   Without that evidence, or if anything shows that the record existed, keep the fence, don't run the command again and investigate.
1. If a record differs, has no COMPLIANCE retention or is hidden by a delete marker, stop and investigate, because another attempt can't repair it.

When the checks pass and the cause of the error is gone, run the same command with the same `new.pin`, into a new evidence file.
It completes a generation that landed, and otherwise tries again.

Never print another new pin after a failed publish.
A generation that landed under the first pin can be completed only with that pin.
`set -C` keeps the shell from overwriting `new.pin` and `new.evidence`, so give each attempt its own evidence file.

The audit log records each attempt that got as far as its intent, with the actor `operator`.
It doesn't name the person, so record who ran the command elsewhere.

## Restore the signer keys

`margit-store signer-keys restore` replaces `auth/signer-keys` by a copy from a backup ([ADR 0104](adr/0104-ssh-commit-signatures.md)).
Use it when pods log `signer keys unavailable` because the object is missing or damaged, or when someone with a stolen signing key may have changed it.
Never use `signer-keys init` for this, because it forgets which keys were removed.

You need a copy of the object, and its SHA-256 digest from a record that you kept outside the bucket.
The digest is what makes the copy trusted.
Its signature isn't enough, because a stolen key could have made it.

1. Read the [audit log](deployment.md#storage-api-routes) for `signer_key_removed` events since the copy was made, and note the fingerprints.
   Leave out a key that its owner added again afterwards.
   An event doesn't prove that the removal took effect, but include the key all the same, because its owner can add it again.
   In a restored bucket the audit log ends at the backup, so removals after it are missing unless you can still read the old bucket.
1. Stop every storage pod.
   A running pod remembers a higher generation and would refuse the restored object.
1. Run the command in a pod that doesn't serve, with the store and key flags as for [`signer-keys init`](deployment.md#signer-keys):

   ```sh
   margit-store signer-keys restore <store flags> \
     -signing-key-dir=/etc/margit/signing -trusted-key-ids=<ml-dsa-id>,<ecdsa-id> \
     -pin-file=/etc/margit/accounts/pin.json \
     -copy-file=signer-keys -copy-sha256=<digest> \
     -removed-fingerprints=SHA256:<fingerprint>,SHA256:<fingerprint> \
     -confirm-stopped-pods
   ```

   If no key was removed since the copy, use `-confirm-none-removed` in place of `-removed-fingerprints`.
1. The command prints each fingerprint that the copy doesn't have.
   Such a key was added and removed after the copy, and nothing keeps anyone who holds it from registering it now.
1. Start the pods again, and ask people who added a key since the copy to add it again.
   If the audit log was incomplete, also ask everyone to check `margit signer-key list` and to remove their old keys again.

If the command fails, run it again with the same flags.

## Forge database

This section applies only if you created the optional [forge database](deployment.md#forge-database).
Git and the repository browser run without it.

The database holds the migration ledger, from schema version 2 the `profiles` table, from version 3 the `pull_requests` and `pull_request_versions` tables, and from version 4 the `pull_request_comments` and `idempotency_keys` tables.
From version 5, `pull_requests` also has columns for who closed a pull request.
They are null on pull requests closed by hand, and no other data can fill them in.
From version 6, `pull_request_comments` also has a column for the comment that a reply answers.
From version 7, there are also the `reviewer_listings` and `reviewer_assignments` tables.
From version 8, `idempotency_keys` can also hold the result and the acting subject of a request to list or withdraw a reviewer.
From version 9, it can also hold those of a request to assign or remove a reviewer.
From version 10, `pull_requests` also has the description, its revision and the time of the last edit.
From version 11, there is also the `pull_request_registrations` table, and `idempotency_keys` can name a registration, whose row then holds the result of that request.
Only a forge with `-forge-credential-file` writes that table and the two columns that name a registration, but the pull request API always reads them, and it writes other keys to `idempotency_keys` without the flag too.
From version 12, there is also the `merge_operations` table, `idempotency_keys` can name a merge operation, and a pull request can be `merging` or `merged`.
From version 13, there is also the `automatic_version_requests` table, `pull_requests` has columns for the name of the repository, and a version can name a source move in place of an author.
Version 14 adds only four indexes, one each on that table, `pull_requests`, `pull_request_registrations` and `merge_operations`, which `pg_restore` builds again from the rows.
From version 15, `pull_request_comments` can also hold the raw path, side and line of a comment on a diff.
From version 16, `idempotency_keys` can also hold an approval operation ID, the acting subject, the review marker and the latest withdrawal sequence.
Only storage records the approval.
Never submit an approval from a restored key.
With `-recover-merges`, the forge settles a pending merge operation, which changes the state of the operation and of its pull request.
Of what version 13 adds, only the name of the repository is written yet, by a forge that registers.
[ADR 0078](adr/0078-forge-persistence.md) makes PostgreSQL the only owner of profiles, pull requests, versions, comments, reviewer listings and assignments.
The forge writes profiles only with [handle assignment](deployment.md#profiles) on, and everything else only with the [pull request API](deployment.md#pull-request-api) on.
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
For a real restore, if the [pull request API](deployment.md#pull-request-api) was ever on, even if it is off now, follow [Restore with the pull request API](#restore-with-the-pull-request-api), which includes the steps below.
Otherwise, before a real restore, follow the [order of a restore](#order-of-a-restore) up to the stop of storage, its confirmation included.
This applies also if no repository has review enabled.
For any real restore, stop all `margit-forge database` jobs and point the `forge-restore` services and DSN file at a new database on the production server.
Restore only dumps you made, because a dump can run any SQL as the restoring role.

1. Create the roles that the server lacks, and then an empty database.
   The dump holds no roles, so a clean server has neither of these:

    - `migrator` owns the database and its tables.
    - `forge_serve` is the role of `margit-forge serve`, which the [grants](#set-the-grants-of-serve) below name.
      You need it only if you use [profiles](deployment.md#database-role) or the [pull request API](deployment.md#pull-request-api) was ever on.
      It must be a role of its own, without superuser or other administrative attributes, ownership or membership in any other role.
      If yours has another name, use that name here and in the grants.

   In a drill, nothing connects as `forge_serve`, so create it without login or password, as a role with `CREATEROLE`:

   ```sh
   psql -X -v ON_ERROR_STOP=1 -d service=forge-restore-admin \
     -c 'CREATE ROLE forge_serve NOLOGIN'
   ```

   Never copy production passwords or client keys to the drill server.
   For a real restore to a server that lacks the roles, create them from the definitions you keep with the server's configuration, because `serve` must be able to log in.

   Then create the database:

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

1. If the ledger has version 2 or later, check that the `profiles` table accepts a new row, without keeping it:

   ```sh
   psql -X -v ON_ERROR_STOP=1 -d service=forge-restore <<'SQL'
   BEGIN;
   INSERT INTO margit_collaboration.profiles (account_id, handle)
   VALUES ('00000000000000000000000000', 'user-aaaaaaaaaaaaaaaa');
   ROLLBACK;
   SQL
   ```

   `psql` must print `INSERT 0 1` and then `ROLLBACK`.

1. If the last version in the ledger is 3, check that the pull request tables accept linked rows, without keeping them:

   ```sh
   psql -X -v ON_ERROR_STOP=1 -d service=forge-restore <<'SQL'
   BEGIN;
   INSERT INTO margit_collaboration.pull_requests
     (repository_id, id, opener_account_id, opener_subject, title, current_version_id)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000000',
     'oidc-00000000000000000000000000000000:drill', 'drill', '00000000000000000000000000');
   INSERT INTO margit_collaboration.pull_request_versions
     (repository_id, pull_request_id, id, author_account_id, author_subject,
      source_ref, target_ref, source_oid, target_oid, merge_base_oid, idempotency_key, request_digest)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000000',
     '00000000000000000000000000', 'oidc-00000000000000000000000000000000:drill',
     'refs/heads/drill', 'refs/heads/main', repeat('1', 40), repeat('2', 40), repeat('3', 40),
     'drill', decode(repeat('00', 48), 'hex'));
   SET CONSTRAINTS ALL IMMEDIATE;
   ROLLBACK;
   SQL
   ```

   `psql` must print `INSERT 0 1` twice, then `SET CONSTRAINTS` and `ROLLBACK`.

1. If the ledger has version 4 or later, make the same check with a comment, its idempotency key, from version 6 a reply to the comment, from version 7 a profile with a reviewer listing and an assignment, from version 8 the key of a listing, from version 9 the key of an assignment, from version 11 a pending registration with its key, from version 12 a pending merge operation with its key, from version 13 an automatic version with its request, from version 15 a comment on a line and from version 16 the key of an approval operation.

   ```sh
   psql -X -v ON_ERROR_STOP=1 -d service=forge-restore <<'SQL'
   BEGIN;
   INSERT INTO margit_collaboration.pull_requests
     (repository_id, id, opener_account_id, opener_subject, title, current_version_id)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000000',
     'oidc-00000000000000000000000000000000:drill', 'drill', '00000000000000000000000000');
   INSERT INTO margit_collaboration.pull_request_versions
     (repository_id, pull_request_id, id, author_account_id, author_subject,
      source_ref, target_ref, source_oid, target_oid, merge_base_oid)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000000',
     '00000000000000000000000000', 'oidc-00000000000000000000000000000000:drill',
     'refs/heads/drill', 'refs/heads/main', repeat('1', 40), repeat('2', 40), repeat('3', 40));
   INSERT INTO margit_collaboration.pull_request_comments
     (repository_id, pull_request_id, version_id, id, author_account_id, author_subject, body)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000000',
     '00000000000000000000000000', '00000000000000000000000000',
     'oidc-00000000000000000000000000000000:drill', 'drill');
   INSERT INTO margit_collaboration.idempotency_keys
     (repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id, comment_id)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', 'drill', decode(repeat('00', 48), 'hex'),
     '00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000000');
   SELECT max(version) >= 6 AS has_replies FROM margit_collaboration.schema_migrations \gset
   \if :has_replies
   INSERT INTO margit_collaboration.pull_request_comments
     (repository_id, pull_request_id, version_id, id, author_account_id, author_subject, body, parent_id)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000000',
     '00000000000000000000000001', '00000000000000000000000000',
     'oidc-00000000000000000000000000000000:drill', 'drill', '00000000000000000000000000');
   \endif
   SELECT max(version) >= 7 AS has_reviewers FROM margit_collaboration.schema_migrations \gset
   \if :has_reviewers
   INSERT INTO margit_collaboration.profiles (account_id, handle)
   VALUES ('00000000000000000000000000', 'user-aaaaaaaaaaaaaaaa');
   INSERT INTO margit_collaboration.reviewer_listings
     (repository_id, account_id, acting_subject, expires_at)
   VALUES ('00000000000000000000000000', '00000000000000000000000000',
     'oidc-00000000000000000000000000000000:drill', now());
   INSERT INTO margit_collaboration.reviewer_assignments
     (repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000000',
     '00000000000000000000000000', 'oidc-00000000000000000000000000000000:drill');
   \endif
   SELECT max(version) >= 8 AS has_listing_keys FROM margit_collaboration.schema_migrations \gset
   \if :has_listing_keys
   INSERT INTO margit_collaboration.idempotency_keys
     (repository_id, account_id, idempotency_key, request_digest,
      listing_operation, listing_expires_at, listing_subject)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', 'drill-listing', decode(repeat('00', 48), 'hex'),
     'list', now(), 'oidc-00000000000000000000000000000000:drill');
   \endif
   SELECT max(version) >= 9 AS has_assignment_keys FROM margit_collaboration.schema_migrations \gset
   \if :has_assignment_keys
   INSERT INTO margit_collaboration.idempotency_keys
     (repository_id, account_id, idempotency_key, request_digest, pull_request_id,
      assignment_operation, assignment_account_id, assignment_subject)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', 'drill-assignment', decode(repeat('00', 48), 'hex'),
     '00000000000000000000000000', 'assign', '00000000000000000000000000',
     'oidc-00000000000000000000000000000000:drill');
   \endif
   SELECT max(version) >= 11 AS has_registrations FROM margit_collaboration.schema_migrations \gset
   \if :has_registrations
   INSERT INTO margit_collaboration.pull_request_registrations
     (repository_id, pull_request_id, version_id, expected_version_id, marker, author_account_id, author_subject,
      source_ref, target_ref, source_oid, target_oid, merge_base_oid)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000001',
     '00000000000000000000000000', 'initial-00000000000000000000000000',
     '00000000000000000000000000', 'oidc-00000000000000000000000000000000:drill',
     'refs/heads/drill', 'refs/heads/main', repeat('1', 40), repeat('2', 40), repeat('3', 40));
   INSERT INTO margit_collaboration.idempotency_keys
     (repository_id, account_id, idempotency_key, request_digest, registration_pull_request_id, registration_version_id)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', 'drill-registration', decode(repeat('00', 48), 'hex'),
     '00000000000000000000000000', '00000000000000000000000001');
   \endif
   SELECT max(version) >= 12 AS has_merges FROM margit_collaboration.schema_migrations \gset
   \if :has_merges
   INSERT INTO margit_collaboration.merge_operations
     (repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
      source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', 'drill', 'drill',
     decode(repeat('00', 48), 'hex'), 'initial-00000000000000000000000000', 'drill',
     '00000000000000000000000000', '00000000000000000000000000',
     'refs/heads/drill', 'refs/heads/main', repeat('1', 40), repeat('2', 40), repeat('3', 40),
     '00000000000000000000000000', 'oidc-00000000000000000000000000000000:drill', now());
   INSERT INTO margit_collaboration.idempotency_keys
     (repository_id, account_id, idempotency_key, request_digest, merge_operation_id)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', 'drill-merge', decode(repeat('00', 48), 'hex'),
     '00000000000000000000000000');
   \endif
   SELECT max(version) >= 13 AS has_automatic FROM margit_collaboration.schema_migrations \gset
   \if :has_automatic
   INSERT INTO margit_collaboration.automatic_version_requests
     (repository_id, pull_request_id, version_id, previous_version_id, source_seq, org, repo, marker, forge_client_id)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000002',
     '00000000000000000000000000', 18446744073709551615, 'drill', 'drill', 'initial-00000000000000000000000000', 'drill');
   INSERT INTO margit_collaboration.pull_request_versions
     (repository_id, pull_request_id, id, source_ref, target_ref, source_oid, target_oid, merge_base_oid,
      automatic_source_seq)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000002',
     'refs/heads/drill', 'refs/heads/main', repeat('1', 40), repeat('2', 40), repeat('3', 40),
     18446744073709551615);
   \endif
   SELECT max(version) >= 15 AS has_positions FROM margit_collaboration.schema_migrations \gset
   \if :has_positions
   INSERT INTO margit_collaboration.pull_request_comments
     (repository_id, pull_request_id, version_id, id, author_account_id, author_subject, body,
      position_path, position_side, position_line)
   VALUES ('00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000000',
     '00000000000000000000000002', '00000000000000000000000000',
     'oidc-00000000000000000000000000000000:drill', 'drill', decode('ff', 'hex'), 'old', 1);
   \endif
   SELECT max(version) >= 16 AS has_approval_keys FROM margit_collaboration.schema_migrations \gset
   \if :has_approval_keys
   INSERT INTO margit_collaboration.idempotency_keys
     (repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id,
      approval_operation_id, approval_subject, approval_marker, approval_withdrawal_seq)
   VALUES ('00000000000000000000000000', '00000000000000000000000001', 'approve', decode(repeat('00', 48), 'hex'),
     '00000000000000000000000000', '00000000000000000000000000', '00000000000000000000000003',
     'oidc-00000000000000000000000000000000:reviewer', 'initial-00000000000000000000000000', 18446744073709551615);
   \endif
   SET CONSTRAINTS ALL IMMEDIATE;
   ROLLBACK;
   SQL
   ```

   `psql` must print `INSERT 0 1` four times, five times with version 6, eight times with version 7, nine times with version 8, ten times with version 9 or 10, twelve times with version 11, fourteen times with version 12, sixteen times with version 13 or 14, seventeen times with version 15 or eighteen times from version 16, then `SET CONSTRAINTS` and `ROLLBACK`.

1. Keep the destination isolated until you restore and verify grants and revocations on the database and its objects.
   The dump omits database privileges and `--no-acl` skips object privileges.

    1. In a drill as well as in a real restore, first run `margit-forge database migrate` from the deployed build with the DSN file of the new database, if that build is newer than the one that made the backup.
       The grants below name tables and columns that an older schema lacks, and a migration changes no grants.
       `margit-forge database check` from the deployed build must then print `collaboration schema matches this build`.
    1. Set the [grants for the role of `serve`](#set-the-grants-of-serve).
    1. Check `PUBLIC` privileges including `CONNECT` and `TEMPORARY`.

1. After a drill, verify the recorded server and database name and drop only the copy created for that drill.
   After a real restore of only the database, start every storage pod again with the current marker file, unless you follow [Restore with the pull request API](#restore-with-the-pull-request-api), which has its own step for this.
   Then [delete all reviewer listings](#delete-reviewer-listings) in the new database.
   Disable handle assignment and the [pull request API](#reconcile-with-storage) on all pods and [restore missing handles](#restore-missing-handles) before cutover.
   Point the production DSN files, including the one of `margit-forge serve`, and the `forge` service at the new database.
   Restart every forge pod, because `serve` reads its DSN file only at startup, and take a new backup.
   Keep assignment off until the missing handles are restored and every forge pod uses the new database.
   Keep the damaged database until you have finished investigating.

If a step fails, leave production on its current database:

- After a failed `pg_restore`, verify the recorded server and database name before dropping only the new copy and starting again.
  The transaction normally leaves it empty, but a lost connection can hide a commit.
- After a failed `migrate`, run `check`.
  Completed steps stay committed, so fix the cause and run `migrate` again if `check` reports `needs a migration`.
  Set the grants only after `check` reports a match.
- If `check` reports `incompatible collaboration schema`, use the build that last migrated the database, or restore.
  Never edit the ledger.
- If `check` reports `no collaboration schema` on an existing installation, check the DSN file, then restore.
  **Never run `bootstrap` to repair it.**
  It creates an empty schema that passes `check` and hides the loss.
- To go back to an older build, restore the backup from before the migration, because that build refuses a newer schema.

### Set the grants of `serve`

Do this after the last migration, on the restored database or the promoted server.
Do it after a failover even if no migration was needed, because the standby has the grants of the old server, which can come from an earlier version of these instructions.

1. Connect as the owner of the tables, which is the role that ran the migrations.
   Compare the output of `\conninfo` with the server you restored to or promoted before you run anything else.
1. If you use [profiles](deployment.md#database-role), run the SQL block there.
1. If the [pull request API](deployment.md#pull-request-api) was ever on, run its whole SQL block, every `REVOKE` statement included, and then the query below it, which must return no rows.
   If the forge [registers pull requests in storage](deployment.md#register-pull-requests-in-storage), also run the block there before the query, and add the lines there to the query.
   If it will poll after the restore, run the [automatic version grants](deployment.md#automatic-pull-request-versions) after registration and include their lines in every check of excess grants below.
   If the forge is to have `-recover-merges` after the restore but doesn't merge, also run the block to [recover merges](deployment.md#recover-merges), and add the lines that it names to the query.
   If the forge registers and its role is to have the [grants to merge](deployment.md#grants-to-merge), then do the same with the block and the lines there.

   Decide this by what the forge does now, and not by the grants that the role had when the backup was made or that a promoted standby still has.
   If you turned merging or registration off, don't run its block or add its lines.
   A promoted standby can still have the grants from before, and the query then lists them.
   Take back only the grants of what is off, and then run the query again:

    - If polling is off, take back [its grants](deployment.md#automatic-pull-request-versions) first, keeping the shared merge columns if merging or recovery needs them.
    - If merging is off and the forge is to have `-recover-merges`, [keep only the grants to recover merges](deployment.md#keep-only-the-grants-to-recover-merges).
      Don't take back all the grants to merge, because that also takes back the ones that recovery needs.
    - If merging and recovery are off and registration is on, [take back the grants to merge](deployment.md#take-back-the-grants-to-merge) and keep those to register.
      Without them the forge can't register, and the query doesn't show that they are missing.
      If you took them back by mistake, run the block to [register](deployment.md#register-pull-requests-in-storage) again.
    - If registration is off, take back the grants to merge first, if the role has any, and then those to [register](deployment.md#register-pull-requests-in-storage).

   The exception is a restored or promoted database with a pending merge, which the query in [those steps](deployment.md#take-back-the-grants-to-merge) finds.
   Then the role needs the grants to register and to recover merges, even if registration and recovery were off.
   If merging is on, the grants to merge already contain those to recover.
   If merging is off, do this instead of taking back what the list above names:

    1. If polling is off, take back [its grants](deployment.md#automatic-pull-request-versions) but keep the shared columns of `merge_operations` for recovery.
    1. Run the block to [register](deployment.md#register-pull-requests-in-storage) and the block to [recover merges](deployment.md#recover-merges), and not the block of the grants to merge.
    1. [Keep only the grants to recover merges](deployment.md#keep-only-the-grants-to-recover-merges), because a promoted standby can still have the others.
    1. Run the query of the pull request API again, with the lines for registration and those that [Recover merges](deployment.md#recover-merges) names.
       It must return no rows.

   Settling that merge also needs `-forge-credential-file` and [`-recover-merges`](deployment.md#recover-merges) once the restore is done, even if registration was off.

1. If the forge is to have `-recover-merges`, also because of a pending merge, run the second query of [Recover merges](deployment.md#recover-merges) after the last change of the grants.
   It must return no rows.
   The query of the pull request API doesn't show that a grant is missing.

### Reconcile with storage

A dump and a [bucket backup](#backup) represent different points in time.
If you never turned on [handle assignment](deployment.md#profiles) or the [pull request API](deployment.md#pull-request-api), you can restore either one alone, because the forge then has no record that refers to storage.
The [order of a restore](#order-of-a-restore) still applies.
With handle assignment, a profile names a storage account.
A restored database then also needs the steps in [Restore missing handles](#restore-missing-handles).
Turn assignment off before you restore the bucket too, and leave it off until the storage accounts are reconciled and production uses the restored bucket.

With the pull request API, a pull request names a repository, an account and three commits.
Before you restore the database, the bucket or one manifest, even if the API is off now, start with the first step of [Restore with the pull request API](#restore-with-the-pull-request-api).
A comment names an account and a version of a pull request.
A restored database lacks the pull requests, versions and comments made after the dump, and their idempotency keys.
Only a new CSRF key makes the forge refuse a delayed request with such a key.
A pull request that was closed after the dump is open again, and one that was refreshed has its earlier version as the current one.
A reviewer who was removed after the dump is assigned again, and one who was assigned after it isn't.
A description that was edited after the dump has its earlier text and revision.
A restored bucket can lack the commits or the account that these records name.
margit has no tool that compares them, so keep the API off until you have checked those records against storage.

ADR 0078 requires a restore of either store, even of one manifest, to follow this order:

1. Stop the affected collaboration writes and drain operations in flight.
1. Restore, then make storage and the forge reject delayed requests.
1. Reconcile accounts, repositories, version commits and operation outcomes with storage.
1. Rebuild the projection from the verified WAL.
1. Reopen the records that match, and keep disputed ones blocked.

The next section has the steps for this order.
The outcome lookup and the [projector](https://github.com/KimNorgaard/margit/issues/49) are not built, and editing rows by hand can't replace them.

### Restore with the pull request API

These steps apply to a restore of the forge database, the bucket or one manifest if the [pull request API](deployment.md#pull-request-api) was ever on ([ADR 0097](adr/0097-reviewer-consent-after-restore.md#restore), [ADR 0099](adr/0099-forge-writes-after-restore.md#restore-and-rollout)).
A failover to a standby that lacks commits counts as a restore of the database.
Follow them even if the API is off now.
Otherwise a delayed request from when it was on can take effect once you turn it on again with the same CSRF key.

A request to open, refresh, comment, close, merge, edit a description, or assign or remove a reviewer from before the restore can still arrive after it, and so can one in which a person lists themselves as a reviewer or withdraws.
The forge refuses such a request only if its CSRF key was replaced, because the intent value or the consent value in the request depends on that key.
The forge can't detect a restore or an old CSRF key, so don't skip a step.

The steps follow the [order of a restore](#order-of-a-restore).
Choose the manifest version, the backup or the dump before the first one.

1. Remove `-reviewer-secret-file`, `-forge-credential-file`, `-automatic-versions`, `-recover-merges`, `-api-merges`, `-browser-merge`, `-browser-pull-requests`, `-storage-public-url` and `-profile-assign-handles`, where set, from every forge pod, and wait until the old pods have stopped.
   Remove them in one rollout, because the forge refuses to start if it has one of the others, except `-profile-assign-handles`, but not `-reviewer-secret-file`.
   Sign-in and the repository browser keep working, but a sign-in creates no profile.
   With assignment on, a sign-in could give a handle that the restored database or the promoted server lacks to another account, for good ([ADR 0082](adr/0082-forge-profiles.md)).
1. If you restore the bucket or a manifest, [close storage](#close-storage-for-a-restore), and go on only when its check passes.
   If you restore the bucket and ever initialized accounts, [fence account writers](#restore-a-bucket) first.
1. [Stop storage](#stop-storage-for-a-restore), even if you restore only the database or fail over, and go on only with the provider's confirmation and a new `restored-` marker for every affected repository.
1. Restore, and if you restore more than one of these, do the database first:

    - For the database, follow [Restore the database](#restore-the-database) up to and including the step that migrates it and sets the grants.
    - After a failover, there is nothing to restore.
      Write a DSN file that names the promoted server, because the production DSN file can still name the old one.
      If the standby has an older schema than the deployed build, run `margit-forge database migrate` with the new file as `-database-dsn-file`.
      Then [set the grants](#set-the-grants-of-serve) on the promoted server.
    - For the bucket, follow [Restore a bucket](#restore-a-bucket).
    - For one manifest, follow [Restore a manifest](#restore-a-manifest).

   The steps in those sections that choose a backup, close storage and stop it are already done.
   Repeat the check and the stop, with a new confirmation and new markers, only if you started a storage pod since the confirmation.
   The sections for the bucket and one manifest also start storage closed, renew the ref policies and open it.
   Until then the forge is shut out too.

1. If you restored only the database or failed over, start every storage pod again with the current marker file.
1. [Delete every reviewer listing](#delete-reviewer-listings) in the database that the forge pods will use, also if you failed over or restored only the bucket or one manifest.
1. If you restored the database or failed over, [restore the missing handles](#restore-missing-handles) in that database, up to the cutover.
   If you can't, continue with assignment off and leave it off.
1. Generate a CSRF key that was never used before, as in [Secrets](deployment.md#secrets), and give it to every forge pod.
   Don't take one from a backup.
   For a restored database, finish its [cutover](#restore-the-database) in the same rollout, still without the flags of the first step.
   After a failover, point the production DSN files, including the one of `margit-forge serve`, and the `forge` service at the promoted server in the same rollout, also without those flags.
   Restart every forge pod, because `serve` reads its DSN file and CSRF key only at startup.
   Wait until every running pod has the new key and the DSN of the database in which you deleted the listings.
   Also wait until no pod with the old key is left or can come back, such as from an old ReplicaSet.
1. Finish [Reconcile with storage](#reconcile-with-storage).
1. Check that every forge pod runs a build that requires the header `Margit-Write-Intent`.
   An older build ignores the header, and the new CSRF key then stops nothing.
   Every build that serves the [reviewer routes](deployment.md#reviewers) checks both values.
1. Set `-reviewer-secret-file`, `-forge-credential-file` and `-browser-pull-requests` again, if you want the API, [registration](deployment.md#register-pull-requests-in-storage) and the forms on.
   Also set `-recover-merges` again if it was set before, or if the database has a pending merge and the role has the [grants to recover merges](deployment.md#recover-merges).
   Start `-automatic-versions` again only after reconciling pending requests and versions with storage and checking the [polling prerequisites](deployment.md#automatic-pull-request-versions).
   A changed storage marker prevents resending an old request successfully.
   Set `-api-merges` again only together with `-recover-merges`, and only if everything that [it needs](deployment.md#merge-through-the-api) still holds.
   Set `-storage-public-url` again if you want the [approval links](deployment.md#approval-links) on, but only together with `-reviewer-secret-file`.
   Restore `-browser-merge` last and only if the [browser merge prerequisites](deployment.md#merge-in-the-browser) still hold.
   Set `-profile-assign-handles` again only when [no handle is missing](#restore-missing-handles) and, after a restore of the bucket, the [storage accounts are reconciled](#reconcile-with-storage).

For a [Forge API approval](spec/14-forge-api.md#625-approving-a-version), storage checks the marker before looking up the receipt.
The restored marker blocks a delayed approval and can leave an earlier outcome unknown.
Never replace the marker on a retry.

A delayed API request that needs an intent or consent value gets 409 with `intent value is stale` or `consent value is stale`, and a delayed form gets 403.
Neither changes anything, whether or not the database holds its idempotency key.
Clients get a new value and follow the retry rules of Spec 14 for the [intent value](spec/14-forge-api.md#51-the-intent-value) or the [consent value](spec/14-forge-api.md#611-listing-oneself-as-a-reviewer).
For a [checked intent](spec/14-forge-api.md#51-the-intent-value), verify both original hosts and both saved IDs before reconfirming a change.
A restored copy can have the same IDs.
Stop if a host or ID is missing or has changed, or if the checked GET fails.
A successful check alone doesn't allow replacing the saved intent.
After a stale intent, never resend a description edit.
Get the new intent before reading the description again and making a new edit with a new key.
The new CSRF key applies to every repository, also after a restore of one manifest.

#### Retry a pull request change

After an interruption or an unknown outcome, use the command that [`margit pr open`, `refresh`, `comment`, `assign`, `unassign`, `close`, `edit` or `merge`](deployment.md#change-a-pull-request-with-the-cli) printed before sending.
If you lost the command, find the saved request in `margit/pr-writes` under the user's configuration directory.
Set `KEY` to its filename without `.json`.
Use the original storage host in place of `git.example.com`, the original forge and the same account.

```sh
margit pr retry "$KEY" --host https://git.example.com
```

- A `pending` request may already have committed.
  Confirm the saved inputs to send the same request and key again.
  For an edit the CLI shows the current description but sends the saved text and revision without reading the file again.
  A 404 on removal or 422 comparing branches leaves the outcome unknown.
  If registration needs the original login, use that login of the same account on the forge.
  If a pending merge blocks a refresh, close, assignment or removal, wait for the merge to finish before retrying.
  A stale intent on the first send stops the request.
- A 503 on `merge` leaves the request pending.
  Retry with the same key to learn the outcome of that merge.
  The current pull request state alone can't tell you which request moved the branch.
  A [recognized 409](spec/14-forge-api.md#511-recognizing-a-refusal) other than a stale intent stops retries, including a 409 for another pending merge.
  To merge again, start a new `margit pr merge` with fresh confirmation and a new key.
- A stale intent on retry leaves the earlier outcome unknown.
  For an edit the CLI stops, because the same revision can have different text after a restore.
  Start a new `margit pr edit` to read the description again and use a new key.
- For the other commands a stale intent on retry marks the record `stale`.
  Run the retry command again only if you accept the risk of a duplicate.
  After checking both hosts and IDs and asking again, the CLI saves the new intent as `pending` before sending.
  A restore that lost the key can let a retry duplicate a comment or assign a reviewer who was removed.
- A `stopped` record repeats the refusal locally.
  A [cancelled merge](spec/14-forge-api.md#623-merging), [registration refusal or superseded refresh](spec/14-forge-api.md#52-registering-in-storage) settles the key even on retry.
  The CLI removes the record after reporting it.
  None of these answers rules out a change lost in a restore.
  Other refusals on retry, including a version or description conflict, leave the earlier outcome unknown.
  Deleting the record abandons recovery and cancels nothing.

A crash can leave private `.pr-write-*` files containing the intent and inputs, including a comment, description or handle.
After all `margit pr` commands have stopped, remove only those temporary names and preserve the `<key>.json` files.

### Delete reviewer listings

This section applies to every restore of a database at schema version 7 or later, also one from a physical backup or a WAL archive.
Run any migration that the deployed build needs first.
If the schema is still older than version 7, skip this section, because the table doesn't exist yet.
This section also applies after a failover, and when you restore only the bucket or one manifest.

A row in `reviewer_listings` is a person's consent to be found as a reviewer in one repository.
A backup can hold a listing that the person has withdrawn since, and nothing in the restored database shows that.
[ADR 0084](adr/0084-reviewer-search-and-assignment.md#consequences) therefore requires you to delete all of them before any forge pod uses the restored database.

Delete them in the database that the forge pods will use when the API is on again.
Which libpq service names it depends on the case:

| Case | Database | Service |
|---|---|---|
| You restored the database | The new database on the production server, which the forge pods use after the cutover | `forge-restore`, if it points there and not at the drill server |
| You failed over | The promoted server | A service that points at the promoted server. `forge` can still point at the old one. |
| You restored only the bucket or one manifest | The current production database | `forge` |

If you restored the bucket or a manifest as well as the database, or as well as a failover, use the row for the database or the failover.

1. Set `target` to that service and run the block.
   It shows where it is connected and waits for your answer before it deletes anything:

   ```sh
   target=
   psql -X -v ON_ERROR_STOP=1 -d "service=${target:?set it to the service from the table}" <<'SQL'
   \conninfo
   \prompt 'Type delete to delete all listings on this server: ' answer
   SELECT :'answer' = 'delete' AS confirmed \gset
   \if :confirmed
   BEGIN;
   SET LOCAL synchronous_commit = on;
   DELETE FROM margit_collaboration.reviewer_listings;
   COMMIT;
   \else
   \echo 'Nothing was deleted.'
   \endif
   SQL
   ```

   The first line is empty on purpose, so the command fails until you fill in the service.

1. Before you answer, compare the database, host, address and port with the server you restored to or promoted, or with the current production server.
   They must also match the DSN file that `margit-forge serve` has when the API is on again.
   After a failover, compare the address too, because a host name can still resolve to the old server.
   If anything differs, press Enter, which deletes nothing, and correct the service or the DSN file.
1. If everything matches, type `delete`.

The check and the deletion use the same connection, so a DNS change in between can't redirect the deletion.
Keep the block as it is and don't type the statements into an interactive `psql`.
Interactive `psql` reconnects by itself when it loses the connection, possibly to another server, but with its input from the block it exits.
If the server, database or role defaults `synchronous_commit` to `off`, a crash soon after the commit could bring the listings back, so the block sets it to `on`.
After you type `delete`, `psql` must print `BEGIN`, `SET`, `DELETE` with the number of deleted rows, and `COMMIT`.
The number is 0 if nobody was listed.
If `COMMIT` is missing, run the block again, with the same comparison, before you continue.
People list themselves again afterwards, with a new idempotency key.
They can't reuse a key that the backup holds, because the forge answers 409 to it with any other consent value than the recorded one.
A key used after the backup is lost, so a delayed request with it could run again and list somebody who has withdrawn since.
Once the forge has a new CSRF key, as in [Restore with the pull request API](#restore-with-the-pull-request-api), it answers 409 to every request with an old consent value, whether or not the backup holds the key.
Keep the rows in `reviewer_assignments`, which don't depend on a listing.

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

After a restore, or a failover to a standby that lacks commits:

1. Before any forge pod uses the restored database or the promoted server, remove `-profile-assign-handles` from every pod and stop the pods that still run with it.
   Existing profiles are kept, and people can sign in.
   The [profile page](deployment.md#profile-page) tells a person whose handle was lost that they have no profile, and doesn't create one.
1. Get every `account_id`, `handle` and `created_at` from the history, up to the last commit before the loss.
   If the damaged database can still be read, compare it with the history too.
1. Insert the missing rows in one transaction, without changing existing rows.
   Stop if an account has two handles or a handle has two accounts, and find out which row is right.
1. Compare the whole table with the history again, and take a new backup.
1. Finish the production cutover in [Restore the database](#restore-the-database) with assignment still off.
   After a failover, point the DSN files and the `forge` service at the promoted server instead.
1. Set `-profile-assign-handles` again only when every forge pod uses the reconciled database.

If the history has a gap, or you can't tell whether it has one, keep assignment off.

## Finish a merge at the manifest cap

Storage refuses a merge and its cancellation if either would grow the repository's manifest past 2 MiB ([ADR 0107](adr/0107-merge-manifest-cap.md)).
The pull request then stays `merging`, and nobody can close, refresh or merge it until storage has room for one receipt.
This needs a repository with review enabled, which no release can do yet, but a build of `main` can.

With [`-recover-merges`](deployment.md#recover-merges), each forge pod logs a JSON line like this one for every refused try:

```json
{"time":"2026-12-27T09:00:00Z","level":"WARN","msg":"recover merge","retry_in":7500000000,"error":"pulls: storage answered with status 409 and code manifest_too_large"}
```

Search for `msg` and `error` with these values.
`retry_in` is in nanoseconds.

The line names no repository and no merge, so with several pending merges it can be about any of them.
Judge a merge only by its own row and manifest, as the steps below do.
A merge that stays pending for another reason logs another error or none, and these steps don't help it.
After a restore, for example, the code is `merge_refused`.

This state has no time limit, also when maintenance is healthy.
Compaction makes room only once 256 entries are old enough to fold, or at 16 packs if some can merge.
Below both, the manifest stays full until someone deletes branches or tags.

- Don't change `merge_operations` or `pull_requests` by hand, because a merge that was sent earlier can still commit once there is room.
- Don't restore or edit the manifest, and don't change the marker, the forge client ID or its repositories.
  Storage then refuses the cancellation for good, or until the client is back.
- Keep `-recover-merges` on.
  A restart of the forge is safe but frees nothing.

Before each cancellation, the forge asks storage for the receipt.
It ends the merge in its database only when it has a valid receipt with the whole binding that it recorded, so the state in the database confirms the receipt.

1. Find the merges that are still pending 10 minutes after their deadline, when the forge has normally tried several times:

   ```sh
   psql "service=forge" -X -c "SELECT org, repo, repository_id, operation_id, pull_request_id, deadline
     FROM margit_collaboration.merge_operations WHERE state = 'pending' AND deadline < now() - interval '10 minutes'"
   ```

1. Read the size of the repository's manifest, with the `repository_id` of one row:

   ```sh
   aws s3api head-object --bucket margit --key "repos/<repository_id>/manifest" --query ContentLength
   ```

   The cap is 2,097,152 bytes.
   If the size is more than about 150 bytes below it, the manifest has room for a receipt.
   Delete nothing then, and go to [the check of the outcome](#check-the-outcome-in-the-forge).

1. Check whether compaction can make the room, because it deletes no ref.
   This needs a token with `host:admin`:

   ```sh
   margit admin usage acme/widgets
   ```

    - With 256 `pending entries` or more, or 16 `packs` or more, compaction is due, except that packs count only if some can merge.
      Wait a few minutes, and read the size again.
    - If the numbers don't go down, look for the messages `compacted`, `compact` and `take maintenance lease` in the logs of the storage pods, and fix what they report.
      A failed compaction is tried again after 5 minutes, and later after up to 1 hour.
    - Below both numbers, waiting doesn't help unless others still push, and no command starts a compaction.

1. If compaction can't make room, have the owners of the repository [delete unused branches or tags](#delete-refs-to-make-room).
1. [Check the outcome in the forge](#check-the-outcome-in-the-forge).

### Delete refs to make room

These steps are written for a pending merge.
To [make room for a ref policy](#make-room-for-a-ref-policy), skip what they say about the merge and its receipt, and free the number of bytes given there.

A deletion can't be undone from storage alone, so someone with `Write` who knows the repository does it by hand.
If no ref can safely be deleted, stop here.
The pull request then stays `merging` until compaction or a later deletion makes room, and margit has no other way to end the merge.

1. In a clone, print the URLs that git reads from and pushes to:

   ```sh
   git remote get-url --all origin
   git remote get-url --push --all origin
   ```

   Continue only if each command prints one line, and both lines are the URL of this repository in margit.
   A clone can push to another repository than the one it reads, such as a fork, and the deletion would then hit that one.

1. List the branches and tags with their OIDs:

   ```sh
   git ls-remote --refs --heads --tags origin
   ```

1. Choose the refs, and have their owners approve each one together with its OID in the list.

    - Leave out the default branch, the branches of open pull requests and every ref that a [ref policy](adr/0093-ref-policy.md) protects.
    - Leave out names with characters other than ASCII letters, digits, `/`, `.`, `_` and `-`, because a shell can turn them into the name of another ref.
    - A ref takes its full name and about 48 bytes.
      One push must free at least the size of the manifest minus 2,097,152, plus 300 bytes for the entries of the deletion and the receipt.
    - Free more if the owners agree, because other writes can take the room first.

1. Fetch each approved ref to a local ref outside `refs/heads` and `refs/tags`, such as `refs/deleted/<name>`, and compare its OID with the approved one.
   Keep the clone, so that someone can push the ref back.
1. Read the size again, and check that the merge is still pending.
   If so, delete all approved refs in one `git push --atomic` to `origin`, with `--force-with-lease=<ref>:<oid>` for each, where `<ref>` is the full name and `<oid>` the full approved OID.
   Several pushes can fail where one succeeds, because each adds an entry.

If a ref has moved since the approval, git refuses the whole push with `stale info`.
Then ask its owners again, and don't replace the OID on your own.
A deletion without the OIDs also deletes commits that were pushed after the approval.

### Check the outcome in the forge

The forge tries again within about 2 minutes, and later if many merges are pending.
Enter the `repository_id` and `operation_id` of the row:

```sh
psql "service=forge" -X -v repository="<repository_id>" -v operation="<operation_id>" <<'SQL'
SELECT m.state AS merge, p.state AS pull_request
FROM margit_collaboration.merge_operations m
JOIN margit_collaboration.pull_requests p ON p.repository_id = m.repository_id AND p.id = m.pull_request_id
WHERE m.repository_id = :'repository' AND m.operation_id = :'operation';
SQL
```

| `merge` | `pull_request` | Meaning |
|---|---|---|
| `committed` | `merged` | The merge won, and the target branch moved. |
| `cancelled` | `open` | The cancellation won, and this merge can never move the branch. The pull request can change again after this. |
| `pending` | `merging` | The forge has recorded no receipt. This proves nothing about the merge, because it or its cancellation can still commit, or storage can already have the receipt. |

If the merge is still `pending`, read the size of the manifest again.

- If there is room, wait longer, and look for other errors in the forge's log.
  Delete nothing more, also if the forge still logs `manifest_too_large`, because that line can be about another merge.
- If there is no room, other writes or this merge's own receipt took it.
  The forge can have lost storage's reply or failed to record the receipt, and then another deletion doesn't help.
  Wait for the next try, and fix any `list pending merges` or `recover merge` error in the forge's log other than `manifest_too_large`.
  Only if the merge is then still `pending` and the forge still logs `manifest_too_large`, go back to the check of compaction, and get approval for any further ref.

After a cancellation the pull request can be merged again, but the new merge needs room for its own receipt too.

## Clear an earlier check success

Storage refuses a check report that would grow the repository's manifest past 2 MiB, also for a required check ([ADR 0119](adr/0119-check-and-policy-manifest-cap.md#earlier-success)).
If the refused report is the `pending` of a new run, an earlier `success` stays current, and the commit can merge on it at any time.
It can happen only in a repository with review enabled, which no release can do yet.
`TestReportCheckManifestTooLarge` in `internal/transport/storageapi` covers the refusal, making room and sending the same report again, and the steps as a whole are untested.

If CI starts its work only after its `pending` has committed, a refused run fails visibly, and it is enough to make room and send the same report again.
To also stop merges on the earlier success meanwhile:

1. Shut out everyone else, including the forge, replace all storage pods and wait until the old ones have exited.
1. Read the [current results](spec/13-storage-api.md#492-listing) for the commit of each refused `pending` that CI lists.
   Clear only a `success` whose `seq` is the `after` of that `pending`, because any other result is from a newer report.
1. Make room as for [a ref policy](#make-room-for-a-ref-policy).
   Each report needs about 150 bytes.
1. Admit the reporter, and have it send those reports again unchanged, with the same `id` and `after`.
1. Read the results again, and open storage only when no `success` is left to clear.

A merge that an old pod already sent can commit until the `pending` does.
If CI's list may be incomplete, keep storage closed or accept the risk.

## What is tested

`TestRecovery` in `cmd/margit-store` runs the manifest, claim and bucket restores against real pods, but without a marker file.
`TestRestoredManifest` in `internal/eventbridge` shows that deleting the cursor brings webhook events back.
It also shows that margit refuses a backup in the wrong order and a manifest that is too old.
`TestCorruptBucket` covers the repair of every kind of object, and `TestCrash` a pod that dies during a push.
`TestRestoreGapS3` in `internal/wal` restores the manifest of a repository with review state, and its bucket, and shows that no later write or compaction closes the gap in the review index.
It does the same with a ref policy, and shows that the restored rules and revision stay as they were in the backup.
`TestRefPolicyRestore` in `internal/transport/storageapi` runs the steps of [Renew the ref policy](#renew-the-ref-policy) with a lost reply, and delivers an older request before, between and after them.
`TestRefPolicyRestoreManifestTooLarge` there restores a full manifest, expects both requests to be refused, makes room and renews the policy.
`TestRequiredChecksRestore` there restores a manifest with the largest policy and a success for every check required by the release branch, and starts a pod with a `restored-` marker.
It renews the policy with the unchanged result of the GET, and expects a report from before the restore and a fast-forward push to be refused.
After an admin removes the checks, the same push works.
All three run in one process against an in-memory bucket.
The `curl` commands of [Renew the ref policy](#renew-the-ref-policy) were run only in the second drill below.
[Closing storage](#close-storage-for-a-restore) on a real network and its check with a storage pod or a stand-in were not run.
[Stopping it](#stop-storage-for-a-restore) with a confirmation and a new marker file was run only in the second drill below, on a local store.
The [order of a restore](#order-of-a-restore) was not rehearsed as a whole on any path.
`TestRestoreGapS3` replaces only the storage writers, and doesn't rehearse stopping pods or the provider's confirmation.
The `policy decide restore` cases of `TestCrash` stop two pods, restore a manifest with review state and start them with a `restored-` marker.
Git then works, and no pod takes a registration, an approval or a withdrawal, but these cases don't rehearse the provider's confirmation either.
`TestReviewRestore` in `cmd/margit-store` restores a manifest or a bucket, each from before and after review was enabled, and starts one pod with a `restored-` marker.
Pushes and a clone then work, and requests from before the restore, merges and cancellations included, and `review enable` are refused and write nothing.
It doesn't rehearse the provider's confirmation.
The `policy merge database restore` cases of `TestCrash` hold the manifest write of a merge until its pod has exited, and start a pod with a new `restored-` marker.
If the write is dropped before then, the merge never lands.
If it isn't, the merge commits despite the marker.
In both cases the new pod refuses the same merge request.
These cases have no database and restore nothing, because storage never reads the forge database and a restore of only the database leaves the bucket as it is.
They don't rehearse the restore of a database or the provider's confirmation.

On 2026-12-29 (UTC), three local drills passed, run with `-race` from temporary Go harnesses that aren't in this repository.
They used build `2d22a86e`, two storage processes, an isolated VersityGW 1.12.0 and PostgreSQL 17.12.
None had a forge process or Kubernetes, so none is a rehearsal of the whole order.
The operator of the local store gave or withheld the confirmation.
The operator kept the order of the steps by hand, because margit doesn't enforce it.
Whether AWS S3 and GCS give the confirmation is still unverified.

The first drill stopped a restore of only the database because the operator (Codex) withheld the confirmation, as [ADR 0097](adr/0097-reviewer-consent-after-restore.md#consequences) requires.
Both storage processes had exited and stayed stopped, and nothing was restored.
The objects in the bucket, the marker file, the list of databases and the contents of the database were the same before and after the pause.

The second drill restored the database and the manifests of two repositories, `widgets` with review enabled and `plain` where it never was.

- **Backup.** AWS CLI 2.22.35 in a container copied the manifests, and `pg_dump` ran with the libpq services.
  Later changes, one of them the withdrawal of an approval, were made before both storage processes stopped.
- **Confirmation.** After all writers had exited, the operator restarted the only gateway on its fixed loopback port.
  The store had no replication and no other writer, so the operator could confirm that no earlier write could still land.
- **Markers.** Both repositories got a new `restored-` marker.
- **Database.** It was restored first, at schema version 14.
  The ledger was identical and the build's `check` passed.
  The insert into `profiles` and the 16 linked inserts succeeded and were rolled back.
  The documented queries found no privileges beyond the blocks, with the lines for registration included, and none missing for merge recovery.
  They don't show whether a grant to register is missing.
  The restored reviewer listing was there and was then deleted.
- **Manifests.** Both matched their backups, and `verify --git` passed for both repositories.
- **Ref policy.** The documented `curl` commands renewed both policies with a GET, a PUT and another GET, `widgets` with three rules and `plain` with none.
  A stale `PUT` got 409.
  A clone of `widgets` and pushes to unprotected branches of both repositories then worked, and a push to a protected branch was refused.
- **Review.** Both storage processes refused a registration, an approval and a withdrawal in `widgets` after the restore, after the renewal and a push, and after a restart.

The third drill [restored one review index node](#restore-a-write-once-object), a live leaf that holds the receipt of an approval.

- **Loss.** The AWS CLI backed up the leaf, the digest of the copy was checked, and the leaf was then removed from the bucket.
  `margit admin verify` exited 1 twice and named the missing key.
- **Restore.** Both storage processes exited, and the operator confirmed as in the second drill, again after a restart of the only gateway.
  The AWS CLI then copied that one leaf back, and no marker changed.
- **Result.** On both restarted processes, `verify --git`, a clone and a replay of the approval succeeded, and the leaf still had the same bytes.

Maintenance was held off, so this drill had no delayed `DELETE` from GC.
The `review gc review restore` cases of `TestCrash` cover one, both dropped before the restore and landing after it, for an unreferenced node.

The `TestAccountRecover` tests in `cmd/margit-store` run account recoveries from version 1 and version 2, with lost replies and failed exports, against in-memory buckets.
The example in [Recover the account directory](#recover-the-account-directory) was not run against a real store.

The AWS CLI commands were run against RustFS 1.0.7 with versioning on.
They were not run against AWS S3.
The `kubectl` commands were not run.
On GCS the same steps apply, but the commands differ and were not tested.

The tests in `internal/forge/collabdb` and `cmd/margit-forge` cover the upgrades from version 1, from version 2 with a profile, from version 3 with idempotency keys, from version 4 with a closed pull request, from version 5 with a comment, from version 6 with a profile and a pull request, from version 7 with keys and a listing, from version 8 with listing keys and an assignment, from version 9 with a pull request, from version 10 with an edited description and keys, from version 11 with registrations and keys, from version 12 with a merge and its key, from version 13 with automatic version requests, from version 14 with replies and from version 15 with a line comment and its key, the constraints of `profiles` and of the pull request, comment, key, reviewer, registration, merge and automatic version request tables, interrupted migrations, concurrent migrators, damaged ledgers and the messages of `check`.
The backup and restore drill passed on PostgreSQL 17.12 with separate databases on one test server.
`TestIntentAfterRestore` in `internal/forge/pulls` delivers API requests from before a restore, of a copied database and of only the bucket.
It shows that they are refused with a new CSRF key and take effect with the old one.
`TestListingAfterRestore` and `TestAssignmentAfterRestore` in `internal/forge/reviewers` do the same for the reviewer routes, with copies of the database from before, between and after the requests.
`TestServeReviewers` in `cmd/margit-forge` runs the forge with only the documented grants, turns the API off, deletes the listings and idempotency keys, and starts the forge with a new CSRF key.
`TestServeListing` and `TestServeAssignment` there send browser forms from before a restore, with the old CSRF key and with a new one.
The steps in [Restore with the pull request API](#restore-with-the-pull-request-api) were not rehearsed as a whole.
`TestMergeRecoveryAtManifestCap` in `cmd/margit-store` fills a manifest, has storage refuse a merge and its cancellation, and restarts the forge's recovery.
It then frees 300 bytes with one push, and expects one matching receipt from the cancellation, and in a second run from a late merge.
It also compares the forge's JSON log line with the one in [Finish a merge at the manifest cap](#finish-a-merge-at-the-manifest-cap), and reads the outcome with that section's query.
`TestManifestCapGuideRemote` there runs that section's check of the remote on clones that push to another repository.
The other commands of that section were not run as a whole.

The standalone backup and restore drill used schema version 1.
A later standalone one with schema version 9 on PostgreSQL 17.12, again on one test server, covered the dump, the restore, the ledger, the inserts into every table, the grants and the deletion of the listings.
It ran `psql`, `pg_dump` and `pg_restore` with connection options in place of the libpq services, and had no storage pods.
The second drill of 2026-12-29 used version 14.
No drill has restored a dump of versions 10 to 13.
