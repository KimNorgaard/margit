package webui_test

import (
	"fmt"
	"html"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/pkg/client"
)

var (
	tableRow  = regexp.MustCompile(`(?s)<tr(?: class="([a-z]+)")?>(.*?)</tr>`)
	tableCell = regexp.MustCompile(`(?s)<td[^>]*>(.*?)</td>`)
)

// shownRows returns the rows of a page's diff tables, as the kind and the cells
// joined with "|".
func shownRows(body string) []string {
	found := tableRow.FindAllStringSubmatch(body, -1)
	rows := make([]string, 0, len(found))
	for _, row := range found {
		text := row[1]
		for _, cell := range tableCell.FindAllStringSubmatch(row[2], -1) {
			text += "|" + html.UnescapeString(cell[1])
		}
		rows = append(rows, text)
	}
	return rows
}

// showsPatch reports whether a page shows a patch, in either form.
func showsPatch(body string) bool {
	return strings.Contains(body, `<table class="unified"`) || strings.Contains(body, `<pre class="patch"`)
}

func TestDiff(t *testing.T) {
	const head = "diff --git a/f b/f\nindex 1111111..2222222 100644\n--- a/f\n+++ b/f\n"
	for name, tt := range map[string]struct {
		patch string
		rows  []string
		split []string
		want  []string
	}{
		"kinds": {
			patch: head + "@@ -7,5 +9,4 @@ func f() {\n a\n-b\n-c\n+d\n \n-e\n+f\n",
			rows:  []string{"hunk|||@@ -7,5 +9,4 @@ func f() {", "|7|9| a", "del|8||-b", "del|9||-c", "add||10|+d", "|10|11| ", "del|11||-e", "add||12|+f"},
			split: []string{"hunk|@@ -7,5 +9,4 @@ func f() {", "|7| a|9| a", "|8|-b|10|+d", "|9|-c||", "|10| |11| ", "|11|-e|12|+f"},
			want:  []string{`<span class="plus">+2</span> <span class="minus">−3</span>`, `<a href="/acme/app/blob/f?ref=` + oid(5) + `">View file</a>`},
		},
		"lines like headers": {
			patch: head + "@@ -1,2 +1,2 @@\n--- a/x\n-@@ -1 +1 @@\n+++ b/x\n+diff --git a/x b/x\ndiff --git a/g b/g\ndeleted file mode 100644\n--- a/g\n+++ /dev/null\n@@ -1 +0,0 @@\n-g\n",
			rows:  []string{"hunk|||@@ -1,2 +1,2 @@", "del|1||--- a/x", "del|2||-@@ -1 +1 @@", "add||1|+++ b/x", "add||2|+diff --git a/x b/x", "hunk|||@@ -1 +0,0 @@", "del|1||-g"},
			split: []string{"hunk|@@ -1,2 +1,2 @@", "|1|--- a/x|1|+++ b/x", "|2|-@@ -1 +1 @@|2|+diff --git a/x b/x", "hunk|@@ -1 +0,0 @@", "|1|-g||"},
			want:  []string{"2 changed files", `<a href="#file-2"><bdi>g</bdi></a>`, `<span class="tag">Deleted</span></summary>`},
		},
		"no final newline": {
			patch: head + "@@ -1 +1 @@\n-a\n\\ No newline at end of file\n+b\n\\ No newline at end of file\n",
			rows:  []string{"hunk|||@@ -1 +1 @@", "del|1||-a", `meta|||\ No newline at end of file`, "add||1|+b", `meta|||\ No newline at end of file`},
			split: []string{"hunk|@@ -1 +1 @@", "|1|-a\n\\ No newline at end of file|1|+b\n\\ No newline at end of file"},
		},
		"names": {
			patch: "diff --git a/i m.png b/i m.png\nnew file mode 100644\nindex 0000000..2222222\nBinary files /dev/null and b/i m.png differ\n" +
				"diff --git \"a/d/bl\\303\\245\" b/d/e/new\nsimilarity index 100%\nrename from \"d/bl\\303\\245\"\nrename to d/e/new\n" +
				"diff --git a/a b b/a b\nindex 1111111..2222222 100644\n--- a/a b\t\n+++ b/a b\t\n@@ -1 +1 @@\n-a\n+b\n" +
				"diff --git a/sub b/sub\nindex 1111111..2222222 160000\n--- a/sub\n+++ b/sub\n@@ -1 +1 @@\n-Subproject commit 1\n+Subproject commit 2\n",
			rows:  []string{"hunk|||@@ -1 +1 @@", "del|1||-a", "add||1|+b", "hunk|||@@ -1 +1 @@", "del|1||-Subproject commit 1", "add||1|+Subproject commit 2"},
			split: []string{"hunk|@@ -1 +1 @@", "|1|-a|1|+b", "hunk|@@ -1 +1 @@", "|1|-Subproject commit 1|1|+Subproject commit 2"},
			want: []string{
				"<bdi>d/blå</bdi> → <bdi>d/e/new</bdi>", "similarity index 100%", "Binary files /dev/null and b/i m.png differ",
				`<a href="/acme/app/blob/i%20m.png?ref=`, `<a href="/acme/app/blob/a%20b?ref=`, `<summary><bdi>d/e</bdi></summary>`,
				"<bdi>sub</bdi></span> <span class=\"plus\">+1</span> <span class=\"minus\">−1</span></summary>",
			},
		},
		"renamed to a submodule's mode": {
			patch: "diff --git a/x b/a 160000\nsimilarity index 100%\nrename from x\nrename to a 160000\n",
			want:  []string{`<a href="/acme/app/blob/a%20160000?ref=` + oid(5) + `">View file</a>`},
		},
		"separators": {
			patch: head + "@@ -1,2 +1,2 @@\n-a\u2028\n-b\r\n+a\u2029\n+b\n",
			rows:  []string{"hunk|||@@ -1,2 +1,2 @@", "del|1||-a�", "del|2||-b\u240D", "add||1|+a�", "add||2|+b"},
			split: []string{"hunk|@@ -1,2 +1,2 @@", "|1|-a�|1|+a�", "|2|-b\u240D|2|+b"},
			want:  []string{"Different separators can look identical."},
		},
		"hostile text": {
			patch: head + "@@ -0,0 +1 @@\n+</td><script>a\u202eb</script>{{.Org}} &amp;\n",
			rows:  []string{"hunk|||@@ -0,0 +1 @@", "add||1|+</td><script>a\uFFFDb</script>{{.Org}} &amp;"},
			split: []string{"hunk|@@ -0,0 +1 @@", "|||1|+</td><script>a\uFFFDb</script>{{.Org}} &amp;"},
			want:  []string{"bidirectional control characters"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStorage()
			s.patches[oid(1)+" "+oid(5)] = tt.patch
			h := start(t, s)
			for query, rows := range map[string][]string{"": tt.rows, "?diff=split": tt.split} {
				w, body := get(t, h, "/acme/app/commit/"+oid(5)+query)
				if w.Code != http.StatusOK || strings.Contains(body, "<script") || strings.Contains(body, "\u202e") {
					t.Errorf("%q: status %d:\n%s", query, w.Code, body)
				}
				if got := shownRows(body); !slices.Equal(got, rows) {
					t.Errorf("%q: rows\n%q, want\n%q", query, got, rows)
				}
				contains(t, body, tt.want...)
			}
		})
	}
}

// TestDiffTree checks the nesting of the file tree. A directory that holds only
// another one shares its row.
func TestDiffTree(t *testing.T) {
	var patch strings.Builder
	for _, name := range []string{"a-b/x", "a/b/c/1", "a/b/c/2", "docs/adr/1", "docs/spec/deep/1", "docs/ui", "docs2/x", "top"} {
		fmt.Fprintf(&patch, "diff --git a/%[1]s b/%[1]s\nold mode 100644\nnew mode 100755\n", name)
	}
	_, body := getDiff(t, newStorage(), patch.String())
	_, tree, _ := strings.Cut(body, `<nav class="tree"`)
	tree, _, _ = strings.Cut(tree, "</nav>")
	var got strings.Builder
	for _, m := range regexp.MustCompile(`<(/?ul)>|<summary>(?:<bdi>)?([^<]*)|#file-(\d+)"><bdi>([^<]*)`).FindAllStringSubmatch(tree, -1) {
		switch {
		case m[1] == "ul":
			got.WriteString("{")
		case m[1] == "/ul":
			got.WriteString("}")
		case m[2] != "":
			got.WriteString(" " + m[2])
		default:
			got.WriteString(" " + m[4] + "=" + m[3])
		}
	}
	const want = " Files{ a-b{ x=1} a/b/c{ 1=2 2=3} docs{ adr{ 1=4} spec/deep{ 1=5} ui=6} docs2{ x=7} top=8}"
	if got.String() != want {
		t.Errorf("tree\n%s, want\n%s", got.String(), want)
	}
}

func TestDiffOptions(t *testing.T) {
	const page = "/acme/app/commit/0000000000000000000000000000000000000005"
	s := newStorage()
	s.patches[oid(1)+" "+oid(5)] = smallPatch
	h := start(t, s)
	for query, want := range map[string][]string{
		"":                   {"Split " + page + "?diff=split", "Wrap lines " + page + "?wrap=1"},
		"?wrap=1&x=y":        {"Split " + page + "?diff=split&wrap=1", "Don't wrap lines " + page},
		"?diff=split&wrap=1": {"Unified " + page + "?wrap=1"},
	} {
		_, body := get(t, h, page+query)
		for _, link := range want {
			i := strings.LastIndexByte(link, ' ')
			if got := href(t, body, link[:i]); got != link[i+1:] {
				t.Errorf("%q: %s links to %q, want %q", query, link[:i], got, link[i+1:])
			}
		}
	}

	// The page of one file of a pull request keeps the file.
	_, pod, b := changesPod(t, newChangeStore())
	_, body := b.get(t, pod, changesPath+"?path=a%26b")
	if got := href(t, body, "Split"); got != changesPath+"?diff=split&path=a%26b" {
		t.Errorf("link %q loses the file", got)
	}
}

func TestDiffClosed(t *testing.T) {
	file := func(name string, lines int) string {
		return fmt.Sprintf("diff --git a/%[1]s b/%[1]s\n--- a/%[1]s\n+++ b/%[1]s\n@@ -0,0 +1,%[2]d @@\n%[3]s", name, lines, strings.Repeat("+\n", lines))
	}
	for patch, want := range map[string]int{
		file("a", 500) + file("b", 1):      2,
		file("a", 501) + file("go.sum", 1): 0,
		file("go.sum", 1):                  1,
	} {
		_, body := getDiff(t, newStorage(), patch)
		if got := strings.Count(body, `" open><summary>`); got != want {
			t.Errorf("%.20q: %d open files, want %d", patch, got, want)
		}
	}
}

// TestDiffSize covers both sides of the limits, and bounds the page of the
// patches that grow the most within them.
func TestDiffSize(t *testing.T) {
	const head = "diff --git a/f b/f\n--- a/f\n+++ b/f\n@@ -1,99999 +1,99999 @@\n"
	const notice = "too many lines or files"
	lines := func(unit string, n int) string { return head + strings.Repeat(unit, n) }
	files := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "diff --git a/%[1]d b/%[1]d\nold mode 100644\nnew mode 100755\n", i)
		}
		return b.String()
	}
	for name, tt := range map[string]struct {
		patch string
		large bool
	}{
		"most lines":       {lines("-\n+\n", 9998), false},
		"too many lines":   {lines("-\n+\n", 9999), true},
		"most files":       {files(1000), false},
		"too many files":   {files(1001), true},
		"escaped at limit": {lines("+"+strings.Repeat("+", 50)+"\n", 19996), false},
	} {
		s := newStorage()
		s.patches[oid(1)+" "+oid(5)] = tt.patch
		h := start(t, s)
		for _, query := range []string{"", "?diff=split"} {
			w, body := get(t, h, "/acme/app/commit/"+oid(5)+query)
			if w.Code != http.StatusOK || strings.Contains(body, notice) != tt.large || strings.Contains(body, `<details class="file"`) == tt.large {
				t.Errorf("%s %q: status %d, want large: %v", name, query, w.Code, tt.large)
			}
			if len(body) > 8*client.PreviewLimit {
				t.Errorf("%s %q: %d bytes of HTML", name, query, len(body))
			}
		}
	}
}

func TestOldDiffPage(t *testing.T) {
	s := newStorage()
	w, _ := get(t, start(t, s), "/acme/app/commit/"+oid(5)+"/diff")
	if got := w.Header().Get("Location"); w.Code != http.StatusSeeOther || got != "/acme/app/commit/"+oid(5) || len(s.requests) != 0 {
		t.Errorf("status %d, Location %q, %d storage requests", w.Code, got, len(s.requests))
	}
}
