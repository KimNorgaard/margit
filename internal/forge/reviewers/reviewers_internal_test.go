package reviewers

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/pkg/client"
)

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
