package webui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func getImage(t *testing.T, h http.Handler, target, site string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if site != "" {
		r.Header.Set("Sec-Fetch-Site", site)
	}
	return doImage(t, h, r)
}

// doImage sends r, and checks the headers that every answer of the route has.
func doImage(t *testing.T, h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	for k, want := range map[string]string{
		"Content-Security-Policy":      "default-src 'none'; style-src 'unsafe-inline'; sandbox",
		"Content-Disposition":          "attachment",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Cache-Control":                "no-store",
		"X-Content-Type-Options":       "nosniff",
	} {
		if got := w.Header().Get(k); got != want {
			t.Errorf("%s: %s is %q, want %q", r.URL, k, got, want)
		}
	}
	return w
}

func TestImage(t *testing.T) {
	const svg = `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`
	s := newStorage()
	files := map[string]struct{ data, kind string }{
		"a.png":     {"\x89PNG\r\n\x1a\nx", "image/png"},
		"a.jpg":     {"\xff\xd8\xffx", "image/jpeg"},
		"a.gif":     {"GIF89ax", "image/gif"},
		"a.webp":    {"RIFF\x00\x00\x00\x00WEBPVP8 ", "image/webp"},
		"d/b.SVG":   {svg, "image/svg+xml"},
		"wrong.jpg": {"GIF89ax", "image/gif"},
		"html.png":  {"<!DOCTYPE html><script>alert(1)</script>", ""},
		"pdf.png":   {"%PDF-1.7", ""},
		"text.png":  {"text", ""},
		"bmp.png":   {"BMx", ""},
		"svg.png":   {svg, ""},
		"nul.svg":   {"<svg>\x00</svg>", ""},
		"bytes.svg": {"<svg>\xff</svg>", ""},
		"empty.svg": {"", ""},
		"limit.gif": {"GIF89a" + strings.Repeat("x", 5<<20-6), "image/gif"},
		"large.gif": {"GIF89a" + strings.Repeat("x", 5<<20-5), ""},
	}
	for name, f := range files {
		s.blobs["acme/app  "+name] = f.data
	}
	h := start(t, s)
	for name, f := range files {
		w := getImage(t, h, "/acme/app/image/"+name, "same-origin")
		if f.kind == "" {
			if w.Code != http.StatusNotFound || strings.TrimSpace(w.Body.String()) != "not found" {
				t.Errorf("%s: status %d", name, w.Code)
			}
			continue
		}
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != f.kind || w.Body.String() != f.data {
			t.Errorf("%s: status %d, type %q, %d bytes", name, w.Code, w.Header().Get("Content-Type"), w.Body.Len())
		}
	}
}

func TestImageRefused(t *testing.T) {
	s := newStorage()
	s.blobs["acme/app  a.gif"] = "GIF89a"
	s.blobs["acme/secret  a.gif"] = "GIF89a"
	h := start(t, s)
	for _, c := range []struct {
		target, site string
		want         int
	}{
		{"/acme/app/image/a.gif", "", http.StatusOK},
		{"/acme/app/image/a.gif", "none", http.StatusOK},
		{"/acme/app/image/a.gif", "cross-site", http.StatusForbidden},
		{"/acme/app/image/a.gif", "same-site", http.StatusForbidden},
		{"/acme/secret/image/a.gif", "", http.StatusNotFound},
		{"/acme/app/image/missing.gif", "", http.StatusNotFound},
		{"/acme/app/image/a.gif?ref=%zz", "", http.StatusNotFound},
		{"/-/app/image/a.gif", "", http.StatusNotFound},
	} {
		if w := getImage(t, h, c.target, c.site); w.Code != c.want {
			t.Errorf("%s from %q: status %d, want %d", c.target, c.site, w.Code, c.want)
		}
	}
	for status, want := range map[int]int{401: 404, 403: 404, 429: 503, 500: 503} {
		s.blobStatus = status
		w := getImage(t, h, "/acme/app/image/a.gif", "")
		if w.Code != want || (want == http.StatusServiceUnavailable) != (w.Header().Get("Retry-After") == "10") || strings.Contains(w.Body.String(), "storage detail") {
			t.Errorf("storage %d: status %d, Retry-After %q", status, w.Code, w.Header().Get("Retry-After"))
		}
	}
}

// TestImageOtherAnswers covers the answers that don't come from the handler.
func TestImageOtherAnswers(t *testing.T) {
	h := start(t, newStorage())
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/acme/app/image/a.png", nil)
	if w := doImage(t, h, r); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d", w.Code)
	}
	if w := getImage(t, h, "/acme/app/image/a//b.png", ""); w.Code/100 != 3 {
		t.Errorf("path to clean: status %d", w.Code)
	}
	if w := getImage(t, h, "/acme/a%2Fb/image/a.png", ""); w.Code != http.StatusNotFound {
		t.Errorf("slash in a name: status %d", w.Code)
	}
	if w := getImage(t, h, "/acme/app/image/"+strings.Repeat("a", 8200), ""); w.Code != http.StatusRequestURITooLong {
		t.Errorf("long URL: status %d", w.Code)
	}
}

func TestPrivateImage(t *testing.T) {
	e := newAuthEnv(t)
	e.store.private.blobs["acme/secret  a.gif"] = "GIF89a"
	b := browser{}
	e.signIn(t, b)
	image := func(cookie string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acme/secret/image/a.gif", nil)
		if cookie != "" {
			r.Header.Set("Cookie", sessionCookie+"="+cookie)
		}
		return doImage(t, e.pods[0], r)
	}
	if w := image(b[sessionCookie]); w.Code != http.StatusOK || w.Body.String() != "GIF89a" {
		t.Errorf("signed in: status %d", w.Code)
	}
	for name, cookie := range map[string]string{"anonymous": "", "malformed session": "x"} {
		if w := image(cookie); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d", name, w.Code)
		}
	}
	for status, want := range map[int]int{401: 404, 403: 503, 500: 503} {
		e.store.exchangeStatus = status
		if w := image(b[sessionCookie]); w.Code != want {
			t.Errorf("storage answers the session with %d: status %d, want %d", status, w.Code, want)
		}
	}
}
