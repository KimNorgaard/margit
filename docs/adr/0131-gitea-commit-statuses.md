# 0131. Gitea commit statuses for display

- Status: proposed
- Date: 2026-12-30
- Feature: [Commit status compat API #41](https://github.com/KimNorgaard/margit/issues/41)
- Supersedes only these rules
    - The action lists in [0021](0021-visibility-and-builtin-authorizer.md), [0033](0033-storage-api-foundation.md) and [0081](0081-caller-identity.md) for `ReportStatus`, and the limit on `ReadSelf` in 0081 for the version probe.
    - The prefix in 0033 and rejection of `token` in [0022](0022-access-tokens.md#verifying) on these routes, pagination in 0033 for this list and decoder error text in [0038](0038-storage-api-openapi.md) for this POST.
    - Signed audit in [0026](0026-audit-log.md) only for these untrusted display rows.

## Context

[Tekton Pipelines as Code](https://github.com/tektoncd/pipelines-as-code/blob/50c39737533445c222317685ecc2c57ddefa3a98/pkg/provider/gitea/gitea.go#L381-L411) posts a [Gitea status](https://github.com/go-gitea/gitea/blob/06c6be68f5b0e26c60cab76b676418ce924f7d1a/modules/structs/status.go#L53-L62) and can report a skipped run as success.
The request lacks the run ID, previous sequence, repository ID and restore marker that [native checks](0098-required-status-checks.md#order-and-replay) need.
Knowing [who reported a check](../prior-art.md#who-reports-a-check) cannot tell whether a late success predates a failure.

## Decision

Only native checks satisfy [required checks](../architecture.md#policy).
These display rows never affect the manifest, WAL, review index, native results or check quotas.

A new `margit-store serve -gitea-status` flag enables three signed-in routes, [off by default](../principles.md#capabilities-not-opinions).
Use the `internal/transport/storageapi` table, OpenAPI, access checks, strict JSON, limits and headers.
Only here accept `Authorization: token <margit-token>` as Bearer, rejecting multiple credentials, query tokens and impersonation.

| Method and path under `/api/v1` | Action | Success |
|---|---|---|
| GET `/version` | `ReadSelf` on the host | 200 and `{"version":"1.11.0+margit.status"}` |
| POST `/repos/{owner}/{repo}/statuses/{sha}` | `ReportStatus` | 201 and the recorded row |
| GET `/repos/{owner}/{repo}/commits/{sha}/statuses` | `Read` | 200 and a [JSON array](../spec/13-storage-api.md#31-encoding) in reverse write order |

- The version covers only Forgejo SDK v3.0.0 initialization, `CreateStatus` and `ListStatuses`.
  The list is an exception to Spec 13 §3.1 and accepts only `page=1` and `limit=0`, each optional.
- The built-in authorizer grants `ReportStatus` only to service accounts with `<org>/<repo>:status`.
  It grants nothing else and excludes wildcards, OIDC group maps and sessions.
  POST independently requires a service account token before reading the body.
- `owner` names the organization and `sha` is a full lowercase commit ID.
  GET reads the list without Git, returning `[]` only on absence.
  POST verifies the commit with a [read slot](../spec/13-storage-api.md#491-reporting) and the [check report deadline](../spec/05-wal.md#391-attempts-of-a-report).
- Require `state` (`pending`, `success`, `error`, `failure` or `warning`) and `context`.
  Apply [Spec 4 §3.5.12](../spec/04-formats.md#3512-check-result-records) to context and optional `description` and `target_url`, including credential checks.
  Use a fixed 400 for decoding errors.
  Missing required fields, nulls, invalid values, descriptions over 255 bytes and missing commits reject the report with 422.
  Return only these strings, with `status` for `state`, so readers cannot distinguish reporters.
  Empty optional strings and absence are equivalent and return as empty strings.

### Storage

New package `internal/status` keeps one contended object `compat/statuses/<repository-id>/<sha>` per reported commit.
The new `margit.v1.CommitStatuses` protobuf holds schema version 1, a fresh 16-byte writer token, repository ID, commit and 1 to 30 rows.
Each row records the authenticated subject and token ID and uses the server request ULID as its ID throughout one POST.
Preserve unknown fields on the object and retained rows.
Refuse invalid, mismatched, unsupported or oversized objects (64 KiB) with 500 before listing or writing.

After Git, allow [60 seconds total and 10 per store request](../spec/05-wal.md#4-time-bounds), including read-back.
Prepend, evict the oldest at capacity and write create-only or matching the version read.
Recheck access, repository ID, subject and token before returning a list and before each write.
Return 201 on known success without another check.
On precondition failure or unknown outcome [read back](../prior-art.md#a-412-does-not-mean-you-lost), retrying transient read failures until the deadline.
Apply the first match, using [Spec 5 §5](../spec/05-wal.md#5-resolving-a-failed-cas) jittered waits capped at two seconds for resends and retries.

| Observation | Action |
|---|---|
| Exact row including ID retained anywhere | Success |
| Version unchanged, including continued absence | Resend identical bytes and condition at most three times |
| New version lacks our ID and retains the former first row, or a competing creation has fewer than 30 rows without our ID | Start up to five retries on the new version with a fresh writer token within the first ten seconds, then 503, contention |
| Unresolved, including possible eviction, exhausted resends or lost access preventing a resend | 503, outcome unknown |

Keep the usual refusal and 500 logs, with fixed messages identifying each failure cause.
Log only repository, token and request IDs alongside the report outcome.
Never fetch links or log credentials, submitted values or raw errors.

## Alternatives

- **Supply the native sequence.** A delayed success could allow a blocked merge.
- **Append to the WAL or host audit log.** Reports would compete with pushes or consume [limited endorsement space](../../internal/signing/endorsement.go#L31-L32).
- **LIST one object per report.** History grows without bound and ULIDs follow pod clocks instead of write order.

## Consequences

- The routes, scope and format are additive under [0003](0003-versioning.md).
  From v0.1.0, with the flag on, N serves both GETs and answers POST with 404 until N+1.
  Enable only once all pods support writes and disable before rollback.
- All contexts share 30 rows, so a duplicate POST can evict another reporter’s only row and its attribution.
  A rejected update can leave an earlier `pending` or `success` visible if the client never retries.
  Restore can rewind the display and a bucket writer can alter it.
- Test the three SDK calls, denied scopes, revocation during writes, limits, corruption, simultaneous first writes with injected 429s, lost replies followed by prepends and eviction, restore and mixed versions preserving unknown fields.
  For identical commit, context and reporter, a delayed success after failure and its duplicate must leave native results unchanged and the merge blocked.
- Narrow the feature and planned-design rows to the three calls, since full Pipelines as Code and Flux support remains unverified.
  Include `compat/` in storage invariants and GC's never-delete rule.
  Update architecture, threat model, deployment, recovery, OpenAPI, Specs 3, 4, 9, 11 and 13 and traceability with implementation.
