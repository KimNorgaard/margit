# AGENTS.md

Instructions for AI coding agents working on margit.
Human contributors follow [CONTRIBUTING.md](CONTRIBUTING.md), and its rules apply to agents too.

## Before changing anything

- Read [docs/principles.md](docs/principles.md), [docs/architecture.md](docs/architecture.md) and [docs/features.md](docs/features.md).
- Work only on features listed in `docs/features.md`.
  If a task needs something that isn't there, stop and ask.
- Don't start implementing a feature until it has an accepted ADR in `docs/adr/`.
  If there isn't one, write the ADR with the `adr` skill (`.agents/skills/adr/SKILL.md`) as a separate change and stop there.
- Name the feature's issue in every pull request, with `Part of #N` or, in the last one, `Closes #N`.
- Move the issue in the [margit project](https://github.com/users/KimNorgaard/projects/2) to ADR when you start an ADR, and to In progress when you start implementing.
- Follow the accepted ADR.
  If the implementation needs to diverge from it, stop and ask.
  Don't edit an accepted ADR, except to mark it superseded.
- [docs/prior-art.md](docs/prior-art.md) lists bugs from similar projects.
  Check it before touching the WAL, conditional writes, GC, leases or event delivery.

## Changes

- Keep each change small enough for a human to review in one sitting.
- Don't mix refactoring with behavior changes.
- A change to a storage invariant or a policy rule updates `docs/architecture.md` in the same change.
- Never weaken a storage invariant or a fail-closed rule to make a test pass.
- Commit with `git commit -s`, and only when the human you work for asks.
  The sign-off is their certification of the DCO, not yours.

## Code

- Follow the Go rules in `docs/principles.md`: standard library first, small consumer-defined interfaces, explicit wiring, wrapped errors.
- Add an interface only at a seam listed in `docs/principles.md`.
- Comments explain why, not what.

## Tests

- Every exported function, method and type in storage and policy has tests.
- Use fakes and real servers, never mocks.
- Run `go test -race ./...` before declaring a change done.
- A bug fix includes a test that fails without the fix.
- Every parser at a trust boundary has a fuzz target.
  `docs/principles.md` lists the parsers.

## Review

Review every change before opening a pull request, with the `review` skill (`.agents/skills/review/SKILL.md`).
The changed paths decide the class.
If in doubt, pick the higher class.

| Class | Changes | Review |
|---|---|---|
| Trivial | Only typos, formatting or comments | None |
| Design | `docs/adr/`, `docs/architecture.md`, `docs/principles.md`, `docs/features.md`, `AGENTS.md`, `CONTRIBUTING.md`, `.agents/skills/` | Large model |
| Standard | Everything else | Small model, large model above 300 changed lines |
| Critical | Storage and policy internals, `pkg/api/`, `.github/`, `.golangci.yaml`, `go.mod` | Large model, always |

- The reviewer starts from a fresh context, with the diff, the ADR and the checklist, and without your reasoning.
  Use a different model family from your own when one is available.
- Check every finding against the code or a test before acting on it.
  Say why when you reject one.
- Put one line in the pull request description, such as `Review: critical, large model, 2 fixed, 1 rejected`.
- The review doesn't replace the human review.

## Brand

- `docs/brand/source/build_logo.py` generates every file under `docs/brand/svg/`, `docs/brand/png/` and `docs/brand/favicon/`.
  Don't edit those files by hand.
- To change the logo, edit the constants in the script and run `python3 docs/brand/source/build_logo.py`.
  It needs `rsvg-convert` (librsvg) and Pillow.
- Commit the script change and the regenerated files together.
  Other `rsvg-convert` versions write PNGs and `favicon.ico` with different bytes, so don't commit those unless the logo itself changed.
- Follow the usage rules in [docs/brand/BRAND.md](docs/brand/BRAND.md).

## Writing

- Markdown uses [semantic line breaks](https://sembr.org/): one sentence per line.
  Continuation lines in a list item are indented to the item's text.
- Write plainly, in the style of an engineering design doc.
  No marketing language and no filler.
