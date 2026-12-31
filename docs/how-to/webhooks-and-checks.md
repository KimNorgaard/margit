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

First read the current policy and note its `revision` string (empty when no policy has been set yet):

```sh
curl --fail-with-body -H "Authorization: Bearer $MARGIT_TOKEN" \
  https://git.example.com/-/api/v1/repos/acme/app/ref-policy > policy.json
```

Each rule in `rules` targets an exact branch under `refs/heads/` and immediately blocks branch deletion and non-fast-forward force pushes.
Send the complete rule set back with `PUT`, keeping `revision` so concurrent edits fail with HTTP `409` instead of overwriting each other:

```sh
curl --fail-with-body -X PUT \
  -H "Authorization: Bearer $MARGIT_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "revision": "",
    "rules": [
      {
        "ref": "refs/heads/main",
        "required_approvals": 0,
        "required_checks": []
      }
    ]
  }' \
  https://git.example.com/-/api/v1/repos/acme/app/ref-policy
```

!!! warning "Approvals and required checks freeze direct pushes"

    Setting `required_approvals` above `0` or adding entries to `required_checks` blocks **all** direct `git push` updates to that branch (create the branch first before protecting it).
    Advancing a branch with either requirement needs [review storage enabled](#review-markers-and-enabling-review) in the repository, which tagged releases do not yet expose.
    Do not set `required_checks` or non-zero `required_approvals` in production until review is enabled on the repository; to unfreeze a branch, `GET` the policy, set `required_approvals` to `0` and `required_checks` to `[]`, and `PUT` it back with the current `revision`.

Once a repository has a ref policy (even an empty one), its manifest uses schema version 4 or 5 and cannot be downgraded to a `margit-store` build older than `v0.1.0-rc.2`.
If `PUT` returns HTTP `409` with `manifest_too_large`, follow [Make room for a ref policy](recovery.md#make-room-for-a-ref-policy).

## Native CI check results

When review storage is enabled on a repository, CI systems report enforceable check states (`pending`, `success`, `failure`, `error`) to `POST /-/api/v1/repos/<org>/<repo>/commits/<oid>/checks` using a service-account token with `<org>/<repo>:check` (or `<org>/*:check`) scope ([Spec 13, §4.9](../spec/13-storage-api.md#49-check-results)).

- Each report names the repository's review `marker`, a fresh operation `id` (ULID), the `context` name, the `state`, and `after` (the WAL `seq` of the previous check result from the same reporter and context on that commit, or `0` for the first report) so delayed reports from older CI runs cannot overwrite newer failures.
- Start CI test execution only after the initial `pending` report commits to storage.
- Users inspect current check results on a commit with `margit status <org>/<repo> <commit-oid>`.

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
