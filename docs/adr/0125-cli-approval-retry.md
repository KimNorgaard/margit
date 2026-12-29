# 0125. Retrying an approval from the CLI

- Status: accepted
- Date: 2026-12-29
- Feature: [CLI: status, approve #44](https://github.com/KimNorgaard/margit/issues/44)
- Supersedes for `margit approve` only: the limit on CLI validation and the request ID in errors in [0040](0040-cli-commands-and-client.md), and the [60-second response header timeout](0041-cli-login-and-git-credentials.md#output-and-timeouts-for-every-command) for the approval POST

## Context

An [approval](0086-approval-attestations.md#approval) names the reviewed comparison.
The [CLI](../architecture.md#cli) can crash between commit and receipt.
[ADR 0087](0087-review-storage.md#operations) and [Spec 13 §4.6](../spec/13-storage-api.md#46-approvals-and-withdrawals) require saving the operation ID and request values before sending.
A retry can be the first send that reaches storage.

## Decision

`cmd/margit` adds `margit approve <org>/<repo> <pull-request-id> <version-id>`.
It calls only storage ([ADR 0124](0124-cli-forge-destination.md)).
The reviewer supplies these values explicitly.

| Input | Source |
|---|---|
| Repository ID | `repository_id` of the [reviewed pull request](../spec/14-forge-api.md#63-the-pull-request-body) |
| Review marker | The marker saved at review, or if absent, `margit status <org>/<repo> <source-oid> --json` |
| Full refs in standard base64, tip OIDs and merge base | [Headers of the reviewed diff](../spec/14-forge-api.md#65-diff), never current branch tips |
| Latest withdrawal sequence | Explicit zero for none, otherwise the withdrawal receipt's `seq`. If unknown, the reviewer can withdraw again through Spec 13 §4.6 or use [browser approval](0091-browser-approval.md) instead |

1. Select storage and its token under [ADR 0041](0041-cli-login-and-git-credentials.md#hosts-and-tokens).
   Generate a fresh operation ULID.
   Validate all inputs, IDs and the token before saving.
   Require a human account from `VerifiedCaller` with the token used for the POST.
1. Show all inputs, normalized origin, account ID and subject on stderr.
   Quote refs and subject as ASCII without losing bytes.
   Require the reviewer to type a fresh random code, even with `--json`.
1. Save immutable JSON in `os.UserConfigDir()/margit/approvals/` (0700).
   It holds the origin, repository path, account ID, subject, pull request and version IDs and exact approval body, without credentials.
   Lock a temporary file (0600), write and sync it, then publish it atomically as `<operation-id>.json` without replacement.
   Sync the directory and any new parent entries.
   Print the retry command on stderr.
   Stop on any error.
1. Send one POST with `Client.ApproveVersion` in `pkg/client`, using `singleSend`.
   Allow four minutes for response headers.
   Storage has [three 60-second limits](../spec/05-wal.md#4-time-bounds) and can [start a retry within ten seconds](../spec/05-wal.md#352-attempts).

`margit approve --retry <operation-id>` takes a ULID and no request overrides.
Both commands lock the open file (read-write, exclusive, nonblocking) through output and cleanup.
Before reading, sending or removing, verify that the path still names the locked file.
Reject unsafe permissions, symlinked records, unknown or duplicate fields and a mismatched operation ID.

On retry, select the host independently and require an exact match before contacting it.
Repeat validation and the caller check, requiring the same [account and subject](0100-review-request-digest.md#retries).
Show the saved values, require a fresh code, sync again and send the unchanged request once.

- Only a matching receipt means success, even if the approval no longer counts.
  Show its sequence, or the full receipt with `--json`.
  Omit request IDs from errors because a proxy can echo private values there.
- Remove the file after successful output or a first send's 409 with `decision_refused`, `operation_reused`, `decision_conflict` or `manifest_too_large`.
  Report cleanup failures separately.
- Keep an uncertain request and report its outcome as unknown even after a [refused retry](0106-approval-manifest-cap.md#refusal-and-retries).
  Deleting the file abandons recovery and cancels nothing.
  A new approval with the current withdrawal sequence leaves the earlier outcome unknown.

## Alternatives

- A file in the working directory can expose the reviewer's subject in a commit.
- Automatic retries can add four minutes of waiting per send.

## Consequences

- The new command and private format leave existing commands, APIs and bucket formats unchanged.
- On acceptance, mark the exceptions above in the status lines of ADRs 0040 and 0041.
- Implementation updates the architecture, planned design, threat model and [API-167, API-168 and API-170](../traceability/13-storage-api.md) for approvals.
- Test crashes around the POST, delayed and lost replies, a later refusal or receipt, competing retries, removal before locking, changed login or host, damaged files, failed sync, invalid inputs and stale codes.
