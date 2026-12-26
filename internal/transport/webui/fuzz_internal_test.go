package webui

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// FuzzCookieValue sends two Cookie headers. A cookie that net/http sees never
// counts as missing, and a good cookie sent after the two headers is used only
// if they don't hold one of its name, not even a malformed one.
func FuzzCookieValue(f *testing.F) {
	const good = sessionCookie + "=good"
	bad := sessionCookie + `="x` // The quote has no match, so net/http drops the cookie.
	for _, seed := range [][2]string{
		{"", ""},
		{good, ""},
		{good + "; " + good, ""},
		{good, good},
		{bad, ""},
		{bad + "; " + good, ""},
		{good, bad},
		{sessionCookie, ""},
		{sessionCookie + ` ="x`, "a=b"},
		{sessionCookie + "x=y; other=" + good, `other="x`},
		{"\u00a0" + good, "\t" + good},
		{strings.Repeat("a=b; ", 3000), ""},
	} {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, first, second string) {
		r := &http.Request{Header: http.Header{"Cookie": {first, second}}}
		value, err := cookieValue(r, sessionCookie)
		seen := r.CookiesNamed(sessionCookie)
		none := errors.Is(err, http.ErrNoCookie)
		switch {
		case err == nil && (len(seen) != 1 || seen[0].Value != value):
			t.Fatalf("%q, %q: value %q, but net/http sees %v", first, second, value, seen)
		case err != nil && value != "":
			t.Fatalf("%q, %q: value %q with error %v", first, second, value, err)
		case none && len(seen) != 0:
			t.Fatalf("%q, %q: no cookie, but net/http sees %v", first, second, seen)
		case err != nil && !none && !errors.Is(err, errCookie):
			t.Fatalf("%q, %q: error %v", first, second, err)
		}

		r.Header.Add("Cookie", good)
		value, err = cookieValue(r, sessionCookie)

		// net/http returns no cookies at all when there are too many.
		if none && len(r.CookiesNamed(sessionCookie)) == 1 {
			if err != nil || value != "good" {
				t.Fatalf("%q, %q, then a good cookie: %q, %v", first, second, value, err)
			}
		} else if !errors.Is(err, errCookie) {
			t.Fatalf("%q, %q, then a good cookie: %q, %v, want errCookie", first, second, value, err)
		}
	})
}

// FuzzReadReviewerQuery checks that a query is refused if it is malformed or
// repeats q or cursor, and that any other gives the values it holds, with a
// search for an empty q but not for an absent one.
func FuzzReadReviewerQuery(f *testing.F) {
	for _, seed := range []string{
		"", "q", "q=", "q=ann_", "q=ann&cursor=ann2", "cursor=", "cursor=a", "q=a&q=a", "q&q", "q=a&%71=b", "cursor=a&cursor=a",
		"q=a&cursor=&cursor=a", "q=%zz", "q=a;cursor=b", "q=a%00b", "q=caf%C3%A9", "q=%ff", "q=a+b", "Q=a", "x=a&x=b", "q=a&x=%zz",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, query string) {
		got, err := readReviewerQuery(query)
		if got.Org != "" || got.Repo != "" || got.PullRequestID != "" || got.WriteAccess != nil || got.ActiveAccounts != nil {
			t.Fatalf("%q: more than the query in %+v", query, got)
		}
		q, parseErr := url.ParseQuery(query)
		if parseErr != nil || len(q["q"]) > 1 || len(q["cursor"]) > 1 {
			if !errors.Is(err, errNotFound) || got.Search || got.Prefix != "" || got.Cursor != "" {
				t.Fatalf("%q: got %+v, %v, want only %v", query, got, err, errNotFound)
			}
			return
		}
		if err != nil || got.Search != (len(q["q"]) == 1) || got.Prefix != q.Get("q") || got.Cursor != q.Get("cursor") {
			t.Fatalf("%q: got %+v, %v", query, got, err)
		}
	})
}
