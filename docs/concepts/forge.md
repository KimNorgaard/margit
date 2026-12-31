# Web UI and pull requests

`margit-forge` is a separate, optional HTTP server that renders repository pages and pull request workflows on the server.
It holds no object store credentials, no signing keys, and no local Git clones; instead, it speaks to `margit-store` over HTTPS as an API client.

## Browsing and Progressive Enhancement

Repository pages render complete HTML on the server with a strict Content Security Policy that blocks inline scripts, inline styles, and third-party origins:

- Visitors can browse organizations, repositories, branches, tags, directory trees (with last-commit summaries and rendered `README` files), syntax-highlighted source files, images, commit histories, diffs, and branch comparisons.
- Markdown and syntax highlighting run in short-lived, unprivileged child processes (`margit-forge render`) capped in CPU time, memory, and output size, and rendered HTML passes through an explicit tag and attribute allowlist so repository files cannot break out into the surrounding page.
- A small external script adds interactive touches such as filtering repository and ref menus, `t` fuzzy file search, line-range selection, copy buttons, and instant light/dark theme switching, while every navigation and search form degrades cleanly without JavaScript.

## Browser sessions

When OIDC sign-in is configured on `margit-forge`, the forge acts as its own confidential OIDC client using authorization code flow with PKCE (`S256`).
After verifying the ID token, `margit-forge` calls `margit-store`'s internal `/-/sessions` endpoint (authenticated by a shared session secret) to create an 8-hour browser session in the bucket:

- The browser receives an `__Host-` cookie containing only the session ID and a random 32-byte secret; `margit-store` stores only the SHA-256 digest of that secret.
- On each page view, `margit-forge` exchanges the session with `margit-store` for a short-lived (5-minute), **read-only** access token scoped to that single request.
  `host:admin` is stripped and repository write scopes are downgraded to `read`, so a stolen forge token cannot push code or administer the host.
- If a session expires, is logged out (recorded via a create-only marker object in `sessions/<id>/ended`), or is revoked by an administrator, `margit-forge` shows an explicit error page rather than silently dropping the viewer back to anonymous mode.

## Profiles and pull requests in PostgreSQL

When `-database-dsn-file` is configured, `margit-forge` connects to a dedicated PostgreSQL schema (`margit_collaboration`) using a least-privilege role (`forge_serve`) with column-level `SELECT`, `INSERT`, and `UPDATE` grants:

- **Profiles:** each canonical storage account gets at most one permanent handle (either derived from a verified OIDC claim such as email, or `user-<16 base32 chars>`).
  Handles are display identifiers only; all ownership and reviewer records reference immutable storage account ULIDs.
- **Pull requests and versions:** opening a pull request records its source and target branches alongside a first **version** capturing the exact source tip OID, target tip OID, and merge-base OID.
  When new commits are pushed to the source branch, refreshing the pull request (manually, or automatically every 30 seconds when `-automatic-versions` is enabled) appends a new version while preserving earlier versions and their review comments.
- **Write intents and idempotency:** every mutating Forge API call requires an `Idempotency-Key` and a `Margit-Write-Intent` (or `Margit-Reviewer-Consent`) token tied to the forge's CSRF key, the caller's account, and the repository.
  Rotating the CSRF key after any database or bucket restore causes delayed pre-restore requests to fail safely with HTTP `409` or `403` instead of replaying against restored state.
- **Opt-in reviewer directory:** writers are never searchable in a repository until they explicitly opt in (`margit pr reviewer opt-in` or `/<org>/<repo>/reviewers`), and listings expire after 30 days unless renewed.

## Why approvals confirm on `margit-store`

Because `margit-forge` is designed to be untrusted for enforcing repository branch rules, it holds no credential capable of recording an approval in a repository's WAL on a user's behalf.

Instead, `margit-store` and `margit-forge` run on **separate hostnames** (for example, `git.example.com` and `forge.example.com`) so browsers never share `__Host-` cookies between them:

1. On an open, registered pull request page, `margit-forge` renders an **Approve** link pointing to `margit-store`'s `/-/review/approve` route.
1. Following that link signs the reviewer directly into `margit-store` via OIDC, issuing a 30-minute confirmation cookie bound to that reviewer and pull request version.
1. `margit-store` renders the exact diff between the registered merge base and source commit on its own origin with scripts disabled, and commits the signed approval WAL entry only when the reviewer submits that confirmation form (or approves directly from the terminal with `margit approve`).

For merges (`-api-merges`), `margit-forge` reserves the merge operation in PostgreSQL and forwards the caller's bearer token together with its own forge client credential to `margit-store`, while a background loop (`-recover-merges`) polls `margit-store` for merge receipts and cancels reservations that pass their 15-minute deadline without committing.
