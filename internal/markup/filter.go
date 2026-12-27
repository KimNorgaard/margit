package markup

import (
	"errors"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// maxPasses bounds how often the filter reads its own result again.
const maxPasses = 4

// idPrefix keeps the IDs of a text apart from those of margit's pages.
const idPrefix = "md-"

var errUnstable = errors.New("markup: the HTML reads differently each time")

// allowed are the tags that stay. input, img, picture and source are handled apart.
var allowed = set("a b blockquote br caption code dd del details div dl dt em h1 h2 h3 h4 h5 h6 hr i ins kbd " +
	"li ol p pre s strong sub summary sup table tbody td tfoot th thead tr ul")

// hidden are the tags that go with their content, because it isn't text for a
// reader.
var hidden = set("head iframe math noembed noframes noscript object plaintext script select style svg template textarea title xmp")

func set(words string) map[string]bool {
	m := map[string]bool{}
	for w := range strings.FieldsSeq(words) {
		m[w] = true
	}
	return m
}

// filter returns src with only the allowed tags and attributes. A browser reads
// the result as the same tree that was filtered, so no text can close an element
// of the page around it. It reports whether it replaced direction controls.
func filter(src string, t Text) (string, bool, error) {
	w := writer{text: t, first: true, ids: map[string]int{}, languages: map[string]string{}}
	root, err := parse(src)
	if err != nil {
		return "", false, err
	}
	w.children(root, false)
	w.first = false
	for range maxPasses {
		before := w.b.String()
		if root, err = parse(before); err != nil {
			return "", false, err
		}
		w.b.Reset()
		w.children(root, false)
		if w.b.String() == before {
			w.b.Reset()
			w.color = true
			w.children(root, false)
			return w.b.String(), w.bidi, nil
		}
	}
	return "", false, errUnstable
}

// parse reads src as the content of the section element that the page puts it in.
func parse(src string) (*html.Node, error) {
	section := func() *html.Node {
		return &html.Node{Type: html.ElementNode, Data: "section", DataAtom: atom.Section}
	}
	nodes, err := html.ParseFragment(strings.NewReader(src), section())
	if err != nil {
		return nil, err
	}
	root := section()
	for _, n := range nodes {
		root.AppendChild(n)
	}
	return root, nil
}

// writer writes the allowed parts of a tree.
type writer struct {
	b    strings.Builder
	text Text
	bidi bool

	// first is set while the tree is that of the text. Later trees are of the
	// writer's own output, whose links and IDs are done.
	first bool
	ids   map[string]int

	// images counts the images and sources of the first tree.
	images int

	// languages has the language of each code block by the block's text, because
	// the output doesn't name it. color is set for the last pass, which
	// highlights them.
	languages map[string]string
	color     bool
}

func (w *writer) children(n *html.Node, inLink bool) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		switch c.Type {
		case html.TextNode:
			w.b.WriteString(html.EscapeString(w.clean(c.Data)))
		case html.ElementNode:
			w.element(c, inLink)
		case html.ErrorNode, html.DocumentNode, html.CommentNode, html.DoctypeNode, html.RawNode:
		}
	}
}

func (w *writer) element(n *html.Node, inLink bool) {
	tag := n.Data
	switch {
	case hidden[tag]:
		return
	case tag == "img":
		w.image(n, inLink)
		return
	case tag == "picture" && w.picture(n, inLink):
		return
	case tag == "input":
		if strings.EqualFold(attr(n, "type"), "checkbox") {
			w.b.WriteString(`<input type="checkbox" disabled=""`)
			w.flag(n, "checked")
			w.b.WriteString(">")
		}
		return
	case !allowed[tag] || n.Namespace != "":
		w.children(n, inLink)
		return
	case tag == "a":
		w.link(n, inLink)
		return
	}
	w.b.WriteString("<" + tag)
	w.attributes(n)
	w.b.WriteString(">")
	switch tag {
	case "br", "hr":
		return
	case "pre":
		// A parser drops the first line break.
		w.b.WriteString("\n")
		if w.codeBlock(n) {
			return
		}
	}
	w.children(n, inLink)
	w.b.WriteString("</" + tag + ">")
}

func (w *writer) attributes(n *html.Node) {
	switch n.Data {
	case "p", "div", "td", "th":
		w.align(n)
	case "details":
		w.flag(n, "open")
	case "ol":
		if v, err := strconv.ParseInt(attr(n, "start"), 10, 32); err == nil {
			w.attribute("start", strconv.FormatInt(v, 10))
		}
	case "h1", "h2", "h3", "h4", "h5", "h6":
		if w.text.Kind == File {
			w.align(n)
		}
		if id := w.headingID(n); id != "" {
			w.attribute("id", id)
		}
	}
}

func (w *writer) align(n *html.Node) {
	if v := strings.ToLower(attr(n, "align")); v == "left" || v == "center" || v == "right" {
		w.attribute("align", v)
	}
}

func (w *writer) attribute(key, value string) {
	w.b.WriteString(" " + key + `="` + html.EscapeString(w.clean(value)) + `"`)
}

func (w *writer) flag(n *html.Node, key string) {
	for _, a := range n.Attr {
		if a.Key == key {
			w.attribute(key, "")
			return
		}
	}
}

// link writes a link, or only its text if the target isn't allowed.
func (w *writer) link(n *html.Node, inLink bool) {
	href := attr(n, "href")
	if w.first {
		href = w.target(href)
	}
	if href == "" {
		w.children(n, inLink)
		return
	}
	w.openLink(href, attr(n, "title"))
	w.children(n, true)
	w.b.WriteString("</a>")
}

func (w *writer) openLink(href, title string) {
	w.b.WriteString("<a")
	w.attribute("href", href)
	if title != "" {
		w.attribute("title", title)
	}
	if href[0] != '/' && href[0] != '#' {
		w.attribute("rel", "nofollow noreferrer")
	}
	w.b.WriteString(">")
}

// image writes an image from the repository, or a link to any other one, because the
// page can't load it.
func (w *writer) image(n *html.Node, inLink bool) {
	if src := w.imageURL(attr(n, "src")); src != "" {
		w.writeImage(n, src)
		return
	}
	alt := strings.TrimSpace(attr(n, "alt"))
	if alt == "" {
		alt = "image"
	}
	href := w.target(attr(n, "src"))
	if inLink || href == "" {
		w.b.WriteString(html.EscapeString(w.clean(alt)))
		return
	}
	w.openLink(href, "")
	w.b.WriteString(html.EscapeString(w.clean(alt)) + "</a>")
}

// target returns where a link of the text leads on margit's page, or "" if that
// isn't allowed.
func (w *writer) target(href string) string {
	u, err := url.Parse(strings.TrimSpace(href))
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "http", "https":
		if u.Hostname() == "" {
			return ""
		}
		return u.String()
	case "mailto":
		return u.String()
	case "":
	default:
		return ""
	}
	if !w.relative(href, u) {
		return ""
	}
	fragment := u.Fragment
	if u.Path == "" {
		if fragment == "" {
			return ""
		}
		return (&url.URL{Fragment: idPrefix + fragment}).String()
	}
	p, ok := w.inRepository(u.Path)
	if !ok {
		return ""
	}
	route := "/blob/"
	if p == "." || p == "" {
		route, p = "/tree/", ""
	}
	if fragment != "" && IsMarkdown(p) {
		fragment = idPrefix + fragment
	}
	to := url.URL{Path: w.text.Repo + route + p, RawQuery: url.Values{"ref": {w.text.Ref}}.Encode(), Fragment: fragment}
	return to.String()
}

// relative reports whether href, parsed as u, is a path that the text can use.
func (w *writer) relative(href string, u *url.URL) bool {
	return w.text.Kind == File && u.Scheme == "" && u.Host == "" && u.User == nil && !strings.HasPrefix(href, "//")
}

// inRepository returns p, a path in a link of the text, from the root of the
// repository, or false if it leads out of it.
func (w *writer) inRepository(p string) (string, bool) {
	if !strings.HasPrefix(p, "/") {
		p = path.Join(path.Dir(w.text.Name), p)
	}
	p = strings.TrimPrefix(path.Clean(p), "/")
	return p, p != ".." && !strings.HasPrefix(p, "../")
}

// headingID returns the ID of a heading in a file, made as GitHub makes it.
func (w *writer) headingID(n *html.Node) string {
	id := attr(n, "id")
	if !w.first || w.text.Kind != File {
		return id
	}
	if id == "" {
		id = strings.Map(func(r rune) rune {
			switch {
			case r == ' ':
				return '-'
			case r == '-', unicode.In(r, unicode.L, unicode.M, unicode.Nd, unicode.Pc):
				return unicode.ToLower(r)
			}
			return -1
		}, strings.TrimSpace(content(n)))
		if id == "" {
			return ""
		}
	}
	base := id
	for n, used := w.ids[base]; used; _, used = w.ids[id] {
		n++
		w.ids[base] = n
		id = base + "-" + strconv.Itoa(n)
	}
	w.ids[id] = 0
	return idPrefix + id
}

// codeBlock notes the language of a code block in the first pass. In the last
// one it writes the block highlighted, with the end tag of n, and reports
// whether it did.
func (w *writer) codeBlock(n *html.Node) bool {
	code := n.FirstChild
	if code == nil || code.Data != "code" || code.NextSibling != nil ||
		code.FirstChild == nil || code.FirstChild.Type != html.TextNode || code.FirstChild.NextSibling != nil {
		return false
	}
	text := code.FirstChild.Data
	switch {
	case w.first:
		var lang string
		for class := range strings.FieldsSeq(attr(code, "class")) {
			if l, ok := strings.CutPrefix(class, "language-"); ok {
				lang = l
			}
		}
		text = w.clean(text)

		// Later passes can't tell two blocks with the same text apart.
		if old, ok := w.languages[text]; ok && old != lang {
			lang = ""
		}
		w.languages[text] = lang
	case w.color:
		if out := safeHighlight(w.languages[text], text); out != "" {
			w.b.WriteString("<code>" + out + "</code></pre>")
			return true
		}
	}
	return false
}

// clean replaces direction controls, which can make text read as something else.
func (w *writer) clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= utf8.RuneSelf && unicode.Is(unicode.Bidi_Control, r) {
			w.bidi = true
			return unicode.ReplacementChar
		}
		return r
	}, s)
}

// content returns the text in n.
func content(n *html.Node) string {
	var b strings.Builder
	for d := range n.Descendants() {
		if d.Type == html.TextNode {
			b.WriteString(d.Data)
		}
	}
	return b.String()
}

// attr returns the first attribute of n with this key, as a browser does.
func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key && a.Namespace == "" {
			return a.Val
		}
	}
	return ""
}
