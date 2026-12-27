package webui

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func openValues(h retryHandle, title, description string) url.Values {
	return url.Values{
		"csrf": {"token"}, "idempotency_key": {h.key}, "context": {h.context},
		"title": {title}, "description": {description}, "source_ref": {"refs/heads/topic"}, "target_ref": {"refs/heads/main"},
	}
}

func readOpen(t *testing.T, contentType, body string) (openForm, error) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/?title=query&x=y", strings.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	return readOpenForm(httptest.NewRecorder(), r)
}

// TestReadOpenForm also checks that an error holds nothing of what was sent.
func TestReadOpenForm(t *testing.T) {
	h := newRetryHandle(formUse{accountID: "a", repositoryID: "r", action: actionOpen}, "")
	kept, empty := openForm{csrf: "token", handle: h}, openForm{}
	form := func(title, description string) openForm {
		return openForm{"token", h, title, description, "refs/heads/topic", "refs/heads/main"}
	}
	with := func(name string, values ...string) string {
		v := openValues(h, "SECRET", "")
		v[name] = values
		return v.Encode()
	}
	good := openValues(h, "SECRET", "").Encode()

	bare := len(`{"title":"T","source_ref":"refs/heads/topic","target_ref":"refs/heads/main"}`)
	room := maxAPIBody - bare - len(`"description":"",`)
	for name, tt := range map[string]struct {
		contentType, body string
		form              openForm
		err               error
	}{
		"text":           {formType, openValues(h, "T", "Why?\r\nReally.").Encode(), form("T", "Why?\nReally."), nil},
		"empty":          {formType, openValues(h, "", "").Encode(), form("", ""), nil},
		"longest":        {formType, openValues(h, "T", strings.Repeat("x", room)).Encode(), form("T", strings.Repeat("x", room)), nil},
		"too long":       {formType, openValues(h, "T", strings.Repeat("x", room+1)).Encode(), kept, errFormTooLarge},
		"9000 quotes":    {formType, with("description", strings.Repeat(`"`, 9000)), kept, errFormTooLarge},
		"title UTF-8":    {formType, with("title", "SECRET\xff"), kept, errForm},
		"branch UTF-8":   {formType, with("source_ref", "refs/heads/SECRET\xff"), kept, errForm},
		"over 64 KiB":    {formType, with("description", strings.Repeat("x", maxFormBody)), empty, errFormTooLarge},
		"version ID":     {formType, with("version_id", testVersion), empty, errForm},
		"unknown field":  {formType, with("SECRET", "x"), empty, errForm},
		"two branches":   {formType, with("target_ref", "refs/heads/a", "refs/heads/b"), empty, errForm},
		"malformed key":  {formType, with("idempotency_key", "SECRET"), empty, errForm},
		"malformed form": {formType, good + "%SECRET", empty, errForm},
		"JSON":           {"application/json", good, empty, errForm},
	} {
		got, err := readOpen(t, tt.contentType, tt.body)
		if got != tt.form || !errors.Is(err, tt.err) {
			t.Errorf("%s: got %.200q, %v", name, got, err)
		}
		if err != nil && strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: the error holds input: %v", name, err)
		}
	}
	for field := range openValues(h, "", "") {
		v := openValues(h, "T", "")
		v.Del(field)
		v.Set("other", "x") // The number of fields stays right.
		if got, err := readOpen(t, formType, v.Encode()); got != empty || !errors.Is(err, errForm) {
			t.Errorf("another field for %s: got %q, %v", field, got, err)
		}
	}
}

// FuzzReadOpenForm is FuzzReadCommentForm for a form that opens a pull request.
func FuzzReadOpenForm(f *testing.F) {
	h := newRetryHandle(testUse, "")
	good := openValues(h, "Add search", "Why?\r\nReally.").Encode()
	for _, seed := range []string{
		good, "", good + "&title=x", good + "&version_id=" + testVersion, good + ";", good + "%zz", good + "%00", good + "%ff",
		strings.Replace(good, "title=", "Title=", 1),
		strings.Replace(good, h.key, strings.Repeat("A", 42)+"B", 1),
		good + strings.Repeat("%22", maxAPIBody/2),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, sent string) {
		got, err := readOpen(t, formType, sent)
		if err != nil && !errors.Is(err, errForm) && !errors.Is(err, errFormTooLarge) {
			t.Fatalf("%q: error %v", sent, err)
		}
		if err != nil && got == (openForm{}) {
			return
		}
		if !validRetryKey(got.handle.key) || got.handle.versionID != "" || !retryContext.MatchString(got.handle.context) {
			t.Fatalf("%q: malformed handle %q", sent, got.handle)
		}
		if err != nil {
			if got != (openForm{csrf: got.csrf, handle: got.handle}) {
				t.Fatalf("%q: input with error %v", sent, err)
			}
			return
		}
		q, err := url.ParseQuery(sent)
		if err != nil || len(sent) > maxFormBody || len(got.title)+len(got.description)+len(got.sourceRef)+len(got.targetRef) > maxAPIBody {
			t.Fatalf("accepted %q: %v", sent, err)
		}
		for _, name := range []string{"title", "description", "source_ref", "target_ref"} {
			q.Set(name, strings.ReplaceAll(q.Get(name), "\r\n", "\n"))
		}
		want := url.Values{
			"csrf": {got.csrf}, "idempotency_key": {got.handle.key}, "context": {got.handle.context},
			"title": {got.title}, "description": {got.description}, "source_ref": {got.sourceRef}, "target_ref": {got.targetRef},
		}
		if q.Encode() != want.Encode() {
			t.Fatalf("%q: got %q", sent, got)
		}
	})
}
