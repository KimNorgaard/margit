# 0038. Storage API described by OpenAPI

- Status: accepted, the decoder's error text in a 400 for a malformed body, only for merge cancellations, superseded by [0101](0101-forge-cancellation-actor.md), and only for get and list of merge receipts, superseded by [0108](0108-merge-receipt-credentials.md), the decoder’s error text in a 400, only for merge ticket issuance, superseded by [0110](0110-merge-ticket-credential.md), and only for the two routes for automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md), the decoder's error text in a 400, only for the Gitea commit status POST, superseded by [0131](0131-gitea-commit-statuses.md)
- Date: 2026-12-13
- Feature: Storage API (phase 1), [#266](https://github.com/KimNorgaard/margit/issues/266)

## Context

The Storage API's bodies are protobuf messages in `pkg/api/margit/storageapi/v1/storageapi.proto`, encoded with `protojson` ([ADR 0033](0033-storage-api-foundation.md)).
Protobuf suits the bucket formats, because a pod that rewrites a manifest must keep fields a newer pod added ([ADR 0008](0008-protobuf-formats.md)).
The API refuses unknown request fields, so it gains nothing from that.
It pays with `protojson`'s encoding of int64 values as strings, of `Timestamp` and of `Duration`, and it has no machine-readable description of its routes.
The CLI (#30) and the web UI (#51) are its first clients, and neither exists yet.

## Decision

### Document

The hand-written OpenAPI 3.1 document `pkg/api/storageapi/v1/openapi.json` is the source of the Storage API contract.
It describes every route in the route table of `internal/transport/storageapi`, with its path and query parameters, request and response schemas, status codes, the `Link` header and the error body.
Request schemas set `additionalProperties: false`.
[Spec 13](../spec/13-storage-api.md) stays the normative text, and names the document as the schema of every body.

The document is JSON, so a test reads it with the standard library.
The server doesn't serve it.

### Generated types

- `oapi-codegen` v2.9.0 (new, Apache-2.0) is a `tool` directive in `go.mod`, as `protoc-gen-go` is.
- `just generate` runs it with `-generate types` into `pkg/api/storageapi/v1/storageapi.gen.go`, Go package `storageapiv1`.
  The directory is new, so the generated types and `storageapi.proto` can exist side by side until the handlers move.
- The generated file is committed, and `just lint` regenerates it and fails on a difference.
- The types-only output imports only the standard library (tested with v2.9.0).
  `margit-store` links no new module.

### Routes

The route table and wrapper from ADR 0033 stay.
The generated server interface is not used, because it imports `github.com/oapi-codegen/runtime` and would replace the wrapper that authorizes every route.

A new test reads `openapi.json` and compares its operations with the route table in both directions.
It fails for a route the document doesn't list and for an operation no route serves.
A Go wildcard `{path...}` matches the parameter `{path}` in the document.

### Encoding

| Topic | Rule |
|---|---|
| Responses | `encoding/json/v2` `Marshal` of the generated types. A nil list is written as `[]` |
| Requests | `encoding/json/v2` `Unmarshal` with `json.RejectUnknownMembers(true)`. A body that isn't a JSON object, unknown and duplicate fields, and data after the value are 400 |
| Times | Handlers convert every time to UTC before they write it |
| Optional request fields | Pointers, so an absent field is unchanged on `PATCH` |
| Times that may be unset | Required and nullable, so they are `null` |
| One of several bodies | Optional properties, at most one present. A WAL entry or audit event with an unknown body has none. A revocation request with both `token_id` and `subject` is 400, as `protojson` answers it now |

The content type, size limit and 415 and 413 rules of ADR 0033 don't change.
The document isn't used to validate requests at runtime.
The handlers keep their own checks, with 422.

### Wire changes

| Field | Now (`protojson`) | After |
|---|---|---|
| int64 and uint64: `size`, `time`, `additions`, `deletions`, `ahead_by`, `behind_by`, `seq`, and the verify and usage counts | String | JSON number. A commit `time` can exceed 2^53, and a JavaScript client then reads it rounded |
| `Timestamp` fields | RFC 3339 in UTC, with 0, 3, 6 or 9 fraction digits | RFC 3339 in UTC from `time.Time`, with trailing zeros removed |
| `IssueTokenRequest.ttl` | `Duration` string, such as `"3600s"` | Integer `ttl_seconds` |
| Request field names | Proto names and camelCase JSON names | Proto names only |
| Message of a 400 for a malformed body | `protojson` error text | `encoding/json/v2` error text |
| Order of fields in a response object | Proto field numbers | Alphabetical, as `oapi-codegen` declares them. JSON objects are unordered, so no client sees a change |
| Field names in responses, `null` times, `bytes` as standard base64, empty lists as `[]` | | Unchanged |

### Implementation order

1. The document, the generator, the generated types and the router test.
   No handler changes.
   The document describes the current wire format, with int64 values and times as strings.
1. Golden tests that record every response body, then the handlers move to the generated types, and `storageapi.proto`, `storageapi.pb.go` and their directory are removed.
   The tests compare bodies after [RFC 8785](https://www.rfc-editor.org/rfc/rfc8785) canonicalization (`jsontext.Value.Canonicalize`), because `protojson` adds random whitespace and the field order changes.
   Small helpers write int64 values and times and parse `ttl` as `protojson` does, so every canonical golden file stays the same.
   The two request changes in the table above ship here, because they come with removing `protojson`.
1. The response changes and `ttl_seconds`, with the document, the golden files and Spec 13 updated together.

### Supersedes

| ADR | Part |
|---|---|
| [0001](0001-project-layout.md) | Storage API types as protobuf in `pkg/api/`. They are generated from OpenAPI in `pkg/api/storageapi/v1/` |
| [0033](0033-storage-api-foundation.md) | The encoding row, the `storageapi.proto` messages, and the alternative of hand-written Go structs |
| [0034](0034-storage-api-git-read.md) | The `storageapi.proto` messages |
| [0035](0035-storage-api-wal-audit-read.md) | The `storageapi.proto` messages and times as `google.protobuf.Timestamp` |
| [0036](0036-storage-api-admin.md) | The `storageapi.proto` messages, `ttl` as `google.protobuf.Duration`, and the sentence on how GC measures retention under Verify |

For that last part, a pack that compaction replaced counts its age from the checkpoint that replaced it ([Spec 3, section 7](../spec/03-bucket-layout.md#7-garbage-collection)).
Verify still reads the manifest again before it reports a missing pack.

### Practice in other servers

- GitHub publishes its REST API description as OpenAPI 3.0 in `descriptions/` and as 3.1 in `descriptions-next/` of [github/rest-api-description](https://github.com/github/rest-api-description).
  The repository says it is kept up to date with the description GitHub uses to validate requests.
  Whether it is hand-written is unverified.
- Gitea serves its document at `/swagger.v1.json` and a reference UI at `/api/swagger`, unless `ENABLE_SWAGGER` is off ([API usage](https://docs.gitea.com/development/api-usage)).
  That it is Swagger 2.0 generated from code annotations is unverified.

margit follows both in publishing a description of its API, and GitHub in versioning the file in source.
It doesn't serve the document, because no client needs it at runtime.

## Alternatives

- **Generated server interface (`oapi-codegen` `std-http-server` or `strict-server`).**
  It imports `github.com/oapi-codegen/runtime`, and a missing handler is already a failing test.
- **`ogen`.**
  Its generated code needs its own runtime packages.
- **Hand-written Go structs checked against the document by a test.**
  The test would compare every schema field by field, which is more code than the generator saves.
- **Runtime request validation with `kin-openapi`.**
  It adds a large runtime dependency, and the handlers check every value already.
- **`openapi.yaml`.**
  The router test would need a YAML parser.
- **Serve the document at `/-/api/v1/openapi.json`.**
  The web UI generates its client at build time.
  A `go:embed` and one route add it later.
- **Keep `protojson`.**
  It keeps the int64 strings and gives no route description.
- **`ttl` as a Go duration string or an absolute `expires_at`.**
  A duration string uses Go's own grammar, and `expires_at` makes the client's clock part of the request.

## Consequences

- The Storage API contract moves from `storageapi.proto` to `openapi.json`.
  The bucket formats in `pkg/api/margit/v1/` stay protobuf.
- The wire changes above are breaking.
  No client outside the project uses the API, and ADR 0003 allows them before `v0.1.0`.
- New build-time dependency `oapi-codegen`, with kin-openapi and YAML modules as indirect `go.mod` entries.
  The `margit-store` binary gains no module.
- The TypeScript client for #51 can be generated from `openapi.json`, for example with `openapi-typescript`.
- The implementation PRs set the status lines of the ADRs in the table above, and the third one updates Spec 13.
- Tests:
    - The router test fails for a route missing from the document and for an operation missing from the route table.
    - `just lint` fails when the generated file differs from the generator's output.
    - Golden tests record every endpoint's success body and the error body in canonical form, and show every wire change as a diff in its PR.
    - A request with an unknown field, a duplicate field, a camelCase field name, data after the value, or a body of `null`, an array or a string is 400.
    - Times are written with `Z` when the process runs with a time zone other than UTC.
    - A revocation request with both `token_id` and `subject` is 400, as it is with `protojson`.
