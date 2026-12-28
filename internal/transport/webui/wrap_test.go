package webui_test

import (
	"strings"
	"testing"
)

func TestWrapFile(t *testing.T) {
	const file = "/acme/app/blob/a.go?ref=refs%2Fheads%2Fmain"
	e := newAuthEnv(t)
	e.store.public.blobs["acme/app "+mainRef+" a.go"] = "a <b>\n\nc"
	plain := e.pod(e.auth)

	_, body := get(t, plain, file)
	contains(t, body, `<a href="`+file+`&amp;wrap=1">Wrap lines</a>`, "<pre aria-hidden=\"true\">1\n2\n3\n</pre>")
	_, body = get(t, plain, file+"&wrap=1")
	contains(t, body, `<a href="`+file+`">Don't wrap lines</a>`, "<code><span>a &lt;b&gt;\n</span><span>\n</span><span>c</span></code>")

	if _, body := get(t, plain, "/acme/app/blob/missing?wrap=1"); strings.Contains(body, "wrap lines") {
		t.Error("an error page has a link to wrap lines")
	}

	// Only a long file has a wide column of numbers.
	if strings.Contains(body, "wide") {
		t.Error("a short file has a wide column")
	}
	e.store.public.blobs["acme/app "+mainRef+" a.go"] = strings.Repeat("a\n", 10000)
	_, body = get(t, plain, file+"&wrap=1")
	contains(t, body, `<pre class="wrapped wide"`)

	// Colors stay, with whole elements on each line.
	st := newStorage()
	st.blobs["acme/app "+mainRef+" a.go"] = "a\nb\n"
	colored, _ := startFormatted(t, st)
	_, body = get(t, colored, file+"&wrap=1")
	contains(t, body, "<code><span><i>a</i>\n</span><span><i>b</i></span></code>")

	// The link keeps the choice to see the source of a Markdown file, which wraps nothing
	// when it is formatted.
	readme := "/acme/app/blob/README.md?ref=refs%2Fheads%2Fmain"
	_, body = get(t, colored, readme+"&plain=1")
	contains(t, body, `<a href="`+strings.ReplaceAll(readme, "&", "&amp;")+`&amp;plain=1&amp;wrap=1">Wrap lines</a>`)
	if _, body := get(t, colored, readme+"&wrap=1"); strings.Contains(body, "rap lines") {
		t.Error("formatted Markdown has a link to wrap lines")
	}
}
