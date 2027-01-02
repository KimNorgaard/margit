# 0021. Repository visibility and the built-in authorizer

- Status: accepted, the scope table, the denial of an empty repository name and the return value of `setvisibility.Set` superseded by [0033](0033-storage-api-foundation.md), the list of actions, only for `WriteSelf`, superseded by [0104](0104-ssh-commit-signatures.md), and only for `ReportStatus`, superseded by [0131](0131-gitea-commit-statuses.md), the list of actions, only for `ManageSSHKeys`, superseded by [0135](0135-ssh-login-grants.md), the action list and missing-name responses for scoped humans using OpenFGA superseded by [0148](0148-inspecting-organization-access.md)
- Date: 2026-12-12
- Feature: Public and private repositories (phase 1), [#26](https://github.com/KimNorgaard/margit/issues/26), and Built-in authorizer (phase 1), [#19](https://github.com/KimNorgaard/margit/issues/19)

## Context

Repositories are private by default, and a public repository allows anonymous clone and fetch ([visibility](../architecture.md#visibility)).
Visibility is stored in the manifest, so a change is atomic and recorded in the WAL.
Without OpenFGA, the built-in authorizer allows reads of public repositories and decides everything else from token scopes ([policy](../architecture.md#policy)).
[ADR 0020](0020-authn-authz-admission.md) defined the `authz` seam, and `margit-store serve` passes `authz.DenyAll`.
Smart HTTP authorizes before the name lookup, but visibility can only be known after it.

## Decision

### Visibility in the manifest

```proto
// manifest.proto
enum Visibility {
  VISIBILITY_UNSPECIFIED = 0; // read as private
  VISIBILITY_PRIVATE = 1;
  VISIBILITY_PUBLIC = 2;
}

// Manifest, new field
Visibility visibility = 8;

// wal.proto, new Entry body case
SetVisibility set_visibility = 19;

message SetVisibility {
  Visibility old = 1;
  Visibility new = 2;
}
```

- A new repository's manifest leaves `visibility` unset, so it is private.
- `manifest.Public(v Visibility) bool` is true only for `VISIBILITY_PUBLIC`.
  Any other value, including one a later release adds, reads as private.
- `wal.Writer.SetVisibility` and the use case `internal/usecases/setvisibility` follow `SetDefaultBranch` ([ADR 0013](0013-orgs-and-repositories.md)).
  `setvisibility.Set(ctx, s, w, org, repo, v)` and `wal.Writer.SetVisibility` accept only `VISIBILITY_PRIVATE` and `VISIBILITY_PUBLIC`.
  They write nothing when the visibility doesn't change.
  For that comparison and for `SetVisibility.old`, `VISIBILITY_UNSPECIFIED` counts as `VISIBILITY_PRIVATE`, and an unknown value differs from both.
  The Storage API (#29) calls it after authorizing the caller.

### Resource

`authz.Resource` gains `Public bool`.
`AdmissionRequest` gains `Visibility visibility = 7`, copied from the push's manifest snapshot.
`policy` sets `Public` with `manifest.Public`, so admission checks the same resource as Smart HTTP.

### Smart HTTP

The order of checks from ADR 0017 and 0020 becomes:

1. Route and names.
1. `Authenticate`, with the responses from ADR 0020.
1. `names.Read`, then `manifest.Read` for the repository's visibility.
   When either fails, for a missing name or for any other reason, the repository is checked as private.
1. `Check`, with the responses from ADR 0020.
   If `Check` allows, a missing name gives 404 and any other failure from the previous step gives 500.
1. The body checks and git, as before.

The response depends only on what the principal may do with the name, not on whether the repository exists.
Each git request reads the manifest once more than before, because `cache.Read` and `cache.Write` read it again.

### Built-in authorizer

New package `internal/authz/builtin`, with `builtin.Authorizer` and `builtin.New()`.
`Check` allows when one of these holds, and denies otherwise:

- The action is `Read` and the resource is public.
- The principal isn't anonymous, and one of its scopes grants the action on the resource.

| Scope | Grants |
|---|---|
| `<org>/<repo>:read` | `Read` on `<org>/<repo>` |
| `<org>/<repo>:write` | `Read` and `Write` on `<org>/<repo>` |
| `<org>/*:read`, `<org>/*:write` | The same on every repository of `<org>` |

- `<org>` and `<repo>` must pass `names.CheckOrg` and `names.CheckRepo`, and `*` is only a whole repository name.
  The authorizer ignores a scope it can't parse, so a malformed scope grants nothing.
- The zero `Action` and any action not in the table are denied.
- A resource whose names fail `names.CheckOrg` or `names.CheckRepo` is denied, so `<org>/*` never matches an empty or invalid repository name.
- `Check` never returns an error.
- Groups grant nothing until OpenFGA (#31).
- Tokens (#15) decide how scopes are issued and stored.
  This ADR fixes their syntax, which ADR 0020 left to #15.

`margit-store serve` passes `builtin.New()` to Smart HTTP and to `policy.New`.
`authn.Anonymous` stays until #15, so a deployed server serves anonymous clone and fetch of public repositories and answers 401 to everything else.

## Alternatives

- **`bool public` in the manifest.**
  A third visibility, such as one for organization members, would need a second field.
- **Refuse a manifest with an unknown visibility.**
  A pod one release behind would stop serving every repository whose visibility the newer release set.
  Reading it as private denies reads instead.
- **Authorize before the lookup and treat every repository as private.**
  Public repositories would need credentials.
- **404 for an unknown name before `Check`.**
  An anonymous client would see 404 for unknown names and 401 for private ones, and learn which private repositories exist.
- **Read visibility inside `cache.Read`.**
  The POST body and the cache lock would come before the authorization, so a refused client could hold the lock and the body checks would answer before 401.
- **Visibility in the name claim.**
  The claim is never rewritten, and a change would not be recorded in the WAL.
- **Scopes with an organization wildcard (`*/*:read`).**
  Nothing needs a host-wide token before the admin actions of the Storage API (#29), which decide their own scopes.

## Consequences

- New formats, all additive: the `Visibility` enum, manifest field 8, the `SetVisibility` WAL entry, and `AdmissionRequest` field 7.
  Existing manifests read as private, which is the default, so nothing breaks.
- `authz.Resource` gains a field inside `internal`.
  The statuses of ADR 0017 and 0020 note that the lookup order is superseded, and ADR 0020's notes the scope syntax too.
- A deployed server now serves public repositories to anonymous clients.
  No transport can make a repository public before the Storage API (#29).
- `docs/architecture.md` changes in the implementation:
  the unknown-visibility rule under visibility, the order of checks and the scope table under policy.
- Tests:
    - `builtin.Check` against a table of principals, scopes, actions and visibilities, including malformed scopes, `*` inside a name, another organization's wildcard, the zero `Action`, an empty repository name and an anonymous principal with scopes.
    - `manifest.Public` reads every value other than `VISIBILITY_PUBLIC`, including an unknown one, as private.
    - `SetVisibility` resolves 412s and dropped replies like `SetDefaultBranch`, and refuses every value other than private and public.
      It writes no entry when setting private on an unset visibility, and writes one when setting private over an unknown value.
    - Smart HTTP with `builtin`: anonymous clone of a public repository works, anonymous push to it gets 401, and a private one gets 401.
      An unknown name gets 401 for an anonymous client, 403 for a principal without a matching scope, and 404 for one with `acme/*:read`.
      A manifest with an unknown schema version gets 401 for an anonymous client and 500 for one with a matching scope.
    - A push to a public repository reaches admission with `VISIBILITY_PUBLIC`, and `policy` checks a public resource.
    - Under `e2e`, `margit-store serve` answers 401 to `git ls-remote` of an unknown repository.
