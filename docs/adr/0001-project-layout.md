# 0001. Project layout

- Status: accepted, the Storage API types as protobuf in `pkg/api/` superseded by [0038](0038-storage-api-openapi.md), the gosec suppression syntax superseded by [0085](0085-gosec-exceptions.md), the rules that the store and the forge never share internal packages and that forge packages never import store packages, only for imports of `internal/metrics` by `cmd/margit-forge`, superseded by [0129](0129-forge-metrics-listener.md), and only for imports of `internal/tracing` by `cmd/margit-forge`, superseded by [0130](0130-optional-request-tracing.md), shared server configuration parsing superseded by [0142](0142-server-configuration-files.md)
- Date: 2026-12-10
- Feature: Project foundations (phase 0)

## Context

margit has a CLI, a store server and, from phase 5, a forge server.
The store and the forge share contracts but never internal packages
([principles](../principles.md#loose-coupling)).
Interfaces exist only at the seams listed in the principles.
We need a layout that keeps these boundaries before any Go code is written.

## Decision

One Go module, `github.com/KimNorgaard/margit`.

### Binaries

| Path | What it is |
|---|---|
| `cmd/margit` | The CLI. |
| `cmd/margit-store` | The store server. Also runs as the git hook with `margit-store hook <name>`. |
| `cmd/margit-forge` | The forge server. Created in phase 5. |

The CLI is a separate binary so it doesn't carry server dependencies.

### Packages

```text
cmd/<binary>/             wiring only
internal/transport/<t>/   smarthttp, storageapi, hook
internal/usecases/<u>/    one package per use case, such as receivepush or createrepo
internal/<pkg>/           wal, manifest, gitexec, cache, eventbridge, signing, ...
internal/<seam>/          objectstore, authn, authz, admission
internal/<seam>/<impl>/   objectstore/s3, objectstore/fake, authz/builtin, authz/openfga
pkg/api/                  protobuf types: WAL entries, events, admission, Storage API
pkg/client/               Storage API client
```

Imports only go down this list:

1. `cmd`
1. `internal/transport`
1. `internal/usecases`
1. other `internal` packages and seams
1. `pkg`

Rules:

- A seam package defines its interface once.
  Its implementations live in subpackages.
- Use cases depend on concrete packages, and on interfaces only at seams.
- Only `main` picks implementations and wires them together.
- `pkg/` holds only the contracts.
  It never imports `internal/`.
- Forge packages never import store packages.
  The forge uses `pkg/client`.

depguard in `.golangci.yaml` enforces the import rules.

### Build

A `justfile` with these recipes:

| Recipe | Does |
|---|---|
| `build` | Builds every binary into `bin/`. |
| `run name *args` | Runs one binary. |
| `test` | Runs tests with fakes. |
| `race` | Runs tests with `-race`. |
| `e2e` | Runs tests tagged `e2e` against real servers. |
| `up`, `down` | Starts and stops the local test servers. |
| `lint` | Runs golangci-lint, including gosec. |
| `vuln` | Runs govulncheck. |
| `fmt` | Formats the code. |

gosec runs only through golangci-lint, so suppressions use one syntax, `//nolint:gosec`, and nolintlint checks them.
govulncheck runs separately because golangci-lint doesn't include it.
CI pins both tool versions.
`release` is added when there is something to release.

## Alternatives

- **One module per binary.**
  Gives hard boundaries, but needs `go.work` and versioned contracts between modules.
  depguard gives the same boundaries in one module.
- **CLI and server in one binary.**
  Users would install S3, OpenFGA and git exec code to run a CLI.
- **A separate hook binary.**
  One more artifact to build and version.
  The hook mode is a few lines in `margit-store`.
- **Interfaces for every use case dependency.**
  Rejected by the principles.
  Tests use fakes at the seams.

## Consequences

- Moving a package across a layer is a visible change to the depguard rules.
- Everything in `pkg/` is a public promise.
  It stays small until 1.0.
- A seam interface is defined in the seam package, not by each consumer.
  This is an exception to the consumer-defined interface rule, limited to the listed seams.
- No format or contract changes.
- Tested by `just lint` and `just vuln` in CI.
