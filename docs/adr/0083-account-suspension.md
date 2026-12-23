# 0083. Suspend and reactivate human accounts

- Status: proposed
- Date: 2026-12-23
- Feature: [Suspend accounts and revoke access across sign-in methods #717](https://github.com/KimNorgaard/margit/issues/717)
- Supersedes: in [0079](0079-storage-account-directory.md), directory version 1, its binding limit and the uncached read for token checks. In [0077](0077-storage-accounts.md), the rule that existing credentials keep their scope and expiry, for suspended accounts and while account state is unavailable

## Context

A [subject revocation](0022-access-tokens.md) is a cutoff, and a later login gets a [new token](../prior-art.md#disabling-must-survive-a-new-login).
Suspension must hold across logins, pods and every identity of an account.
Pods verify tokens and [browser sessions](0075-browser-sessions.md) without reading the account directory.
The rollout must account for directories initialized before suspension is available.

## Decision

### State

- Store suspension in `auth/accounts`, which already has signatures, CAS and an archived history.
  Directory version 2 adds `AccountState` records sorted by account ID, at most one per account.
  Each holds the account ID, `suspended`, `not_before` and the audit event ID of its last change.
  No record means active.
- Add the mutations `SUSPEND` and `REACTIVATE`.
  Each changes one record and preserves every binding and all other records.
  Never remove a record or move `not_before` back.
- Count 68 bytes, the largest encoded record, for every binding within the 7 MiB binding limit.
  A full directory can then still suspend any account, but it holds fewer accounts.

### Administration

- Add `POST /-/api/v1/accounts/suspend` and `POST /-/api/v1/accounts/reactivate`, both requiring `host:admin`, with `pkg/client` methods and `margit admin account` commands.
  Select the account by an exact issuer-qualified subject.
  On every attempt, recheck the acting human administrator against the exact directory generation used for the CAS, including suspension and the credential cutoff.
  The ten-second cache cannot authorize these changes.
  Reject self-reactivation.
  An unbound subject returns 404 and must first be [provisioned](https://github.com/KimNorgaard/margit/issues/716).
- Suspending a suspended account writes nothing and returns the existing event ID.
  Reactivation must name the event ID of the suspension it lifts and returns 409 if that is no longer the current state.
  Include the confirmed current state and its event ID in that 409 so the administrator can settle a lost reply.
  A delayed or retried reactivation therefore cannot undo a newer suspension.
- Reactivation sets `not_before` to the later of its stored value and one minute from now, rounded up to a second, because clocks can differ by a minute.
- Follow the ADR 0079 write protocol.
  The signed intent names the administrator, token ID, account and mutation.
  The archived generation with that event ID proves the outcome.
  Report success only after its export is confirmed, and otherwise report the outcome as unknown.

### Enforcement

- With accounts enabled, `token.Authenticator` and the session exchange check human credentials after the existing revocation checks.
  Resolve the subject to its account, then check that account's state.
  Refuse a suspended account, or a token or session issued before `not_before`.
- Each pod shares one verified copy of the directory for these checks.
  Never use it more than 10 seconds after its read began, on either the monotonic or the wall clock.
- Sign-in creates the credential, then reads the directory uncached before returning it.
  Refuse if the account is suspended, or if the credential's issue time or the ID token's `iat` is before `not_before`.
- An unbound token from the configured issuer stays valid until it expires.
  Refuse a human token from another issuer.
  Service accounts and anonymous reads never consult the directory.

| Case | Result |
|---|---|
| Existing CLI token, browser read token or session exchange | Refused within 10 seconds of confirmed suspension on every pod |
| Sign-in whose final read starts after the suspension commits | Refused at once |
| Sign-in whose final read came first | Its credential is refused within the 10 seconds and stays refused after reactivation |
| Suspended human credential | 401 on Git HTTP, Storage API and session exchange, as for a revoked credential |
| Credential issued before `not_before` | 401, so the client signs in again |
| State missing, invalid, unconfirmed or too old | 500, or 503 on the session routes |

A request authenticated before the bound can finish, including a push.
A valid forge credential with a suspended user session gets 401.
Keep 403 for an invalid forge credential on session routes.
Refuse suspended sign-ins before returning any token or cookie.
Logout works while suspended.

### Restore

- When a pod loads a generation, it also checks the archive for the next one.
  If that exists, reread the live directory once and refuse if it has not advanced.
  Refuse any generation below the highest the pod has used in the epoch.
- `account recover` carries over every state record.
  Restart all pods after any bucket restore, because an idle pod can hold the restored generation without repeating the check.
  Review suspension intents without a matching generation before reopening.
- Restoring both buckets to the same older point can still lose a suspension, which only the independently retained history reveals.

## Alternatives

- Entries in `auth/revocations` are unsigned, have no archived history and are pruned after 367 days.
  Old pods would ignore a new field, and a new schema version would make them refuse service accounts too.
- A separate suspension object needs its own signing, archive and recovery.
- An account ID or epoch in the token changes the credential format and still needs a state lookup.

## Consequences

- Human Git access now depends on the directory, and on the archive whenever a generation changes.
- An archive outage before the live write prevents the change.
  After a write attempt the outcome can be unknown, and an unconfirmed generation can block all human access.
  Disable the subject at the identity provider and revoke its credentials where possible.
  Restore archive access, confirm the live generation and compare the event ID with the signed history before retrying.
- Suspension does not revoke service-account tokens the person issued or knows, so an administrator must find and revoke them separately.
- Authorship, bindings and signed history stay unchanged.
- Reject version 1 during normal operation.
  Before cutover, check that every version 1 binding fits with the new reservation.
  If the directory is too large, stay on the old version and defer suspension until a larger format is available.
  Repeat the size check under the write fence and never drop bindings.
  If a version 1 directory exists, stop writers and use the fenced recovery procedure in ADR 0079 to begin a version 2 epoch.
  Verify the old history, preserve every binding and start with no suspension records.
  Do not enable suspension until that recovery path is available.
  Upgrade every pod before enabling accounts, because older pods ignore suspension.
  Before rollback, fence sign-ins and disable every still-suspended subject at its identity provider.
  Carry forward revocation cutoffs for every affected subject, including reactivated accounts and all linked identities.
  If the older release cannot enforce those cutoffs for every token and session, keep traffic fenced until all affected credentials expire.
- Update the architecture, threat model, runbook, OpenAPI and Specs 3, 4, 9, 11 and 13.
- Test the bound with two pods and a warm cache for each credential type.
  Pause a sign-in at each step across suspension and reactivation, and race both mutations with lost replies.
  Test two subjects resolving to one account, a failed lookup, a full directory, a stale restore and old credentials after reactivation.
