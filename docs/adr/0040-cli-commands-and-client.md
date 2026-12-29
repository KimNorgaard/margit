# 0040. CLI commands and client

- Status: accepted, the imports its depguard rule allows in `cmd/margit` and `MARGIT_TOKEN` for any chosen host superseded by [0041](0041-cli-login-and-git-credentials.md), the sources of the host and `http` on a loopback address in "Host", only for `margit pr reviewer opt-in` and `opt-out`, superseded by [0124](0124-cli-forge-destination.md), the limit on CLI validation in "Commands" and the request ID in errors in "Output and exit codes", only for `margit approve`, superseded by [0125](0125-cli-approval-retry.md), the limit on CLI validation, host sources, loopback HTTP and generated types for `--json`, only for `margit pr list` and `margit pr view`, superseded by [0126](0126-cli-pull-request-reads.md), host selection for the forge, loopback HTTP and the limit on CLI validation, only for CLI writes that need `Margit-Write-Intent`, superseded by [0127](0127-cli-write-destinations.md), generated types for `--json` and the use of server messages and request IDs in errors, only for `margit pr` writes and retries that need `Margit-Write-Intent`, superseded by [0128](0128-cli-write-retries.md)
- Date: 2026-12-14
- Feature: CLI: auth, org, repo, admin (phase 1), [#30](https://github.com/KimNorgaard/margit/issues/30)
- Supersedes: the part of [0026](0026-audit-log.md) that has operators issue and revoke tokens in a storage pod

## Context

`cmd/margit` only prints its version.
The Storage API serves organizations, repositories, tokens, verify and usage ([Spec 13](../spec/13-storage-api.md)), and `pkg/api/storageapi/v1` holds Go types generated from its OpenAPI document ([ADR 0038](0038-storage-api-openapi.md)).
[ADR 0001](0001-project-layout.md) puts the CLI in `cmd/margit` and a Storage API client in `pkg/client`, so the CLI links no server code.
This ADR covers the command framework, the client, the org, repo and admin commands, and their output.
Login, token storage and the git credential helper follow in the next ADR.

## Decision

### Framework

`cmd/margit` uses `github.com/spf13/cobra` v1.10.2 (new, Apache-2.0), with `github.com/spf13/pflag` (new, BSD-3-Clause) and, on Windows only, `github.com/inconshreveable/mousetrap` (new, Apache-2.0).

- Flags are GNU style, `--name value`, and may follow positional arguments.
- Cobra's `help` and `completion` commands stay.
- `margit version` and `--version` print the version from the build info, as the stub does.
- `cmd/margit` imports only the standard library, cobra, `pkg/client` and `pkg/api`.
  A depguard rule enforces that.

### Commands

| Command | Route |
|---|---|
| `org create <org>` | `POST /-/api/v1/orgs` |
| `org view <org>` | `GET /-/api/v1/orgs/{org}` |
| `repo create <org>/<repo> [--default-branch B]` | `POST /-/api/v1/orgs/{org}/repos` |
| `repo list <org>` | `GET /-/api/v1/orgs/{org}/repos`, every page |
| `repo view <org>/<repo>` | `GET /-/api/v1/repos/{org}/{repo}` |
| `repo edit <org>/<repo> [--visibility V] [--default-branch B]` | `PATCH /-/api/v1/repos/{org}/{repo}` |
| `admin token issue --name N --scope S... --ttl D` | `POST /-/api/v1/tokens` |
| `admin token revoke --id ID \| --subject S` | `POST /-/api/v1/revocations` |
| `admin verify <org>/<repo>` | `POST /-/api/v1/repos/{org}/{repo}/verify` |
| `admin usage <org>/<repo>` | `GET /-/api/v1/repos/{org}/{repo}/usage` |

- The CLI checks argument shape and flag combinations only.
  The server checks names in the path and answers 404 for an invalid one, and checks values in the body and answers 422 ([Spec 13, section 4](../spec/13-storage-api.md#4-authorization)).
- `repo edit` with neither flag is a usage error.
- `--ttl` takes a Go duration, such as `720h`, and is sent as `ttl_seconds`.
- `admin token issue` writes the token to stdout and its ID and expiry to stderr.
  `margit-store token issue` writes the token and its ID the same way.
  It is the only command that prints a token.
- `admin token revoke --subject` prints the time after which new tokens for the subject are valid, as `margit-store token revoke` does.
- `admin verify` has no client deadline, because verify runs as long as the repository needs.
  It exits 1 when the report lists a problem.

### Host

- `--host` names the server, then `MARGIT_HOST`.
  The login ADR adds the stored hosts as the last source.
- A bare `host[:port]` means `https://host[:port]`.
  An `http://` URL is accepted only for a loopback address, for local and end-to-end testing.
- Until login exists, the token comes from `MARGIT_TOKEN`.
  Without one, requests are anonymous.

### Client

`pkg/client` is written by hand on the generated types.
It imports only the standard library and `pkg/api/storageapi/v1`.

- `client.New(baseURL string, token func(context.Context) (string, error), hc *http.Client) *Client`.
  The token function lets the login ADR refresh a token before a request.
  It returns `""` for an anonymous request.
- One method per route in the table, and nothing more.
  The forge adds the methods it needs.
- Requests send `Authorization: Bearer`, `User-Agent: margit/<version>` and JSON bodies, and pass the context through.
- The client escapes each organization and repository name with `url.PathEscape`.
  It refuses a name that is empty, `.` or `..`, or holds a `/`, before any request, so a name can't turn into another route such as `orgs/acme/repos` or `audit`.
- The client follows no redirect, so the token never reaches another URL.
- A non-2xx response returns `*client.Error{StatusCode, Message, RequestID}` from the error body of Spec 13.
  A body that isn't that JSON leaves `Message` as the status text.
- `ListRepos` follows `Link rel="next"` until no link remains.
  It refuses a link that isn't path-absolute, that is, one that doesn't start with a single `/`, so a server can't send the client and its token to another host.

### Output and exit codes

- Human output is plain text, with lists aligned by `text/tabwriter`.
- `--json` writes the response body, re-encoded from the generated types.
  `repo list --json` writes one array with the items of every page.
- Errors go to stderr as `margit: <message>`, with `(request <id>)` when the server sent one.

| Exit code | When |
|---|---|
| 0 | Success |
| 1 | Any error, including an HTTP error and a verify report with problems |
| 2 | Usage error: an unknown command or flag, a bad argument, a missing required flag |

These are the codes `margit-store` uses.

### Token commands in a pod

ADR 0026 has an operator run `margit-store token issue` and `token revoke` in a storage pod, because they write signed audit events.
Through the Storage API the server writes the event ([ADR 0036](0036-storage-api-admin.md)), so `margit admin token` is the normal path.
The `margit-store` commands stay, for the first `host:admin` token and for when the API is down.
Their flags and behavior don't change.

### Practice in other CLIs

- `gh` v2.107.0 and `glab` v1.139.0 depend on `spf13/cobra` v1.10.2, read from their `go.mod`.
- `tea` v1.3.3 depends on `github.com/urfave/cli` v1.20.0, read from its `go.mod`.
- `gh` reads `GH_HOST` and `GH_TOKEN`, which `MARGIT_HOST` and `MARGIT_TOKEN` follow (unverified in source).

## Alternatives

- **`flag` with hand-written dispatch.**
  Standard library only, as `margit-store` uses.
  It stops parsing flags at the first positional argument and has no help tree or completion, and the CLI grows with phases 3 and 5.
- **`urfave/cli`.**
  Fewer users among Git CLIs than cobra, and no advantage for this tree.
- **oapi-codegen's client output.**
  It imports `github.com/oapi-codegen/runtime`, which ADR 0038 kept out of the server, and its methods take and return raw `*http.Response` values.
- **Follow any `Link` URL the server sends.**
  A compromised or misconfigured proxy could send the token to another host.
- **Exit code 4 for "authentication required", as `gh` does.**
  Scripts can read the message, and no caller needs the distinction yet.

## Consequences

- New dependencies `spf13/cobra`, `spf13/pflag` and `inconshreveable/mousetrap`, linked only into `margit`.
  `margit-store` links no new module.
- New public package `pkg/client`.
- No format, bucket or API change.
  Spec 13 doesn't change.
- `margit` with no arguments prints help, where the stub printed its version.
  No released build depends on that, so nothing breaks.
- `docs/architecture.md` names `pkg/client` as the CLI's client.
- The implementation PR that adds `admin token` sets the status line of ADR 0026 to name the part this ADR supersedes.
- Tests:
    - `pkg/client` against an `httptest` server: error body mapping, a non-JSON error body, pagination across three pages, and refusal of `Link` values `https://other/`, `//other/` and `next`.
    - A redirect response is returned as an error and its target gets no request.
    - Names `""`, `.`, `..` and `acme/repos` are refused before any request.
    - Each command's argument and flag checks exit 2, and `--json` output decodes as the generated type.
    - Under `e2e`, the real `margit` binary runs against a real `margit-store serve` with a `host:admin` token from `margit-store token issue` in `MARGIT_TOKEN`.
      It creates an organization and a repository, lists, views and edits it, issues a token that then reads the repository, revokes it, and runs verify and usage.
    - `http://` to a non-loopback host is refused before any request.
