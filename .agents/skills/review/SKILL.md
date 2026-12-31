---
name: review
description: Review a margit change before its pull request is opened. Use before every pull request, or when asked to review a branch or diff.
---

# Reviewing a change

This skill reviews a diff.
To review whole packages line by line, use [docs/review-checklist.md](../../../docs/review-checklist.md).

## Steps

1. List the changed files and the line count against `main`.

   ```sh
   git diff --name-only main...HEAD
   git diff --shortstat main...HEAD
   ```

1. Pick the class from the table below.
   The highest matching class wins.
   If in doubt, pick the higher class.
1. Pick the model for the class from the model tiers.
1. Start the reviewer with a fresh context.
   Give it the diff, the relevant issue and accepted ADRs if any, and the checklists for the class.
   Ask it to check [whether the change requires an ADR](../../../CONTRIBUTING.md#when-an-adr-is-required).
   Don't give it your reasoning or your opinion of the change.
1. Check every finding against the code or a test.
   Fix the real ones.
   Note why you reject the others.
   For each real one, search the repository for the same pattern.
   Fix the occurrences this change adds or touches, and report the rest.
1. Put one line in the pull request description:
   `Review: <class>, <tier> model, <n> fixed, <n> rejected`.

## Classes

| Class | Paths |
|---|---|
| Critical | `internal/{wal,manifest,checkpoint,compact,maintenance,objectstore,cache,eventbridge,gc,authn,authz,admission,signing}/`, `internal/transport/hook/`, `pkg/api/`, `.github/`, `.golangci.yaml`, `go.mod`, `go.sum` |
| Design | `docs/adr/`, `docs/concepts/`, `docs/planned-design.md`, `docs/principles.md`, `docs/features.md`, `AGENTS.md`, `CONTRIBUTING.md`, `.agents/skills/` |
| Standard | Everything else |
| Trivial | Only typos, formatting or comments, outside the paths above. A linter or scanner suppression is never trivial |

A standard change above 300 changed lines gets a large model.
A trivial change gets no review.

## Model tiers

| Tier | Claude | Gemini |
|---|---|---|
| Small | Haiku | The fastest tier |
| Large | Opus | Neon |

Use a model from a different family than your own when one is available.
Don't use the top tier (Claude Fable, Gemini Argon) unless the human asks for it.
Update this table when the models change.

## Reviewer instructions

Give the reviewer these instructions:

> Review this diff for bugs, security problems and data loss.
> Report each finding with the file and line, what goes wrong, and a concrete scenario that triggers it.
> Don't report style issues that golangci-lint or markdownlint would catch.
> Report nothing rather than guess.

Then add the checklists for the class.

## Checklists

### Every code change

- Errors are checked and wrapped with `%w`.
- Every exported function, method and type in storage and policy has tests.
- Tests use fakes or real servers, never mocks.
- A bug fix has a test that fails without the fix.
- A new or changed parser at a trust boundary (pkt-line, manifest and WAL decoding, the policy language, attestations) has a fuzz target with seed inputs.
- No new interface outside the seams in `docs/principles.md`.
- A breaking change, or one that needs an operator to act on upgrade, has an entry under Unreleased in `CHANGELOG.md`.

### Security

Add this checklist to any class when the diff touches code, scripts, workflows or linter configuration.
Input means anything from a client, the bucket, `git`, the identity provider or a pull request.

- Secrets, tokens and signed URLs never reach a log line or an error a client sees.
- Input is logged only as a structured `slog` value, never as part of the message.
- A path built from input can't leave its directory or follow a symlink.
- Commands get input as separate arguments, never through a shell string, and input can't be read as an option.
  Workflows pass it to `run` steps through `env`, never as `${{ }}` in the script.
- Sizes, counts and offsets from input are bounded before they are added, multiplied, converted or used to allocate.
- New `unsafe` outside generated code has a comment that says why no safe API works and why the access is valid.
- A new or changed suppression, such as `//nolint` or an exclusion in `.golangci.yaml`, is as narrow as possible and gives a reason that holds for every input.
  Check the reason against the code, and fix the code if it doesn't hold.

### Critical

From `docs/concepts/storage.md` and `docs/prior-art.md`:

- Every write to a contended object (manifest, lease, cursor, name claim) is conditional.
- Contended objects are never deleted.
- A timeout or a 5xx on a conditional write is an unknown outcome.
  It is resolved by reading the manifest back, never by retrying blindly.
- SDK retries are off for conditional writes.
- Object keys are ULIDs and are never reused.
- Readers find packs, WAL entries and checkpoints through the manifest, never through LIST.
- No new data goes under a reserved key in Spec 3 (`manifest`, `names/`, `orgs/`, `auth/`, `audit/`, `probe/` and the rest of its table) unless the spec says it belongs there.
- A failed CAS deletes nothing.
- Nothing is deleted inside the retention window.
- No code checks a version and acts on it in a separate request.
- Admission, authorization and signature checks fail closed.
  An error or an unknown value means deny.
- Every signature carries an algorithm and a key ID.
- A change to the WAL write path, the manifest CAS, leases or GC is covered by the linearizability and crash tests in `docs/principles.md`.
- A schema version newer than the code knows is refused.
- A new feature adds `margit.v1` message types or `Entry.body` cases and doesn't redefine existing ones.
- A format change that an older reader can't handle safely by preserving unknown fields raises `schema_version`.
- From `v0.1.0`, a new format, field or entry body type is read one release before any release writes it.
- Workflow changes keep read-only permissions, SHA-pinned actions and `persist-credentials: false`.

### Spec or invariant change

Add this checklist to any class when the diff touches `docs/spec/` or the storage invariants in `docs/concepts/storage.md`.

- Every MUST or MUST NOT line added, removed or rewritten in `docs/spec/`, and every changed claim in the storage invariants, has its row updated in `docs/traceability/`.

### Design

- The change agrees with `docs/principles.md` and the accepted ADRs, or says which one it supersedes.
- A changed storage invariant is updated in `docs/concepts/storage.md`.
- An ADR follows the `adr` skill.
