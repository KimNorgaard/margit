# 0074. Web UI architecture

- Status: accepted, the read-only limit for browser pull request forms superseded by [0090](0090-browser-review-actions.md), the read-only limit for browser merge reservations superseded by [0092](0092-browser-merge.md), the read-only limit for browser reviewer assignment superseded by [0095](0095-browser-reviewer-assignment.md), the read-only limit for the browser form that edits a description superseded by [0105](0105-pull-request-description.md), the rules to escape repository text and that only trusted templates produce markup, only for the text that 0103 lists, superseded by [0103](0103-rendered-repository-text.md), the limit of 1 MiB, the metadata alone for binary files and the policy, only for the image route, superseded by [0111](0111-repository-images.md), the limit of 1 MiB, the metadata alone for binary, invalid UTF-8 or oversized files and the policy, only for the raw route and the page of an image file, superseded by [0116](0116-raw-files.md), the use of htmx for optional updates, with the rules to test and vendor it and the fallback to ordinary navigation if it fails vetting or requires weaker CSP, superseded by [0117](0117-page-updates.md), the rule in "Process and credentials" that the forge never imports storage internals, only for imports of `internal/metrics` by `cmd/margit-forge`, superseded by [0129](0129-forge-metrics-listener.md), and only for imports of `internal/tracing` by `cmd/margit-forge`, superseded by [0130](0130-optional-request-tracing.md), forge imports of shared server configuration parsing superseded by [0142](0142-server-configuration-files.md)
- Date: 2026-12-22
- Feature: Web UI, [#53](https://github.com/KimNorgaard/margit/issues/53)

## Context

The [repository browser](../ui.md) needs to work in an isolated network before the Forge API, Postgres or OpenFGA is available.
The [Storage API](../spec/13-storage-api.md) accepts bearer tokens and Basic credentials.
[Browser login](0023-oidc-login.md) displays a token once and starts no UI session.
[Prior failures](../prior-art.md#lessons-for-the-web-ui) show how a preview can turn repository data into active page content.

## Decision

### Process and credentials

- Start the [planned forge binary](0001-project-layout.md), `cmd/margit-forge`, with read-only pages in `internal/transport/webui`.
  It runs on its own HTTPS origin without a projector or database.
- The server calls one configured HTTPS Storage API through `pkg/client`, adding browse methods there.
  It never follows redirects, reads the bucket or imports storage internals.
- A tree URL uses `/{org}/{repo}/tree/{path}?ref=refs/heads/main`.
  Encode path segments and the full ref separately.
- Public browsing sends no credentials.
  Never forward browser authorization headers or cookies to storage or use a shared service token.
- Keep #53 in ADR until both this proposal and the browser session ADR are accepted.
  The session ADR must define token acquisition, storage, expiry, revocation, logout and CSRF protection before implementation starts.
  The browser presents a secure, HTTP-only session cookie to the UI.
  Only the UI server sends the user's bearer token to storage.
  Keep tokens out of URLs and page scripts.

### Rendering and dependencies

- Render compact, keyboard-accessible pages with typed [templ](https://templ.guide/core-concepts/components/) components and handwritten CSS.
  Normal links work without JavaScript.
- Use [htmx 4](https://four.htmx.org/docs/) only for optional updates that select content from the same authorized full pages.
  Avoid evaluated expressions, injected styles and persistent history caches.
  Ship htmx only after browser tests confirm these restrictions under the production CSP.
  No separate fragment endpoints.
- Apply the [dependency criteria](../dependencies.md#adding-a-dependency) before adoption.
  Review generator and runtime dependencies separately.
  Pin both to one release, regenerate on upgrades and check for drift in CI.
- Vendor htmx without extensions.
  Record source, version, licence and checksum, verify the bytes in CI and include the script in the release SBOM.
  Embed assets with `go:embed`.
  No npm, CDN or external fonts.

### Content safety

Escape repository text, including READMEs.
Preview at most 1 MiB of UTF-8 text per file to bound buffering and HTML expansion.
Reject oversized responses by length when known and read at most 1 MiB plus one byte regardless of headers.
Show metadata alone for binary, invalid UTF-8 or oversized files.
Only trusted templates produce markup and htmx attributes.
Never swap raw file responses into pages.
Set `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer` and this CSP on pages and errors.

```text
default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self';
connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'
```

## Alternatives

- `html/template` escapes by context but resolves named template calls and field lookups at runtime.
  For shared tree rows, breadcrumbs and diff views, templ generates typed Go calls in place of hand-written wrappers and checks for mismatched inputs across pages.
  Use `html/template` if the vetting record cannot demonstrate substantial savings or another criterion rejects templ.
- Plain JavaScript needs custom swap logic.
  Keep ordinary navigation if htmx fails vetting or requires weaker CSP.
- A React SPA adds a build toolchain and client-side routing for pages that already have URLs.
- Serving pages from storage puts template code beside signing keys.

## Consequences

- Operators run another process and page loads make API calls.
- No storage format, API or invariant changes.
  The change is additive.
- Test hostile content, credential isolation, headers on errors, keyboard navigation, disabled JavaScript and history after logout against a local store.
  Test binary files and both sides of the preview limit with and without a declared length.
  Run browser tests offline with the production CSP.
