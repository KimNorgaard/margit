package webui

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// cursorParam is the query parameter that selects a page of a list.
const cursorParam = "cursor"

// stateOpen is the only state in which a pull request can be closed, refreshed or merged,
// or has a link to approve it.
const stateOpen = "open"

var (
	errPulls = errors.New("webui: pull requests unavailable")

	// errStalePage means that the pull request was refreshed while the page was
	// read, or since the page that its cursor comes from.
	errStalePage = errors.New("webui: pull request refreshed")

	// errNoCommit means that the version of the page doesn't list the selected commit.
	errNoCommit = errors.New("webui: commit not in the pull request")
)

// PullRequest is what the list shows of a pull request. It has no field for a
// person, because reading a repository gives no right to an account ID or a
// subject (Spec 14 section 6.3).
type PullRequest struct {
	ID, Title string
	State     string // open, merging, merged or closed, as in Spec 14 section 6.3
	CreatedAt time.Time

	// SourceRef and TargetRef are the full names in the current version, and
	// need not be UTF-8.
	SourceRef, TargetRef string
}

// WaitingPull is an open pull request that waits for the visitor's review. RepositoryID
// says where it is, because the name of the repository can change.
type WaitingPull struct {
	RepositoryID, ID, Title string

	CreatedAt   time.Time
	Unavailable bool // Only RepositoryID is set, for the later access check.
}

// PullDetails is a pull request with the commits of its current version and
// comments on that version.
type PullDetails struct {
	PullRequest

	RepositoryID string

	// VersionID is the ID of the current version, and Registered means that this
	// version is registered in storage.
	VersionID  string
	Registered bool

	SourceOID, TargetOID, MergeBaseOID string

	// Outdated means that a branch has left the recorded commits.
	Outdated bool

	// Movement is set for an open pull request. For another one it can be nil, and
	// then only Outdated is known. CompareErr says why the branches couldn't be
	// compared, and MatchErr why it isn't known whether one moved and came back. Both
	// are only logged. Refreshable means that Auth.RefreshPull would
	// accept the branches as they are in Movement.
	Movement    *Movement
	CompareErr  error
	MatchErr    error
	Refreshable bool

	// Description can be empty. DescriptionEditedAt is zero before the first edit.
	Description         string
	DescriptionRevision int64
	DescriptionEditedAt time.Time

	// OpenedBy reports whether the account opened the pull request. It is a
	// function, so that no page can show the opener by mistake.
	OpenedBy func(accountID string) bool

	Comments []PullComment
}

// fastForwards reports whether a merge of the version moves its target forward. Storage
// refuses any other merge.
func (p *PullDetails) fastForwards() bool {
	return p.MergeBaseOID == p.TargetOID && p.SourceOID != p.TargetOID
}

// Movement says what the branches of the current version have done since it was
// recorded. The values of FastForward and Reason are those of fast_forward and
// fast_forward_reason in Spec 14 section 6.2.
type Movement struct {
	Outdated                 bool
	SourceMoved, TargetMoved *bool // nil if unknown

	FastForward *string // nil if unknown, for the reason in Reason
	Reason      *string
}

// PullComment is a comment. It doesn't say who wrote it, as in the API.
type PullComment struct {
	ID        string
	ParentID  string // the comment on the same version that this one replies to, or ""
	Position  CommentPosition
	Body      string
	CreatedAt time.Time
}

// CommentPosition names a line in the version's diff. It is zero for a
// comment on the whole version or a reply.
type CommentPosition struct {
	Path string // raw bytes on this side
	Side string // old or new
	Line int
}

// pullRow is a pull request in a list.
type pullRow struct {
	Title, URL, State, Date, Age string
	Source, Target               branch
}

// branch is the name of a branch or a changed file. Quoted is as in refRow.
type branch struct{ Name, Quoted string }

// pullDetails is the pull request of a pull request page.
type pullDetails struct {
	pullRow
	SourceCommit, TargetCommit, MergeBase crumb
	Outdated                              bool

	// Notices say what the branches have done and what the visitor can do about it.
	Notices []string

	// Description is empty if there is none, and Edited before the first edit.
	// EditForm is nil unless the visitor opened the pull request and can write.
	Description, Edited string
	DescriptionHTML     template.HTML
	EditForm            *descriptionForm

	// Changes is the URL of the list of changed files in the current version, and
	// empty unless this page can't show the diff.
	Changes string

	// Reviewers is the URL of the reviewers page, and empty unless the visitor can
	// write.
	Reviewers string

	// Approve is the URL of storage's approval page for the current version, and
	// empty for no link. Storage can refuse a version that has one, and doesn't know
	// the forge's state of the pull request.
	Approve string

	// ConfirmMerge is the URL that continues a pending merge at storage, and empty
	// unless the visitor reserved that merge here and can still confirm it.
	ConfirmMerge string

	// Versions is the URL of the list of versions, and empty if there is none.
	// Version is the one that the page of a version shows, and nil on the page of the
	// pull request. The page of a version has no form and no link to approve.
	Versions string
	Version  *versionRow

	// Commits are those of the version, newest first, and MoreCommits
	// counts the ones that storage left out. AllCommits is the page with the
	// changes of all of them, and Selected the commit whose changes are shown, or
	// nil.
	Commits     []reviewCommit
	MoreCommits int64
	AllCommits  string
	Selected    *reviewCommit

	Comments []commentRow
}

// reviewCommit is a commit of a pull request. SelectURL is the same page with
// only the changes of this commit.
type reviewCommit struct {
	commitRow
	SelectURL string
	Current   bool
	Parents   int
}

type commentRow struct {
	ID, Text, Date, Age string
	HTML                template.HTML // Text as formatted Markdown, or empty

	Path branch
	Side string
	Line int

	// Parent is the comment that this one replies to. Its name is empty if there is
	// none, and its URL if the parent isn't on this page.
	Parent crumb

	// Reply is nil if the visitor can't comment.
	Reply *pullFormView
}

func (h *handler) pulls(ctx context.Context, r *http.Request) (*view, error) {
	cursor, err := h.pullCursor(r)
	if err != nil {
		return nil, err
	}
	org, name := r.PathValue("org"), r.PathValue("repo")
	prs, next, err := h.auth.ListPulls(ctx, h.client, org, name, cursor)
	if err != nil {
		return nil, pullError(err)
	}
	repo := &storageapiv1.Repository{Org: org, Name: name}
	v := &view{Template: "pulls", Title: "Pull requests · " + org + "/" + name, Org: org, Repo: name}
	v.page(pullURL(repo, ""), cursor, next)
	if h.auth.ListReviewer != nil {
		v.Listing = listingURL(repo)
	}
	if h.auth.OpenPull != nil {
		if err := h.offerOpen(ctx, r, v); err != nil {
			return nil, err
		}
	}
	v.Pulls = make([]pullRow, len(prs))
	for i, pr := range prs {
		v.Pulls[i] = v.pullRow(repo, pr)
	}
	return v, nil
}

func (h *handler) pull(ctx context.Context, r *http.Request) (*view, error) {
	cursor, err := h.pullCursor(r)
	if err != nil {
		return nil, err
	}
	selected := r.URL.Query()["commit"]
	if len(selected) > 1 || len(selected) == 1 && !objectID.MatchString(selected[0]) {
		return nil, errNotFound
	}
	org, name := r.PathValue("org"), r.PathValue("repo")
	pr, next, err := h.auth.ReadPull(ctx, h.client, org, name, r.PathValue("id"), cursor)
	if statusCode(err) == http.StatusConflict {
		return nil, errStalePage
	}
	if err != nil {
		return nil, pullError(err)
	}
	if pr.CompareErr != nil {
		h.log.WarnContext(ctx, "pull request page without a comparison of the branches", "error", pr.CompareErr)
	}
	if pr.MatchErr != nil {
		h.log.WarnContext(ctx, "pull request page: branch moves unknown", "error", pr.MatchErr)
	}
	repo := &storageapiv1.Repository{Org: org, Name: name}
	v := &view{Template: "pull", Org: org, Repo: name}
	v.page(viewURL(r, cursorParam, ""), cursor, next)
	commit := func(oid string) crumb { return crumb{Name: short(oid), URL: commitURL(repo, oid)} }
	v.Pull = &pullDetails{
		pullRow:      v.pullRow(repo, pr.PullRequest),
		SourceCommit: commit(pr.SourceOID),
		TargetCommit: commit(pr.TargetOID),
		MergeBase:    commit(pr.MergeBaseOID),
		Outdated:     pr.Outdated,
		Notices:      movementNotices(pr),
		Description:  v.plain(pr.Description),
	}
	if h.auth.ListVersions != nil {
		v.Pull.Versions = versionsURL(repo, pr.ID, "")
	}

	// Everyone who can read the page gets the link, because the sign-in at storage can
	// select another account than this session. Storage decides who may approve.
	if h.auth.StorageOrigin != "" && pr.Registered && pr.State == stateOpen && !pr.Outdated {
		v.Pull.Approve = approvalURL(h.auth.StorageOrigin, org, name, pr)
	}
	if !pr.DescriptionEditedAt.IsZero() {
		v.Pull.Edited = date(pr.DescriptionEditedAt.Unix(), "")
	}
	v.later(Text{Kind: textComment, Text: v.Pull.Description}, func(out template.HTML) { v.Pull.DescriptionHTML = out })
	v.comments(pr.Comments)
	if h.auth.ReadReview != nil {
		if err := h.review(ctx, r, v, pr); err != nil {
			return nil, err
		}
	}
	if h.auth.AddComment != nil {
		if err := h.offerForms(ctx, r, v, pr); err != nil {
			return nil, err
		}
	}
	v.Title = v.Pull.Title + " · " + org + "/" + name
	return v, nil
}

// movementNotices returns what the page of pr says about its branches. Only the page of
// an open pull request says what to do.
func movementNotices(pr *PullDetails) []string {
	var notices []string
	m := pr.Movement
	if m == nil {
		m = &Movement{}
	}
	if pr.Outdated {
		moved := "A branch has moved or is gone"
		switch {
		case m.SourceMoved != nil && m.TargetMoved != nil:
			moved = "Both branches have moved or are gone"
		case m.SourceMoved != nil:
			moved = "The source branch has moved or is gone"
		case m.TargetMoved != nil:
			moved = "The target branch has moved or is gone"
		}
		notices = append(notices, moved+" since this version was recorded. The commits below are the recorded ones.")
	}
	if pr.State != stateOpen || pr.Movement == nil {
		return notices
	}

	forward, reason := "", ""
	if m.FastForward != nil {
		forward = *m.FastForward
	}
	if m.Reason != nil {
		reason = *m.Reason
	}
	const rebase = "The branches have diverged, so the target branch can't fast-forward to the source branch. Rebase the source branch onto the target branch and push it."
	switch {
	case forward == "possible":
		return notices
	case forward == "rebase_needed" && pr.Refreshable:
		return append(notices, rebase+" The pull request can be refreshed before that, but the rebase needs another version.")
	case forward == "rebase_needed":
		return append(notices, rebase+" The pull request can be refreshed after that.")
	case forward == "integrated":
		return append(notices, "The target branch already contains the source branch, so there is nothing to refresh. The pull request stays open, because this doesn't show that it was merged.")
	case reason == "branch_gone":
		return append(notices, "A branch is gone, so the pull request can't be refreshed. Push the branch again, and then reload this page.")
	case reason == "not_comparable":
		return append(notices, "A branch is gone or the branches have no common history, so the pull request can't be refreshed.")
	case reason == "comparison_too_large":
		return append(notices, "The comparison of the branches is too large, so the pull request can't be refreshed.")
	}
	return append(notices, "The branches can't be compared right now, so the pull request can't be refreshed from this page. Reload the page to try again.")
}

// comments adds comments to v, without forms to reply.
func (v *view) comments(comments []PullComment) {
	v.Pull.Comments = make([]commentRow, len(comments))
	for i, c := range comments {
		row := commentRow{ID: c.ID, Text: v.plain(c.Body), Date: date(c.CreatedAt.Unix(), ""), Age: age(time.Now(), c.CreatedAt.Unix()), Parent: crumb{Name: c.ParentID}}

		if p := c.Position; p.Line != 0 {
			row.Path, row.Side, row.Line = v.fileName(p.Path), p.Side, p.Line
		}
		// The parent can be on another page, or come after its reply.
		if c.ParentID != "" && slices.ContainsFunc(comments, func(p PullComment) bool { return p.ID == c.ParentID }) {
			row.Parent.URL = "#comment-" + c.ParentID
		}
		v.Pull.Comments[i] = row
		v.later(Text{Kind: textComment, Text: row.Text}, func(out template.HTML) { v.Pull.Comments[i].HTML = out })
	}
}

// review adds the commits of the version pr.VersionID to v, and the diff of all of
// them or of the one that the query selects.
func (h *handler) review(ctx context.Context, r *http.Request, v *view, pr *PullDetails) error {
	selected := r.URL.Query().Get("commit")
	got, err := h.auth.ReadReview(ctx, h.client, DiffRequest{Org: v.Org, Repo: v.Repo, ID: pr.ID, Version: pr.VersionID, Commit: selected})
	if statusCode(err) == http.StatusConflict {
		return errNoCommit
	}
	if err != nil {
		return pullError(err)
	}
	repo := &storageapiv1.Repository{Org: v.Org, Name: v.Repo}
	v.DiffOptions = readDiffOptions(r)
	v.Pull.AllCommits = viewURL(r, "commit", "")
	if got.Changes != nil {
		v.Pull.MoreCommits = max(got.Changes.AheadBy-int64(len(got.Changes.Commits)), 0)
		v.Pull.Commits = make([]reviewCommit, len(got.Changes.Commits))
		for i, c := range got.Changes.Commits {
			row := reviewCommit{v.commitRow(repo, c), viewURL(r, "commit", c.Oid), c.Oid == selected, len(c.Parents)}
			v.Pull.Commits[i] = row
			if row.Current {
				v.Pull.Selected = &row
			}
		}
	}
	switch {
	case statusCode(got.Err) == http.StatusUnprocessableEntity && got.Changes == nil:
		v.Message = "The commits of this version can't be compared, or the answer is too large. Compare them with git."
	case statusCode(got.Err) == http.StatusUnprocessableEntity:
		v.Message = "This diff is larger than 1 MiB or can't be read, so it isn't shown."
	case got.Err != nil:
		// The browser may be gone, as in fail.
		if r.Context().Err() == nil {
			h.log.WarnContext(ctx, "pull request page without a diff", "error", got.Err)
		}
		v.Message = diffUnreadable
	case v.Pull.Selected != nil && v.Pull.Selected.Parents == 0:
		v.Message = "This is an initial commit, so it has no parent to compare with."
	default:
		head := pr.SourceOID
		if selected != "" {
			head = selected
		}
		v.setPatch(got.Patch, "No files are changed.")
		v.linkFiles(repo, head)
	}
	if got.Changes != nil && v.Diff == nil && v.Patch == nil && (got.Err != nil || len(got.Patch) > 0) {
		v.Pull.Changes = changesURL(repo, pr.ID, pr.VersionID)
	}
	return nil
}

// pullCursor returns the cursor of a pull request page. It refuses an anonymous
// visitor before anything is read, so the answer says nothing about the
// repository. A repeated cursor is refused, because the page could otherwise be
// another one than the URL asks for.
func (h *handler) pullCursor(r *http.Request) (string, error) {
	if !h.signedIn {
		return "", errSignIn
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q[cursorParam]) > 1 {
		return "", errNotFound
	}
	return q.Get(cursorParam), nil
}

// pullError marks an error without a status as an outage.
func pullError(err error) error {
	if statusCode(err) != 0 {
		return err
	}
	return fmt.Errorf("%w: %w", errPulls, err)
}

// page sets the links to the first and the next page of the list at first, which
// can have a query.
func (v *view) page(first, cursor, next string) {
	if cursor != "" {
		v.First = first
	}
	if next != "" {
		sep := "?"
		if strings.Contains(first, "?") {
			sep = "&"
		}
		v.Next = first + sep + "cursor=" + url.QueryEscape(next)
	}
}

func (v *view) pullRow(repo *storageapiv1.Repository, pr PullRequest) pullRow {
	return pullRow{
		Title:  v.title(pr.Title),
		URL:    pullURL(repo, pr.ID),
		State:  stateLabel(pr.State),
		Date:   date(pr.CreatedAt.Unix(), ""),
		Age:    age(time.Now(), pr.CreatedAt.Unix()),
		Source: v.branch(pr.SourceRef),
		Target: v.branch(pr.TargetRef),
	}
}

// title returns the title of a pull request as text that a link can show.
func (v *view) title(s string) string {
	if t := v.plain(s); visible(t) {
		return t
	}
	return "(no visible title)"
}

// stateLabel never guesses, because a page that calls a pending merge closed or
// merged can be wrong once the merge has ended.
func stateLabel(state string) string {
	switch state {
	case stateOpen:
		return "Open"
	case stateMerging:
		return "Merging"
	case "merged":
		return "Merged"
	case "closed":
		return "Closed"
	}
	return "Unknown state"
}

func (v *view) branch(ref string) branch {
	name := strings.TrimPrefix(ref, "refs/heads/")
	return branch{Name: v.plain(display(name)), Quoted: quotedRef(name)}
}

// visible reports whether s has something to see, which the text of a link
// needs.
func visible(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsGraphic(r) && !unicode.IsSpace(r) && !ignorable(r)
	})
}

// approvalURL returns the page of storage that starts a sign-in to approve the
// current version of pr.
func approvalURL(origin, org, repo string, pr *PullDetails) string {
	return origin + "/-/review/approve?" + url.Values{
		"org":             {org},
		"repo":            {repo},
		"repository_id":   {pr.RepositoryID},
		"pull_request_id": {pr.ID},
		"version_id":      {pr.VersionID},
	}.Encode()
}

// pullURL returns the page of a pull request, or of the list if id is "".
func pullURL(repo *storageapiv1.Repository, id string) string {
	u := url.URL{Path: "/" + repo.Org + "/" + repo.Name + "/pulls"}
	if id != "" {
		u.Path += "/" + id
	}
	return u.String()
}
