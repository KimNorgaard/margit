# AGENTS.md

Instructions for AI coding agents working on margit.
Human contributors follow [CONTRIBUTING.md](CONTRIBUTING.md), and its rules apply to agents too.

## Before changing anything

- Read [docs/principles.md](docs/principles.md), [docs/architecture.md](docs/architecture.md) and [docs/features.md](docs/features.md).
- Work only on features listed in `docs/features.md`.
  If a task needs something that isn't there, stop and ask.
- Don't start implementing a feature until it has an accepted ADR in `docs/adr/`.
  If there isn't one, write the ADR with the `adr` skill (`.claude/skills/adr/SKILL.md`) as a separate change and stop there.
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

## Writing

- Markdown uses [semantic line breaks](https://sembr.org/): one sentence per line.
  Continuation lines in a list item are indented to the item's text.
- Write plainly, in the style of an engineering design doc.
  No marketing language and no filler.
