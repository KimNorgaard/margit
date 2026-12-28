# 0116. Raw files and image files in the web UI

- Status: proposed
- Date: 2026-12-28
- Feature: Web UI, [#53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, only for the raw route and the page of an image file:
    - The limit of 1 MiB, "Show metadata alone for binary, invalid UTF-8 or oversized files", and the policy in [0074](0074-web-ui-architecture.md#content-safety)
    - "A page only links to this route from an `img` or `source` tag that the filter wrote", and the limit of 8 images at once, in [0111](0111-repository-images.md#route)

## Context

The web UI has no way to get a file out of a repository.
A binary file, an image or a text file over 1 MiB shows only its size.
[ADR 0074](0074-web-ui-architecture.md) allows no more than that, and [ADR 0111](0111-repository-images.md) made an exception only for images in Markdown.
Anyone who can push chooses the bytes of a file, so a file must never run as a page of the forge's origin ([lessons](../prior-art.md#raw-content)).

## Decision

A file page links to the raw file, and the page of an image file shows the image.

### Raw route

`GET /{org}/{repo}/raw/{path...}?ref=<ref>` returns the bytes of one file, with the visitor's own access to the repository.

| File | `Content-Type` | `Content-Disposition` |
|---|---|---|
| UTF-8 without a NUL character | `text/plain; charset=utf-8` | None |
| Any other file, or any file with `download=1` in the query | `application/octet-stream` | `attachment` |

- The file name never decides the type, so HTML and SVG files show their source.
- Every answer from the route has these headers, errors included.

| Header | Value |
|---|---|
| `Cache-Control` | `no-store` |
| `Cross-Origin-Resource-Policy` | `same-origin` |
| `X-Content-Type-Options` | `nosniff` |
| `Content-Security-Policy` | `default-src 'none'; frame-ancestors 'none'; sandbox` |

- The one exception is a visitor whose session cookie is refused, for example because the session was revoked.
  They get the page "Session ended" with a link to sign in, and the policy of the pages.
  A visitor without a cookie is anonymous, as on other pages.
- A missing file, a file over the limit and a repository that the visitor can't read are a 404 in plain text.
- A file is at most 5 MiB, as for images.
  The file page has no links to the raw file if the file is larger or its size is unknown.
- Raw files and images share the 8 turns of ADR 0111, with the same wait of 5 seconds and the same limit of 30 seconds.
- A request with a `Sec-Fetch-Site` header other than `same-origin` or `none` gets no file.
  With `Sec-Fetch-Dest: document` it is redirected to the file page, so a link on another site still leads to the file.
  Any other is a 403.
  Both answers come before the wait for a turn and before the forge looks at the repository.
  Otherwise another site could open a download, see whether the browser saves it or shows an error, and learn which private repositories the visitor can read.

### Image files

- The page of a file shows the image if the path ends in `.png`, `.jpg`, `.jpeg`, `.gif`, `.webp` or `.svg` and the file is at most 5 MiB.
  The `img` tag points to the image route of ADR 0111, which doesn't change.
- The page reads at most 1 MiB of a file, as today.
  If it has read the file and the content is not an image by the rules of ADR 0111, it shows the file as today.
  A larger file that isn't an image shows as a broken image with its name.
- An SVG file that the page has read also has a link to its source, like a Markdown file.
- The image is never wider than the page.

## Alternatives

- Send visitors to the Storage API for the bytes.
  It has no browser session, so private files wouldn't work.
- Serve raw files from a second host name, as GitHub does.
  A file could then never reach the forge's cookies, but every installation would need another name and certificate.
- Show the image from the raw route.
  It would need the image types there, and the raw route has only two types.
- Stream files of any size.
  A slow visitor could then hold a connection to storage and one of its git processes for a long time.
- Give raw files more than 30 seconds.
  Slow downloads would then keep images from others for longer.

## Consequences

- No format or public API changes, and the change is not breaking.
- A larger file still needs git.
- A download of 5 MiB fails on a connection slower than about 1.4 Mbit/s, or on a faster one when storage answers slowly.
- Memory for images and raw files stays at 40 MiB for each pod.
- Many raw downloads at once can delay images, or make them fail with a 503.
- A browser that doesn't send `Sec-Fetch-Site` isn't redirected or refused.
  The headers still keep another site from framing the file or running it as a script, but that site can learn whether the visitor can read it.
- In a trial with a policy without `frame-ancestors`, Chrome showed a raw text file and saved a download under its own name.
  Firefox and Safari are not tested yet, and the pull request that builds this tests them.
- `docs/ui.md`, `docs/prior-art.md`, the architecture, the threat model and the deployment guide change with the implementation.
- Tests:
    - HTML and SVG are plain text, and files that aren't UTF-8 are attachments.
    - Every answer has the headers above, errors and malformed paths included.
    - The route refuses a file over the limit and a private repository without access.
    - Requests from other sites get the same answer for a file that exists and one that doesn't.
    - A visitor with a refused session cookie gets the page to sign in.
    - The page of an image file shows it, and a file up to 1 MiB that only has the extension of an image is shown as today.
