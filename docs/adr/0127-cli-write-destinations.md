# 0127. Hosts and identity for CLI writes to the forge

- Status: proposed
- Date: 2026-12-29
- Feature: [CLI: pr #52](https://github.com/KimNorgaard/margit/issues/52) and [Forge API #50](https://github.com/KimNorgaard/margit/issues/50)
- Supersedes only for CLI writes that need `Margit-Write-Intent`:
    - Host selection for the forge, loopback HTTP and the limit on CLI validation in [0040](0040-cli-commands-and-client.md).
    - Host and token selection for the forge and loopback HTTP in [0041](0041-cli-login-and-git-credentials.md#hosts-and-tokens).
    - The route limit on `Forge` and the allowance for loopback HTTP to storage in [0124](0124-cli-forge-destination.md).

## Context

[ADR 0124](0124-cli-forge-destination.md#commands-that-need-both-hosts) leaves open how the [CLI](../architecture.md#cli) contacts both services.
[ADR 0099](0099-forge-writes-after-restore.md#client) requires saving the account and repository IDs from storage.
The forge issues an opaque intent for IDs it resolves with a separate token.
A mismatch could repeat a write after restore under IDs where its key is unknown.

## Decision

### Destinations

`cmd/margit` uses separate types in `pkg/client`.

- Storage uses `Client` under [0041](0041-cli-login-and-git-credentials.md#hosts-and-tokens).
  Choose `--host`, then `MARGIT_HOST`, then the sole stored host.
  Keep login and refresh, with `MARGIT_TOKEN` overriding only its `MARGIT_HOST`.
- The forge uses `Forge` with only `MARGIT_FORGE_HOST` and the opaque `MARGIT_FORGE_TOKEN` under [0124](0124-cli-forge-destination.md#host-and-token).

Send each token [only to its own origin](../prior-art.md#a-token-goes-only-to-its-own-host), without discovery or redirects.
Before any request, credential helper or refresh, validate both origins and the forge token and require HTTPS even on loopback.
Exit 2 at this check if the normalized origins are equal.
On retry or reconfirmation, also compare both normalized origins with the saved pair before any request, helper or refresh.
Stop on any difference.
Keep both origins fixed throughout the attempt.

### Checked intent

1. Call `Client.VerifiedCaller` and `Client.GetRepo` ([Spec 13 §§4.1 and 6](../spec/13-storage-api.md#41-caller-identity)).
   Require a human account, the requested repository path and valid ULIDs.
1. A new `Forge.CheckedWriteIntent` calls `GET /-/forge/v1/repos/{org}/{repo}/write-intent/checked` with those ULIDs in `Margit-Expected-Account-ID` and `Margit-Expected-Repository-ID`.
1. In `internal/forge/pulls`, run the [existing GET's](../spec/14-forge-api.md#51-the-intent-value) authentication and `writer` checks first.
   The headers test equality only.
   Missing, repeated or malformed headers give 400 and either mismatch gives 409 with `write identity mismatch`.
1. On a match, return 200 and `{"checked_intent":"<value>"}` using `WriteIntent` with the IDs from `writer` and the existing CSRF key.
   Require a valid checked response without fallback to other routes or credentials.

### Confirmation order

Wait for the checked intent first.
For a [description edit](0105-pull-request-description.md#editing), then read and show the current description and revision before the person edits or confirms.
A restore can put different text under the same revision.
Show both trusted origins and the exact request inputs, using the saved inputs on retry.
The person must check both origins because restored copies can have identical IDs.
Require fresh interactive confirmation for every send, as for [approvals](0125-cli-approval-retry.md#context).
A retry can be the first send that reaches the forge.

Before the first send, durably save both normalized origins and IDs with the request, key and intent, without credentials.
On retry or reconfirmation, repeat both services' checks against the saved origins and IDs.
Stop on missing or changed bindings.
Discard the intent returned by a retry check and keep the saved intent.
Only [0099's stale intent procedure](0099-forge-writes-after-restore.md#outstanding-requests) permits a replacement after fresh checks and confirmation.
Never retry an edit after a stale intent.
Start a new edit with a fresh checked intent, a fresh read and a new key.

## Alternatives

- Require identical tokens.
  Different deployments can resolve them to different IDs.
- Return the account ID with the intent.
  [Spec 14 §6.3](../spec/14-forge-api.md#63-the-pull-request-body) forbids account IDs in forge responses.
- Add headers to the existing GET.
  Older servers ignore them and return unchecked intents.

## Consequences

- Existing clients, routes and formats stay compatible.
  Upgrade all forge pods first.
  Pods predating 0099 ignore the intent header and pods missing the checked GET answer it with 404.
- Users must trust both origins.
  A wrong forge gets its token and the expected IDs.
  Keep tokens, intent and IDs out of logs, including proxy logs.
- On acceptance, mark the exceptions in the status lines of 0040, 0041 and 0124.
- Implementation updates Spec 14 and [traceability](../traceability/14-forge-api.md), architecture, planned design, threat model, deployment, recovery and [D10](../review-workflow.md#deferred).
- Test separate TLS servers, token isolation, refresh, changed origins before helper use, access failures, invalid IDs, old replies and safe logs.
  Equal normalized HTTPS origins must give exit 2 without a request, credential helper or refresh.
  Test tokens for different accounts, then the same account with different repository IDs.
  Both checked GETs must return 409 without a confirmation prompt or write.
  Delay the checked GET across a restore and verify the edit reads the new text before confirmation.
  Test changed IDs and preservation of the saved intent on retry.

### Required follow-up

Before implementing any such write, accept a separate ADR for commands, output, timeouts and shared retry rules.
Those rules must preserve confirmation for every send.

- Specify any exceptions to 0040 and 0041 for output and timeouts.
  Account for the forge's 90-second request limit and up to 10 more seconds to record a refusal.
- Define success and refusal contracts under [Spec 14 §5](../spec/14-forge-api.md#5-idempotency), including unresolved outcomes after lost replies or lost access.
  A replay of any POST returning a pull request includes the [current description fields](0105-pull-request-description.md#fields) and an edit replay also returns current state.
- Define the private record format, locking, crash tests and retry state transitions under 0099, 0105 and [Spec 14 §6.23](../spec/14-forge-api.md#623-merging).
