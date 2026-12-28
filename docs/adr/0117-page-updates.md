# 0117. Page updates from the web UI's own script

- Status: accepted
- Date: 2026-12-28
- Feature: Web UI, [#53](https://github.com/KimNorgaard/margit/issues/53), and go to file, [#1215](https://github.com/KimNorgaard/margit/issues/1215)
- Supersedes, in [0074](0074-web-ui-architecture.md):
    - "Use htmx 4 only for optional updates that select content from the same authorized full pages"
    - "Ship htmx only after browser tests confirm these restrictions under the production CSP"
    - "Vendor htmx without extensions", with the rules in the same bullet for its source, checksum and SBOM
    - "Keep ordinary navigation if htmx fails vetting or requires weaker CSP"

## Context

The search for a file in the web UI shows its results while the visitor types ([#1215](https://github.com/KimNorgaard/margit/issues/1215)).
The page must then take content from another page of the forge without a full navigation.
[ADR 0074](0074-web-ui-architecture.md#rendering-and-dependencies) allows such updates only with htmx 4.
The web UI has never used htmx.
Its one script, `internal/transport/webui/assets/menus.js`, is a small handwritten file, and the search is so far its only need for content from another page.

## Decision

The web UI doesn't use htmx.
Its own script may update a part of a page from another page of the forge.

An update follows these rules:

- The script requests a full page that a visitor can also open with a link or a form.
  There are no separate endpoints for fragments or JSON.
- The request is a `GET` to the forge's own origin, with the visitor's session cookie.
  The forge authorizes it like any other page.
- The script never calls storage and never sees the visitor's access token.
- The script parses the answer with `DOMParser` and moves elements that it finds by ID into the current page.
  It doesn't build HTML from strings, and doesn't use `innerHTML`, `eval` or injected styles.
- It keeps the content only in the page, never in `localStorage`, `sessionStorage` or another cache that outlives it.
- It uses only an answer with a status of 2xx, and only from a page that the forge's templates render.
  It never puts a raw file or an image response into a page.
- If an update fails, the page says so and names the link or form to use in its place.
  After a 401, it says that the session has ended.
  The link or form then leads to the page where the visitor can sign in.
- An update that follows typing waits until the visitor has stopped for at least 200 ms.
  A new update cancels the one before it.
  Each one takes one of the forge's 16 turns for pages.
- An update doesn't change the address or the browser's history.
- A visitor without JavaScript can do the same with the link or form.

The content security policy doesn't change.
All other rules of ADR 0074 stay, including "No separate fragment endpoints" and the limits on evaluated expressions, styles and history caches.

ADR 0074 rejected plain JavaScript because it "needs custom swap logic".
For this use, that logic is one call to parse the page and one to replace the old elements.

## Alternatives

- Add htmx 4 as ADR 0074 planned.
  It would be a vendored dependency with its own updates and advisories, for one search field.
- Open the results only as a page of their own.
  This works without a script, and stays the fallback, but a visitor would load a page for each attempt to find a file.
- Return the results as JSON and build the list in the script.
  The script would then need its own escaping and its own copy of the template.
- Load the paths of all files into the browser and search there.
  A repository can have 100,000 files, which are several megabytes.

## Consequences

- No format or public API changes, and the change is not breaking.
- margit has no browser dependency to vet, pin or list in the SBOM.
- The project maintains the update code itself.
  A need for updates in many places, or for changes to the browser's history, is a reason to look at a library again in a new ADR.
- An update costs the forge as much as the page it reads, so many visitors who search at once can use up the turns for pages.
- `docs/architecture.md`, `docs/ui.md`, `docs/prior-art.md` and the threat model change with the implementation.
- Tests:
    - The page that an update reads escapes hostile paths, and refuses a visitor without access and one who has logged out.
    - The search is tried by hand in a browser against a local server, under the production policy.
      This covers the keyboard, failed requests, a session that ends, Back after logout, and JavaScript turned off.
