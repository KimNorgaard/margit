# 0041. CLI login and git credentials

- Status: accepted, the sentences "`ServerURL` is `<host key>/-/margit-cli`" and "The path keeps margit's entries apart from Docker's for the same host" superseded by [0044](0044-cli-credential-helper-key.md), and the statements about `setup-git`, `get` and `erase` that [0046](0046-ephemeral-git-credential.md) lists superseded by it, the sources of the host and of the token and `http` on a loopback address in "Hosts and tokens", only for `margit pr reviewer opt-in` and `opt-out`, superseded by [0124](0124-cli-forge-destination.md), the 60-second response header timeout in "Output and timeouts for every command", only for the approval POST of `margit approve`, superseded by [0125](0125-cli-approval-retry.md), the host and token sources and loopback HTTP in "Hosts and tokens", only for `margit pr list` and `margit pr view`, superseded by [0126](0126-cli-pull-request-reads.md), host and token selection for the forge and loopback HTTP, only for CLI writes that need `Margit-Write-Intent`, superseded by [0127](0127-cli-write-destinations.md), the 60-second response header timeout, only for forge requests by `margit pr` writes and retries that need `Margit-Write-Intent`, superseded by [0128](0128-cli-write-retries.md)
- Date: 2026-12-14
- Feature: CLI: auth, org, repo, admin (phase 1), [#30](https://github.com/KimNorgaard/margit/issues/30)
- Supersedes: in [0040](0040-cli-commands-and-client.md), the imports its depguard rule allows in `cmd/margit`, and `MARGIT_TOKEN` for any chosen host

## Context

[ADR 0040](0040-cli-commands-and-client.md) gave the CLI its commands and client, with a token only from `MARGIT_TOKEN`.
Humans get margit tokens by exchanging an OIDC ID token at `POST /-/auth/token`, and the exchange refuses an ID token issued more than 10 minutes ago ([ADR 0023](0023-oidc-login.md)).
A margit token lives 8 hours, so a CLI that refreshes needs fresh ID tokens, which means storing the IdP refresh token.
git needs the same token through a credential helper ([gitcredentials](https://git-scm.com/docs/gitcredentials)).
The rules in [Lessons from Git CLIs and credential helpers](../prior-art.md#lessons-from-git-clis-and-credential-helpers) apply throughout, and this ADR names how the CLI meets them.

## Decision

### Commands

| Command | Does |
|---|---|
| `auth login` | Runs the device flow and stores the token and the refresh token for the host |
| `auth logout` | Deletes the host's entry from the store that holds it |
| `auth status` | Shows the host, the token's source, subject, scopes and expiry |
| `auth setup-git` | Makes `margit` git's only credential helper for the host |
| `auth git-credential <operation>` | The credential helper, hidden from help |

### Hosts and tokens

- One normalizer in `cmd/margit` turns every host value into `scheme://host[:port]`, as the prior-art rules say.
  The token store, the credential helper and `credential.<url>.helper` all use that key and match it exactly.
- A host is chosen by `--host`, then `MARGIT_HOST`, then the only stored host.
  With none of these, or with several stored hosts and no choice, the command is a usage error.
- One resolver gives the token for the chosen host to API calls, `auth status` and the credential helper.
- `MARGIT_TOKEN` applies only to the host in `MARGIT_HOST`, and there it wins over a stored token.
  `MARGIT_TOKEN` without `MARGIT_HOST` is a usage error, so the token never goes to a host taken from `--host` or the store by accident.
  It is never refreshed or stored.

### Login

1. `GET /-/auth/config` on the host gives the issuer, the CLI client ID and the scopes.
   The issuer must be an `https` URL with a host, as Spec 9 section 7.1 requires of `-oidc-issuer`.
1. A GET of the issuer, without a trailing `/`, followed by `/.well-known/openid-configuration` gives `device_authorization_endpoint` and `token_endpoint`.
   The response's `issuer` must equal the configured one, and both endpoints must be `https`.
1. `golang.org/x/oauth2` runs the device flow ([RFC 8628](https://www.rfc-editor.org/rfc/rfc8628)) with exactly the scopes from the config.
   It keeps polling on `authorization_pending` and adds 5 seconds on `slow_down`, and any other error ends the login with exit 1.
1. The CLI prints `verification_uri` and `user_code` to stderr.
   It refuses a `verification_uri` that isn't `https` or holds a control character.
   It doesn't open a browser.
1. It sends the ID token to `POST /-/auth/token`.
1. It replaces the host's whole entry with the margit token, the refresh token if the IdP returned one, the issuer, the client ID and the token endpoint.
   A refresh token or field from an earlier login never survives.

- Requests to the IdP use their own `http.Client`, which never carries a margit token, follows no redirect and has a 10-second timeout per request, as the server's IdP client does.
- The IdP returns a refresh token only for the scopes it needs, such as `offline_access` at Keycloak, Okta and Entra ID (unverified per IdP).
  The operator adds that scope to `-oidc-scopes`.
  Without a refresh token the CLI works until the margit token expires, then asks for a new login.

### Refresh

- A host whose entry has a refresh token is refreshed before use when its access token is missing or has less than 5 minutes left.
  API calls and the credential helper both do this.
- A refresh uses the issuer, client ID and token endpoint stored at login, and never rereads `/-/auth/config`.
  So a server whose configuration changed, or was tampered with, can't send the refresh token to another IdP.
  A user who wants the new configuration logs in again.
- A refresh runs under the store's lock:
  1. Reread the entry.
     If another process refreshed it, use that token.
  1. Check the store can be written: create the temporary file for the file store, or `store` the current secret again for a Docker helper.
  1. Run the refresh grant with `x/oauth2`.
  1. If the IdP returned a new refresh token, write it to the entry at once, before anything else can fail.
  1. A response without `id_token` ends here and asks for a new login.
     Otherwise exchange the ID token at `POST /-/auth/token` and write the new margit token.
- When the IdP rejects the refresh token, the entry loses its refresh token, and the command tells the user to run `margit auth login`.
  The reread in step 1 makes sure the rejected token is the stored one.

### Token store

The file `os.UserConfigDir()/margit/hosts.json` holds one entry per host:

```json
{
  "hosts": {
    "https://margit.example.com": {
      "credential_store": "",
      "issuer": "https://idp.example.com",
      "client_id": "margit-cli",
      "token_endpoint": "https://idp.example.com/token",
      "token": "mgt_...",
      "refresh_token": "..."
    }
  }
}
```

- The directory is created with mode 0700, and the file and its temporary files with mode 0600.
  The CLI refuses to read a file with any group or other permission bit set.
- Every change holds an advisory lock on `hosts.json.lock` for the whole read, change and write.
  It uses `syscall.Flock`, because releases build `margit` for Linux and macOS only.
- A write goes to a temporary file in the same directory, is synced, closed with its error checked, and renamed into place.
- A read or parse error other than a missing file fails the command and never leads to an overwrite.
- Unknown JSON fields fail the read, so an older CLI never drops what a newer one wrote.
- The subject, scopes and expiry are read from the token itself, which Spec 9 specifies, so the file doesn't hold a second copy.
  The CLI decodes them without checking the MAC, only to show and to decide on a refresh.

`credential_store` names a [Docker credential helper](https://github.com/docker/docker-credential-helpers) for that host, such as `osxkeychain`, `secretservice` or `pass`.
`margit auth login --credential-store <name>` sets it, and an empty value means the file.
It belongs to the host entry, so hosts can use different stores, and a login replaces it with the rest of the entry.
When a login changes the store of a host, it erases the secret from the old helper after the new one holds it.
With a helper:

- The entry in the file holds `credential_store` and the IdP fields, and no token.
- The CLI runs `docker-credential-<name>` with `store`, `get` or `erase`, using the JSON protocol of that project.
  `ServerURL` is `<host key>/-/margit-cli`, `Username` is `margit`, and `Secret` is the JSON object `{"token", "refresh_token"}`.
  The path keeps margit's entries apart from Docker's for the same host.
  How each helper treats a URL with a path is unverified, and the end-to-end tests run against a test helper.
- The secret is stored before the file names the helper.
  `logout` erases the secret before it removes the entry, so a failed erase leaves the entry for another `logout`.

### Credential helper

`auth git-credential` follows [git-credential](https://git-scm.com/docs/git-credential) and the prior-art rules.

| Operation | Does |
|---|---|
| `get` | Answers `protocol`, `host`, `username=margit` and `password=<token>` for the host |
| `erase` | Drops the stored access token of the host if it equals the `password` git sends, and keeps the refresh token |
| `store` and any other operation | Nothing, exit 0 |

- The helper splits its input on `\n` and refuses a line with `\r`, NUL or another control character, or longer than 65535 bytes.
- A request without `protocol` and `host` gets no answer.
  `protocol` and `host` go through the host normalizer, and `path` and `username` are ignored.
- The host comes from git's request, and the resolver gives its token, so `MARGIT_TOKEN` is answered only for the host in `MARGIT_HOST`.
- `erase` compares the password with the stored token, so it never drops a token that another process refreshed after git used the old one, nor a stored token after `MARGIT_TOKEN` was rejected.
- A host with no token and no refresh token, or one whose refresh failed, gets no answer, and the reason goes to stderr.
  git then tries its next helper or prompts.
- `get` doesn't send `password_expiry_utc` or the `ephemeral` attribute.
  `setup-git` leaves `margit` the only helper for the host, so no caching helper sees the token.

`auth setup-git` runs, as `gh auth setup-git` does:

```sh
git config --global --replace-all credential.<host key>.helper ''
git config --global --add credential.<host key>.helper '!<absolute path of margit> auth git-credential'
```

The empty value clears helpers from lower-priority config files for that host, and other hosts' entries stay.
The path comes from `os.Executable`, quoted for the shell.

### Output and timeouts for every command

- Human output, errors and debug logs remove C0 and C1 control characters and escape sequences from every string from the server or the IdP.
  `--json` output is JSON-escaped and stays as it is.
- The transport sets a dial timeout and a TLS handshake timeout of 10 seconds, and every request except `admin verify` a response header timeout of 60 seconds.
- Every authentication failure exits 1, including `auth status` when the host has no valid token.

### Practice in other CLIs

- `gh auth setup-git` writes the empty helper and then `!<quoted path> auth git-credential` for each host, read from `pkg/cmd/auth/shared/gitcredentials/helper_config.go` in `gh` v2.107.0.
- `gh auth git-credential` ignores `store` and `erase`, answers only `protocol=https`, and sends `ephemeral` when git offers the `authtype` capability, from `pkg/cmd/auth/gitcredential/helper.go`.
- `gh` keeps tokens in the OS keyring and falls back to `hosts.yml` (unverified in source).
  `glab` and `tea` keep them in their config files (unverified in source).

## Alternatives

- **OS keyring linked into `margit`.**
  It needs `zalando/go-keyring` and D-Bus on Linux, which headless CI runners lack.
  A Docker helper gives the same stores without linking them.
- **A git credential helper as the token store.**
  It would recurse into `margit`'s own helper, and the refresh token has no URL git would ask for.
- **No refresh token.**
  A new device login every 8 hours.
- **`erase` as a no-op, as `gh` does.**
  A revoked token gets 401 until it expires, up to 8 hours later.
- **`ephemeral` or `password_expiry_utc` in the helper's answer.**
  It matters only with a caching helper in front of `margit`, which `setup-git` removes.
- **Subject, scopes and expiry stored next to the token.**
  Two copies of one fact, which can disagree after a refresh.
- **The CLI adds `offline_access` itself.**
  Some IdPs, such as Google, refuse that scope (unverified), and the operator already lists the scopes.
- **Open a browser for the verification URL.**
  The device flow exists for sessions without one.

## Consequences

- New file formats on the user's machine: `hosts.json` and the Docker helper secret.
  Both are private to the CLI and have no spec.
  An unknown field fails the read, so a format change needs a new CLI.
- `margit` links `golang.org/x/oauth2` and `google.golang.org/protobuf`, both already in `go.mod`.
  No new module.
- The depguard rule for `cmd/margit` allows `golang.org/x/oauth2` and `google.golang.org/protobuf` in addition to what ADR 0040 lists.
  `pkg/api/margit/v1`, which the token decoder uses, is already under `pkg/api`.
  The implementation PR sets the status line of ADR 0040.
- Spec 9 section 12 drops "OAuth 2.0 device flow is not specified yet" and describes the CLI's login, exchange and refresh.
- `docs/architecture.md` says where the CLI stores tokens.
- A subject revocation still lets a human log in again through the IdP, as [Disabling must survive a new login](../prior-art.md#disabling-must-survive-a-new-login) records.
- Tests:
    - A fake IdP on `httptest` TLS serves discovery, device authorization, a token endpoint with `authorization_pending`, `slow_down`, `access_denied` and `expired_token`, and refresh grants with and without `id_token` and with rotated refresh tokens.
    - The login stores the token, and a refresh after the margin rotates the refresh token.
      A rejected refresh token is cleared, and one another process already replaced is kept.
    - Two processes refreshing at once spend the refresh token once.
    - A store that can't be written stops the refresh before the IdP sees it.
    - The file store refuses modes 0644 and 0660, an unknown field and a truncated file, and leaves the file unchanged after each failure.
    - The helper answers only an exact host, refuses `\r`, NUL and long lines, ignores `store` and unknown operations, and `erase` keeps the refresh token.
    - `MARGIT_TOKEN` is used only for `MARGIT_HOST`, is a usage error without it, and is never written to the store.
    - `erase` with a password other than the stored token leaves the store unchanged, and `get` after an `erase` refreshes.
    - A failed exchange after a refresh that rotated the refresh token leaves the new refresh token stored.
    - A refresh after `/-/auth/config` names another issuer still uses the stored issuer and token endpoint.
    - A re-login without a refresh token leaves none from the earlier login.
    - A failed `erase` in a Docker helper during `logout` leaves the entry in the file.
    - Escape sequences in a server error and in an IdP `verification_uri` don't reach the terminal.
    - A Docker helper built for the tests stores, reads and erases the secret, and a failed `store` leaves the file without the host.
    - Under `e2e`, `margit auth login` against the fake IdP and a real `margit-store serve`, then `margit auth setup-git` with `HOME` and `XDG_CONFIG_HOME` set to temporary directories, then `git clone` and `git push` of a private repository through the helper.
      `serve` trusts the fake IdP's certificate through `SSL_CERT_FILE`, which Go honors on Linux and not on macOS, so this test runs on Linux only.
    - The host normalizer has a fuzz test, and so does the helper's input parser.
