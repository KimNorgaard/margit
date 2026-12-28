# 0103. Rendered Markdown and highlighted code

- Status: accepted, images as links and as text inside links, only for images in the repository, and the attributes of `h1` to `h6` superseded by [0111](0111-repository-images.md), the directories whose README is shown superseded by [0122](0122-directory-readmes.md)
- Date: 2026-12-26
- Feature: [Rendered Markdown and code highlighting #1003](https://github.com/KimNorgaard/margit/issues/1003) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, only for the text listed below: "Escape repository text, including READMEs" and "Only trusted templates produce markup" in [0074](0074-web-ui-architecture.md#content-safety)

## Context

The web UI shows all repository text escaped, so a README and a comment appear as their Markdown source.
Anyone who can push or comment chooses this text, and a signed-in visitor's page shows it from the forge's origin.
Rendering it adds three risks, which are active content, text that looks like margit's own page, and files written to be slow.
In a trial, a 256 KiB file kept the Markdown parser goldmark busy for more than 2 seconds, and an 18 KB table became 90 MB of HTML.
A 200 KB file kept a lexer of the highlighter chroma busy for 92 seconds.
A caller can't stop goldmark at all, and can stop chroma only between tokens.

## Decision

The forge renders on the server, in a child process that it can stop.
Pages get no new script, and the content security policy of ADR 0074 doesn't change.

| Text | Shown as |
|---|---|
| Files ending in `.md` or `.markdown`, also as the README of the root directory | Markdown, profile `file`. The file page links to the source with `?plain=1` |
| Pull request comments and [descriptions](0105-pull-request-description.md) | Markdown, profile `comment` |
| Other text files, diffs and code blocks with a known language | Highlighted code |

Commit messages, titles and names stay escaped.

### Rendering

- Markdown is GitHub Flavored Markdown, parsed by [goldmark](https://github.com/yuin/goldmark).
- [chroma](https://github.com/alecthomas/chroma) splits code into tokens.
  The file name or the code block's language picks the lexer, never the content.
  margit writes the HTML itself, with a few CSS classes for groups of token types.
  A token that spans lines gets one element for each line, so lines can be placed in a diff.
  If the tokens joined together aren't exactly the input, the text stays uncolored, because some lexers add or drop characters.
- In a diff, the old and the new side of each hunk are separate texts, since a page has no more of the file.
  A hunk that starts inside a comment can therefore have wrong colors.
- A Mermaid block is code like any other.
  Drawing it needs its own ADR.
- goldmark, chroma with its module `regexp2`, and `golang.org/x/net` need records under the [dependency criteria](../dependencies.md#adding-a-dependency) in the pull request that adds them.
  If one fails, its part isn't built.

### Filter

A new package, `internal/markup`, parses goldmark's HTML into a tree with `golang.org/x/net/html`, as a browser would.
It then writes new HTML from the tree, with only the tags and attributes below, and escapes all text and values.
It writes a line break after each `<pre>`, because a parser drops the first one.

| Tags | Attributes |
|---|---|
| `a` | `href`, `title` |
| `h1` to `h6` | `id` |
| `p`, `div`, `td`, `th` | `align` with `left`, `center` or `right` |
| `details` | `open` |
| `ol` | `start` |
| `input`, only of the type `checkbox` | `checked`. It is always written as disabled |
| `b`, `blockquote`, `br`, `code`, `dd`, `caption`, `del`, `dl`, `dt`, `em`, `hr`, `i`, `ins`, `kbd`, `li`, `pre`, `s`, `strong`, `sub`, `summary`, `sup`, `table`, `tbody`, `tfoot`, `thead`, `tr`, `ul` | None |

- Another tag is left out and its content stays as text.
  The content of `script`, `style` and other tags that hold no text for a reader is left out too, and so are comments.
- The filter parses its own result and writes it again, up to four times, until nothing changes.
  If the last two results still differ, the text is shown unformatted.
  A browser could otherwise read the HTML as another tree, in which the text closes elements of margit's page.
- Bidirectional control characters are replaced in the tree, after character references are decoded, with the notice that file pages have today.
- A heading's `id` is made from its text as GitHub does, so tables of contents written for GitHub work.
- An `id` starts with `md-`, and a link to `#name` or to `other.md#name` gets the same prefix, so text can't take the `id` of an element of margit's page.
- The profile `comment` shows HTML tags as text and writes no `id`.
- Highlighted code is added after the filter, so the text can't use its classes.

### Place in the page

- Rendered text sits in a `section` element with the class `md` and its own border.
  Unlike a `div`, no list item in it can close an element outside.
- Rules in margit's style sheet for elements of its own pages never match inside `.md`.
  A list in a comment can therefore not look like the list of comments.

### Links and images

- A link keeps an absolute target only with the scheme `http` or `https` and a host, or with `mailto`, and gets `rel="nofollow noreferrer"`.
- In a file, a relative path opens in the same repository and at the same ref, and a path that starts with `/` counts from the repository's root.
  Its query is dropped.
  A file page redirects to the directory page when the path is a directory, because the renderer can't tell.
  For that it asks storage for the directory after a 404, and a submodule stays a 404.
- Any other target leaves only the link's text.
  That includes `//host/path`, a path above the root, and in a comment every target without a scheme.
- An image becomes a link to it with its alternative text, or the word "image".
  Inside a link it is only that text.
  The policy blocks images from other sites, because they would tell those sites who reads the page.
  Showing images from the repository needs a route that serves repository bytes as images, which is a later decision.

### Child process

`margit-forge serve` starts its own binary with the new, undocumented subcommand `render` for a page that has something to render.
Texts and their kinds go in on standard input as JSON, and one JSON line comes back for each text.
The child has an empty environment except for `GOMAXPROCS=1`, and no arguments from the text.

| Limit | Value | Kept by |
|---|---|---|
| Children at once in a pod | 2 | The parent |
| Wait for a free child | 200 ms | The parent |
| Time for a text | 300 ms | The parent, which kills the child |
| Time for a page | 1 second | The parent, which kills the child, also when the client leaves |
| CPU time of a child | 2 seconds | `RLIMIT_CPU` on Linux, in case the parent is gone. The hard limit counts, because Go ignores the signal of the soft one |
| Memory of a child | 256 MiB | `RLIMIT_DATA` on Linux, set by the child before it reads its input |
| Output for a page | 8 MiB | The parent |
| Input | The limits of the page today | The page |

- The child checks its memory every 5 ms and exits at 128 MiB, so the hard limit is a second barrier.
- When a child fails, the parent starts another one for the texts after the one that failed, if the page still has time and output left.
  Texts that don't get their turn are shown like one that failed.
- A text without a result is shown escaped, as today, with a notice that it isn't formatted.
  Texts that are done keep their formatting, so several slow comments can leave later ones plain.
- The log names the reason and the route, never the text.
- Nothing is cached.

## Alternatives

- Rendering in the browser puts the parsers in a script on the forge's origin, and a visitor without JavaScript sees the source.
- Rendering in the forge's own process can't bound time or memory, because a slow parser keeps its goroutine.
- Input limits alone don't work, because an 18 KB file was enough to fill memory.
- [bluemonday](https://github.com/microcosm-cc/bluemonday) filters a stream of tags and not a tree, and had no commit in the last 12 months.
- goldmark's safe mode leaves out all HTML tags, which breaks many READMEs, and relies on goldmark alone when it has a bug such as [GO-2026-5320](https://pkg.go.dev/vuln/GO-2026-5320).
- A separate origin for rendered text needs a second host name and certificate for each installation.

## Consequences

- No storage format, API or invariant changes, and the change isn't breaking.
- A pod needs up to 512 MiB more memory, 2 more processes and their threads.
  Without that room the kernel can stop the whole container, so the deployment guide says so.
  In the trial a child took 8 to 40 ms per file.
- Slow files can keep both children busy.
  Other pages then wait 200 ms and show plain text.
- Large source files whose HTML is over the output limit stay uncolored.
- `margit-forge` links four more modules and becomes larger.
- `docs/ui.md`, `docs/prior-art.md`, the architecture, the threat model and the deployment guide change with the implementation.
- Tests:
    - A fuzz target puts the filter's output into the page's own container, parses the whole and checks that only listed tags and attributes are in the container and that the element after it keeps its parent.
    - Known attacks are test cases, such as scripts, event handlers, `javascript:` links in every encoding, `<li><div><li></li></div></li>`, nested tables, and an `id` or class of margit's own page.
    - A comment written to look like a second comment stays inside its border, checked by hand in a browser.
    - The slow and the growing files from the trial end within the limits on Linux and show plain text, and a text after one of them stays formatted.
    - A fuzz target runs every lexer and checks that highlighted text is the input.
    - The limit on CPU time is tested on Linux without the parent's limits.
