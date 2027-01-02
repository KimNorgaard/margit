# 0020. Authentication, authorization and admission seams

- Status: accepted, the scope syntax and the order of authorization and name lookup superseded by [0021](0021-visibility-and-builtin-authorizer.md), the return values of `authn.Authenticator.Authenticate` superseded by [0088](0088-checked-account.md), the challenge in a 401 in "Smart HTTP", only where the wrapper of [0033](0033-storage-api-foundation.md#routes-and-authorization) uses it for the two routes for automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md), the internal signatures of `Check`, `Func` and `Admit` superseded by [0147](0147-checked-write-access.md)
- Date: 2026-12-12
- Feature: Admission and read-authz interfaces (phase 1), [#18](https://github.com/KimNorgaard/margit/issues/18)

## Context

Every request resolves to a principal, and policy runs at authorize-read and admit ([policy](../architecture.md#policy)).
`authn` and `authz` are seams ([principles](../principles.md#abstractions-at-known-seams)).
Today `smarthttp` takes an `Authorize` function, `margit-store serve` passes `DenyAll`, and `pre-receive` admits every push that passes git's checks ([ADR 0019](0019-push.md)).
This ADR defines the interfaces and their call sites.
The built-in authorizer and visibility (#19, #26) and tokens (#15) implement them in later ADRs.

## Decision

### authn

```go
// internal/authn
type Principal struct {
	Subject string   // empty for an anonymous client
	Groups  []string
	Scopes  []string
	TokenID string
}

func (p Principal) Anonymous() bool

type Authenticator interface {
	Authenticate(r *http.Request) (Principal, error)
}

var ErrUnauthenticated = errors.New("authn: unauthenticated")

var Anonymous Authenticator
```

- A request without credentials gets the anonymous principal and no error.
- A request whose credentials fail to verify gets `ErrUnauthenticated`.
  It never falls back to anonymous, so a revoked token can't read public repositories and hide its own failure.
- The method takes the `*http.Request`, because the later trusted-proxy implementation needs its TLS state and headers.
  SSH (phase 4) adds its own interface to `authn`, so HTTP authenticators don't change.
- `Anonymous` returns the anonymous principal for a request without an `Authorization` header and `ErrUnauthenticated` for any other.
  #15 replaces it with token verification.
- The scope syntax is decided with tokens in #15.

### authz

```go
// internal/authz
type Action int

const (
	Read Action = iota + 1
	Write
)

type Resource struct {
	Org, Repo string
}

type Authorizer interface {
	Check(ctx context.Context, p authn.Principal, act Action, res Resource) (bool, error)
}

type Func func(ctx context.Context, p authn.Principal, act Action, res Resource) (bool, error)

func (f Func) Check(ctx context.Context, p authn.Principal, act Action, res Resource) (bool, error)

var DenyAll Authorizer
```

- The zero `Action` is no action, and every authorizer denies it, as it denies any action it doesn't know.
- `false` is a denial, and an error means no decision.
  Callers treat both as a denial ([fail closed](../principles.md#fail-closed)).
- `Check` takes `authn.Principal`, which carries the subject together with its groups and scopes.
- Features that need more actions or resource facts add them.
  The Storage API (#29) adds the admin actions, and #26 adds visibility.
- `Func` lets tests and `DenyAll` implement the interface without a named type.

### Smart HTTP

`smarthttp.Config` replaces `Authorize` with `Authn authn.Authenticator`, `Authz authz.Authorizer` and `Admit admission.Admitter`.
The `Access`, `Authorize`, `ErrUnauthenticated` and `DenyAll` names in `smarthttp` go away.

| Route | Action |
|---|---|
| `upload-pack` advertisement and POST | `Read` |
| `receive-pack` advertisement and POST | `Write` |

The second step of the check order in ADR 0017 becomes:

| Result | Response |
|---|---|
| `Authenticate` returns `ErrUnauthenticated` | 401 with `WWW-Authenticate: Basic realm="margit"` |
| `Authenticate` or `Check` returns another error | 500, logged |
| `Check` denies an anonymous principal | 401 with `WWW-Authenticate` |
| `Check` denies any other principal | 403 |

Authorization still runs before the name lookup.
`margit-store serve` passes `authn.Anonymous`, `authz.DenyAll` and `policy.New(authz.DenyAll)`, so it still answers 401 to every git request.

### Admission

The contract is a new protobuf message in `pkg/api/margit/v1/admission.proto`:

```proto
message AdmissionRequest {
  uint32 schema_version = 1;      // 1
  string repo_id = 2;
  string org = 3;
  string repo = 4;
  Principal principal = 5;
  repeated RefUpdate updates = 6; // the RefUpdate from wal.proto
}

message Principal {
  string subject = 1;
  repeated string groups = 2;
  repeated string scopes = 3;
  string token_id = 4;
}
```

```go
// internal/admission
type Admitter interface {
	Admit(ctx context.Context, req *margitv1.AdmissionRequest) error
}

var ErrDenied = errors.New("admission: denied")

// internal/admission/policy
func New(a authz.Authorizer) *Policy
func (p *Policy) Admit(ctx context.Context, req *margitv1.AdmissionRequest) error
```

- Storage imports `admission` for the interface and `ErrDenied`, and only `main` imports `admission/policy` ([principles](../principles.md#loose-coupling)).
- `Policy` runs the admission steps in the order from [policy](../architecture.md#policy).
  Phase 1 has only step 1, `Check(Write)` on the request's organization and repository.
  Later steps (host baseline, ref rules, signatures, webhooks) are fields that their features add.
- When `Check` returns false, `Admit` returns an error that wraps `ErrDenied`, and its text is safe to show the client.
  When `Check` fails, `Admit` returns an error that doesn't wrap `ErrDenied`.
  That is no decision, and the push is refused with the generic message.
- The handler authenticates the request and hands the principal to the push it registers with `hook.Server`.
  The hook process never sees credentials.
- `push.Commit` takes its arguments in a `push.Request` struct, now with the `Admitter` and the principal.
  It calls `Admit` right after it parses the lines, with every update, before any check that reads the manifest or the objects.
  A push that only deletes refs that don't exist is admitted too, so a refused client learns nothing about which refs exist.
- ADR 0019's result table gets a row:

  | Result | Exit | Message |
  |---|---|---|
  | `admission.ErrDenied` | 1 | The error's text |

## Alternatives

- **Keep the `Authorize` function in `smarthttp`.**
  `pre-receive` and the Storage API need the same decision, and the principles name `authz.Authorizer` as the seam.
- **Fall back to anonymous on invalid credentials.**
  A client with an expired token would see a public repository's contents and no error.
- **Rely on the route's `Write` check and skip admission step 1.**
  SSH (phase 4) reaches `pre-receive` through another transport, and admission must not trust that the transport checked.
- **Rely on admission and skip the route's `Write` check.**
  The client would upload the whole pack before the denial.
  git asks for credentials only on a 401 from `info/refs`.
- **Admit after git's checks, as the write path lists them.**
  A client without write access could learn which refs exist from the check that refuses its push.
- **Give the quarantined objects to `Admit` now.**
  No phase 1 step reads them.
  Ref rules and signatures (#36, #37) add them.
- **Go structs for the admission request.**
  ADR 0008 makes the admission request a versioned protobuf message, because webhooks (#43) send it to other systems.
- **A fake authorizer package.**
  `authz.Func` covers tests, and the built-in authorizer from #19 is a small working implementation.

## Consequences

- New contract `margit.v1.AdmissionRequest`, schema version 1, in `pkg/api`.
  No bucket format changes, and nothing breaking.
- `smarthttp.Config`, `push.Commit` and the hook registration change inside `internal`.
  The statuses of ADR 0017 and 0019 note what this ADR supersedes.
- `margit-store serve` behaves as before.
- The WAL push entry doesn't record the pusher yet.
  The audit log (#23) adds it.
- `docs/architecture.md` changes in the implementation.
  The write path runs admission right after the lines are parsed, before the checks that read the manifest or the objects.
- Tests:
    - Each row of the Smart HTTP table, for upload-pack and receive-pack, with `authz.Func` recording the action and resource.
    - `authn.Anonymous` gives the anonymous principal without a header and `ErrUnauthenticated` with one.
    - An authenticator that returns `ErrUnauthenticated` gives 401 even when `Check` would allow.
    - A push whose admission denies exits 1 with the denial's text, and the manifest doesn't change.
    - A push whose admission returns another error is refused with the generic message.
    - `Policy.Admit` wraps `ErrDenied` when `Check` returns false, and returns an error that doesn't wrap it when `Check` fails.
      The resource it checks names the push's organization and repository.
    - A push of only no-op deletes is denied when admission denies.
    - The principal reaches `Admit` unchanged from `Authenticate`.
    - Under `e2e`, `margit-store serve` still answers 401 to `git ls-remote` and `git push`.
