# 0044. Docker credential helper key for CLI tokens

- Status: accepted
- Date: 2026-12-14
- Feature: CLI: auth, org, repo, admin (phase 1), [#30](https://github.com/KimNorgaard/margit/issues/30), fixes [#320](https://github.com/KimNorgaard/margit/issues/320)
- Supersedes: in [0041](0041-cli-login-and-git-credentials.md), the sentences "`ServerURL` is `<host key>/-/margit-cli`" and "The path keeps margit's entries apart from Docker's for the same host"

## Context

With a Docker credential helper, the CLI stores a host's access and refresh tokens under `ServerURL` `<host key>/-/margit-cli` ([ADR 0041](0041-cli-login-and-git-credentials.md)).
`docker-credential-osxkeychain` matches a keychain item on its protocol and server name, and on its port and path only when the lookup names them.
Its `store` first erases every item the new URL matches.
So Docker's `get <host>` returns margit's tokens, and a `docker login` to the same host erases them ([#320](https://github.com/KimNorgaard/margit/issues/320)).
The port behaves like the path, so two margit hosts on one name with different ports also replace each other's entry.

## Decision

`ServerURL` is `https://margit-cli.invalid/` followed by the host key, for example `https://margit-cli.invalid/https://margit.example.com:8443`.
`serverURL` in `cmd/margit/store.go` builds it, and `get`, `store` and `erase` all use it.
`Username` and `Secret` stay as ADR 0041 sets them.

The key isolates entries both ways.
No `get`, `store` or `erase` for a git host reads, replaces or removes margit's entry, whether Docker or another program sends it through the same helper.
No margit operation reads, replaces or removes an entry that isn't margit's own for that host.

- Every margit key has the server name `margit-cli.invalid`, which no registry can use, because RFC 6761 reserves `.invalid`.
- No margit key has a port.
  Every margit key has a path that holds the whole host key, so a lookup by one key matches no other.
- A pathless lookup for `margit-cli.invalid` itself still matches a margit entry in `osxkeychain`.
  Only a program that names that server sends one.

| Helper | Matches a lookup by | Result with the new key |
|---|---|---|
| `osxkeychain` | protocol and server, plus port and path when the lookup names them | Isolated (run on macOS with v0.9.14 from Homebrew) |
| `wincred` | the exact URL, then the same URL with a missing path and port taken from the stored entry | Isolated (unverified, from source) |
| `secretservice` | the exact `ServerURL` string | Isolated (unverified, from source) |
| `pass` | the exact `ServerURL`, base64-encoded as a directory name | Isolated (unverified, from source) |

The `osxkeychain` run stored keys for a host with and without a port, `http://127.0.0.1:8080`, `https://[::1]:8443`, and two hosts where one name is a prefix of the other.
Each `get` returned its own entry, and a prefix of a key found nothing.
Docker's `get`, `store` and `erase` for the git host, with and without a port, left every margit entry unchanged.
The other rows come from the source of docker-credential-helpers v0.9.14.

## Alternatives

- **Keep the path, and put a fixed label on the git host, such as `margit-cli.<host>`.**
  The port still makes `osxkeychain` match keys of two margit hosts on one name.
- **Encode the host key into the server name.**
  An IPv6 literal can't be written as a label without an escape, and hex doubles the length that `pass` turns into a file name.
- **A custom scheme such as `margit://<host>`.**
  `osxkeychain` refuses any scheme other than `http` and `https`.

## Consequences

- The `ServerURL` that margit writes to a Docker credential helper changes.
  The secret's format doesn't.
  No spec names the key.
- The change breaks entries stored under the old key, because the CLI no longer reads them.
  The CLI is in no release, so it doesn't move them.
  A user who stored one logs in again, and erases the old entry with `docker-credential-<name> erase`, because Docker's lookups still match it.
- The implementation PR sets the status line of ADR 0041.
- `pass` writes the padded base64 of the `ServerURL` as a file name of at most 255 bytes, so it can store a host key of at most 162 bytes.
- Tests:
    - The test helper in `cmd/margit/store_test.go` matches lookups as `osxkeychain` does.
      It compares protocol and server, compares port and path only when the lookup names them, and erases every match before a `store`.
    - With that helper, a Docker `get` for the git host finds no margit entry.
      A Docker `store` and `erase` for the git host, and margit's operations on another host with the same name and another port, leave margit's entry unchanged.
      This test fails with the old key.
    - The same test runs against the real `docker-credential-osxkeychain` when it is on `PATH`, on a host under `.invalid`, and erases what it stored.
      CI runs on Linux without it, so there the test is skipped.
    - No CI job runs a real `pass` helper, because `pass` matches exact strings and couldn't catch this bug.
