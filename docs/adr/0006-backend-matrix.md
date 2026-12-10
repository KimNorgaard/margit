# 0006. Backend matrix on storage pull requests

- Status: proposed
- Date: 2026-12-10
- Feature: Project foundations (phase 0), [#7](https://github.com/KimNorgaard/margit/issues/7)

## Context

[ADR 0004](0004-object-store.md) runs the e2e suite against SeaweedFS and RustFS in a weekly CI job.
The images in `compose.yaml` are pinned by digest, so the servers don't change between two weekly runs.
What can break the suite on them is a change in the repository: margit's code, its dependencies, the recipes or a digest bump.
A weekly job finds such a break up to a week after it merged.
This ADR replaces the weekly job in ADR 0004, and the rest of ADR 0004 stands.

## Decision

A new workflow, `.github/workflows/backends.yml`, runs `just e2e` against SeaweedFS and RustFS, one matrix job per backend.
Each job starts its server with `docker compose --profile backends up --wait` and sets `MARGIT_TEST_S3_ENDPOINT`.

It runs on pull requests and on pushes to `main` that change one of these paths:

- `internal/objectstore/**`
- `internal/faultproxy/**`
- `compose.yaml`
- `justfile`
- `go.mod` and `go.sum`, which pin aws-sdk-go-v2
- `.github/workflows/backends.yml`

It can also be started by hand with `workflow_dispatch`.

Both servers are `compose.yaml` services behind the `backends` profile, so `just up` still starts only versitygw.
Their images are pinned as `tag@sha256`, and Dependabot's `docker-compose` updates bump them in a pull request that this workflow runs on.

The jobs aren't required checks.
A required check that a path filter skips stays pending and blocks the merge.
A failure shows on the pull request, and the person merging it decides.

## Alternatives

- **Weekly, as in ADR 0004.**
  It finds a break after the merge, not before.
- **Every pull request.**
  RustFS adds about 12 seconds and SeaweedFS about a minute (measured locally), for changes that can't affect the result.
- **A required gate job.**
  A job that always runs and checks the backend jobs' results can be a required check.
  It adds a change-detection job and a gate job to every pull request, and only one person merges today.
  It can be added if the backend jobs need to block merges.

## Consequences

- A change that relies on versitygw-only behavior shows a failing check before it merges.
- A pull request that touches the paths above waits about a minute longer.
- A change outside the paths that breaks a backend is caught only by a manual run.
- Not breaking.
  No format or contract changes.
- The pull request that adds the workflow tests its `pull_request` trigger.
  `workflow_dispatch` can only be tested once the workflow is on `main`.
