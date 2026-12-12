# 0017. Clone and fetch over Smart HTTP

- Status: accepted, `Authorize`, `DenyAll`, `New` and the location of the git code superseded by [0019](0019-push.md), `ErrUnauthenticated` and step 2 of the order of checks superseded by [0020](0020-authn-authz-admission.md), step 3 of the order of checks superseded by [0021](0021-visibility-and-builtin-authorizer.md), the want check in "Pods and manifests" superseded by [0027](0027-protocol-v2-wants.md)
- Date: 2026-12-11
- Feature: Smart HTTP (clone, fetch, push) (phase 1), [#11](https://github.com/KimNorgaard/margit/issues/11)

## Context

margit serves git over Smart HTTP by running `git upload-pack` and `git receive-pack` with `--stateless-rpc` ([transports](../architecture.md#transports)).
[ADR 0016](0016-local-cache.md) keeps a bare repository per repository on the pod and runs git inside `cache.Read` and `cache.Write`.
Authentication (#15) and authorization (#18, #19) come later, so until then the server must refuse every request and still be testable.
This ADR covers clone and fetch.
Push is the next ADR.

## Decision

### Routes

New package `internal/transport/smarthttp`:

```go
type Authorize func(r *http.Request, org, repo string) error

var ErrUnauthenticated = errors.New("smarthttp: unauthenticated")

func DenyAll(*http.Request, string, string) error // returns ErrUnauthenticated
func New(s objectstore.Getter, c *cache.Cache, authorize Authorize, log *slog.Logger) http.Handler
```

| Method and path | Response |
|---|---|
| `GET /{org}/{repo}/info/refs?service=git-upload-pack` | `git upload-pack --stateless-rpc --advertise-refs`, type `application/x-git-upload-pack-advertisement` |
| `POST /{org}/{repo}/git-upload-pack` | `git upload-pack --stateless-rpc`, type `application/x-git-upload-pack-result` |
| Anything else | 404 |

- `{repo}` may end in `.git`, which is stripped.
  Names that fail `names.CheckOrg` or `names.CheckRepo` get 404.
- An `info/refs` request without `service` asks for the dumb protocol, and gets 404.
  So does `service=git-receive-pack`, until the push ADR adds it.
- Unless `upload-pack`'s output starts with the v2 pkt-line `version 2`, the advertisement starts with the pkt-lines `# service=git-upload-pack` and a flush.
  The output decides, not the request header, because a `Git-Protocol` header that fails the check below leaves git on v0.
  Both match `git http-backend` 2.54 (checked by hand).
- The advertisement is buffered and written only after `upload-pack` exits 0.
  A v0 header followed by nothing is a valid empty repository, so a failed `upload-pack` must not look like one, or `git fetch --prune` would delete every remote-tracking ref.
  Any failure gives 500 instead.
- A POST body must have the type `application/x-git-upload-pack-request`, and gets 415 otherwise.
  A `Content-Encoding: gzip` body is decompressed, because git compresses large requests.
  Other encodings get 415, and a body that isn't valid gzip gets 400.
- A POST body may hold at most 10 MiB as sent and 10 MiB after decompression, and gets 413 beyond either.
  It carries only wants and haves, so the limits stop a gzip bomb without refusing real negotiations.
  The cap on the raw body also bounds gzip headers and empty blocks, which decompress to nothing.
- Responses carry `Cache-Control: no-cache`.

### Order of checks

1. Route and names.
1. `authorize`.
   `ErrUnauthenticated` gives 401 with `WWW-Authenticate: Basic realm="margit"`, and any other error gives 403.
1. `names.Read` resolves the name to a repository ID.
   A missing claim gives 404.
1. For a POST, the content type and encoding are checked, and the whole body is read into memory and decompressed, within the limits above.
1. `cache.Read` runs git, with the buffered body as stdin.

Authorization runs before the lookup, so a refused client can't tell whether a repository exists.
The body is read before the cache lock, so a slow client doesn't hold it, and before git starts, so 413 is still possible.
`margit-store serve` passes `DenyAll`, so a deployed server answers 401 to every git request until #18 replaces `Authorize` with the `authz` seam.
Tests pass a function that allows everything.

### Running git

- git runs in its own process group, with the request's context.
  When the client disconnects, the handler kills the whole group, because `upload-pack` starts `pack-objects`, and killing only `upload-pack` leaves `pack-objects` reading the repository.
  The cache's shared lock is held until git exits.
- The environment is built from scratch, so git never sees the server's credentials:

  | Variable | Value |
  |---|---|
  | `PATH` | The server's |
  | `GIT_CONFIG_NOSYSTEM` | `1` |
  | `GIT_CONFIG_GLOBAL` | `/dev/null` |
  | `GIT_PROTOCOL` | The `Git-Protocol` request header, only if it matches `^[A-Za-z0-9=:._-]{1,256}$` |

  Host configuration, such as `safe.bareRepository=explicit`, then can't change git's behavior.
  The repository's own `config` from the cache applies.
- For a POST, stdout streams to the response.
  Once it has started, a failure can't change the status, so the handler logs it and aborts the connection with `http.ErrAbortHandler`.
  The client then sees a broken response, not a short one that ends cleanly.
- stderr is kept up to 64 KiB and logged when git fails.

The code to run git lives in `smarthttp` until SSH (phase 4) needs it too.

### Pods and manifests

The two requests of a stateless fetch can reach different pods, or one pod after a push.
If a ref moved between them, `upload-pack` refuses a want that is no longer a ref tip, and the client fails and can retry.
One server running `git http-backend` has the same race.
`uploadpack.allowReachableSHA1InWant` and similar settings stay off, so a client can only fetch what a ref names.

## Alternatives

- **`git http-backend` through `net/http/cgi`.**
  It handles gzip and the service header, but it also serves the dumb protocol and receive-pack, which configuration must keep closed.
  Its URL-to-path mapping under one project root also doesn't fit the name lookup and the cache lock.
- **A `gitexec` package now.**
  `smarthttp` is its only user until SSH.
- **Authorize after the lookup.**
  A 404 for unknown names and 401 for known ones tells an anonymous client which private repositories exist.
- **An interface for authorization.**
  A function type is enough until #18 defines the `authz` seam.
- **Pass the server's environment to git.**
  git would inherit the store credentials, and a hook or a config file could read them.

## Consequences

- No format or contract changes, and nothing breaking.
- `margit-store serve` routes Smart HTTP and answers 401 to every git request.
  The cache from ADR 0016 gets its first user, and that implementation closes #13.
- Requires git with protocol v2 (2.18 or later).
  The release image has 2.56.1.
- Tests, with real git against an `httptest` server running the handler over the fake store:
    - Clone over protocol v0 and v2, with and without `.git`, then fetch after a new push.
    - Shallow clone with `--depth 1`, and a clone of a repository with no refs.
    - An unknown repository and an invalid name give 404, and a dumb `info/refs` and `service=git-receive-pack` give 404.
    - `DenyAll` and `ErrUnauthenticated` give 401 with `WWW-Authenticate`, and another error gives 403, also for an unknown repository.
    - A refused request with an oversized or invalid body still gets 401.
    - A gzip request body works, another encoding or content type gives 415, invalid gzip gives 400, and a body over 10 MiB as sent or after decompression gives 413.
    - A `Git-Protocol` header asking for v2 that fails the check gets a v0 advertisement with the service header.
    - An `upload-pack` that fails before it writes gives 500 with no advertisement, and one that fails mid-response leaves the client with an error.
    - Cancelling a clone during packing leaves no git process of the request running.
    - A git wrapper earlier on `PATH` records its environment, which holds no variable outside the table.
    - Under `e2e`, `margit-store serve` answers 401 to `git ls-remote`.
