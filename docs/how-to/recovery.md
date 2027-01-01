# Back up and restore

Because `margit-store` pods keep only a disposable local cache, pod and node failures require no operator recovery.
This guide covers backing up and restoring the object store bucket, individual repository objects and manifests, the canonical account directory, and the optional `margit-forge` PostgreSQL database, as well as freeing space when a repository manifest reaches its 2 MiB size cap.

Examples use the live bucket `margit`, the backup bucket `margit-backup`, and the repository `acme/widgets`.

## Quick triage

| Symptom | Action |
|---|---|
| A storage pod or its cache disk is lost, or a pod dies mid-push | Nothing to restore. Clients retry `git push` (`Everything up-to-date` if the CAS already landed), and replacement pods populate their caches on demand. |
| `margit_cache_corrupt_total` increments | The pod automatically re-downloads the damaged pack from the bucket; inspect the underlying node's disk hardware. |
| `margit admin verify` reports a missing or corrupt pack, `.idx`, WAL entry, checkpoint, or review index node | [Restore a write-once object](#restore-a-write-once-object) (stop all pods first if the object is a review index node). |
| `verify` reports `the entry signs review state...` or `the entry signs a ref policy...` mismatch, or `margit_manifest_refused_total` rises | The WAL entry is intact; `repos/<id>/manifest` was rolled back or altered outside margit. Preserve a copy for investigation, then [restore a valid manifest](#restore-a-manifest). |
| `names/<org>/<repo>` is corrupt in GC error logs | **Never delete the claim** (GC deletes unnamed repositories older than 7 days); [overwrite the claim](#repair-a-name-claim). |
| The live bucket is lost | [Restore the bucket](#restore-the-bucket). |
| The account directory needs an epoch rollover or v1-to-v2 upgrade | [Recover the account directory](#recover-the-account-directory). |
| A pull request stays `merging` and the forge logs `code manifest_too_large` | Nothing to restore; [finish a merge at the manifest cap](#finish-a-merge-at-the-manifest-cap). |
| Setting a ref policy or reporting a check fails with `manifest_too_large` | [Make room for a ref policy](#make-room-for-a-ref-policy) or [clear an earlier check success](#clear-an-earlier-check-success). |

## Prepare backups and verification

### Keys

Back up `-signing-key-dir`, `-token-key-dir`, `-trusted-key-ids`, `-review-markers-file`, and (if accounts are enabled) `account.pin` and your external generation evidence outside the cluster and buckets.
Lost private signing keys can be rotated ([Manage keys and secrets](keys-and-secrets.md)), whereas lost token keys invalidate all active tokens.

### Versioning and Object Lock

!!! danger "Never enable versioning or Object Lock on Ceph RGW"

    On Ceph RGW, enabling bucket versioning or Object Lock breaks conditional writes under concurrency and silently loses pushes ([#543](https://github.com/KimNorgaard/margit/issues/543)).
    On Ceph RGW, rely solely on scheduled backups to a separate bucket.

On S3-compatible stores that support it cleanly (and on GCS), enable bucket versioning so overwritten manifests keep prior versions, and configure a lifecycle policy to expire *noncurrent* object versions after 7+ days:

```sh
aws s3api put-bucket-versioning --bucket margit \
  --versioning-configuration Status=Enabled
```

Do **not** set a default Object Lock retention on the live `margit` bucket (stores reject unchecksummed writes or retain every 5-second lease update forever).
To make host audit records immutable, enable Object Lock without a default retention policy and apply retention per object under `audit/` from an external job:

```sh
aws s3api put-object-retention --bucket margit --key "audit/<ulid>" \
  --retention Mode=COMPLIANCE,RetainUntilDate=<time>
```

### Back up the bucket

Always copy `names/` and `repos/*/manifest` **first**, and sync immutable pack/WAL/checkpoint objects **afterwards** into a shared, append-only `objects/` prefix (never pass `--delete` to `objects/`, and finish within 6 days so 7-day GC cannot remove packs named by the copied manifests).
Exclude `sessions/*`, `repos/*/review-observations/*`, `events/*`, `maintenance/*`, and `probe/*`:

```sh
at=$(date -u +%Y%m%dT%H%M%SZ)
aws s3 cp --recursive s3://margit/names/ "s3://margit-backup/$at/names/"
aws s3 cp --recursive s3://margit/repos/ "s3://margit-backup/$at/repos/" \
  --exclude '*' --include '*/manifest'
aws s3 sync s3://margit s3://margit-backup/objects \
  --exclude 'names/*' --exclude 'repos/*/manifest' \
  --exclude 'events/*' --exclude 'maintenance/*' --exclude 'probe/*' \
  --exclude 'sessions/*' --exclude 'repos/*/review-observations/*'
```

If you use [SSH commit signer keys](authentication.md#ssh-commit-signing-keys), copy `auth/signer-keys` into `$at/auth/signer-keys` and record its `sha256sum` outside both buckets.
If you initialized the [SSH login registry](authentication.md#ssh-login-registry), copy `auth/ssh-login-keys` into `$at/auth/ssh-login-keys` and record that copy's SHA-256 digest outside both buckets.
Retain the signed audit events independently, including attempts in flight at backup and all later attempts through shutdown.
Keep the signed event for the backed-up generation too, so [restore planning](../spec/03-bucket-layout.md#4111-planning-a-restore) has evidence even if there are no later writes.
The bucket alone cannot reveal missing final events ([ADR 0135](../adr/0135-ssh-login-grants.md#persistence)).

### Schedule `margit admin verify`

Run `margit admin verify --git` periodically with a token holding `host:admin` and `<org>/*:read` so damaged objects are caught while backups still hold intact copies:

```sh
for org in acme; do
  for repo in $(margit repo list "$org" --json | jq -r '.[] | .org + "/" + .name'); do
    margit admin verify --git "$repo" || echo "$repo has problems"
  done
done
```

### Find the repository ID

Extract a repository's 26-character ULID from its name claim:

```sh
aws s3 cp s3://margit/names/acme/widgets - | LC_ALL=C grep -aoE '[0-9A-HJKMNP-TV-Z]{26}'
```

If `names/acme/widgets` is unreadable and you have no backup of `names/`, scan the signed `CreateRepository` entries (`wal/00000000000000000001-*`) across `repos/` for the encoded `<org>` and `<repo>` strings.

## Restore a write-once object

Packs, `.idx` files, WAL entries, and checkpoints are immutable, so you can copy an intact version back from `s3://margit-backup/objects/<key>` (or a prior S3 object version) while storage pods stay up, then re-verify with `margit admin verify acme/widgets`.

**Exception for `review-nodes/`:** never restore a missing or damaged review index node while pods run, because an in-flight `DELETE` from GC could remove the restored copy.
Scale `margit-store` to `0`, obtain confirmation from the object store operator that no earlier requests remain in flight, copy the node back, restart storage, and re-run `margit admin verify`.
If all copies of a review index node are permanently lost, deploy a fresh `restored-<ULID>` marker for that repository (stopping all storage pods first) to permanently disable review on the repository while keeping Git clones and pushes working.

## Order of a manifest, bucket, or database restore

Any restore of a manifest, the whole bucket, or the forge PostgreSQL database (including failover to a standby missing recent commits) must follow a strict sequence so in-flight writes cannot land on top of restored state and old branch policies or approvals cannot be replayed:

1. **Stop collaboration writes on `margit-forge`.**
   If the Pull Request API was ever enabled, remove `-reviewer-secret-file`, `-forge-credential-file`, `-automatic-versions`, `-recover-merges`, `-api-merges`, `-browser-merge`, `-browser-pull-requests`, `-storage-public-url`, and `-profile-assign-handles` in one forge rollout and wait for old pods to terminate.
   Otherwise, remove `-profile-assign-handles` if set.
   Keep every `-projected-repository` flag even while the API is off and stop projector runs.
1. **Close storage on the network** (for manifest or bucket restores).
   While at least one pod (or a credential-free stand-in HTTP pod with the same labels) is `Ready`, remove ingress and in-cluster `NetworkPolicy` rules to port `8080`, verify via `kubectl port-forward` that admin access works while probes from external and cluster namespaces cannot reach the pod, then close the port-forward.
1. **Stop storage for a restore.**
   Scale `deploy/margit-store` to `0`, stop any `margit-store` CLI jobs, wait for all pods to exit, and **obtain confirmation from your object store operator that no earlier write can still land**.
   Assign a brand-new `restored-<ULID>` entry in [`-review-markers-file`](webhooks-and-checks.md#review-markers-and-enabling-review) for every affected repository (that repository for a single manifest, every repository in `repos/` for a bucket restore, or every review-enabled repository for a database-only restore).
1. **Perform the restore** while storage replicas remain `0`.
1. **Reset reviewer consent** if the Pull Request API was ever enabled, even after restoring only one manifest or the bucket.
   Follow the [database procedure](#back-up-and-restore-the-forge-database) to delete all reviewer listings in the target database and give every forge pod the same new, never-used CSRF key.
   For a storage-only restore, use the existing database and skip the database restore itself.
   Keep collaboration writes off until all pods with the old key have stopped and reconciliation is complete.
1. **Block affected projections** after the target database is in place, even after a storage-only restore.
   Before restarting workers, use a fresh generation for each affected enrolled repository, including any restored as open.
   Keep repositories missing a control row unavailable and restore their enrollment.
   Follow [Rebuild repository activity](#rebuild-repository-activity) through the block step only.
1. **Start storage closed** (with the updated `-review-markers-file` mounted on every pod), port-forward `8080` as admin, run `margit admin verify --git`, and **renew the ref policy** on every restored repository before reopening network access.
1. If the Pull Request API was ever enabled, [reconcile pull requests with storage](#reconcile-pull-requests-with-storage) through the port-forward before reopening collaboration.
1. Once storage is verified and reachable over HTTPS, [rebuild affected projections](#rebuild-repository-activity) from sequence one.
   The plain HTTP port-forward cannot serve replay.
   Keep collaboration off until reconciliation and replay succeed and the operator confirms opening.

### Restore a manifest

Follow the [shared restore order](#order-of-a-manifest-bucket-or-database-restore), including the reviewer consent reset.
Within the 7-day GC retention window, copy the current `repos/<id>` prefix to `s3://margit-backup/before-restore/$id` (excluding `review-observations/*`) while storage is stopped at `0` replicas, then copy the desired manifest version (or backup manifest) into `s3://margit/repos/$id/manifest`.
Start storage closed, verify with `margit admin verify --git acme/widgets`, delete `s3://margit/events/cursors/$id` if webhooks are enabled so new pushes past the rewind point emit webhooks, renew the ref policy below, and reopen network traffic.

### Restore the bucket

Follow the [shared restore order](#order-of-a-manifest-bucket-or-database-restore), including the reviewer consent reset.
Restore into a **new, empty bucket** (`margit-restored`) while storage is stopped and account writers are fenced (`-account-provisioning=disabled`):

```sh
at=20261217T120000Z
aws s3 sync s3://margit-backup/objects s3://margit-restored \
  --exclude 'sessions/*' --exclude 'repos/*/review-observations/*' --exclude 'auth/signer-keys' --exclude 'auth/ssh-login-keys'
aws s3 cp --recursive "s3://margit-backup/$at/repos/" s3://margit-restored/repos/
aws s3 cp --recursive "s3://margit-backup/$at/names/" s3://margit-restored/names/
```

Leave `auth/ssh-login-keys` out of a bucket restore.
An older copy can reinstate revoked access.
Keep SSH off until you [restore the login registry](#restore-the-ssh-login-registry) with the recovered account directory pin, before starting storage.
Never run `ssh-login-keys init` on a deployment that had a registry.

Rotate `-token-key-dir` to fresh HMAC keys (since `auth/revocations` may predate recent token revocations), point `-bucket` at `margit-restored` with the new `restored-` markers file, run [account directory recovery](#recover-the-account-directory) and [signer-key restore](#restore-ssh-signer-keys) if used, start storage closed, verify all repositories, renew every repository's ref policy, reopen storage, and configure versioning and backups on the new bucket.

### Renew the ref policy

A restored manifest carries an older `ref-policy` revision, allowing a delayed pre-restore `PUT` to overwrite rules.
Keep storage closed to everyone except the administrator and renew the policy on every restored repository.
Compare the restored rules with your independent record, including [SSH signer pins](webhooks-and-checks.md#required-ssh-signatures).
Keep `ssh_signers_version: 1` when renewing or removing pins.
If a required pin is missing, keep writes fenced until a release that allows additions can restore it.
Restoring ends review on that repository, so rules requiring approvals or checks freeze their branches until an administrator explicitly removes those requirements.

```sh
url=http://localhost:8080/-/api/v1/repos/acme/widgets/ref-policy
curl --fail-with-body -H "Authorization: Bearer $ADMIN_TOKEN" "$url" > policy.json
# Adjust rules in policy.json if needed, keeping revision unchanged
curl --fail-with-body -X PUT -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" -d @policy.json "$url"
```

Read the policy back and check both the intended rules and a changed `revision` before reopening.
If either check fails, start again.

### Make room for a ref policy

If `PUT /ref-policy` returns HTTP `409` with `manifest_too_large`, check whether compaction is due (16+ packs or 256+ entries) and wait for it; otherwise [delete unused, unprotected refs](#delete-refs-to-make-room) to free `(manifest_size - 2,097,152) + 300 + rule_bytes` before retrying.

## Repair a name claim

**Never delete `names/<org>/<repo>`.**
Overwrite it directly from backup (`aws s3 cp "s3://margit-backup/<backup>/names/acme/widgets" s3://margit/names/acme/widgets`) or reconstruct the protobuf claim from the verified repository `$id`, restart all storage pods to clear their in-memory name caches, and run `margit admin verify acme/widgets`.

## Recover the account directory

`margit-store account recover` rolls an intact account directory into a new epoch (and upgrades legacy v1 directories to v2, checkable ahead of time via `-check-capacity-file`).
It requires your saved `parent.pin` and external evidence (`-parent-epoch`, `-parent-generation`, `-parent-sha384`) recorded **outside** both buckets.

1. Fence all account writers: [close accounts](authentication.md#close-accounts) on every pod, stop `margit-store account` commands and sync jobs, and revoke old archive credentials.
1. Generate and save `new.pin` outside both buckets (contacts no bucket):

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

   margit-store account recover "$@" > new.pin
   ```

1. Verify `new.pin` is backed up externally, then publish the new epoch:

   ```sh
   margit-store account recover "$@" -new-pin-file=new.pin \
     -confirm-fenced-writers -confirm-independent-evidence -confirm-new-pin-saved \
     > new.evidence
   ```

1. On exit `0`, save `new.evidence` externally, start new pods with `-account-pin-file=new.pin` and fresh archive credentials, wait for `account directory confirmed`, lift the fence, and terminate closed pods.
   If `account recover` fails, **never** generate a second `new.pin` or rerun blindly; inspect `auth/accounts` and the archive versions against external evidence first so you do not overwrite or mask a lost archive record.

## Restore the SSH login registry

Stop every storage pod and keep other registry writers stopped.
Use a verified backup from the latest epoch that went live, the unchanged current account pin and the backup's SHA-256 digest recorded outside the bucket.
The external digest authenticates the exact backup even if the old signing keys have been revoked.
Never add a revoked key to the trust list.
Supply current trusted signing keys for the replacement.
After a [signing key compromise](keys-and-secrets.md#revoke-a-compromised-signing-key), write the endorsements and move the leaked IDs to the revoked list before restoring.

Prepare a read-only directory of the independently retained binary `audit/<ulid>` objects, one regular file per event named by its ULID.
Include every registry attempt from backup through shutdown, including attempts in flight at backup.
Include the signed event for the backed-up generation even if there were no later writes.
Never filter the records to the backup epoch.
If a later epoch appears, use a newer verified backup or keep SSH off.
Exclude a failed restore attempt from another epoch only with independent proof that it never landed.
Confirm coverage from the independent records.
A verified live registry can expose a different epoch, missing key or lost revocation, but cannot prove completeness.
If restore reports an unsupported registry format, keep SSH off and use a release that understands it.

```sh
margit-store ssh-login-keys restore \
  -store=s3 -bucket=margit-restored \
  -signing-key-dir=/run/secrets/signing \
  -trusted-key-ids="$TRUSTED_IDS" \
  -revoked-key-ids="$REVOKED_IDS" \
  -pin-file=/etc/margit/account.pin \
  -copy-file=ssh-login-keys.backup -copy-sha256="$BACKUP_SHA256" \
  -audit-dir=/mnt/independent/audit \
  -confirm-stopped-pods -confirm-latest-epoch -confirm-complete-audit
```

If the live epoch differs, restore stops.
Only if independent records prove the bucket rolled back to that exact earlier epoch, add `-confirm-stale-epoch=<earlier-epoch-ulid>`.
The order of ULIDs proves nothing.
Even then the plan must cover every visible fingerprint and revocation.

Audit verification uses the pods' trust list and endorsements for revoked keys.
The command allows a minute to read the target, a minute per event and a minute for publication and read-back.
A long audit history can take more than a minute.
If verification times out before publication, resolve the read failure and rerun with the complete evidence.
Restore changes the epoch, clears all grants, applies attempted revocations and permanently bars attempted additions absent from the backup.
Reapply any exemptions granted after backup.
If evidence is incomplete or the registry would exceed its limits, use a newer verified backup or keep SSH off.
If the outcome is unknown, check the signed registry and independent records before retrying.
A restore event alone proves only an attempt.
After each successful restore, take a fresh backup and record its SHA-256 digest outside the bucket before opening SSH or permitting further registry changes.
Retain the signed restore event independently.

## Restore SSH signer keys

Never run `signer-keys init` to repair a missing or untrusted `auth/signer-keys` object (which would let removed keys be re-added).
A fresh pod can accept an older signed registry, restoring trust in a removed key on a pinned branch.
Fence writes and collect every `signer_key_removed` fingerprint since the backup from `GET /-/api/v1/audit` and independently retained evidence.
Stop all storage pods and restore from your externally checksummed backup copy.

```sh
margit-store signer-keys restore \
  -store=s3 -bucket=margit-prod \
  -signing-key-dir=/run/secrets/signing \
  -trusted-key-ids="$TRUSTED_IDS" \
  -pin-file=/etc/margit/account.pin \
  -copy-file=signer-keys.backup \
  -copy-sha256=<64-char-sha256-hex> \
  -removed-fingerprints=SHA256:...,SHA256:... \
  -confirm-stopped-pods
```

Pass `-confirm-none-removed` instead of `-removed-fingerprints` only when the audit log confirms zero keys were removed after the backup.
Reconcile removals and any compromised [branch pins](webhooks-and-checks.md#required-ssh-signatures) before reopening writes.

## Back up and restore the forge database

Back up PostgreSQL on a schedule and before every `margit-forge database migrate`, recording the migration ledger alongside the custom-format dump:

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

To restore (following the [order of a restore](#order-of-a-manifest-bucket-or-database-restore) first, never running `bootstrap` on a damaged installation, and always restoring into a newly created database `CREATE DATABASE forge_restore OWNER migrator TEMPLATE template0`):

1. Run `pg_restore --no-owner --no-acl --exit-on-error --single-transaction --dbname=service=forge-restore "forge-$at.dump"`, diff `schema_migrations` against `forge-$at.ledger`, and run `margit-forge database migrate` + `check` if upgrading to your deployed binary.
1. Reapply the exact [PostgreSQL grants and audit queries](deploy-forge.md#pull-request-api) for `forge_serve` matching the flags you will enable after recovery.
   If the backup includes `margit_projection`, [restore the projection permissions](deploy-forge.md#prepare-the-projection-schema) before reconnecting any serving pod.
   The restore omits revocations as well as grants.
   If a restore predates enrollment, keep collaboration stopped for those repositories until you reconcile and rebuild them.
1. **Delete all reviewer listings** in the target database (`DELETE FROM margit_collaboration.reviewer_listings` inside a `SET LOCAL synchronous_commit = on` transaction after verifying `\conninfo`), because a backup may contain a listing the user later withdrew.
1. **Restore missing handles** in `margit_collaboration.profiles` from your synchronous standby or continuous WAL archive before ever re-enabling `-profile-assign-handles` (if your profile history has a gap, keep `-profile-assign-handles` permanently off so no new user can claim a lost handle).
1. **Generate a brand-new `-csrf-key-file`** (never reused from backup), cut `margit-forge` over to the new database and new CSRF key with Pull Request API flags (`-reviewer-secret-file`, `-forge-credential-file`, `-automatic-versions`, `-recover-merges`, `-api-merges`, `-browser-merge`, `-browser-pull-requests`, `-storage-public-url`) still off.
   Wait for all old pods to stop, then resume the [restore sequence](#order-of-a-manifest-bucket-or-database-restore) at **Block affected projections**.

## Reconcile pull requests with storage

A database backup and a bucket snapshot can represent different points in time.
A database restore can reopen a closed pull request, make an earlier version current or lose a merge reservation and its idempotency key.
Even a single manifest restore can remove commits that the forge still references.

1. Check account and repository IDs against storage, then verify the commits of each affected version.
   Preserve unmatched discussions and withhold them if ownership or access is uncertain.
   Check registrations against verified WAL entries in the bucket.
   With a restored marker the registration lookup returns 409 whether or not the registration existed.
   Treat any registration you cannot verify as disputed.
1. For each forge client, read every page of `GET /-/api/v1/repos/{org}/{repo}/review/merges?repository_id=<id>`.
   Use that client's `Margit-Forge-Client` credential alone, without the admin token.
   Compare the client's receipts with its forge operations in both directions.
   Report receipts without a corresponding operation.
   Only a receipt matching the entire reservation, including its **original** review marker, proves the outcome.
   If a settled operation lacks a matching receipt or the outcomes disagree, keep the affected records offline.
   The recovery worker skips settled operations.
1. Leave a pending merge without a matching receipt in `merging`, even past its deadline.
   Storage refuses cancellation under the new marker.
   Never change the marker to retry a request or edit rows to release a reservation.

Reconcile collaboration records manually.
[Rebuilding repository activity](#rebuild-repository-activity) cannot restore these records.
Keep collaboration writes off wherever you cannot verify the records or isolate disputed ones.
Restoring a repository disables review there even after Git access resumes.
For pending operations with matching receipts, enable `-recover-merges` when reopening to record `merged` for a commit or `open` for a cancellation.
When reopening the Pull Request API, verify every pod requires `Margit-Write-Intent` on routes that use it and restore `-browser-merge` last.
Clients with pending CLI pull request writes use `margit pr retry <key> --host https://git.example.com` after reopening.

## Finish a merge at the manifest cap

Storage refuses a merge and its cancellation if either would grow the repository's manifest past 2 MiB (`2,097,152` bytes).
The pull request then stays `merging`, and nobody can close, refresh, or merge it until storage has room for one receipt.

With `-recover-merges`, each forge pod logs a JSON warning like this on every refused attempt:

```json
{"time":"2026-12-27T09:00:00Z","level":"WARN","msg":"recover merge","retry_in":7500000000,"error":"pulls: storage answered with status 409 and code manifest_too_large"}
```

Keep `-recover-merges` enabled and do not edit `merge_operations`, `pull_requests`, the manifest, or the review marker by hand.

1. Find merges still pending 10 minutes past their deadline and check the manifest's `ContentLength` in the bucket:

   ```sh
   psql "service=forge" -X -c "SELECT org, repo, repository_id, operation_id, pull_request_id, deadline
     FROM margit_collaboration.merge_operations WHERE state = 'pending' AND deadline < now() - interval '10 minutes'"

   aws s3api head-object --bucket margit --key "repos/<repository_id>/manifest" --query ContentLength
   ```

   If compaction is due (16+ packs or 256+ entries in `margit admin usage <org>/<repo>`), wait for compaction or inspect pod logs if compaction is failing; below both thresholds, free space by deleting refs below.

### Delete refs to make room

1. In a local clone owned by a writer who knows the repository, verify that `origin` reads and pushes to the exact same margit repository URL (both commands must print one identical line):

   ```sh
   git remote get-url --all origin
   git remote get-url --push --all origin
   ```

1. List branches and tags with `git ls-remote --refs --heads --tags origin` and get owner approval to remove obsolete, unprotected refs (excluding the default branch, open pull request branches, protected branches, and ref names outside `[A-Za-z0-9/._-]`).
   Each ref uses its full name length plus roughly 48 bytes; one atomic push must free at least `(manifest_size - 2,097,152) + 300` (including 300 bytes for the entries of the deletion and the receipt).
1. Fetch each approved ref locally under `refs/deleted/<name>` so it can be restored if needed, verify its OID matches the approved OID, and delete all approved refs in a single atomic push (`git push --atomic origin --force-with-lease=<ref>:<oid> ':<ref>' ...`).

### Check the outcome in the forge

Query the settled state in PostgreSQL once the next recovery pass completes (within ~2 minutes):

```sh
psql "service=forge" -X -v repository="<repository_id>" -v operation="<operation_id>" <<'SQL'
SELECT m.state AS merge, p.state AS pull_request
FROM margit_collaboration.merge_operations m
JOIN margit_collaboration.pull_requests p ON p.repository_id = m.repository_id AND p.id = m.pull_request_id
WHERE m.repository_id = :'repository' AND m.operation_id = :'operation';
SQL
```

`merge = committed` with `pull_request = merged` means the target branch advanced; `merge = cancelled` with `pull_request = open` means the reservation was cancelled cleanly and the pull request is unlocked.

## Clear an earlier check success

If storage refuses a `pending` report with `manifest_too_large`, an earlier `success` can still allow a merge.
A merge already sent by an old pod can commit until the replacement `pending` commits.
For both listings below, follow each `Link` until a page has none.
On 409 `list_changed`, restart the listing without a cursor.

1. Block all other access to storage, including the forge, replace every storage pod and wait for the old pods to exit.
1. For each refused `pending` recorded by CI, list the results with `GET /-/api/v1/repos/<org>/<repo>/review/checks/<commit>?repository_id=<id>`.
   Clear only a `success` for the same reporter and context whose `seq` equals that report's `after`.
1. [Free room in the manifest](#make-room-for-a-ref-policy) for all matching reports.
   If deleting refs, free the excess over 2,097,152 bytes plus about 150 bytes for the deletion and 150 bytes per report.
   Admit the CI reporter and resend those `pending` reports unchanged.
1. List the results again and reopen access only when no matching success remains.
   If CI's list may be incomplete, keep storage closed unless you accept the risk of merging on an earlier success.

## Rebuild repository activity

Follow the [restore order](#order-of-a-manifest-bucket-or-database-restore) for a planned restore or a detected history change.
Keep collaboration drained and stop projector runs.
Use the [operator role and psql variables](deploy-forge.md#replay-repository-activity).
After restoring PostgreSQL, inspect the control row and set `state` and `generation` to the values you read.
With a never used `fresh` ULID, block the repository even if the backup says it is open.

```sql
SELECT margit_projection.operate('block', :'repo', :'state', :'generation', :'fresh', false);
```

For a missing row, keep the ID configured and repeat enrollment under the drain.
After reconciliation, set `generation` to the blocked generation and choose another new `fresh` ULID.
The following confirmation clears only derived activity and positions.
Skip this step for a fresh enrollment, which already starts empty.

```sql
SELECT margit_projection.operate('rebuild', :'repo', 'blocked', :'generation', :'fresh', true);
```

[Replay and confirm opening](deploy-forge.md#replay-repository-activity) before restoring collaboration access.
If a transition fails or its reply is lost, read the row again before acting.

To remove an enrollment, finish any reconciliation and recovery first.
Drain collaboration and projector runs and remove the ID from every pod.
Confirm removal using the state and generation you inspected.
This deletes the control row and index together and retains the history of used generations.

```sql
SELECT margit_projection.operate('remove', :'repo', :'state', :'generation', NULL, true);
```

Resume only when the row is absent and every pod agrees.
