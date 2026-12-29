# 0126. List and view pull requests in the CLI

- Status: accepted
- Date: 2026-12-29
- Feature: [CLI: pr #52](https://github.com/KimNorgaard/margit/issues/52)
- Supersedes only for these two commands:
    - The limit on CLI validation, host sources, loopback HTTP and generated types for `--json` in [0040](0040-cli-commands-and-client.md).
    - The host and token sources and loopback HTTP in [0041](0041-cli-login-and-git-credentials.md#hosts-and-tokens).
    - The limit of three routes on `Forge` in [0124](0124-cli-forge-destination.md#client).

## Context

The [CLI](../architecture.md#cli) calls the forge only for reviewer listings.
The [Forge API](../spec/14-forge-api.md#6-pull-requests) lists pull requests with their recorded versions.
Only the GET of one pull request compares that version with the branches.
The forge has no generated Go response types.

## Decision

`cmd/margit` adds two commands that call new methods on `Forge` in `pkg/client`.

| Command | Method | GET under `/-/forge/v1/repos/{org}/{repo}` |
|---|---|---|
| `margit pr list <org>/<repo> [--limit N]` | `ListPullRequests` | `/pulls` |
| `margit pr view <org>/<repo> <pull-request-id>` | `GetPullRequest` | `/pulls/{id}` |

Both use only `MARGIT_FORGE_HOST` over HTTPS and the opaque `MARGIT_FORGE_TOKEN` under [ADR 0124](0124-cli-forge-destination.md#host-and-token).
An empty or missing variable or any `--host` is a usage error.
Neither command contacts storage or reads its credentials.
The forge checks [read access](../spec/14-forge-api.md#4-access) on every GET, even for public repositories.
No reviewer listing, profile or write access is required.

The client checks path names and the pull request ULID before sending and follows no redirects.
It requires HTTP 200 and decodes [Spec 14 §§6.2–6.4](../spec/14-forge-api.md#62-reading) into hand-written Go types, also used for `--json`.
On any 404, both commands add a hint that the [Forge API may be off](../spec/14-forge-api.md#1-introduction), since a missing repository or pull request gives the same status.
The client caps a page at 2 MiB and a view at 256 KiB.
These bounds allow for JSON escaping of 100 titles of 256 characters with two 1,000-byte refs each, or one description from a 16 KiB request.

Reject missing or null required fields, including the `pull_requests` array and a view's `description` and `outdated`.
Reject `state` values outside [Spec 14 §6.3](../spec/14-forge-api.md#63-the-pull-request-body).
In both responses, `description_edited_at` is absent at revision 1 and required thereafter.

### List

- Show the newest N pull requests across all states, with ID, state and title.
  N defaults to 30 and must be 1 to 10,000.
  `--json` writes one array of list items without descriptions or branch comparisons, empty as `[]`.
- Request `limit=min(N,100)`.
  Follow [next links](../spec/13-storage-api.md#34-pagination) even after short pages until N items or no link.
  A page with any `Link` headers must give exactly one path-absolute next link for the same path and limit with a new opaque cursor.
- Validate every page and link, including the last and any items beyond N.
  Require at most the requested page size, a common `repository_id` and strictly descending pull request IDs throughout.
  On any read or validation error, including needing more than 100 pages, fail with empty stdout.
- If items remain on the last page or it has a next link, report truncation on stderr even with `--json`.
  Pages can reflect changes between reads.

### View

The response ID must match the requested pull request ID.
Show the list fields plus the repository and version IDs, recorded refs, tips and merge base, and the branch comparison.
Show the description, its revision and the time of the last edit if present.
Show `independent_review_eligible`.
False means no approval of this version can count as independent review.
True does not guarantee that an approval counts.
Show `outdated` separately from state, even after a merge.

The four nullable fields `source_moved`, `target_moved`, `fast_forward` and `fast_forward_reason` may be absent only together, as before [ADR 0112](0112-automatic-pull-request-versions.md).
Apply [Spec 14 §6.2](../spec/14-forge-api.md#62-reading) when present.
Reject false movement flags and unknown `fast_forward` values.
Require a reason exactly when `fast_forward` is null and accept an unfamiliar reason without interpreting it.
Show missing or null movement and fast-forward values as unknown, with the reason when supplied.
These fields cannot tell whether a merge is allowed.
`--json` writes one pull request object, preserving nulls and omissions.

### Output

In human output, quote titles, descriptions, refs and fast-forward reasons with Go's `%q` before [terminal sanitization](0041-cli-login-and-git-credentials.md#output-and-timeouts-for-every-command).
This keeps printable Unicode readable and stops a newline from forging a row.
JSON keeps the original text.

## Alternatives

- Requiring the entire list within 100 pages would rule out large repositories.
- Fetching every detail for a list can cost a storage comparison per row.

## Consequences

- No breaking change to the CLI, server API or stored formats.
  The trust boundaries stay the same.
- Keep the forge client's 60 seconds per GET including the body.
  A slow view can time out before the forge's 90 seconds run out.
- On acceptance, mark the exceptions in the status lines of 0040, 0041 and 0124.
  Implementation updates the architecture, planned design, threat model, deployment guide and [D10 of the review workflow](../review-workflow.md#deferred).
- Test both commands over TLS with both credential pairs set, missing forge variables, `--host`, redirects, denied access, JSON and plain 404s and hostile text.
- Test empty and short pages, truncation, unsafe links, mixed or repeated IDs, all bounds and late failures with empty stdout.
- Reject `{}`, null or missing required fields, mismatched view IDs and a partial set of the four nullable fields.
- Reject unknown states and fast-forward values, false movement flags and inconsistent reasons.
  Test that an unfamiliar reason is quoted.
- Test both JSON shapes, all states, edited and unedited descriptions, outdated versions, unknown comparisons and a pre-0112 view.
