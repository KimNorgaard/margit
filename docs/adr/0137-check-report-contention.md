# 0137. Distinguish check report contention from a stale result

- Status: proposed
- Date: 2026-12-31
- Feature: [Required status checks #40](https://github.com/KimNorgaard/margit/issues/40), [concurrent reports #1249](https://github.com/KimNorgaard/margit/issues/1249)
- Supersedes only the rule to stop on 409 for exhausted write contention in [0098](0098-required-status-checks.md#order-and-replay) and [0119](0119-check-and-policy-manifest-cap.md#decision)

## Context

A [check report](../architecture.md#check-reports) gets 409 `check_conflict` when a newer run has reported or when unrelated writes won every attempt.
A reporter must stop in both cases.
In two runs of [#1249](https://github.com/KimNorgaard/margit/issues/1249) with 20 Git writers on three pods and one reporter, five and seven reports exhausted their attempts.
Advancing `after` to try again could let an old success replace a newer pending result.

## Decision

On POST `/-/api/v1/repos/{org}/{repo}/review/checks`, `internal/transport/storageapi` gives exhausted contention its own code.

| Outcome | HTTP status and code | Caller |
| --- | --- | --- |
| The last compare-and-swap lost after five retries or at least ten seconds since the first attempt began | 409 `check_busy` | May resend the same report |
| Wrong `after` or same ID with different values | 409 `check_conflict` | Stop |
| Uncertain write outcome, even if the error wraps a conflict | 503 `outcome_unknown` | Follow the existing lost reply rule |

A preparation timeout still returns 503 without a code.
All other answers and the server's attempt limits stay the same.
A recognized 409 proves only that this request recorded nothing.
An earlier copy can still commit or have an unknown outcome.

- `Client.ReportCheck` in `pkg/client` sends once and exposes `client.CodeCheckBusy` only for a valid error with that code and status.
- A reporter may make at most two extra sends per report for `check_busy`, with increasing randomized backoff and within its original deadline.
  It keeps the same service account, repository, marker, ID, `after` and all other report values.
  Only resends prompted by `check_busy` count toward the two.
  Lost replies, 429, 503 and `manifest_too_large` keep their existing rules and never reset this count.
- To retry a recorded `check_busy` across restarts, save the deadline before the first send and charge each contention retry to the saved budget before sending.
  Without that state, make no more contention retries after restart.
  A send without a recorded reply still follows the lost reply rule.
- On a final `check_busy`, stop and report that CI could not confirm the result.
  An unresolved earlier send leaves the outcome unknown.
  A refused `pending` can leave an earlier success current.
  CI starts work only after storage acknowledges `pending`, or fails visibly ([0119](0119-check-and-policy-manifest-cap.md#earlier-success)).
- Each request repeats all [report checks](../spec/05-wal.md#391-attempts-of-a-report).
  Only a successful pending report supplies the sequence for its final result.

## Alternatives

- Retry every conflict.
  A stale result can never win with its original `after`, and older servers use the same code for both cases.
- Raise the server retry limit.
  The server retries immediately and holds the request open.
  A caller can release the connection, wait and decide whether it still needs the report.
- Return 503 without a code.
  A proxy can return that status after a commit, leaving the outcome unknown.

## Consequences

- The Storage API adds a 409 code without breaking existing clients.
  Old Go clients stop on an unknown 409 and leave the outcome unknown.
  New clients stop on an old server's `check_conflict`.
  No stored format changes.
- Update Specs 5 and 13, their traceability rows including API-276, OpenAPI, `docs/architecture.md` and `docs/deployment.md` together.
  Test the codes, malformed replies, mixed versions, lost replies mixed with contention, restart at the retry limit and a newer pending result between sends.
- Keep the baseline in `cmd/margit-store/check_perf_test.go` and document both retry policies in `docs/performance.md`.
  Repeat the mixed workload of #1249 with and without contention retries.
  Measure completed checks, time to completion, Git update p95 and store requests.
  The effect on completion is unknown.
