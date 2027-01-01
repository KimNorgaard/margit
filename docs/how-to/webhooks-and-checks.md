# Configure webhooks, branch rules, and checks

`margit-store` delivers signed push webhooks from repository write-ahead logs, enforces protected branch policies on every push and merge, and accepts both native enforceable CI check results and optional Gitea-compatible display statuses.

## Push webhooks

Pass `-webhooks=<path>` alongside `-public-url=https://<host>` on `margit-store serve` to send HTTP `POST` notifications for committed pushes ([Spec 10, Webhooks](../spec/10-webhooks.md)):

```json
{
  "webhooks": [
    {
      "name": "tekton",
      "url": "http://el-margit.tekton-pipelines.svc:8080",
      "repos": ["apps/*", "infra/cluster-config"],
      "secret_file": "/etc/margit/webhooks/tekton"
    }
  ]
}
```

Configuration and delivery rules:

- `name` is 1 to 63 characters of `a-z`, `0-9`, and `-`, unique across the file.
- `url` uses `https` or `http` (for in-cluster Services), with no user info, query string, or fragment.
- `repos` lists exact `<org>/<repo>` names or `<org>/*` wildcards.
- `secret_file` contains at least 32 bytes (trailing whitespace is trimmed; generate with `openssl rand -hex 32`).
- Every request carries `X-GitHub-Delivery` (a deterministic UUID v8 derived from repository ID, WAL sequence, and ref) and HMAC-SHA-256 signatures in both `X-Hub-Signature-256` and `X-Signature`.
- Delivery is **at-least-once** and ordered per `(webhook, repository)`.
  Non-`2xx` responses retry indefinitely with exponential backoff from 1 second to 5 minutes.
  Each webhook runs an isolated worker queue (`-sweep-workers`, default `16`) so a slow receiver only delays itself.

For end-to-end Kubernetes examples with Flux and Tekton Triggers, see [GitOps with Flux and Tekton](../tutorials/gitops.md).

## Protected branches (`ref-policy`)

Repository administrators read and replace a repository's branch protection rules at `/-/api/v1/repos/<org>/<repo>/ref-policy` ([Spec 13, Storage API](../spec/13-storage-api.md#63-ref-policy)).

Save the current policy and inspect `policy.json` before editing it.

```sh
url=https://git.example.com/-/api/v1/repos/acme/app/ref-policy
curl --fail-with-body -H "Authorization: Bearer $MARGIT_TOKEN" "$url" > policy.json
```

Each rule protects one exact branch under `refs/heads/` against deletion and non-fast-forward pushes.
The required `ref_raw` field holds the full branch name encoded in base64.
If you include `ref`, it must match `ref_raw`.

For the first `PUT` only, when `revision` is empty, use this `policy.json` to protect `main`.

```json
{
  "revision": "",
  "rules": [
    {
      "ref": "refs/heads/main",
      "ref_raw": "cmVmcy9oZWFkcy9tYWlu",
      "required_approvals": 0,
      "required_checks": []
    }
  ]
}
```

For an existing policy, edit the file you downloaded, keeping its `revision` and every rule you want to retain.
`PUT` replaces the entire policy.

```sh
curl --fail-with-body -X PUT \
  -H "Authorization: Bearer $MARGIT_TOKEN" \
  -H "Content-Type: application/json" \
  --data-binary @policy.json "$url"
```

If a concurrent change such as a push causes HTTP `409`, fetch the latest policy and reapply your changes.

!!! warning "Approvals and required checks freeze direct pushes"

    Setting `required_approvals` above `0` or adding entries to `required_checks` blocks **all** direct `git push` updates to that branch (create the branch first before protecting it).
    Advancing a branch with either requirement needs [review storage enabled](#review-markers-and-enabling-review) in the repository, which tagged releases do not yet expose.
    Do not set `required_checks` or non-zero `required_approvals` in production until review is enabled on the repository; to unfreeze a branch, `GET` the policy, set `required_approvals` to `0` and `required_checks` to `[]`, and `PUT` it back with the current `revision`.

Once a repository has a ref policy (even an empty one), its manifest uses schema version 4 or 5 and cannot be downgraded to a `margit-store` build older than `v0.1.0-rc.2`.
If `PUT` returns HTTP `409` with `manifest_too_large`, follow [Make room for a ref policy](recovery.md#make-room-for-a-ref-policy).

### Required SSH signatures

This is release N of the [signer pin rollout](../adr/0134-required-ssh-signatures.md).
It enforces existing `required_ssh_signers` on each branch.
You can renew or remove pins on N.
Adding a pair to any branch at the current revision returns 422, even if another branch already trusts it.

1. Enable accounts and [register the signing keys](authentication.md#ssh-commit-signing-keys).
   Verify each account ID and fingerprint independently.
1. Record the [allowed signature formats](../reference/server-configuration.md#required-ssh-signatures) in deployment history.
   Use `Recreate` with identical `-required-ssh-algorithms` settings on every storage pod.
   Omission blocks advances on pinned branches.
1. [Deploy N everywhere](deploy-storage.md#upgrade-storage-for-ssh-signer-pins) before N+1 or later can add pins.
   Create the branch before pinning it, because a signer rule blocks creation.
   After the first use of pins, never roll back below N.

Use a token to read a pinned policy, even for public repositories (401 otherwise).
Keep the top-level `ssh_signers_version: 1` on `PUT` whenever the old or new policy has pins (422 if missing), including when deleting a whole rule.
To remove the last pin, omit `required_ssh_signers` from that rule.
An empty list is invalid.
After a lost reply, retry the same body, including version 1.

Each newly reachable commit must be signed with a pinned key still registered to its active human owner.
This covers merges and side histories, including commits already on another branch.
[Limits](../spec/09-auth.md#91-ref-policy-on-a-push) apply per attempt across all branches.
For bot commits or lost trust, reapply the changes on a fresh branch from the target, sign with a trusted key and repeat review and checks for the new commit IDs.

For rotation on a release that can add pins, overlap the old and new pins and remove the old one before retiring its key.
On compromise, [remove the key registration](authentication.md#ssh-commit-signing-keys) globally at once and fence affected writes.
The owner can register the key again, so remove every pin for it.
Replace a last pin in the same `PUT` or keep writes fenced, including on N if a replacement would add a pair.

## Native CI check results

Enable review on the repository and give the CI service account `<org>/<repo>:check` scope.
For a private repository, also grant `<org>/<repo>:read` to list results.

1. List results with `GET /-/api/v1/repos/<org>/<repo>/review/checks/<commit>?repository_id=<id>`.
   Restart the listing without a cursor on 409 `list_changed`.
   Use the returned `marker` and set `after` to the current `seq` for this reporter and context on this commit, or `0` if absent across all pages.
1. Send `pending` to `POST /-/api/v1/repos/<org>/<repo>/review/checks`.
   Save every report before sending it, including `repository_id`, the full `commit` ID, `marker`, a fresh ULID as `id`, `context`, `state` and `after`.
   Start CI only after storage confirms the report.
   If confirmation fails, alert the operator because an earlier success may still count.
1. Report `success`, `failure`, `error` or `skipped` with a new `id` and the pending result's `seq` as `after`.
   Inspect results with `margit status <org>/<repo> <commit-oid>`.

Retry a lost reply with the same reporter and identical report.
A later 409 cannot settle an earlier lost reply.
For 409 `check_busy`, allow at most two such resends with increasing randomized backoff within the original deadline.
To resume after restart, persist the deadline before the first send and count each contention retry durably before sending it.
For `manifest_too_large`, [make room](recovery.md#make-room-for-a-ref-policy) before retrying.
Stop reporting on every other POST 409, including `check_conflict` on older servers.
Never advance `after` to retry an old result.
See [Spec 13, §4.9](../spec/13-storage-api.md#49-check-results) for the full retry rules.

## Optional Gitea-compatible commit statuses

For CI integrations that only speak the Gitea or Forgejo status API (Forgejo SDK v3.0.0), pass `-gitea-status` to `margit-store serve` to expose `/api/v1/version` and `/api/v1/repos/<owner>/<repo>/commits/<sha>/statuses`.

- Issue a dedicated service-account token with `<org>/<repo>:status` (add `<org>/<repo>:read` only if the reporter also lists statuses on a private repository).
  These routes accept `Authorization: token <mgt_token>` as well as `Bearer` and Basic auth.
- Gitea statuses are unsigned display records stored under `compat/statuses/` (up to 30 rows per commit across all reporters).
  They **never** satisfy `required_checks` in a branch policy; use native checks above for merge gates.

## Review markers and enabling review

`-review-markers-file` points `margit-store serve` at a JSON file (at most 1 MiB, holding up to ~15,650 entries in compact JSON) mapping repository ULIDs to `initial-<ULID>` or `restored-<ULID>` markers:

```json
{
  "01JF0000000000000000000001": "initial-01JF000000000000000000000A",
  "01JF0000000000000000000002": "restored-01JF000000000000000000000B"
}
```

Generate a fresh uppercase ULID suffix with:

```sh
echo "0$(LC_ALL=C tr -dc '0-9A-HJKMNP-TV-Z' < /dev/urandom | head -c 25)"
```

Keep this file in your deployment configuration **outside** both the bucket and PostgreSQL so restoring either store never rolls a marker backward.
Every manifest or bucket restore requires stopping storage pods and assigning new `restored-<ULID>` markers even on repositories that never enabled review ([Back up and restore](recovery.md#order-of-a-manifest-bucket-or-database-restore)).

In development builds of `main` (not yet included in tagged releases), `margit-store review enable` activates review storage on a repository that has never been restored, once all storage pods have [accounts enabled](authentication.md#canonical-account-directory), `-review-markers-file` rolled out with an `initial-` marker for the repository's ULID, and [pull request registration](deploy-forge.md#register-pull-requests-in-storage) configured on `margit-forge`:

```sh
margit-store review enable -repo=acme/app \
  -store=s3 -bucket=live \
  -review-markers-file=/etc/margit/review-markers.json \
  -pin-file=/etc/margit/account.pin \
  -signing-key-dir=/run/secrets/signing -trusted-key-ids="$TRUSTED_IDS" \
  -oidc-issuer=https://id.example.org -oidc-client-id=storage \
  -oidc-cli-client-id=cli -oidc-forge-client-id=forge \
  -archive-bucket=account-backup -archive-region=eu-north-1 \
  -archive-endpoint=https://backup.example.org \
  -archive-credentials-file=/run/secrets/archive \
  -confirm-never-restored
```

If `review enable` exits non-zero, check its message carefully before rerunning: `don't run review enable again` means loading the account directory failed and requires checking both buckets against your external evidence first, while `before you run it again` prints the confirmed epoch, generation, and SHA-384 to verify before retrying.
