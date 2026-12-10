# Contributing

margit is in the design phase.
Read [docs/principles.md](docs/principles.md) and [docs/architecture.md](docs/architecture.md) before starting on anything.

## Scope

Pull requests are accepted only for features listed in [docs/features.md](docs/features.md).
To propose a new feature, open an issue first.
If it is accepted, it goes into `features.md` before any code is written.

## Architecture decision records

Implementation of a feature starts only after its ADR is accepted.

1. Copy [docs/adr/0000-template.md](docs/adr/0000-template.md) to `docs/adr/NNNN-short-title.md`, using the next free number.
2. Open a pull request that contains only the ADR, with status `proposed`.
3. Once it is reviewed and merged as `accepted`, implementation pull requests can start.
   Each one links the ADR.

An ADR is never edited after it is accepted, except to set its status to superseded.
A changed decision gets a new ADR that supersedes the old one.

Write ADRs for technical readers who weren't in the discussion.
Keep them short: one screen, two at most.
Use short sentences and plain words, and cut anything the reader doesn't need.
The full rules are in [.claude/skills/adr/SKILL.md](.claude/skills/adr/SKILL.md).

## Small changes

- One pull request makes one change.
- A reviewer should be able to read and understand it in one sitting.
- Split large features into a series of small pull requests that each build and pass tests on their own.
- Keep refactoring and behavior changes in separate pull requests.

Large pull requests will be closed without review.

## AI-assisted contributions

AI tools are welcome, but a human stays in the loop.

- You have read and understood every line you submit, and you can explain and defend it in review.
- This matters most in storage and policy: the WAL, conditional writes, GC, admission, authorization and signing.
  Subtle bugs in these areas lose data or open security holes.
- Use AI critically, as a sparring partner.
  It works best for people who can already read code and judge what it produces.

## Tests

The rules are in [docs/principles.md](docs/principles.md#testing).
In short:

- Every exported function, method and type in storage and policy has tests.
- Use fakes and real servers, not mocks.
- Run tests with `-race`.
- A bug fix comes with a test that fails without the fix.

## Documentation

Markdown files use [semantic line breaks](https://sembr.org/), one sentence per line.
