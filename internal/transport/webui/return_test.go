package webui_test

import (
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

var returnLink = regexp.MustCompile(`href="/-/login\?([^"]*)"`)

// withoutReturn returns body with plain sign-in links. The links may name only target,
// the address that the visitor asked for.
func withoutReturn(t *testing.T, body, target string) string {
	t.Helper()
	for _, m := range returnLink.FindAllStringSubmatch(body, -1) {
		q, err := url.ParseQuery(html.UnescapeString(m[1]))
		if err != nil || len(q) != 1 || len(q["to"]) != 1 || q.Get("to") != target {
			t.Errorf("a sign-in link has %q, want only %q", m[1], target)
		}
	}
	return returnLink.ReplaceAllString(body, `href="/-/login"`)
}

// signInFrom signs in with the link on the page of target and returns where it ends. The
// callback runs on another pod.
func (e *authEnv) signInFrom(t *testing.T, b browser, login string) string {
	t.Helper()
	w, _ := b.get(t, e.pods[0], login)
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil || w.Code != http.StatusSeeOther || u.Host != "idp.example.com" {
		t.Fatalf("%s: status %d, Location %q", login, w.Code, w.Header().Get("Location"))
	}
	if strings.Contains(u.String(), "acme") {
		t.Errorf("%s: the identity provider gets the page in %s", login, u)
	}
	state := u.Query().Get("state")
	e.idp.codes["code-return"] = e.idp.pending[state]
	w, _ = b.get(t, e.pods[1], "/-/callback?"+url.Values{"state": {state}, "code": {"code-return"}}.Encode())
	if w.Code != http.StatusSeeOther || b[sessionCookie] == "" || b[loginCookie] != "" {
		t.Fatalf("%s: callback has status %d, cookies %v", login, w.Code, b)
	}
	return w.Header().Get("Location")
}

func TestReturnAfterSignIn(t *testing.T) {
	const page = "/acme/secret/blob/plan.txt?ref=refs%2Fheads%2Fmain&wrap=1"
	e, b := newAuthEnv(t), browser{}

	// The repository is private, so the visitor sees "Not found" first.
	link := "/-/login?" + url.Values{"to": {page}}.Encode()
	w, body := b.get(t, e.pods[0], page)
	contains(t, body, `href="`+link+`">sign in</a>`)
	if w.Code != http.StatusNotFound {
		t.Errorf("status %d", w.Code)
	}
	if got := e.signInFrom(t, b, link); got != page {
		t.Errorf("sign-in ends at %q, want %q", got, page)
	}
	if w, body := b.get(t, e.pods[0], page); w.Code != http.StatusOK || !strings.Contains(body, "PLAN") {
		t.Errorf("status %d:\n%s", w.Code, body)
	}
}

func TestReturnRefused(t *testing.T) {
	e := newAuthEnv(t)
	for name, query := range map[string]string{
		"none": "", "empty": "?to=", "repeated": "?to=/acme&to=/acme/app", "malformed": "?to=%zz",
		"other site":      "?to=https://evil.example/",
		"no scheme":       "?to=//evil.example/",
		"backslash":       `?to=/%5Cevil.example/`,
		"escaped slash":   "?to=/-%252Flogin",
		"escaped merge":   "?to=/acme/app/pulls/1%252Fmerge/x",
		"invalid UTF-8":   "?to=/%FF",
		"invalid query":   "?to=/?q=%FF",
		"fragment":        "?to=/acme%23x",
		"sign-in":         "?to=/-/login",
		"escaped sign-in": "?to=/%252d/login",
		"dot segments":    "?to=/a/../-/login",
		"sign-out":        "?to=/-/logout",
		"merge":           "?to=/acme/app/pulls/1/%256derge/x",
		"too long":        "?to=/acme/app/blob/" + strings.Repeat("a", 700),
	} {
		if got := e.signInFrom(t, browser{}, "/-/login"+query); got != "/" {
			t.Errorf("%s: sign-in ends at %q", name, got)
		}
	}
	for _, to := range []string{"/-/profile", "/?q=app"} {
		if got := e.signInFrom(t, browser{}, "/-/login?"+url.Values{"to": {to}}.Encode()); got != to {
			t.Errorf("%s: sign-in ends at %q", to, got)
		}
	}

	// A page whose address can't be a target has a plain link.
	for _, target := range []string{"/", "/-/callback?code=x", "/acme/app/blob/" + strings.Repeat("%25", 1500)} {
		_, body := get(t, e.pods[0], target)
		contains(t, body, `href="/-/login"`)
		if strings.Contains(body, "/-/login?") {
			t.Errorf("%.40s links to a sign-in that leads back", target)
		}
	}
}
