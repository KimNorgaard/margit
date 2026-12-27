package markup

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/chroma/v3"
	"github.com/alecthomas/chroma/v3/lexers"
	"golang.org/x/net/html"
)

// The Renderer's children are this binary.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "render" {
		if err := Child(os.Stdin, os.Stdout); err != nil {
			panic(err)
		}
		return
	}
	m.Run()
}

func file(text string) Text {
	return Text{Kind: File, Text: text, Name: "docs/guide/README.md", Repo: "/acme/app", Ref: "refs/heads/a&b"}
}

func TestRenderFile(t *testing.T) {
	const ref = "?ref=refs%2Fheads%2Fa%26b"
	img := func(path, attributes string) string {
		return `<img src="/acme/app/image/` + path + ref + `" ` + attributes + `loading="lazy">`
	}
	for name, c := range map[string]struct{ in, want string }{
		"heading":        {"# Hello, *World* 2.0_x\n\n## Caf\u00e9 au lait\n\n## Caf\u00e9 au lait", `<h1 id="md-hello-world-20_x">Hello, <em>World</em> 2.0_x</h1>` + "\n" + `<h2 id="md-café-au-lait">Café au lait</h2>` + "\n" + `<h2 id="md-café-au-lait-1">Café au lait</h2>`},
		"taken heading":  {"# a\n# a\n# a-1\n# a", `<h1 id="md-a">a</h1>` + "\n" + `<h1 id="md-a-1">a</h1>` + "\n" + `<h1 id="md-a-1-1">a-1</h1>` + "\n" + `<h1 id="md-a-2">a</h1>`},
		"own id":         {`<h2 id="menu" class="tag" onclick="x()">M</h2>`, `<h2 id="md-menu">M</h2>`},
		"fragment":       {"[a](#caf\u00e9)", `<p><a href="#md-caf%C3%A9">a</a></p>`},
		"empty fragment": {"[a](#)", "<p>a</p>"},
		"other file":     {"[a](../b%20c.md?x=1#top)", `<p><a href="/acme/app/blob/docs/b%20c.md` + ref + `#md-top">a</a></p>`},
		"from the root":  {"[a](/src/x.go#L1)", `<p><a href="/acme/app/blob/src/x.go` + ref + `#L1">a</a></p>`},
		"root":           {"[a](../..)", `<p><a href="/acme/app/tree/` + ref + `">a</a></p>`},
		"above the root": {"[a](../../../x)", "<p>a</p>"},
		"other host":     {"[a](//evil.example/x)", "<p>a</p>"},
		"no host":        {"[a](https:///x) [b](http:x)", "<p>a b</p>"},
		"script":         {"[a](javascript:alert(1)) <a href='&#106;ava&#10;script:x'>b</a> <a href=' JaVaScRiPt:x'>c</a> [d](data:text/html,x)", "<p>a b c d</p>"},
		"absolute":       {"https://a.example/?q=1&r=2 <mailto:a@b.example>", `<p><a href="https://a.example/?q=1&amp;r=2" rel="nofollow noreferrer">https://a.example/?q=1&amp;r=2</a> <a href="mailto:a@b.example" rel="nofollow noreferrer">mailto:a@b.example</a></p>`},
		"two targets":    {`<a href="https://a.example" href="javascript:x">a</a>`, `<p><a href="https://a.example" rel="nofollow noreferrer">a</a></p>`},
		"image":          {`![Logo](logo.png "T") ![](https://a.example/x.png) [![Build](b.svg)](https://ci.example) ![x](/n.txt) ![y](../../../z.png)`, `<p>` + img("docs/guide/logo.png", `alt="Logo" title="T" `) + ` <a href="https://a.example/x.png" rel="nofollow noreferrer">image</a> <a href="https://ci.example" rel="nofollow noreferrer">` + img("docs/guide/b.svg", `alt="Build" `) + `</a> <a href="/acme/app/blob/n.txt` + ref + `">x</a> y</p>`},
		"image size":     {`<h1 align="Center"><img src="/A.PNG" width="0200" height="5000" onerror="x()" srcset="b.png" style="x"></h1>`, `<h1 align="center">` + img("A.PNG", `alt="" width="200" `) + `</h1>`},
		"picture":        {`<picture><!-- c --> <source media="(prefers-color-scheme:dark)" srcset="/d.svg"><source srcset="/e.svg"><source media="(prefers-color-scheme: light)" srcset="/f.svg 2x"><source media="(prefers-color-scheme: light)" srcset="https://a.example/g.svg"><img src="/l.svg" alt="L"></picture>`, `<p><picture><source srcset="/acme/app/image/d.svg` + ref + `" media="(prefers-color-scheme: dark)">` + img("l.svg", `alt="L" `) + `</picture></p>`},
		"other picture":  {`<picture><source media="(prefers-color-scheme: dark)" srcset="/d.svg"><img src="https://a.example/l.svg" alt="L"></picture>`, `<p><a href="https://a.example/l.svg" rel="nofollow noreferrer">L</a></p>`},
		"open picture":   {"<picture>\n<img src=\"/l.svg\">\n\ntext", img("l.svg", `alt="" `) + "\n<p>text</p>"},
		"table":          {"|a|b|\n|:-:|-|\n|1|2|", "<table>\n<thead>\n<tr>\n<th align=\"center\">a</th>\n<th>b</th>\n</tr>\n</thead>\n<tbody>\n<tr>\n<td align=\"center\">1</td>\n<td>2</td>\n</tr>\n</tbody>\n</table>"},
		"tasks":          {"- [x] done\n- [ ] ~~open~~", "<ul>\n<li><input type=\"checkbox\" disabled=\"\" checked=\"\"> done</li>\n<li><input type=\"checkbox\" disabled=\"\"> <del>open</del></li>\n</ul>"},
		"form":           {`<form action="/x"><input name="csrf"><button>Go</button><textarea>x</textarea></form>`, "Go"},
		"details":        {"<details open><summary>S</summary>\n\ntext\n</details>", "<details open=\"\"><summary>S</summary>\n<p>text</p>\n</details>"},
		"hidden":         {"a<script>alert(1)</script><style>*{}</style><!-- c --><iframe src=x></iframe>b", "<p>ab</p>"},
		"unknown tag":    {"<section class=md><main>x</main></section>", "x"},
		"bidi":           {"a\u202eb&#x202e;c", "<p>a\ufffdb\ufffdc</p>"},
		"list start":     {"3. a", "<ol start=\"3\">\n<li>a</li>\n</ol>"},
		"code":           {"```go\nif x { // é\n}\n```", "<pre>\n<code><span class=\"k\">if</span> x { <span class=\"c\">// é</span>\n}\n</code></pre>"},
		"same code":      {"```text\nif\n```\n```go\nif\n```", "<pre>\n<code>if\n</code></pre>\n<pre>\n<code>if\n</code></pre>"},
		"mermaid":        {"```mermaid\ngraph TD\n```", "<pre>\n<code>graph TD\n</code></pre>"},
		"own class":      {`<pre><code class="k md"><span class="k">x</span></code></pre>`, "<pre>\n<code>x</code></pre>"},
		"item":           {"<li><div><li></li></div></li>", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := render(file(c.in))
			if name == "item" {
				checkInPage(t, got.HTML)
				return
			}
			if got.Failed || strings.TrimSpace(got.HTML) != c.want {
				t.Errorf("got %+v, want\n%s", got, c.want)
			}
			if got.Bidi != (name == "bidi") {
				t.Errorf("bidi: got %v", got.Bidi)
			}
			checkInPage(t, got.HTML)
		})
	}
}

func TestRenderComment(t *testing.T) {
	for in, want := range map[string]string{
		"# Title":                                    "<h1>Title</h1>",
		"a <b>x</b> **y**":                           "<p>a &lt;b&gt;x&lt;/b&gt; <strong>y</strong></p>",
		"<div id=a>\n<script>x</script>\n</div>":     "<p>&lt;div id=a&gt;\n&lt;script&gt;x&lt;/script&gt;\n&lt;/div&gt;</p>",
		"<!-- a\n\nb -->":                            "<p>&lt;!-- a\n\nb --&gt;</p>",
		"[a](x.md) [b](#c) [d](/e) [f](https://g.h)": `<p>a b d <a href="https://g.h" rel="nofollow noreferrer">f</a></p>`,
	} {
		got := render(Text{Kind: Comment, Text: in})
		if strings.TrimSpace(got.HTML) != want {
			t.Errorf("%q: got %q, want %q", in, got.HTML, want)
		}
		checkInPage(t, got.HTML)
	}
}

// Known ways to make a browser read filtered HTML as something else. Whatever
// comes out must be harmless in the page.
func TestRenderAttacks(t *testing.T) {
	for _, in := range attacks {
		if got := render(file(in)); !got.Failed {
			checkInPage(t, got.HTML)
		}
	}
	if got := render(file(strings.Repeat("<div>", 600))); !got.Failed {
		t.Error("deep nesting: no failure")
	}
}

var attacks = []string{
	"<li><div><li></li></div></li>",
	"</section></li></ol><form action=/x>",
	"<table><tr><td><table><tr><td>x</table></table></td></tr></table><table><a>y",
	"<a href=x><table><tr><td><a href=y>q</a></td></tr></table></a>",
	"<h1><button><h2>x</h2></button></h1>",
	"<svg><p><style><a title=\"</style><img src=x onerror=alert(1)>\">",
	"<math><mtext><table><mglyph><style><!--</style><img title=\"--&gt;&lt;img src=1 onerror=alert(1)&gt;\">",
	"<form><math><mtext></form><form><mglyph><svg><mtext><style><path id=\"</style><img onerror=alert(1) src>\">",
	"<noscript><p title=\"</noscript><img src=x onerror=alert(1)>\">",
	"<pre>\n\n<b>x</pre>", "<p align=center><button><p>x</p></button></p>",
	"<b><i><p>x</b>y</i>", "<ruby><rt>a<rp>b", "<select><option><script>x</script>", "&lt;script&gt;",
	"<picture><source srcset='/a.png, //evil.example/b.png' media='(prefers-color-scheme: dark)'><img src=/a.png></picture>",
	"<picture><img src='/a.png?\"onerror=alert(1)'><p>x", "<img src='//evil.example/a.png'><img src='/..//evil.example/a.png'>",
	"<a title='\"><img src=x onerror=alert(1)>' href='https://a.b'>x</a>",
}

var tagAttributes = map[string]string{
	"a": "href title rel", "p": "align", "div": "align", "td": "align", "th": "align", "details": "open",
	"ol": "start", "input": "type disabled checked", "span": "class",
	"h1": "id align", "h2": "id align", "h3": "id align", "h4": "id align", "h5": "id align", "h6": "id align",
	"img": "src alt title width height loading", "source": "srcset media",
}

// checkInPage puts out where a comment is and checks the page that a browser
// would build.
func checkInPage(t *testing.T, out string) {
	t.Helper()
	const before, after = `<!DOCTYPE html><html><head></head><body><ol class="comments"><li id="one"><section class="md">`, `</section><p>after</p></li><li id="two"></li></ol></body></html>`
	doc, err := html.Parse(strings.NewReader(before + out + after))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := html.Render(&b, doc); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b.String(), before) || !strings.HasSuffix(b.String(), after) {
		t.Fatalf("the text changes the page:\n%s\n%s", out, b.String())
	}
	var section *html.Node
	for n := range doc.Descendants() {
		if n.Data == "section" && n.Type == html.ElementNode {
			if section != nil {
				t.Fatalf("a second section:\n%s", out)
			}
			section = n
		}
	}
	for n := range section.Descendants() {
		if n.Type == html.CommentNode {
			t.Fatalf("a comment:\n%s", out)
		}
		if n.Type != html.ElementNode {
			continue
		}
		if !allowed[n.Data] && n.Data != "input" && n.Data != "span" && n.Data != "img" && n.Data != "picture" && n.Data != "source" || n.Namespace != "" {
			t.Fatalf("tag %s:\n%s", n.Data, out)
		}
		for _, a := range n.Attr {
			checkAttribute(t, n.Data, a)
		}
	}
}

func checkAttribute(t *testing.T, tag string, a html.Attribute) {
	t.Helper()
	ok := slices.Contains(strings.Fields(tagAttributes[tag]), a.Key)
	switch a.Key {
	case "href":
		ok = ok && (strings.HasPrefix(a.Val, "/acme/app/") || strings.HasPrefix(a.Val, "#"+idPrefix) ||
			strings.HasPrefix(a.Val, "http://") || strings.HasPrefix(a.Val, "https://") || strings.HasPrefix(a.Val, "mailto:"))
	case "src", "srcset":
		u, err := url.Parse(a.Val)
		ok = ok && err == nil && strings.HasPrefix(a.Val, "/acme/app/image/") && path.Clean(u.Path) == u.Path && !strings.ContainsAny(a.Val, " \t\r\n\f")
	case "id":
		ok = ok && strings.HasPrefix(a.Val, idPrefix)
	case "class":
		ok = ok && slices.Contains([]string{"k", "c", "s", "m", "f"}, a.Val)
	}
	if !ok {
		t.Fatalf("attribute %s=%q of %s", a.Key, a.Val, tag)
	}
}

func TestRenderImageLimit(t *testing.T) {
	got := render(file(strings.Repeat("![a](b.png)\n", maxImages+1)))
	if images, links := strings.Count(got.HTML, "<img "), strings.Count(got.HTML, "<a "); images != maxImages || links != 1 {
		t.Errorf("%d images and %d links, want %d and 1", images, links, maxImages)
	}
	if got := render(Text{Kind: Comment, Text: "![a](b.png)"}); strings.TrimSpace(got.HTML) != "<p>a</p>" {
		t.Errorf("comment: %s", got.HTML)
	}
}

func FuzzRender(f *testing.F) {
	for _, s := range attacks {
		f.Add(s, true)
		f.Add(s, false)
	}
	f.Add("# a\n\n- [x] b\n\n|a|\n|-|\n|b|\n\n```go\nx := 1\n```\n[a](b.md#c) ![d](e) <kbd>f</kbd>", true)
	f.Fuzz(func(t *testing.T, s string, inFile bool) {
		in := file(strings.ToValidUTF8(s, "\ufffd"))
		if !inFile {
			in.Kind = Comment
		}
		if got := render(in); !got.Failed {
			checkInPage(t, got.HTML)
		}
	})
}

func TestHighlight(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"a.go", "/* a\n<b> */\nfunc f() string { return \"x\" + 1 }", "<span class=\"c\">/* a</span>\n<span class=\"c\">&lt;b&gt; */</span>\n<span class=\"k\">func</span> <span class=\"f\">f</span>() <span class=\"k\">string</span> { <span class=\"k\">return</span> <span class=\"s\">&#34;x&#34;</span> + <span class=\"m\">1</span> }"},
		{"a.go", "x\n", ""},
		{"a.go", "if a {\r\n}\r\n", "<span class=\"k\">if</span> a {&#13;\n}&#13;\n"},
		{"unknown.zzz", "if", ""},
		{"a.go", "", ""},
	} {
		if got := render(Text{Kind: Code, Name: c.name, Text: c.in}); got.HTML != c.want || got.Failed {
			t.Errorf("%s %q: got %+v, want %q", c.name, c.in, got, c.want)
		}
	}
}

// FuzzHighlight gives every lexer the text, and checks that the page shows the
// same one.
func FuzzHighlight(f *testing.F) {
	names := lexers.Names(false)
	for i := range names {
		f.Add(i, "a = \"b\" // <c>\n/* d\n\n e */ 1 ${ `x` }\n")
	}
	f.Add(0, "a\r\nb\r")
	f.Fuzz(func(t *testing.T, i int, s string) {
		if len(s) > 200 {
			return // Some lexers take minutes for a longer one.
		}
		s = strings.ToValidUTF8(s, "\ufffd")
		name := names[(i%len(names)+len(names))%len(names)]
		checkHighlight(t, lexers.Get(name), s)
	})
}

func checkHighlight(t *testing.T, l chroma.Lexer, s string) {
	t.Helper()
	var out string
	func() {
		defer func() { _ = recover() }() // as render does
		out = highlight(l, s)
	}()
	if out == "" {
		return
	}
	if strings.Count(out, "\n") != strings.Count(s, "\n") {
		t.Fatalf("%q has other lines: %q", s, out)
	}
	var b strings.Builder
	for line := range strings.Lines(out) {
		if strings.Count(line, "<span") != strings.Count(line, "</span>") {
			t.Fatalf("an element spans lines: %q", out)
		}
		z := html.NewTokenizer(strings.NewReader(line))
		for z.Next() != html.ErrorToken {
			if tok := z.Token(); tok.Type == html.TextToken {
				b.WriteString(tok.Data)
			}
		}
	}
	// A tokenizer reads a NUL as another character.
	if want := strings.ReplaceAll(s, "\x00", "\ufffd"); strings.ReplaceAll(b.String(), "\x00", "\ufffd") != want {
		t.Fatalf("got the text %q, want %q", b.String(), want)
	}
}

func newTestRenderer() (*Renderer, *strings.Builder) {
	var logs strings.Builder
	r := NewRenderer(slog.New(slog.NewTextHandler(&logs, nil)), "render")
	r.limits.text, r.limits.page = 5*time.Second, 20*time.Second // The race detector is slow.
	return r, &logs
}

func TestRenderer(t *testing.T) {
	r, logs := newTestRenderer()
	texts := []Text{{Kind: Comment, Text: "**a**"}, {Kind: Code, Name: "a.go", Text: "if"}, {Kind: Code, Name: "a.zzz", Text: "if"}}
	want := []Result{{HTML: "<p><strong>a</strong></p>\n"}, {HTML: `<span class="k">if</span>`}, {}}
	if got := r.Render(t.Context(), "pull", texts); !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got := r.Render(t.Context(), "pull", nil); len(got) != 0 {
		t.Errorf("no texts: got %+v", got)
	}
	if logs.Len() > 0 {
		t.Errorf("log: %s", logs)
	}
}

// slow keeps the parser busy for minutes, and wide becomes 90 MB of HTML.
var (
	slow = strings.Repeat("[a](", 256<<10)
	wide = strings.Repeat("|a", 3000) + "|\n" + strings.Repeat("|-", 3000) + "|\n" + strings.Repeat("|\n", 3000)
)

func TestRendererFailures(t *testing.T) {
	good := Text{Kind: Comment, Text: "sentinel"}
	for name, tc := range map[string]struct {
		bad    Text
		reason string
	}{
		"slow":  {Text{Kind: Comment, Text: slow}, "out of time"},
		"wide":  {Text{Kind: File, Name: "README.md", Text: wide}, "too much memory"},
		"lexer": {Text{Kind: Code, Name: "a.erb", Text: strings.Repeat("a=\"${`/*<%", 20000)}, "out of time"},
	} {
		t.Run(name, func(t *testing.T) {
			r, logs := newTestRenderer()
			// Less than the child's limit on CPU time, which kills it without a reason.
			r.limits.text = 1500 * time.Millisecond
			start := time.Now()
			got := r.Render(t.Context(), "pull", []Text{good, tc.bad, good})
			if got[0].Failed || !got[1].Failed || got[2].Failed {
				t.Errorf("got %+v, want only the second one to fail", got)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("took %v", d)
			}
			if s := logs.String(); !strings.Contains(s, "route=pull") || !strings.Contains(s, tc.reason) || strings.Contains(s, "sentinel") {
				t.Errorf("log: %s", s)
			}
		})
	}
}

func TestRendererLimits(t *testing.T) {
	good := Text{Kind: Comment, Text: "a"}
	failed := func(name string, r *Renderer, want string, logs *strings.Builder) {
		t.Helper()
		for i, got := range r.Render(t.Context(), "file", []Text{good, good}) {
			if !got.Failed {
				t.Errorf("%s: text %d: got %+v, want a failure", name, i, got)
			}
		}
		if n := strings.Count(logs.String(), want); n != 1 {
			t.Errorf("%s: want %q once in the log:\n%s", name, want, logs)
		}
	}
	r, logs := newTestRenderer()
	r.command = []string{"/does/not/exist"}
	failed("no binary", r, "start child", logs)

	r, logs = newTestRenderer()
	r.limits.wait = time.Millisecond
	r.slots <- struct{}{}
	r.slots <- struct{}{}
	failed("busy", r, "busy", logs)
	if got := r.Render(t.Context(), "file", []Text{{Kind: Code, Name: "LICENSE", Text: "a"}}); got[0].Failed {
		t.Error("code in an unknown language waits for a child")
	}

	r, logs = newTestRenderer()
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	if got := r.Render(ctx, "file", []Text{{Kind: Comment, Text: slow}}); !got[0].Failed || logs.Len() > 0 {
		t.Errorf("visitor left: got failed %v and the log %s", got[0].Failed, logs)
	}

	r, _ = newTestRenderer()
	r.limits.page = 0
	if got := r.Render(t.Context(), "file", []Text{good}); !got[0].Failed {
		t.Errorf("no time for the page: got %+v", got)
	}

	r, _ = newTestRenderer()
	r.limits.output = 60
	got := r.Render(t.Context(), "file", []Text{good, {Kind: Comment, Text: strings.Repeat("a", 100)}})
	if got[0].Failed || !got[1].Failed {
		t.Errorf("output: got %+v, want the second one to fail", got)
	}
	if len(r.slots) != 0 {
		t.Error("a slot isn't free again")
	}
}

func TestChild(t *testing.T) {
	refused := errors.New("refused")
	defer func(f func() error) { limit = f }(limit)
	for name, tc := range map[string]struct {
		limit    error
		in, want string
		fails    bool
	}{
		"texts":     {in: `[{"kind":"comment","text":"*a*"},{"kind":"comment","text":"b"}]`, want: "{\"html\":\"<p><em>a</em></p>\\n\"}\n{\"html\":\"<p>b</p>\\n\"}\n"},
		"no JSON":   {in: "{", fails: true},
		"no limits": {in: "[]", limit: refused, fails: true},
	} {
		limit = func() error { return tc.limit }
		var out strings.Builder
		if err := Child(strings.NewReader(tc.in), &out); (err != nil) != tc.fails || out.String() != tc.want {
			t.Errorf("%s: got %q, %v, want %q", name, out.String(), err, tc.want)
		}
	}
}

func TestIsMarkdown(t *testing.T) {
	for name, want := range map[string]bool{"README.md": true, "a/B.MARKDOWN": true, "md": false, "a.mdx": false, "README": false} {
		if IsMarkdown(name) != want {
			t.Errorf("%s: want %v", name, want)
		}
	}
}
