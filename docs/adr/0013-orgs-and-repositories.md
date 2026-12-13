# 0013. Organizations, repository create and default branch

- Status: accepted, the return values of `createorg.Create` and `setdefaultbranch.Set` superseded by [0033](0033-storage-api-foundation.md)
- Date: 2026-12-11
- Feature: Organizations (phase 1), [#24](https://github.com/KimNorgaard/margit/issues/24), Repository create (phase 1), [#25](https://github.com/KimNorgaard/margit/issues/25), and Default branch and HEAD (phase 1), [#22](https://github.com/KimNorgaard/margit/issues/22)

## Context

Repositories are addressed as `<org>/<repo>`, and names map to immutable repository IDs ([organizations and repositories](../architecture.md#organizations-and-repositories)).
Creating a repository claims its name with a create-only write, and a push to an unknown name is rejected.
HEAD and the default branch come from the manifest ([storage invariants](../architecture.md#storage-invariants)).
`wal.Writer.Push` needs an existing manifest, and nothing writes the first one yet ([ADR 0010](0010-wal-write-path.md)).
No transport exists, so this ADR builds the use cases and their tests, and the Storage API (#29) and CLI (#30) call them later.

## Decision

### Names

| Name | Rule |
|---|---|
| Organization | `^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$`, 1 to 39 bytes |
| Repository | `^[a-z0-9][a-z0-9._-]{0,99}$`, and doesn't end in `.git` |
| Default branch | `refs/heads/<name>`, where `<name>` passes `git check-ref-format --branch` |

- Names are lowercase only, so the bucket key is the name and two names can't differ only by case.
- A repository name can't start with `.`, so `.` and `..` are never names.
  Clients may append `.git` when they address a repository, so a name can't end in it.
- Reserved names, such as routes the Storage API needs, are added by #29.
- New package `internal/refname` has `CheckBranch(ref []byte) error`, a Go port of git's rules for branch names.

### Bucket objects

| Object | Key | Written |
|---|---|---|
| Organization | `orgs/<org>/org` | Create-only, by `createorg` |
| Name claim | `names/<org>/<repo>` | Create-only, by `createrepo` |
| Manifest | `repos/<id>/manifest` | Create-only by `createrepo`, then `IfMatch` |

The organization key replaces `orgs/<org>/org.json` in the bucket layout.

```proto
// org.proto
message Organization {
  uint32 schema_version = 1; // 1
  bytes writer_token = 2;    // 16 random bytes, new on every write
  string id = 3;             // ULID set at create, never changed
}

// names.proto
message NameClaim {
  uint32 schema_version = 1; // 1
  bytes writer_token = 2;    // 16 random bytes, new on every write
  string repo_id = 3;        // set at create, never changed
}

// manifest.proto, new field
bytes default_branch = 7;    // full ref name, such as refs/heads/main

// wal.proto, new Entry body cases
CreateRepository create_repository = 17;
SetDefaultBranch set_default_branch = 18;

message CreateRepository {
  string org = 1;
  string name = 2;
  bytes default_branch = 3;
}

message SetDefaultBranch {
  bytes old = 1;
  bytes new = 2;
}
```

- New packages `internal/org` and `internal/names` follow `internal/manifest`.
  Each has `Encode`, `Decode`, `Key` and `Read`.
  `Decode` refuses a `schema_version` of 0 or above 1 with `ErrSchemaVersion`.
- `org.Decode` refuses an empty `id`, and `names.Decode` refuses an empty `repo_id`.
- Rename and transfer (#33) add a redirect to `NameClaim` and keep `repo_id`.
  They raise the schema version, so a pod that doesn't know redirects refuses the claim.
- `manifest.Decode` refuses a `default_branch` that fails `refname.CheckBranch`, with `ErrDefaultBranch`.
- HEAD is always a symbolic ref to `default_branch`.
  The cache (#13) writes `HEAD` as `ref: <default_branch>` from the manifest, and no other copy is stored.
- Organization and name claim objects are contended objects, so they are never deleted.
  Their writer tokens keep versions unique once later features rewrite them.
  A create recognizes its own write by the immutable `id` or `repo_id`, so a later rewrite doesn't hide it.
- A repository exists only while a name claim names it.
  Code that enumerates repositories, such as the event bridge sweep (#20), lists `names/`, never `repos/`.

### Use cases

```go
// internal/usecases/createorg
func Create(ctx context.Context, s store, org string) error

// internal/usecases/createrepo
func Create(ctx context.Context, s store, w *wal.Writer, org, repo string, branch []byte) (repoID string, err error)

// internal/usecases/setdefaultbranch
func Set(ctx context.Context, s store, w *wal.Writer, org, repo string, branch []byte) error
```

`store` is a consumer-defined `objectstore.Getter` plus `objectstore.Putter`.
A nil `branch` in `createrepo.Create` means `refs/heads/main`.
None of them authorize the caller.
The Storage API checks the caller through `authz` (#18, #19) before it calls them.

Both create use cases run their commit-point write and its read-back under a deadline of `wal.CommitTimeout`.
Each `Put` and `Get` there has its own 10 second timeout, and a failed read-back is retried with backoff until the deadline, as in ADR 0010.
Each package has its own `ErrUnknownOutcome`, returned only after the commit-point write was sent.
Every earlier error means nothing was created.

`createorg.Create`:

1. Validate the name.
1. Put an `Organization` with a new ULID as `id`, with `CreateOnly()`.
   This is the commit point.
1. On `ErrPreconditionFailed` or `ErrUnknownOutcome`, read the object back.
   This call's `id` means success, any other `id` means `ErrExists`.
   A read-back that runs out of time returns `ErrUnknownOutcome`.

`createrepo.Create`:

1. Validate the names and the branch.
1. Read `orgs/<org>/org`, and return `ErrNoOrg` if it is missing.
   An organization is never deleted, so it still exists when the name is claimed.
1. Read `names/<org>/<repo>`, and return `ErrExists` if it is present.
   This saves the writes below in the common case, and step 5 decides.
1. Pick a new ULID as the repository ID.
   Call `wal.Writer.Create`, which uploads a signed `CreateRepository` entry at seq 1, then puts the first manifest with `CreateOnly()`.
   Any error here, `wal.ErrUnknownOutcome` included, means the name was never claimed.
1. Put the `NameClaim` with `CreateOnly()`.
   This is the commit point.
1. On `ErrPreconditionFailed` or `ErrUnknownOutcome`, read the claim back.
   This call's repository ID means success, any other ID means `ErrExists`.
   A read-back that runs out of time returns `ErrUnknownOutcome`, and the caller looks up the name to learn the result.

The claim is written last, so a name always resolves to a manifest.
A crash or failure before step 5 lands leaves `repos/<id>/` with no name pointing at it.
Nothing resolves to it, and GC removes it after the retention window (#21).

`setdefaultbranch.Set` checks the branch with `refname.CheckBranch`, reads the claim and the manifest, and calls `wal.Writer.SetDefaultBranch`.
The branch must be a ref in the snapshot, or the call returns `wal.ErrStale` before any write.
Setting the current default branch writes nothing.

### WAL writer

```go
func (w *Writer) Create(ctx context.Context, repoID, org, name string, branch []byte) (manifest.Snapshot, error)
func (w *Writer) SetDefaultBranch(ctx context.Context, repoID string, snap manifest.Snapshot, branch []byte) (manifest.Snapshot, error)
```

- Both use `Push`'s entry upload, `CommitTimeout` and read-back.
- `SetDefaultBranch` resolves the CAS with the table in ADR 0010.
- `Create` writes the manifest with `CreateOnly()`.
  A read-back that finds no manifest counts as the unchanged-version row, so the write is sent again.
  The repository ID is new, so no other writer contends for the manifest.

A push may delete the default branch.
HEAD then names an unborn branch, as in git, and ref policy (#36) can forbid the delete.

## Alternatives

- **Claim the name first, then write the manifest.**
  A crash between the two leaves a name with no manifest.
  Claims are never deleted, so the name stays blocked, and every reader must handle a repository that is still being created.
- **An empty manifest at seq 0 with no WAL entry.**
  The repository's audit trail would start after its creation.
- **`org.json` as JSON.**
  `encoding/json` drops unknown fields on a rewrite, the reason ADR 0008 rejected a JSON manifest.
- **Case-preserving names with a lowercased key.**
  The claim would carry a display name, one more field to keep in step on rename.
- **A separate HEAD field.**
  HEAD and the default branch would be two facts that can disagree.
- **Repositories create their organization.**
  A typo in the organization would create a new one.
- **Shell out to `git check-ref-format`.**
  The use cases and their tests would need the `git` binary.
  The Go port is tested against it instead.
- **The repository name in the manifest.**
  Nothing reads it before rename and transfer (#33), which adds the pending name.

## Consequences

- New formats: `Organization` and `NameClaim` with schema version 1, the `default_branch` manifest field, and two WAL entry types.
  Released buckets hold no repositories, so nothing breaks.
- `manifest.Decode` now refuses manifests without a valid default branch.
  Tests that build manifests set one.
- `docs/architecture.md` changes in the implementation:
  the bucket layout key for organizations, the name claim written last, enumeration through `names/`, organization objects among the contended objects, and the new formats among those with a schema version.
- The GC ADR (#21) removes `repos/<id>/` prefixes that no claim names, once they are older than the retention window.
- Listing an organization's repositories and looking up a name by HTTP come with the Storage API (#29).
  Host audit events for organization changes come with #23.
- Tests:
    - Name rules accept and refuse a table of names, including `.`, `..`, `a.git`, uppercase and the length limits.
    - `refname.CheckBranch` agrees with `git check-ref-format --branch` on a table of names and in a fuzz test.
    - Crash tests stop `createrepo.Create` after the entry, after the manifest, and after the claim landed with its reply dropped.
      A fresh lookup finds either no repository or one whose manifest and entry verify.
    - Concurrent creates of one name, against the fake and under `e2e` through `faultproxy`, produce at most one success, and the claim names the winner's ID.
    - `createorg.Create` with a dropped reply succeeds, and a second create returns `ErrExists`.
    - `SetDefaultBranch` resolves 412s and dropped replies like `Push`, and refuses a branch that isn't in the snapshot or isn't under `refs/heads/`.
    - A create whose commit-point reply is dropped and whose read-back first fails with a 5xx still succeeds.
    - `createrepo.Create` returns an error other than `createrepo.ErrUnknownOutcome` when the entry or manifest upload fails.
    - Unknown fields survive a rewrite of each new message, and fuzz tests cover `org.Decode` and `names.Decode`, seeded with an empty `id` and `repo_id`.
