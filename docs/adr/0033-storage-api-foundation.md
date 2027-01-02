# 0033. Storage API foundation, organizations and repositories

- Status: accepted, the encoding row, the `storageapi.proto` messages and the alternative of hand-written Go structs superseded by [0038](0038-storage-api-openapi.md), `Authenticate` and `Check` in the wrapper in "Routes and authorization" and the actor taken from the principal in "Endpoints", only for merge cancellations, superseded by [0101](0101-forge-cancellation-actor.md), the list of actions, only for `WriteSelf`, superseded by [0104](0104-ssh-commit-signatures.md), `Authenticate`, `Check` and the 404 for a missing name in the wrapper in "Routes and authorization", and the challenge in a 401 that the wrapper takes from [0020](0020-authn-authz-admission.md#smart-http), only for get and list of merge receipts, superseded by [0108](0108-merge-receipt-credentials.md), the wrapper’s Authenticate, Check, missing repository response and challenge, only for merge ticket issuance, superseded by [0110](0110-merge-ticket-credential.md), the wrapper's `Authenticate`, `Check`, 404 for a missing name and challenge in a 401, only for the two routes for automatic versions, and the actor taken from the principal in "Endpoints", only for the registration of automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md), the 500 for an item whose lookup failed in "Routes and authorization", only for the list of all readable repositories, superseded by [0118](0118-repository-list.md), the list of actions, only for `ReportStatus`, the base path, only for the three Gitea compatibility routes, and pagination, only for the Gitea commit status list, superseded by [0131](0131-gitea-commit-statuses.md), the list of actions, only for `ManageSSHKeys`, superseded by [0135](0135-ssh-login-grants.md), the action list and organization and repository lookup for scoped humans using OpenFGA superseded by [0148](0148-inspecting-organization-access.md)
- Date: 2026-12-13
- Feature: Storage API (phase 1), [#29](https://github.com/KimNorgaard/margit/issues/29)

## Context

The Storage API serves repositories, refs, browse, compare, WAL read and admin actions ([APIs](../architecture.md#apis)).
The CLI (#30) and the forge use only this API, so its shape is their contract.
Organization create, repository create, visibility and the default branch exist as use cases that only tests call, and none of them authorizes the caller ([ADR 0013](0013-orgs-and-repositories.md), [ADR 0021](0021-visibility-and-builtin-authorizer.md)).
`authz.Resource` names only a repository, and no scope grants an admin action ([ADR 0020](0020-authn-authz-admission.md)).
This ADR fixes the conventions every endpoint follows and serves the organization and repository endpoints.
Later ADRs add the git read endpoints, WAL and audit read, and admin over HTTP.

Phase 1 leaves out rename and transfer (#33), membership (#32), approvals (#39), status checks (#40, #41), provenance, user-managed webhooks ([ADR 0024](0024-webhooks.md)), on-demand compaction and GC, and listing every organization.

## Decision

### Conventions

| Topic | Rule |
|---|---|
| Base path | `/-/api/v1/`. No organization name starts with `-`, so the prefix shadows no repository, as `/-/auth/` doesn't |
| Encoding | JSON from messages in `pkg/api/margit/v1/storageapi.proto`, with `protojson`, `UseProtoNames` and `EmitUnpopulated`, so fields are snake_case and an empty list is `[]` |
| Requests | A body needs `Content-Type: application/json`, or the response is 415. A body over 64 KiB is 413. An unknown field or malformed JSON is 400 |
| Errors | `{"message": "...", "request_id": "..."}`. The request ID is the one `internal/requestid` assigned, never a client header. A failed name or value check is 422 |
| Pagination | `?limit=` (default 30, at most 100) and an opaque `?cursor=`. A page that has more sends `Link: <...>; rel="next"`. No page numbers and no totals |
| Versioning | `v1` in the path. No compatibility before `v0.1.0` ([ADR 0003](0003-versioning.md)) |
| Headers | Middleware sets `X-Content-Type-Options: nosniff` and `Cache-Control: no-store` before the handler runs, so error responses carry them too. No CORS headers |

API messages are separate from the bucket formats.
Visibility is the string `public` or `private`, and the default branch is a string, because both are what a client writes.

### Routes and authorization

New package `internal/transport/storageapi`, mounted by `margit-store serve` at `/-/api/` next to `/-/auth/`.
Every route is one entry in a table that names its method, pattern, action and resource kind, so no handler runs without its check ([prior art](../prior-art.md#every-route-goes-through-one-check)).

| Resource kind | Resource | Lookup |
|---|---|---|
| Host | The zero `Resource` | None |
| Organization | `Resource{Org: org}`, with an empty `Repo` | None |
| Repository | `Resource{Org: org, Repo: repo, Public: ...}` | `names.Read`, `manifest.Read` |
| Per item | None before the handler | The handler checks `Read` on every item it returns |

The wrapper runs the order from ADR 0021:

1. Match the route, and check the names in the path.
1. `Authenticate`.
1. For a repository route, `names.Read` and `manifest.Read` for visibility.
   A failure is checked as private.
1. `Check`, with the 401, 403 and 500 responses from ADR 0020.
   If `Check` allows, a missing name gives 404 and any other failure from the previous step gives 500.
   A per-item route skips this step.
1. Read and check the body, then run the handler.

A per-item route applies steps 3 and 4 to each item.
An item that `Check` allows but whose lookup failed, and any `Check` error, fail the whole request with 500, as the single repository route would.
An item that `Check` denies is left out.

A test walks the table and the mux, and fails for a pattern that has no table entry.

`authz` gains two actions:

| Action | Resource | Granted by |
|---|---|---|
| `Admin` | A repository | `<org>/<repo>:admin`, `<org>/*:admin` |
| `Admin` | An organization | `<org>/*:admin` |
| `HostAdmin` | The zero `Resource` | `host:admin` |

- `admin` implies `write` and `read` on the same repositories.
- `Read` and `Write` on an organization resource are denied.
- `host:admin` grants only `HostAdmin`, and no repository action.
- `builtin.CheckScope` accepts both new forms, so `token issue` and the OIDC scope map accept them.
- `builtin` denies `HostAdmin` on a non-zero resource, and every other action on the zero resource.
  An empty `Repo` with a valid `Org` is now an organization, so ADR 0021's rule that an empty repository name is denied holds only for `Read` and `Write`.

### Endpoints

| Method and path | Action | Calls | Success |
|---|---|---|---|
| `POST /-/api/v1/orgs` | `HostAdmin` | `createorg.Create` | 201 and the organization |
| `GET /-/api/v1/orgs/{org}` | `HostAdmin` | `org.Read` | 200 and the organization |
| `GET /-/api/v1/orgs/{org}/repos` | `Read` on each item | `List` of `names/<org>/` | 200 and a page of repositories |
| `POST /-/api/v1/orgs/{org}/repos` | `Admin` on the organization | `createrepo.Create` | 201 and the repository |
| `GET /-/api/v1/repos/{org}/{repo}` | `Read` | `names.Read`, `manifest.Read` | 200 and the repository |
| `PATCH /-/api/v1/repos/{org}/{repo}` | `Admin` | `setdefaultbranch.Set`, then `setvisibility.Set` | 200 and the repository |

```proto
// storageapi.proto
message Organization {
  string id = 1;
  string name = 2;
}

message Repository {
  string id = 1;
  string org = 2;
  string name = 3;
  string visibility = 4;     // "public" or "private"
  string default_branch = 5; // full ref name, such as refs/heads/main
}

message CreateOrganizationRequest {
  string name = 1;
}

message CreateRepositoryRequest {
  string name = 1;
  string default_branch = 2; // empty means refs/heads/main
}

message UpdateRepositoryRequest {
  optional string default_branch = 1;
  optional string visibility = 2;
}

message RepositoryList {
  repeated Repository repositories = 1;
}

message Error {
  string message = 1;
  string request_id = 2;
}
```

- Every use case gets the actor from the principal and the request ID, so the WAL entry or audit event names the caller ([ADR 0026](0026-audit-log.md)).
- `createorg.Create` returns the organization's ID, and `setdefaultbranch.Set` and `setvisibility.Set` return the snapshot they committed, so a response needs no second read after the write.
- A new repository is private.
  Making it public is a `PATCH`, recorded as its own WAL entry.
- A `PATCH` checks every field it sets before it writes anything.
  One that sets both fields writes two WAL entries, default branch first.
  If the second write fails, the first stays applied, and the client reads the repository to see the state.
- The repository list is 200 for an organization that doesn't exist, and returns only repositories the caller may read.
  The response then doesn't reveal which organizations exist.
  The cursor is the last name returned.
  `List` has no start-after parameter, so each page lists `names/<org>/` from the start and skips to the cursor.
- A page sends `Link` only when the handler found one more item the caller may read, so the header reveals no unreadable repository.

| Error | Status |
|---|---|
| `names.ErrName`, `refname` errors, unknown visibility | 422 |
| `createorg.ErrExists`, `createrepo.ErrExists` | 409 |
| `createrepo.ErrNoOrg` | 404 |
| `wal.ErrStale` from `setdefaultbranch` (the branch isn't a ref) | 422 |
| `wal.ErrConflict` | 409 |
| `ErrUnknownOutcome` of any use case | 503, with a message to read the organization or repository back |
| Any other error | 500, logged |

### Reserved name

`names.CheckOrg` refuses `api`.
The Gitea-compatible status API (#41) serves `/api/v1/repos/...`, which would otherwise be the Smart HTTP path of an organization named `api`.

### Practice in other servers

| | GitHub | Gitea 1.22 | GitLab |
|---|---|---|---|
| Base path | `api.github.com` | `/api/v1` | `/api/v4` |
| Pagination | `page`/`per_page`, default 30, max 100, `Link`. Some endpoints use `before`/`after` cursors | `page`/`limit` | `page`/`per_page`, default 20, max 100, `Link`, `x-total`. Keyset on some endpoints |
| Error body | `message`, 422 with `errors` on validation | `message`, `url` | `message` |
| Update visibility and default branch | `PATCH /repos/{owner}/{repo}` | `PATCH /repos/{owner}/{repo}` | `PUT /projects/:id` |

Sources: GitHub's [pagination](https://docs.github.com/en/rest/using-the-rest-api/using-pagination-in-the-rest-api), [troubleshooting](https://docs.github.com/en/rest/using-the-rest-api/troubleshooting-the-rest-api) and [update a repository](https://docs.github.com/en/rest/repos/repos#update-a-repository), Gitea's [1.22 API](https://docs.gitea.com/api/1.22/operations/repo-edit/) and GitLab's [REST API](https://docs.gitlab.com/api/rest/) and [troubleshooting](https://docs.gitlab.com/api/rest/troubleshooting/).
Gitea's `Link` and `X-Total-Count` headers, GitHub's `documentation_url` field and GitLab's `PUT /projects/:id` are unverified.

margit follows the shared shape: resource paths, `PATCH` on the repository, a `message` field, `Link` for the next page, and 422 for a failed value check.
It deviates in two places.
It sends no totals and no page numbers, because LIST and `git log` can't count without reading everything.
It refuses unknown request fields, as it refuses unknown configuration keys ([principles](../principles.md#simplicity)).

## Alternatives

- **Connect RPC.**
  It adds a dependency and makes every call a POST to an RPC path.
  GitHub, Gitea and GitLab are REST, and the status compat API (#41) is REST either way.
- **Protobuf binary on the wire.**
  curl, browsers and scripts can't read it.
- **`/api/v1/` without `/-/`.**
  It needs `api` reserved for the Storage API too, and a later prefix change would break clients.
- **Hand-written Go structs with `encoding/json`.**
  ADR 0001 puts the Storage API types in `pkg/api`, and the TypeScript client for the web UI can be generated from the same `.proto`.
- **The storage `Visibility` enum on the wire.**
  `protojson` writes `VISIBILITY_PUBLIC`, and the bucket format would become part of the API contract.
- **Any authenticated user creates organizations, as on GitHub.**
  An organization is never deleted, so a name taken by mistake stays taken.
  Gitea gates creation on a per-user setting, and `host:admin` is the fail-closed equivalent.
- **One scope per host action, such as `host:tokens`.**
  No phase 1 caller needs a narrower host scope.
- **`host:admin` grants every repository action.**
  An admin who needs one issues a token with it, and a leaked host token can't push.
- **404 for an organization that doesn't exist.**
  Anyone could learn which organizations exist.
- **Add a start-after parameter to `objectstore.Lister`.**
  It changes a seam and its contract tests, and organizations hold few repositories at the target scale.
- **Check repository create against `Admin` on the new repository.**
  The name is in the body, so the check would run after the body is read, and `<org>/<repo>:admin` would let a token create the repository it names.
- **Skip list items whose lookup fails.**
  A store error would hide a repository from a caller who may read it, and the cursor would move past it.
- **Separate endpoints for visibility and the default branch.**
  GitHub and Gitea change both through `PATCH` on the repository.
- **Ignore unknown request fields, as GitHub does.**
  A misspelled field would succeed and do nothing.

## Consequences

- New contract `storageapi.proto` in `pkg/api`, and a new Spec 12 for the Storage API with a row in Spec 1's series table, written with the implementation.
  No bucket format changes.
- `authz` gains `Admin` and `HostAdmin` and the organization resource, and the scope syntax gains `admin` and `host:admin`.
  Existing scopes keep their meaning.
- ADR 0021's status notes that this ADR supersedes its scope table, its rule for an empty repository name and the return value of `setvisibility.Set`.
  ADR 0013's status notes the new return values of `createorg.Create` and `setdefaultbranch.Set`.
- `names.CheckOrg` refuses `api`.
  Released buckets hold no organizations, so nothing breaks.
- A deployed server can now create organizations and repositories and make repositories public.
- Listing an organization costs one LIST of its names and two GETs per repository it checks on each page.
  The upgrade path is a start-after parameter on `objectstore.Lister`.
- `docs/architecture.md` changes in the implementation: the scope table and actions under [policy](../architecture.md#policy), and the reserved name.
- Tests:
    - The route test fails for a mux pattern without a table entry.
    - Each endpoint against the fake store: success, every row of the error table, and 401, 403 and 404 from the wrapper.
      A principal without `Read` gets the same response for an existing private repository and a missing one.
    - `builtin.Check` covers `admin` and `host:admin` on repository and zero resources, `host:admin` on a repository action, and `admin` implying `write` and `read`.
    - The list skips repositories the caller can't read, pages with `Link` and the cursor, and returns `{"repositories": []}` for a missing organization.
      No `Link` is sent when only unreadable repositories follow the page.
      A failed lookup of a readable item, or a `Check` error, gives 500.
    - A `PATCH` with a valid branch and an invalid visibility writes nothing.
    - `POST /-/api/v1/orgs/{org}/repos` with `<org>/<repo>:admin` alone gets 403.
    - Every response, error responses included, carries `nosniff`, `no-store` and `X-Request-Id`, and no `Access-Control-*` header.
    - A request without `Content-Type: application/json`, with an unknown field, or over 64 KiB is refused before any use case runs.
    - The WAL entries and audit events written through the API name the token's subject, its ID and the request ID.
    - Under `e2e`, `margit-store serve` creates an organization and a repository over HTTP, makes it public, and `git clone` works anonymously.
