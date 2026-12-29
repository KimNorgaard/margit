# 0128. Pull request writes and retries in the CLI

- Status: accepted
- Date: 2026-12-29
- Feature: [CLI: pr #52](https://github.com/KimNorgaard/margit/issues/52)
- Supersedes only for these commands:
    - Generated JSON types and the use of server messages and request IDs in errors in [0040](0040-cli-commands-and-client.md#output-and-exit-codes).
    - The 60-second response header timeout for forge requests in [0041](0041-cli-login-and-git-credentials.md#output-and-timeouts-for-every-command).

## Context

The [CLI](../architecture.md#cli) can lose a reply or lose access after the forge commits.
A retry can also be the first send to reach the forge.
[ADR 0127](0127-cli-write-destinations.md#required-follow-up) leaves commands and recovery open.

## Decision

`cmd/margit` adds `margit pr <command> <org>/<repo> <pull-request-id>`, omitting the ID for `open`.
In `pkg/client`, `Forge` sends the [Spec 14 §6](../spec/14-forge-api.md#6-pull-requests) POSTs and a DELETE for `unassign`.
Give DELETE a body of `{}` so `singleSend` prevents transport retries there too.

| Command and remaining inputs | Success | Refusals specific to the command |
|---|---|---|
| `open --title T --source-ref S --target-ref TGT [--description-file F]` | 201, open pull request with those refs and title | Registration 409, comparison 422 |
| `refresh <version-id>` | 201, open pull request with a new version | As for open, plus state or version 409 |
| `comment <version-id> --body-file F [--parent-id ID]` | 201, comment with the exact text and parent if given | 404 can mean an unknown parent or version |
| `close <version-id>` | 200, closed at that version | State or version 409 |
| `edit` | 200, description revision higher than the one sent | 403 for another opener, 409 for a changed description |
| `assign <handle>` | 201 for new or 200 for existing, with that handle | State 409 or 422 for an unavailable reviewer |
| `unassign <handle>` | 204, empty | State 409 or 404 for no assignment |
| `merge <version-id>` | 200, merged at that version | [§6.23](../spec/14-forge-api.md#623-merging), including 422 for an unregistered version or oversized binding |

Match the whole response to the route, saved inputs and IDs with [0126's](0126-cli-pull-request-reads.md#decision) field and format checks and 256 KiB limit.
Pull request replies omit comparisons and repeat the original version with [current description fields](0105-pull-request-description.md#fields) and, for edits, current state.
Print the resulting pull request and version IDs, comment ID or assignment action and handle.
`--json` writes the validated response from hand-written types, or `null` for 204.
Quote untrusted text as ASCII in human output and use local errors without raw messages, request IDs or credentials.

1. Follow [0127](0127-cli-write-destinations.md#destinations) on every attempt, including early origin checks and checked intent.
   For edits, then fetch the matching pull request and show the current description and revision.
   Only then ask for the replacement file for a new edit and use that revision.
1. Validate paths, fields and the 16 KiB encoded body limit.
   Show both origins and exact inputs on stderr and require [0125's fresh code](0125-cli-approval-retry.md#decision), even with `--json`.
1. Save as `pending` and print `margit pr retry <key> --host <storage-origin>` on stderr with the saved origin shell-quoted.
   Send once with `singleSend` only if both the confirmation prompt and retry command printed successfully.
   Allow two minutes for forge headers because a request can take 90 seconds plus ten to record a refusal.
   Limit each storage and forge request including the body to three minutes.

### Saved requests

Use a fresh ULID as the idempotency key in `os.UserConfigDir()/margit/pr-writes/<key>.json`.
Save format version 1, key, command, both normalized origins, account and repository IDs, org, repo, path arguments, exact JSON body, intent and state without credentials.
Only the `stopped` state contains a local reason and a flag for an unknown earlier outcome, both required.
Validate the key before file access and derive the route from validated arguments.
Reject records over 64 KiB, mismatched keys, invalid states or values and missing, duplicate or unknown fields.

Take an exclusive nonblocking directory lock after confirmation and before saving a new request, or before lookup on retry.
Hold it through output and cleanup.
Use [0125's](0125-cli-approval-retry.md#decision) permissions, symlink checks, file and directory sync and publication without replacement.
Check file and directory identities and owners before reading, sending, replacing or deleting.
Only state and a reconfirmed intent may change.
Sync and close a 0600 temporary file alongside the record, rename over it and sync the directory.
Never send after a failed check or sync.

### Outcomes

`retry <key>` takes no request overrides but accepts `--host` to select storage independently.
Both the selected storage origin and `MARGIT_FORGE_HOST` must match the saved pair after normalization.
Treat `pending` as possibly sent, repeat the checks and confirmation, sync again and send the saved request, key and intent.
On validated success keep `pending` for replay until output succeeds, then remove the record.
For [§5](../spec/14-forge-api.md#5-idempotency), recognize refusals only by route, status and exact forge message.

- A stale intent 409 stops a first send and [always stops edits](0105-pull-request-description.md#editing), which require a fresh read and a new key.
  Otherwise save `stale` and report the earlier outcome unknown.
  Only then may a retry replace intent.
  Follow [0099](0099-forge-writes-after-restore.md#outstanding-requests) in [0127's order](0127-cli-write-destinations.md#confirmation-order), warn of duplicates and confirm again before saving the new intent and `pending` together under the same key.
- Three 409s settle the key even on retry.
  Report a [cancelled merge](../spec/14-forge-api.md#623-merging), a [registration that storage refused and no other send can commit](../spec/14-forge-api.md#52-registering-in-storage), or a refresh superseded before publication by a close, merge or another refresh.
  These answers cannot rule out effects lost in a restore.
- Stop on any recognized non-stale merge 409 and require fresh confirmation and a new key for another merge.
  A merge awaiting a receipt gives 503 and stays pending.
- Keep pending on 409 for a merge blocking another command or a [registration](../spec/14-forge-api.md#52-registering-in-storage) needing the original login.
  Stop on remaining known 409s, including key reuse, and on the opener 403 and assignment and merge 422s above.
- Otherwise keep pending and report unknown, including lost or malformed replies, comparison 422, lost access, other 403s, 401, 404, 429 and 503.
  An earlier attempt can still commit and a final access check can withhold a committed answer.

Before reporting a terminal refusal, durably save `stopped`.
A retry of `stopped` repeats the report without sending.
Remove after successful reporting for a first send or a refusal that settles the key.
Other retry failures, including failed checks before sending, leave the earlier outcome unknown.
Report cleanup failures separately.
Deleting a record abandons recovery and cancels nothing.

## Alternatives

- Locking the record alone leaves its replacement unlocked.
- Reading the current pull request cannot say which merge succeeded.

## Consequences

- The new commands and private format change no server behavior and break no existing contract.
  The lock allows one such command at a time.
- On acceptance mark the exceptions in 0040 and 0041.
- Implementation adds a table of recognized routes, statuses and exact messages to Spec 14 and tests it against the existing handlers.
  Update the architecture, planned design, threat model, deployment, recovery, [D10](../review-workflow.md#deferred) and [traceability](../traceability/14-forge-api.md).
- Test [0127's cases](0127-cli-write-destinations.md#consequences), every row, unsafe records, competing retries and failed sync or output.
  Crash before and after publication, replacement, send and output, then verify the key, intent and allowed transitions.
