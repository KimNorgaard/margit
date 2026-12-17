# Contributing

margit is under development.
Read [docs/principles.md](docs/principles.md) and [docs/architecture.md](docs/architecture.md) before starting on anything.

## Scope

Feature pull requests are accepted only for features listed in [docs/features.md](docs/features.md).
Bug fixes, documentation, dependency updates and upkeep of existing code and CI need no row.
New tools, workflows and capabilities do.
To propose a new feature, open an issue first.
If it is accepted, it goes into `features.md` before any code is written.

Each feature in `features.md` has an issue, linked in its row.
Adding a row means opening its issue in the same change.
The issue's milestone is the row's phase.
Status lives only in the [margit project](https://github.com/users/KimNorgaard/projects/2): Backlog, ADR, Ready, In progress and Done.
The project holds only these features.
Other issues, such as audit and review findings, are plain issues with no project item and no phase milestone.
A feature pull request says `Part of #N` for its feature's issue, and the last one says `Closes #N`.
Other pull requests reference their issue, if they have one.

## Architecture decision records

Implementation of a feature starts only after its ADR is accepted.

1. Copy [docs/adr/0000-template.md](docs/adr/0000-template.md) to `docs/adr/NNNN-short-title.md`, using the next free number.
1. Open a pull request that contains only the ADR, with status `proposed`.
1. Once it is reviewed and merged as `accepted`, implementation pull requests can start.
   Each one links the ADR.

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

## Sign-off

Every commit carries a `Signed-off-by` line that matches its author.
It certifies the [Developer Certificate of Origin](https://developercertificate.org/), which says you have the right to submit the change under the project's license.
Add it with `git commit -s`.
A check on each pull request rejects commits without it.

Commits must also be signed (`git commit -S`), which proves who made them.

## AI-assisted contributions

AI tools are welcome, but a human stays in the loop.

- You have read and understood every line you submit, and you can explain and defend it in review.
- This matters most in storage and policy: the WAL, conditional writes, GC, admission, authorization and signing.
  Subtle bugs in these areas lose data or open security holes.
- Use AI critically, as a sparring partner.
  It works best for people who can already read code and judge what it produces.

## Tests

The rules are in [docs/principles.md](docs/principles.md#testing).

- `just race` runs the unit tests with the race detector.
- `just up` and `just e2e` run the tests against real servers.
  Run them when you change a path in the `paths` list of `.github/workflows/backends.yml`.
  versitygw keeps its objects in the container's `/tmp`, which must not be on btrfs, the default filesystem on Fedora.
  There `ConcurrentReaders` fails intermittently, because versitygw's LIST can miss an object while it is replaced ([Spec 2](docs/spec/02-object-store.md#72-tested-backends)).
  colima's VM uses ext4, and the test passes on the GitHub runners.
  On btrfs, give the service `tmpfs: [/tmp]`.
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
