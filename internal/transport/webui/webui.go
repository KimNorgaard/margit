// Package webui serves the forge's repository browser and its pull request
// pages. It reads everything but profiles and pull requests through the Storage
// API. A Formatter formats Markdown and code, and all other repository text is
// escaped. Its forms open, comment on, refresh, describe and close pull
// requests, and list the visitor as a reviewer or withdraw the listing. Writers
// can also see and search reviewers. See
// docs/adr/0074-web-ui-architecture.md, docs/adr/0075-browser-sessions.md,
// docs/adr/0082-forge-profiles.md, docs/adr/0090-browser-review-actions.md,
// docs/adr/0095-browser-reviewer-assignment.md and
// docs/adr/0103-rendered-repository-text.md.
package webui

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	// apiTimeout bounds the Storage API calls of one page. It is longer than
	// the 30 seconds a browse request may wait there for a read slot.
	apiTimeout = 40 * time.Second

	// readmeTimeout bounds the call for a README, which must not hold up the
	// directory above it.
	readmeTimeout = 5 * time.Second

	// lastCommitsTimeout bounds the call for the last commits of a directory.
	// git may have to walk the whole history for it.
	lastCommitsTimeout = 3 * time.Second

	// latestTimeout bounds the call for the last commit of a directory or a file.
	latestTimeout = 3 * time.Second

	// menuTimeout bounds the calls for the refs of the menu, and menuBytes the
	// names and links in it, because each link repeats the path of the page.
	menuTimeout = 3 * time.Second
	menuBytes   = 256 << 10

	// maxRows bounds the size of a directory page. A row can take many
	// kilobytes, because its link repeats the escaped path.
	maxRows = 1000

	// maxSubject and maxName bound the characters shown of a commit's subject
	// and of a person's name, and maxParents the parents of a commit. git
	// limits none of them.
	maxSubject = 200
	maxName    = 100
	maxParents = 100

	// maxRuns bounds the colored parts of a diff. A patch of very short lines
	// that alternate would otherwise become many times larger as HTML.
	maxRuns = 10000

	// maxURI bounds the URI of a request in bytes.
	maxURI = 8192

	csp = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; " +
		"connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
)

//go:embed templates.html
var templateText string

var templates = template.Must(template.New("webui").Parse(templateText))

//go:embed assets/style.css assets/menus.js assets/favicon.svg assets/margit-wordmark-navy.svg assets/margit-wordmark-light.svg
var assets embed.FS

const svgType = "image/svg+xml"

// assetTypes has the content type of each file the handler serves.
var assetTypes = map[string]string{
	"style.css":                 "text/css; charset=utf-8",
	"menus.js":                  "text/javascript; charset=utf-8",
	"favicon.svg":               svgType,
	"margit-wordmark-navy.svg":  svgType,
	"margit-wordmark-light.svg": svgType,
}

// orgName is the organization name rule of Spec 6 section 2. Checking it here
// keeps requests such as /favicon.ico away from storage.
var orgName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$`)

const reservedOrg = "api"

// repoName is the repository name rule of Spec 6 section 2, which also refuses
// the suffix .git.
var repoName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

var objectID = regexp.MustCompile(`^[0-9a-f]{40}$`)

// errorPage is the template of every page about a failure.
const errorPage = "error"

const signInRequired = "Sign-in required"

var errNotFound = errors.New("webui: not found")

type handler struct {
	// client is anonymous, except in the copy that authenticate makes for one
	// signed-in request.
	client *client.Client

	// signedIn is set in that copy.
	signedIn bool

	// auth is nil when sign-in is off.
	auth *Auth

	// formatter is nil if texts are shown as they are.
	formatter Formatter

	// cloneOrigin is that of New.
	cloneOrigin string

	log   *slog.Logger
	pages chan struct{}

	// homes holds one slot for each front page that maxHomes allows.
	homes chan struct{}

	// images holds one slot for each image that maxImages allows.
	images chan struct{}

	// registrations holds one slot for each form that maxRegistrations allows. Such
	// a form takes a slot of pages too.
	registrations chan struct{}
}

// view is the data of one page. Template names the template that shows it.
type view struct {
	Template string
	Title    string
	Org      string
	Repo     string

	// Theme is "light", "dark" or "" for the browser's setting. ReturnTo is the path
	// that the form to change it leads back to, and empty on the answer to a form,
	// which has no page to go back to.
	Theme    string
	ReturnTo string

	// SignIn shows the sign-in link in the header. CSRF is the token of the
	// sign-out form, and is empty unless the request has a session cookie.
	// OfferSignIn adds a sign-in link to an error page.
	SignIn      bool
	CSRF        string
	OfferSignIn bool

	// Login is the link to sign in, which leads back to the page.
	Login string

	// SSHLoginURL goes straight to storage, with no forge state. The header links to
	// the page that explains it.
	SSHLoginURL string

	// AccountPage is the path of the current account settings page, also when it
	// shows an error, and empty elsewhere.
	AccountPage string

	// NoForms leaves out the sign-out form and its token, on the answer to a form
	// from another site or to a stale form to list oneself as a reviewer.
	NoForms bool

	// ProfileLink shows the link to the profile page in the account settings,
	// and Handle is the visitor's own handle on that page.
	ProfileLink bool
	Handle      string

	// OrganizationsLink shows the link to the organizations page in the account
	// settings if storage advertises memberships, and Organizations are the
	// visitor's own on that page.
	OrganizationsLink bool
	Organizations     []client.OrganizationMembership

	// PullsLink shows the link to the repository's pull requests. Pulls belongs
	// to that page, and Pull to the page of one pull request.
	PullsLink bool
	Pulls     []pullRow
	Pull      *pullDetails

	// Versions belongs to the list of a pull request's versions.
	Versions *versionList

	// CommentForm is the comment form of a pull request page or of an error page
	// after sending one, which can be a reply. CloseForm is the form to close an
	// open pull request on the same pages. FormNote says why a pull request page
	// has neither, or that the link to confirm a merge can't be read.
	CommentForm *pullFormView
	CloseForm   *pullFormView
	FormNote    string

	// OpenForm opens a pull request, on the list or on an error page after sending
	// it. That error page has the URL of the list in PullList. RefreshForm adds a
	// version to a pull request whose branches allow it, on its page or on an error page.
	OpenForm    *pullFormView
	PullList    string
	RefreshForm *pullFormView

	// MergeForm reserves a merge, on the page of an open pull request or on an error
	// page after sending it.
	MergeForm *pullFormView

	// ListForm lists the visitor as a reviewer or renews the listing, and
	// WithdrawForm withdraws it. The listing page has both, and an error page after
	// sending one of them has at most that one.
	ListForm     *pullFormView
	WithdrawForm *pullFormView

	// Listing is the URL of the repository's listing page. The list of pull
	// requests links to it, and so does the error page of a listing form.
	Listing string

	// Reviewers belongs to the reviewers page of a pull request. An error page after
	// sending a form of that page has only its URL, and ReviewerForm to send the
	// form again.
	Reviewers    *reviewerPage
	ReviewerForm *reviewerForm

	// Protection belongs to the branch protection page.
	Protection *protection

	// Changes belongs to the pages of a version's changes.
	Changes *changes

	// Restart is the URL of the pull request on the error pages for
	// errStalePage, errNoCommit, errNoChanges and a pull request form that can't succeed
	// anymore, and empty on every other page.
	Restart string

	// Message says what went wrong, on the home and error pages, and why a
	// file or diff page has no text.
	Message string

	// Hidden is set on an error page if signing in could show the page instead.
	Hidden bool

	// Query is the organization name the home page's form shows, and Home the rest of
	// that page. Listed is the list on that page and on an organization's, and Search the
	// text that filters it.
	Query  string
	Home   *homePage
	Listed *repoList

	Repos []storageapiv1.Repository

	// RefKind is "Branch", "Tag", "Commit" or "Ref", and Ref is the name
	// without the prefix that RefKind stands for. NameKind is set when Ref could
	// pass for another kind, so the page has the word and not only an icon.
	RefKind   string
	NameKind  bool
	RefQuoted string
	Ref       string

	// Branches and Tags are the URLs of the pages that switch to another ref.
	// BranchCount and TagCount say how many there are, such as "100+ branches", and
	// are empty if the refs can't be read.
	Branches, BranchCount string
	Tags, TagCount        string

	// Latest is the last commit that changed the directory or file of the page, or
	// nil if it can't be read.
	Latest *commitRow

	// Menu switches to another ref, on the pages of a directory, a file and a
	// history. It is nil if the refs can't be read.
	Menu *refMenu

	// CloneURL is what git clones the repository from, on the page of its root
	// directory. It is empty if the forge doesn't know that address.
	CloneURL string

	// PushCommands push a first commit to the default branch of an empty repository.
	PushCommands string

	// Heading, Refs, Path and Current belong to a branch or tag page. Path is
	// the path its links keep, and Current the URL the visitor came from. It is
	// empty where the link to the default branch covers it. Search is the start
	// of the names that the page is limited to, and All the URL without that limit.
	Heading string
	Refs    []refRow
	Path    string
	Current string
	Search  string
	All     string

	// Find is the search for files, on directory and file pages and on its own.
	Find *finder

	// Compare is the page that compares two revisions, and CompareURL the link to it on a
	// branch or tag page.
	Compare    *comparison
	CompareURL string

	Crumbs  []crumb
	Entries []entry

	// HasLast is set when an entry has a last commit.
	HasLast bool

	// Readme is the README file of the directory, or nil. Text or
	// Message has its content.
	Readme *crumb

	Unborn    bool
	Truncated bool

	// History and Files are the URLs of the history and of the root directory
	// at the page's revision. They are empty where the page links to those of the
	// default branch.
	History string
	Files   string

	// Size, Text and Lines are a file's size, its text and its line numbers,
	// one per line. Text is also a commit's message.
	Size  string
	Text  string
	Lines string

	// Markdown is Text as formatted Markdown, and Code as highlighted code. At
	// most one is set. SourceURL is the page with the Markdown's source, and
	// FormattedURL the way back from there.
	Markdown, Code          template.HTML
	SourceURL, FormattedURL string

	// WrapURL is the file's page with long lines wrapped, or without that if Wrap is
	// set. Wrapped is then the text with an element for each line, and Wide is set if a
	// line number has more than four digits.
	Wrap    bool
	Wide    bool
	WrapURL string
	Wrapped template.HTML

	// Permalink is the page of the file at the commit it was read from. Storage that
	// doesn't name that commit yet gets the last one that changed the file, and it is
	// empty if that can't be read either.
	Permalink string

	// Raw and Download are the URLs of the file's bytes, or empty if it is too large.
	Raw, Download string

	// Image is the name of the file and its URL as an image, for a page that shows it as
	// one.
	Image *crumb

	// HasBidi is set when direction controls were replaced on the page.
	HasBidi bool

	// Unformatted is set when a text could not be formatted. pending are the texts
	// to format.
	Unformatted bool
	pending     []pendingText

	// Redirect is the page to send the browser to in place of this one.
	Redirect string

	Commits []commitRow

	// First and Next are the URLs of the first and the next page of a history
	// or a list of refs, pull requests, versions, comments or reviewers, and empty where there
	// is no such link.
	First string
	Next  string

	Commit *commitDetails

	// signatures are those of the page's commits or tags. nameSigners adds the
	// handles.
	signatures []*signature

	// Diff is the patch that the page shows, file by file. Patch has the whole
	// patch in its place if it is too large for that, and then LargeDiff is set,
	// or isn't in git's format. Uncolored is set when it has too many parts to
	// color, and is then one part.
	DiffOptions   diffOptions
	Diff          *diff
	LargeDiff     bool
	Patch         []run
	UnusualBreaks bool
	Uncolored     bool
}

// The kinds of a patch's lines, which are also CSS classes. A context line has
// the kind "".
const (
	kindAdd  = "add"
	kindDel  = "del"
	kindHunk = "hunk" // a hunk header
	kindMeta = "meta" // what git says about the files
)

// run is a part of a patch whose lines are all of one kind.
type run struct{ Kind, Text string }

// refRow is one branch or tag. Quoted is the exact name as a Go string, and is
// empty when Name shows it exactly. Root is the URL of the ref's root
// directory, and is empty when URL is the same page. Last is the commit at the tip of
// a branch, if storage answered it.
type refRow struct {
	Name, Quoted, URL, Root string
	Default, Selected       bool
	Signature               *signature
	Last                    *commitRow
	Tagger                  *person // who made an annotated tag, if storage answered it
}

// refMenu is the menu of branches and tags. Branches and Tags are the paths of
// the pages that its search opens, with Kind and Ref as their view and ref
// parameters. More is set when the repository has names that aren't in it.
type refMenu struct {
	Groups         []refGroup
	Branches, Tags string
	Kind, Ref      string
	More           bool
}

type refGroup struct {
	Heading string
	Refs    []refRow

	// prefix starts the full names of the refs.
	prefix string
}

// commitRow is one commit in a history.
type commitRow struct {
	Subject, URL, ShortOID string
	Author                 person
	Signature              *signature

	// OID and Files are set only on a history page. Files is the root directory at the
	// commit.
	OID, Files string
}

// commitDetails is the commit of a commit page. MoreParents counts the parents
// left out of Parents.
type commitDetails struct {
	OID, Subject      string
	Author, Committer person
	Parents           []crumb
	MoreParents       int
	Signature         *signature
}

// person is a commit's author or committer. Age is how long ago Date was, or empty for a
// date in the future.
type person struct{ Name, Date, Age string }

// crumb is one step of a path. The last one has no URL.
type crumb struct{ Name, URL string }

// entry is one row of a directory. A submodule has no URL.
type entry struct {
	Name, Kind, URL, Size string

	// raw is the exact name. Last is the last commit that changed the entry,
	// if it is known.
	raw  string
	Last *commitRow
}

// New returns the browser's handler. c must be anonymous, because every
// visitor without a session sees what it can read. A nil auth turns sign-in
// off, and with a nil format all text is shown as it is. cloneOrigin is the origin that
// git clones from, without a slash at the end, and "" for no clone URLs.
func New(c *client.Client, auth *Auth, format Formatter, cloneOrigin string, log *slog.Logger) http.Handler {
	h := &handler{
		client: c, auth: auth, formatter: format, cloneOrigin: cloneOrigin, log: log,
		pages: make(chan struct{}, 16), homes: make(chan struct{}, maxHomes), images: make(chan struct{}, maxImages), registrations: make(chan struct{}, maxRegistrations),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.home)
	mux.HandleFunc("POST /-/theme", h.postTheme)
	mux.HandleFunc("GET /{org}", h.page((*handler).repos))
	h.repoRoutes(mux)
	// A wildcard for the file would conflict with /{org}/{repo}/pulls.
	for name := range assetTypes {
		mux.HandleFunc("GET /-/assets/"+name, h.asset)
	}
	if auth != nil {
		mux.HandleFunc("GET /-/login", h.login)
		mux.HandleFunc("GET /-/callback", h.callback)
		mux.HandleFunc("POST /-/logout", h.logout)
		mux.HandleFunc("GET "+organizationsPath, h.visit((*handler).organizations))
		if auth.LookupProfile != nil {
			mux.HandleFunc("GET "+profilePath, h.profile)
		}
		if auth.SSHLoginURL != "" {
			mux.HandleFunc("GET "+sshKeysPath, h.sshKeys)
		}
		if auth.ListPulls != nil {
			mux.HandleFunc("GET /{org}/{repo}/pulls", h.page((*handler).pulls))
			mux.HandleFunc("GET /{org}/{repo}/pulls/{id}", h.page((*handler).pull))
			if auth.AddComment != nil {
				mux.HandleFunc("POST /{org}/{repo}/pulls/{id}/comments", h.postComment)
				mux.HandleFunc("POST /{org}/{repo}/pulls/{id}/close", h.postClose)
				mux.HandleFunc("POST /{org}/{repo}/pulls/{id}/description", h.postDescription)
				if auth.MergePull != nil {
					mux.HandleFunc("POST /{org}/{repo}/pulls/{id}/merge", h.postMerge)
					if auth.MergeTicket != nil && auth.StorageOrigin != "" {
						mux.HandleFunc("GET /{org}/{repo}/pulls/{id}/merge/{continuation}", h.continueMerge)
					}
				}
				if auth.OpenPull != nil {
					mux.HandleFunc("POST /{org}/{repo}/pulls", h.postOpen)
					mux.HandleFunc("POST /{org}/{repo}/pulls/{id}/versions", h.postRefresh)
				}
			}
			if auth.ListReviewer != nil {
				mux.HandleFunc("GET /{org}/{repo}/reviewers", h.page((*handler).reviewerListing))
				mux.HandleFunc("POST /{org}/{repo}/reviewers", h.postListing)
				mux.HandleFunc("POST /{org}/{repo}/reviewers/withdraw", h.postWithdrawal)
			}
			if auth.ReadReviewers != nil {
				mux.HandleFunc("GET /{org}/{repo}/pulls/{id}/reviewers", h.page((*handler).reviewers))
				mux.HandleFunc("POST /{org}/{repo}/pulls/{id}/reviewers", h.postAssignment)
				mux.HandleFunc("POST /{org}/{repo}/pulls/{id}/reviewers/remove", h.postRemoval)
			}
			if auth.ListVersions != nil {
				mux.HandleFunc("GET /{org}/{repo}/pulls/{id}/versions", h.page((*handler).versions))
				mux.HandleFunc("GET /{org}/{repo}/pulls/{id}/versions/{version}", h.page((*handler).version))
			}
			if auth.ReadChanges != nil {
				mux.HandleFunc("GET /{org}/{repo}/pulls/{id}/versions/{version}/changes", h.page((*handler).changes))
			}
		}
	}
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) { h.fail(w, r, errNotFound) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Set before routing, so the mux's own redirects and errors have them.
		hd := w.Header()
		hd.Set("Content-Security-Policy", csp)
		hd.Set("Cache-Control", "no-store")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		setFileHeaders(hd, r.URL)
		if len(r.RequestURI) > maxURI {
			http.Error(w, "URL too long", http.StatusRequestURITooLong)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// repoRoutes adds the pages of a repository that need only the public APIs.
func (h *handler) repoRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{org}/{repo}", h.page((*handler).tree))
	mux.HandleFunc("GET /{org}/{repo}/tree/{path...}", h.page((*handler).tree))
	mux.HandleFunc("GET /{org}/{repo}/blob/{path...}", h.page((*handler).file))
	mux.HandleFunc("GET /{org}/{repo}/find", h.page((*handler).find))
	mux.HandleFunc("GET /{org}/{repo}/image/{path...}", h.image)
	mux.HandleFunc("GET /{org}/{repo}/raw/{path...}", h.raw)
	mux.HandleFunc("GET /{org}/{repo}/commits/{path...}", h.page((*handler).history))
	mux.HandleFunc("GET /{org}/{repo}/branches/{path...}", h.page((*handler).branches))
	mux.HandleFunc("GET /{org}/{repo}/tags/{path...}", h.page((*handler).tags))
	mux.HandleFunc("GET /{org}/{repo}/compare", h.page((*handler).compare))
	mux.HandleFunc("GET /{org}/{repo}/commit/{oid}", h.page((*handler).commit))
	mux.HandleFunc("GET /{org}/{repo}/commit/{oid}/diff", h.oldDiff)
	mux.HandleFunc("GET /{org}/{repo}/settings/branch-protection", h.page((*handler).branchProtection))
}

// page adapts fn, which builds the page of an organization or a repository, as visit
// does.
func (h *handler) page(fn func(*handler, context.Context, *http.Request) (*view, error)) http.HandlerFunc {
	visit := h.visit(fn)
	return func(w http.ResponseWriter, r *http.Request) {
		if !orgName.MatchString(r.PathValue("org")) || r.PathValue("org") == reservedOrg {
			h.fail(w, r, errNotFound)
			return
		}
		visit(w, r)
	}
}

// visit adapts fn, which builds a page. It calls fn on a handler whose client has the
// visitor's access.
func (h *handler) visit(fn func(*handler, context.Context, *http.Request) (*view, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Hold the slot through the response write. A slow reader can
		// keep several MiB of escaped HTML alive after storage returns.
		select {
		case h.pages <- struct{}{}:
			defer func() { <-h.pages }()
		default:
			w.Header().Set("Retry-After", "10")
			http.Error(w, "Browser busy. Try again later.", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), apiTimeout)
		defer cancel()
		visitor, err := h.authenticate(ctx, r)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		v, err := fn(visitor, ctx, r)
		if visitor != h && statusCode(err) == http.StatusUnauthorized {
			// Storage denies a signed-in visitor with 403, so 401 means that it
			// refused the token.
			err = errSession
		}
		if err != nil {
			h.fail(w, r, err)
			return
		}
		if v.Redirect != "" {
			http.Redirect(w, r, v.Redirect, http.StatusFound)
			return
		}
		visitor.nameSigners(ctx, v)
		h.format(r, v)
		h.render(w, r, http.StatusOK, v)
	}
}

func (h *handler) repos(ctx context.Context, r *http.Request) (*view, error) {
	org := r.PathValue("org")
	// Each additional page can require another scan of the organization.
	repos, more, err := h.client.ListReposLimited(ctx, org, 10)
	if err != nil {
		return nil, err
	}
	search := r.URL.Query().Get("q")
	list := newRepoList(repos, search, func(r storageapiv1.Repository) string { return r.Name })
	return &view{Template: "org", Title: org, Org: org, Repos: repos, Listed: list, Search: search, Truncated: more}, nil
}

// open reads the repository of a directory, file, history or ref page. It
// returns it with the full ref and a view that lacks only the template, the
// links to other refs and the content.
func (h *handler) open(ctx context.Context, r *http.Request) (*storageapiv1.Repository, string, *view, error) {
	// r.URL.Query drops what it can't parse, which would show the default
	// branch in place of the ref that was asked for.
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, "", nil, errNotFound
	}
	repo, err := h.client.GetRepo(ctx, r.PathValue("org"), r.PathValue("repo"))
	if err != nil {
		return nil, "", nil, err
	}
	path, ref := r.PathValue("path"), cmp.Or(q.Get("ref"), repo.DefaultBranch)
	v := &view{
		Title:  repo.Org + "/" + repo.Name,
		Org:    repo.Org,
		Repo:   repo.Name,
		Crumbs: crumbs(repo, ref, path),
	}
	// An unborn default branch has no page at its full name.
	if ref != repo.DefaultBranch {
		v.Files = pageURL(repo, "tree", ref, "")
	}
	if ref != repo.DefaultBranch || path != "" {
		v.History = pageURL(repo, "commits", ref, path)
	}
	kind, name := splitRef(ref)
	v.RefKind, v.Ref = kind, v.plain(display(name))
	v.RefQuoted = quotedRef(name)
	v.NameKind = kind == "Ref" || strings.HasPrefix(name, "refs/") || objectID.MatchString(name)
	if path != "" {
		v.Title = v.plain(display(path)) + " · " + v.Title
		for i := range v.Crumbs {
			v.Crumbs[i].Name = v.plain(v.Crumbs[i].Name)
		}
	}
	return repo, ref, v, nil
}

// headsPrefix and tagsPrefix start the full names of branches and tags.
const (
	headsPrefix = "refs/heads/"
	tagsPrefix  = "refs/tags/"
)

// splitRef returns the kind of a full ref name or object ID, as in
// view.RefKind, and the name without the prefix of that kind.
func splitRef(ref string) (kind, name string) {
	if name, ok := strings.CutPrefix(ref, headsPrefix); ok {
		return "Branch", name
	}
	if name, ok := strings.CutPrefix(ref, tagsPrefix); ok {
		return "Tag", name
	}
	if objectID.MatchString(ref) {
		return "Commit", ref
	}
	return "Ref", ref
}

// quotedRef disambiguates names that display alike after escaping or
// UTF-8 replacement.
func quotedRef(name string) string {
	if strings.ContainsFunc(name, ignorable) {
		return strconv.QuoteToASCII(name)
	}
	if quoted := strconv.Quote(name); quoted != `"`+name+`"` {
		return quoted
	}
	return ""
}

// ignorable reports whether r is one of the invisible characters that Go counts
// as graphic and printable. U+2800 is the blank braille pattern, which Unicode
// counts as a symbol.
func ignorable(r rune) bool {
	return r == '\u2800' || unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// The values of a ref page's view parameter say which page its links open. A
// directory has no value.
const (
	viewFile        = "file"
	viewHistory     = "commits"
	viewFileHistory = "file-commits"
)

// blobQuery marks the history of a file, so the history can link back to it.
const blobQuery = "&view=blob"

// refTarget returns the page of path at ref that kind, one of the view values,
// stands for.
func refTarget(repo *storageapiv1.Repository, kind, ref, path string) string {
	switch kind {
	case viewFile:
		return pageURL(repo, "blob", ref, path)
	case viewHistory:
		return pageURL(repo, "commits", ref, path)
	case viewFileHistory:
		return pageURL(repo, "commits", ref, path) + blobQuery
	}
	return pageURL(repo, "tree", ref, path)
}

// linkRefs sets the links to the branch and tag pages, which keep path and
// kind, one of the view values.
func (v *view) linkRefs(repo *storageapiv1.Repository, kind, ref, path string) {
	v.Branches, v.Tags = pageURL(repo, "branches", ref, path), pageURL(repo, "tags", ref, path)
	if kind != "" {
		v.Branches += "&view=" + kind
		v.Tags += "&view=" + kind
	}
}

func (h *handler) branches(ctx context.Context, r *http.Request) (*view, error) {
	return h.refs(ctx, r, headsPrefix)
}

func (h *handler) tags(ctx context.Context, r *http.Request) (*view, error) {
	return h.refs(ctx, r, tagsPrefix)
}

// refs shows one page of the refs that start with prefix. Each links to the
// path and the kind of page that the visitor came from. The path may not exist
// there, so each links to its root directory too.
func (h *handler) refs(ctx context.Context, r *http.Request, prefix string) (*view, error) {
	path := r.PathValue("path")
	// No storage call checks the path here, and a browser would resolve a ".."
	// in the links.
	if path != "" {
		for name := range strings.SplitSeq(path, "/") {
			if name == "" || name == "." || name == ".." {
				return nil, errNotFound
			}
		}
	}
	repo, ref, v, err := h.open(ctx, r)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(ref, "refs/") && !objectID.MatchString(ref) {
		return nil, errNotFound
	}
	q := r.URL.Query()
	kind, cursor, search := q.Get("view"), q.Get(cursorParam), q.Get("q")
	if kind != viewFile && kind != viewHistory && kind != viewFileHistory {
		kind = ""
	}
	page, err := h.listRefs(ctx, repo, client.RefQuery{Prefix: prefix + search, Cursor: cursor})
	if err != nil {
		return nil, err
	}

	v.linkRefs(repo, kind, ref, path)
	v.CompareURL = compareURL(repo, "", "")
	if ref != repo.DefaultBranch && v.plain(display(ref)) == ref {
		v.CompareURL = compareURL(repo, repo.DefaultBranch, ref)
	}
	v.Template, v.Heading = "refs", "Branches"
	first := v.Branches
	if k, _ := splitRef(prefix); k == "Tag" {
		v.Heading, first = "Tags", v.Tags
	}
	if search != "" {
		v.Search, v.All = v.plain(display(search)), first
		first += "&" + url.Values{"q": {search}}.Encode()
	}
	v.Title = v.Heading + " · " + v.Title
	v.Path = v.plain(display(path))
	if path != "" && (kind == viewFile || kind == viewFileHistory) {
		v.History += blobQuery
	}
	// An unborn default branch has no page at its full name.
	if ref != repo.DefaultBranch || path != "" {
		v.Current = refTarget(repo, kind, ref, path)
	}
	if cursor != "" {
		v.First = first
	}
	if page.Next != "" {
		v.Next = first + "&" + url.Values{cursorParam: {page.Next}}.Encode()
	}
	v.Refs = make([]refRow, 0, len(page.Refs))
	for _, item := range page.Refs {
		full := string(item.NameRaw)
		row := v.refRow(repo, place{kind, ref, path}, full)
		if s, ok := page.signed[full]; ok {
			row.Signature = v.signature(&s, "tag")
		}
		if s, ok := page.taggers[full]; ok {
			tagger := v.person(s)
			row.Tagger = &tagger
		}
		if c, ok := page.commits[item.Oid]; ok {
			// Only text on the page counts for the notice about bidi characters.
			c.Author = storageapiv1.Signature{Time: c.Author.Time, TzOffset: c.Author.TzOffset}
			last := v.commitRow(repo, c)
			row.Last = &last
		}
		v.Refs = append(v.Refs, row)
	}
	return v, nil
}

// refRow is the row of the ref full. Its link opens the same place at full.
func (v *view) refRow(repo *storageapiv1.Repository, at place, full string) refRow {
	_, name := splitRef(full)
	row := refRow{
		Name:     v.plain(display(name)),
		Quoted:   quotedRef(name),
		URL:      refTarget(repo, at.kind, full, at.path),
		Root:     pageURL(repo, "tree", full, ""),
		Default:  full == repo.DefaultBranch,
		Selected: full == at.ref,
	}
	if row.Root == row.URL {
		row.Root = ""
	}
	return row
}

// place is what a page shows: path at ref, with the view kind.
type place struct{ kind, ref, path string }

// menu adds the menu of refs to v, the page of at. The page is useful without
// it, so a failure only leaves it out.
func (h *handler) menu(ctx context.Context, v *view, repo *storageapiv1.Repository, at place) {
	readCtx, cancel := context.WithTimeout(ctx, menuTimeout)
	defer cancel()
	prefixes := [...]string{headsPrefix, tagsPrefix}
	var pages [len(prefixes)]*client.RefPage
	var errs [len(prefixes)]error
	var wg sync.WaitGroup
	for i, prefix := range prefixes {
		wg.Go(func() {
			pages[i], errs[i] = h.client.ListRefs(readCtx, repo.Org, repo.Name, client.RefQuery{Prefix: prefix})
		})
	}
	wg.Wait()
	if err := errors.Join(errs[:]...); err != nil {
		// The browser may be gone, as in fail.
		if ctx.Err() == nil {
			h.log.WarnContext(ctx, "read refs for the menu", "error", err)
		}
		return
	}
	v.BranchCount = count(len(pages[0].Refs), pages[0].Next != "", "branch", "branches")
	v.TagCount = count(len(pages[1].Refs), pages[1].Next != "", "tag", "tags")
	m := &refMenu{Branches: pageURL(repo, "branches", at.ref, at.path), Tags: pageURL(repo, "tags", at.ref, at.path), Kind: at.kind}
	// The form sends the parameters, not the URLs.
	m.Branches, _, _ = strings.Cut(m.Branches, "?")
	m.Tags, _, _ = strings.Cut(m.Tags, "?")
	// A browser can't send bytes that aren't UTF-8, and no page holds raw bidi
	// characters. Without the field, the search selects the default branch.
	if v.plain(display(at.ref)) == at.ref {
		m.Ref = at.ref
	}
	for i, prefix := range prefixes {
		// The default branch and the ref of the page come first, because the
		// page of refs may end before them.
		var names []string
		for _, name := range []string{repo.DefaultBranch, at.ref} {
			// A complete page shows whether the ref exists.
			exists := pages[i].Next != "" || slices.ContainsFunc(pages[i].Refs, func(item storageapiv1.Ref) bool {
				return string(item.NameRaw) == name
			})
			if exists && strings.HasPrefix(name, prefix) && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		for _, item := range pages[i].Refs {
			if name := string(item.NameRaw); !slices.Contains(names[:min(len(names), 2)], name) {
				names = append(names, name)
			}
		}
		m.More = m.More || pages[i].Next != ""
		group := refGroup{Heading: [...]string{"Branches", "Tags"}[i], prefix: prefix}
		remaining := menuBytes / len(prefixes)
		for _, name := range names {
			row := v.refRow(repo, at, name)
			if remaining -= len(row.Name) + len(row.Quoted) + len(row.URL); remaining < 0 {
				m.More = true
				break
			}
			group.Refs = append(group.Refs, row)
		}
		if len(group.Refs) > 0 {
			m.Groups = append(m.Groups, group)
		}
	}
	if len(m.Groups) > 0 {
		v.Menu = m
	}
}

// count says how many things there are, or that there are more than n.
func count(n int, more bool, one, many string) string {
	switch {
	case more:
		return fmt.Sprintf("%d+ %s", n, many)
	case n == 1:
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// toolbar adds the menu of refs and the last commit to v, the page of a directory
// or a file, and returns the ID of that commit, or "" if it can't be read.
func (h *handler) toolbar(ctx context.Context, v *view, repo *storageapiv1.Repository, at place) string {
	var latest *storageapiv1.Commit
	var wg sync.WaitGroup
	wg.Go(func() { latest = h.latest(ctx, repo, at) })
	h.menu(ctx, v, repo, at)
	wg.Wait()
	v.Find = v.newFinder(repo, at.ref)
	if latest == nil {
		return ""
	}
	row := v.commitRow(repo, *latest)
	v.Latest = &row
	return latest.Oid
}

// latest reads the last commit that changed at. The page is useful without it, so a
// failure returns nil.
func (h *handler) latest(ctx context.Context, repo *storageapiv1.Repository, at place) *storageapiv1.Commit {
	readCtx, cancel := context.WithTimeout(ctx, latestTimeout)
	defer cancel()
	page, err := h.client.ListCommits(readCtx, repo.Org, repo.Name, client.CommitQuery{Ref: at.ref, Path: at.path, Limit: 1})
	if err != nil {
		// The browser may be gone, as in fail.
		if ctx.Err() == nil {
			h.log.WarnContext(ctx, "read the last commit", "error", err)
		}
		return nil
	}
	if len(page.Commits) == 0 {
		return nil
	}
	return &page.Commits[0]
}

// plainBranch matches the full names of branches that a shell takes as they are.
var plainBranch = regexp.MustCompile(`^refs/heads/[A-Za-z0-9._/-]+$`)

// tree shows a directory. Without a path and a ref, it is the repository's
// overview.
func (h *handler) tree(ctx context.Context, r *http.Request) (*view, error) {
	repo, ref, v, err := h.open(ctx, r)
	if err != nil {
		return nil, err
	}
	v.Template = "repo"
	path := r.PathValue("path")
	if path == "" && h.cloneOrigin != "" {
		v.CloneURL = h.cloneOrigin + "/" + repo.Org + "/" + repo.Name + ".git"
	}
	v.linkRefs(repo, "", ref, path)
	tree, err := h.client.GetTree(ctx, repo.Org, repo.Name, ref, path)
	if unborn(r, err) {
		v.Unborn = true
		if v.CloneURL != "" && plainBranch.MatchString(repo.DefaultBranch) {
			v.PushCommands = "git remote add origin " + v.CloneURL + "\ngit push -u origin HEAD:" + repo.DefaultBranch
		}
		h.menu(ctx, v, repo, place{"", ref, path})
		return v, nil
	}
	if err != nil {
		return nil, err
	}
	v.Entries, v.Truncated = rows(repo, ref, path, tree)
	for i := range v.Entries {
		v.Entries[i].Name = v.plain(v.Entries[i].Name)
	}
	h.readme(ctx, v, repo, place{"", ref, path}, tree)
	// A push between the two calls can change the directory.
	if last := h.lastCommits(ctx, repo, ref, path); last != nil && last.Oid == tree.Oid {
		v.addLast(repo, last)
	}
	h.toolbar(ctx, v, repo, place{"", ref, path})
	return v, nil
}

// lastCommits reads the last commit of each entry of a directory. The
// directory is useful without them, so a failure only leaves them out.
func (h *handler) lastCommits(ctx context.Context, repo *storageapiv1.Repository, ref, path string) *storageapiv1.LastCommits {
	readCtx, cancel := context.WithTimeout(ctx, lastCommitsTimeout)
	defer cancel()
	last, err := h.client.GetLastCommits(readCtx, repo.Org, repo.Name, ref, path)
	if err != nil {
		// The browser may be gone, as in fail.
		if ctx.Err() == nil {
			h.log.WarnContext(ctx, "read last commits", "error", err)
		}
		return nil
	}
	return last
}

// addLast adds the last commit of each entry to v.
func (v *view) addLast(repo *storageapiv1.Repository, last *storageapiv1.LastCommits) {
	commits := make(map[string]storageapiv1.Commit, len(last.Commits))
	for _, c := range last.Commits {
		commits[c.Oid] = c
	}
	names := make(map[string]string, len(last.Entries))
	for _, e := range last.Entries {
		names[string(e.NameRaw)] = e.CommitOid
	}
	for i := range v.Entries {
		e := &v.Entries[i]
		if c, ok := commits[names[e.raw]]; ok {
			e.Last = &commitRow{Subject: v.subject(c.Message), URL: commitURL(repo, c.Oid), Author: v.person(storageapiv1.Signature{Time: c.Author.Time, TzOffset: c.Author.TzOffset})}
			v.HasLast = true
		}
	}
}

// readmeNames are the names of a README in lowercase, the preferred one first.
var readmeNames = []string{"readme.md", "readme", "readme.txt", "readme.rst", "readme.adoc"}

// readme adds the README of the directory at to v. The
// directory is useful without it, so a failure only leaves a message.
func (h *handler) readme(ctx context.Context, v *view, repo *storageapiv1.Repository, at place, tree *storageapiv1.Tree) {
	best, name := len(readmeNames), ""
	for _, e := range tree.Entries {
		// The content of a symbolic link is only its target.
		if e.Type != storageapiv1.TreeEntryTypeBlob || e.Mode == "120000" {
			continue
		}
		if i := slices.Index(readmeNames, strings.ToLower(string(e.NameRaw))); i >= 0 && i < best {
			best, name = i, string(e.NameRaw)
		}
	}
	if name == "" {
		return
	}
	path := name
	if at.path != "" {
		path = at.path + "/" + name
	}
	v.Readme = &crumb{Name: name, URL: pageURL(repo, "blob", at.ref, path)}
	readCtx, cancel := context.WithTimeout(ctx, readmeTimeout)
	defer cancel()
	blob, err := h.client.GetBlobPreview(readCtx, repo.Org, repo.Name, at.ref, path)
	if err != nil {
		// The browser may be gone, as in fail.
		if ctx.Err() == nil {
			h.log.WarnContext(ctx, "read README", "error", err)
		}
		v.Message = "This file can't be read right now."
		return
	}
	v.setText(blob)
	if isMarkdown(name) {
		v.formatFile(repo, at.ref, path)
	}
}

// unborn reports whether err, from reading what r asks for, means that the
// default branch has no commits.
func unborn(r *http.Request, err error) bool {
	q := r.URL.Query()
	return r.PathValue("path") == "" && q.Get("ref") == "" && q.Get(cursorParam) == "" && statusCode(err) == http.StatusNotFound
}

// statusCode returns the status of an error response from storage or of a
// refusal by one of the pull request functions of Auth, and 0 for any other error.
func statusCode(err error) int {
	if e, ok := errors.AsType[interface {
		error
		HTTPStatus() int
	}](err); ok {
		return e.HTTPStatus()
	}
	var e *client.Error
	if errors.As(err, &e) {
		return e.StatusCode
	}
	return 0
}

// history shows one page of the commits of a ref, or of those that change a
// path. The cursor comes from storage, and holds the commit the history starts
// at, so a push between two pages doesn't move their commits.
func (h *handler) history(ctx context.Context, r *http.Request) (*view, error) {
	repo, ref, v, err := h.open(ctx, r)
	if err != nil {
		return nil, err
	}
	v.Template, v.Title = "history", "History · "+v.Title
	path, cursor := r.PathValue("path"), r.URL.Query().Get(cursorParam)
	first := pageURL(repo, "commits", ref, path)
	route, kind := "tree", viewHistory
	if r.URL.Query().Get("view") == "blob" {
		route, kind = "blob", viewFileHistory
		first += blobQuery
		v.History = first
	}
	v.linkRefs(repo, kind, ref, path)
	page, err := h.client.ListCommits(ctx, repo.Org, repo.Name, client.CommitQuery{Ref: ref, Path: path, Cursor: cursor, Signatures: true})
	// Spec 13 uses 422 for both invalid queries and oversized commits.
	// Only the latter should get a size notice.
	var apiErr *client.Error
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity && apiErr.Message == "the commit is larger than 8 MiB" {
		return nil, client.ErrTooLarge
	}
	if unborn(r, err) {
		v.Unborn = true
		h.menu(ctx, v, repo, place{kind, ref, path})
		return v, nil
	}
	if err != nil {
		return nil, err
	}
	v.Crumbs[len(v.Crumbs)-1].URL = pageURL(repo, route, ref, path)
	if cursor != "" {
		// Storage follows the cursor independently of the ref in the URL.
		v.Ref, v.HasBidi = "", false
		v.First = first
	} else {
		h.menu(ctx, v, repo, place{kind, ref, path})
	}
	if page.Next != "" {
		v.Next = first + "&" + url.Values{cursorParam: {page.Next}}.Encode()
	}
	v.Commits = make([]commitRow, 0, len(page.Commits))
	for _, c := range page.Commits {
		row := v.commitRow(repo, c)
		row.OID, row.Files = c.Oid, pageURL(repo, "tree", c.Oid, "")
		v.Commits = append(v.Commits, row)
	}
	return v, nil
}

// openCommit reads the commit of a commit page. It returns it with its
// repository, and a view that lacks the template and the content.
func (h *handler) openCommit(ctx context.Context, r *http.Request) (*storageapiv1.Repository, *storageapiv1.Commit, *view, error) {
	oid := r.PathValue("oid")
	if !objectID.MatchString(oid) {
		return nil, nil, nil, errNotFound
	}
	repo := &storageapiv1.Repository{Org: r.PathValue("org"), Name: r.PathValue("repo")}
	c, err := h.client.GetCommit(ctx, repo.Org, repo.Name, oid)
	if statusCode(err) == http.StatusUnprocessableEntity {
		// The ID is valid, so storage refused the commit for its size.
		return nil, nil, nil, client.ErrTooLarge
	}
	if err != nil {
		return nil, nil, nil, err
	}
	shown := c.Parents[:min(len(c.Parents), maxParents)]
	v := &view{
		Title:   short(oid) + " · " + repo.Org + "/" + repo.Name,
		Org:     repo.Org,
		Repo:    repo.Name,
		History: pageURL(repo, "commits", oid, ""),
		Files:   pageURL(repo, "tree", oid, ""),
		Commit: &commitDetails{
			OID:         oid,
			Parents:     make([]crumb, 0, len(shown)),
			MoreParents: len(c.Parents) - len(shown),
		},
	}
	v.Commit.Signature = v.signature(c.Signature, "commit")
	v.linkRefs(repo, "", oid, "")
	for _, p := range shown {
		v.Commit.Parents = append(v.Commit.Parents, crumb{Name: short(p), URL: commitURL(repo, p)})
	}
	return repo, c, v, nil
}

// commit shows one commit, with the patch from its first parent whole or not at
// all. The parent is an ancestor of the commit, so it is also the merge base
// that storage compares from.
func (h *handler) commit(ctx context.Context, r *http.Request) (*view, error) {
	repo, c, v, err := h.openCommit(ctx, r)
	if err != nil {
		return nil, err
	}
	v.Template = "commit"
	v.DiffOptions = readDiffOptions(r)
	v.Commit.Author, v.Commit.Committer = v.person(c.Author), v.person(c.Committer)
	v.Commit.Subject = v.subject(c.Message)
	msg := strings.TrimRight(c.Message, "\n")
	if len(msg) > client.PreviewLimit {
		// Drop the character that the limit may have cut in two.
		msg, v.Truncated = strings.ToValidUTF8(msg[:client.PreviewLimit], ""), true
	}
	// The title has the first line, unless it was cut.
	if first, rest, _ := strings.Cut(strings.TrimSpace(msg), "\n"); utf8.RuneCountInString(first) <= maxSubject {
		msg = strings.TrimLeft(rest, "\r\n")
	}
	v.Text = v.plain(msg)
	if len(c.Parents) == 0 {
		return v, nil
	}

	parent := c.Parents[0]
	if !objectID.MatchString(parent) {
		return nil, fmt.Errorf("webui: storage answered with the parent %q", parent)
	}
	patch, err := h.client.ComparePatch(ctx, repo.Org, repo.Name, parent, v.Commit.OID)
	switch {
	// Both IDs are valid, so a 422 means the patch is over storage's own limit.
	case errors.Is(err, client.ErrTooLarge), statusCode(err) == http.StatusUnprocessableEntity:
		v.Message = diffTooLarge
	case h.signedIn && statusCode(err) == http.StatusUnauthorized:
		return nil, err
	case err != nil:
		// The rest of the page is useful without the diff. The browser may be
		// gone, as in fail.
		if r.Context().Err() == nil {
			h.log.WarnContext(ctx, "read diff", "error", err)
		}
		v.Message = diffUnreadable
	default:
		v.setPatch(patch, "This commit changes no files compared with its first parent.")
		v.linkFiles(repo, v.Commit.OID)
	}
	return v, nil
}

// linkFiles links each file of the diff to its page at ref.
func (v *view) linkFiles(repo *storageapiv1.Repository, ref string) {
	if v.Diff == nil {
		return
	}
	for i := range v.Diff.Files {
		f := &v.Diff.Files[i]
		if u := pageURL(repo, "blob", ref, f.path); !f.noBlob && len(u) <= maxURI {
			f.URL = u
		}
	}
}

// oldDiff redirects from the page that had a commit's diff.
func (h *handler) oldDiff(w http.ResponseWriter, r *http.Request) {
	org, name, oid := r.PathValue("org"), r.PathValue("repo"), r.PathValue("oid")
	if !orgName.MatchString(org) || !repoName.MatchString(name) || !objectID.MatchString(oid) {
		h.fail(w, r, errNotFound)
		return
	}
	w.Header().Set("Location", commitURL(&storageapiv1.Repository{Org: org, Name: name}, oid))
	w.WriteHeader(http.StatusSeeOther)
}

const diffUnreadable = "The diff can't be read right now. Reload the page to try again."

var diffTooLarge = "This diff is larger than " + size(client.PreviewLimit) + ", so it isn't shown. Use git to read it."

// setPatch sets the patch that the page shows, or only Message if it isn't
// text of at most client.PreviewLimit bytes. empty is the message for a patch
// without content.
func (v *view) setPatch(patch []byte, empty string) {
	switch {
	case len(patch) > client.PreviewLimit:
		v.Message = diffTooLarge
	case len(patch) == 0:
		v.Message = empty
	case bytes.IndexByte(patch, 0) >= 0:
		v.Message = "This diff contains binary data, so it isn't shown. Use git to read it."
	case !utf8.Valid(patch):
		v.Message = "This diff isn't valid UTF-8, so it isn't shown. Use git to read it."
	default:
		// Show the CR of CRLF too, or a change of line endings would have
		// equal old and new lines.
		raw := string(patch)
		v.UnusualBreaks = strings.ContainsAny(raw, "\r\v\f\u0085\u2028\u2029")
		text := v.plain(strings.ReplaceAll(raw, "\r", "\u240D"))
		if v.Diff, v.LargeDiff = v.parseDiff(text); v.Diff != nil {
			return
		}
		if v.Patch = runs(text); v.Patch == nil {
			v.Patch, v.Uncolored = []run{{Text: text}}, true
		}
	}
}

// runs splits a patch into parts of one kind each, which together are the
// whole patch. It returns nil when there are more than maxRuns.
func runs(patch string) []run {
	var (
		result []run
		pos    hunk
		kind   string
		start  int
		next   int
	)
	for line := range strings.Lines(patch) {
		k := pos.kind(line)
		if k != kind && next > start {
			if len(result) == maxRuns-1 {
				return nil
			}
			result = append(result, run{kind, patch[start:next]})
			start = next
		}
		kind = k
		next += len(line)
	}
	return append(result, run{kind, patch[start:]})
}

var hunkHeader = regexp.MustCompile(`^@@ -[0-9]+(?:,([0-9]+))? \+[0-9]+(?:,([0-9]+))? @@`)

// hunk counts the old and new lines left in the current hunk of a patch. The
// counts tell a removed line "-- x" from the file header "--- x".
type hunk struct{ before, after int }

// kind returns the kind of the patch's next line, as in run.
func (h *hunk) kind(line string) string {
	if h.before > 0 || h.after > 0 {
		switch line[0] {
		case '+':
			h.after--
			return kindAdd
		case '-':
			h.before--
			return kindDel
		case '\\': // "\ No newline at end of file"
			return kindMeta
		}
		h.before--
		h.after--
		return ""
	}
	m := hunkHeader.FindStringSubmatch(line)
	if m == nil {
		return kindMeta
	}
	h.before, h.after = lineCount(m[1]), lineCount(m[2])
	return kindHunk
}

// lineCount parses a count of a hunk header, which git leaves out when it is 1.
func lineCount(s string) int {
	if s == "" {
		return 1
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}

func commitURL(repo *storageapiv1.Repository, oid string) string {
	u := url.URL{Path: "/" + repo.Org + "/" + repo.Name + "/commit/" + oid}
	return u.String()
}

func short(oid string) string { return oid[:min(len(oid), 7)] }

// subject returns the first line of a commit message.
func (v *view) subject(msg string) string {
	s, _, _ := strings.Cut(strings.TrimSpace(msg), "\n")
	s = v.line(strings.TrimSpace(s), maxSubject)
	// The subject is the link to the commit, so it needs something to see.
	if !visible(s) {
		return "(no subject)"
	}
	return s
}

func (v *view) commitRow(repo *storageapiv1.Repository, c storageapiv1.Commit) commitRow {
	return commitRow{
		Subject: v.subject(c.Message), URL: commitURL(repo, c.Oid), ShortOID: short(c.Oid), Author: v.person(c.Author),
		Signature: v.signature(c.Signature, "commit"),
	}
}

func (v *view) person(s storageapiv1.Signature) person {
	return person{Name: v.line(s.Name, maxName), Date: date(s.Time, s.TzOffset), Age: age(time.Now(), s.Time)}
}

// line returns at most n characters of s, as plain does.
func (v *view) line(s string, n int) string {
	for i := range s {
		if n == 0 {
			s = s[:i] + "…"
			break
		}
		n--
	}
	return v.plain(s)
}

// plain returns s with LF as its only line break and without direction
// controls, which can make text appear in a different order. It sets HasBidi
// when it replaced one.
func (v *view) plain(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= utf8.RuneSelf && unicode.Is(unicode.Bidi_Control, r) {
			v.HasBidi = true
			return unicode.ReplacementChar
		}
		return r
	}, lineBreaks.Replace(s))
}

// date formats a commit's time in the offset it was made in, or in UTC when
// the offset isn't a valid one. git stores any 64-bit time, and one outside
// the years 1 to 9999 is shown as its number of seconds.
func date(secs int64, offset string) string {
	const first, last = -62135596800, 253402300799
	if secs < first || secs > last {
		return fmt.Sprintf("%d seconds since 1970", secs)
	}
	t := time.Unix(secs, 0).UTC()
	if z, err := time.Parse("-0700", offset); err == nil {
		_, east := z.Zone()
		t = t.In(time.FixedZone("", east))
	}
	return t.Format("2006-01-02 15:04 -0700")
}

// age says how long before now secs is, in its largest whole unit. It is empty
// for a time in the future, which a commit can claim.
func age(now time.Time, secs int64) string {
	const minute, hour, day = 60, 60 * 60, 24 * 60 * 60
	past := now.Unix() - secs
	if secs > now.Unix() || past < 0 {
		return ""
	}
	for _, unit := range []struct {
		name string
		secs int64
	}{{"year", 365 * day}, {"month", 30 * day}, {"day", day}, {"hour", hour}, {"minute", minute}} {
		switch n := past / unit.secs; {
		case n == 1:
			return "1 " + unit.name + " ago"
		case n > 1:
			return fmt.Sprintf("%d %ss ago", n, unit.name)
		}
	}
	return "just now"
}

// file shows an image, or a file's text, or only its size when it is neither an image
// of at most maxImage bytes nor UTF-8 text of at most client.PreviewLimit bytes.
func (h *handler) file(ctx context.Context, r *http.Request) (*view, error) {
	repo, ref, v, err := h.open(ctx, r)
	if err != nil {
		return nil, err
	}
	v.Template = "file"
	v.History += blobQuery
	path := r.PathValue("path")
	v.linkRefs(repo, viewFile, ref, path)
	blob, err := h.client.GetBlobPreview(ctx, repo.Org, repo.Name, ref, path)
	if statusCode(err) == http.StatusNotFound {
		// A link in a Markdown file can lead to a directory.
		if _, treeErr := h.client.GetTree(ctx, repo.Org, repo.Name, ref, path); treeErr == nil {
			return &view{Redirect: pageURL(repo, "tree", ref, path)}, nil
		}
	}
	if err != nil {
		return nil, err
	}
	bidi := v.HasBidi
	v.setText(blob)
	if blob.Size >= 0 && blob.Size <= maxImage {
		v.Raw = pageURL(repo, "raw", ref, path)
		v.Download = v.Raw + "&download=1"
	}
	v.Lines = lineNumbers(v.Text)
	commit := h.toolbar(ctx, v, repo, place{viewFile, ref, path})
	markdown, plain := isMarkdown(path), r.URL.Query().Get("plain") == "1"
	if commit = cmp.Or(blob.Commit, commit); commit != "" {
		v.Permalink = pageURL(repo, "blob", commit, path)
		if plain {
			v.Permalink += "&plain=1"
		}
	}
	if isImagePath(path) && v.Raw != "" && (blob.TooLarge || imageType(path, blob.Data) != "") {
		page := pageURL(repo, "blob", ref, path)
		if !plain || v.Text == "" {
			v.HasBidi = bidi // The page doesn't show the text.
			v.Image = &crumb{Name: v.Crumbs[len(v.Crumbs)-1].Name, URL: pageURL(repo, "image", ref, path)}
			if v.Text != "" {
				v.SourceURL = page + "&plain=1"
			}
			return v, nil
		}
		v.FormattedURL = page
	}
	if markdown && !plain {
		v.formatFile(repo, ref, path)
		return v, nil
	}
	if markdown && h.formatter != nil {
		v.FormattedURL = pageURL(repo, "blob", ref, path)
	}
	if v.Text != "" {
		v.Wrap, v.WrapURL = r.URL.Query().Get("wrap") == "1", pageURL(repo, "blob", ref, path)
		if plain {
			v.WrapURL += "&plain=1"
		}
		if !v.Wrap {
			v.WrapURL += "&wrap=1"
		}
		v.Wide = strings.Count(v.Lines, "\n") > 9999
	}
	v.later(Text{Kind: textCode, Name: path, Text: v.Text}, func(out template.HTML) { v.Code = out })
	return v, nil
}

// wrapLines returns the lines of a file as elements, because a wrapped line is higher
// than its number would be in a text of its own. Code has whole elements on each line.
func wrapLines(text string, code template.HTML) template.HTML {
	src := string(code)
	if src == "" {
		src = template.HTMLEscapeString(text)
	}
	var b strings.Builder
	for line := range strings.Lines(src) {
		b.WriteString("<span>" + line + "</span>")
	}
	return template.HTML(b.String()) // #nosec G203 -- The text is escaped, and the formatter returns only safe HTML (ADR 0103).
}

// setText sets the size and the text of a file, or Message if it isn't UTF-8
// text of at most client.PreviewLimit bytes.
func (v *view) setText(blob *client.BlobPreview) {
	v.Size = size(blob.Size)
	switch {
	case blob.TooLarge:
		if blob.Size < 0 {
			v.Size = "More than " + size(client.PreviewLimit)
		}
		v.Message = "This file is too large to show."
	case bytes.IndexByte(blob.Data, 0) >= 0:
		v.Message = "This is a binary file, so its content isn't shown."
	case !utf8.Valid(blob.Data):
		v.Message = "This file isn't valid UTF-8, so its content isn't shown."
	default:
		v.Text = v.plain(string(blob.Data))
	}
}

// lineBreaks leaves LF as the only line break in a text. A browser can also
// break a line at the others, and the line numbers would then be wrong.
var lineBreaks = strings.NewReplacer(
	"\r\n", "\n",
	"\r", "\u240D",
	"\v", "\u240B",
	"\f", "\u240C",
	"\u0085", "\uFFFD",
	"\u2028", "\uFFFD",
	"\u2029", "\uFFFD",
)

// formatFile has the page's text formatted as the Markdown file with this path.
func (v *view) formatFile(repo *storageapiv1.Repository, ref, path string) {
	t := Text{Kind: textFile, Text: v.Text, Name: display(path), Repo: "/" + repo.Org + "/" + repo.Name, Ref: ref}
	v.later(t, func(out template.HTML) {
		v.Markdown, v.SourceURL = out, pageURL(repo, "blob", ref, path)+"&plain=1"
	})
}

// lineNumbers returns the numbers of text's lines, each followed by a newline.
// They are one string next to the text, because markup for each line would
// make a file of short lines many times larger.
func lineNumbers(text string) string {
	n := strings.Count(text, "\n")
	if text != "" && !strings.HasSuffix(text, "\n") {
		n++
	}
	var b strings.Builder
	b.Grow(n * (len(strconv.Itoa(n)) + 1))
	var num [20]byte
	for i := 1; i <= n; i++ {
		b.Write(append(strconv.AppendInt(num[:0], int64(i), 10), '\n'))
	}
	return b.String()
}

// rows returns the rows of a directory, subdirectories first and otherwise in
// git's order, and whether some are left out.
func rows(repo *storageapiv1.Repository, ref, path string, tree *storageapiv1.Tree) ([]entry, bool) {
	var result []entry
	remaining := 1 << 20 // Combined bytes of names and links, before HTML escaping.
	// Spend the budget in display order, so long file links cannot hide directories.
	for _, directories := range []bool{true, false} {
		for _, e := range tree.Entries {
			if (e.Type == storageapiv1.TreeEntryTypeTree) != directories {
				continue
			}
			if len(result) == maxRows {
				return result, true
			}
			sub := string(e.NameRaw)
			if path != "" {
				sub = path + "/" + sub
			}
			row := entry{Name: e.Name, raw: string(e.NameRaw)}
			switch e.Type {
			case storageapiv1.TreeEntryTypeTree:
				row.Kind = "Directory"
				row.URL = pageURL(repo, "tree", ref, sub)
			case storageapiv1.TreeEntryTypeCommit:
				row.Kind = "Submodule"
			case storageapiv1.TreeEntryTypeBlob:
				row.Kind = kind(e.Mode)
				row.Size = size(e.Size)
				row.URL = pageURL(repo, "blob", ref, sub)
			}
			remaining -= len(row.Name) + len(row.URL)
			if remaining < 0 {
				return result, true
			}
			result = append(result, row)
		}
	}
	return result, tree.Truncated
}

// kind names the type of a blob from its git mode.
func kind(mode string) string {
	switch mode {
	case "100755":
		return "Executable"
	case "120000":
		return "Symbolic link"
	}
	return "File"
}

func size(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	f, unit := float64(n)/1024, "KiB"
	for _, next := range []string{"MiB", "GiB"} {
		if f < 1024 {
			break
		}
		f, unit = f/1024, next
	}
	return fmt.Sprintf("%.1f %s", f, unit)
}

// crumbs returns the steps from the repository's root to path.
func crumbs(repo *storageapiv1.Repository, ref, path string) []crumb {
	cs := []crumb{{Name: repo.Name}}
	if path == "" {
		return cs
	}
	cs[0].URL = pageURL(repo, "tree", ref, "")
	names := strings.Split(path, "/")
	// Keep the root and nearest ancestors. Building every prefix of a
	// deep tree would take quadratic space.
	start := max(0, len(names)-16)
	if start > 0 {
		cs = append(cs, crumb{Name: "…"})
	}
	for i := start; i < len(names); i++ {
		name := names[i]
		c := crumb{Name: display(name)}
		if i < len(names)-1 {
			c.URL = pageURL(repo, "tree", ref, strings.Join(names[:i+1], "/"))
		}
		cs = append(cs, c)
	}
	return cs
}

// pageURL returns the page of the directory (route "tree"), file (route
// "blob"), history (route "commits") or refs (route "branches" or "tags") at
// path. ref and path are raw bytes.
func pageURL(repo *storageapiv1.Repository, route, ref, path string) string {
	u := url.URL{
		Path:     "/" + repo.Org + "/" + repo.Name + "/" + route + "/" + path,
		RawQuery: url.Values{"ref": {ref}}.Encode(),
	}
	return u.String()
}

// display returns a name from a URL as the Storage API shows names.
func display(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }

func (h *handler) asset(w http.ResponseWriter, r *http.Request) {
	name := path.Base(r.URL.Path)
	b, err := assets.ReadFile("assets/" + name)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", assetTypes[name])
	_, _ = w.Write(b) // #nosec G705 -- The bytes come only from the embedded asset allowlist.
}

// fail answers with the error page for err. The page shows nothing from
// storage. A repository that the visitor may not read and one that is missing
// look the same. The log has the pattern of the route in place of the URL,
// which the client chooses and which holds the code of a login callback. Every
// caller runs behind the mux, whose "GET /" matches what no other route does,
// so the pattern is never empty.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return // The browser is gone.
	}
	if status, v, ok := failAuth(err); ok {
		if status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "10")
			h.log.ErrorContext(r.Context(), "sign-in or session failed", "route", r.Pattern, "status", status, "error", err)
		} else {
			h.log.InfoContext(r.Context(), "sign-in or session refused", "route", r.Pattern, "status", status, "reason", err)
		}
		h.render(w, r, status, v)
		return
	}
	code := statusCode(err)
	status := http.StatusBadGateway
	v := &view{Template: errorPage, Title: "Storage unavailable", Message: "The storage server didn't answer as expected. Try again later."}
	switch {
	case errors.Is(err, errStalePage):
		status = http.StatusConflict
		v.Org, v.Repo = r.PathValue("org"), r.PathValue("repo")
		v.Restart = pullURL(&storageapiv1.Repository{Org: v.Org, Name: v.Repo}, r.PathValue("id"))
		v.Title, v.Message = "Pull request refreshed", "This pull request was refreshed before this page could be shown. Open the current version to see its commits and comments."
	case errors.Is(err, errNoCommit):
		status = http.StatusNotFound
		v.Org, v.Repo = r.PathValue("org"), r.PathValue("repo")
		v.Restart = pullURL(&storageapiv1.Repository{Org: v.Org, Name: v.Repo}, r.PathValue("id"))
		v.Title, v.Message = "Commit not listed", "The current version of this pull request doesn't list this commit. The pull request may have been refreshed since you opened it."
		if r.PathValue("version") != "" {
			v.Message = "This version of the pull request doesn't list this commit."
		}
	case errors.Is(err, errNoChanges):
		status = http.StatusUnprocessableEntity
		v.Org, v.Repo = r.PathValue("org"), r.PathValue("repo")
		v.Restart = pullURL(&storageapiv1.Repository{Org: v.Org, Name: v.Repo}, r.PathValue("id"))
		v.Title, v.Message = "Changes unavailable", "The recorded commits of this version can't be compared here. Use git to compare them."
	case errors.Is(err, errPulls):
		status = http.StatusServiceUnavailable
		w.Header().Set("Retry-After", "10")
		v.Title, v.Message = "Pull requests unavailable", "Pull requests can't be read right now. Try again in a few seconds."
	case errors.Is(err, errListing):
		status = http.StatusServiceUnavailable
		w.Header().Set("Retry-After", "10")
		v.Title, v.Message = "Reviewer listing unavailable", "Your write access can't be checked right now. Try again in a few seconds."
	case errors.Is(err, errListingDenied):
		status = http.StatusForbidden
		v.Title, v.Message = "Write access needed", "Listing yourself as a reviewer or withdrawing needs an account with write access to the repository. If you have both, sign out and sign in again. If you lost write access, an operator can remove any listing you have."
	case errors.Is(err, errReviewersDenied):
		status = http.StatusForbidden
		v.Title, v.Message = "Write access needed", "Seeing or finding the reviewers of a pull request needs an account with write access to the repository. If you have both, sign out and sign in again."
	case errors.Is(err, errPinnedPolicy):
		status = http.StatusUnauthorized
		v.Title, v.Message, v.Hidden = signInRequired, "This branch protection policy names SSH signing keys, so only signed-in users can see it, also in a public repository.", true
	case errors.Is(err, errHandlePrefix):
		status = http.StatusUnprocessableEntity
		v.Title, v.Message = "Search refused", "Enter the start of a handle, with at most 64 characters from a-z, 0-9, _ and -."
	case errors.Is(err, errNotFound), errors.Is(err, client.ErrName),
		code == http.StatusUnauthorized, code == http.StatusForbidden,
		code == http.StatusNotFound, code == http.StatusUnprocessableEntity:
		status = http.StatusNotFound
		v.Title, v.Message, v.Hidden = "Not found", "This page doesn't exist, or the repository isn't public.", true
		if s, _ := h.session(r); s != nil {
			v.Message = "This page doesn't exist, or you don't have access to it."
		}
	case errors.Is(err, client.ErrTooLarge):
		status = http.StatusUnprocessableEntity
		v.Title, v.Message = "Too large to show", "The content of this page is too large to show. Use git to read it."
	case code == http.StatusTooManyRequests, code == http.StatusServiceUnavailable:
		status = http.StatusServiceUnavailable
		w.Header().Set("Retry-After", "10")
		v.Title, v.Message = "Storage busy", "The storage server is busy. Try again in a few seconds."
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
		v.Message = "The storage server took too long to answer. Try again later."
	}
	if status >= http.StatusInternalServerError {
		h.log.ErrorContext(r.Context(), "page failed", "route", r.Pattern, "status", status, "error", err)
	}
	h.render(w, r, status, v)
}

// render executes the template into memory first, so a failure can still
// change the status. It sets the header's account controls from the request's
// cookie. A session that storage refuses keeps its sign-out form.
func (h *handler) render(w http.ResponseWriter, r *http.Request, status int, v *view) {
	v.Theme = theme(r)
	if r.Method != http.MethodPost {
		v.ReturnTo = returnPath(r)
		if v.Template == errorPage {
			v.ReturnTo = "/"
		}
	}
	if h.auth != nil {
		v.Login = loginURL(r)
		v.SSHLoginURL = h.auth.SSHLoginURL
		if isAccountPage(r.URL.Path) {
			v.AccountPage = r.URL.Path
		}
		v.PullsLink = h.auth.ListPulls != nil
		if s, _ := h.session(r); s != nil {
			if !v.NoForms {
				v.CSRF = h.auth.csrfToken(s)
			}
			v.ProfileLink = h.auth.LookupProfile != nil

			// A 404 of the page itself overrides what storage advertised.
			v.OrganizationsLink = h.auth.Sessions.MembershipsAdvertised() && (v.AccountPage != organizationsPath || status != http.StatusNotFound)
		} else {
			v.SignIn = true
		}
	}
	var b bytes.Buffer
	if err := templates.ExecuteTemplate(&b, v.Template, v); err != nil {
		h.log.ErrorContext(r.Context(), "render page", "template", v.Template, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = b.WriteTo(w)
}
