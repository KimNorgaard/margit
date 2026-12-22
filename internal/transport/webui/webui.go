// Package webui serves the forge's read-only repository browser. It reads
// everything through the Storage API, and escapes all repository text.
// See docs/adr/0074-web-ui-architecture.md.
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
	"regexp"
	"strconv"
	"strings"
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

	// maxRows bounds the size of a directory page. A row can take many
	// kilobytes, because its link repeats the escaped path.
	maxRows = 1000

	csp = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; " +
		"connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
)

//go:embed templates.html
var templateText string

var templates = template.Must(template.New("webui").Parse(templateText))

//go:embed assets/style.css assets/margit-wordmark-navy.svg assets/margit-wordmark-light.svg
var assets embed.FS

// assetTypes has the content type of each file the handler serves.
var assetTypes = map[string]string{
	"style.css":                 "text/css; charset=utf-8",
	"margit-wordmark-navy.svg":  "image/svg+xml",
	"margit-wordmark-light.svg": "image/svg+xml",
}

// orgName is the organization name rule of Spec 6 section 2. Checking it here
// keeps requests such as /favicon.ico away from storage.
var orgName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$`)

var errNotFound = errors.New("webui: not found")

type handler struct {
	client *client.Client
	log    *slog.Logger
	pages  chan struct{}
}

// view is the data of one page. Template names the template that shows it.
type view struct {
	Template string
	Title    string
	Org      string
	Repo     string

	// Message says what went wrong, on the home and error pages, and why a
	// file page has no text.
	Message string

	// Query is the organization name the home page's form shows.
	Query string

	Repos []storageapiv1.Repository

	Ref       string
	Crumbs    []crumb
	Entries   []entry
	Unborn    bool
	Truncated bool

	// Size, Text and Lines are a file's size, its text and its line numbers,
	// one per line.
	Size    string
	Text    string
	Lines   string
	HasBidi bool
}

// crumb is one step of a path. The last one has no URL.
type crumb struct{ Name, URL string }

// entry is one row of a directory. A submodule has no URL.
type entry struct{ Name, Kind, URL, Size string }

// New returns the browser's handler. c must be anonymous, because every
// visitor sees what it can read.
func New(c *client.Client, log *slog.Logger) http.Handler {
	h := &handler{client: c, log: log, pages: make(chan struct{}, 16)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.home)
	mux.HandleFunc("GET /{org}", h.page(h.repos))
	mux.HandleFunc("GET /{org}/{repo}", h.page(h.tree))
	mux.HandleFunc("GET /{org}/{repo}/tree/{path...}", h.page(h.tree))
	mux.HandleFunc("GET /{org}/{repo}/blob/{path...}", h.page(h.file))
	mux.HandleFunc("GET /-/assets/{file}", h.asset)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) { h.fail(w, r, errNotFound) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Set before routing, so the mux's own redirects and errors have them.
		hd := w.Header()
		hd.Set("Content-Security-Policy", csp)
		hd.Set("Cache-Control", "no-store")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		if len(r.RequestURI) > 8192 {
			http.Error(w, "URL too long", http.StatusRequestURITooLong)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// page adapts fn, which builds the page of an organization or a repository.
func (h *handler) page(fn func(context.Context, *http.Request) (*view, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !orgName.MatchString(r.PathValue("org")) || r.PathValue("org") == "api" {
			h.fail(w, r, errNotFound)
			return
		}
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
		v, err := fn(ctx, r)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		h.render(w, r, http.StatusOK, v)
	}
}

// home shows the form for an organization name, and sends a submitted name to
// its page.
func (h *handler) home(w http.ResponseWriter, r *http.Request) {
	v := &view{Template: "home", Title: "Browse repositories", Query: strings.TrimSpace(r.URL.Query().Get("org"))}
	switch {
	case v.Query == "":
		h.render(w, r, http.StatusOK, v)
	case !orgName.MatchString(v.Query) || v.Query == "api":
		v.Message = "Use 1 to 39 lowercase letters, digits and hyphens. The name can't start or end with a hyphen. The name api is reserved."
		h.render(w, r, http.StatusBadRequest, v)
	default:
		w.Header().Set("Location", "/"+v.Query)
		w.WriteHeader(http.StatusSeeOther)
	}
}

func (h *handler) repos(ctx context.Context, r *http.Request) (*view, error) {
	org := r.PathValue("org")
	// Each additional page can require another scan of the organization.
	repos, more, err := h.client.ListReposLimited(ctx, org, 10)
	if err != nil {
		return nil, err
	}
	return &view{Template: "org", Title: org, Org: org, Repos: repos, Truncated: more}, nil
}

// open reads the repository of a directory or file page. It returns it with
// the full ref and a view that lacks only the template and the content.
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
		Ref:    display(strings.TrimPrefix(ref, "refs/heads/")),
		Crumbs: crumbs(repo, ref, path),
	}
	if path != "" {
		v.Title = display(path) + " · " + v.Title
	}
	return repo, ref, v, nil
}

// tree shows a directory. Without a path and a ref, it is the repository's
// overview.
func (h *handler) tree(ctx context.Context, r *http.Request) (*view, error) {
	repo, ref, v, err := h.open(ctx, r)
	if err != nil {
		return nil, err
	}
	v.Template = "repo"
	path := r.PathValue("path")
	tree, err := h.client.GetTree(ctx, repo.Org, repo.Name, ref, path)
	var e *client.Error
	if path == "" && r.URL.Query().Get("ref") == "" && errors.As(err, &e) && e.StatusCode == http.StatusNotFound {
		v.Unborn = true
		return v, nil
	}
	if err != nil {
		return nil, err
	}
	v.Entries, v.Truncated = rows(repo, ref, path, tree)
	return v, nil
}

// file shows a file's text, or only its size when it isn't UTF-8 text of at
// most client.PreviewLimit bytes.
func (h *handler) file(ctx context.Context, r *http.Request) (*view, error) {
	repo, ref, v, err := h.open(ctx, r)
	if err != nil {
		return nil, err
	}
	v.Template = "file"
	blob, err := h.client.GetBlobPreview(ctx, repo.Org, repo.Name, ref, r.PathValue("path"))
	if err != nil {
		return nil, err
	}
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
		v.Text = lineBreaks.Replace(string(blob.Data))
		// Direction controls can make source appear in a different order.
		v.Text = strings.Map(func(r rune) rune {
			if r >= utf8.RuneSelf && unicode.Is(unicode.Bidi_Control, r) {
				v.HasBidi = true
				return unicode.ReplacementChar
			}
			return r
		}, v.Text)
		v.Lines = lineNumbers(v.Text)
	}
	return v, nil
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
			row := entry{Name: e.Name}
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

// pageURL returns the page of the directory (route "tree") or file (route
// "blob") at path, which is raw bytes.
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
	name := r.PathValue("file")
	ctype, ok := assetTypes[name]
	if !ok {
		h.fail(w, r, errNotFound)
		return
	}
	b, err := assets.ReadFile("assets/" + name)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", ctype)
	_, _ = w.Write(b) //nolint:gosec // G705: bytes come only from the embedded asset allowlist.
}

// fail answers with the error page for err. The page shows nothing from
// storage. A repository that is private and one that is missing look the same
// there to an anonymous client, and here too.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return // The browser is gone.
	}
	code := 0
	var e *client.Error
	if errors.As(err, &e) {
		code = e.StatusCode
	}
	status := http.StatusBadGateway
	v := &view{Template: "error", Title: "Storage unavailable", Message: "The storage server didn't answer as expected. Try again later."}
	switch {
	case errors.Is(err, errNotFound), errors.Is(err, client.ErrName),
		code == http.StatusUnauthorized, code == http.StatusForbidden,
		code == http.StatusNotFound, code == http.StatusUnprocessableEntity:
		status = http.StatusNotFound
		v.Title, v.Message = "Not found", "This page doesn't exist, or the repository isn't public."
	case code == http.StatusTooManyRequests, code == http.StatusServiceUnavailable:
		status = http.StatusServiceUnavailable
		w.Header().Set("Retry-After", "10")
		v.Title, v.Message = "Storage busy", "The storage server is busy. Try again in a few seconds."
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
		v.Message = "The storage server took too long to answer. Try again later."
	}
	if status != http.StatusNotFound {
		h.log.ErrorContext(r.Context(), "page failed", "path", r.URL.Path, "status", status, "error", err)
	}
	h.render(w, r, status, v)
}

// render executes the template into memory first, so a failure can still
// change the status.
func (h *handler) render(w http.ResponseWriter, r *http.Request, status int, v *view) {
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
