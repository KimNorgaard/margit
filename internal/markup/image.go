package markup

import (
	"net/url"
	"path"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

const (
	// maxImages bounds the images and sources of a text, because the page requests
	// each one.
	maxImages = 50

	// maxPixels bounds the width and the height that a text can give an image.
	maxPixels = 4096
)

// imageTypes are the extensions of the files that the image route can serve.
var imageTypes = set(".png .jpg .jpeg .gif .webp .svg")

// imageURL returns the URL of an image in the repository, or "" if src isn't one or
// the text has too many. In the trees of the writer's own output, the URL is done.
func (w *writer) imageURL(src string) string {
	if !w.first {
		return src
	}
	src = strings.TrimSpace(src)
	u, err := url.Parse(src)
	if err != nil || !w.relative(src, u) {
		return ""
	}
	p, ok := w.inRepository(u.Path)
	if !ok || !imageTypes[strings.ToLower(path.Ext(p))] || w.images == maxImages {
		return ""
	}
	w.images++
	to := url.URL{Path: w.text.Repo + "/image/" + p, RawQuery: url.Values{"ref": {w.text.Ref}}.Encode()}
	return to.String()
}

func (w *writer) writeImage(n *html.Node, src string) {
	w.b.WriteString("<img")
	w.attribute("src", src)
	w.attribute("alt", attr(n, "alt"))
	if v := attr(n, "title"); v != "" {
		w.attribute("title", v)
	}
	for _, key := range []string{"width", "height"} {
		if v, err := strconv.ParseUint(attr(n, key), 10, 16); err == nil && v > 0 && v <= maxPixels {
			w.attribute(key, strconv.FormatUint(v, 10))
		}
	}
	w.attribute("loading", "lazy")
	w.b.WriteString(">")
}

// picture writes an image that has other files for a dark or a light page. It reports
// false for a picture with anything else in it. An unclosed one holds the rest of the
// text, which must stay.
func (w *writer) picture(n *html.Node, inLink bool) bool {
	var img *html.Node
	var sources []*html.Node
	for c := range n.ChildNodes() {
		switch {
		case c.Type == html.CommentNode, c.Type == html.TextNode && strings.TrimSpace(c.Data) == "":
		case c.Type == html.ElementNode && c.Data == "source":
			sources = append(sources, c)
		case c.Type == html.ElementNode && c.Data == "img" && img == nil:
			img = c
		default:
			return false
		}
	}
	if img == nil || n.Namespace != "" {
		return false
	}
	src := w.imageURL(attr(img, "src"))
	if src == "" {
		w.image(img, inLink)
		return true
	}
	w.b.WriteString("<picture>")
	for _, s := range sources {
		w.source(s)
	}
	w.writeImage(img, src)
	w.b.WriteString("</picture>")
	return true
}

// source writes a file of a picture. It leaves out one with another condition than the
// color scheme, which would otherwise always replace the image.
func (w *writer) source(n *html.Node) {
	media := strings.ToLower(strings.Join(strings.Fields(attr(n, "media")), ""))
	scheme, ok := strings.CutPrefix(media, "(prefers-color-scheme:")
	if !ok || scheme != "dark)" && scheme != "light)" {
		return
	}
	srcset := strings.TrimSpace(attr(n, "srcset"))
	if strings.ContainsAny(srcset, " \t\r\n\f") {
		return // It has a size, or several files.
	}
	if u := w.imageURL(srcset); u != "" {
		w.b.WriteString("<source")
		w.attribute("srcset", u)
		w.attribute("media", "(prefers-color-scheme: "+scheme)
		w.b.WriteString(">")
	}
}
