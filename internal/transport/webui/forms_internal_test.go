package webui

import (
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const (
	testVersion = "01JV0000000000000000000000"
	testParent  = "01JW0000000000000000000000"
)

var testUse = formUse{
	accountID: "01JA0000000000000000000000", repositoryID: "01JR0000000000000000000000",
	action: actionComment, pullRequestID: "01JP0000000000000000000000",
}

func commentValues(h retryHandle, body string) url.Values {
	return url.Values{
		"csrf": {"token"}, "idempotency_key": {h.key}, "version_id": {h.versionID}, "context": {h.context}, "body": {body},
	}
}

func readComment(t *testing.T, target, contentType, body string) (commentForm, error) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	return readCommentForm(httptest.NewRecorder(), r)
}

const base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

const formType = "application/x-www-form-urlencoded"

// TestRetryContext pins the encoding, because pods of two releases have to agree
// on it. The value comes from
// printf 'key\0account\0repo\0comment\0pull\0version' | openssl dgst -sha384 -binary | base64 | tr '+/' '-_'
func TestRetryContext(t *testing.T) {
	h := retryHandle{key: "key", versionID: "version"}
	const want = "-Fz1cSi1mrdegFHd_He6ld7j_jRSXsOwoi7AacpjWULiVoof1sil4UNdqpR7LBPd"
	if got := h.contextFor(formUse{"account", "repo", actionComment, "pull"}); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}

	// The same command with reply:parent in place of comment.
	const wantReply = "xYyOAnYfRg6ADrpaZrc6t-khS0jun6bixy9wLtUQ48fX_olzLEFvtPYT-5hrKI4y"
	if got := h.contextFor(formUse{"account", "repo", commentAction("parent"), "pull"}); got != wantReply {
		t.Fatalf("reply: got %s, want %s", got, wantReply)
	}

	// The same command with close in place of comment.
	const wantClose = "dh8AgZS3yetvOcMxx3Gd-Iy0PZasVrXsilpd6CtJytLZIkBkkWioP-YVRjEgv4Ed"
	if got := h.contextFor(formUse{"account", "repo", actionClose, "pull"}); got != wantClose {
		t.Fatalf("close: got %s, want %s", got, wantClose)
	}

	// The same command with refresh in place of comment.
	const wantRefresh = "6UG6GnQByoJ9CNSGCMWqwu3sfGmej4cEF2XVlx27YxLdXiJuSKAHRZyqtokeMnZw"
	if got := h.contextFor(formUse{"account", "repo", actionRefresh, "pull"}); got != wantRefresh {
		t.Fatalf("refresh: got %s, want %s", got, wantRefresh)
	}

	// The same command with open in place of comment, and no pull request or version.
	const wantOpen = "57lxeyfwVeB6rA_OUVKGhatOigvnvful928ndmh0yoj4K_po6IvUFE6yccR4jGYV"
	if got := (retryHandle{key: "key"}).contextFor(formUse{"account", "repo", actionOpen, ""}); got != wantOpen {
		t.Fatalf("open: got %s, want %s", got, wantOpen)
	}
}

// TestReadCloseForm also checks that a comment form isn't taken for a close.
func TestReadCloseForm(t *testing.T) {
	h := newRetryHandle(testUse, testVersion)
	form := commentValues(h, "SECRET")
	comment := form.Encode()
	form.Del("body")
	good := form.Encode()
	for name, tt := range map[string]struct {
		target, contentType, body string
		err                       error
	}{
		"form":          {"/", formType, good, nil},
		"query ignored": {"/?body=x&csrf=y", formType, good, nil},
		"comment":       {"/", formType, comment, errForm},
		"repeated":      {"/", formType, good + "&csrf=SECRET", errForm},
		"unknown field": {"/", formType, good + "&SECRET=x", errForm},
		"empty":         {"/", formType, "", errForm},
		"JSON":          {"/", "application/json", good, errForm},
		"over 64 KiB":   {"/", formType, good + "&x=" + strings.Repeat("x", maxFormBody), errFormTooLarge},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tt.target, strings.NewReader(tt.body))
		r.Header.Set("Content-Type", tt.contentType)
		csrf, got, err := readCloseForm(httptest.NewRecorder(), r)
		want, wantToken := h, "token"
		if tt.err != nil {
			want, wantToken = retryHandle{}, ""
		}
		if got != want || csrf != wantToken || !errors.Is(err, tt.err) {
			t.Errorf("%s: got %q, %q, %v", name, csrf, got, err)
		}
	}
	for field := range form {
		without := url.Values{}
		for k, v := range form {
			if k != field {
				without[k] = v
			}
		}
		without.Set("other", "x") // The number of fields stays right.
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(without.Encode()))
		r.Header.Set("Content-Type", formType)
		if _, got, err := readCloseForm(httptest.NewRecorder(), r); got != (retryHandle{}) || !errors.Is(err, errForm) {
			t.Errorf("another field for %s: got %q, %v", field, got, err)
		}
	}
}

// TestReadListingForm checks that a form of the listing page has no version ID,
// so neither it nor a close form is taken for the other.
func TestReadListingForm(t *testing.T) {
	h := newRetryHandle(testUse, "")
	form := commentValues(h, "")
	form.Del("body")
	form.Del("version_id")
	good := form.Encode()
	for name, tt := range map[string]struct {
		body string
		err  error
	}{
		"form":          {good, nil},
		"version ID":    {good + "&version_id=" + testVersion, errForm},
		"empty version": {good + "&version_id=", errForm},
		"repeated":      {good + "&csrf=SECRET", errForm},
		"empty":         {"", errForm},
		"over 64 KiB":   {good + "&x=" + strings.Repeat("x", maxFormBody), errFormTooLarge},
	} {
		request := func() *http.Request {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(tt.body))
			r.Header.Set("Content-Type", formType)
			return r
		}
		csrf, got, err := readListingForm(httptest.NewRecorder(), request())
		want, wantToken := h, "token"
		if tt.err != nil {
			want, wantToken = retryHandle{}, ""
		}
		if got != want || csrf != wantToken || !errors.Is(err, tt.err) {
			t.Errorf("%s: got %q, %q, %v", name, csrf, got, err)
		}
		if _, got, err := readCloseForm(httptest.NewRecorder(), request()); err == nil && name != "version ID" || err != nil && got != (retryHandle{}) {
			t.Errorf("%s as a close form: got %q, %v", name, got, err)
		}
	}
}

func TestRetryHandle(t *testing.T) {
	h := newRetryHandle(testUse, testVersion)
	if !h.matches(testUse) {
		t.Fatal("a new handle doesn't match its own form")
	}
	if other := newRetryHandle(testUse, testVersion); other.key == h.key {
		t.Fatal("two handles have the same key")
	}
	if open := newRetryHandle(formUse{accountID: "a", repositoryID: "r", action: "open"}, ""); !open.matches(formUse{accountID: "a", repositoryID: "r", action: "open"}) {
		t.Fatal("a handle without a pull request and version doesn't match")
	}

	for name, change := range map[string]func(*retryHandle, *formUse){
		"account":      func(_ *retryHandle, u *formUse) { u.accountID = "other" },
		"repository":   func(_ *retryHandle, u *formUse) { u.repositoryID = "other" },
		"action":       func(_ *retryHandle, u *formUse) { u.action = actionClose },
		"reply":        func(_ *retryHandle, u *formUse) { u.action = commentAction(testParent) },
		"pull request": func(_ *retryHandle, u *formUse) { u.pullRequestID = "other" },
		"no pull":      func(_ *retryHandle, u *formUse) { u.pullRequestID = "" },
		"key":          func(h *retryHandle, _ *formUse) { h.key = randomString() },
		"version":      func(h *retryHandle, _ *formUse) { h.versionID = "01JV0000000000000000000001" },
		"context":      func(h *retryHandle, _ *formUse) { h.context = "" },
	} {
		h, u := h, testUse
		change(&h, &u)
		if h.matches(u) {
			t.Errorf("%s: a changed handle or form still matches", name)
		}
	}
}

func TestReadCommentForm(t *testing.T) {
	h := newRetryHandle(testUse, testVersion)
	room := maxAPIBody - len(`{"version_id":"`+testVersion+`","body":""}`)
	for name, tt := range map[string]struct{ sent, want string }{
		"text":              {"Why <b>?\r\nTwo\n\rthree\r", "Why <b>?\nTwo\n\rthree\r"},
		"empty":             {"", ""},
		"NUL":               {"a\x00", "a\x00"},
		"longest":           {strings.Repeat("x", room), strings.Repeat("x", room)},
		"longest quotes":    {strings.Repeat(`"`, room/2), strings.Repeat(`"`, room/2)},
		"longest markup":    {strings.Repeat("<", room), strings.Repeat("<", room)},
		"longest CRLF text": {strings.Repeat("\r\n", room/2), strings.Repeat("\n", room/2)},
	} {
		t.Run(name, func(t *testing.T) {
			// A field in the query is neither used nor counted.
			got, err := readComment(t, "/?body=query&x=y", formType, commentValues(h, tt.sent).Encode())
			if want := (commentForm{csrf: "token", handle: h, body: tt.want}); err != nil || got != want {
				t.Fatalf("got %.200q, %v", got, err)
			}
		})
	}
}

func TestReadReplyForm(t *testing.T) {
	h := newRetryHandle(testUse, testVersion)
	room := maxAPIBody - len(`{"version_id":"`+testVersion+`","body":"","parent_id":"`+testParent+`"}`)
	sent := func(text string, parents ...string) string {
		v := commentValues(h, text)
		v["parent_id"] = parents
		return v.Encode()
	}
	longest := strings.Repeat("x", room)
	kept := commentForm{csrf: "token", handle: h, parentID: testParent}
	full := kept
	full.body = longest
	for name, tt := range map[string]struct {
		body string
		form commentForm
		err  error
	}{
		"longest":   {sent(longest, testParent), full, nil},
		"too long":  {sent(longest+"x", testParent), kept, errFormTooLarge},
		"empty":     {sent("x", ""), commentForm{}, errForm},
		"malformed": {sent("x", strings.ToLower(testParent)), commentForm{}, errForm},
		"newline":   {sent("x", testParent+"\n"), commentForm{}, errForm},
		"twice":     {sent("x", testParent, testParent), commentForm{}, errForm},
	} {
		if got, err := readComment(t, "/", formType, tt.body); got != tt.form || !errors.Is(err, tt.err) {
			t.Errorf("%s: got %.200q, %v", name, got, err)
		}
	}

	// A parent in the query is neither used nor counted.
	if got, err := readComment(t, "/?parent_id="+testParent, formType, commentValues(h, "x").Encode()); err != nil || got.parentID != "" {
		t.Errorf("query: got %q, %v", got, err)
	}
}

// TestReadCommentFormRefused also checks that an error holds nothing of what
// was sent, because errors are logged.
func TestReadCommentFormRefused(t *testing.T) {
	h := newRetryHandle(testUse, testVersion)
	room := maxAPIBody - len(`{"version_id":"`+testVersion+`","body":""}`)
	with := func(name string, values ...string) string {
		v := commentValues(h, "SECRET")
		v[name] = values
		return v.Encode()
	}
	good := commentValues(h, "SECRET").Encode()

	// The last character of a key holds two unused bits, which must be zero.
	last := strings.IndexByte(base64Alphabet, h.key[42])
	noncanonical := h.key[:42] + base64Alphabet[last+1:last+2]
	empty, kept := commentForm{}, commentForm{csrf: "token", handle: h}

	for name, tt := range map[string]struct {
		body string
		form commentForm
		err  error
	}{
		"too long":          {with("body", strings.Repeat("x", room+1)), kept, errFormTooLarge},
		"9000 quotes":       {with("body", strings.Repeat(`"`, 9000)), kept, errFormTooLarge},
		"not UTF-8":         {with("body", "SECRET\xff"), kept, errForm},
		"over 64 KiB":       {with("body", strings.Repeat("x", maxFormBody)), empty, errFormTooLarge},
		"no body":           {"", empty, errForm},
		"bad escape":        {good + "%SECRET", empty, errForm},
		"semicolon":         {good + ";a=b", empty, errForm},
		"unknown field":     {with("SECRET", "x"), empty, errForm},
		"short key":         {with("idempotency_key", h.key[1:]), empty, errForm},
		"noncanonical key":  {with("idempotency_key", noncanonical), empty, errForm},
		"newline in key":    {with("idempotency_key", h.key[:42]+"\n"), empty, errForm},
		"key and newline":   {with("idempotency_key", h.key+"\n"), empty, errForm},
		"no version":        {with("version_id", ""), empty, errForm},
		"malformed version": {with("version_id", strings.ToLower(testVersion)), empty, errForm},
		"short context":     {with("context", h.context[1:]), empty, errForm},
		"markup in context": {with("context", strings.Repeat("<", len(h.context))), empty, errForm},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := readComment(t, "/", formType, tt.body)
			if got != tt.form || !errors.Is(err, tt.err) {
				t.Fatalf("got %.200q, %v, want %q, %v", got, err, tt.form, tt.err)
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("the error holds input: %v", err)
			}
		})
	}

	for field := range commentValues(h, "") {
		v := commentValues(h, "x")
		v.Add(field, v.Get(field))
		if got, err := readComment(t, "/", formType, v.Encode()); got != empty || !errors.Is(err, errForm) {
			t.Errorf("%s twice: got %q, %v", field, got, err)
		}
		v.Del(field)
		if got, err := readComment(t, "/", formType, v.Encode()); got != empty || !errors.Is(err, errForm) {
			t.Errorf("without %s: got %q, %v", field, got, err)
		}
		v.Set("other", "x") // The number of fields is right again.
		if got, err := readComment(t, "/", formType, v.Encode()); got != empty || !errors.Is(err, errForm) {
			t.Errorf("another field for %s: got %q, %v", field, got, err)
		}
	}
	for _, contentType := range []string{"", "text/plain", "application/json", "multipart/form-data; boundary=x"} {
		if got, err := readComment(t, "/", contentType, good); got != empty || !errors.Is(err, errForm) {
			t.Errorf("content type %q: got %q, %v", contentType, got, err)
		}
	}
}

// FuzzReadCommentForm checks that a form is either refused, with nothing but a
// well-formed handle and the form token, or holds exactly the fields sent and
// fits the API.
func FuzzReadCommentForm(f *testing.F) {
	h := newRetryHandle(testUse, testVersion)
	good := commentValues(h, "Why?\r\n").Encode()
	for _, seed := range []string{
		good, "", good + "&body=x", good + "&x=y", good + ";", good + "%zz", good + "%00", good + "%ff",
		strings.Replace(good, "body=", "Body=", 1),
		commentValues(h, strings.Repeat(`"`, 9000)).Encode(),
		commentValues(retryHandle{}, "x").Encode(),
		good + "&parent_id=" + testParent, good + "&parent_id=", good + "&parent_id=x",
		commentValues(retryHandle{strings.Repeat("A", 42) + "B", testVersion, h.context}, "x").Encode(),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, sent string) {
		got, err := readComment(t, "/", formType, sent)
		if err != nil && !errors.Is(err, errForm) && !errors.Is(err, errFormTooLarge) {
			t.Fatalf("%q: error %v", sent, err)
		}
		if err != nil && got == (commentForm{}) {
			return
		}
		g := got.handle
		key, err2 := base64.RawURLEncoding.DecodeString(g.key)
		if err2 != nil || len(key) != 32 || base64.RawURLEncoding.EncodeToString(key) != g.key || !sessionID.MatchString(g.versionID) || !retryContext.MatchString(g.context) {
			t.Fatalf("%q: malformed handle %q", sent, g)
		}
		if got.parentID != "" && !sessionID.MatchString(got.parentID) {
			t.Fatalf("%q: malformed parent %q", sent, got.parentID)
		}
		if err != nil {
			if got.body != "" {
				t.Fatalf("%q: a comment with error %v", sent, err)
			}
			return
		}

		q, err := url.ParseQuery(sent)
		if err != nil || len(sent) > maxFormBody {
			t.Fatalf("accepted %q: %v", sent, err)
		}
		want := commentValues(g, strings.ReplaceAll(q.Get("body"), "\r\n", "\n"))
		want.Set("csrf", got.csrf)
		if got.parentID != "" {
			want.Set("parent_id", got.parentID)
		}
		q.Set("body", got.body)
		if q.Encode() != want.Encode() {
			t.Fatalf("%q: got %q", sent, got)
		}
		fields := map[string]string{"version_id": g.versionID, "body": got.body}
		if got.parentID != "" {
			fields["parent_id"] = got.parentID
		}
		b, err := json.Marshal(fields)
		if err != nil || len(b) > maxAPIBody {
			t.Fatalf("%q: %d bytes for the API, %v", sent, len(b), err)
		}
	})
}

// FuzzReadCloseForm checks that a form is either refused with nothing, or holds
// a well-formed handle and exactly the fields sent.
func FuzzReadCloseForm(f *testing.F) {
	h := newRetryHandle(testUse, testVersion)
	form := commentValues(h, "x")
	comment := form.Encode()
	form.Del("body")
	good := form.Encode()
	for _, seed := range []string{
		good, "", comment, good + "&csrf=x", good + "&x=y", good + ";", good + "%zz", good + "%00", good + "%ff",
		strings.Replace(good, "csrf=", "Csrf=", 1),
		strings.Replace(good, testVersion, strings.ToLower(testVersion), 1),
		strings.Replace(good, h.key, strings.Repeat("A", 42)+"B", 1),
		good + strings.Repeat("x", maxFormBody),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, sent string) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(sent))
		r.Header.Set("Content-Type", formType)
		csrf, got, err := readCloseForm(httptest.NewRecorder(), r)
		if err != nil {
			if !errors.Is(err, errForm) && !errors.Is(err, errFormTooLarge) || csrf != "" || got != (retryHandle{}) {
				t.Fatalf("%q: got %q, %q, %v", sent, csrf, got, err)
			}
			return
		}
		key, err := base64.RawURLEncoding.DecodeString(got.key)
		if err != nil || len(key) != 32 || base64.RawURLEncoding.EncodeToString(key) != got.key || !sessionID.MatchString(got.versionID) || !retryContext.MatchString(got.context) {
			t.Fatalf("%q: malformed handle %q", sent, got)
		}
		q, err := url.ParseQuery(sent)
		if err != nil || len(sent) > maxFormBody {
			t.Fatalf("accepted %q: %v", sent, err)
		}
		want := url.Values{"csrf": {csrf}, "idempotency_key": {got.key}, "version_id": {got.versionID}, "context": {got.context}}
		if q.Encode() != want.Encode() {
			t.Fatalf("%q: got %q, %q", sent, csrf, got)
		}
	})
}

// FuzzReadDescriptionForm is FuzzReadCloseForm for a form with a revision and a
// text.
func FuzzReadDescriptionForm(f *testing.F) {
	h := newRetryHandle(testUse, "3")
	form := url.Values{
		"csrf": {"x"}, "idempotency_key": {h.key}, "context": {h.context},
		"description_revision": {"3"}, "description": {"Why?\r\nReally."},
	}
	good := form.Encode()
	for _, seed := range []string{
		good, "", good + "&description=x", good + "&version_id=" + testVersion, good + "%00", good + "%ff", good + "%0d",
		strings.Replace(good, "revision=3", "revision=0", 1),
		strings.Replace(good, "revision=3", "revision=03", 1),
		strings.Replace(good, "revision=3", "revision=12345678901", 1),
		strings.Replace(good, "Why", "", 1),
		good + strings.Repeat("%22", maxAPIBody/2),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, sent string) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(sent))
		r.Header.Set("Content-Type", formType)
		csrf, got, text, err := readDescriptionForm(httptest.NewRecorder(), r)
		if err != nil {
			if !errors.Is(err, errForm) && !errors.Is(err, errFormTooLarge) || csrf != "" || got != (retryHandle{}) || text != "" {
				t.Fatalf("%q: got %q, %q, %q, %v", sent, csrf, got, text, err)
			}
			return
		}
		q, err := url.ParseQuery(sent)
		if err != nil || len(sent) > maxFormBody || len(text) > maxAPIBody || !revisionNumber.MatchString(got.versionID) {
			t.Fatalf("accepted %q: %v", sent, err)
		}
		want := url.Values{
			"csrf": {csrf}, "idempotency_key": {got.key}, "context": {got.context},
			"description_revision": {got.versionID}, "description": {text},
		}
		q.Set("description", strings.ReplaceAll(q.Get("description"), "\r\n", "\n"))
		if q.Encode() != want.Encode() {
			t.Fatalf("%q: got %q, %q, %q", sent, csrf, got, text)
		}
	})
}

// FuzzReadListingForm is FuzzReadCloseForm for a form without a version ID.
func FuzzReadListingForm(f *testing.F) {
	h := newRetryHandle(testUse, "")
	form := commentValues(h, "")
	form.Del("body")
	form.Del("version_id")
	good := form.Encode()
	for _, seed := range []string{
		good, "", good + "&version_id=" + testVersion, good + "&version_id=", good + "&csrf=x", good + "&x=y",
		good + ";", good + "%zz", good + "%00", good + "%ff",
		strings.Replace(good, "csrf=", "Csrf=", 1),
		strings.Replace(good, h.key, strings.Repeat("A", 42)+"B", 1),
		strings.Replace(good, h.context, h.context[1:], 1),
		good + strings.Repeat("x", maxFormBody),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, sent string) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(sent))
		r.Header.Set("Content-Type", formType)
		csrf, got, err := readListingForm(httptest.NewRecorder(), r)
		if err != nil {
			if !errors.Is(err, errForm) && !errors.Is(err, errFormTooLarge) || csrf != "" || got != (retryHandle{}) {
				t.Fatalf("%q: got %q, %q, %v", sent, csrf, got, err)
			}
			return
		}
		key, err := base64.RawURLEncoding.DecodeString(got.key)
		if err != nil || len(key) != 32 || base64.RawURLEncoding.EncodeToString(key) != got.key || got.versionID != "" || !retryContext.MatchString(got.context) {
			t.Fatalf("%q: malformed handle %q", sent, got)
		}
		q, err := url.ParseQuery(sent)
		if err != nil || len(sent) > maxFormBody {
			t.Fatalf("accepted %q: %v", sent, err)
		}
		want := url.Values{"csrf": {csrf}, "idempotency_key": {got.key}, "context": {got.context}}
		if q.Encode() != want.Encode() {
			t.Fatalf("%q: got %q, %q", sent, csrf, got)
		}
	})
}

// FuzzReadReviewerForm is FuzzReadListingForm for a form with the handle of a
// reviewer, which is read as it is.
func FuzzReadReviewerForm(f *testing.F) {
	h := newRetryHandle(testUse, "")
	form := commentValues(h, "")
	form.Del("body")
	form.Del("version_id")
	form.Set("handle", "ann")
	good := form.Encode()
	for _, seed := range []string{
		good, "", good + "&handle=ann", good + "&handle=bob", good + "&version_id=" + testVersion, good + "&x=y",
		good + ";", good + "%zz", good + "%00", good + "%ff",
		strings.Replace(good, "handle=ann", "handle=", 1),
		strings.Replace(good, "handle=", "Handle=", 1),
		strings.Replace(good, h.key, strings.Repeat("A", 42)+"B", 1),
		good + strings.Repeat("x", maxFormBody),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, sent string) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(sent))
		r.Header.Set("Content-Type", formType)
		csrf, got, reviewer, err := readReviewerForm(httptest.NewRecorder(), r)
		if err != nil {
			if !errors.Is(err, errForm) && !errors.Is(err, errFormTooLarge) || csrf != "" || got != (retryHandle{}) || reviewer != "" {
				t.Fatalf("%q: got %q, %q, %q, %v", sent, csrf, got, reviewer, err)
			}
			return
		}
		if !validRetryKey(got.key) || got.versionID != "" || !retryContext.MatchString(got.context) {
			t.Fatalf("%q: malformed retry handle %q", sent, got)
		}
		q, err := url.ParseQuery(sent)
		if err != nil || len(sent) > maxFormBody {
			t.Fatalf("accepted %q: %v", sent, err)
		}
		want := url.Values{"csrf": {csrf}, "idempotency_key": {got.key}, "context": {got.context}, "handle": {reviewer}}
		if q.Encode() != want.Encode() {
			t.Fatalf("%q: got %q, %q, %q", sent, csrf, got, reviewer)
		}
	})
}
