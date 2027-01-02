# 0148. Inspect organization membership and repository access

- Status: proposed
- Date: 2027-01-02
- Feature: [Memberships and effective access #1525](https://github.com/KimNorgaard/margit/issues/1525), [OpenFGA #31](https://github.com/KimNorgaard/margit/issues/31), [organization members and teams #32](https://github.com/KimNorgaard/margit/issues/32) and [reconciliation #1538](https://github.com/KimNorgaard/margit/issues/1538)

## Context

Under [0144](0144-organization-access.md#authority), removing a direct reader grant can leave a team writer grant intact.
[Storage](../concepts/architecture.md#why-storage-and-the-forge-are-split) must explain both sources without exposing a roster.
A [browser session](0090-browser-review-actions.md#session-routes) records writers and administrators alike.
The [route wrapper](0033-storage-api-foundation.md#routes-and-authorization) skips organization lookup and cannot check ownership by ID.

## Decision

### Management and inspection

Register the new [Storage API routes](../prior-art.md#every-route-goes-through-one-check) in `internal/transport/storageapi` under `/-/api/v1` and call them through `pkg/client`.
With OpenFGA off, leave all new storage routes unregistered (404), including the private session route.
Hide both views when the membership route is absent.

Require host `HostAdmin` before any management lookup, including for controllers.
Under `/orgs/{org}`, GET reads one explicit assignment or team with its IDs.

| Resource | Path | Changes |
|---|---|---|
| Organization role | `/members/{account_id}` | PUT member or owner, DELETE membership |
| Team | `/teams/{team_id}` | POST a name to `/teams` for a permanent ID, DELETE by ID |
| Team membership | `/teams/{team_id}/members/{account_id}` | PUT or DELETE |
| Repository grant | `/repos/{repo}/grants/{kind}/{id}/{role}` | PUT or DELETE one account or team grant |

[Bind the client to the instance](0141-configuration-reconciliation.md).
Require `organization_id` and, for grants, `repository_id` in the query on every mutation, including DELETE.
Storage verifies those IDs and the resource and typed subject in the path before changing anything.
Return the observed organization revision on management reads, including an explicit absence.
Require it on each mutation under ADR 0146.
Reject a stale revision with 409 and require a fresh read.
Support exact name lookup at `GET /orgs/{org}/teams?name=...`, with the same permissions and revision.
After a lost create reply, reconcile by name and require explicit adoption of any matching team ID.
Never reconcile inherited access.

- `GET /caller/memberships` requires host `ReadSelf` and the new host action `ReadMemberships`.
  Allow the latter only for a [checked human](0088-checked-account.md) reading their own memberships regardless of repository scopes.
  Accept no subject parameter.
  Return organization IDs, names, roles and current teams with IDs and names.
  Show operator assignments and membership implied by ownership.
- `GET /repos/{org}/{repo}/access/{account_id}` requires repository `Admin` before target lookup.
  Show every direct role and contributing team ID, name and role, including weaker grants.
  Show the strongest remaining role as a grant, without claiming a credential can exercise it.
  Omit rosters, account state and scopes.
  Check source availability even for [hidden accounts](0084-reviewer-search-and-assignment.md#assignment).
  Return the same 200 with no grants for unknown, suspended and ungranted accounts.

Either inspection returns 500 without data on directory or relationship errors.

### Read-only settings

Account settings use the session's read token for memberships.
From repository settings, `internal/transport/webui` accepts the target account ID by POST under the [origin and CSRF checks](0090-browser-review-actions.md#forms).
Render a [link to the identity provider](0113-browser-merge-handoff.md) so the form stays on the forge origin.
Use [forge OIDC](0075-browser-sessions.md#login) with a separate sealed `__Host-margit-forge-explain` cookie binding state to session ID, repository path and ID and target account ID.
Request `max_age=0` and bind login start time to the cookie.
At the fixed HTTPS callback `/-/explain-access/callback`, require matching state and session before consuming the cookie.
Send the verified ID token, nonce, bound context and session secret digest to the new `POST /-/sessions/explain-access`.

- Follow [Spec 13 §14](../spec/13-storage-api.md#14-browser-sessions) for the forge secret (uncoded 403) and live session including logout and revocation (401 only for an invalid session).
  Verify the ID token and nonce independently and match issuer and subject to the session.
  Both services verify [`auth_time`](0135-ssh-login-grants.md#storage-page) within one minute of the sign-in interval.
  Storage bounds that interval independently to the last ten minutes.
  Require the same active account by [uncached confirmation](../spec/09-auth.md#65-confirming-a-sign-in) using token and session issue times.
  Never run admission or provision an account.
- Require current repository `Admin` under the token's mapped scopes before comparing repository IDs.
  Return 403 with `explanation_denied` for refused proof, denied access or mismatched IDs.
  Storage returns 503 when it cannot decide.
  The forge treats an uncoded 403 as unavailable and ends the session only on 401.
  Show unavailable separately from denial or an empty result and never fall back to anonymous access.
- Return only the explanation and discard the proof without issuing credentials.
  Redact proofs, send `Cache-Control: no-store` and keep [no persistent history](../prior-art.md#browser-history).

### Lookup and failure

Keep built-in and service decisions unchanged and public reads local.
Check human scope before calling OpenFGA.
For repository creation require `<org>/*:admin` and ownership of [the organization ID](../spec/06-names.md#3-organizations) after authentication and before reading the body.
Only after that check may a creator learn that the name is taken, through the existing [409 on creation](../spec/06-names.md).
Return no information about the conflicting repository.
For repository actions resolve the claim, owning organization and verified visibility first.

- For an absent name run the required relationship check against a reserved, ungrantable target.
  A completed denial confirms availability.
  A check error returns 500 and an unexpected allow also fails closed with 500.
  On the Storage API and Smart HTTP deny missing and forbidden names alike (401 anonymous, 403 otherwise).
  SSH gives the same command failure without naming the cause.
- If a failed lookup leaves no ID for a required check, return 500.
  With verified IDs check unreadable state as private and return 500 only after allow.
  The reserved target never supplies a checked ID.
  Under ADR 0147 a write missing required checked IDs stops before mutation.
- Preserve [Spec 13 §§6.1–6.2](../spec/13-storage-api.md#61-listing).
  Omit denials and fail either list with 500 and no page on LIST or authorization errors.
  On the organization list a failed read after allow gives 500.
  If a read failure leaves no ID for a required check, fail that page too.
  For a human whose scope can cover private reads, check the reserved target before listing, even for an empty, missing or entirely public organization.
  Continue only on a deliberate denial from the reserved target.
  Otherwise return 500 without a page.
  Keep a missing organization empty and emit `Link` only for another readable item.
  Only the host list skips unreadable claims or state with `incomplete`.
- Keep [host list slots](0118-repository-list.md#storage-api) separate.
  For organization lists requiring OpenFGA use four other slots per pod, eight concurrent lookups per list and the same five-second wait before 429.
  Cap remote checks at one second or the remaining request time, whichever is shorter.
  Cancel outstanding work on failure or disconnect.

## Alternatives

- Treating `writable` as admin would disclose grants to writers.
- Recording admin positions in sessions would require a two-release format rollout.

## Consequences

- Extend the action lists in 0021, 0033 and [0081](0081-caller-identity.md) and supersede 0081's limit on `ReadSelf` for memberships.
  Supersede [0075](0075-browser-sessions.md) and [0090](0090-browser-review-actions.md#forms) only for the extra cookie, callback and private session route.
  Upgrade all storage pods and register the second redirect URI with the identity provider before enabling the views.
- A compromised forge can inspect grants with a matching live session and valid admin ID token until either expires.
- The routes are additive and stored formats stay unchanged.
  Enabling OpenFGA supersedes [0033](0033-storage-api-foundation.md#routes-and-authorization) lookup and [0021](0021-visibility-and-builtin-authorizer.md#smart-http) missing-name behavior for scoped humans.
  This breaks clients expecting 404 on a missing name or unlimited organization list concurrency.
- Test real OpenFGA with forge PostgreSQL unconfigured and offline.
  Remove direct and team grants in both orders, check final denial and preserve unrelated grants.
  Test swapped accounts, revoked sessions, wrong repositories, writer-only scopes and missing versus private names during outages, including lists of missing, empty and private organizations.
  Test the OIDC link under the forge CSP and list an organization with all host slots occupied.
  Measure cold and warm lists of 500 names against the [ten-second forge timeout](0118-repository-list.md#front-page).
