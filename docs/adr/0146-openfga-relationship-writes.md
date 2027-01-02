# 0146. Organization changes and revocation in OpenFGA

- Status: proposed
- Date: 2027-01-02
- Feature: [OpenFGA #31](https://github.com/KimNorgaard/margit/issues/31), [organization members and teams #32](https://github.com/KimNorgaard/margit/issues/32) and [reconciliation #1538](https://github.com/KimNorgaard/margit/issues/1538)

## Context

[ADR 0144](0144-organization-access.md) gives OpenFGA authority over relationships.
Two storage pods can each see two owners and remove a different one.
A team addition can also race a departure and restore access when the person rejoins.
The [bucket](../principles.md#one-source-of-truth) must retain a signed record of each attempt without becoming a second authority.

## Decision

### Store and model

Use one dedicated OpenFGA store per storage instance with a durable primary independent of forge PostgreSQL.
Restrict tuple writes to storage.
Require a [transaction limit](https://openfga.dev/docs/getting-started/update-tuples) of at least 100 tuples on every OpenFGA server.
Verify one 100-tuple transaction against each server in a disposable store before enabling writes and after any change to that limit.
Pin the store and immutable model IDs on every pod.
The proposed `internal/authz/openfga` package verifies the model against its shipped definition before use and passes its ID on every operation that accepts one.
Fence traffic and drain old writers before changing stores, models or authorization modes.

- Store one explicit organization role per member, either owner or ordinary member.
  Derive membership from either role.
  Use [account IDs](0077-storage-accounts.md), never [login names](../prior-art.md#a-subject-names-its-issuer).
- Give each team a fresh ULID and an immutable name unique within its organization under [organization name rules](../spec/06-names.md#2-name-rules).
  Bind the team permanently to that organization in OpenFGA.
  In the creation transaction insert a [fixed reservation tuple](https://github.com/KimNorgaard/margit/issues/31#issuecomment-8301464513) keyed by organization ID and team name.
  A fresh team ID alone cannot conflict with an existing name.
  Require an active team for membership, grants and inherited access.
  Retire only an empty team with no grants by removing its active marker.
  Never restore the marker or release the name.
- Store each repository role separately for [accounts and teams](../prior-art.md#who-can-approve).
  Validate the team's organization against the repository owner supplied by storage on each edit.
  Scope repository objects by organization and repository IDs and require the contextual owner on checks.

### One transaction per change

A host administrator selects an active human account as first owner.
Create the owner, a permanent initialization marker and a fresh revision together for the new organization ULID before [claiming its name](0013-orgs-and-repositories.md#use-cases).
A losing or abandoned ULID stays unreachable and is never reused.
Initialize existing organizations by verified ID under a traffic fence before enabling OpenFGA.
A duplicate marker rejects a second initialization.
Never initialize missing state during normal reads or edits.

1. For edits, read the organization revision before reading relationships.
   Require the caller's observed revision and [stable IDs](0141-configuration-reconciliation.md).
   Reject incomplete reads, removal or demotion of the last owner and team additions for nonmembers.
   Suspension blocks access but leaves the role assigned.
1. Change only the requested relationship and its required effects.
   Departure removes the organization role and every team membership while preserving direct grants.
   Cap membership at 97 teams per organization per account.
   The role and two revision tuples bring departure to 100 tuples, including both inserts and deletes.
1. Persist a new [signed host audit](0026-audit-log.md#failure-order) body `RelationshipChangeAttempted` under `audit/<id>`, including initialization.
   Record the actor, acting account if any, token ID, request ID, store and model IDs, organization, prior revision and exact typed changes.
   Stop unless the bucket write is confirmed.
1. In one OpenFGA `Write`, delete the observed revision tuple, insert the audit event ID as the new revision and apply the changes.
   Initialization only inserts tuples.
   Require errors on missing deletes and duplicate inserts.
   Never split the request or reuse a revision.

Acknowledge only after durable commit in OpenFGA and confirmation of the signed attempt in the bucket.
Disable automatic write retries.
After any uncertain reply, read the revision from the primary, including after a retry that reports a conflict.
The event ID confirms commit.
While the original revision remains, retry only the identical transaction within the request deadline.
For initialization, require both marker and revision absent before retrying.
A refusal on retry cannot rule out a delayed first attempt.
A later revision can obscure success.
Report uncertainty if unresolved and reconcile from fresh state without replaying a stale edit.
A matching value proves current state only.

### Revocation and recovery

Use [`HIGHER_CONSISTENCY`](https://openfga.dev/docs/interacting/consistency) against the primary for all reads and checks.
Require read-after-commit across pods and failover without loss of acknowledged writes.
Compare the organization revision before and after a decision or page of results.
If it changed, discard the result and retry once within the same deadline.
Fail closed if that retry cannot establish a consistent result.
Fail closed on missing revisions, model mismatch or service failure.
[Cache no decisions](../prior-art.md#disabling-must-survive-a-new-login).
Every check starting after confirmed removal sees it unless a later edit restores access.

Back up OpenFGA separately.
Before restoring either store, stop traffic and controllers and disable old writers.
Verify identities, ownership and signed audit coverage against independent backups.
If the latest committed state cannot be proved, start with an empty store and explicitly reprovision all relationships.
Retain reservations for active and retired team names from a verified backup.
If the reservation history is incomplete, block team creation in that organization until the operator accounts for all reserved names.
Use audited writes to renew restored revisions before reopening to reject delayed edits.
Never replay audit attempts as commits.

## Alternatives

- A pod lock leaves other pods free to remove the last owner.
- A bucket lease cannot stop a delayed OpenFGA write after expiry.

## Consequences

- For relationships alone, the bucket holds the attempt and OpenFGA holds the committed state.
  Only the additive audit body changes bucket formats.
  Deploy [release N readers](0003-versioning.md#from-v010) everywhere before enabling writes in N+1.
  This additive change supersedes no ADR and leaves built-in deployments unchanged.
- Unrelated edits in one organization can conflict and repeated edits can interrupt reads.
  Test two pods against real OpenFGA with forge PostgreSQL absent and offline.
  Race owner removals, same-name creates and departure at the team limit against additions and rejoining.
  Test both grant removal orders, lost replies, failed audit, model mismatch, outage, restore and immediate cross-pod revocation.
