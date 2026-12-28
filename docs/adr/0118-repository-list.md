# 0118. List of all readable repositories

- Status: proposed
- Date: 2026-12-28
- Feature: Repository list on the front page, [#1226](https://github.com/KimNorgaard/margit/issues/1226)

## Context

The front page of the web UI asks for the name of an organization, so a visitor must know one before they can browse.
It should list the repositories that the visitor may read ([#1226](https://github.com/KimNorgaard/margit/issues/1226)).
The Storage API lists the repositories of one organization only, and the forge has no bucket access ([ADR 0074](0074-web-ui-architecture.md)).
A repository's visibility is in its manifest, so storage reads the name claim and the manifest of each repository before it knows whether the caller may read it ([ADR 0021](0021-visibility-and-builtin-authorizer.md)).
Today nobody can find a public repository through margit without knowing its organization.

## Decision

### Storage API

`GET /-/api/v1/repos` returns the repositories of all organizations that the caller may read.

- Anyone may call it.
  Storage checks `Read` on each repository, as in `GET /-/api/v1/orgs/{org}/repos` ([ADR 0033](0033-storage-api-foundation.md)).
  An anonymous caller gets the public ones.
- The response is a new type, `HostRepositoryList`, with `repositories` and `incomplete`.
  There is no cursor and no parameter.
- Storage lists `names/` and looks up the first 500 names in the order of their keys, whether or not the caller may read them.
  Each lookup is the one that the list of an organization uses, with the pod's cache of name claims.
- `incomplete` is true when there are more than 500 names, or when storage couldn't read one of the 500.
  Storage leaves such a repository out, whoever asks, and logs the error.
  A failed read then never looks like a shorter list, and one damaged repository doesn't take the list away from everyone.
- A failed LIST or an error from the authorizer fails the whole request with 500.
- Storage stops the lookups when the client goes away, and logs no read errors for them.
- A pod handles four of these requests at a time, each with eight lookups at once.
  A request that waits longer than 5 seconds gets 429.
  The turn ends before storage writes the response, so a slow client doesn't hold it.
- Storage keeps only the response fields of each repository.
  A manifest is at most 2 MiB, so the 32 lookups hold at most 64 MiB of encoded manifests in a pod.

### What the list reveals

- The names of public repositories, and of the organizations that hold them, become visible to everyone who can reach storage or the forge.
  "Public" then means that anyone can find a repository as well as read it.
  There is no setting to turn the list off.
- The response never names a private repository, or an organization without a repository that the caller may read.
- `incomplete` tells every caller that there are more than 500 repositories, or that one can't be read.
  Above 500, a new private repository can push a public one off the end of the list.
  A caller who sees that learns that a name was added before it in the order.
  The response time also grows with the number of hidden repositories.
  [Spec 13](../spec/13-storage-api.md) says that no response depends on whether an unreadable repository exists, and gets an exception for this route.

### Front page

- The page groups the repositories by organization.
  Each row has the name, and a label if the repository is private.
- A field above the list filters it by any part of `org/name`.
  The web UI's script hides the rows that don't match and makes no request.
  Without JavaScript, the field is a form that loads the page again with `?q=`, and the forge filters the list.
- The form that asks for an organization's name appears only when the list is incomplete or can't be read, with a message that says so.
  An organization's own page doesn't change.
  It shows up to 300 repositories, and fails for a caller with access to a damaged one.
  The address of a repository always works for a visitor who may read it, if storage can read it.
- A forge that gets 404 from an older storage shows the form, as today.
- The front page takes one of the forge's 16 turns for pages, and at most four front pages hold one at a time.
  A visitor who finds no free turn gets the form at once, so requests for the front page can't block the other pages.
  The forge waits at most 10 seconds for the list and then shows the form.
  With slow storage, the first view after a pod starts can take longer than that.
  The pod keeps the claims and the verified versions it has read, so later views need fewer reads.
- A visitor whose session has ended gets the same page as elsewhere, which leads to sign-in.
  The forge doesn't show the public list in its place ([ADR 0075](0075-browser-sessions.md)).
- The rows don't show the last commit.
  Each one would need another read, and git for a repository that isn't in the pod's cache.

A later section can list the pull requests that wait for a signed-in visitor.
It goes above the repositories, and needs its own decision.

## Alternatives

- **An index object of all repositories in the bucket.**
  One read would answer the request.
  Every change of a name or of visibility would then write a second contended object, and the index could disagree with the manifest.
- **A cache of names and visibility in each pod.**
  It saves reads.
  A repository that turns private would stay in the list until the cache expires, unless storage reads each listed manifest again.
  It can be added later without a change to the API.
- **Pages with a cursor.**
  A visitor who may read few repositories would get many almost empty pages.
  The cursor would have to name the last repository checked, which can be private.
- **A search parameter in the Storage API that skips names before the check.**
  It would reach past the first 500 names.
  A request that matches a private name would take longer than one that matches nothing, so a caller could find private names letter by letter.
- **The forge calls the list of each organization.**
  Only `host:admin` could learn which organizations exist, and the forge doesn't have that scope.
- **A setting that hides the list from anonymous callers.**
  Whoever needs a repository hidden can keep it private.
  The setting can be added later if an operator asks for it.

## Consequences

- The Storage API gets one new route and one new type, which is not breaking.
  No stored format changes.
- An operator whose public repositories relied on nobody knowing their names must make them private before the upgrade.
  `CHANGELOG.md` says so.
- One view of the front page costs a LIST and up to 500 GETs.
  A pod that has just started needs at least 1,500 GETs, because it also reads each claim and verifies the last WAL entry of each repository.
  A repository that changed since the last view costs at least one more GET.
  A deployment that grows past a few hundred repositories will need the cache or another design.
- Anyone can cause those reads, and can use up the four turns.
  Other visitors then get the form, and the other pages work.
- With OpenFGA as the authorizer, each name may need a remote check.
  The change that adds OpenFGA has to look at this route.
- Spec 13, `docs/architecture.md`, `docs/ui.md`, `docs/deployment.md` and the threat model change with the implementation.
- Tests:
    - Anonymous callers, scoped tokens and organization wildcards each get only what they may read.
    - With at most 500 healthy repositories, the response is the same with and without hidden ones.
    - A claim, manifest or WAL entry that can't be read sets `incomplete` for anonymous callers and for those with a scope.
    - A failed LIST or check gives 500 and no partial list.
    - 500 names are complete, and 501 aren't.
    - The fifth request at once waits, and gets 429 after the limit.
    - The page groups and filters without JavaScript, escapes the search text, and shows the form when the list is incomplete, late or fails.
    - A fifth front page at once gets the form, and a repository page still loads.
      The front page also shows the form when other pages hold all 16 turns.
    - An ended session doesn't get the public list.
