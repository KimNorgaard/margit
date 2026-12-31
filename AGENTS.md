# AGENTS.md

Instructions for AI coding agents working on margit.
Human contributors follow [CONTRIBUTING.md](CONTRIBUTING.md), and its rules apply to agents too.

## Before changing anything

- Read [docs/principles.md](docs/principles.md) and [docs/features.md](docs/features.md).
  Read [docs/concepts/architecture.md](docs/concepts/architecture.md) and [docs/concepts/storage.md](docs/concepts/storage.md) too when the change touches Go code, an ADR or a design doc.
  Read [docs/planned-design.md](docs/planned-design.md) when you start a feature that isn't built yet.
  A trivial change (typos, formatting, comments) needs none of them.
- Work only on features listed in `docs/features.md`, and that includes writing their ADRs.
  If a task needs a feature that isn't there, stop and ask.
  Bug fixes, documentation, dependency updates and upkeep of existing code and CI need no row.
  New tools, workflows and capabilities do.
- Apply [When an ADR is required](CONTRIBUTING.md#when-an-adr-is-required) to features, fixes and audit findings.
  If a required decision is missing, write the ADR with the `adr` skill (`.agents/skills/adr/SKILL.md`) as a separate change and stop until it is accepted.
  If no new decision is needed, implement the approved feature from its issue and record local choices in the pull request.
- Name the feature's issue in every feature pull request, with `Part of #N` or, in the last one, `Closes #N`.
  Other pull requests reference their issue with `#N`, or `Closes #N` if they resolve it, when they have one.
- Follow [From issue to implementation](CONTRIBUTING.md#from-issue-to-implementation) in the [margit project](https://github.com/users/KimNorgaard/projects/2).
  Skip ADR when no decision is outstanding.
  Move the feature to In progress when implementation starts.
  If you can't access the project, ask the human to move it.
  The project holds only the features in `docs/features.md`.
  Other issues, such as audit and review findings, stay off it, even when they need an ADR.
- Follow all applicable accepted ADRs.
  If the implementation needs to diverge from it, stop and ask.
  Don't edit an accepted ADR, except to mark it superseded.
- [docs/prior-art.md](docs/prior-art.md) lists bugs from similar projects.
  Check it before touching the WAL, conditional writes, GC, leases or event delivery.

## Changes

- Keep each change small enough for a human to review in one sitting.
- Don't mix refactoring with behavior changes.
- A change to a storage invariant or a policy rule updates `docs/concepts/storage.md` or `docs/concepts/identity-and-policy.md` in the same change.
- A change that builds part of `docs/planned-design.md` moves that part to `docs/concepts/` and the specs in the same change.
- A change to a format, bucket key, protocol or guarantee that `docs/spec/` describes, or one that builds something a spec marks as not specified yet, updates the specs in the same change, with the `spec` skill (`.agents/skills/spec/SKILL.md`).
- A breaking change (`!` in the subject), or one that needs an operator to act on upgrade, adds an entry under Unreleased in `CHANGELOG.md` in the same change.
- Never weaken a storage invariant or a fail-closed rule to make a test pass.
- Commit with `git commit -s`, and only when the human you work for asks.
  The sign-off is their certification of the DCO, not yours.

## Code

- Follow the Go rules in `docs/principles.md`: standard library first, small consumer-defined interfaces, explicit wiring, wrapped errors.
- Add an interface only at a seam listed in `docs/principles.md`.
- Comments explain why, not what.

## Tests

- Follow the rules in [docs/principles.md](docs/principles.md#testing).
- Run `just race` and `just lint` before declaring a change done.
  A change to Markdown also runs `just mdlint`.
- A change to a path in the `paths` list of `.github/workflows/backends.yml` also runs `just up` and `just e2e`.
  Its tests against real servers are tagged `e2e`, so `just race` skips them.

## Review

Review every change before opening a pull request, with the `review` skill (`.agents/skills/review/SKILL.md`).
The skill sets the class, the reviewer model and the checklists.
This review doesn't replace the human review that changes to [core parts](CONTRIBUTING.md#ai-assisted-contributions) need.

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
