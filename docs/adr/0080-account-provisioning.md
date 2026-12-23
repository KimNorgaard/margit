# 0080. Provision human accounts at sign-in or by operator request

- Status: proposed
- Date: 2026-12-22
- Feature: [Automatic and restricted account provisioning #716](https://github.com/KimNorgaard/margit/issues/716)

## Context

[Storage accounts](0077-storage-accounts.md) give the same person one ID across three OIDC clients.
A valid login establishes an external identity.
An installation may still require an operator to admit each person before they can use it.
A binding is permanent, so a mistake in the subject can give a different person the account.

## Decision

- With accounts enabled, default to restricted provisioning.
  Allow automatic provisioning only by explicit storage configuration.
  Reject unknown modes at startup.
  Keep the mode identical on every pod.
  Drain sign-ins and stop old writers before changing mode so a stale pod cannot bind a subject after a switch to restricted.
- After OIDC verification, storage login, CLI exchange and forge sign-in use one resolver in `internal/accounts`.
  Look up the exact configured issuer and verified subject in the [directory](0079-storage-account-directory.md).
  Return the existing account in either mode, even at capacity.
  Refuse an unbound subject in restricted mode before issuing a token or session.
  In automatic mode propose a fresh account ULID for that subject.
  Existing tokens, session refreshes and caller lookups never provision.
- Before recovery, fence normal writers including operator commands and set provisioning to disabled on every pod.
  In this mode both sign-in and operator requests refuse new bindings.
  Keep the fence until the independent history is reconciled under ADR 0079.
  If that proof is missing, never resume provisioning.
- In restricted or automatic mode, a storage operator can pre-provision through `margit-store account add` with the exact configured issuer and an externally verified subject.
  Require the operator to check the subject in the provider's shared namespace.
  Reject a different issuer.
  Generate the ID in storage and return the existing ID on repeat.
  Never accept an account ID, username or email as a lookup substitute.
  A binding grants no permissions and cannot lift a suspension.
- Both paths use the same audited conditional insert under ADR 0079.
  Record the verified login subject and request ID for automatic provisioning or `operator` for pre-provisioning.
  The winning binding's event ID identifies the successful intent.
  Return only the ID from the verified, archive-confirmed directory, including after a race or lost reply.
  On uncertainty [fail closed](../principles.md#fail-closed).

## Alternatives

An allowlist on each pod would create a second source of admission decisions and require a rollout to admit one person.
Pre-provisioning writes the permanent binding directly.

## Consequences

The opt-in mode setting and operator command are additive.
No persistent format changes and upgrades leave account support off.
Once enabled, a policy refusal returns 403 at storage login, CLI exchange and forge session creation.
An unavailable directory or uncertain write returns 500 at storage login and CLI exchange, and 503 at session creation.
The forge shows a refusal or temporary failure without creating a session.
Document these responses in Specs 9 and 13 and the operator procedure in the runbook.
Changing the mode leaves existing bindings intact.
Suspension is a [separate decision](https://github.com/KimNorgaard/margit/issues/717).
Test both modes on all three paths, concurrent operator and login attempts, missing audit or archive evidence, and a full directory.
