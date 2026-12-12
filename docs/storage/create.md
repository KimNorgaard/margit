# Organizations and repositories

Three use cases write repository metadata: `createorg.Create`, `createrepo.Create` and `setdefaultbranch.Set`.
None of them authorizes the caller, and no server code calls them yet, because the Storage API isn't implemented yet.
Their tests call them directly.

## Creating a repository

`createrepo.Create` writes the repository's objects first and the name claim last, so a name always resolves to a manifest.

```mermaid
sequenceDiagram
  participant caller
  participant cr as createrepo.Create
  participant wal as wal.Writer
  participant co as createonly.Put
  participant bucket as Bucket
  caller->>cr: Create(org, repo, branch)
  cr->>cr: CheckOrg, CheckRepo, CheckBranch
  cr->>bucket: org.Read: orgs/<org>/org
  cr->>bucket: names.Read: names/<org>/<repo>
  cr->>cr: id = ulid.New
  cr->>wal: Create(id, org, repo, branch)
  wal->>bucket: Put repos/<id>/wal/<seq>-<ulid>, seq 1
  wal->>bucket: Put repos/<id>/manifest, CreateOnly
  cr->>co: Put(names/<org>/<repo>, NameClaim)
  co->>bucket: Put, CreateOnly
  cr-->>caller: id
```

- A nil `branch` means `refs/heads/main`.
- A missing organization returns `createrepo.ErrNoOrg`, and an existing claim returns `createrepo.ErrExists` before any write.
  The claim write decides, and the read only saves the writes in the common case.
- `wal.Writer.Create` signs a `CreateRepository` entry at seq 1 and writes the first manifest with `CreateOnly`.
  A read-back that finds no manifest counts as an unchanged version, so the manifest write is sent again.
- `createrepo.ErrUnknownOutcome` means the claim write was sent and its outcome is unknown.
  Every earlier error means no name was claimed.

A crash or error between the writes leaves this in the bucket:

| Stops after | Bucket holds | Result |
|---|---|---|
| any read | nothing new | nothing created |
| the entry upload | `repos/<id>/wal/...` | unnamed objects, the name is free |
| the manifest write | the entry and `repos/<id>/manifest` | unnamed repository, the name is free |
| the claim write | all three | repository created |

Nothing resolves an unnamed `repos/<id>/`, because code finds a repository only through its claim.
GC isn't implemented yet, so unnamed objects stay in the bucket.

## Create-only writes with read-back

`createorg.Create` and `createrepo.Create` write their commit point through `createonly.Put`.
The caller passes a `Mine` function that recognizes its own write by an immutable field, `Organization.id` or `NameClaim.repo_id`.

```mermaid
flowchart TD
  put["Put(key, CreateOnly)"] -->|ok| ok["nil"]
  put -->|"ErrPreconditionFailed or<br/>ErrUnknownOutcome"| rb["readBack: Get,<br/>retried until the deadline"]
  put -->|"other error"| fail["error, or ErrUnknownOutcome<br/>after a resend"]
  rb -->|"reads fail until the deadline"| unk["createonly.ErrUnknownOutcome"]
  rb -->|"missing, fewer than 3 resends"| put
  rb -->|"missing, 3 resends sent"| unk
  rb --> mine{"mine(stored)?"}
  mine -->|yes| ok
  mine -->|no| exists["createonly.ErrExists"]
  mine -->|"decode error"| unk
```

- Both use cases run `createonly.Put` under `wal.CommitTimeout`, and each request gets 10 seconds.
- Each use case maps the results to its own `ErrExists` and `ErrUnknownOutcome`.

## Creating an organization

`createorg.Create` checks the name with `names.CheckOrg`, then writes one `Organization` with a new ULID as `id` to `orgs/<org>/org` through `createonly.Put`.
A crash before the write leaves nothing, and a crash after it leaves the organization.

## Setting the default branch

`setdefaultbranch.Set` checks the branch with `refname.CheckBranch`, reads the claim and the manifest, and calls `wal.Writer.SetDefaultBranch`.

- Setting the current default branch writes nothing, even when that branch has no commits.
- Any other branch must be a ref in the snapshot, or the call returns `wal.ErrStale` before any write.
- Otherwise the writer uploads a signed `SetDefaultBranch` entry and commits the manifest with `IfMatch`, with the same CAS outcomes as a push ([push.md](push.md#manifest-cas-outcomes)).

## Related

- [ADR 0013](../adr/0013-orgs-and-repositories.md).
- [architecture.md, organizations and repositories](../architecture.md#organizations-and-repositories).
