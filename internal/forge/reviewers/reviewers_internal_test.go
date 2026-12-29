package reviewers

import (
	"bytes"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/pkg/client"
)

// client.Forge knows a refusal by its message, so another wording here would turn it into
// an unknown outcome there.
func TestClientKnowsRefusals(t *testing.T) {
	for _, tt := range []struct {
		err    error
		remove bool // Whether a withdrawal can get err too.
	}{
		{ErrStaleConsent, true},
		{ErrConflict, true},
		{ErrNoProfile, false},
	} {
		h := &handler{log: slog.New(slog.DiscardHandler)}
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.fail(w, r, changeError(tt.err))
		}))
		f, err := client.NewForge(srv.URL, "x", srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		change := client.ReviewerChange{Consent: ConsentValue([32]byte{1}, "account", "repository"), IdempotencyKey: "key"}
		_, err = f.AddReviewerSelf(t.Context(), "acme", "app", change)
		errs := []error{err}
		if tt.remove {
			errs = append(errs, f.RemoveReviewerSelf(t.Context(), "acme", "app", change))
		}
		for _, err := range errs {
			if _, ok := errors.AsType[*client.Error](err); !ok || errors.Is(err, client.ErrOutcomeUnknown) ||
				errors.Is(err, client.ErrConsentStale) != errors.Is(tt.err, ErrStaleConsent) {
				t.Errorf("%v: the client got %v", tt.err, err)
			}
		}
		srv.Close()
	}
}

// Nothing listens at the storage URL, so a request that gets a slot is a 503
// with another message.
func TestHandlerSelfBusy(t *testing.T) {
	h, ok := NewHandler(nil, client.New("https://127.0.0.1:1", nil, nil), "", [32]byte{1}, slog.New(slog.DiscardHandler)).(*handler)
	if !ok {
		t.Fatal("NewHandler returned another type")
	}
	for range maxRequests {
		h.slots <- struct{}{}
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/forge/v1/repos/acme/app/reviewers/self", nil)
	r.Header.Set("Authorization", "Bearer x")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if want := `{"message":"the server is busy, try again later"}`; w.Code != http.StatusServiceUnavailable || w.Body.String() != want {
		t.Errorf("status %d, %s, want 503, %s", w.Code, w.Body, want)
	}
	if len(h.slots) != maxRequests {
		t.Errorf("%d slots taken, want %d", len(h.slots), maxRequests)
	}
}

// The database holds digests in this encoding, so a retry of an older request
// must produce the same one.
func TestDigestOf(t *testing.T) {
	for operation, want := range map[string]string{
		"list reviewer":     "d844be86869c5767f582bdeaf5219efe9606c82908da43c137c6ff86d6ac1b2e5383a8c74ed5481de05523c3790ef133",
		"withdraw reviewer": "e315b8b06d0f9911cf46bffdb7aa06f2f7a7dcbc66dcf1fb55b38f70c59cd691e91e3bcf526fd88f5ba8ec761d05cf16",
	} {
		if got := hex.EncodeToString(digestOf(operation, "value")); got != want {
			t.Errorf("%s: got %s, want %s", operation, got, want)
		}
	}

	// The forms of the web UI have no consent value.
	for operation, want := range map[string]string{
		"list reviewer":     "1744ede97c8d10b0a5973d86b6ba2006e1322951eef53f8aad5da0915f8f6235c545c404b1d14d88b22419f9308f11c6",
		"withdraw reviewer": "c5691bb72935357a75fdc14112b0ef3adb78f081d2ed813e7085bde6cb48a5dc2a72d2167c984c8126aaf362d00d315e",
	} {
		if got := hex.EncodeToString(digestOf(operation, "")); got != want {
			t.Errorf("%s without a value: got %s, want %s", operation, got, want)
		}
	}
}

// The caller controls the length of the consent value, so refusing one must not
// take memory in proportion to it.
func TestOversizedConsentAllocation(t *testing.T) {
	r := Request{AccountID: "account", RepositoryID: "repo", Consent: strings.Repeat("A", 16<<20)}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := checkConsent([32]byte{1}, r)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("got %v, want ErrInvalid", err)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
		t.Errorf("refusing %d bytes allocated %d", len(r.Consent), n)
	}
}

// FuzzCheckConsent checks that only the exact value is accepted, that any other
// 64 characters of base64url are stale, and that everything else is invalid.
func FuzzCheckConsent(f *testing.F) {
	key := [32]byte{1}
	const account, repository = "01JR0000000000000000000000", "01JR0000000000000000000001"
	valid := ConsentValue(key, account, repository)
	for _, seed := range []string{
		valid,
		ConsentValue([32]byte{2}, account, repository), ConsentValue(key, repository, account), strings.Repeat("A", 64),
		"", valid[1:], valid[:62] + "==", "+" + valid[1:], valid[:60] + "\r\n\r\n", valid[:63] + "\xff",
		valid + "\n", valid + "AAAA", strings.Repeat("A", 64<<10),
	} {
		f.Add(seed)
	}
	wellFormed := regexp.MustCompile(`^[A-Za-z0-9_-]{64}$`)
	f.Fuzz(func(t *testing.T, consent string) {
		want := ErrInvalid
		switch {
		case consent == valid:
			want = nil
		case wellFormed.MatchString(consent):
			want = ErrStaleConsent
		}
		err := checkConsent(key, Request{AccountID: account, RepositoryID: repository, Consent: consent})
		if !errors.Is(err, want) {
			t.Fatalf("%q: got %v, want %v", consent, err, want)
		}
	})
}

// FuzzBearer checks that a token is the whole rest of its header, and that a
// second header always refuses the request.
func FuzzBearer(f *testing.F) {
	for _, seed := range []string{
		"", "Bearer", "Bearer ", "Bearer mgt_x", "bearer a.b-c~d+e/f==", "Bearer  x", "Bearer x ", "Bearer x y",
		"Bearer x,Bearer y", "Bearer =", "Bearer x=y", "Bearer x\n", "Basic eDp5", "Bearer caf\u00e9", "Bearer \xff",
	} {
		f.Add(seed)
	}
	const tokenChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~+/"
	f.Fuzz(func(t *testing.T, value string) {
		want := ""
		if scheme, tok, _ := strings.Cut(value, " "); strings.EqualFold(scheme, "Bearer") {
			if chars := strings.TrimRight(tok, "="); chars != "" && strings.Trim(chars, tokenChars) == "" {
				want = tok
			}
		}
		r := &http.Request{Header: http.Header{"Authorization": {value}}}
		if tok := bearer(r); tok != want {
			t.Fatalf("%q: token %q, want %q", value, tok, want)
		}
		r.Header.Add("Authorization", "Bearer x")
		if tok := bearer(r); tok != "" {
			t.Fatalf("%q and a second header: token %q", value, tok)
		}
	})
}

// FuzzReadNoFields checks that only an empty body and a JSON object without
// fields are accepted, and that each other body gets the status of its error.
func FuzzReadNoFields(f *testing.F) {
	const jsonType = "application/json"
	for _, body := range []string{
		"", " ", "{}", " \t\r\n{ \n} ", "{}{}", "{} x", "{", "null", "[]", `""`, "0", `{"a":1}`, `{"":null}`, `{"a":1,"a":1}`,
		"\ufeff{}", "\v{}", "{\x00}", "{\xff}", "{}" + strings.Repeat(" ", maxBody-2), "{}" + strings.Repeat(" ", maxBody-1),
	} {
		f.Add(jsonType, []byte(body))
	}
	for _, contentType := range []string{"", "text/plain", "Application/JSON; charset=utf-8", jsonType + "; x", jsonType + ", text/plain"} {
		f.Add(contentType, []byte("{}"))
	}
	f.Add("text/plain", []byte(""))

	noFields := regexp.MustCompile(`^[ \t\r\n]*\{[ \t\r\n]*\}[ \t\r\n]*$`)
	f.Fuzz(func(t *testing.T, contentType string, b []byte) {
		want := http.StatusBadRequest
		mt, _, err := mime.ParseMediaType(contentType)
		switch {
		case len(b) == 0:
			want = 0
		case len(b) > maxBody:
			want = http.StatusRequestEntityTooLarge
		case err != nil || mt != jsonType:
			want = http.StatusUnsupportedMediaType
		case noFields.Match(b):
			want = 0
		}

		// The length is -1 when the client doesn't send it.
		for _, length := range []int64{int64(len(b)), -1} {
			err := readNoFields(&http.Request{
				Header:        http.Header{"Content-Type": {contentType}},
				Body:          io.NopCloser(bytes.NewReader(b)),
				ContentLength: length,
			})
			got := 0
			if err != nil {
				ref, ok := errors.AsType[*searchRefusal](err)
				if !ok {
					t.Fatalf("error %#v", err)
				}
				got = ref.status
			}
			if got != want {
				t.Fatalf("%q, %q, length %d: status %d, want %d", contentType, b, length, got, want)
			}
		}
	})
}

// FuzzReadHandle checks that only a JSON object with no field but a text handle
// is accepted and gives that handle, and that each other body gets the status of
// its error. A missing handle is "", which Assign refuses.
func FuzzReadHandle(f *testing.F) {
	const (
		jsonType = "application/json"
		good     = `{"handle":"bob"}`
	)
	for _, body := range []string{
		good, " \t\r\n" + good + "\n", good + good, good + " x", good[:len(good)-1], "", " ", "{}", "null", "[]", `"bob"`, `["bob"]`,
		`{"handle":""}`, `{"handle":null}`, `{"handle":1}`, `{"handle":{}}`, `{"handle":["bob"]}`, `{"Handle":"bob"}`,
		`{"handle":"ann","handle":"bob"}`, `{"handle":"ann","\u0068andle":"bob"}`, `{"handle":"bob","account_id":"x"}`,
		`{"handle":"\u0062ob"}`, `{"handle":"bob\u0000"}`, `{"handle":"\ud800"}`, "{\"handle\":\"caf\xe9\"}", "\ufeff" + good,
		good + strings.Repeat(" ", maxBody-len(good)), good + strings.Repeat(" ", maxBody-len(good)+1),
	} {
		f.Add(jsonType, []byte(body))
	}
	for _, contentType := range []string{"", "text/plain", "Application/JSON; charset=utf-8", jsonType + "; x", jsonType + ", text/plain"} {
		f.Add(contentType, []byte(good))
	}

	f.Fuzz(func(t *testing.T, contentType string, b []byte) {
		var sent map[string]*string
		jsonErr := json.Unmarshal(b, &sent)
		handle := ""
		if sent["handle"] != nil {
			handle = *sent["handle"]
		}
		want := 0
		mt, _, err := mime.ParseMediaType(contentType)
		switch {
		case len(b) > maxBody:
			want = http.StatusRequestEntityTooLarge
		case err != nil || mt != jsonType:
			want = http.StatusUnsupportedMediaType
		case jsonErr != nil || sent == nil || len(sent) > 1 || len(sent) == 1 && sent["handle"] == nil:
			want = http.StatusBadRequest
		}
		if want != 0 {
			handle = ""
		}

		got, err := readHandle(&http.Request{
			Header: http.Header{"Content-Type": {contentType}},
			Body:   io.NopCloser(bytes.NewReader(b)),
		})
		status := 0
		if err != nil {
			ref, ok := errors.AsType[*searchRefusal](err)
			if !ok {
				t.Fatalf("error %#v", err)
			}
			status = ref.status
		}
		if status != want || got != handle {
			t.Fatalf("%q, %q: got %q and status %d, want %q and %d", contentType, b, got, status, handle, want)
		}
	})
}

// FuzzReadSearch checks that a query is refused with 400 if it is malformed and
// with 422 if it repeats q, limit or cursor, and that any other gives the values
// it holds, with the default only for an absent limit. Other parameters are
// ignored, even if repeated.
func FuzzReadSearch(f *testing.F) {
	for _, seed := range []string{
		"", "q=", "q=ann_", "q=ann&limit=2&cursor=ann2", "q=a%00b", "q=%zz", "q=a;limit=1", "q=a&q=b", "q&q", "cursor=&cursor=a",
		"limit", "limit=", "limit=0", "limit=100", "limit=101", "limit=-1", "limit=x", "limit=99999999999999999999", "limit=1&limit=1",
		"q=caf%C3%A9", "Q=a", "%71=a&q=b", "extra=a&extra=b", "extra=a&q=ann&extra=b", "extra=a&extra=%zz", "extra=a&q=a&q=b",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, query string) {
		q, parseErr := url.ParseQuery(query)
		want := 0
		switch {
		case parseErr != nil:
			want = http.StatusBadRequest
		case len(q["q"]) > 1 || len(q["limit"]) > 1 || len(q["cursor"]) > 1:
			want = http.StatusUnprocessableEntity
		}
		req, err := readSearch(query)
		if want != 0 {
			ref, ok := errors.AsType[*searchRefusal](err)
			if !ok || ref.status != want || req != (SearchRequest{}) {
				t.Fatalf("%q: got %+v, %#v, want only status %d", query, req, err, want)
			}
			return
		}
		limit := defaultSearchLimit
		if q.Has("limit") {
			if n, err := strconv.Atoi(q.Get("limit")); err == nil {
				limit = n
			} else {
				limit = 0
			}
		}
		if err != nil || req != (SearchRequest{Prefix: q.Get("q"), Cursor: q.Get("cursor"), Limit: limit}) {
			t.Fatalf("%q: got %+v, %v", query, req, err)
		}
	})
}
