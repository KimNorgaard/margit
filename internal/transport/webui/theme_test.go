package webui_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

const themeCookie = "__Host-margit-forge-theme"

func TestThemePage(t *testing.T) {
	s := newStorage()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	const dark, light = `<source srcset="/d" media="(prefers-color-scheme: dark)">`, `<source srcset="/l" media="(prefers-color-scheme: light)">`
	format := func(_ context.Context, _ string, texts []webui.Text) []webui.Formatted {
		out := make([]webui.Formatted, len(texts))
		for i := range out {
			out[i].HTML = dark + light
		}
		return out
	}
	h := webui.New(client.New(srv.URL, nil, srv.Client()), nil, format, "", slog.New(slog.DiscardHandler))
	for cookie, want := range map[string][]string{
		"":       {`<html lang="en">`, dark + light, `light.svg" media="(prefers-color-scheme: dark)"`, `value="system" aria-pressed="true"`},
		"purple": {`<html lang="en">`, dark + light, `value="system" aria-pressed="true"`},
		"dark":   {`<html lang="en" data-theme="dark">`, `"/d" media="all"><source srcset="/l" media="not all"`, `light.svg" media="all"`, `value="dark" aria-pressed="true"`},
		"light":  {`<html lang="en" data-theme="light">`, `"/d" media="not all"><source srcset="/l" media="all"`, `light.svg" media="not all"`, `value="light" aria-pressed="true"`},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acme/app/blob/README.md?ref=refs/heads/main", nil)
		if cookie != "" {
			r.Header.Set("Cookie", themeCookie+"="+cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != http.StatusOK || strings.Count(body, `aria-pressed="true"`) != 1 {
			t.Errorf("%q: status %d\n%s", cookie, w.Code, body)
		}
		contains(t, body, append(want, `name="to" value="/acme/app/blob/README.md?ref=refs/heads/main"`)...)
	}
}

func TestPostTheme(t *testing.T) {
	h := start(t, newStorage())
	post := func(site string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/-/theme", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		w, _ := do(t, h, r)
		return w
	}
	for choice, want := range map[string]string{
		"dark":   themeCookie + "=dark; Path=/; Max-Age=31536000; HttpOnly; Secure; SameSite=Lax",
		"light":  themeCookie + "=light; Path=/; Max-Age=31536000; HttpOnly; Secure; SameSite=Lax",
		"system": themeCookie + "=; Path=/; Max-Age=0; HttpOnly; Secure; SameSite=Lax",
	} {
		w := post("same-origin", url.Values{"theme": {choice}, "to": {"/acme/app?ref=a%2Fb"}})
		if w.Code != http.StatusSeeOther || w.Header().Get("Set-Cookie") != want || w.Header().Get("Location") != "/acme/app?ref=a%2Fb" {
			t.Errorf("%s: status %d, headers %v", choice, w.Code, w.Header())
		}
	}
	for _, to := range []string{"", "acme", "//evil.example", "https://evil.example", `/\evil.example`, "/\t/evil.example", "/a\r\nX: y", "javascript:alert(1)", "///evil.example"} {
		if w := post("", url.Values{"theme": {"dark"}, "to": {to}}); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
			t.Errorf("to %q: status %d, Location %q", to, w.Code, w.Header().Get("Location"))
		}
	}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"other site":    post("cross-site", url.Values{"theme": {"dark"}}),
		"unknown theme": post("same-origin", url.Values{"theme": {"purple"}}),
		"no theme":      post("same-origin", nil),
		"large form":    post("same-origin", url.Values{"theme": {"dark"}, "to": {"/" + strings.Repeat("a", 40000)}}),
	} {
		if w.Code != http.StatusForbidden && w.Code != http.StatusBadRequest || w.Header().Get("Set-Cookie") != "" {
			t.Errorf("%s: status %d, headers %v", name, w.Code, w.Header())
		}
	}
}
