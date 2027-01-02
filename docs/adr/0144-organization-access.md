# 0144. Organization membership and repository access

- Status: accepted, the list of host actions only for `ReadMemberships` superseded by [0148](0148-inspecting-organization-access.md)
- Date: 2027-01-01
- Feature: [OpenFGA #31](https://github.com/KimNorgaard/margit/issues/31) and [organization members and teams #32](https://github.com/KimNorgaard/margit/issues/32)
- Used by: [access explanations #1525](https://github.com/KimNorgaard/margit/issues/1525) and [reconciliation #1538](https://github.com/KimNorgaard/margit/issues/1538)

## Context

[Storage](../concepts/storage.md#names-organizations-and-repository-ids) resolves repository names to permanent IDs.
The built-in authorizer checks visibility and credential scopes.
A person may have direct read access and write access through a team.
Removing either grant must preserve the other.

## Decision

Keep the built-in authorizer as the default.
With OpenFGA enabled, storage checks access through `authz.Authorizer` and manages relationships through a [separate interface](../principles.md#abstractions-at-known-seams).
Only the proposed `internal/authz/openfga` package handles tuples and models.
Neither the forge nor its database decides access.

### Relationships

- Storage owns account, organization and repository IDs, repository ownership and visibility.
  Supply the owning organization as a contextual tuple on each repository check.
  Match human grants only against the caller's [checked account ID](0088-checked-account.md).
  Never infer it from a [login](../prior-art.md#a-subject-names-its-issuer), handle or group.
  Keep [accounts, teams and services distinct](../prior-art.md#who-can-approve).
- OpenFGA owns organization roles, team memberships and repository grants.
  Each organization has at least one owner.
  Owners count as members.
  Demotion to member preserves membership.
- Teams are flat and have permanent IDs and one immutable organization each.
  Team membership belongs to one uninterrupted period of organization membership.
  Departure ends all team memberships, even under concurrent edits.
  Rejoining starts with none.
- Grant repository roles to human accounts or to teams of the owning organization.
  Direct grants can name nonmembers and survive departure until revoked.
  Combine direct grants with grants from all current teams.

### Authority

- Keep [Spec 9 §8.3](../spec/09-auth.md#83-built-in-authorizer) for public reads, service accounts and host actions.
  Host actions are `HostAdmin`, `ReadSelf`, `ManageSSHKeys` and [`WriteSelf`](0104-ssh-commit-signatures.md#routes).
  Losing repository grants leaves personal signer key management available to humans with a repository write or admin scope.
  Only service accounts can receive `Check` or `ReportStatus`.
  Deny unknown actions.
- Human repository creation requires organization ownership and `<org>/*:admin`.
  Neither ownership nor `host:admin` grants repository access.
  Beyond public reads, human repository actions require both a matching scope and a current grant.
  Reader permits `Read`, writer adds `Write`, and admin adds repository `Admin`.
  Branch rules and approval requirements still apply.
- Only operators with `HostAdmin` may change roles, teams, memberships and grants through the Storage API.
  [Reconcile](0141-configuration-reconciliation.md) explicit grants independently by instance, owner, resource, typed subject and role.
  Never write back inherited access.
- Self-service reads require explicit permission and show only the caller's memberships and sources.
  Explaining one account's direct and inherited grants requires `Admin` on that repository.
  Hide rosters, credential scopes and account state.
  Give [the same result](0084-reviewer-search-and-assignment.md#assignment) for unknown, suspended and ungranted accounts.
  An unavailable decision never means an empty result.

Apply these rules to Git, admission, Storage API routes and each listed repository.
Fail closed without fallback or [cached decisions](../prior-art.md#disabling-must-survive-a-new-login).
Every check starting after confirmed revocation must see the removal on every pod.
Operations past their final check may finish.

## Alternatives

- Encoding grants in tokens preserves revoked access until expiry.
- Copying memberships into forge PostgreSQL creates a second authority.

## Consequences

This decision alone changes no contract or format and supersedes no ADR.
Enabling OpenFGA narrows human access and requires provisioned grants and a coordinated rollout.
Implementation waits for accepted follow-up ADRs covering the following decisions and identifying any contracts they supersede.

- Serialize owner, membership and team changes across writers, including initial ownership, last-owner protection and team identity and naming.
  Specify model pinning, durable acknowledgement, [signed audit before mutation](0026-audit-log.md#failure-order), lost replies, recovery and cross-pod revocation.
  Decide which [bucket records](../principles.md#one-source-of-truth) and format changes these guarantees require.
- Specify how [`authz.Authorizer.Check` and `admission.Admitter.Admit`](0020-authn-authz-admission.md) receive checked account and resource IDs for pushes and merges.
  Today `authz.Resource` lacks IDs, `margit.v1.AdmissionRequest` lacks account and organization IDs, and [disjoint push retries](0043-disjoint-cas-retry.md#what-the-recheck-covers) skip admission.
  Define the final check and retry behavior without resolving the caller again.
- Specify management and inspection permissions, browser proof and any API or transport changes.
  Define organization lookup for repository creation, which the [route wrapper](0033-storage-api-foundation.md#routes-and-authorization) skips today.
  Keep missing and unauthorized names [indistinguishable](0021-visibility-and-builtin-authorizer.md#smart-http) even during outages.
  Distinguish lookup failures from denials under [Spec 13 §§6.1–6.2](../spec/13-storage-api.md#61-listing).
  Only the host list uses `incomplete` for unreadable claims or state.
  Authorization errors fail either list.
  Bound remote checks and test [500 names against the forge's ten-second timeout](0118-repository-list.md#front-page).

Test real OpenFGA with forge PostgreSQL both unconfigured and offline.
Cover private access, unrelated members, foreign teams, narrow scopes, both removal orders, rejoining, concurrent edits, revocation across pods, lost replies and outages.
