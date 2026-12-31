# Contributing

margit is under development.
Read [docs/principles.md](docs/principles.md) and [docs/concepts/architecture.md](docs/concepts/architecture.md) before starting on anything.
The [quick start](docs/tutorials/quickstart.md) runs a development server from your checkout.

## Scope

Feature pull requests are accepted only for features listed in [docs/features.md](docs/features.md).
Bug fixes, documentation, dependency updates and upkeep of existing code and CI need no row.
New tools, workflows and capabilities do.
To propose a new feature, open an issue first.
If it is accepted, it goes into `features.md` before any code is written.

Each feature in `features.md` has an issue, linked in its row.
Adding a row means opening its issue in the same change.
The issue's milestone matches the row in the feature list.
Status lives only in the [margit project](https://github.com/users/KimNorgaard/projects/2): Backlog, ADR, Ready, In progress and Done.
The project holds only these features.
Other issues, such as audit and review findings, are plain issues with no project item and no feature milestone.
A feature pull request says `Part of #N` for its feature's issue, and the last one says `Closes #N`.
Other pull requests reference their issue, if they have one.

## Architecture decision records

### When an ADR is required

Write an ADR when a change makes or revises an architectural decision.
One decision can cover several features, as in [ADR 0053](docs/adr/0053-ci-drift-checks.md).
A bug fix or audit finding can also require a decision, as in [ADR 0065](docs/adr/0065-cache-lock-waits.md).

Write an ADR before you:

- Introduce or change a storage invariant, persistent format, bucket layout or guarantee about consistency, durability, recovery or availability.
- Define or change authentication, authorization, trust boundaries, cryptography, key management, approval validity or policy enforcement.
- Break a public contract or change a decision in an accepted ADR.
- Establish a subsystem boundary, introduce a major infrastructure dependency or choose a foundational technology such as the UI framework.

For other changes, consider what a future maintainer needs to know to change the design safely.
Record the decision if reversing it would require a migration or coordinated changes across subsystems.

An implementation that follows established decisions can proceed without a new ADR.
Examples include a repository history view, a CLI command that calls an existing API, a compatible endpoint following existing conventions and a fix that restores documented behavior.
For example, deciding whether approvals survive a rebase requires an ADR.
Displaying the resulting approval state does not.

### From issue to implementation

Record the scope, acceptance criteria and applicable decisions in the feature issue.
An approved issue with no outstanding architectural decision moves from Backlog to Ready.
Record local implementation choices in the pull request.

If a decision is needed, move any affected features to ADR.
For all changes that require an ADR, including fixes and audit findings, follow these steps:

1. Copy [docs/adr/0000-template.md](docs/adr/0000-template.md) to `docs/adr/NNNN-short-title.md`, using the next free number.
1. Open a pull request that contains only the ADR, with status `proposed`.
1. Wait until all required decisions are accepted and merged before starting implementation.
   Move any approved features they cover to Ready.
   Link the applicable ADRs in implementation pull requests.

Move the feature to In progress when implementation starts and Done when the last pull request merges.
If implementation reveals a new architectural decision, pause the affected work and return the feature to ADR.
Both paths have the same review, testing, specification and traceability requirements.

An ADR is never edited after it is accepted, except to set its status to superseded.
A changed decision gets a new ADR that supersedes the old one.

Write ADRs for technical readers who weren't in the discussion.
Keep them short: one screen, two at most.
Use short sentences and plain words, and cut anything the reader doesn't need.
The full rules are in [.agents/skills/adr/SKILL.md](.agents/skills/adr/SKILL.md).

## Small changes

- One pull request makes one change.
- A reviewer should be able to read and understand it in one sitting.
- Split large features into a series of small pull requests that each build and pass tests on their own.
- Keep refactoring and behavior changes in separate pull requests.

Large pull requests will be closed without review.

## Commits and pull requests

Keep messages short and to the point.
The diff shows what changed, so the message only adds what the diff can't.

- Commit messages follow [Conventional Commits](https://www.conventionalcommits.org/): `type(scope): summary`.
  For example `fix(wal): read manifest back after a timeout` or `docs(adr): propose 0002 object store fake`.
- Use the types `feat`, `fix`, `docs`, `test`, `refactor`, `build`, `ci` and `chore`.
- Write the summary in the imperative and in lower case, with no period, in 72 characters or less.
- Add a body only when the reason for the change isn't obvious.
  A few lines at most.
- The pull request title is the squash commit message and uses the same format.
- A breaking change has `!` after the type or scope.
  A breaking change, or any other change that needs an operator to act on upgrade, adds an entry under Unreleased in [CHANGELOG.md](CHANGELOG.md) in the same pull request.
  The entry says who is affected and what to do.
- The pull request description says what changes and why in one to three sentences, links the ADR if there is one, and says how it was tested.
  Don't list every file or repeat the diff.

### Before merging

A pull request merges only after a successful CodeQL analysis of the reviewed head commit.
Read the results and the code scanning alerts even when every check is green.
Enter the pull request number at the `read` prompt.

```sh
read -r pr
head=$(gh pr view "$pr" --json headRefOid --jq .headRefOid)
echo "$head"
gh api --paginate "repos/{owner}/{repo}/commits/$head/check-runs" \
  --jq '.check_runs[] | select(.name | test("CodeQL|Analyze")) | [.name, .status, .conclusion, .output.title] | @tsv'
gh api --paginate "repos/{owner}/{repo}/code-scanning/alerts?pr=$pr&per_page=100" \
  --jq '.[] | [.state, .tool.name, .rule.id, .html_url] | @tsv'
```

1. Check that the printed commit is the one that was reviewed.
   If it isn't, review the new commit first.
1. Check that the `CodeQL` run and every `Analyze` run are listed as `completed` and `success`.
   Don't merge if one is missing, skipped, cancelled or failed, or if a request fails.
1. The only exception is when default setup gives no result at all, for example on a pull request from a fork.
   A maintainer then runs an equivalent CodeQL scan of the reviewed commit before merging.
   Use trusted configuration from `main` in an isolated environment without secrets or credentials.
   Never push the contributor's workflows to this repository to get a scan.
   The scan must succeed, and its commit and result go in the pull request.
   Handle its findings like the alerts below.
1. Read every alert that isn't also open on `main`, whatever its severity, including dismissed ones.
1. Fix each real alert, and search for the same pattern elsewhere.
   Dismiss a false positive on GitHub with the reason.
1. Merge with `gh pr merge "$pr" --squash --match-head-commit "$head"`, and repeat these steps after a new push.

## Sign-off

Every commit carries a `Signed-off-by` line that matches its author.
It certifies the [Developer Certificate of Origin](https://developercertificate.org/), which says you have the right to submit the change under the project's license.
Add it with `git commit -s`.
A check on each pull request rejects commits without it.

Commits must also be signed (`git commit -S`), which proves who made them.

## AI-assisted contributions

AI tools are welcome, and most of margit is [written with them](README.md#use-of-ai).

- Core parts need a human in the loop: the whole storage layer, authentication, admission, authorization and signing.
  The storage layer includes the WAL, conditional writes, compaction, GC, the cache and the object store backends.
  Subtle bugs in these areas lose data or open security holes.
  Read and understand every line you submit there, and be ready to explain and defend it in review.
- Elsewhere, you are still responsible for what you submit.
  Know what the change does and test it.
- Use AI critically, as a sparring partner.
  It works best for people who can already read code and judge what it produces.

## Tests

The rules are in [docs/principles.md](docs/principles.md#testing).

- `just race` runs the unit tests with the race detector.
  To include the forge database tests, set `MARGIT_TEST_POSTGRES_DSN` to a disposable PostgreSQL server with a role that can create databases.
  Each test creates and drops its own database.
  CI runs these tests on PostgreSQL 17.
- `just up` and `just e2e` run the tests against real servers.
  Run them when you change a path in the `paths` list of `.github/workflows/backends.yml`.
  versitygw keeps its objects in a Docker volume at `/tmp`, which must not be on btrfs, the default filesystem on Fedora.
  There `ConcurrentReaders` fails intermittently, because versitygw's LIST can miss an object while it is replaced ([Spec 2](docs/spec/02-object-store.md#72-tested-backends)).
  colima's VM uses ext4, and the test passes on the GitHub runners.
  On btrfs, replace the service's `/tmp` volume with `tmpfs: [/tmp]`, which loses the objects when the container stops.
- The tests of a full cache disk need a filesystem of about 64 MiB, and skip unless `MARGIT_TEST_SMALL_DISK` names its mount point.
  CI mounts one.

  ```sh
  # macOS
  diskutil erasevolume HFS+ margitsmall $(hdiutil attach -nomount ram://131072)
  MARGIT_TEST_SMALL_DISK=/Volumes/margitsmall go test -count=1 -tags e2e -run TestFullDisk ./cmd/margit-store

  # Linux
  sudo mount -t tmpfs -o size=64m,mode=1777 tmpfs /mnt
  MARGIT_TEST_SMALL_DISK=/mnt go test -count=1 -tags e2e -run TestFullDisk ./cmd/margit-store
  ```

- The GCS store's tests run against a real bucket when `MARGIT_TEST_GCS_BUCKET` names one, with your Application Default Credentials.
  They delete every object in it, so use a bucket made for this, with `test` as a word in its name, such as `margit-test`.
  `ListPaging` alone sends about 1,000 requests and leaves 1,001 objects, which the next run deletes.

  ```sh
  MARGIT_TEST_GCS_BUCKET=<bucket> go test -count=1 -tags e2e -v -skip TestContract/ListPaging ./internal/objectstore/gcs
  ```

## Documentation

Markdown files use [semantic line breaks](https://sembr.org/), one sentence per line.
