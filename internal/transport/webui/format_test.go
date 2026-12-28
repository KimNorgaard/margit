package webui_test

import (
	"context"
	"html"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

// fakeFormatter marks each line of the texts, and records them.
type fakeFormatter struct {
	texts  []webui.Text
	routes []string
	fail   bool
}

func (f *fakeFormatter) format(_ context.Context, route string, texts []webui.Text) []webui.Formatted {
	f.texts, f.routes = append(f.texts, texts...), append(f.routes, route)
	out := make([]webui.Formatted, len(texts))
	for i, t := range texts {
		if f.fail {
			out[i].Failed = true
			continue
		}
		lines := strings.Split(strings.TrimSuffix(t.Text, "\n"), "\n")
		for j, line := range lines {
			lines[j] = "<i>" + html.EscapeString(line) + "</i>"
		}
		out[i].HTML = strings.Join(lines, "\n")
	}
	return out
}

func startFormatted(t *testing.T, s *storage) (http.Handler, *fakeFormatter) {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	f := &fakeFormatter{}
	return webui.New(client.New(srv.URL, nil, srv.Client()), nil, f.format, "", slog.New(slog.DiscardHandler)), f
}

const notFormatted = "Some text on this page isn't formatted"

func TestFormatFiles(t *testing.T) {
	s := newStorage()
	const ref = "?ref=refs%2Fheads%2Fmain"
	s.blobs["acme/app "+mainRef+" README.md"] = "# <b>\u202e\n"
	s.blobs["acme/app "+mainRef+" docs/A.Markdown"] = "a"
	s.blobs["acme/app "+mainRef+" src/x.go"] = "a <\nb\n"
	h, f := startFormatted(t, s)
	const path = "/acme/app/blob/README.md"
	for _, tt := range []struct {
		target, want string
		text         webui.Text
	}{
		{"/acme/app", `<section class="md" dir="auto"><i># &lt;b&gt;�</i></section>`, webui.Text{Kind: "file", Name: "README.md", Text: "# <b>�\n", Repo: "/acme/app", Ref: mainRef}},
		{path + ref, `<section class="md" dir="auto"><i># &lt;b&gt;�</i></section>`, webui.Text{Kind: "file", Name: "README.md", Text: "# <b>�\n", Repo: "/acme/app", Ref: mainRef}},
		{path + ref, `<a href="` + path + ref + `&amp;plain=1">Source</a>`, webui.Text{Kind: "file", Name: "README.md", Text: "# <b>�\n", Repo: "/acme/app", Ref: mainRef}},
		{path + ref + "&plain=1", `<code><i># &lt;b&gt;�</i></code>`, webui.Text{Kind: "code", Name: "README.md", Text: "# <b>�\n"}},
		{path + ref + "&plain=1", `<a href="` + path + ref + `">Formatted</a>`, webui.Text{Kind: "code", Name: "README.md", Text: "# <b>�\n"}},
		{"/acme/app/blob/docs/A.Markdown" + ref, `<section class="md"`, webui.Text{Kind: "file", Name: "docs/A.Markdown", Text: "a", Repo: "/acme/app", Ref: mainRef}},
		{"/acme/app/blob/src/x.go" + ref, "<code><i>a &lt;</i>\n<i>b</i></code>", webui.Text{Kind: "code", Name: "src/x.go", Text: "a <\nb\n"}},
	} {
		f.texts, f.routes = nil, nil
		w, body := get(t, h, tt.target)
		if w.Code != http.StatusOK || len(f.texts) != 1 || f.texts[0] != tt.text {
			t.Errorf("%s: status %d, texts %+v, want %+v", tt.target, w.Code, f.texts, tt.text)
		}
		if strings.Contains(strings.Join(f.routes, " "), "README") {
			t.Errorf("%s: the route %q names the file", tt.target, f.routes)
		}
		contains(t, body, tt.want)
		if strings.Contains(body, notFormatted) {
			t.Errorf("%s: a notice about failure:\n%s", tt.target, body)
		}
	}

	f.fail = true
	for target, want := range map[string]string{
		"/acme/app": "<pre><code># &lt;b&gt;�", path + ref: `aria-label="File content"><code># &lt;b&gt;�`,
		"/acme/app/blob/src/x.go" + ref: "<code>a &lt;\nb\n</code>",
	} {
		_, body := get(t, h, target)
		contains(t, body, want, notFormatted)
		if strings.Contains(body, `class="md"`) || strings.Contains(body, "plain=1") {
			t.Errorf("%s: parts of a formatted page:\n%s", target, body)
		}
	}
}

// A link in a Markdown file can lead to a directory, but its target can also be
// missing.
func TestFileRedirectsToDirectory(t *testing.T) {
	h := start(t, newStorage())
	const ref = "?ref=refs%2Fheads%2Fmain"
	w, _ := get(t, h, "/acme/app/blob/src/deep"+ref)
	if got := w.Header().Get("Location"); w.Code != http.StatusFound || got != "/acme/app/tree/src/deep"+ref {
		t.Errorf("directory: status %d to %q", w.Code, got)
	}
	for _, path := range []string{"missing", "vendored"} {
		if w, _ := get(t, h, "/acme/app/blob/"+path+ref); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, w.Code)
		}
	}
}

func TestFormatDiff(t *testing.T) {
	s := newStorage()
	s.patches[oid(1)+" "+oid(5)] = "diff --git a/yarn.lock b/yarn.lock\nindex 1..2 100644\n--- a/yarn.lock\n+++ b/yarn.lock\n@@ -1 +1 @@\n-l\n+m\n" +
		"diff --git a/f.go b/f.go\nindex 1..2 100644\n--- a/f.go\n+++ b/f.go\n@@ -1,3 +1,3 @@\n a\n-<b\n+c\n \n@@ -9 +9,2 @@\n d\n+e\n\\ No newline at end of file\n"
	h, f := startFormatted(t, s)
	_, body := get(t, h, "/acme/app/commit/"+oid(5))
	var got []string
	for _, x := range f.texts {
		got = append(got, x.Kind+" "+x.Name+" "+x.Text)
	}
	want := []string{"code f.go a\nc\n\n", "code f.go a\n<b\n\n", "code f.go d\ne\n", "code yarn.lock m\n", "code yarn.lock l\n"}
	if !slices.Equal(got, want) {
		t.Errorf("texts\n%q, want\n%q", got, want)
	}
	rows := []string{
		"hunk|||@@ -1 +1 @@", "del|1||-<i>l</i>", "add||1|+<i>m</i>", "hunk|||@@ -1,3 +1,3 @@", "|1|1| <i>a</i>", "del|2||-<i><b</i>", "add||2|+<i>c</i>", "|3|3| <i></i>",
		"hunk|||@@ -9 +9,2 @@", "|9|9| <i>d</i>", "add||10|+<i>e</i>", `meta|||\ No newline at end of file`,
	}
	if got := shownRows(body); !slices.Equal(got, rows) {
		t.Errorf("rows\n%q, want\n%q", got, rows)
	}
	contains(t, body, "-<i>&lt;b</i>")

	split := []string{
		"hunk|@@ -1 +1 @@", "|1|-<i>l</i>|1|+<i>m</i>", "hunk|@@ -1,3 +1,3 @@", "|1| <i>a</i>|1| <i>a</i>", "|2|-<i><b</i>|2|+<i>c</i>", "|3| <i></i>|3| <i></i>",
		"hunk|@@ -9 +9,2 @@", "|9| <i>d</i>|9| <i>d</i>", "|||10|+<i>e</i>\n\\ No newline at end of file",
	}
	if _, body = get(t, h, "/acme/app/commit/"+oid(5)+"?diff=split"); !slices.Equal(shownRows(body), split) {
		t.Errorf("split rows\n%q, want\n%q", shownRows(body), split)
	}
}

func TestFormatPull(t *testing.T) {
	e, s := newAuthEnv(t), newPullStore()
	f := &fakeFormatter{}
	e.formatter = f.format
	pod, b := e.pullPod(s), browser{}
	e.signIn(t, b)
	s.details.Description = "*De*"
	_, body := b.get(t, pod, "/acme/secret/pulls/"+pullID)
	want := []webui.Text{{Kind: "comment", Text: "*De*"}, {Kind: "comment", Text: "Why?\nReally."}}
	if !slices.Equal(f.texts, want) {
		t.Errorf("texts %+v, want %+v", f.texts, want)
	}
	contains(t, body, `<section class="md" dir="auto"><i>*De*</i></section>`, `<section class="md" dir="auto"><i>Why?</i>`)
	f.fail = true
	_, body = b.get(t, pod, "/acme/secret/pulls/"+pullID)
	contains(t, body, `<div class="message" dir="auto">*De*</div>`, `<div class="message" dir="auto">Why?`, notFormatted)
}

var (
	cssComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	cssRule    = regexp.MustCompile(`([^{};]+)\{`)

	// Formatted text is never inside an element with one of these classes.
	outside = regexp.MustCompile(`^\.(tabs|repos|files|commits|patch|choice|tree|select|code|unified|split|menu|popover|links|latest|clone|goto|theme)(\[[^]]*\])?[ >]`)

	// anyOf matches :is and :where with their selectors.
	anyOf  = regexp.MustCompile(`:(?:is|where)\(((?:[^()]|\([^()]*\))*)\)`)
	pseudo = regexp.MustCompile(`::?[a-z-]+(\((?:[^()]|\([^()]*\))*\))?`)
	class  = regexp.MustCompile(`\.([\w-]+)`)
	name   = regexp.MustCompile(`^[a-z][a-z0-9]*`)
)

// harmless are the selectors that the test can't clear by itself. They match
// everything on purpose, or only elements that aren't inside formatted text.
var harmless = []string{
	":root", ":root[data-theme=light]", ":root[data-theme=dark]", "*", ":focus-visible", "[aria-current]", ".k", ".s", ".m", ".f", ".c",
	"h1:has(~.goto)", ".bar+h2", "main>p", ".message+dl", ".files+:is(p,pre)",
	".readme>h2", ".readme>:is(p,pre)", ".readme>pre",
	".comments>li", ".comments>li:target", ".comments>li>p", ".comments>li>details",
	".file>summary", ".file[open]>summary", ".file>summary>a", ".file>p", ".file table", ".file td",
	".review>section", ".review>section>h2",
}

// Text in a page can use every element that the filter allows, so no rule for
// margit's own elements may match there. A selector that the test doesn't
// understand fails.
func TestStyleKeepsOutOfFormattedText(t *testing.T) {
	css, err := os.ReadFile("assets/style.css")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, rule := range cssRule.FindAllStringSubmatch(cssComment.ReplaceAllString(string(css), ""), -1) {
		if strings.Contains(rule[1], "@") {
			continue
		}
		for _, sel := range splitSelectors(strings.Join(strings.Fields(rule[1]), " ")) {
			checked++
			if staysOutside(sel) || slices.Contains(harmless, sel) {
				continue
			}
			t.Errorf("%q can match in formatted text", sel)
		}
	}
	if checked < 100 {
		t.Errorf("only %d selectors found", checked)
	}
	for _, sel := range []string{
		"p", "#comments li", ".comments *", ".comments :first-child", ".comments li:not(.x)", ".comments :is(.x,li)",
		".comments [open]", ".comments :checked", "[aria-label] p", ".review>section>ol>li>section>p", ".comments li::before", ".files+p",
	} {
		if staysOutside(sel) {
			t.Errorf("%q isn't found", sel)
		}
	}
}

// staysOutside reports whether sel is for formatted text, or matches nothing in
// it.
func staysOutside(sel string) bool {
	if strings.HasPrefix(sel, ".md") || strings.Contains(sel, ":where(:not(.md *))") || outside.MatchString(sel) {
		return true
	}
	return neverAllowed(sel[lastCombinator(sel)+1:])
}

// neverAllowed reports whether the filter lets through no element that matches
// the selector sel, which has no combinator.
func neverAllowed(sel string) bool {
	for _, m := range anyOf.FindAllStringSubmatch(sel, -1) {
		if !slices.ContainsFunc(splitSelectors(m[1]), func(s string) bool { return !neverAllowed(s) }) {
			return true
		}
	}
	sel = pseudo.ReplaceAllString(sel, "")
	for _, m := range class.FindAllStringSubmatch(sel, -1) {
		if !slices.Contains([]string{"k", "c", "s", "m", "f"}, m[1]) {
			return true
		}
	}
	allowed := strings.Fields("a b blockquote br caption code dd del details div dl dt em h1 h2 h3 h4 h5 h6 hr i input ins kbd li ol p pre s section span strong sub summary sup table tbody td tfoot th thead tr ul")
	element := name.FindString(sel)
	return element != "" && !slices.Contains(allowed, element)
}

// splitSelectors splits a list at the commas outside parentheses.
func splitSelectors(list string) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range list {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out, start = append(out, strings.TrimSpace(list[start:i])), i+1
			}
		}
	}
	return append(out, strings.TrimSpace(list[start:]))
}

// lastCombinator returns the index of the last combinator outside parentheses,
// or -1.
func lastCombinator(sel string) int {
	depth, last := 0, -1
	for i, r := range sel {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ' ', '>', '+', '~':
			if depth == 0 {
				last = i
			}
		}
	}
	return last
}
