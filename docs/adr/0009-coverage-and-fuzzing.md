# 0009. Coverage report and continuous fuzzing

- Status: accepted, keeping Go's fuzz cache between runs with `actions/cache` in "Fuzzing" superseded by [0096](0096-fuzz-corpus-artifact.md)
- Date: 2026-12-10
- Feature: Coverage report and continuous fuzzing (phase 1), [#71](https://github.com/KimNorgaard/margit/issues/71)

## Context

[Testing](../principles.md#testing) says line coverage is reported in CI, and that every exported function, method and type in storage and policy has tests.
CI doesn't report coverage, and nothing checks the exported-function rule, so only reviewers enforce it.
The same section requires fuzz tests for parsers at trust boundaries.
A Go fuzz target only replays its seed inputs in `go test`, and nothing runs `go test -fuzz`.
Some exported functions are reached only by e2e tests, such as everything in `internal/objectstore/s3`, so a report from unit tests alone shows them as untested.

## Decision

### Coverage

The `race` and `e2e` recipes write text coverage profiles:

```sh
go test -race -coverprofile=coverage/unit.out ./...
go test -race -tags e2e -coverprofile=coverage/e2e.out ./...
```

Each run overwrites its profile.
A profile lists every package in `./...`, so a package with no tests shows its functions at 0%.

A new recipe, `just cover`, does three things:

1. It concatenates the profiles that exist into `coverage/cover.out`, keeping the first `mode:` line.
   `go tool cover` sums the counts of blocks that appear in more than one profile.
1. It prints the coverage of each package, computed from `coverage/cover.out`.
1. It fails if an exported function or method under `internal/` or `pkg/` has 0% coverage.
   It reads `go tool cover -func` and skips generated files (`*.pb.go`).

`coverage/` is in `.gitignore`.
Once tests start a real margit process, that binary is built with `go build -cover -covermode=atomic`, so its counters use the same mode as `-race`.
It writes to a directory set in `GOCOVERDIR`, and `go tool covdata textfmt` turns that directory into a third profile.

In `ci.yml`, the `race` and `e2e` jobs upload their profile with `actions/upload-artifact`.
A new `coverage` job needs both jobs.
It downloads the two profiles, runs `just cover`, and writes the per-package report to `$GITHUB_STEP_SUMMARY`.
No percentage is a gate.

### Fuzzing

A new recipe, `just fuzz time="1m"`, finds every target with `go test -list '^Fuzz'` in each package.
It runs each target with `go test -run '^$' -fuzz "^Name$" -fuzztime "$time"`, because `-fuzz` takes one target in one package per run.
It runs every target, then fails if any of them failed.
New targets are picked up without changes to the recipe or the workflow.

A new workflow, `fuzz.yml`, runs `just fuzz 5m` daily on `main` and on `workflow_dispatch`.
It also runs on pull requests that change `fuzz.yml`, so a change to the workflow is tested before it merges.
`actions/cache` keeps Go's fuzz cache, `$(go env GOCACHE)/fuzz`, between runs.
Cache keys are immutable, so the key is `fuzz-<run id>` with the restore prefix `fuzz-`.
Each run restores the newest cache and saves a new one, and continues from the inputs the previous runs found.
`setup-go` caching is off in `fuzz.yml`, so the two caches don't overlap.
When a target fails, Go writes the input under the package's `testdata/fuzz/`.
The job then fails and uploads `testdata/fuzz/` as an artifact.
The fix commits that input, so the regular test run replays it from then on.
That follows the rule that a bug fix comes with a failing test.

## Alternatives

- **A coverage percentage as a gate.**
  [Testing](../principles.md#testing) rejects it, because a number can be reached without testing behavior.
- **Gate only a list of storage and policy packages.**
  A new package is unchecked until someone adds it to the list.
  Gating all of `internal/` and `pkg/` covers new packages by default.
- **Binary coverage with `-test.gocoverdir` and `go tool covdata`.**
  A package that has no tests and that no tested package imports writes no coverage data, so the gate can't see it.
- **Codecov or Coveralls.**
  A third-party service and action, for a report the step summary already shows.
- **ClusterFuzzLite or OSS-Fuzz.**
  ClusterFuzzLite needs actions outside the allowlist, and OSS-Fuzz needs an accepted project.
  Both run the same native Go targets.
- **Fuzz on every pull request.**
  Adds minutes to every run.
  Seed inputs and committed crashers already run in `just race`.
- **Commit crashers from the workflow.**
  Needs `contents: write`, against the read-only token in [ADR 0002](0002-ci.md).

## Consequences

- `coverage` becomes a required check next to `lint`, `race` and `vuln`.
- `docs/principles.md` states the 0% gate and the fuzz workflow, in the implementation change.
- The gate proves a function was called, not that its error paths were tested.
  Reviewers still check those.
- Exported types without methods produce no coverage lines, so the gate doesn't see them.
- `just cover` run locally after `just race` alone fails on functions that only e2e tests reach.
- The repository has no fuzz targets yet.
  They arrive with the parsers, starting with [#10](https://github.com/KimNorgaard/margit/issues/10).
- No format or contract changes, and nothing breaking.
- Tests:
    - A spike on `main` with Go 1.27 found no exported function at 0% in the merged unit and e2e coverage.
      A second spike showed that a text profile lists an untested package at 0% and that concatenated profiles sum their counts.
    - The pull request that adds the gate shows it failing on a test-only exported function with no test, then removes that function.
    - The pull request that adds `fuzz.yml` runs it on a temporary target that fails, and checks the uploaded artifact.
