# CLI reference (`margit`)

`margit` is the command-line client for developers and administrators.
It calls the public Storage API and Forge API over HTTP and links no server packages.

See [Command compatibility](command-compatibility.md) for help, version output and argument parsing across the client and both servers.

Exit codes across all subcommands:

- `0`: command succeeded.
- `1`: API refusal, network failure, expired token on `auth status`, or problems reported by `admin verify`.
- `2`: invalid command-line flags, arguments, or environment variable combinations.

## Global flags and environment variables

| Flag or variable | Applies to | Behavior |
|---|---|---|
| `--host <host>` | Storage commands and `margit pr` writes | Storage server origin (`host[:port]` implies `https://host[:port]`; `http://` is accepted **only** for loopback addresses on storage-only commands). Rejected on `margit pr list`, `pr view`, and `pr reviewer`. |
| `--json` | All API commands | Print the response as single-line JSON on `stdout`. |
| `--version`, `-v` | Root | Print `margit version <version>`. The `margit version` subcommand prints `margit <version>`. |
| `MARGIT_HOST` | Storage commands and `pr` writes | Fallback storage origin when `--host` is omitted (before falling back to the sole host stored in `hosts.json`). |
| `MARGIT_TOKEN` | Storage commands and `pr` writes | Bearer token (`mgt_...`) overriding stored credentials for `MARGIT_HOST`. Setting `MARGIT_TOKEN` without `MARGIT_HOST` exits `2`. |
| `MARGIT_FORGE_HOST` | All `margit pr` commands | **Required** on `margit pr`. Forge origin (`host[:port]` or `https://host[:port]`; HTTPS is required even on loopback). |
| `MARGIT_FORGE_TOKEN` | All `margit pr` commands | **Required** on `margit pr`. Human bearer token (`mgt_...`) sent to `MARGIT_FORGE_HOST`. |
| `HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY` | All network calls | Standard proxy environment variables. |

## Local configuration and retry files

Under the user's OS configuration directory (`~/.config/margit/` on Linux, `~/Library/Application Support/margit/` on macOS):

- `hosts.json` (mode `0600`): stores OIDC access and refresh tokens per storage host unless `--credential-store` is used.
- `approvals/<operation-ulid>.json` (directory `0700`, file `0600`): stores pending `margit approve` parameters (without credentials) before sending, removed once confirmed or terminally refused.
- `pr-writes/<key-ulid>.json` (directory `0700`, file `0600`): stores pending `margit pr` write parameters, intent value, and idempotency key (without credentials) so interrupted requests can be safely settled with `margit pr retry`.

## Authentication (`margit auth`)

| Command | Description |
|---|---|
| `margit auth login [--credential-store <name>]` | Authenticate via the OIDC device flow and store tokens in `hosts.json` or `docker-credential-<name>` (for example, `osxkeychain`). |
| `margit auth status` | Print token source, subject, scopes, and expiry (exits `1` if expired). Does not verify the token against the server. |
| `margit auth logout` | Remove stored credentials for the target host from `hosts.json` and any configured credential helper. |
| `margit auth setup-git` | Configure `credential.<host>.helper` in global Git config to invoke `margit auth git-credential`, refreshing OIDC tokens transparently before expiry. |

## Organizations and repositories (`margit org`, `margit repo`)

| Command | Required scope | Description |
|---|---|---|
| `margit org create <org>` | `host:admin` | Create organization `<org>`. |
| `margit org view <org>` | `host:admin` | Show organization ID and name. |
| `margit repo create <org>/<repo> [--default-branch <ref>]` | `<org>/*:admin` | Create a private repository (`--default-branch` takes a full ref name, defaulting on the server to `refs/heads/main`). |
| `margit repo list <org>` | Read on visible repos | List repositories in `<org>` that the caller may read. |
| `margit repo view <org>/<repo>` | Read on `<org>/<repo>` | Show repository ID, default branch, and visibility. |
| `margit repo edit <org>/<repo> [--default-branch <ref>] [--visibility public\|private]` | `<org>/<repo>:admin` | Change default branch, visibility, or both (at least one flag is required). |
| `margit repo ref-policy view <org>/<repo>` | Read on `<org>/<repo>` | Show the stored branch rules and policy revision. Sign in to read a policy with SSH signer pins. |
| `margit repo ref-policy replace <org>/<repo> --repo-id ID --file F (--dry-run or --apply or --renew)` | `<org>/<repo>:admin` | Preview or replace the complete policy, or deliberately renew its revision after restore. |

Use `margit repo ref-policy view netic/gitops --json` to read the complete [ref policy](../spec/13-storage-api.md#63-ref-policy) directly from storage.
An empty revision means no policy has been set.
An empty rule list with a revision means an administrator explicitly stored an empty policy.

### Replace branch protection

Use the storage host and a token scoped to `netic/gitops:admin`.
The forge and PostgreSQL can be offline.
This example requires jq and an existing rule for `refs/heads/main`.
Use a private working directory and keep the repository ID with the policy you read.

```sh
set -eu
umask 077
repo=netic/gitops
margit repo view "$repo" --json > repository.json
id=$(jq -er .id repository.json)
margit repo ref-policy view "$repo" --json > current.json
jq -e '
  if any(.rules[]; .ref == "refs/heads/main" and .required_approvals < 2)
  then (.rules[] | select(.ref == "refs/heads/main").required_approvals) = 2
  else error("expected a main rule with fewer than two approvals")
  end
' current.json > proposed.json
margit repo ref-policy replace "$repo" --repo-id "$id" --file proposed.json --dry-run
```

Supply only one mode flag per invocation.
Omit unused modes entirely, even in scripts that normally pass `=false`.
Check the proposed rules and the repository ID before applying the change.
Omitting a rule removes it.
Preserve the revision and any `ssh_signers_version`, even when removing the last signer.
This release can keep or remove a required signer on a branch.
It [cannot add one](../adr/0134-required-ssh-signatures.md), even if another branch already requires that signer.
The preview does not establish write access or check server limits.

```sh
margit repo ref-policy replace "$repo" --repo-id "$id" --file proposed.json --apply --json
```

An ordinary replacement skips the write when the rules match.
After a lost reply, retry with the same file, host and ID.
A match establishes the current state without proving who wrote it.
Stop on a competing edit and compare both policies before preparing a new change.
For `manifest_too_large`, [make room first](../adr/0119-check-and-policy-manifest-cap.md).

During [restore](../adr/0093-ref-policy.md#restore), suspend controllers and isolate storage.
Use `--renew` with a fresh, unchanged policy file.
Reread and verify the expected rules and a changed revision before reopening access, including after a lost reply.

## SSH commit signing keys (`margit signer-key`)

Requires canonical accounts enabled on `margit-store` and a human token with `write` or `admin` scope on at least one repository:

| Command | Description |
|---|---|
| `margit signer-key add <key-file> [--title <title>]` | Read `<key-file>.pub` (or `<key-file>`) and invoke `ssh-keygen -Y sign` (OpenSSH 8.1+) to prove possession over the target server URL and caller account. |
| `margit signer-key list` | List the caller's active and removed SSH signing keys. |
| `margit signer-key remove <fingerprint>` | Permanently remove key `SHA256:...` (with `host:admin`, a human administrator can also remove keys belonging to another account). |

## Checks and approvals (`margit status`, `margit approve`)

- **`margit status <org>/<repo> <commit-oid>`**
  Lists current native CI check results for a full 40-character lowercase hex commit SHA-1.
  Exits `0` whenever the list is read (even if checks failed or no checks exist).
  With `--json`, includes the repository's review `marker`.

- **`margit approve <org>/<repo> <pull-request-id> <version-id> [flags]`**
  Submits a signed approval directly to `margit-store` after prompting on `stderr`/`stdin` for a fresh 6-character confirmation code.
  All eight binding flags are required on a new approval:
    - `--repository-id <ulid>`
    - `--marker <marker>`
    - `--source-ref-raw <std-base64>` and `--target-ref-raw <std-base64>` (standard base64 from diff headers `Margit-Source-Ref-Raw` / `Margit-Target-Ref-Raw`)
    - `--source-oid <oid>`, `--target-oid <oid>`, and `--merge-base <oid>`
    - `--latest-withdrawal-seq <uint64>` (`0` if the caller has never withdrawn an approval on this repository)

- **`margit approve --retry <operation-id>`**
  Retries an interrupted approval from `approvals/<operation-id>.json` using the same storage host, account, and login subject (takes no positional arguments or binding flags).

## Pull requests (`margit pr`)

All `margit pr` commands require `MARGIT_FORGE_HOST` (`https://`) and `MARGIT_FORGE_TOKEN`.

### Read and reviewer-listing commands (forge only; `--host` rejected)

| Command | Description |
|---|---|
| `margit pr list <org>/<repo> [--limit <1..10000>]` | List the newest pull requests across all states (default `30`). |
| `margit pr view <org>/<repo> <pull-request-id>` | Show title, state, description and revision, recorded version commits, branch movement, and fast-forward status. |
| `margit pr reviewer opt-in <org>/<repo>` | Opt in to be searchable as a reviewer in `<org>/<repo>` for 30 days (prompts for a 6-character confirmation code). |
| `margit pr reviewer opt-out <org>/<repo>` | Withdraw reviewer listing in `<org>/<repo>` (prompts for confirmation code). |

### Mutating pull request commands (require both storage login and forge env vars on distinct HTTPS origins)

Before sending, each command verifies that storage and `margit-forge` resolve the caller to the exact same account ULID and repository ULID (`GET {repo}/write-intent/checked`), saves a retry file in `pr-writes/<key>.json`, prints the `margit pr retry` command on `stderr`, and prompts for a 6-character confirmation code:

| Command | Description |
|---|---|
| `margit pr open <org>/<repo> --title <text> --source-ref <ref> --target-ref <ref> [--description-file <path>]` | Open a pull request between two `refs/heads/...` branches (`--title` 1–256 chars; total JSON body <= 16 KiB). |
| `margit pr refresh <org>/<repo> <pull-request-id> <version-id>` | Add a new version to an open pull request currently at `<version-id>`. |
| `margit pr comment <org>/<repo> <pull-request-id> <version-id> --body-file <path> [--parent-id <comment-id>]` | Post a comment or reply on `<version-id>` (UTF-8 without NUL; total JSON body <= 16 KiB). |
| `margit pr assign <org>/<repo> <pull-request-id> <handle>` | Assign an opted-in reviewer by handle (pass `--` before handles starting with `-`). |
| `margit pr unassign <org>/<repo> <pull-request-id> <handle>` | Remove a reviewer assignment. |
| `margit pr edit <org>/<repo> <pull-request-id>` | Display current description and revision on `stderr`, prompt for a replacement file path (empty file clears description), and update it (opener only). |
| `margit pr close <org>/<repo> <pull-request-id> <version-id>` | Close an open pull request at `<version-id>` without merging. |
| `margit pr merge <org>/<repo> <pull-request-id> <version-id>` | Request a fast-forward merge of `<version-id>` (requires `-api-merges` and `-recover-merges` on the forge). |
| `margit pr retry <key>` | Retry a pending request saved in `pr-writes/<key>.json`. |

## Host administration (`margit admin`)

Requires a `host:admin` token:

| Command | Description |
|---|---|
| `margit admin token issue --name <name> --scope <scope>... --ttl <duration>` | Issue a service-account token (`--ttl` up to `8784h`; cannot issue `host:admin`). Prints raw token to `stdout` and metadata to `stderr`. |
| `margit admin token revoke (--id <ulid> \| --subject <subject>)` | Revoke one token/session ID or all credentials issued up to now for `<subject>`. |
| `margit admin account suspend --subject <subject>` | Suspend a canonical human account (`oidc-<32 hex>:<sub>`); see [Suspend and reactivate an account](../how-to/authentication.md#suspend-and-reactivate-an-account). |
| `margit admin account reactivate --subject <subject> --event-id <ulid>` | Lift the named suspension event (cannot reactivate the caller's own account). |
| `margit admin verify <org>/<repo> [--git]` | Verify manifest, checkpoint chain, WAL signatures, and pack digests (`--git` also unpacks and verifies Git objects and pack indexes on the server). Exits `1` if any problem is found. |
| `margit admin usage <org>/<repo>` | Show manifest sequence, ref count, pack count, pack/index byte totals, unfolded WAL entries, and checkpoint status. |
