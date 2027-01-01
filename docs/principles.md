# Design principles

## Simplicity

- Pick the boring solution.
  Something clever has to justify the cost of reading it.
- Build what the current feature needs.
  Add code for other features when they need it.
- No configuration for values that never change.
- Reject unknown configuration keys.
  Every key has a test that shows it changes behavior.
- Fewer moving parts over fewer lines.
  A small amount of duplication beats a shared package that couples two layers.

## Follow Git and common practice

margit doesn't reinvent how Git works.

- git's own commands do pack building, negotiation and object checks ([prior art](prior-art.md#go-git-is-not-enough-for-pack-work)).
  margit parses only the framing it has to handle itself, such as HTTP and pkt-lines.
- For behavior Git clients see (protocol, refs, hooks, fetch and push semantics), git's documented behavior comes first.
  Where git leaves it to the server, margit does what most of the major Git servers do (GitHub, GitLab, Gitea, Gerrit).
- margit deviates only when another principle here or a [storage invariant](concepts/storage.md#storage-invariants) requires it.
- The ADR, or the pull request for a change without one, cites the sources, names any deviation and its reason, and says where the servers disagree.
  Behavior that can't be checked in source or documentation is marked unverified.

## Go idioms

- Standard library first: `net/http`, `log/slog`, `context`, `errors`.
  Add a dependency only when it replaces substantial code.
  Vet it against the criteria in [dependencies.md](dependencies.md).
- No frameworks and no DI containers.
  Wire dependencies explicitly in `main`.
- Accept interfaces, return structs.
  The consuming package defines the interface.
  The exception is a seam interface used by many packages, such as `authz.Authorizer`.
  It is defined once in the seam package ([ADR 0001](adr/0001-project-layout.md)).
- Keep interfaces small, one to three methods.
- Errors are values.
  Wrap with `%w`, and check with `errors.Is` and `errors.As`.
- Pass `context.Context` through every call that does I/O.
- Name packages after what they provide (`wal`, `manifest`, `authz`), never `util`, `common` or `helpers`.

## Loose coupling

Dependencies point in one direction only:

```mermaid
flowchart LR
    forge[Forge] -->|Storage API| storage[Storage]
    storage -->|interfaces| policy[Policy package]
    main[main] -.->|wires| policy
```

- Storage and the forge are separate deployments that talk only through the Storage API.
- Policy runs in the storage process, because admission needs git's quarantined objects.
  Storage defines the admission and authorization interfaces, the policy packages implement them, and `main` wires them together.
  Storage never imports a policy package.
- The forge reads Git state through the Storage API and never reads the bucket.
- Parts share contracts (the admission contract, the WAL entry format, API schemas).
  They share no internal packages except `internal/metrics`, `internal/serverconfig` and `internal/tracing`.
  Only `cmd/margit-forge` may import these packages on the forge's side.
  `internal/metrics` uses only the standard library ([ADR 0129](adr/0129-forge-metrics-listener.md)).
  `internal/serverconfig` uses only the standard library ([ADR 0142](adr/0142-server-configuration-files.md)).
  `internal/tracing` may also import the four OTLP message packages and the protobuf encoder and decoder ([ADR 0130](adr/0130-optional-request-tracing.md)).
- Storage and the forge each build, test and deploy on their own.

## Keep core operations independent of PostgreSQL

Operators must be able to run Git in production without configuring the [forge database](adr/0078-forge-persistence.md#ownership-and-availability).
The same operations must keep working if the database goes down.

- With the forge stopped, Git clients must still be able to clone, fetch and push.
  Administrators must still be able to create repositories and manage their policies through the Storage API.
  Keep authentication, authorization, branch protection and the evidence needed to enforce it independent of the forge.
- The forge must start and serve repository browsing without PostgreSQL, including private repositories for authorized users.
  A missing profile must never change access.
- When configured collaboration loses its database, return 503 for affected operations.
  A pull request merge can be unavailable while Git still works.
  A direct push must still satisfy every branch rule.
- For changes that could make a core operation depend on PostgreSQL, test both startup without a database and loss of the database at runtime.
  Check that an allowed operation still succeeds and a forbidden one still fails.
  A required identity or authorization service can fail independently and must still [fail closed](#fail-closed).

## One source of truth

- The WAL and the manifest are authoritative for Git state.
  Storage decides admission without consulting the forge database.
- [Forge collaboration](adr/0078-forge-persistence.md) owns profiles, pull requests, versions and comments in PostgreSQL.
  Rebuilding caches and derived indexes must never overwrite these records.
- Never store the same fact in two places that can disagree.
- Storage acknowledges writes only after they are durable in the bucket.
  The forge acknowledges collaboration writes only after durable PostgreSQL commit.
  A pending operation in PostgreSQL cannot prove that storage moved a ref.

## Capabilities, not opinions

- Storage gains capabilities that a deployment turns on.
  Behavior specific to one deployment belongs in configuration or in a higher layer.
- Optional capabilities are off by default.

## Abstractions at known seams

Don't add an interface that has only one implementation, except at a seam where extension is foreseeable.
A seam qualifies when one of these holds:

- A second implementation is on the roadmap.
- The domain is known to vary between deployments, as authentication and authorization do.
- It sits at a trust boundary or an external-system boundary.

Current seams:

| Seam | First implementation | Expected later |
|---|---|---|
| `authn` | OIDC tokens, scoped tokens, SSH keys | Trusted proxy (mTLS or shared secret) |
| `authz` | Built-in (visibility and token scopes), OpenFGA | Other engines |
| Admission webhooks | HTTP | None planned. External systems implement the contract |
| Object store | S3 | GCS, in-memory for tests |
| Signature verification | SSH | GPG, x509, gitsign |
| Signing (tokens, WAL entries, attestations) | HMAC-SHA-384, ML-DSA-87 + ECDSA P-384 | Any algorithm, selected by key ID |

Write a seam's interface in margit's vocabulary, not in the backend's.
The authorization interface asks whether a subject may perform an action on a resource.
It never exposes OpenFGA tuples, stores or models:

```go
type Authorizer interface {
	Check(ctx context.Context, sub Subject, act Action, res Resource) (bool, error)
}
```

Managing members and teams is a second small interface, implemented only by engines that store relations.
Facts margit owns, such as which organization a repository belongs to, travel in `Resource` and become contextual tuples inside the OpenFGA package.

OpenFGA concepts stay inside the `authz/openfga` package.
Adding a second engine then means adding a package, and callers don't change.

Everything outside these seams uses concrete types until a second implementation actually exists.

## Fail closed

- When authentication, authorization or signature verification can't reach a decision, the answer is deny.
- An error that could lose data is never swallowed.

## Testing

Storage and policy hold data and make security decisions, so they are tested more strictly than anything else.

### Coverage

- Unit tests are mandatory in storage and policy.
- Every exported function, method and type has tests.
  That covers both the success path and every documented error.
- CI reports line coverage per package from the merged unit and e2e runs, but no percentage is a gate.
  Pull requests limited to the forge, web UI, documentation and workflows unrelated to e2e skip storage e2e and conformance tests and report unit coverage when code changes.
  A number can be reached without testing behavior, and the exported-surface rule can't.
- CI fails if an exported function or method under `internal/` or `pkg/` has 0% coverage, outside generated code.
  Coverage counts only a package's own tests, so a package that holds shared test code, such as a contract suite, needs a test of its own.

### Fakes and real servers, no mocks

- Don't use mocks that assert call sequences.
  They test how the code is wired, not what it does, and they break on every refactor.
- Every seam has a fake: a small working implementation, such as the in-memory object store.
- A fake guarantees no more than the weakest real backend.
  The same contract tests run against the fake and against every real backend, so the fake can't drift.
- Integration tests run against real servers started locally: an S3-compatible store that supports conditional writes, OpenFGA and Postgres.
- End-to-end tests drive the real `git` client against a real margit process.

### Faults

- A fault-injecting HTTP proxy sits between margit and the real object store.
  It can drop a response after the store has applied the write, delay requests and return 5xx errors.
  This tests real store semantics together with failures that real servers can't produce on demand.
- The fake object store injects the same faults for fast unit tests.
- Concurrency tests for the WAL, the manifest CAS, leases and GC run many writers through the fault proxy.
  They record each call with its start time, end time and result.
  A call whose reply was lost has an unknown result, because it may or may not have taken effect.
  A linearizability checker verifies the history against a sequential model.
- Crash tests stop a writer at each point on the write path.
  That includes the point after the store applied a write and before its reply arrived.
  After recovery, the state must equal the result of applying every acknowledged push and any subset of the unacknowledged ones, one at a time.
  The order must put each push before every push that started after it was acknowledged.

### Other requirements

- Every test runs with `-race`.
- Parsers at trust boundaries (pkt-line, manifest and WAL decoding, the policy language, attestations) have fuzz tests.
  A daily workflow runs every fuzz target with `just fuzz` and keeps the inputs it finds for the next run.
  The fix for a failing input commits that input under the package's `testdata/fuzz/`.
- A bug fix comes with a test that fails before the fix.
