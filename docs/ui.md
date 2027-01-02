# UI

Start with repository browsing.
[ADR 0074](adr/0074-web-ui-architecture.md) describes how the forge renders pages and calls the Storage API through `pkg/client`.
Browsing does not depend on the Forge API (#50).
Today it shows repositories, their branches, tags, directories, text files, commit history and commit diffs ([how to run it](deployment.md#web-ui)).
Anyone can browse public repositories.
Users who [sign in](deployment.md#sign-in) can also browse the private repositories they can read ([ADR 0075](adr/0075-browser-sessions.md)).

- The header has a Sign in link, or a Sign out button for a signed-in user.
  Without the sign-in flags it has neither.
- With `-ssh-login-storage-url`, every visitor can open **Account settings → SSH keys**.
  The page explains the difference between signing and login keys.
  Its link opens storage in a separate tab so the account page stays open if sign-in fails or you cancel.
  [Storage](how-to/authentication.md#register-and-use-a-login-key) asks for a fresh sign-in and lets each person add, renew and revoke their own keys.
- With [profiles](deployment.md#profiles) on, signed-in users can find their handle under **Account settings → Profile**.
- **Account settings → Organizations** is a [read-only page](spec/09-auth.md#768-organizations-page) for signed-in visitors, even without profiles or SSH login.
  The tab stays hidden until storage advertises membership support.
  With a complete reply, it shows your role and teams in each organization, identifies the operator as their source and links each organization to its repository list.
  Only a successful empty reply means you belong to no organizations.
  The page reports denied access and temporary unavailability separately.
- After sign-in the user returns to the page with the link that they used ([ADR 0121](adr/0121-return-after-sign-in.md)), also when it said "Not found" or "Session ended".
  They land on the front page if the address was too long or the page answered a form submission.
  Sign-in from SSH keys (`/-/ssh-keys`) or Organizations (`/-/organizations`) also ends on the front page.
  Marked lines are lost, because the server never sees that part of an address.
- The front page lists the repositories that the visitor may read, grouped by organization ([ADR 0118](adr/0118-repository-list.md)).
  Visitors who aren't signed in see the public ones.
  A label marks the private ones, and the name of an organization links to its own page.
- The front page and the page of an organization have a field that filters the list by any part of the name, on the front page with the organization in front, as in `acme/app`.
  Typing hides the other repositories, and Enter opens the first one that is left.
  Without JavaScript, Enter loads the page again with the filter.
- If the list on the front page is incomplete or can't be read, a form asks for the name of an organization, and a message says why.
  With a storage server that is too old to have the list, there is only the form.
- With `-browser-pull-requests`, the front page starts with the pull requests that wait for a signed-in person ([ADR 0120](adr/0120-pull-requests-waiting.md)).
  Those are the open ones that they are assigned to review and whose current version they haven't commented on, in repositories that they may read.
  The five oldest are shown, and "Show all" opens the rest.
  An approval doesn't take one off the list, because the forge can't see approvals, and the section says that a comment does.
  There is no section if nothing waits, and a message if the pull requests can't be read or some can be missing.
- Repository pages except error pages have Files and Settings tabs.
  Enabling the pull request API adds Pull requests.
  Files keeps the selected branch, tag or commit and opens the default branch from a pull request or settings page.
- Settings opens a read-only view of [branch protection](spec/13-storage-api.md#63-ref-policy).
  It shows the stored rules and their revision, including required approvals, checks and SSH signer pins.
  A policy with pins requires sign-in even on a public repository.
  The page reads directly from storage and works without PostgreSQL.
- Directory, file and history pages link to the pages of branches and tags.
  Where they have the menu below, they say how many there are, up to "100+".
- An icon and its tooltip say whether a page shows a branch, a tag or a commit.
  The word is there too if the name could pass for another kind, such as a branch named `refs/tags/v1`.
  Each of those two pages links to the other.
- With an address to clone from ([`-clone-url`](deployment.md#web-ui)), the root directory of a repository has a Clone control with the HTTPS URL.
  Without JavaScript, only the copy button is missing.
- With that address, the page of an empty repository shows the commands that push a first commit.
  It leaves them out if the name of the default branch has characters that a shell could treat specially.
- Directory and file pages have a bar with the last commit that changed them and a link to their history.
  If that commit can't be read, only the link is there.
- A commit page links to the files and the history at that commit.
- Each commit in a history has its age, with the date in a tooltip, its short ID, which links to its page like the subject does, a button that copies its full ID, and a link to the files at that commit.
  A commit page shows ages in the same way, has a button that copies the full ID, and names the committer only if the name or the date differs from the author's.
  Without JavaScript, only the copy button is missing.
- An icon always comes with text or a label for screen readers, and is drawn in the templates in one line style.
- Directory and file pages and the first page of a history have a menu of branches and tags that opens the same page at another one.
  Typing in it filters the names, and Search finds names that aren't in the menu by how they start.
  Without JavaScript, only the filter is missing.
- Directory and file pages have a search for files, which the `t` key opens.
  It finds files by any part of their path in the whole repository, at the branch, tag or commit of the page.
  Results appear while the visitor types, Enter opens the first one, and Find files opens a page with them.
  If the search fails or the session has ended, it says so, and Find files opens the page with the reason.
  Without JavaScript, Enter opens a page with the results.
  A branch or tag whose name isn't UTF-8 or has bidirectional control characters has no search.
  At most 100 files are listed, those with the text in their name first, and the page says when a repository has too many files to search them all.
- The pages of branches and tags link to a page that compares two branches, tags or commit IDs.
  It says how far each is ahead of the other, and shows the commits that the second one adds and their diff from the merge base.
  Its fields suggest names, and take a short name such as `v1.0`, where a branch goes before a tag, or a full one.
  The address has both names, so the page can be shared.
  At most 250 commits are listed, and a diff of over 1 MiB isn't shown.
- The page of branches shows the subject and age of the last commit on each branch.
  If the commits can't be read, the names are still there.
- The page of tags shows who made each annotated tag, and its age.
  Lightweight tags have no such record.
- A directory shows the subject and age of the last commit that changed each entry.
  Narrow screens show only the age.
- A directory shows its README below the files ([ADR 0122](adr/0122-directory-readmes.md)).
- Markdown files, comments and pull request descriptions are formatted, and other text files, diffs and code blocks have colors ([ADR 0103](adr/0103-rendered-repository-text.md)).
  The page of a Markdown file has a link to its source.
- A Markdown file shows images from its own repository, with `<picture>` for a dark and a light one ([ADR 0111](adr/0111-repository-images.md)).
  Images from other sites, such as badges, are links, and comments and descriptions show no images.
- Mermaid diagrams are shown as code.
- Text that can't be formatted in time is shown as it is, with a notice.
- History, commit, compare and pull request pages and the list of tags have a label on each signed commit or tag ([ADR 0104](adr/0104-ssh-commit-signatures.md#web-ui)).
  It says "Verified" with the signer's handle, "Signed" where the visitor can't see a handle, or "Unverified".
  It opens a popover with the result, the key's fingerprint and type, and a note that the author isn't checked.
- A menu in the top bar switches between the system's theme, light and dark.
  A cookie keeps the choice in that browser for a year, also for visitors who aren't signed in.
  Images with a dark and a light version follow it.
  Without JavaScript the page loads again, which loses a comment that isn't sent.
- A click on a line number of a file marks the line and puts it in the address, as in `#L3`, and a click with shift marks a range, as in `#L3-L7`.
  Permalink copies the address of the file at the commit that the page shows, with the marked lines, so later pushes don't change what the link shows.
  Both need JavaScript, and copying needs HTTPS.
- The page of a text file has a link to wrap long lines, as diffs do.
  The line numbers and links to lines work in both views.
- A file page links to the raw file, as plain text or as a download, and has a button that copies the text as shown ([ADR 0116](adr/0116-raw-files.md)).
  The links work for files up to 5 MiB.
  A raw file that isn't UTF-8 text is always a download, and a link from another site opens the file page.
- The page of an image file of up to 5 MiB shows the image.
  An SVG file also has a link to its source.
- An organization page marks private repositories.
- A repository the visitor can't read gives the same page as a missing one.
  With sign-in on, that page has a link to sign in for a visitor who isn't signed in.
- The session cookie expires with the session after 8 hours, and the user then browses anonymously.
- A cookie whose session storage refuses, such as a revoked one, gives an error page with a sign-in link.

## Diffs

Commit, compare, pull request and Changes pages show diffs the same way.

- Each file can be collapsed.
- A diff of several files has a tree of them on the left, where each directory can be collapsed.
  A directory that holds only another one shares its row.
- The whole tree can be hidden, which gives its width to the diff. It opens again on the next page.
- Diffs are unified by default, with links to show them side by side and to wrap long lines.

## Pull request pages

Signed-in users can list pull requests, read the changes in the current version and the comments on it ([how they work](deployment.md#pull-request-pages)).

- The lists of pull requests and comments show ages, with the date in a tooltip.
- The list and the page of a pull request show its state as Open, Merging, Merged or Closed.
  Merging means that the forge is waiting for storage to confirm whether the merge was committed or cancelled.
- The page of a pull request shows its title, state, branches and commits at the top.
  The diff of all commits follows, and selecting a commit shows only its changes.
- The comments are beside the diff, and below it on narrow screens, with a link to them at the top.
  A line comment shows the side, path and line in the version's diff, even when the visitor selects one commit.
- Selecting a commit, a diff view or another page of comments keeps the other choices, which are all in the URL.
- The page links to the Changes page only when it can't show the diff, for example because it is too large or one file isn't UTF-8.
  Other files can still be read one by one there.
- The Changes page belongs to one recorded version, whose ID is in its URL, so a push or refresh doesn't change what it compares.
- It lists the changed files with their line counts, and links back to the page of its version and to the current discussion.
- Each text file links to a page with its diff, unless a path is over 4,096 bytes or the link would be over 8 KiB.
  Nothing loads a diff in the background.
- The Changes page shows a diff itself only when the list is complete and holds a single text file with at most 500 changed lines, and the diff is at most 100 KiB.
  It doesn't for a lock file or generated file, judged by the old or new name.
  Otherwise the visitor opens each diff from its file.
- A diff over 1 MiB is never shown.
  The Changes page has the `git diff` command to run in a clone.

- The page of a pull request links to its versions, 30 to a page and newest first, with the current one marked.
- Each version has a page with its own commits, diff and comments, including replies.
  It says whether the version is the current one, and links to the pull request.
  It has no form and no Approve link, so nobody comments on, closes or approves an old version by mistake.
- The list marks the version that the visitor came from.
  A refresh between two pages of the list gives a notice, because the new version would be missing.

With `-browser-pull-requests` on, the page of a pull request has a form to comment on its current version, and one to close it while it is open ([how they work](deployment.md#pull-request-forms)).
Whoever opened it can edit the description there.

- Each comment shows its ID and has a Reply control that opens a form under it, without JavaScript.
  A reply names the ID of the comment it answers, with a link if that comment is on the same page.
  Replies stay in the order of the list, because a parent can be on another page or come after its reply.
- A visitor who can't write gets a note in place of the forms.
- After posting, the visitor returns to the first page of comments on the current version.
  A new comment can be on a later page, because the oldest comments come first.
- If the outcome of a comment is unknown, the page has an empty form that posts the same text at most once.
  It never repeats the text or the ID of the comment to reply to, so the visitor enters them again.
  For a reply, it names the original version and the API path that lists its comments, because a refresh removes them from the page of the pull request.
- The Close pull request control opens a confirmation with a second button, without JavaScript, because nothing opens a closed pull request again.
  Afterwards the visitor returns to the page, which shows the pull request as closed and still takes comments.
- If the outcome of a close is unknown, the page has a button that sends the same close again.
  If the pull request was closed, merged or refreshed meanwhile, or the form's key was used for another request, the page says that this form closed nothing and links to the current version.
- While a merge is pending, a close or a refresh is refused, and the page keeps the form for the case that the merge is cancelled.
  The page of the pull request has neither form and no Approve link until then, but still takes comments.
  The [Forge API](deployment.md#merge-through-the-api) and [browser](deployment.md#merge-in-the-browser) can each reserve merges under separate flags.

With the same flag on, a writer can list themselves as a reviewer in the browser ([ADR 0095](adr/0095-browser-reviewer-assignment.md)).

- The list of pull requests links to the repository's reviewer listing page, which only a person with write access can use.
- The page has a notice of what writers can see and do, a button to list oneself or renew for 30 days, and a button to withdraw.
- It can't show whether the visitor is listed, because the API doesn't say so either.
- If the outcome is unknown, the page has the same form again and a link to the listing page.
  The form repeats the earlier request and changes nothing if that one worked, and the listing page is for a new decision.
  A form to list oneself that is out of date, such as one from before a new sign-in, only gets the link.

With the same flag on, the page of a pull request links a writer to its reviewers.

- The page lists the handles of the assigned reviewers and has a search field, without JavaScript.
- A search lists the people who listed themselves in the repository and whose handles start with the text.
  An empty search lists all of them.
- Each view shows 30 handles, with First and Next links that keep the search.
- A reader gets neither the link nor the page.
- An empty result doesn't say whether somebody was left out.
- Each person that a search finds has an Assign button, and each assigned reviewer a Remove button.
  Afterwards the visitor returns to the assigned reviewers.
- If a person can't be assigned, the page says so without the reason.
- While a merge is pending, neither button changes anything, and the page asks for the handle again for the case that the merge is cancelled.
  A merged pull request keeps its reviewers, and the page says that it is merged.
- If the outcome is unknown, the page asks for the reviewer's handle and sends the same request again.
  It never repeats the handle, and with another one the form is refused and lost.

[ADR 0090](adr/0090-browser-review-actions.md) is the accepted design for the browser forms.
With [automatic versions](deployment.md#automatic-pull-request-versions), the forge can add a version after a source push without anyone pressing Refresh.
Several pushes between polls can give one version.
Comments and approvals stay with the version they were made on.
A target move alone does not add a version.

The forms to open and refresh a pull request also need `-forge-credential-file` ([how they work](deployment.md#forms-to-open-and-refresh)).

- The list of pull requests has an Open a pull request control that opens the form in place, without JavaScript.
  The branches are full names, and the fields start with `refs/heads/`.
- The page of an open pull request says which branch has moved, and has a Refresh pull request button below that when a new version is of use.
  The page has no button while the version is current, because a refresh takes the earlier comments off the page.
  With automatic versions on, a branch that moved and came back also counts as moved, because storage refuses to approve that version ([ADR 0132](adr/0132-matched-branch-movement.md)).
  If the branches have diverged, the page advises to rebase the source branch and push it, and has the button only if the source has moved.
  If the target contains the source, a branch is gone or the branches can't be compared, the page says so and has no button.
  The forge checks the branches again when the form is sent, and if they no longer allow a refresh, nothing is added and the page says why.
- If the outcome is unknown, the page has a form that repeats the same request.
  To open a pull request, the visitor enters the same values again.
  With other values the attempt is refused, and the page has the form again.
  A refresh that already recorded its commits keeps them, and the page says so.
- If only another login of the account can finish the request, the page keeps the form and asks for that login.
- If storage can't register the pull request, the page names the API route that works without registration.

ADR 0090 set the original limits on pull request pages.

- The web UI gets forms to open, comment on, refresh and close a pull request.
- Approval, withdrawal of an approval, merge and reviewer assignment are outside that decision.
- Repository pages use only the public APIs.
  Pull request pages call the Forge API's code in the same process and offer no operation or data that the API lacks.
- The forms are behind `-browser-pull-requests`, which is off by default and needs sign-in and the pull request API.
- Open and refresh register with storage through new session routes, and session tokens stay read-only.
  They need a forge client credential and ship only in a release where the API registers too.
  Comment and close need no registration.

The [current rules](#constraints-from-the-architecture) include exceptions.

[ADR 0091](adr/0091-browser-approval.md) is the accepted design for approval in the browser.
Storage serves the page, and the forge links to it ([how the links work](deployment.md#approval-links)).

- The page of an open pull request has an Approve link when its current version is registered in storage and both branches now point at its commits.
  Storage can still refuse the version, because it also refuses one whose branch moved after the registration and then moved back.
- The Approve link explains that the reviewer signs in again on storage.
  The link opens a small window, so the diff and a comment that isn't sent stay on the page.
  A note beside the link says that it opens a new window, and is also the accessible description of the link.
  The new window gets no reference to the page it came from, and no referrer.
  If the browser blocks the window, the page stays, and a message warns that unsent text can be lost and has a link that opens the approval page in the same tab.
  Without JavaScript, the Approve link opens in the same tab, and an unsent comment can be lost.
  The page doesn't learn what happens in the window, so it shows no result.
- The forge only links to a page on storage's public origin.
  Its sessions and credential gain no right to approve.
- The person signs in to storage for each approval, and confirms it on a page that shows the exact version and its whole patch.
- Two flags, both unset by default, work independently.
    - `-review-forge-url` on storage turns on the approval routes, even if the forge shows no links to them.
    - `-storage-public-url` on the forge turns on the links, so set it after the storage flag.

[ADR 0092](adr/0092-browser-merge.md) is the accepted design for merging in the browser, with the handoff to storage from [ADR 0113](adr/0113-browser-merge-handoff.md).
The forge's [`-browser-merge`](deployment.md#merge-in-the-browser) turns on the form and link.
Leave it off until all storage pods support merge confirmation.

- The page of an open pull request has a Reserve merge button if its current version is registered in storage and no branch has moved, and only for a visitor who can write.
  There is no button if the target has commits that the source lacks, or if both branches are at the same commit, because storage merges only a fast-forward.
  It is in the place of the Refresh button, which needs a moved branch.
- After that the visitor returns to the page, which shows the pull request as Merging and has a Confirm merge link to storage.
  The page explains the separate sign-in and reminds the visitor to save any unsent comment before leaving.
  Only the login that reserved the merge gets the link, and only until the deadline.
  Everyone else sees only the state, also for a merge that the API reserved.
  The page shows the link only next to the version that the merge is for.
- If the forge can't tell whether the visitor can confirm the merge, the page says so, also if it couldn't check write access.
- The page of a version has neither the button nor the link.
- The forge reserves the merge, which blocks close, refresh and other merges until storage reports a merge or a cancellation.
- The person signs in to storage for each merge, and confirms it on a page that storage serves.
  The forge's sessions gain no right to merge.
- Storage and the forge each get a `-browser-merge` flag, off by default.
  Storage refuses to start with its flag unless it enforces ref policy ([#36](https://github.com/KimNorgaard/margit/issues/36)) on every merge.

## Design reference

Open the [offline prototype](ui/prototype.html) in a browser and switch between Overview, Source and Review.
The repository and review are fictional.
The source view shows a snapshot of the first 300 lines of [cache.go](../internal/cache/cache.go).

Use the compact file rows, code layout and inline discussion as the visual baseline for [#53](https://github.com/KimNorgaard/margit/issues/53).
The mockup contains no JavaScript and makes no network requests.
It illustrates the layout only.
The embedded content security policy is for this offline example only.
See [ADR 0074](adr/0074-web-ui-architecture.md#content-safety) for the production policy.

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

- Repository pages use only the public APIs, with four exceptions.
  The forge uses storage's [session routes](spec/13-storage-api.md#14-browser-sessions) to get read tokens for signed-in visitors.
  The forge can show those visitors the handles of verified signers from forge profiles ([ADR 0104](adr/0104-ssh-commit-signatures.md#web-ui)), including on [pull request pages](#pull-request-pages).
  The [reviewer listing page](adr/0095-browser-reviewer-assignment.md) and the [pull requests waiting on the front page](adr/0120-pull-requests-waiting.md) call forge code in the same process.
- Pull request pages offer only the Forge API's operations and collaboration data.
- Raw file content is served as `text/plain` with `nosniff`, or as an attachment.
  Repository content is never rendered as HTML from margit's origin.
- Approval attestations bind to a commit, so a new pull request version needs new approvals.
  Tangled's version model shows this directly: an approval belongs to a version.
- Comments attach to one pull request version ([Spec 14](spec/14-forge-api.md#66-comments)), so a later push doesn't move them to other commits.
  Only the Forge API accepts a position when posting a comment.
  The page shows the position and offers the same reply form as for other comments.
