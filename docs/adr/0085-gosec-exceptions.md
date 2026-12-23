# 0085. gosec exceptions per rule

- Status: accepted
- Date: 2026-12-23
- Feature: none, security audit ([#810](https://github.com/KimNorgaard/margit/pull/810))
- Supersedes: the gosec suppression syntax in [0001](0001-project-layout.md)

## Context

[ADR 0001](0001-project-layout.md) suppresses gosec findings with `//nolint:gosec`.
That directive names no rule, so it hides every gosec finding on its line.
A later edit or a gosec upgrade can add a finding of another rule there, and nobody sees it.
gosec's own `#nosec` annotation can name the rule it suppresses.

## Decision

gosec still runs only inside golangci-lint.
An exception is a `#nosec` annotation that names each suppressed rule and says why the finding is safe.

```go
size += uint64(n) // #nosec G115 -- n is a byte count from io.Copy and never negative.
```

- Each annotation applies to one statement or one import specification, never to a whole function, block, import group or file.
  For example, the `crypto/sha1` import in `internal/wal/pack.go` gets its own annotation for G505.
- `.golangci.yaml` sets `nosec-require-rules` and `nosec-require-justification` to `true` under gosec's `config.global`.
  gosec then ignores an annotation without a rule ID or a reason.
- `just lint` gets a new step that searches the Go files, because the two settings don't affect `nolint`.
  It rejects `//nolint` without a linter name, and any `nolint` list with `gosec` or `all` in any position.
  It ignores case and spaces around the names, as golangci-lint does.
  golangci-lint suppresses every linter when `all` is anywhere in the list, and nolintlint accepts `//nolint:gocyclo,all // reason`.
- Other linters keep `//nolint:<linter> // <reason>`, which nolintlint checks.
- One change adds the settings and the lint step, and converts the existing gosec suppressions.

## Alternatives

- **Keep `//nolint:gosec` and write the rule ID in the comment.**
  The ID is only text, and the directive still hides every other rule.
- **Use `#nosec` without the two settings.**
  A bare `#nosec` would hide every rule, as `//nolint:gosec` does.
- **Run gosec as a separate tool.**
  It adds a second pinned version and configuration, and golangci-lint already honors `#nosec`.

## Consequences

- A finding of a rule that the annotation doesn't name stays visible.
- Reviewers judge the reason and the scope of each annotation, and look for stale ones, because no tool checks these.
- No format, contract or storage invariant changes, and nothing breaks for users.
- The annotation behavior was tested with golangci-lint v2.15.0, which embeds gosec 2.29.0, and with gosec v2.30.0.

  | Case | Result |
  |---|---|
  | One `os.OpenFile` line with G302 and G304, one of them suppressed | The other is still reported |
  | G115 with a wrong ID, no ID or no justification, both settings on | G115 is still reported |

- The implementation commits regression tests for the lint step, and CI runs them.

  | Case | Expected |
  |---|---|
  | `//nolint` and `//nolint // reason` | Rejected |
  | `gosec` alone, and first, in the middle and last in a list | Rejected |
  | `all` alone, and first, in the middle and last in a list, such as `//nolint:gocyclo,all // reason` | Rejected |
  | `GoSec` and `ALL`, and a list with spaces around the names | Rejected |
  | `//nolint:errcheck // reason` where the reason contains `gosec` or `all` | Accepted |

- The implementation also checks that `#nosec G505` on the `crypto/sha1` import hides that finding, and that the finding returns when the annotation names another rule.
