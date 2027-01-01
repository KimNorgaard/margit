# Changelog

Release notes for operators, newest first.
A pull request with a breaking change, or one that needs an operator to act on upgrade, adds its entry under Unreleased.
Before `v0.1.0`, any release may change formats, APIs, flags and configuration, and rolling upgrades are not supported ([ADR 0003](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0003-versioning.md)).
This includes the release candidates `v0.1.0-rc.N` ([ADR 0070](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0070-release-candidates-for-v0.1.0.md)).

## Unreleased

## v0.1.0-rc.6 (2027-01-01)

This candidate adds optional SSH push certificates over HTTPS and SSH.
It includes the `margit` CLI and the `margit-store` container image.
[Build the forge from source](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.6/docs/how-to/deploy-forge.md) at the same tag to use the Forge API, web UI and `margit pr`.
Keep browser approvals and browser merges off in production.

### Buckets

Keep your bucket when upgrading from `v0.1.0-rc.5`.
For older versions, check [rc.5 bucket compatibility](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.5/CHANGELOG.md#v010-rc5-2027-01-01) first.
Deploy rc.5 on every storage pod before upgrading to rc.6.
Use `Recreate` for both deployments.
After the first signed push, never roll back below rc.5.
Earlier releases cannot validate push certificates in the write-ahead log.

### Changes

Signed pushes are off by default.
To [enable signed pushes](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.6/docs/how-to/deploy-storage.md#enable-signed-pushes), configure accounts and signing keys, then set `-push-cert-seed-file` and `-push-cert-signatures` on every storage pod.
Use `Recreate` with identical settings, including when rotating the shared seed.
Test a signed push across pods before announcing support.
Storage can start with both flags set and still omit the advertisement if accounts are unavailable.
Warn users with `push.gpgSign=if-asked` before enabling the feature.
Once storage advertises support, Git tries to sign their pushes.
Storage rejects signatures from unsupported keys and keys [not registered for signing](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.6/docs/how-to/authentication.md#sign-a-push) to the authenticated account.
Users can still choose an unsigned push with `git push --no-signed`.
If the five-minute challenge expires, an HTTPS push can fail with HTTP 400.
Retry with a fresh challenge and check pod clocks and seed consistency.

## v0.1.0-rc.5 (2027-01-01)

This is the reader release for SSH push certificates ([ADR 0139](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.5/docs/adr/0139-ssh-push-certificates.md)).
It includes the `margit` CLI and the `margit-store` container image.
[Build the forge from source](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.5/docs/how-to/deploy-forge.md) at the same tag to use the Forge API, web UI and `margit pr`.
Keep browser approvals and browser merges off in production.

### Buckets

Keep your bucket when upgrading from `v0.1.0-rc.4`.
If upgrading from `v0.1.0-rc.2` or `v0.1.0-rc.3`, follow the [rc.4 upgrade steps](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/CHANGELOG.md#upgrading-from-v010-rc2-v010-rc3-or-a-build-of-main) first.
Use `Recreate` to upgrade every storage pod to `v0.1.0-rc.5` before deploying a later version that can write push certificate records.

### Changes

`margit-store` validates [SSH push certificate records](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.5/docs/spec/04-formats.md#43-push-and-refupdate) in the write-ahead log.
This candidate never writes those records or advertises signed pushes over HTTP or SSH.
It still enforces existing SSH signer pins on protected branches and permits renewal and removal, but cannot add new pins.

## v0.1.0-rc.4 (2027-01-01)

This release lets operators enable review, protect branches and require CI checks.
The release ships the `margit` CLI and the `margit-store` container image.
[Build the forge from source](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/deploy-forge.md) at the same tag to use the Forge API, web UI and `margit pr`.
Read the upgrade steps before enabling any of these features.
Keep browser approvals and browser merges off in production.

### Required SSH signatures on protected branches

For SSH signer pins, this is [release N](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/webhooks-and-checks.md#required-ssh-signatures).
It enforces existing SSH signer pins and permits renewal and removal.
It cannot add new pins.
Deploy N everywhere before N+1 or later can add pins.
Use `Recreate` with identical `-required-ssh-algorithms` settings on every storage pod.
Omission blocks advances on pinned branches.
After first use of pins, never roll back below N.

A pinned ref policy now requires authentication even for public reads (401).
When the current or requested policy has pins, `PUT` requires `ssh_signers_version: 1` (422 if missing).

### Git over SSH

SSH is off by default.
To enable it, [initialize the login registry](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/authentication.md#ssh-login-registry), mount a shared Ed25519 host key and budget for a private repository copy per read and push slot.
Login grants last up to eight hours after a fresh OIDC sign-in.
The supported composite user signature is `ssh-mldsa44-ed25519`.
`ssh-mldsa87-p384` remains open under [#45](https://github.com/KimNorgaard/margit/issues/45).

### Browser approvals

The browser approval page is available for testing.
The maintainer signed off on the [test report](https://github.com/KimNorgaard/margit/issues/1427#issuecomment-8250722137) of browser approval.
A refused form could disrupt later requests on the same connection.
[#1436](https://github.com/KimNorgaard/margit/pull/1436) fixes this on the approval and merge pages.
The external assessment test cannot be rerun from this repository ([#1427](https://github.com/KimNorgaard/margit/issues/1427)).
Keep browser approvals off in production until the browser rollout requirements are met.
Browser merge still requires [separate verification before production rollout](https://github.com/KimNorgaard/margit/issues/1510) (B14).
Leave `-browser-merge` off on both servers until the [browser rollout requirements](https://github.com/KimNorgaard/margit/blob/main/docs/review-workflow.md#production-rollout) are met.
Leave `-storage-public-url` on the forge and `-review-forge-url` on storage unset.
If you used `-storage-public-url` for the Clone button, set `-clone-url` to the same URL instead.

### Buckets

- Keep your bucket when upgrading from `v0.1.0-rc.2` or `v0.1.0-rc.3`.
  You can push to existing repositories without recreating them.

### Upgrading from v0.1.0-rc.2, v0.1.0-rc.3 or a build of main

- If you enabled `-gitea-status` on a read-only build from `main`, remove it before upgrading.
  The same flag now lets service accounts with the repository's `status` scope post [Gitea commit statuses](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/webhooks-and-checks.md#optional-gitea-compatible-commit-statuses).
  Enable it only once every storage pod supports writes and turn it off before rollback.
- If you use the [forge database](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/deploy-forge.md#forge-postgresql-database), back it up and run `margit-forge database migrate` and `margit-forge database check` before starting the new forge pods.
  A forge built from rc.2 or rc.3 cannot use the migrated database.
  Before reverting the forge, follow the [database restore procedure](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/recovery.md#back-up-and-restore-the-forge-database) with the pre-upgrade backup.
  Schema version 15 adds positions to `pull_request_comments` without changing existing comments or requiring new grants.
  Schema version 16 adds approval operations to `idempotency_keys`.
  If you use the pull request API, give its role [the new grant](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/deploy-forge.md#forge-postgresql-database) to read `approval_operation_id` after the migration.
- Check your public repositories before you upgrade, and make those private whose names shouldn't be known.
  `margit-store` now lists the names of all public repositories, and of their organizations, to anyone who can reach it ([ADR 0118](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0118-repository-list.md)).
  Before, a visitor had to know the name of an organization.
- Change a probe of `margit-forge` that requests `/` to `/-/assets/style.css`.
  The front page now lists the repositories, so each request for it makes storage read up to 500 of them.
- Update log queries and alerts that match the message `image failed` of `margit-forge`.
  It is now `file failed`, and also covers raw files ([ADR 0116](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0116-raw-files.md)).
- The optional `automatic_versions` list in [the forge client file](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/deploy-forge.md#register-pull-requests-in-storage) grants permission to check branch movement and register automatic versions for the listed repositories.
  Existing files grant neither operation.
  Only a forge with `-automatic-versions` needs [the extra grants](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/deploy-forge.md#automatic-pull-request-versions) to record source moves and publish new versions.
  With the flag, the API's GET of a pull request can answer `outdated`, `source_moved` or `target_moved` as true although both branches are at the recorded commits, because a branch moved and came back ([ADR 0132](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0132-matched-branch-movement.md)).
  The page of the pull request shows such a move too, and its form can then record the same commits as a new version.
  Update clients that take `outdated` for a sign that a commit differs.
  Leave the flag off until the storage upgrade, client permissions and database grants are in place.
  Upgrade all storage pods and the forge before adding the list.
  Remove every such list before rolling back to `v0.1.0-rc.2` or `v0.1.0-rc.3` because both refuse even an empty one.
  After the first automatic registration, the repository needs at least `v0.1.0-rc.2` to read manifest version 5.
- Run `v0.1.0-rc.2` or later on every storage pod, with no older pod left, before you enable review, set a ref policy or use required checks.
  `v0.1.0-rc.2` is the first release that enforces all three, but it can't turn them on.
  The same applies to the security rebuild `v0.1.0-rc.3`.
  This upgrade adds `margit-store review enable`, the route that sets a ref policy, also with `required_checks`, and the route that reports check results.
    - Upgrade storage with the `Recreate` strategy.
      The minimum of `v0.1.0-rc.2` doesn't make rolling upgrades supported.
    - Before you enable review, meet the [conditions for the repository](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/webhooks-and-checks.md#review-markers-and-enabling-review), such as accounts and an `initial-` marker on every pod.
      No command turns review off again.
    - Don't set `required_checks` in a repository without review, because its branch then [can't move](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/webhooks-and-checks.md#protected-branches-ref-policy).
    - Once a repository has review or a ref policy, never go back to a storage release before `v0.1.0-rc.2`.
      Older releases refuse the repository, and removing its checks or emptying its policy [doesn't change that](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/webhooks-and-checks.md#protected-branches-ref-policy).
    - The same limit applies after you restore a manifest or the bucket, because the restore steps [set a policy, which can be empty](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/recovery.md#renew-the-ref-policy), in every restored repository.
      The restore also ends review there for good, so a branch that requires approvals or checks can't move until an admin removes both requirements.

### Changes

- The Forge API and CLI can open, refresh, comment on, approve and merge pull requests.
  [API merges](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/deploy-forge.md#merge-recovery-and-api-merges) are off by default and require the database grants, `-recover-merges` and `-api-merges`.
  Reviewers can opt into assignment, and the front page lists pull requests waiting for them.
  The Forge API accepts line comments on a reviewed diff.
- The repository browser can find files by path, display images, serve raw files, link to individual lines and compare branches and tags.
- An optional [WAL projector](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/how-to/deploy-forge.md#prepare-the-projection-schema) builds a repository activity index in PostgreSQL.
  Measure a full replay against the recovery budget before enrolling a repository.
- CI can report checks through the Storage API, and `margit status` lists the results.
  Gitea-compatible commit statuses are for display only and cannot satisfy required checks.
- Storage reports Git contention, WAL publication and review outcomes.
  The forge has an optional metrics listener, and both servers support optional request tracing.
- Git reads can reuse a cache refresh that finished while they waited.
  A cold cache can fetch a pack and its index in parallel.
- The [local Compose stack](https://github.com/KimNorgaard/margit/blob/v0.1.0-rc.4/docs/tutorials/full-stack.md) runs storage, the forge, PostgreSQL and a local identity provider with `just dev-full`.

## v0.1.0-rc.3 (2026-12-31)

This security rebuild uses the same source commit as [v0.1.0-rc.2](https://github.com/KimNorgaard/margit/releases/tag/v0.1.0-rc.2) (`a122debf0a1618ac1e10c6eb7bb4b0786170d722`).

### Security

The margit-store image picks up Alpine's musl fix for [OVE-20261229-0001](https://www.openwall.com/lists/oss-security/2026/12/30/3).
Pull and redeploy `ghcr.io/kimnorgaard/margit-store:v0.1.0-rc.3` to get the fix.

### Buckets

Reuse rc.2 buckets without migration.
This rebuild introduces no changes to the bucket format, API or configuration.
Rolling upgrades remain unsupported.
For upgrades from earlier versions, follow the rc.2 upgrade notes first.

## v0.1.0-rc.2 (2026-12-28)

The second release candidate for `v0.1.0` ([ADR 0070](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0070-release-candidates-for-v0.1.0.md)).
It has no compatibility promise, and upgrades use `Recreate`.
The next release candidate may change bucket formats, the Storage API, flags and configuration, and its notes say when buckets must be recreated.

The release has the `margit` CLI and the `margit-store` server and image.
It doesn't include `margit-forge`, the optional [web UI and pull request API](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#web-ui), which you build from source.

### Known issues

- A pusher who gets code execution in `git receive-pack` can still commit refs to objects that the bucket lacks, or that differ from the objects with those IDs.
  The damage stays in repositories that the pusher may push to, and the WAL entry names the pusher.
  `margit admin verify --git` now detects it, and `margit admin verify` without the flag doesn't.
  Repair the repository by restoring its manifest from before the push ([recovery](https://github.com/KimNorgaard/margit/blob/main/docs/recovery.md#restore-a-manifest), [ADR 0068](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0068-compromised-git-during-a-push.md)).

### Buckets

- A bucket from `v0.1.0-rc.1` works and doesn't need to be recreated.
- This release can read manifest versions 3, 4 and 5, which hold the state of pull request reviews and ref policies.
  It has no command or route that creates one, so no repository moves past version 2.
  `v0.1.0-rc.1` refuses a repository with such a manifest.

### Upgrading from v0.1.0-rc.1

These items also apply to builds of `main`.

- Check whether your identity provider's ID tokens hold a claim whose name differs from `sub` only in case, such as `SUB`.
  Older builds of `margit-store` and `margit-forge` could read the subject from that claim.
  Both now read only `sub`.
  The OIDC library still rejects some non-string variants, such as a group list named `SUB`.
  Give such claims a distinct name.
    - If the tokens have no `sub`, sign-in fails after the upgrade.
      Configure the provider to send `sub` before you upgrade.
    - If the tokens have both claims with different values, users can get a different margit subject at their next sign-in.
      To keep a user locked out, disable access at the identity provider and revoke both subjects.
      Revocation alone allows a fresh sign-in after the cutoff.
      Tokens and sessions issued before the upgrade keep the old subject for up to 8 hours, unless you revoke it.
- Check how your identity provider writes the `iat` claim of its ID tokens.
  A whole number of seconds, such as `1760000000`, needs no action unless a second claim differs from `iat` only in case.
  `margit-store` and `margit-forge` now read the time only from the claim named exactly `iat`, and read it exactly.
    - If the tokens have no `iat`, but a claim such as `IAT`, sign-in fails after the upgrade.
      Configure the provider to send `iat` before you upgrade.
    - If the tokens have both, margit now ignores the time in the other claim, which older builds could use as the issue time.
      The OIDC library still rejects the token if the other claim isn't a number or a string that holds one, such as a list named `IAT`, even when `iat` is valid.
      Give such claims a distinct name.
    - A fraction of a second is dropped for the 10-minute age limit and for revocations.
      Older builds could round it up to the next second, so a token right at the age limit or at a subject's revocation time can now be refused.
      The user signs in again to get a new token.
    - A fraction counts for the limit of 1 minute ahead of margit's clock.
      Older builds could accept a token up to a second past that limit.
- Update log queries and alerts that read the `path` field of `margit-store` or `margit-forge` logs.
  The field is now `route` and holds the pattern of the matched route, such as `GET /{org}/{repo}/info/refs`, in place of the path the client sent.
  Lines for refused credentials therefore no longer name the repository.
  Lines for denied requests hold its ID in the new field `repo` if the server had resolved it.
- Check the query parameters that your clients send to the Storage API, because it now answers 422 to some that `v0.1.0-rc.1` accepted.
    - Remove an empty `limit=`.
      List routes used the default for it.
    - `v0.1.0-rc.1` ignored the three parameters below.
      Leave them out unless you want what they turn on.
    - `signatures`, on the commit list, a single commit and comparisons, must be `true` and given at most once.
      `signatures=false` and an empty `signatures=` are refused.
    - `review`, on comparisons, must be `true` and given at most once.
      `review=false` and an empty `review=` are refused.
    - `git`, on verification, must be `true` or `false`.
      `git=1` and an empty `git=` are refused.
- If you plan to run `margit admin verify --git`, add the size of your largest repository to the `sizeLimit` of the cache volume.
  Each pod runs one such check at a time and holds a copy of the repository on that volume ([sizing](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#sizing)).
- Before enabling optional browser sign-in, exclude `sessions/*` from bucket backups and restores.
  An older backup can predate a user's logout.
- If you want both accounts and browser sign-in, pass the forge's client ID as `-oidc-forge-client-id` to `margit-store account init`, even if you enable browser sign-in later.
  The account directory and its pin fix the issuer and all client IDs, and no command changes them yet.
    - Before you turn accounts on with that pin, set the same `-oidc-forge-client-id`, and the `-session-secret-file` it needs, on every storage pod.
    - If your pin has no forge client ID, don't add `-oidc-forge-client-id` to pods that have accounts on.
      Browser sign-in isn't available with that directory.
    - A pod whose flags differ from the pin [closes accounts](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#close-accounts).
      It still starts, but every sign-in and every human token gets 500, or 503 on the forge's session routes.
      To reopen accounts, make the flags match the pin again and restart the pod.
- If accounts are on and people should be able to register the SSH keys they sign commits with, upgrade every `margit-store` pod and then run [`margit-store signer-keys init`](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#signer-keys) once.
  Until then the new routes answer 503, and an older pod answers 404 on them.
  From then on, revoking a person's tokens also means checking their signer keys, because a stolen token can have added one.

### Upgrading from a build of main

These items don't affect `v0.1.0-rc.1`, which had no account directory, pull request API or `margit-forge`.
If your build is older than `v0.1.0-rc.1`, follow [its upgrade notes](https://github.com/KimNorgaard/margit/blob/main/CHANGELOG.md#v010-rc1-2026-12-19) too.
The changes to the forge database, the account directory and the write requests of the pull request API are breaking.

- If you created the optional forge database with an earlier build of `main`, [back it up](https://github.com/KimNorgaard/margit/blob/main/docs/recovery.md#back-up-the-database) with that build and then run `margit-forge database migrate`.
  Schema version 2 adds a `profiles` table, and version 3 adds `pull_requests` and `pull_request_versions`, which only the optional pull request API uses.
  Version 4 adds `pull_request_comments` and `idempotency_keys`, and moves the keys of existing pull requests to the latter.
  Version 5 adds the columns `closer_account_id` and `closer_subject` to `pull_requests`, which record who closes a pull request through the API.
  They stay null on pull requests that you closed by hand.
  Version 6 adds the column `parent_id` to `pull_request_comments`, for replies, and needs no new grant.
  Version 7 adds `reviewer_listings` and `reviewer_assignments`, and versions 8 and 9 add six columns for them to `idempotency_keys`.
  Version 10 adds the columns `description`, `description_revision` and `description_edited_at` to `pull_requests`.
  Version 11 adds `pull_request_registrations` and two columns for it to `idempotency_keys`, which only a forge with the optional `-forge-credential-file` writes.
  Version 12 adds `merge_operations`, one column for it to `idempotency_keys`, and two states for pull requests, which nothing writes yet, and needs no new grant.
  A later build that merges needs the [grants to merge](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#grants-to-merge).
  If you add them early, do it after the migration and only for a role that has the grants to register, which stay in place.
  [Take them back](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#take-back-the-grants-to-merge) before you turn registration off.
  Version 13 adds `automatic_version_requests`, the columns `org` and `repo` to `pull_requests` and `automatic_source_seq` to `pull_request_versions`.
  A forge with `-forge-credential-file` now stores the repository's name in `org` and `repo` when it opens or refreshes a pull request with registration.
  Its role needs new grants for that, so run the [block to register](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#register-pull-requests-in-storage) again after the migration and before you start the new forge pods, also if the schema already had version 13.
  Without them, opening or refreshing a pull request where review is enabled is 503 after storage has registered it.
  An existing pull request that was opened with registration has no name until its next refresh with registration.
  One that was opened without registration never gets a name, because no refresh can register it.
  Nothing writes the table or `automatic_source_seq` yet.
  Until a build uses them, don't grant anything on the table, and don't grant `INSERT` on `automatic_source_seq`.
  The role of the pull request API keeps `SELECT` on the whole `pull_request_versions` table, which lets it read `automatic_source_seq`.
  If the pull request API was ever on, its role has `INSERT` on the whole `pull_request_versions` table, which covers the new column and would let the role add automatic versions.
  [Take that grant back](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#take-back-insert-on-whole-versions), also for a role that has the grants to register.
  Version 14 adds four indexes and needs no new grant.
  They cover the pending rows of `automatic_version_requests`, the open rows of `pull_requests` that have a repository name, the published rows of `pull_request_registrations` that opened a pull request, and the cancelled rows of `merge_operations`.
  The migration to version 14 blocks writes to these four tables while it builds the indexes.
  If an earlier build already migrated to version 13, run `margit-forge database migrate` again for it.
  If the pull request API is on, run the [updated SQL block for the role of `margit-forge serve`](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#pull-request-api) after the migration.
  Skip the block, here and wherever this entry says to run it again, if the role already has the [grants to register pull requests](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#register-pull-requests-in-storage).
  Such a role has every grant of the block, and the block would take back `INSERT` on `created_at`, `org` and `repo` of `pull_requests`.
  Opening a pull request where review is enabled would then be 503 after storage has registered it.
  The block replaces the grant on the whole `pull_requests` table with grants on single columns.
  The old grant lets the role insert pull requests that are already closed, with a forged closer.
  The block also grants `UPDATE` on `state` and the two closer columns, and without it closing a pull request is 503.
  It grants `UPDATE` on `current_version_id` too, and without it refreshing a pull request is 503.
  It grants the three description columns, and without them every route that returns a pull request or a diff is 503.
  It also grants `SELECT` on five columns of `pull_request_registrations`, and without it the same routes are 503, so run the block again even if the schema already had version 11 or later, unless the role has the grants to register.
  It grants `SELECT` on the two new columns of `idempotency_keys` too, which a retry of a request that started a registration needs.
  Run it again if you ran it with an earlier build that already had version 5.
  It grants `SELECT` and `INSERT` on `idempotency_keys` and `pull_request_comments`, which are new in version 4.
  Without the grant on `idempotency_keys`, every attempt to open, refresh or close a pull request or to comment is 503, retries included, but reads still work and don't reveal the missing grant.
  Without the one on `pull_request_comments`, adding and listing comments is 503.
  A build refuses a database with another schema version than its own.
  With profiles on, the profile page therefore returns 503 and sign-ins create no profiles on forge pods whose build doesn't match the database.
  Git doesn't use this database, and the repository browser uses it only for the handles of people who signed commits or tags.
- If you run `margit-forge`, give each pod room for 512 MiB more memory and two more processes.
  It now formats Markdown and colors code in child processes.
- If you ran `margit-store account init` with an earlier build of `main`, keep the pin and don't run `account init` again.
  What to do next depends on the build that ran it.
  Builds from before commit `6b7172b1` (2026-12-23) created version 1 directories, and that commit and later builds create version 2, which pods need before accounts can be enabled.
    - A version 2 directory needs no move, and neither does one that `account recover` has already moved.
      If its `account init` was interrupted, follow [Confirm an interrupted initialization](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#confirm-an-interrupted-initialization) and leave out `-schema-version`, which is 2 by default.
    - For a version 1 directory, [move the directory to version 2](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#move-a-version-1-directory-to-version-2) with `account recover`.
      Follow the order of those steps, which check the size of the directory before you stop its writers.
      If its `account init` was interrupted, they first check its archive record, and then finish it with `account confirm-init` and the flag `-schema-version=1`.
      Builds that created version 1 directories refuse a version 2 directory, so don't go back to one of them afterwards.
    - If you don't know which build ran an interrupted `account init`, follow the steps to confirm it without `-schema-version`.
      For a version 1 directory, `account confirm-init` then fails with an error that names both versions, and writes nothing.
      Keep the writers fenced and follow the steps for version 1.

  Accounts stay off until you configure `-account-pin-file` on the storage server.
- If the pull request API is on, upgrade every `margit-store` pod before `margit-forge`.
  The API has a new route for the [patch of one changed file](https://github.com/KimNorgaard/margit/blob/main/docs/spec/14-forge-api.md#651-one-file), which needs a new route in storage.
  An older storage pod answers 404 there, and the forge then answers 422 even for a file that has a patch.
  The forge also refuses a patch unless storage names its commits in the new headers `Margit-Merge-Base` and `Margit-Head-Oid`, so with an older storage pod every patch in the API is 503, and pull request pages show a notice in place of the diff of a whole version.
- If the pull request API is on, check every proxy before you upgrade `margit-forge`.
    - A proxy in front of the forge must pass on the five new `Margit-*` response headers of a [diff](https://github.com/KimNorgaard/margit/blob/main/docs/spec/14-forge-api.md#65-diff), which name its branches and commits.
      A proxy that drops them hides from API clients what an approval must repeat.
    - The same proxy must accept at least 4 KiB of response headers.
      The new ones can be almost 3 KiB long together, so a lower limit can make diffs fail that worked before.
    - A proxy between the forge and storage must pass on `Margit-Merge-Base` and `Margit-Head-Oid`.
- **Breaking:** API clients must send the new header `Margit-Write-Intent` to open, refresh, comment on or close a pull request, and get 400 without it ([ADR 0099](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0099-forge-writes-after-restore.md)).
  They get the value from the new route `GET /-/forge/v1/repos/{org}/{repo}/write-intent` before they decide on a change, and one value serves all changes of an account in a repository.
  Reads and the forms of the web UI need no change.
    - Update clients together with `margit-forge`.
      Older builds don't have the route, but ignore the header.
    - If a client sent a request without the header and never got a success, the change may exist.
      Before it sends the same key again with a value, it must follow the [retry rules](https://github.com/KimNorgaard/margit/blob/main/docs/spec/14-forge-api.md#51-the-intent-value).
    - After a restore of the forge database, the bucket or one manifest, give every forge pod a new CSRF key before you turn the API on again, and follow the [new steps](https://github.com/KimNorgaard/margit/blob/main/docs/recovery.md#restore-with-the-pull-request-api).
      Turn it on only when every forge pod runs a build that checks the header.
- If the pull request API is on, `margit-forge` now also serves [reviewer routes](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#reviewers), without a new flag.
  Writers can list themselves in a repository, search the people who did, and assign them to pull requests through the API.
    - After upgrading every `margit-store` pod and before upgrading `margit-forge`, run the [whole SQL block for the role of `margit-forge serve`](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#pull-request-api) again, even if the schema already has version 9.
      Skip the block if the role already has the [grants to register pull requests](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#register-pull-requests-in-storage).
      Such a role has every grant of the block, which would take back one that registration needs.
      Run only the query below the block for that role, with the lines for registration added.
      The block has new grants on `reviewer_listings` and `reviewer_assignments`.
      The query must then return no rows, which also requires that the role is a member of no other role.
      It lists every privilege on the tables that the block and the one for profiles don't grant, and every right to grant one to others.
      Without them these routes are 503, except `GET {repo}/reviewers/self`, which doesn't use the database.
      A 200 from that route therefore doesn't show that the grants are there.
      Everything else works as before.
    - The block also replaces `SELECT` on the whole `idempotency_keys` table with `SELECT` on single columns, so that the role can't read which login assigned or removed a reviewer.
    - Every [restore](https://github.com/KimNorgaard/margit/blob/main/docs/recovery.md#restore-with-the-pull-request-api) of the forge database, the bucket or one manifest now has listings to delete, and needs a new CSRF key before the API is on again.
      Otherwise a delayed request can list a person who has withdrawn, or assign a reviewer who was removed.
- If `margit-forge` already runs with both `-browser-pull-requests` and `-forge-credential-file`, the upgrade turns on the [forms to open and refresh pull requests](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#forms-to-open-and-refresh), without a new flag.
  Before you upgrade `margit-forge`:
    - Upgrade every `margit-store` pod to a build with `/-/sessions/register-pull-request` and `/-/sessions/register-version`.
      With an older pod, a form can be 503 and leave its registration pending.
    - Set the timeout of the ingress for a response from the forge to at least 120 seconds.
      If the ingress gives up earlier, the visitor doesn't get the page with the form to retry.
    - Set `terminationGracePeriodSeconds` of the forge pods to at least 120, so that a rollout doesn't cut off a running form.

### Changes

This release prepares storage for reviewed changes, but you can't use them yet.
**Not available yet** are enabling review on a repository, setting a ref policy or protected branch, approving a pull request, reporting or requiring status checks, and merging through margit.
The flags `-review-markers-file`, `-review-forge-url` and `-forge-clients-file` of `margit-store` exist, but none of them enables review.

Everything in this list is part of the release, and accounts are off by default.

- **Accounts** can be required for sign-in, and suspending one ends its access within 10 seconds ([enable accounts](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#enable-accounts)).
  `margit admin account` suspends and reactivates them.
- **Signer keys** let a person with an account register the SSH keys they sign commits and tags with, through `margit signer-key`.
  The Storage API then says who signed a commit or tag.
- **Verification** with `margit admin verify --git` also checks the Git objects of a repository, and finds missing objects and forged pack indexes ([ADR 0073](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0073-git-check-in-verify.md)).
  `margit admin verify` now also reports a WAL that doesn't start with the creation of the repository.
- **The Storage API** has new routes for tags, the last commit of each directory entry and the patch of one changed file, and comparisons name the commits they compared.
- **GC** needs much less memory for a long push history ([ADR 0072](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0072-gc-memory.md)).
  The pod that runs it holds about 90 bytes for each push of the last 7 days, where it used to hold that for every push.
  It still keeps the ID of every checkpoint, an estimated 14 MB at most for each year that a repository compacts every minute.
  For 7 days after a [bucket restore](https://github.com/KimNorgaard/margit/blob/main/docs/recovery.md#restore-a-bucket), it holds the entries of the whole history again, so size the pods' memory for every push in the bucket before you restore.
- **Login** refuses malformed callbacks from the identity provider, and keeps the text of its errors out of the logs.
- **Browse requests** whose client disconnects no longer count as 500 errors.
- **The image** of `v0.0.0-alpha.1` is deleted from GHCR, so move any deployment that still pulls it.

The optional `margit-forge`, which isn't part of the release, has these features when you build it from this commit.

- **The web UI** browses files, history, commits and diffs, with optional sign-in for private repositories.
- **The pull request API** opens, refreshes, comments on and closes pull requests, edits descriptions and assigns reviewers.
  It is off by default, and needs accounts and a PostgreSQL database.
- **The forms** for comments, descriptions and closing are off by default.
  The forms to open and refresh need review on the repository, so they can't succeed yet.

## v0.1.0-rc.1 (2026-12-19)

The first release candidate for `v0.1.0` ([ADR 0070](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0070-release-candidates-for-v0.1.0.md)).
It has no compatibility promise.
The next release candidate may change bucket formats, the Storage API, flags and configuration, upgrades use `Recreate`, and its notes say when buckets must be recreated.
`v0.1.0` tags the commit of the last release candidate, once an ADR declares the bucket formats and the Storage API stable.
That ADR is written only when no change to a bucket format, the Storage API or the configuration has merged since that release candidate, and no critical or high finding is open.

### Security fixes

These were found and fixed before this release, and affect only builds of `main`.

- **Critical:** a client with read access, anonymous on a public repository, who got code execution in `git upload-pack` could plant a hook in the pod's cache of that repository.
  The next push on that pod ran the hook, which committed ref updates of its own with the pusher's identity and rights.
  Only `receive-pack` now gets the hooks directory, the hook socket and write access to the repository ([#642](https://github.com/KimNorgaard/margit/issues/642), [#676](https://github.com/KimNorgaard/margit/pull/676), [ADR 0071](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0071-git-read-paths-and-process-groups.md)).
- **High:** a compromised `git` process that left its process group outlived the repository lock, and could change the repository while another request worked on it.
  A `git` process can no longer leave its group, and the group is killed after every `git` command ([#646](https://github.com/KimNorgaard/margit/issues/646), [#677](https://github.com/KimNorgaard/margit/pull/677), [#673](https://github.com/KimNorgaard/margit/issues/673), [#678](https://github.com/KimNorgaard/margit/pull/678), ADR 0071).

### Known issues

- A pusher who gets code execution in `git receive-pack` can commit refs to objects that the bucket lacks, or that differ from the objects with those IDs.
  The damage stays in repositories that the pusher may push to, and the WAL entry names the pusher.
  `margit admin verify` doesn't detect it yet ([#652](https://github.com/KimNorgaard/margit/issues/652)).
  Repair the repository by restoring its manifest from before the push ([recovery](https://github.com/KimNorgaard/margit/blob/main/docs/recovery.md#restore-a-manifest), [ADR 0068](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0068-compromised-git-during-a-push.md)).

### Buckets

- A bucket from `v0.0.0-alpha.1` works and doesn't need to be recreated.

### Upgrading from v0.0.0-alpha.1

- `serve` requires `-token-key-dir`, a directory with the [token keys](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#token-keys).
- `serve` also listens on `-admin-listen`, `:8081` by default, for probes and metrics.
  It has no authentication, so restrict who can reach it ([ports](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#ports-and-outbound-connections)).
- The bucket credentials must also allow listing and deleting objects, which maintenance needs ([credentials](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#credentials)).
- Nodes need Linux 5.19 or later with Landlock enabled, because every `git` process runs in a sandbox.
  A pod that can't apply the sandbox exits at startup ([git sandbox](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#git-sandbox)).
- The cache volume must allow executing files.
  A pod with a `noexec` volume at `-cache-dir` exits at startup ([#374](https://github.com/KimNorgaard/margit/pull/374)).
- **Breaking:** a pod refuses to start on a Ceph RGW bucket with versioning or object lock, because RGW loses concurrent pushes there.
  A pod can still start there by chance, so a successful start doesn't prove that the bucket is safe.
  Use a bucket without either ([#549](https://github.com/KimNorgaard/margit/pull/549)).
- **Breaking:** a pod refuses an S3 `GET` reply without a `Content-Length` or an `ETag`.
  Behind a proxy that removes either header, it exits at startup, so configure the proxy to keep them ([#576](https://github.com/KimNorgaard/margit/pull/576)).

### Upgrading from a build of main

The items about Linux, the cache volume, Ceph RGW and S3 replies above also apply to older builds of `main`.
The items below don't affect `v0.0.0-alpha.1`, which had no webhooks and stored no repositories.

- **Breaking:** a pod with a webhook secret under 32 bytes exits at startup.
  Replace it in its `secret_file` and in the receiver before you upgrade ([#491](https://github.com/KimNorgaard/margit/pull/491)).
- **Breaking:** manifests carry a checksum.
  Stop all old pods before you start new ones, because an old pod refuses a repository that a new pod has written to.
  After that write, you can't go back to an older build ([#540](https://github.com/KimNorgaard/margit/pull/540)).
- Check whether the path in `-cache-dir` contains `[`.
  If it does, older builds replaced the packs of repositories with 16 packs or more with an empty pack, and GC deletes the originals 7 days later.
  Stop all pods and copy the bucket before you upgrade, so the originals can be restored ([#565](https://github.com/KimNorgaard/margit/pull/565)).

### Changes

`v0.0.0-alpha.1` only started on a bucket.
This release serves repositories.

- **Git over HTTP:** clone, fetch and push, with a pre-receive check of every push before it commits.
  A pod limits concurrent pushes and read `git` processes, and fails responses and request bodies that stall.
- **Authentication:** access tokens MACed with the keys in `-token-key-dir`, OIDC login in the browser and in the CLI, exchange of OIDC ID tokens for access tokens, and token revocation that reaches every pod within 10 seconds.
- **Authorization:** repositories are private or public, and tokens carry `read`, `write` or `admin` scopes per repository or organization, or `host:admin`, which only `margit-store token issue` issues.
- **Storage API** under `/-/api/v1`, described by an OpenAPI document: organizations, repositories, refs, trees, files, history, compare, tokens, usage, the audit log, the WAL and `verify`.
- **CLI** `margit`: `auth login`, `status` and `logout`, a git credential helper with `setup-git`, and `org`, `repo` and `admin` commands.
- **Integrity:** every WAL entry is signed and names the actor and request.
  Pods refuse a rolled-back or forged manifest, check cached files and new packs against their checksums, and `margit-store key revoke` revokes a compromised signing key.
- **Audit log** of signed events for host actions, read through the Storage API.
- **Webhooks:** signed push events, delivered right after the push commits, with a queue per webhook.
- **Maintenance:** one pod at a time holds a lease and compacts repositories, repacking small packs geometrically and folding WAL entries into checkpoints.
  GC deletes unreferenced objects after the retention window.
- **Cache:** `-cache-max-bytes` evicts the least recently used repositories.
- **Operations:** health endpoints and Prometheus metrics on `-admin-listen`.
- **Sandbox:** every `git` process runs in a Landlock and seccomp sandbox and in its own process group, which is killed after the command.
- **Object store:** the startup probe refuses more broken stores, hung requests time out, writes resend with backoff, and the GCS store no longer follows redirects.
- **Image:** git is pinned, the image holds the licence texts of its Alpine packages, and the release carries their sources.
