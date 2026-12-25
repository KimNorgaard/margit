# 0096. Fuzz corpus in a workflow artifact

- Status: accepted
- Date: 2026-12-25
- Feature: Coverage report and continuous fuzzing, [#71](https://github.com/KimNorgaard/margit/issues/71)
- Supersedes: in "Fuzzing" in [0009](0009-coverage-and-fuzzing.md), keeping Go's fuzz cache between runs with `actions/cache`

## Context

Each daily fuzz run should continue from the inputs that earlier runs found, which are called the corpus.
[ADR 0009](0009-coverage-and-fuzzing.md#fuzzing) keeps the corpus in the Actions cache.
GitHub evicts the least recently used caches when a repository has more than 10 GB of them.
The Go build caches for tests and lint take about 1.2 GB for each commit on `main` that saves them, so a day with many commits fills the limit.
The scheduled runs on 2026-12-23, 2026-12-24 and 2026-12-25 found no cache and started from the committed seeds only.

## Decision

`fuzz.yml` keeps the corpus in a workflow artifact named `fuzz-corpus`, with a retention of 90 days.
Eviction from the cache doesn't affect artifacts.

| Step | Job | What it does |
|---|---|---|
| Restore | each `fuzz` job | Downloads the newest unexpired `fuzz-corpus` artifact that a run on `main` of this repository uploaded |
| Hand over | each `fuzz` job | Uploads its corpus as `fuzz-corpus-<job index>`, with a retention of 1 day, as today |
| Save | `corpus` | Merges the corpora of the `fuzz` jobs and uploads the result as `fuzz-corpus` |

- The restore step finds the artifact with the GitHub REST API and downloads it with `gh`.
  It compares the branch and the repository ID of the run that uploaded the artifact, because a fork can also have a branch named `main`.
- If there is no such artifact, the job logs a warning and starts from the committed seeds.
- If the API call or the download fails, the job fails.
  It then uploads no corpus.
- If no `fuzz` job uploads a corpus, the `corpus` job uploads nothing, and the previous artifact stays the newest.
- The `fuzz` jobs get `actions: read` in addition to `contents: read`.
- A run on a pull request restores the corpus from `main`.
  Runs on `main` never restore what a pull request uploaded.

The rest of ADR 0009 stays in force.

## Alternatives

- **Delete old Go build caches after each save.**
  The job needs `actions: write`, and the corpus is still evicted if other caches grow.
- **Read the cache more often, so that it isn't the least recently used.**
  Needs another scheduled workflow, and a burst of commits between two reads still evicts it.
- **Pay for a larger cache limit.**
  It moves the limit but keeps the eviction.
- **Commit the corpus to the repository or to a branch.**
  Needs `contents: write`, against the read-only token in [ADR 0002](0002-ci.md).
  The corpus has about 19,000 files.
- **Keep the corpus in an object storage bucket.**
  Needs a credential in CI for data that GitHub can hold.

## Consequences

- Commits on `main` no longer affect whether a fuzz run finds its corpus.
- The corpus is lost if no run on `main` uploads one for 90 days.
- The merged corpus was about 8 MB zipped on 2026-12-25, so 90 days of daily runs hold about 700 MB at that size.
  The corpus grows with each run, and its final size is unknown.
- The repository is public, so others can download the corpus.
  Failing inputs are already uploaded as artifacts, so this exposes nothing new in kind.
- `docs/principles.md` says that the workflow keeps the corpus, in the implementation change.
- No format or contract of margit changes, and nothing is breaking.
- The first run on `main` starts from the committed seeds, because no artifact exists yet.
- Tests:
    - The pull request that changes `fuzz.yml` runs the workflow, which covers the start without an artifact, the merge and the upload.
    - The restore is checked on the second run on `main`, whose log shows the ID of the run it restored from.
- When this ADR is accepted, the status of ADR 0009 names the superseded part.
