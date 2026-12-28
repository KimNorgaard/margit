package webui_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// getRaw sends r, and checks the headers that every answer of the route has.
func getRaw(t *testing.T, h http.Handler, target string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	for k, want := range map[string]string{
		"Content-Security-Policy":      "default-src 'none'; frame-ancestors 'none'; sandbox",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Cache-Control":                "no-store",
		"X-Content-Type-Options":       "nosniff",
	} {
		if got := w.Header().Get(k); got != want {
			t.Errorf("%s: %s is %q, want %q", target, k, got, want)
		}
	}
	return w
}

func TestRaw(t *testing.T) {
	const text, binary = "text/plain; charset=utf-8", "application/octet-stream"
	s := newStorage()
	h := start(t, s)
	for name, f := range map[string]struct{ data, query, kind string }{
		"page.html": {"<script>alert(1)</script>\r\n\u202e", "", text},
		"a.svg":     {"<svg><script>alert(1)</script></svg>", "", text},
		"empty":     {"", "", text},
		"saved.txt": {"a", "?download=1", binary},
		"nul":       {"a\x00", "", binary},
		"a.pdf":     {"%PDF-1.7\xff", "", binary},
		"limit":     {strings.Repeat("x", 5<<20), "", text},
		"large":     {strings.Repeat("x", 5<<20+1), "", ""},
	} {
		s.blobs["acme/app  "+name] = f.data
		w := getRaw(t, h, "/acme/app/raw/"+name+f.query)
		disposition := w.Header().Get("Content-Disposition")
		if f.kind == "" {
			if w.Code != http.StatusNotFound || disposition != "" {
				t.Errorf("%s: status %d, disposition %q", name, w.Code, disposition)
			}
			continue
		}
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != f.kind || w.Body.String() != f.data || (disposition == "attachment") != (f.kind == binary) {
			t.Errorf("%s: status %d, type %q, disposition %q, %d bytes", name, w.Code, w.Header().Get("Content-Type"), disposition, w.Body.Len())
		}
	}
}

func TestRawRefused(t *testing.T) {
	s := newStorage()
	s.blobs["acme/app  a"] = "a"
	s.blobs["acme/secret  a"] = "a"
	h := start(t, s)
	for _, target := range []string{"/acme/secret/raw/a", "/acme/app/raw/missing", "/acme/app/raw/a?ref=%zz", "/-/app/raw/a", "/acme/a%2Fb/raw/a", "/acme/app/r%61w/missing"} {
		if w := getRaw(t, h, target, "Sec-Fetch-Site", "none", "Sec-Fetch-Dest", "document"); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d", target, w.Code)
		}
	}
	for _, status := range []int{429, 500} {
		s.blobStatus = status
		if w := getRaw(t, h, "/acme/app/raw/a"); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "10" {
			t.Errorf("storage %d: status %d", status, w.Code)
		}
	}
}

// Another site gets the same answer for every file, and storage gets no request.
func TestRawOtherSite(t *testing.T) {
	s := newStorage()
	s.blobs["acme/app main a b"] = "a"
	h := start(t, s)
	for _, site := range []string{"cross-site", "same-site"} {
		for _, repo := range []string{"app", "secret", "missing"} {
			target := "/acme/" + repo + "/raw/a%20b?download=1&ref=main"
			w := getRaw(t, h, target, "Sec-Fetch-Site", site, "Sec-Fetch-Dest", "document")
			if want := "/acme/" + repo + "/blob/a%20b?ref=main"; w.Code != http.StatusFound || w.Header().Get("Location") != want || w.Header().Get("Content-Disposition") != "" {
				t.Errorf("%s from %s: status %d to %q, want %q", target, site, w.Code, w.Header().Get("Location"), want)
			}
			for _, dest := range []string{"", "empty", "iframe", "script"} {
				if w := getRaw(t, h, target, "Sec-Fetch-Site", site, "Sec-Fetch-Dest", dest); w.Code != http.StatusForbidden {
					t.Errorf("%s from %s as %q: status %d", target, site, dest, w.Code)
				}
			}
		}
	}
	// The name of the organization can't lead the browser to another host.
	if w := getRaw(t, h, "/%2Fevil.example/app/raw/a", "Sec-Fetch-Site", "cross-site", "Sec-Fetch-Dest", "document"); w.Code != http.StatusNotFound {
		t.Errorf("status %d to %q", w.Code, w.Header().Get("Location"))
	}
	if n := len(s.requests); n != 0 {
		t.Errorf("%d requests to storage", n)
	}
	if w := getRaw(t, h, "/acme/app/raw/a%20b?ref=main", "Sec-Fetch-Site", "same-origin", "Sec-Fetch-Dest", "empty"); w.Code != http.StatusOK {
		t.Errorf("same origin: status %d", w.Code)
	}
}

func TestPrivateRaw(t *testing.T) {
	e := newAuthEnv(t)
	e.store.private.blobs["acme/secret  a"] = "secret"
	b := browser{}
	e.signIn(t, b)
	cookie := sessionCookie + "=" + b[sessionCookie]
	if w := getRaw(t, e.pods[0], "/acme/secret/raw/a", "Cookie", cookie); w.Code != http.StatusOK || w.Body.String() != "secret" {
		t.Errorf("signed in: status %d", w.Code)
	}
	if w := getRaw(t, e.pods[0], "/acme/secret/raw/a"); w.Code != http.StatusNotFound {
		t.Errorf("anonymous: status %d", w.Code)
	}

	// A refused session gives a page, which needs the policy of pages.
	e.store.exchangeStatus = http.StatusUnauthorized
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acme/secret/raw/a", nil)
	r.Header.Set("Cookie", cookie)
	w := httptest.NewRecorder()
	e.pods[0].ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("Content-Security-Policy"), "style-src 'self'") {
		t.Errorf("refused session: status %d, headers %v", w.Code, w.Header())
	}
	contains(t, w.Body.String(), "Session ended", "/-/login")
}

// A file page links to the raw file, unless the file is too large for that route.
func TestRawLinks(t *testing.T) {
	const raw = `<a href="/acme/app/raw/f?ref=refs%2Fheads%2Fmain">Raw</a> · <a href="/acme/app/raw/f?ref=refs%2Fheads%2Fmain&amp;download=1">Download</a>`
	s := newStorage()
	h := start(t, s)
	for name, c := range map[string]struct {
		data      string
		raw, copy bool
	}{
		"text":              {"a\n", true, true},
		"binary":            {"\x00", true, false},
		"too large to show": {strings.Repeat("x", 1<<20+1), true, false},
		"too large":         {strings.Repeat("x", 5<<20+1), false, false},
	} {
		s.blobs["acme/app "+mainRef+" f"] = c.data
		_, body := get(t, h, "/acme/app/blob/f")
		if strings.Contains(body, raw) != c.raw || strings.Contains(body, "</svg> Copy</button>") != c.copy {
			t.Errorf("%s: raw %v, copy %v", name, strings.Contains(body, raw), strings.Contains(body, "</svg> Copy</button>"))
		}
	}
}

// The notice about replaced direction controls is for the text of an SVG file, and not for
// its image. A name can need it on both pages.
func TestImageFileBidi(t *testing.T) {
	s := newStorage()
	h := start(t, s)
	for _, c := range []struct {
		name, query string
		want        bool
	}{{"a.svg", "", false}, {"a.svg", "?plain=1", true}, {"\u202e.svg", "", true}} {
		s.blobs["acme/app "+mainRef+" "+c.name] = "<svg>\u202e</svg>"
		if _, body := get(t, h, "/acme/app/blob/"+url.PathEscape(c.name)+c.query); strings.Contains(body, "bidirectional") != c.want {
			t.Errorf("%q%s: notice %v", c.name, c.query, !c.want)
		}
	}
}

// The page of an image file shows the image, if its content is one as far as the page
// has read it.
func TestImageFile(t *testing.T) {
	const svg = "<svg></svg>"
	for name, c := range map[string]struct {
		data, query   string
		image, source bool
	}{
		"a.png":     {"\x89PNG\r\n\x1a\nx", "", true, false},
		"b.PNG":     {"\x89PNG\r\n\x1a\nx", "?plain=1", true, false},
		"big.gif":   {"GIF89a" + strings.Repeat("x", 1<<20), "", true, false},
		"huge.gif":  {"GIF89a" + strings.Repeat("x", 5<<20), "", false, false},
		"fake.png":  {"text", "", false, false},
		"a.bin":     {"\x89PNG\r\n\x1a\nx", "", false, false},
		"a.svg":     {svg, "", true, true},
		"plain.svg": {svg, "?plain=1", false, false},
		"big.svg":   {svg + strings.Repeat(" ", 1<<20), "?plain=1", true, false},
	} {
		s := newStorage()
		s.blobs["acme/app "+mainRef+" "+name] = c.data
		_, body := get(t, start(t, s), "/acme/app/blob/"+name+c.query)
		img := `<img src="/acme/app/image/` + name + `?ref=refs%2Fheads%2Fmain" alt="` + name + `">`
		if strings.Contains(body, img) != c.image || strings.Contains(body, ">Source</a>") != c.source {
			t.Errorf("%s: image %v, source %v", name, strings.Contains(body, img), strings.Contains(body, ">Source</a>"))
		}
		if plain := name == "plain.svg"; strings.Contains(body, ">Formatted</a>") != plain || strings.Contains(body, "&lt;svg&gt;") != plain {
			t.Errorf("%s: wrong text or links:\n%s", name, body)
		}
	}
}
