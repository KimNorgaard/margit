# 0111. Images from the repository in rendered Markdown

- Status: accepted, the rule that a page only links to the image route from a tag that the filter wrote, only for the page of an image file, and the limit of 8 images at once, only because raw files share its turns, superseded by [0116](0116-raw-files.md)
- Date: 2026-12-27
- Feature: [Rendered Markdown and code highlighting #1003](https://github.com/KimNorgaard/margit/issues/1003) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, only for the image route and the tags below:
    - "An image becomes a link to it", "Inside a link it is only that text" and the attributes of `h1` to `h6` in [0103](0103-rendered-repository-text.md#filter)
    - The limit of 1 MiB, "Show metadata alone for binary" files, and the policy in [0074](0074-web-ui-architecture.md#content-safety)

## Context

The web UI shows every image in Markdown as a link, so a README that starts with a logo starts with the word "margit".
[ADR 0103](0103-rendered-repository-text.md#links-and-images) left images from the repository for a later decision, because they need a route that serves repository bytes as images.
Anyone who can push chooses these bytes.
Gitea and Gogs served stored SVG files that ran script on the server's origin ([lessons](../prior-art.md#raw-content)).
Many logos are SVG files, and many READMEs pick a dark or a light one with `<picture>`.

## Decision

The forge shows images from the same repository in Markdown files.
Images from other sites stay links.
The content security policy of the pages doesn't change.

### Route

`GET /{org}/{repo}/image/{path...}?ref=<ref>` returns one image, with the visitor's own access to the repository.
A page only links to this route from an `img` or `source` tag that the filter wrote.

| Type | Recognized by |
|---|---|
| `image/png`, `image/jpeg`, `image/gif`, `image/webp` | The signature at the start of the file |
| `image/svg+xml` | A path that ends in `.svg`, and content that is UTF-8 without a NUL character |

- The [raw content rules](../prior-art.md#raw-content) say that margit never takes a content type from a file name or by sniffing.
  This route is an exception, because the type comes from this fixed list and the headers below apply.
- Any other file is a 404, like a missing one or a repository that the visitor can't read.
- Every answer has these headers.
  The last two keep an SVG file from running as a page of the forge's origin when somebody opens its URL.

| Header | Value |
|---|---|
| `Cache-Control` | `no-store` |
| `Cross-Origin-Resource-Policy` | `same-origin` |
| `X-Content-Type-Options` | `nosniff` |
| `Content-Disposition` | `attachment` |
| `Content-Security-Policy` | `default-src 'none'; style-src 'unsafe-inline'; sandbox` |

- In a trial with these headers, Chrome showed an SVG file in an `img` tag, ran no script in it and loaded nothing for it.
  Opening its URL only downloaded it.
  Firefox and Safari are not tested yet, and the pull request that builds this tests them.
- An image is at most 5 MiB.
  The forge reads nothing of a file whose declared length is over that, and never more than the limit plus one byte.
  `pkg/client` gets a new method `GetBlobLimited` with the limit as a parameter, and `PreviewLimit` stays 1 MiB for pages.
- A pod serves at most 8 images at once, apart from the limit of 16 pages.
  A request waits up to 5 seconds for its turn and is then a 503.
  It keeps its turn until the response is written, for at most 30 seconds.
- A request with a `Sec-Fetch-Site` header other than `same-origin` or `none` is a 403 before it waits for a turn.

### Markup

The filter of `internal/markup` keeps these tags in the profile `file`.

| Tag | Attributes |
|---|---|
| `img` | `src`, `alt`, `title`, and `width` and `height` as whole numbers from 1 to 4096. The filter adds `loading="lazy"` |
| `picture` | None |
| `source` | `srcset` with one path and no size, and `media`, which must be `(prefers-color-scheme: dark)` or `(prefers-color-scheme: light)` |
| `h1` to `h6` | `align`, as for `p` today, because many READMEs center a logo in a heading |

- A `picture` stays only if it holds nothing but `source` tags, one `img` and white space.
  Otherwise its tag is left out and its content stays, because an unclosed `picture` holds the rest of the file.
- A `source` with another `media` or another form of `srcset` is left out.
  Without its `media` it would always replace the `img`.
- An image inside a link is shown there, and the link keeps its target.
- A path is resolved like a link's, so it can't leave the repository or the ref.
- An image whose path isn't in the repository, or whose name has another extension than `.png`, `.jpg`, `.jpeg`, `.gif`, `.webp` or `.svg`, is shown as in ADR 0103.
  A `picture` with such an `img` is shown as that image alone, and a `source` with such a path is left out.
- A text shows at most 50 images, counting each `source`.
  Later ones are shown as in ADR 0103.
- An image is never wider than the text.
- The profile `comment` shows no images, because a comment has no path or ref to resolve them against.

## Alternatives

- **Images from other sites, loaded by the browser** tell those sites who reads the page and when.
- **Images from other sites, through a proxy** make the forge request any URL that a README names.
  That needs outgoing access, protection for internal addresses, and a cache.
- **Images inside the page as `data:` URLs** need a weaker policy, and the page would wait for all of them.
- **No SVG** is simpler and leaves out most logos, margit's own included.
- **A separate origin for images** needs a second host name and certificate for each installation, and another way to check access to private repositories.
- **Checking or rewriting images** needs a decoder for each format in the forge, which then reads hostile files itself.

## Consequences

- No storage format, API or invariant changes.
  `pkg/client` gains one method, and the change isn't breaking.
- Badges from other sites stay links.
- Each image is one more Storage API call, and one more for a signed-in visitor's session, on every view, because nothing is cached.
- 8 images of 5 MiB take up to 40 MiB of memory in a pod.
- Slow readers can hold all 8 turns, and other visitors' images then fail until they reload the page.
- An image can show any picture inside the border of the rendered text, such as a false sign-in form, and a link around it can lead to another site.
  A link with a text such as "Sign in" can do that today.
- A small image can be slow for the visitor's browser to draw, because the forge doesn't decode images.
- A Git LFS file shows its alternative text, because the repository only has a pointer to it.
- `docs/ui.md`, `docs/prior-art.md`, the architecture, the threat model and the deployment guide change with the implementation.
- Tests:
    - The fuzz target of the filter also checks that each `src` and `srcset` is a path of the image route in the same repository.
    - The route refuses requests from other sites, HTML, PDF and text with the extension of an image, a file over the limit, and a private repository without access.
    - Every answer has the headers above, errors included.
    - The text after an unclosed `picture` stays on the page.
    - In a browser, an SVG file with a script and an outside reference shows in a page without running or loading either, and opening its URL only downloads it.
