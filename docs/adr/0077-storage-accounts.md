# 0077. Storage accounts for human sign-ins

- Status: accepted, credential validity during suspension, after reactivation, on issuer mismatch and during account state outages superseded by [0083](0083-account-suspension.md), the read-only browser limit for browser pull request forms superseded by [0090](0090-browser-review-actions.md), the read-only browser limit for browser merge reservations superseded by [0092](0092-browser-merge.md), the read-only browser limit for browser reviewer assignment superseded by [0095](0095-browser-reviewer-assignment.md), the read-only browser limit for the form that edits a description superseded by [0105](0105-pull-request-description.md)
- Date: 2026-12-22
- Feature: [Canonical accounts and external identity bindings #715](https://github.com/KimNorgaard/margit/issues/715)

## Context

The [CLI, storage and forge](0075-browser-sessions.md) use separate OIDC clients.
They can receive different subjects for the same person.
Counting those subjects as independent reviewers would let a person approve their own change.
Storage needs a stable account identifier without depending on the forge database or OpenFGA.

## Decision

### Account and subject

- Storage assigns each human account an immutable, never reused ULID.
  Use the account ID for authorship, reviewer equality and account state.
  A binding associates the exact configured issuer string and verified `sub` with one account.
  Use the configured issuer even when verification accepts another spelling of `iss` ([Spec 9](../spec/09-auth.md)).
- Keep the [issuer-qualified subject](0025-oidc-subject-issuer.md) on tokens, sessions, signed Git history and audit events.
  It identifies the login used.
  New account actions record both the account ID and acting subject.
  Never rewrite signed history or infer an old actor's account from a later binding.
  Refuse an independent review when any account needed to establish independence is unknown.
- Service accounts, workloads, operators and anonymous callers have no human account ID.
  A profile, email, handle, group or token ID cannot establish identity.
  Resolve the account in storage, never from a caller-supplied ID.

### First deployment

- Account support is opt-in.
  Start with one issuer and require an operator-confirmed common subject namespace for every enabled OIDC client.
  Record the confirmed issuer and complete set of client IDs in the directory.
  Verify audience and issuer before lookup.
  If the provider assigns different subjects across clients, leave account support disabled until explicit bindings are available.
  A token alone cannot prove that two different subjects denote the same person.
- Use the same resolver for storage login, CLI exchange and forge sign-in.
  An existing binding returns its account.
  Only [provisioning policy](https://github.com/KimNorgaard/margit/issues/716) may authorize creation.
  With accounts enabled, denied provisioning, a full directory for a new binding or a failed lookup refuses sign-in without issuing an unbound token or session.
  A full directory still admits bound users.
  In the first release each account has one permanent binding.
  A mismatch in issuer or client set blocks human sign-in and account resolution until the operator reconciles the configuration.
  Keep service-account Git access running.
  Migration and audited linking need separate decisions.
- Account lookup grants no scopes.
  Preserve token and subject revocations, including legacy cutoffs under ADR 0025.
  Existing credentials retain their current scope and expiry.
  An unbound credential cannot create an account or perform an account-dependent action.
  Keep [suspension](https://github.com/KimNorgaard/margit/issues/717) distinct from a revocation cutoff.

### Persistence

- A new storage package `internal/accounts` owns the directory in the bucket.
  Publish an account and its binding in one conditional write to `auth/accounts`.
  Treat the directory as a contended object.
  Initialize it explicitly before enabling the feature and never delete it.
  Read it by key and reject missing, unverified, unsupported or ambiguous state.
  Never recreate it on login.
- Two pods that race to provision the same pair return the winning ID.
  On conflict or lost reply, reread and verify the binding before reporting success.
  If the result remains unknown, refuse the login.
  Never issue a credential on the strength of an uncommitted account.
- The [caller API](https://github.com/KimNorgaard/margit/issues/718) exposes the resolved ID to authorized clients.
  Browser sessions stay read-only.
  Account-dependent operations fail closed when resolution is unavailable.

## Alternatives

- A subject as the account ID ties attribution to a single provider.
- Linking by email can transfer access when an address is reassigned.
- A forge-owned directory makes Git authentication depend on a second deployment.

## Consequences

- The new bucket key is additive.
  Existing deployments need no change until they opt in.
  A single directory serializes provisioning and needs a size bound.
  Before implementation, specify its authenticated format, size limit, initialization, recovery, audit protocol and mixed-version rollout in a storage ADR.
  Update the architecture and Specs 1, 3, 4 and 9 with the implementation.
- Back up bindings with account state.
  A restore that loses bindings can assign a second ID to an existing reviewer.
  A valid older copy alone cannot reveal rollback.
  Restore with provisioning disabled on every pod.
  Require reconciliation against an independently retained binding history before resuming.
  If that history is incomplete, keep provisioning disabled.
- Test concurrent first login across all clients, lost replies, issuer replacement, unsupported pairwise configurations, duplicate bindings and missing state.
  Replay old audit records and test legacy revocations, renamed profiles and service tokens.
