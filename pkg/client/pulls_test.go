package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

const (
	pullsPath = "/-/forge/v1/repos/acme/app/pulls"
	pullID    = "01JF0000000000000000000010"
	pullOlder = "01JF0000000000000000000009"
	pullEmpty = `{"pull_requests":[]}`
)

// pullFields returns a list item or, with view, the GET of one pull request.
func pullFields(view bool) (item, version map[string]any) {
	version = map[string]any{
		"id": activeB, "created_at": forgeExpires, "source_ref": "refs/heads/topic", "target_ref": "refs/heads/main",
		"source_oid": strings.Repeat("a", 40), "target_oid": strings.Repeat("b", 40), "merge_base_oid": strings.Repeat("c", 40),
	}
	item = map[string]any{
		"id": pullID, "repository_id": activeRepo, "title": "Search", "state": "open", "created_at": forgeExpires,
		"description_revision": 1.0, "independent_review_eligible": false, "version": version,
	}
	if view {
		item["description"] = ""
		version["outdated"] = true
		version["source_moved"], version["target_moved"] = true, nil
		version["fast_forward"], version["fast_forward_reason"] = "possible", nil
	}
	return item, version
}

func pullResponse(body string, links ...string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Link": links}, Body: io.NopCloser(strings.NewReader(body))}
}

func pullForge(t *testing.T, answer func(string) *http.Response) *Forge {
	t.Helper()
	return forgeWith(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.Host != "forge.example" || r.Header.Get("Authorization") != "Bearer "+forgeToken ||
			r.Header.Get("Accept") != "application/json" || r.Header.Get("Cookie") != "" || r.Body != nil {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		return answer(r.URL.RequestURI()), nil
	})
}

func TestGetPullRequest(t *testing.T) {
	for i, state := range []string{"open", "merging", "merged", "closed", "open"} {
		item, v := pullFields(true)
		item["state"] = state
		switch i {
		case 0:
			// A GET from before ADR 0112.
			for _, key := range []string{"source_moved", "target_moved", "fast_forward", "fast_forward_reason"} {
				delete(v, key)
			}
			v["outdated"] = false
		case 1:
			item["description_revision"], item["description_edited_at"] = 2.0, forgeExpires
			item["description"], item["independent_review_eligible"] = "new", true
			v["fast_forward"] = "rebase_needed"
		case 2:
			v["source_moved"], v["target_moved"], v["fast_forward"] = nil, true, "integrated"
		case 3:
			v["source_moved"], v["fast_forward"], v["fast_forward_reason"] = nil, nil, "future_reason"
		}
		body := checkJSON(t, item)
		f := pullForge(t, func(uri string) *http.Response {
			if uri != pullsPath+"/"+pullID {
				t.Errorf("path %q", uri)
			}
			return pullResponse(body)
		})
		got, err := f.GetPullRequest(t.Context(), "acme", "app", pullID)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(checkJSON(t, got)), &out); err != nil || !reflect.DeepEqual(out, item) {
			t.Errorf("%d: round trip %+v, %v, want %+v", i, out, err, item)
		}
	}
}

func TestListPullRequests(t *testing.T) {
	one, _ := pullFields(false)
	two, _ := pullFields(false)
	three, _ := pullFields(false)
	three["id"] = activeRepo
	two["id"], two["state"] = pullOlder, "closed"
	two["description_revision"], two["description_edited_at"] = 2, forgeExpires
	first := checkJSON(t, map[string]any{"pull_requests": []any{one}})
	const next = pullsPath + "?cursor=a%2Bb%3D&limit=2"
	more := "<" + next + `>; rel="next"`
	for name, tt := range map[string]struct {
		last     []any
		link     bool
		wantMore bool
	}{
		"exact":           {[]any{two}, false, false},
		"last link":       {[]any{two}, true, true},
		"items remaining": {[]any{two, three}, false, true},
	} {
		n := 0
		f := pullForge(t, func(uri string) *http.Response {
			n++
			switch uri {
			case pullsPath + "?limit=2":
				return pullResponse(first, more)
			case next:
				body := checkJSON(t, map[string]any{"pull_requests": tt.last})
				if tt.link {
					return pullResponse(body, "<"+pullsPath+`?limit=2&cursor=b>; rel="next"`)
				}
				return pullResponse(body)
			}
			t.Fatalf("unexpected page %q", uri)
			return nil
		})
		got, truncated, err := f.ListPullRequests(t.Context(), "acme", "app", 2)
		if err != nil || truncated != tt.wantMore || len(got) != 2 || got[0].ID != pullID || got[1].ID != pullOlder || got[1].DescriptionEditedAt == nil || n != 2 {
			t.Errorf("%s: %+v, truncated %t, %v, %d pages", name, got, truncated, err, n)
		}
	}
	f := pullForge(t, func(string) *http.Response { return pullResponse(pullEmpty) })
	if got, more, err := f.ListPullRequests(t.Context(), "acme", "app", 1); err != nil || more || got == nil || len(got) != 0 {
		t.Errorf("empty: %#v, %t, %v", got, more, err)
	}
}

func TestPullRequestLinks(t *testing.T) {
	item, _ := pullFields(false)
	body := checkJSON(t, map[string]any{"pull_requests": []any{item}})
	const good = pullsPath + "?limit=1&cursor=a"
	link := func(target string) string { return "<" + target + `>; rel="next"` }
	for name, links := range map[string][]string{
		"absolute": {link("https://forge.example" + good)}, "host": {link("//other" + good)},
		"other path": {link(strings.Replace(good, "app", "other", 1))}, "dot": {link("/.." + good)},
		"bad escape": {link(good + "%")}, "fragment": {link(good + "#a")}, "empty": {""},
		"another query": {link(good + "&secret=" + forgeToken)}, "two cursors": {link(good + "&cursor=b")},
		"missing cursor": {link(pullsPath + "?limit=1")}, "empty cursor": {link(good[:len(good)-1])},
		"limit": {link(strings.Replace(good, "1&", "2&", 1))}, "no limit": {link(pullsPath + "?cursor=a")},
		"two headers": {link(good), link(good)}, "two links": {link(good) + ", " + link(good)},
		"no next": {strings.Replace(link(good), "next", "prev", 1)}, "bad relation": {link(good) + "junk"},
	} {
		// Even a full last page must have a valid next link.
		f := pullForge(t, func(string) *http.Response { return pullResponse(body, links...) })
		got, more, err := f.ListPullRequests(t.Context(), "acme", "app", 1)
		if got != nil || more || !errors.Is(err, ErrLink) || strings.Contains(err.Error(), forgeToken) {
			t.Errorf("%s: got %+v, %t, %v, want ErrLink", name, got, more, err)
		}
	}
	// The third cursor repeats the first with another spelling.
	n := 0
	f := pullForge(t, func(string) *http.Response {
		n++
		if n > 3 {
			t.Fatal("followed a repeated cursor")
		}
		return pullResponse(pullEmpty, link(pullsPath+"?limit=1&cursor="+[]string{"a", "b", "%61"}[n-1]))
	})
	if _, _, err := f.ListPullRequests(t.Context(), "acme", "app", 1); !errors.Is(err, ErrLink) || n != 3 {
		t.Errorf("cycle: %v after %d pages", err, n)
	}
}

func TestPullRequestMalformed(t *testing.T) {
	bad := func(name string, item map[string]any, view bool) {
		t.Helper()
		shape := pullListItem
		if view {
			shape = pullView
		}
		if decodePull([]byte(checkJSON(t, item)), new(PullRequest), shape) {
			t.Errorf("accepted %s (view %t)", name, view)
		}
	}
	for _, view := range []bool{false, true} {
		item, v := pullFields(view)
		for _, fields := range []map[string]any{item, v} {
			for k, old := range fields {
				delete(fields, k)
				bad("missing "+k, item, view)
				switch k {
				case "source_moved", "target_moved", "fast_forward_reason":
				default:
					fields[k] = nil
					bad("null "+k, item, view)
				}
				fields[k] = old
			}
		}
		for k, values := range map[string][]any{
			"title":                 {"", "a\x00b", strings.Repeat("ø", 257)},
			"state":                 {"reopened"},
			"id":                    {"8" + pullID[1:], pullID[:25] + "\u202e"},
			"repository_id":         {activeRepo + "\u202e"},
			"created_at":            {"2026-02-31T12:00:00Z", "2026-01-01T1:00:00Z", "2026-01-01T12:00:00,1Z", "2026-01-01T12:00:00+00:00"},
			"description_revision":  {0, -1, 1.5, 2},
			"description_edited_at": {nil, forgeExpires},
		} {
			for _, value := range values {
				p, _ := pullFields(view)
				p[k] = value
				bad("bad "+k, p, view)
			}
		}
		for k, value := range map[string]any{
			"id": "\u202e" + activeB[1:], "source_ref": "refs/tags/v1", "target_ref": "refs/heads/topic",
			"source_oid": strings.Repeat("F", 40), "target_oid": strings.Repeat("a", 39), "merge_base_oid": strings.Repeat("0", 40),
			"created_at": "2026-12-01",
		} {
			p, version := pullFields(view)
			version[k] = value
			bad("version "+k, p, view)
		}
		item, _ = pullFields(view)
		item["description_revision"] = 2
		for _, value := range []any{nil, "", "2026-01-01T12:00:00-03:00"} {
			item["description_edited_at"] = value
			bad("bad edit time", item, view)
		}
	}
	for key, value := range map[string]any{
		"source_moved": false, "target_moved": false, "outdated": false,
		"fast_forward": "unknown", "fast_forward_reason": "extra",
	} {
		item, v := pullFields(true)
		v[key] = value
		bad(key, item, true)
	}
	for _, reason := range []any{nil, ""} {
		item, v := pullFields(true)
		v["fast_forward"], v["fast_forward_reason"] = nil, reason
		bad("missing reason", item, true)
	}
	item, v := pullFields(false)
	v["source_moved"] = nil
	bad("movement in list", item, false)
	v["outdated"], item["description"] = true, ""
	bad("one null movement field", item, true)
}

func TestPullRequestPages(t *testing.T) {
	one, _ := pullFields(false)
	two, _ := pullFields(false)
	two["id"] = pullOlder
	other, _ := pullFields(false)
	other["id"], other["repository_id"] = activeRepo, activeB
	list := func(items ...any) string { return checkJSON(t, map[string]any{"pull_requests": items}) }
	for name, body := range map[string]string{
		"absent": "{}", "null": `{"pull_requests":null}`, "truncated": "{", "extra": pullEmpty + "{}", "duplicate": `{"pull_requests":[],"pull_requests":[]}`,
		"null item": list(nil), "repeated page": list(one), "too many": list(two, two, two),
		"another repository after limit": list(two, other), "out of order after limit": list(two, one),
		"duplicate after limit": list(two, two), "damaged after limit": list(two, map[string]any{}),
	} {
		f := pullForge(t, func(uri string) *http.Response {
			if uri == pullsPath+"?limit=2" {
				return pullResponse(list(one), "<"+pullsPath+`?cursor=more&limit=2>; rel="next"`)
			}
			return pullResponse(body)
		})
		if got, more, err := f.ListPullRequests(t.Context(), "acme", "app", 2); !errors.Is(err, errForgeResponse) || got != nil || more {
			t.Errorf("%s: %+v, %t, %v", name, got, more, err)
		}
	}
}

func TestPullRequestBounds(t *testing.T) {
	item, _ := pullFields(true)
	body := checkJSON(t, item)
	for _, extra := range []int{0, 1} {
		f := pullForge(t, func(uri string) *http.Response {
			if uri == pullsPath+"/"+pullID {
				return pullResponse(body + strings.Repeat(" ", pullViewLimit-len(body)+extra))
			}
			return pullResponse(pullEmpty + strings.Repeat(" ", pullPageLimit-len(pullEmpty)+extra))
		})
		_, viewErr := f.GetPullRequest(t.Context(), "acme", "app", pullID)
		_, _, listErr := f.ListPullRequests(t.Context(), "acme", "app", 1)
		for _, err := range []error{listErr, viewErr} {
			if extra == 0 && err != nil || extra == 1 && !errors.Is(err, ErrTooLarge) {
				t.Errorf("%d extra bytes: %v", extra, err)
			}
		}
	}

	for _, pages := range []int{100, 101} {
		n := 0
		f := pullForge(t, func(uri string) *http.Response {
			n++
			if !strings.HasPrefix(uri, pullsPath+"?limit=100") || n > 100 {
				t.Fatalf("request %d: %s", n, uri)
			}
			if n == pages {
				return pullResponse(pullEmpty)
			}
			return pullResponse(pullEmpty, fmt.Sprintf("<%s?limit=100&cursor=%d>; rel=\"next\"", pullsPath, n))
		})
		got, more, err := f.ListPullRequests(t.Context(), "acme", "app", 10000)
		if n != 100 || more || (pages == 100) != (err == nil) || (pages == 100) != (got != nil) {
			t.Errorf("%d pages: %d requests, %+v, %t, %v", pages, n, got, more, err)
		}
	}
}

func TestPullRequestErrors(t *testing.T) {
	f := pullForge(t, func(string) *http.Response { t.Fatal("sent invalid request"); return nil })
	for _, n := range []int{0, -1, 10001} {
		if _, _, err := f.ListPullRequests(t.Context(), "acme", "app", n); !errors.Is(err, ErrForgeRequest) {
			t.Errorf("limit %d: %v", n, err)
		}
	}
	for _, id := range []string{"", "../" + pullID, pullID + "\u202e", strings.ToLower(pullID)} {
		if _, err := f.GetPullRequest(t.Context(), "acme", "app", id); !errors.Is(err, ErrForgeRequest) {
			t.Errorf("id %q: %v", id, err)
		}
	}
	if _, err := f.GetPullRequest(t.Context(), "api", "app", pullID); !errors.Is(err, ErrName) {
		t.Errorf("org: %v", err)
	}
	if _, _, err := f.ListPullRequests(t.Context(), "acme", "app.git", 1); !errors.Is(err, ErrName) {
		t.Errorf("repo: %v", err)
	}
	item, _ := pullFields(true)
	f = pullForge(t, func(string) *http.Response { return pullResponse(checkJSON(t, item)) })
	if got, err := f.GetPullRequest(t.Context(), "acme", "app", pullOlder); got != nil || !errors.Is(err, errForgeResponse) {
		t.Errorf("mismatched id: %+v, %v", got, err)
	}

	for _, status := range []int{206, 307, 401, 403, 404, 503} {
		f = pullForge(t, func(string) *http.Response {
			resp := pullResponse(`{"message":"` + forgeToken + `"}`)
			resp.StatusCode = status
			return resp
		})
		_, viewErr := f.GetPullRequest(t.Context(), "acme", "app", pullID)
		_, _, listErr := f.ListPullRequests(t.Context(), "acme", "app", 1)
		for _, err := range []error{viewErr, listErr} {
			if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != status || strings.Contains(err.Error(), forgeToken) {
				t.Errorf("status %d: %v", status, err)
			}
		}
	}
	echo := fmt.Errorf("%s: %w", forgeToken, context.DeadlineExceeded)
	for _, answered := range []bool{false, true} {
		f = forgeWith(t, func(*http.Request) (*http.Response, error) {
			if !answered {
				return nil, echo
			}
			return &http.Response{StatusCode: 404, Body: io.NopCloser(iotest.ErrReader(echo))}, nil
		})
		_, err := f.GetPullRequest(t.Context(), "acme", "app", pullID)
		if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), forgeToken) {
			t.Errorf("timeout: %v", err)
		}
	}
}

func TestPullRequestInterrupted(t *testing.T) {
	f := pullForge(t, func(string) *http.Response {
		body := io.MultiReader(strings.NewReader(forgeToken), iotest.ErrReader(errors.New("private transport error")))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}
	})
	_, viewErr := f.GetPullRequest(t.Context(), "acme", "app", pullID)
	_, _, listErr := f.ListPullRequests(t.Context(), "acme", "app", 1)
	for _, err := range []error{viewErr, listErr} {
		if !errors.Is(err, errForgeFailed) || err.Error() != "client: forge request failed: incomplete response" {
			t.Errorf("interrupted 200: %v", err)
		}
	}
}

func FuzzPullRequest(f *testing.F) {
	item, _ := pullFields(false)
	view, _ := pullFields(true)
	f.Add([]byte(checkJSON(f, view)), true)
	f.Add([]byte(`{"version":null}`), true)
	f.Add([]byte(checkJSON(f, map[string]any{"pull_requests": []any{item}})), false)
	f.Add([]byte(pullEmpty), false)
	f.Add([]byte(`{"pull_requests":[null]}`), false)
	f.Fuzz(func(t *testing.T, data []byte, view bool) {
		var p PullRequest
		if view {
			if len(data) > pullViewLimit || !decodePull(data, &p, pullView) {
				return
			}
		} else {
			if len(data) > pullPageLimit {
				return
			}
			page, err := parsePullPage(data, 1)
			if err != nil {
				return
			}
			if page == nil || len(page) > 1 {
				t.Fatalf("accepted page of %d items", len(page))
			}
			if len(page) == 0 {
				return
			}
			p = page[0]
		}
		if !ulidForm.MatchString(p.ID) || !ulidForm.MatchString(p.Version.ID) || (p.Description != nil) != view || (p.Version.Outdated != nil) != view {
			t.Fatalf("accepted %+v", p)
		}
		if c := p.Version.PullComparison; c != nil && (!view || (c.FastForward == nil) == (c.FastForwardReason == nil) || c.SourceMoved != nil && !*c.SourceMoved || c.TargetMoved != nil && !*c.TargetMoved) {
			t.Fatalf("accepted comparison %+v", c)
		}
	})
}

func FuzzPullRequestLink(f *testing.F) {
	f.Add("<" + pullsPath + `?cursor=a%2Bb&limit=1>; rel="next"`)
	f.Add("<//elsewhere" + pullsPath + `?cursor=x&limit=1>; rel="next"`)
	f.Add("<" + pullsPath + `?cursor=a&limit=1&cursor=b>; rel="next"`)
	f.Fuzz(func(t *testing.T, link string) {
		h := http.Header{"Link": {link}}
		seen := map[string]bool{}
		next, err := nextPullPage(h, pullsPath, 1, seen)
		if err != nil {
			return
		}
		u, err := url.ParseRequestURI(next)
		if err != nil || u.IsAbs() || u.Host != "" || u.EscapedPath() != pullsPath {
			t.Fatalf("accepted next URI %q", next)
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(q) != 2 || len(q["cursor"]) != 1 || q.Get("cursor") == "" || len(q["limit"]) != 1 || q.Get("limit") != "1" {
			t.Fatalf("accepted next query %q", u.RawQuery)
		}
		if _, err := nextPullPage(h, pullsPath, 1, seen); !errors.Is(err, ErrLink) {
			t.Fatal("accepted the same cursor twice")
		}
	})
}
