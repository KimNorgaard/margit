package webui

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const (
	// themeCookie holds the visitor's choice of light or dark. Without it, the page
	// follows the browser.
	themeCookie = "__Host-margit-forge-theme"
	themeAge    = 365 * 24 * 60 * 60

	// maxThemeBody bounds the form, whose return path is a URI with escapes of its own.
	maxThemeBody = 4 * maxURI
)

// themes are the choices, with the default first.
var themes = []string{"system", "light", "dark"}

// theme returns "light" or "dark", or "" if the page follows the browser.
func theme(r *http.Request) string {
	c, err := r.Cookie(themeCookie)
	if err != nil || !slices.Contains(themes[1:], c.Value) {
		return ""
	}
	return c.Value
}

// schemeMedia returns the condition for an image that belongs on a page with this
// scheme, "light" or "dark".
func schemeMedia(theme, scheme string) string {
	switch theme {
	case "":
		return "(prefers-color-scheme: " + scheme + ")"
	case scheme:
		return "all"
	}
	return "not all"
}

// themeMedia replaces the conditions that internal/markup writes on the files of a
// picture, because the browser would check them against its own setting. The text can't
// hold them itself, because every quote in it is escaped.
func themeMedia(theme, html string) string {
	if theme == "" {
		return html
	}
	for _, scheme := range themes[1:] {
		html = strings.ReplaceAll(html, `media="`+schemeMedia("", scheme)+`"`, `media="`+schemeMedia(theme, scheme)+`"`)
	}
	return html
}

// returnPath returns the path that the theme form of a page leads back to. The routes
// of sign-in have codes in their query, which must not get into a page.
func returnPath(r *http.Request) string {
	if strings.HasPrefix(r.URL.Path, "/-/") && !isAccountPage(r.URL.Path) {
		return "/"
	}
	return r.URL.RequestURI()
}

// postTheme keeps the visitor's choice in a cookie. It has no form token, because it
// changes nothing but colors.
func (h *handler) postTheme(w http.ResponseWriter, r *http.Request) {
	for _, site := range r.Header.Values("Sec-Fetch-Site") {
		if site != sameOriginSite {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxThemeBody)
	if err := r.ParseForm(); err != nil || !slices.Contains(themes, r.PostForm.Get("theme")) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if choice := r.PostForm.Get("theme"); choice == themes[0] {
		setCookie(w, themeCookie, "", -1)
	} else {
		setCookie(w, themeCookie, choice, themeAge)
	}
	redirect(w, localPath(r.PostForm.Get("to")))
}

// localPath returns to if it is a path on this host, and "/" otherwise.
func localPath(to string) string {
	u, err := url.Parse(to)
	if err != nil || u.Scheme != "" || u.Host != "" || !strings.HasPrefix(to, "/") ||
		strings.HasPrefix(to, "//") || strings.Contains(to, `\`) {
		return "/"
	}
	return to
}
