# 0046. Ephemeral git credential

- Status: proposed
- Date: 2026-12-14
- Feature: CLI: auth, org, repo, admin (phase 1), [#30](https://github.com/KimNorgaard/margit/issues/30), fixes [#327](https://github.com/KimNorgaard/margit/issues/327)
- Supersedes: in [0041](0041-cli-login-and-git-credentials.md):
    - the `auth setup-git` row of the commands
    - the `get` row of the helper's operations, and "the `password` git sends" in its `erase` row
    - "`erase` compares the password with the stored token"
    - "`get` doesn't send `password_expiry_utc` or the `ephemeral` attribute"
    - "`setup-git` leaves `margit` the only helper for the host, so no caching helper sees the token"

## Context

[ADR 0041](0041-cli-login-and-git-credentials.md) says `margit auth setup-git` leaves `margit` the only credential helper for the host, so no caching helper sees the token.
That's false.
The empty `credential.<host>.helper` value clears only helpers git reads before it.
After a successful request, git calls `store` on every configured helper, including a `credential.helper` added later to the global config or set in a repository's config, and passes margit's token to it ([#327](https://github.com/KimNorgaard/margit/issues/327)).
`margit auth logout` can't remove a token that another helper keeps.

## Decision

`margit auth git-credential get` answers in one of two forms.

| git's request | Answer |
|---|---|
| Holds `capability[]=authtype` | `capability[]=authtype`, `authtype=Bearer`, `credential=<token>`, `ephemeral=1`, `protocol`, `host` |
| Doesn't | `protocol`, `host`, `username=margit`, `password=<token>`, as before |

- git sends several `capability[]` lines, such as `capability[]=authtype` and then `capability[]=state`.
  `parseCredential` keeps every value of a key that ends in `[]`, and the helper looks for `authtype` among them.
- git sends `Authorization: Bearer <token>`, which the server already accepts (`internal/authn/token`).
- `erase` compares the stored token with `credential` when the request holds `authtype`, and with `password` otherwise.
  After a 401, git sends the Bearer token back in `credential` and sends no `password`.
- `store` and other operations still do nothing.
- `setup-git` writes the same two config entries as before.
  Its help text no longer says it makes `margit` the only helper.

What each git guarantees:

- **git 2.46 and later, over HTTP(S).**
  git sends the capability on `get`, from git's `credential.c` at v2.46.0 and v2.56.1.
  Every other helper for the URL still receives `store` with the token in `credential` and `ephemeral=1`.
  `ephemeral` asks the helper not to keep the credential, and git's documentation says helpers are still called with `store`.
  The helpers in git 2.56.1 don't keep it.
  `credential-cache` refuses an ephemeral credential.
  `credential-store`, `osxkeychain`, `libsecret` and `wincred` read only `username` and `password` and store nothing without them.
  A helper that reads `credential` and ignores `ephemeral` keeps the token.
  Git Credential Manager v3.0.2 accepts a `store` with `authtype` and `credential`, and whether it keeps an ephemeral one is unverified.
- **git before 2.46, or a caller that doesn't send the capability, such as `git credential fill` without it.**
  Every other helper receives `username=margit` and `password=<token>` and may keep it, as in #327.

margit doesn't warn about other helpers for the host, and the deployment guide states the limit for both cases.
`logout` and `erase` remove only margit's own copy, never one another helper kept.

The answers were run with git 2.56.1 and Apple git 2.54.0, an HTTP server that checks the `Authorization` header and #327's fake helpers.
git sent `Authorization: Bearer <token>`, the second helper received `store` with `credential` and `ephemeral=1` and no `password`, and `erase` after a 401 carried `credential`.

`gh auth git-credential` also sends `ephemeral` when git offers the capability ([ADR 0041](0041-cli-login-and-git-credentials.md#practice-in-other-clis)).

## Alternatives

- **Warn from `setup-git` and `auth status` when another helper is configured for the host.**
  The warning can't tell whether a helper keeps an ephemeral credential, so it also fires for `credential-cache`, which drops it.
- **`password_expiry_utc` in the answer without the capability.**
  It limits how long a helper keeps the token to the token's own lifetime, after which the token is useless anyway.
- **No answer without the capability.**
  git before 2.46, such as 2.43 in Ubuntu 24.04 (unverified), would stop working with margit.
- **`authtype=Basic` with an encoded `credential`.**
  Other helpers see the same fields, and Bearer is the scheme margit tokens use.

## Consequences

- The helper's answer changes for git 2.46 and later.
  No spec describes the helper, and no format or server contract changes.
- The change isn't breaking.
  git before 2.46 gets the old answer.
- A user with a helper that ignores `ephemeral`, or with git before 2.46, still has to remove other helpers for margit's hosts.
- Tests:
    - The helper gives the Bearer answer to a request with `capability[]=authtype` followed by `capability[]=state`, and the `username` and `password` answer to one without the capability.
    - `erase` drops the stored token on a matching `credential` with `authtype`, and on a matching `password` without it.
    - Under `e2e`, `git clone` and `git push` through the helper against `margit-store serve` succeed with a second fake helper configured after `setup-git`.
      The fake helper's `store` input holds `ephemeral=1` and no `password`.
      This test fails without the change.
      It is skipped when `git version` is older than 2.46.
