# 0081. Caller identity in the Storage API

- Status: accepted, the limit of `ReadSelf` to the caller route for browser approval superseded by [0091](0091-browser-approval.md), the limit of `ReadSelf` to the caller route for browser merges superseded by [0092](0092-browser-merge.md), the list of actions, only for `WriteSelf`, superseded by [0104](0104-ssh-commit-signatures.md), the list of actions, only for `ReportStatus`, and the limit of `ReadSelf` to the caller route, only for the Gitea version probe, superseded by [0131](0131-gitea-commit-statuses.md), the list of actions, only for `ManageSSHKeys`, superseded by [0135](0135-ssh-login-grants.md), the limit of `ReadSelf` to the caller route for branch protection edits superseded by [0143](0143-browser-ref-policy.md), the action list and the limit of `ReadSelf` to the caller route for membership inspection superseded by [0148](0148-inspecting-organization-access.md)
- Date: 2026-12-23
- Feature: [Expose authenticated caller identity through the Storage API #718](https://github.com/KimNorgaard/margit/issues/718)

## Context

[Storage accounts](0077-storage-accounts.md) give a person one account ID across OIDC clients.
The forge [keys profiles by that ID](0078-forge-persistence.md) and records the acting subject with each pull request version.
Access tokens carry the subject but no account ID, and only storage can read the [account directory](0079-storage-account-directory.md).
The CLI and the forge therefore need storage to tell them who the caller is.

## Decision

Add `GET /-/api/v1/caller` and `pkg/client.Caller(ctx)`.
The [route table](0033-storage-api-foundation.md) declares `signedIn`, a new `ReadSelf` action and the existing host resource.
After authentication and revocation checks the wrapper calls `Authorizer.Check` as for other host actions.
The built-in authorizer grants `ReadSelf` only on the host to an authenticated principal, independent of repository scopes.
This action cannot authorize another route.
Honor a denial or error from any configured authorizer.
Only the credential selects the caller.
Never accept a subject, account ID or name as a selector.

Return only the caller's kind, the verified subject unchanged and a nullable `account_id`.
Never cache the HTTP response or return claims, groups, scopes, token IDs or other bindings.

| Caller | Answer |
|---|---|
| Human with a bound account | 200, `human` and the account ID |
| Human without a binding, or with accounts disabled | 200, `human` and `null` |
| Service account | 200, `service` and `null`, without reading the directory |
| Anonymous | 401 |
| Expired, revoked or otherwise invalid token, including a [legacy `oidc:` subject](0025-oidc-subject-issuer.md) | 401, never an anonymous answer |
| Human with a suspended account | 401, without the account ID |
| Revocations, directory, archive confirmation or suspension state unavailable or invalid | 500, never `null` |
| Verified token whose subject has an unknown form | 500 |

Derive the kind from the verified subject prefix.
[Workload identity](0064-workload-identity.md) can add `workload` with a null ID if accepted.
An unknown kind cannot establish a human identity.

- For human callers with accounts enabled, `internal/accounts` matches the issuer key before looking up the exact subject in the current confirmed directory.
  A different issuer never resolves by matching `sub`.
  The route never provisions or grants access.
  A subsequent binding affects the current answer without changing historical authorship.
- The forge uses the [session read token](0075-browser-sessions.md) server-side.
  This grants no browser writes.
  Storage resolves the caller anew for each account-dependent action.
  The forge needs a non-null human account ID to create a profile.
- [Suspension #717](https://github.com/KimNorgaard/margit/issues/717) defines the suspended state.
  If storage cannot determine the applicable state, fail closed.

## Alternatives

- Adding an ID to the token changes the credential format and leaves older tokens without the new binding.
- A lookup by name would expose other users.
  Returning only a handle would leave the forge unable to record the authenticated actor.

## Consequences

- The route is additive and changes no bucket format.
  A 404 from an older pod means unsupported.
  Upgrade all pods before enabling callers that rely on the route.
- Bound concurrent resolutions because each human lookup can read 8 MiB.
  Return 429 with `Retry-After` on overload.
- Update Specs 9 and 13, OpenAPI, the Go client and the architecture.
  Test every response above, all three sign-ins, expired sessions, issuer isolation, supplied identity fields, overload and a token without scopes.
  Test custom authorizer denials and errors, and reject any other route that declares `ReadSelf`.
