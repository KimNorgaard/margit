# 0047. Scheduled mutation testing

- Status: accepted
- Date: 2026-12-14
- Feature: Scheduled mutation testing (phase 2), [#72](https://github.com/KimNorgaard/margit/issues/72)

## Context

[Coverage](../principles.md#coverage) says a coverage number can be reached without testing behavior.
Mutation testing measures behavior instead.
It changes one operator in the code at a time and checks that some test fails.
The storage audit's [code assurance](../storage-audit.md#code-assurance) work asks for mutation testing, with a target score, on the packages it reviews line by line.
Issue #72 rules out a CI gate, because runs are slow and some mutants are equivalent, which means no test can kill them.

## Decision

A weekly workflow runs [gremlins](https://github.com/go-gremlins/gremlins) on the audit's packages and reports the score of each one.
The report never fails a check.

### Tool

- gremlins v0.8.0, Apache-2.0.
- The `justfile` runs it as `go run github.com/go-gremlins/gremlins/cmd/gremlins@v0.8.0`, the way it runs buf.
  It doesn't enter `go.mod`, and the Go toolchain checks the module against `sum.golang.org`.
- It uses the default mutators: arithmetic, conditional boundary, conditional negation, increment and decrement, and negation.

### Packages

| Audit area | Packages under `internal/` |
|---|---|
| Object store backends | `objectstore`, `objectstore/s3`, `objectstore/gcs` |
| Commit | `wal`, `manifest` |
| Reconcile and cache | `cache` |
| Signing | `signing` |
| Authentication | `authn`, `authn/oidc`, `authn/token` |
| Authorization | `authz`, `authz/builtin`, `admission`, `admission/policy` |
| Git subprocess boundary | `gitexec`, `transport/hook` |
| Webhooks | `eventbridge` |
| Compaction and GC | `compact`, `checkpoint`, `gc`, `maintenance`, `lease` |

### Recipe and workflow

- `just mutate [packages]` runs gremlins once per package, so each package gets its own score.
  With no arguments it runs the list above.
  It writes one JSON report per package to `mutation/`, which `.gitignore` lists.
- `.github/workflows/mutation.yml` runs `just mutate` on a weekly schedule and on `workflow_dispatch`.
  On pull requests that change the workflow or the recipe, it runs `just mutate internal/wal` only, to check the job in minutes.
  It has `contents: read` and no other permissions, and pins every action by digest, as `fuzz.yml` does.
- The job writes a table to the job summary, with one row per package giving the killed, lived, timed-out, not-covered and skipped counts, the efficacy and the target.
  Each lived mutant follows as a `file:line` and mutator type.
- The JSON reports are uploaded as an artifact.
- The job fails only when gremlins itself fails, such as when a package's tests fail before any mutation.
  The recipe still runs the other packages and exits non-zero at the end, and the summary and artifact steps run unless the job is cancelled.

### Equivalent mutants

A mutant that no test can kill gets a `//nomutant:<type> <reason>` comment on its line, such as `//nomutant:conditionals-boundary n is never 0 here`.
gremlins reports it as `SKIPPED`, so it leaves the score and stays visible in the report.
The reason is required.

### Target score

Efficacy is killed mutants over killed and lived mutants.
The target is 90% for every package, after its equivalent mutants are marked.
The audit measures against the target, and a package under it is a gap for the audit to triage, not a failed check.
The target applies to `objectstore/s3`, `objectstore/gcs` and `gitexec` too.
Their lived mutants sit on lines the unit tests run, so the `e2e` tests don't explain the low scores.

A lived mutant that shows an untested behavior in a security path is filed as an issue with a severity.

### Measured cost

One run of every package above took 12 minutes on a 12-core arm64 Mac, with gremlins' default of one worker per CPU.
The `wal` run took 82 seconds, for 70 killed, 2 lived and 2 timed out.
Efficacy ranged from 60% (`gitexec`) to 100% (`authz`, `manifest` and others).
A `ubuntu-latest` runner has 4 CPUs, so a run there is estimated at 40 to 60 minutes (unverified).
The job runs as one job with a 120-minute timeout.
It splits into a matrix by package if it exceeds that.

## Alternatives

- **go-mutesting (`avito-tech` fork).**
  Its last release was v2.3.1 in December 2025.
  It marks equivalent mutants by MD5 checksum in a separate file, and its README says a change to the source changes every checksum.
  The original `zimmski/go-mutesting` has had no release since 2021.
- **ooze.**
  It runs as a Go test, so it would enter `go.mod`.
- **A CI gate on the target.**
  Issue #72 rules it out, and a gate would fail on equivalent mutants nobody has marked yet.
- **An issue opened by the workflow for each lived mutant.**
  It needs `issues: write`, and most lived mutants in a first run are equivalent or low value, so a human triages them instead.
- **Mutants against the `e2e` tests on the schedule.**
  The job would need MinIO, fake-gcs-server and the other servers `just up` starts, and every mutant would run the slow suite.
- **A daily schedule like `fuzz.yml`.**
  Fuzzing finds new inputs on every run, while mutation results change only when code or tests change.

## Consequences

- A new tool runs in CI.
  It enters no module and holds no secrets.
- No storage format, protocol or contract changes, and nothing is breaking.
- Contributors may add `//nomutant:` comments with a reason to the packages above.
- The first run will list lived mutants that are not findings by themselves.
  Each one is either marked equivalent, killed by a new test, or filed as an issue.
- Tests:
    - The workflow's pull request run checks that the recipe, the summary and the artifact work.
    - A `workflow_dispatch` run on the merged workflow measures the full run's time on `ubuntu-latest`.
