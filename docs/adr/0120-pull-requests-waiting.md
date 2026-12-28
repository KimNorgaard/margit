# 0120. Pull requests waiting for you

- Status: proposed
- Date: 2026-12-28
- Feature: Pull requests waiting for you, [#1239](https://github.com/KimNorgaard/margit/issues/1239)
- Supersedes, once accepted and only for the section below: the rule in [0090](0090-browser-review-actions.md) that repository pages use only public APIs, its rule that pull request pages offer no data that the API lacks, and the rule in [0095](0095-browser-reviewer-assignment.md) that reading an assignment needs write access

## Context

A person who is assigned to review a pull request isn't told so.
They find out by opening the reviewers page of each pull request.
[ADR 0118](0118-repository-list.md) lists repositories on the front page and leaves a section for pull requests that wait for the visitor to a decision of its own.

The forge's database holds who is assigned ([ADR 0084](0084-reviewer-search-and-assignment.md)) and who commented on which version ([ADR 0076](0076-pull-request-versions.md)).
Approvals are in storage ([ADR 0086](0086-approval-attestations.md)), and no route returns who has approved a version.
The forge therefore can't tell that a person has approved.

## Decision

### What waits

A pull request waits for a person when all of these hold:

- It is open.
- The person is assigned to review it.
- The person hasn't commented on its current version.
- The person may read its repository.

A comment by the person takes it off the list, and a new version puts it back.
An approval alone doesn't take it off.
The section says that a comment does.

### The section

- It is on the front page, above the repositories, for a signed-in person with an account.
  It exists only with `-browser-pull-requests`.
- It shows the five oldest pull requests, by the time they were opened.
  Each has its title, `org/name` and its age, and links to the pull request.
- If there are more, a `<details>` element named "Show all" and their number holds the rest.
  It needs no script and no other page.
- If nothing waits, there is no section.
- The filter for repositories doesn't change it.
- It names no person, neither the opener nor the one who made the assignment.

### Reading it

`internal/forge/reviewers` gets a function that returns the assignments, and the web UI calls it in the same process.
The front page makes these steps in order, within its limit of 10 seconds:

1. The caller route of storage gives the account ID.
1. One query finds the pull requests that wait for that account, in all repositories, oldest first.
   It reads at most 101, and the page uses the first 100.
1. Storage's list of repositories gives the ones that the visitor may read now.
1. The page keeps the pull requests whose repository ID is in that list, and takes the name of the repository from it.

- The list comes after the query, so it is also the access check that follows a database read.
  A repository that turned private in the meantime is left out, and so is one that was replaced by another with the same name.
- The session is exchanged for a read token before the first step, as today, and a failure there has the same result as today.
- The first two steps get 2 seconds together, which count toward the 10.
  If they fail or take longer, the repositories are listed as usual, and a message in place of the section says that it can't be shown.
  The forge logs the error without the account ID.
- If storage refuses the session in the first step, the page is the one for an ended session.
- If the list of repositories can't be read, the page shows the form of ADR 0118 and the same message, and no pull request.
- If the query finds nothing, there is no section, whatever the list of repositories says.
- If it finds more than 100, or finds any while the list of repositories is incomplete, the section says that pull requests can be missing, even if it has none to show.
  This can tell the visitor that they are assigned somewhere that the page can't show, and never where or how often.
- The query reads only columns that the forge's database role can already read.

## Alternatives

- **Keep a pull request until it is merged, closed or the assignment is removed.**
  The rule is simpler.
  With five places and the oldest first, reviewed pull requests would hide the new ones.
- **A route in storage that returns a person's approval of a version.**
  An approval would then take the pull request off the list.
  It needs a new route with its spec, and one more call for each pull request.
  It can be added later, and changes only the rule above.
- **Also list the visitor's own pull requests, for example those that can be merged.**
  Each one needs a comparison of its branches to know that.
- **A page of its own for all of them.**
  It needs a route, paging and the same access checks for up to 100 entries.
- **Read the list of repositories first, and pass its IDs to the query.**
  The query would then find 100 readable ones.
  Each repository shown would need another access check after the query.
- **A route in the Forge API.**
  No client needs it yet.
  The CLI can ask for one with [#52](https://github.com/KimNorgaard/margit/issues/52).

## Consequences

- No stored format, database schema, grant or API changes, and nothing breaks.
- A person who approves without a comment keeps the pull request on the list until it is merged or closed, or gets a comment from them.
- A person who asks a question takes it off the list, even if they mean to come back.
- A person who has lost write access but can still read the repository sees that they are assigned.
  They can't comment or remove the assignment, so the entry stays until the pull request is merged or closed, or a writer removes them.
  Nobody else's assignment is shown.
- A database that takes most of its 2 seconds leaves less time for a slow list of repositories, and the front page then shows the form of ADR 0118 more often.
- A person with more than 100 waiting pull requests can miss readable ones, if the oldest 100 are in repositories that they can't read.
- The front page of a signed-in person costs one more call to storage and one database query.
  The primary key of `reviewer_assignments` starts with the repository, so the query reads the whole table.
  A deployment with very many assignments needs an index on the account, which is a migration.
- Spec 14 says that only writers can see an assignment, and gets an exception for one's own.
- Update `docs/ui.md`, `docs/architecture.md`, `docs/deployment.md` and the threat model with the implementation.
- Tests:
    - An open, assigned pull request without a comment is listed, and one that is closed, merging, merged, unassigned or assigned to somebody else isn't.
    - A comment by the person on the current version removes it, one by somebody else or on an older version doesn't, and a new version brings it back.
    - A repository that the visitor can't read, that turns private after the query or that was replaced gives no title, name or count.
    - An incomplete list of repositories gives the message only to a visitor with an assignment.
    - Five are shown and the rest are in the `<details>`, and 101 give the message.
    - A database or caller route that fails or is slow gives the message and the repositories.
    - A visitor without a session or an account, and a forge without browser pull requests, get no section and make no query.
    - An ended session gets neither list.
    - A hostile title is escaped.
