# Server defaults before v0.1.0

This [#1540](https://github.com/KimNorgaard/margit/issues/1540) baseline covers the 57 storage and 33 forge options in `serve -h` at [b39c89dd](https://github.com/KimNorgaard/margit/commit/b39c89dd2e82c3fccd4c79a050e0ab1e503f64ea).
The [flag reference](server-configuration.md) gives individual values and file formats.
A successful start alone cannot establish that the other pods, grants or stored records are ready.

## Minimum inputs

| Service | Binary defaults and required inputs | Deployment recommendation |
|---|---|---|
| [Storage](../how-to/deploy-storage.md) | HTTP `:8080`, admin `:8081`, no eviction threshold. Supply the five storage prerequisites below, [both signing keys and token keys](../how-to/keys-and-secrets.md), credentials for a conditional-write S3 or GCS bucket, sandboxed Git and a writable executable cache. | Terminate TLS at ingress, isolate unauthenticated admin ports and set a cache limit with room for active repositories. [Bootstrap a `host:admin` token](../how-to/deploy-storage.md#bootstrap-the-first-organization-and-repository) with `margit-store token issue` using bucket credentials, signing keys and token keys. Git needs neither forge nor PostgreSQL. |
| [Public browser](../how-to/deploy-forge.md#repository-browser-without-sign-in-or-postgresql) | HTTP `:8090`, admin off. Only the HTTPS Storage API origin is required. | Use separate hostnames and set the clone URL explicitly for public links. |
| [Signed-in browser](../how-to/deploy-forge.md#browser-oidc-sign-in) | Add [storage OIDC](../how-to/authentication.md#human-oidc-login-and-scope-mapping), a third client (confidential, for the forge) and the shared session secret on storage first. Supply all seven forge sign-in inputs below. | Use the same issuer, distinct client IDs and independent session, cookie and CSRF keys. Request the scopes needed for group mapping. Private browsing needs neither profiles nor PostgreSQL. |
| [Accounts](../how-to/authentication.md#canonical-account-directory) | Off. Add storage OIDC, a pin and a separate S3 archive with default COMPLIANCE retention, region and dedicated credentials. Provisioning defaults to restricted. | Confirm a common subject namespace and complete client set before fresh initialization, including a planned forge client. Save the pin independently. Check the expected generation on every pod before admitting traffic. |
| [SSH](../how-to/authentication.md#enable-git-over-ssh) | Off. Add accounts, initialize the login registry once, supply all four storage SSH flags and register a login key. | Share one dedicated Ed25519 host key, publish its fingerprint independently and choose allowed user signatures. Use `none` for the forge origin only without a forge. |
| [Collaboration](../how-to/deploy-forge.md#forge-postgresql-database) | Off. Add accounts for identified users, forge sign-in and a PostgreSQL DSN for profiles. Add a matching independent reviewer secret on both services for pull requests. | Bootstrap a new database once. Back up before upgrades, migrate, check schema 16 and grant the serving role only the selected operations. Enable handle assignment deliberately. For [registration](../how-to/deploy-forge.md#register-pull-requests-in-storage), pair the forge credential with a storage client authorized for the repository and [enable review](../how-to/webhooks-and-checks.md#review-markers-and-enabling-review) separately. |

The [development storage wrapper](https://github.com/KimNorgaard/margit/blob/b39c89dd/dev/margit-dev.sh) also selects a token issuance key.
Without one, token verification still works but API issuance returns 501.
The [full stack startup script](https://github.com/KimNorgaard/margit/blob/b39c89dd/dev/full/margit-dev-full.sh) selects automatic provisioning and [Compose](https://github.com/KimNorgaard/margit/blob/b39c89dd/compose.yaml) assigns handles from email and enables merges.
Keep browser approval and merge off in production pending the gates below.

## Option inventory

Each option has one primary role per binary.
Optional capabilities can have mandatory inputs once selected.
Policy choices stay explicit because they determine who gets access, which proofs count or what personal data becomes permanent.

| Binary | Role | Options |
|---|---|---|
| Both | Operational tuning | `-listen`, `-admin-listen`, `-trace-percent` |
| Both | Optional capability | `-trace-collector`, `-trace-ca-file`, `-trace-cert-file`, `-trace-key-file` for a mutual TLS collector. Omit all tracing options when off, even the sampling percentage. |
| Both | Policy choice | `-oidc-scopes`, `-oidc-algorithms` |
| Storage | Prerequisite | `-store`, `-bucket`, `-signing-key-dir`, `-trusted-key-ids`, `-token-key-dir` |
| Storage | Operational tuning | `-s3-endpoint`, `-s3-path-style`, `-cache-dir`, `-cache-max-bytes`, `-git-max-cpu`, `-git-max-memory`, `-max-pushes`, `-max-reads`, `-max-compactions`, `-sweep-workers` |
| Storage | Optional capability | `-token-issue-key-id`, `-public-url`, `-oidc-issuer`, `-oidc-client-id`, `-oidc-client-secret-file`, `-oidc-cli-client-id` and the scope map are all required for OIDC. Webhooks also require the public URL. |
| Storage | Optional capability | `-oidc-forge-client-id`, `-session-secret-file`, `-account-pin-file`, `-archive-bucket`, `-archive-region`, `-archive-endpoint`, `-archive-credentials-file`, `-reviewer-secret-file` |
| Storage | Optional capability | `-ssh-listen`, `-ssh-host-key`, `-ssh-login-forge-url` plus the user signature policy for SSH. Independently, `-webhooks`, `-gitea-status` (display only) and `-push-cert-seed-file` with the push signature policy. |
| Storage | Policy choice | `-revoked-key-ids`, `-oidc-groups-claim`, `-oidc-scope-map`, `-account-provisioning`, `-ssh-user-signatures`, `-required-ssh-algorithms`, `-push-cert-signatures`, `-review-markers-file`, `-forge-clients-file` |
| Storage | Temporary rollout control | `-previous-session-secret-file`, `-previous-reviewer-secret-file` |
| Storage | Optional capability | `-review-forge-url`, `-browser-merge` |
| Forge | Prerequisite | `-storage-url` |
| Forge | Optional capability | `-clone-url`, `-ssh-login-storage-url` |
| Forge | Optional capability | Sign-in requires `-public-url`, `-oidc-issuer`, `-oidc-client-id`, `-oidc-client-secret-file`, `-session-secret-file`, `-login-key-file`, `-csrf-key-file` together. |
| Forge | Optional capability | `-database-dsn-file`, `-reviewer-secret-file`, `-forge-credential-file`, `-automatic-versions`, `-browser-pull-requests`, `-storage-public-url`, `-recover-merges`, `-api-merges`, `-browser-merge` |
| Forge | Policy choice | `-profile-assign-handles`, `-profile-handle-claim`, `-profile-handle-format`, `-profile-reserved-handles`, `-projected-repository` |

## Rollout and rollback

Use `Recreate` between candidates.
Reader minimums below apply to the affected records even after a feature is switched off.
They do not guarantee that an older binary accepts the current configuration or database.

| Control and decision | When to proceed and what to retain |
|---|---|
| [Session](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0075-browser-sessions.md) and [reviewer](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0084-reviewer-search-and-assignment.md) secret rotation | For each secret separately, deploy storage that accepts both values before switching any forge. Remove the previous value once every caller uses the new one. An old single-secret reader must accept the active value before rollback. Keep both rotation options available for the next rotation. |
| [Review markers](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0087-review-storage.md#rollout), [checks](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0098-required-status-checks.md) and [automatic versions](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0112-automatic-pull-request-versions.md) | Deploy rc.2 or newer everywhere before rc.4 writers. Keep the marker as a restore fence. Automatic registration requires polling grants and explicit repository permission. Strip even empty `automatic_versions` lists before reverting to rc.2 or rc.3. Neither can use the migrated forge database. |
| [Handles](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0082-forge-profiles.md) and [projection](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0138-projector-replay.md) | Wait out old login cookies (10 minutes) after changing claim scopes before assigning permanent handles. After restore, suspend assignment until lost handles are reconstructed. Enroll only after all storage pods serve entry IDs and all forge pods check the block. Keep enrollment IDs through restores. Drain collaboration and confirm removal under ADR 0138 before reverting to an unaware forge. |
| [Forms](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0090-browser-review-actions.md), [approval](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0091-browser-approval.md) and [browser merge](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0092-browser-merge.md#rollout) | Require storage routes first, fresh sessions for forms and approval before merge. Complete [production rollout R6](https://github.com/KimNorgaard/margit/blob/main/docs/review-workflow.md#production-rollout), including [B14](https://github.com/KimNorgaard/margit/issues/1510), before production approval or merge. Older storage can reject the sign-in state or lack the session routes. |
| [API and browser merge recovery](../how-to/deploy-forge.md#merge-recovery-and-api-merges) | Require check enforcement everywhere and `-recover-merges` on every forge pod before enabling either merge path. Pods accepting merges need full merge grants. The narrower recovery grants suffice only with both merge paths off. Stop new reservations on the forge first, then disable browser merge on storage. Keep recovery, credentials, repository access and grants until no operations are pending. |
| [Gitea status](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0131-gitea-commit-statuses.md) | Remove the flag when upgrading from a read-only development build. Enable only after all pods support POST and the operator accepts status writes. Disable before rollback. These reports never satisfy required checks. |
| [SSH signer pins](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0134-required-ssh-signatures.md) and [push certificates](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0139-ssh-push-certificates.md) | rc.4 reads pins. rc.4 and rc.5 cannot add them. Omitting allowed algorithms blocks pinned advances. Install rc.5 everywhere before advertising signed pushes with a later writer. Keep each reader floor after first use. Advertising changes Git's `if-asked` behavior and needs accounts, registered signing keys and a shared 48-byte seed. |

Remove the old secrets explicitly after rotation.
The other options still control access, recovery or optional services after a rollout ends.
No decision authorizes removing a flag or enabling writes by default.
For [#1549](https://github.com/KimNorgaard/margit/issues/1549), verify previous deployment inputs, rollback and migration evidence and obtain approval before retiring any control.

## Verification and release blockers

- Built both commands and compared `serve -h` with [storage validation](https://github.com/KimNorgaard/margit/blob/b39c89dd/cmd/margit-store/serve.go), [forge validation](https://github.com/KimNorgaard/margit/blob/b39c89dd/cmd/margit-forge/main.go) and the reference.
  Both help listings matched the flag names in the reference.
  Local probes rejected incomplete OIDC, SSH, signing, tracing and merge settings.
  Storage with the five inputs reached key loading.
  The anonymous forge served `/-/assets/style.css` with HTTP 200 on loopback without contacting a deployment.
- Empty `-clone-url=` uses `-storage-public-url` if set, while empty `-required-ssh-algorithms=` fails.
  A valid projection ID passes parsing without a DSN and [opening profiles](https://github.com/KimNorgaard/margit/blob/b39c89dd/cmd/margit-forge/profiles.go) does not verify migrations.
  [SSH startup](https://github.com/KimNorgaard/margit/blob/b39c89dd/cmd/margit-store/ssh.go) can precede registry readiness and [signed push configuration](https://github.com/KimNorgaard/margit/blob/b39c89dd/cmd/margit-store/pushcert.go) checks the flag pair independently of account availability.
  Keep explicit deployment checks and cover these cases in [offline validation](https://github.com/KimNorgaard/margit/issues/1544).
- The [tag check](https://github.com/KimNorgaard/margit/blob/b39c89dd/.github/scripts/check-tag-name.sh) rejects `v0.1.0`.
  Resolve [#1513](https://github.com/KimNorgaard/margit/issues/1513) before the final candidate.
  Under [ADR 0003](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0003-versioning.md), removing configuration keys breaks compatibility.
  Test adjacent minor versions and prior release data from stability onward.
- Under [ADR 0070](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0070-release-candidates-for-v0.1.0.md), ship the [post-rc.5 changes](https://github.com/KimNorgaard/margit/blob/b39c89dd/CHANGELOG.md) in another candidate.
  Repeat for any later format, Storage API or configuration change.
  Close critical and high findings and record the final candidate's runtime in the separate stability ADR before tagging that exact commit.
