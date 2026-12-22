# UI

Start with repository browsing.
Before implementation, decide in an ADR how browser sessions authenticate and how requests reach the Storage API.
If browsing uses the [planned Forge API proxy](planned-design.md#overview), build that part of #50 alongside #53.
Add review screens alongside the pull request workflow.

## Design reference

Open the [offline prototype](ui/prototype.html) in a browser and switch between Overview, Source and Review.
The repository and review are fictional.
The source view shows a snapshot of the first 300 lines of [cache.go](../internal/cache/cache.go).

Use the compact file rows, code layout and inline discussion as the visual baseline for [#53](https://github.com/KimNorgaard/margit/issues/53).
The mockup contains no JavaScript and makes no network requests.
It illustrates the layout only.
The embedded content security policy is for this offline example only.
Browser authentication, content security policy and the choice of rendering tools still need an ADR.

## References

| Site | Example |
|---|---|
| GitSocial | [gitsocial.org](https://gitsocial.org/index.html) |
| Tangled | [Repository](https://tangled.org/atmospheregroups.org/spec), [pull request](https://tangled.org/atmospheregroups.org/spec/pulls/41/latest) |

Both are minimal designs.
The observations below come from the page content only.
Fonts, colors, widths and dark mode haven't been reviewed yet.

### Repository page

Both sites put things in this order:

1. Header with owner and repository name, then the branch selector.
1. File listing.
   Tangled shows each row's last commit subject and relative age.
1. Rendered README.

Tangled adds a clone box (HTTPS and SSH URLs, a permalink option) and archive downloads above the listing, then the latest commits and the branches with compare links.

### Pull request page

Tangled's pull request page shows:

- Title, status (for example "Merged"), author, age, and "targeting `main` from `prep-release`".
- The description, rendered as Markdown.
- Tabs for comments, commits and files, with a diff stat per commit.
- Versions (v0, v1, ...).
  Each push to the source branch creates a new version tied to a commit, and `/latest` addresses the newest.
- Comments pinned to commits, with filters for general comments and for comments on commits outside the selected range.

The core content is in the initial HTML response, so it is server-rendered.

## Constraints from the architecture

- The UI uses only the public Storage and Forge APIs.
- Raw file content is served as `text/plain` with `nosniff`, or as an attachment.
  Repository content is never rendered as HTML from margit's origin.
- Approval attestations bind to a commit, so a new pull request version needs new approvals.
  Tangled's version model shows this directly: an approval belongs to a version.
- Comments anchor to a commit and a line.
  That keeps them stable across force-pushes, because old versions stay addressable.

## Open questions

- React, or server-rendered Go templates with progressive enhancement.
  Both references serve their core content as HTML.
  Server rendering would drop the separate frontend build and keep the UI in Go.
- Diff layout: unified, split, or both.
