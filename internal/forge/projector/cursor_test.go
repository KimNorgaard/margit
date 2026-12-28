package projector_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/projector"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	repo      = "01JF0000000000000000000001"
	otherRepo = "01JF0000000000000000000002"
	entryPath = "/-/api/v1/repos/acme/app/wal/7"
	headPath  = "/-/api/v1/repos/acme/app/wal?limit=1"
)

var (
	applied = "v1:" + strings.Repeat("0a", 48)
	another = "v1:" + strings.Repeat("0b", 48)
	cursor  = client.WALPosition{RepositoryID: repo, Seq: 7, EntryID: applied}
)

type answer struct {
	status int
	body   string
}

func entry(repoID string, seq uint64, id string) string {
	return fmt.Sprintf(`{"repository_id":%q,"seq":%d,"entry_id":%q,"key_ids":[],"push":{"updates":[]}}`, repoID, seq, id)
}

func list(entries ...string) string { return `{"entries":[` + strings.Join(entries, ",") + `]}` }

// check runs CheckCursor against a server with these answers, and returns the requests
// that it got too.
func check(t *testing.T, at client.WALPosition, one, head answer) (projector.Status, []string, error) {
	t.Helper()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uri := r.URL.RequestURI()
		asked = append(asked, uri)
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer mgt_x" {
			t.Errorf("%s %s with %v, want a GET with the token", r.Method, uri, r.Header)
		}
		a := map[string]answer{entryPath: one, headPath: head}[uri]
		if a.status == 0 {
			t.Errorf("unexpected request for %s", uri)
			a.status = http.StatusTeapot
		}
		w.WriteHeader(a.status)
		_, _ = io.WriteString(w, a.body)
	}))
	defer srv.Close()
	storage := client.New(srv.URL, func(context.Context) (string, error) { return "mgt_x", nil }, srv.Client())
	got, err := projector.CheckCursor(t.Context(), storage, "acme", "app", at)
	return got, asked, err
}

// Every row of the table in docs/adr/0115-wal-entry-id.md.
func TestCheckCursor(t *testing.T) {
	gone := answer{http.StatusNotFound, `{"message":"entry not found","request_id":"01JF0000000000000000000009"}`}
	ok := func(body string) answer { return answer{http.StatusOK, body} }
	for name, tt := range map[string]struct {
		one, head answer
		want      projector.Status
	}{
		"same entry":                      {one: ok(entry(repo, 7, applied)), want: projector.Continue},
		"another entry at the same seq":   {one: ok(entry(repo, 7, another)), want: projector.Mismatch},
		"rewind":                          {one: gone, head: ok(list(entry(repo, 6, another))), want: projector.Rewind},
		"rewind to the first entry":       {one: gone, head: ok(list(entry(repo, 1, another))), want: projector.Rewind},
		"only a 404":                      {one: gone, head: gone},
		"404, then the head fails":        {one: gone, head: answer{status: http.StatusInternalServerError}},
		"404, then another status":        {one: gone, head: answer{http.StatusAccepted, list(entry(repo, 6, another))}},
		"404, then another repository":    {one: gone, head: ok(list(entry(otherRepo, 6, another)))},
		"404, then the head at the seq":   {one: gone, head: ok(list(entry(repo, 7, applied)))},
		"404, then the head above it":     {one: gone, head: ok(list(entry(repo, 8, another)))},
		"404, then no entries":            {one: gone, head: ok(list())},
		"404, then two entries":           {one: gone, head: ok(list(entry(repo, 6, another), entry(repo, 5, another)))},
		"404, then no entry ID":           {one: gone, head: ok(list(`{"repository_id":"` + repo + `","seq":6}`))},
		"404, then no repository ID":      {one: gone, head: ok(list(`{"entry_id":"` + another + `","seq":6}`))},
		"404, then no seq":                {one: gone, head: ok(list(`{"repository_id":"` + repo + `","entry_id":"` + another + `"}`))},
		"404, then an unknown version":    {one: gone, head: ok(list(entry(repo, 6, "v2:"+another[3:])))},
		"404, then no JSON":               {one: gone, head: ok("<html>")},
		"another repository":              {one: ok(entry(otherRepo, 7, applied))},
		"another repository and entry":    {one: ok(entry(otherRepo, 7, another))},
		"another seq":                     {one: ok(entry(repo, 6, applied))},
		"no IDs, as from an older server": {one: ok(`{"seq":7,"key_ids":[]}`)},
		"no entry ID":                     {one: ok(`{"repository_id":"` + repo + `","seq":7}`)},
		"no repository ID":                {one: ok(`{"entry_id":"` + applied + `","seq":7}`)},
		"unknown version":                 {one: ok(entry(repo, 7, "v2:"+applied[3:]))},
		"malformed entry ID":              {one: ok(entry(repo, 7, "v1:0a"))},
		"no JSON":                         {one: ok("<html>")},
		"another success status":          {one: answer{http.StatusAccepted, entry(repo, 7, applied)}},
		"not signed in":                   {one: answer{status: http.StatusUnauthorized}},
		"denied":                          {one: answer{status: http.StatusForbidden}},
		"gone":                            {one: answer{status: http.StatusGone}},
		"busy":                            {one: answer{status: http.StatusTooManyRequests}},
		"damaged log":                     {one: answer{status: http.StatusInternalServerError}},
	} {
		t.Run(name, func(t *testing.T) {
			got, asked, err := check(t, cursor, tt.one, tt.head)
			if got != tt.want || (err != nil) != (tt.want == projector.Undecided) {
				t.Errorf("got %d, %v, want %d, and an error only if that is Undecided", got, err, tt.want)
			}
			want := []string{entryPath}
			if tt.head.status != 0 {
				want = append(want, headPath)
			}
			if !slices.Equal(asked, want) {
				t.Errorf("requests %v, want %v", asked, want)
			}
		})
	}
}

// A cursor that can't be compared must not look like a mismatch, so nothing is sent.
func TestCheckCursorInvalid(t *testing.T) {
	for name, at := range map[string]client.WALPosition{
		"zero":            {},
		"no repository":   {Seq: 7, EntryID: applied},
		"no seq":          {RepositoryID: repo, EntryID: applied},
		"no entry ID":     {RepositoryID: repo, Seq: 7},
		"unknown version": {RepositoryID: repo, Seq: 7, EntryID: "v2:" + applied[3:]},
	} {
		if got, asked, err := check(t, at, answer{}, answer{}); got != projector.Undecided || err == nil || len(asked) != 0 {
			t.Errorf("%s: got %d, %v after %v, want only an error and no request", name, got, err, asked)
		}
	}
}

// A 404 inside the error of a token source or a transport isn't storage's answer for the
// entry, so the check must not go on to a head that looks like a rewind.
func TestCheckCursorWrapped404(t *testing.T) {
	notFound := &client.Error{StatusCode: http.StatusNotFound, Message: "not found"}
	for _, source := range []string{"token", "transport"} {
		t.Run(source, func(t *testing.T) {
			failed, asked := false, 0
			failOnce := func(from string) error {
				if from != source || failed {
					return nil
				}
				failed = true
				return notFound
			}
			token := func(context.Context) (string, error) { return "mgt_x", failOnce("token") }
			hc := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
				if err := failOnce("transport"); err != nil {
					return nil, err
				}
				asked++
				body := io.NopCloser(strings.NewReader(list(entry(repo, 6, another))))
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body, ContentLength: -1}, nil
			})}
			got, err := projector.CheckCursor(t.Context(), client.New("https://git.example", token, hc), "acme", "app", cursor)
			if got != projector.Undecided || !errors.Is(err, notFound) || asked != 0 {
				t.Errorf("got %d, %v after %d answers, want Undecided with the 404 and no answer", got, err, asked)
			}
		})
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckCursorCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	storage := client.New("http://127.0.0.1:1", nil, nil)
	if got, err := projector.CheckCursor(ctx, storage, "acme", "app", cursor); got != projector.Undecided || err == nil {
		t.Errorf("got %d, %v, want only an error", got, err)
	}
}
