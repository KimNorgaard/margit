# 0053. CI checks for protobuf evolution and traceability drift

- Status: accepted
- Date: 2026-12-14
- Feature: Protobuf breaking-change check, Traceability drift check

## Context

[Spec 4](../spec/04-formats.md) forbids reusing a field number or changing a wire type in a `margit.v1` message.
Nothing checks this today, because `just lint` runs `buf lint` only ([#357](https://github.com/KimNorgaard/margit/issues/357)).
The [traceability matrix](../traceability/README.md) quotes every MUST line in `docs/spec/` and every storage invariant claim, and only a review rule keeps it current ([#369](https://github.com/KimNorgaard/margit/issues/369)).
Both kinds of drift are easy for a reviewer to miss, so CI checks them.

## Decision

The breaking-change check has these parts:

- `buf.yaml` gets a `breaking` section whose `use` list is `WIRE_JSON`.
  WIRE_JSON refuses changes to field numbers, wire types and JSON names.
  Stored objects are binary protobuf, and the Storage API speaks protojson, so both encodings count.
- A new `just breaking base` recipe runs `buf breaking --against ".git#ref=<base>"`.
  `base` defaults to `git merge-base HEAD origin/main`.
- CI's `lint` job checks out with `fetch-depth: 2` and runs `just breaking HEAD^1`.
  On a pull request, `HEAD^1` is the base the merge commit was built on, as the `changes` job already uses.
  On a push to `main`, it is the previous commit on `main`.
- A change that must break wire compatibility raises `schema_version`, as Spec 4 requires.
  The same pull request adds a `breaking.ignore_only` entry for the one rule and file that fail, and the next pull request removes it.
  The entry can go at once, because later checks compare against a base that already has the change.

The traceability check has these parts:

- A new `just trace` recipe in bash and awk, like `just cover`.
  CI's `markdown` job installs `just` with `setup-just` and runs it.
- For each `docs/spec/NN-*.md`, every line outside fenced code that holds the word `MUST`, apart from the BCP 14 line, matches the Requirement cell of exactly one row in `docs/traceability/NN-*.md`.
  Every row matches such a line.
  A line that appears twice in a spec needs two rows.
- Every row in `invariants.md` matches a line in the storage invariants section of `docs/architecture.md`.
  A sentence in that section with no row is listed under a new "Not mapped" heading in `invariants.md`, and every entry there matches a sentence.
  A new invariant sentence therefore fails the check until someone maps it or lists it.
- Before comparing, the check removes indentation, list markers, `\|` escapes and every link target, so `[Spec 5](05-wal.md)` and `[Spec 5](../spec/05-wal.md)` match.
- The check doesn't judge the Code, Test or Status cells.

## Alternatives

- Compare against the tip of `main`.
  A pull request built on an older base would then fail for changes it didn't make.
- Run `buf breaking` with FILE or PACKAGE rules.
  They also refuse renames that change neither encoding, which would block harmless refactors.
- Check the traceability matrix in a Go test.
  The repository has no Go package for its documents, and a package with only a test would exist for this alone.
- Keep both as review rules.
  The traceability matrix found 40 requirements without a test after review alone, so review misses things.

## Consequences

- No format, contract or invariant changes, and nothing breaks for users.
- A pull request that changes a MUST line or an invariant fails CI until its row changes too.
- A deliberate wire break needs an `ignore_only` entry, which a reviewer sees, and a follow-up pull request that removes it.
- `docs/prior-art.md` has no lessons for CI tooling, and its sources cover git servers, so no lessons were collected.
- Tested by running both recipes on `main`, then on branches that renumber a field, edit a MUST line without its row, and add an invariant sentence without a row, and checking that each fails.
