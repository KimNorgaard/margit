package pulls

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzBearer checks that a token is the whole rest of its header, and that a
// second header always refuses the request.
func FuzzBearer(f *testing.F) {
	for _, seed := range []string{
		"", "Bearer", "Bearer ", "Bearer mgt_x", "bearer a.b-c~d+e/f==", "Bearer  x", "Bearer x ", "Bearer x y",
		"Bearer x,Bearer y", "Bearer =", "Bearer x\n", "Basic eDp5", "Bearer caf\u00e9", "Bearer \xff",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		r := &http.Request{Header: http.Header{"Authorization": {value}}}
		if tok := bearer(r); tok != "" {
			scheme, ok := strings.CutSuffix(value, tok)
			if !ok || !strings.EqualFold(scheme, "Bearer ") {
				t.Fatalf("%q: token %q", value, tok)
			}
			if strings.ContainsFunc(tok, func(c rune) bool { return c <= ' ' || c > '~' || c == ',' }) {
				t.Fatalf("%q: malformed token %q", value, tok)
			}
		}
		r.Header.Add("Authorization", "Bearer x")
		if tok := bearer(r); tok != "" {
			t.Fatalf("%q and a second header: token %q", value, tok)
		}
	})
}

// FuzzReadPage checks that a query is either refused with 400 or 422, or gives
// the limit and cursor it holds, with the default only for an absent limit.
func FuzzReadPage(f *testing.F) {
	for _, seed := range []string{
		"", "limit", "limit=", "limit=0", "limit=1", "limit=100", "limit=101", "limit=-1", "limit=x", "limit=&limit=5",
		"cursor=", "cursor=x", "cursor=01JR0000000000000000000000&limit=2", "limit=1;cursor=x", "limit=%zz",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, query string) {
		before, limit, err := readPage(&http.Request{URL: &url.URL{RawQuery: query}})
		if err != nil {
			ref, ok := errors.AsType[*refusal](err)
			if !ok || ref.status != http.StatusBadRequest && ref.status != http.StatusUnprocessableEntity {
				t.Fatalf("%q: error %#v", query, err)
			}
			return
		}
		q, err := url.ParseQuery(query)
		if err != nil {
			t.Fatalf("accepted %q: %v", query, err)
		}
		want := defaultLimit
		if q.Has("limit") {
			if want, err = strconv.Atoi(q.Get("limit")); err != nil {
				t.Fatalf("accepted %q: %v", query, err)
			}
		}
		if limit != want || limit < 1 || limit > maxLimit {
			t.Fatalf("%q: limit %d, want %d", query, limit, want)
		}
		if before != q.Get("cursor") || before != "" && !ulid.MatchString(before) {
			t.Fatalf("%q: cursor %q", query, before)
		}
	})
}

// FuzzCommentCursor checks that a cursor is either refused with 422, or is empty
// or exactly two ULIDs with a dot between them.
func FuzzCommentCursor(f *testing.F) {
	const id = "01JR0000000000000000000000"
	for _, seed := range []string{
		"", ".", "x", id, id + ".", "." + id, id + "." + id, id + "." + id + "." + id, id + "." + id + "\n",
		id + id, id + "," + id, id + ".81JR0000000000000000000000", strings.ToLower(id) + "." + id,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, cursor string) {
		version, comment, err := splitCursor(cursor)
		if err != nil {
			if ref, ok := errors.AsType[*refusal](err); !ok || ref.status != http.StatusUnprocessableEntity {
				t.Fatalf("%q: error %#v", cursor, err)
			}
			if version != "" || comment != "" {
				t.Fatalf("%q: got %q and %q with an error", cursor, version, comment)
			}
			return
		}
		if cursor == "" && version == "" && comment == "" {
			return
		}
		if !ulid.MatchString(version) || !ulid.MatchString(comment) || cursor != version+"."+comment {
			t.Fatalf("%q: got %q and %q", cursor, version, comment)
		}
	})
}

// FuzzReadOpen checks that a request is either refused with a status of the
// client's own error, or holds exactly the fields of the body.
func FuzzReadOpen(f *testing.F) {
	const good = `{"title":"Add search","source_ref":"refs/heads/topic","target_ref":"refs/heads/main"}`
	for _, body := range []string{
		good, " \n" + good + "\n", good + "{}", "", "null", "[]", "{}", `{"title":null}`, good[:len(good)-1],
		strings.Replace(good, "{", `{"title":"x",`, 1),
		strings.Replace(good, "{", `{"opener":"x",`, 1),
		strings.Replace(good, "{", `{"description":"Why",`, 1),
		strings.Replace(good, "{", `{"description":"\u0000",`, 1),
		strings.Replace(good, "topic", "main", 1),
		strings.Replace(good, "topic", `\u0000`, 1),
		strings.Replace(good, "topic", "caf\xe9", 1),
		strings.Replace(good, "search", `\ud83d\ude00`, 1),
	} {
		f.Add("key-1", "application/json", []byte(body))
	}
	f.Add("key-1", "application/json; charset=utf-8", []byte(good))
	f.Add("key-1", "text/plain", []byte(good))
	f.Add("", "application/json", []byte(good))
	f.Add("a b", "application/json", []byte(good))

	statuses := []int{
		http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity,
	}
	f.Fuzz(func(t *testing.T, key, contentType string, b []byte) {
		req, err := readOpen(&http.Request{
			Header: http.Header{"Idempotency-Key": {key}, "Content-Type": {contentType}},
			Body:   io.NopCloser(bytes.NewReader(b)),
		})
		if err != nil {
			ref, ok := errors.AsType[*refusal](err)
			if !ok || !slices.Contains(statuses, ref.status) || !utf8.ValidString(ref.message) {
				t.Fatalf("error %#v", err)
			}
			return
		}
		var sent map[string]string
		if err := json.Unmarshal(b, &sent); err != nil {
			t.Fatalf("accepted %q: %v", b, err)
		}
		got := map[string]string{"title": req.Title, "source_ref": req.SourceRef, "target_ref": req.TargetRef}
		if _, ok := sent["description"]; ok || req.Description != "" {
			got["description"] = req.Description
		}
		if !maps.Equal(got, sent) {
			t.Fatalf("got %q, want %q", got, sent)
		}
		want := OpenRequest{IdempotencyKey: key, Title: req.Title, Description: req.Description, SourceRef: req.SourceRef, TargetRef: req.TargetRef}
		if req != want {
			t.Fatalf("got %+v, want %+v", req, want)
		}
		if len(b) > maxBody || utf8.RuneCountInString(req.Title) > maxTitle || max(len(req.SourceRef), len(req.TargetRef)) > maxRef {
			t.Fatalf("accepted a request over the limits: %+v", req)
		}
		if err := req.check(); err != nil {
			t.Fatal(err)
		}
	})
}

// FuzzReadComment checks that a body is either refused with a status of the
// client's own error, or gives exactly its fields. A null parent is no parent.
func FuzzReadComment(f *testing.F) {
	const good = `{"version_id":"01JR0000000000000000000000","body":"Why?"}`
	for _, body := range []string{
		good, " \n" + good + "\n", good + "{}", "", "null", "[]", "{}", good[:len(good)-1],
		strings.Replace(good, "{", `{"body":"x",`, 1),
		strings.Replace(good, "{", `{"author":"x",`, 1),
		strings.Replace(good, "{", `{"parent_id":"01JC0000000000000000000000",`, 1),
		strings.Replace(good, "{", `{"parent_id":"",`, 1),
		strings.Replace(good, "{", `{"parent_id":null,`, 1),
		strings.Replace(good, "{", `{"position":{"path_raw":"/w==","side":"old","line":2147483647},`, 1),
		strings.Replace(good, "{", `{"position":{"path_raw":"YQ==","side":"new","line":1},"parent_id":null,`, 1),
		strings.Replace(good, "{", `{"position":null,`, 1),
		strings.Replace(good, "01JR", "81JR", 1),
		strings.Replace(good, "Why?", "", 1),
		strings.Replace(good, "Why?", `\u0000`, 1),
		strings.Replace(good, "Why?", `\ud800`, 1),
		strings.Replace(good, "Why?", "caf\xe9", 1),
	} {
		f.Add([]byte(body))
	}
	statuses := []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity}
	f.Fuzz(func(t *testing.T, b []byte) {
		req, err := readComment(&http.Request{
			Header: http.Header{"Idempotency-Key": {"key-1"}, "Content-Type": {"application/json"}},
			Body:   io.NopCloser(bytes.NewReader(b)),
		})
		if err != nil {
			ref, ok := errors.AsType[*refusal](err)
			if !ok || !slices.Contains(statuses, ref.status) || !utf8.ValidString(ref.message) {
				t.Fatalf("error %#v", err)
			}
			return
		}
		var sent map[string]any
		if err := json.Unmarshal(b, &sent); err != nil {
			t.Fatalf("accepted %q: %v", b, err)
		}
		if sent["parent_id"] == nil {
			delete(sent, "parent_id")
		}
		got := map[string]any{"version_id": req.Version.VersionID, "body": req.Body}
		if req.ParentID != "" {
			got["parent_id"] = req.ParentID
		}
		if p := req.Position; p != (Position{}) {
			got["position"] = map[string]any{"path_raw": base64.StdEncoding.EncodeToString([]byte(p.Path)), "side": p.Side, "line": float64(p.Line)}
		}
		if !reflect.DeepEqual(got, sent) {
			t.Fatalf("got %q, want %q", got, sent)
		}
		if want := (CommentRequest{Version: VersionRef{VersionID: req.Version.VersionID}, ParentID: req.ParentID, Position: req.Position, IdempotencyKey: "key-1", Body: req.Body}); req != want {
			t.Fatalf("got %+v, want %+v", req, want)
		}
		if len(b) > maxBody || !ulid.MatchString(req.Version.VersionID) || req.ParentID != "" && !ulid.MatchString(req.ParentID) {
			t.Fatalf("accepted %+v from %d bytes", req, len(b))
		}
		if err := req.check(); err != nil {
			t.Fatal(err)
		}
	})
}

// FuzzReadClose is FuzzReadComment for the one field of a close.
func FuzzReadClose(f *testing.F) {
	const good = `{"version_id":"01JR0000000000000000000000"}`
	for _, body := range []string{
		good, " \n" + good + "\n", good + "{}", "", "null", "[]", "{}",
		strings.Replace(good, "{", `{"version_id":"x",`, 1),
		strings.Replace(good, "{", `{"state":"open",`, 1),
		strings.Replace(good, "01JR", "81JR", 1),
	} {
		f.Add([]byte(body))
	}
	statuses := []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity}
	f.Fuzz(func(t *testing.T, b []byte) {
		req, err := readClose(&http.Request{
			Header: http.Header{"Idempotency-Key": {"key-1"}, "Content-Type": {"application/json"}},
			Body:   io.NopCloser(bytes.NewReader(b)),
		})
		if err != nil {
			ref, ok := errors.AsType[*refusal](err)
			if !ok || !slices.Contains(statuses, ref.status) || !utf8.ValidString(ref.message) {
				t.Fatalf("error %#v", err)
			}
			return
		}
		var sent map[string]string
		if err := json.Unmarshal(b, &sent); err != nil {
			t.Fatalf("accepted %q: %v", b, err)
		}
		if got := map[string]string{"version_id": req.Version.VersionID}; !maps.Equal(got, sent) {
			t.Fatalf("got %q, want %q", got, sent)
		}
		if want := (CloseRequest{Version: VersionRef{VersionID: req.Version.VersionID}, IdempotencyKey: "key-1"}); req != want {
			t.Fatalf("got %+v, want %+v", req, want)
		}
		if len(b) > maxBody || !ulid.MatchString(req.Version.VersionID) {
			t.Fatalf("accepted %+v from %d bytes", req, len(b))
		}
	})
}

// FuzzReadEdit is FuzzReadComment for the two fields of an edit.
func FuzzReadEdit(f *testing.F) {
	const good = `{"description":"Why","description_revision":1}`
	for _, body := range []string{
		good, good + "{}", "null", "{}", `{"description":""}`, `{"description_revision":1}`,
		strings.Replace(good, `"Why"`, `""`, 1),
		strings.Replace(good, `"Why"`, "null", 1),
		strings.Replace(good, "Why", `\u0000`, 1),
		strings.Replace(good, ":1}", ":2147483647}", 1),
		strings.Replace(good, ":1}", ":2147483648}", 1),
		strings.Replace(good, ":1}", ":0}", 1),
		strings.Replace(good, ":1}", ":-1}", 1),
		strings.Replace(good, ":1}", ":1.0}", 1),
		strings.Replace(good, ":1}", ":1e2}", 1),
		strings.Replace(good, ":1}", `:"1"}`, 1),
		strings.Replace(good, ":1}", ":null}", 1),
	} {
		f.Add([]byte(body))
	}
	statuses := []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity}
	f.Fuzz(func(t *testing.T, b []byte) {
		req, err := readEdit(&http.Request{
			Header: http.Header{"Idempotency-Key": {"key-1"}, "Content-Type": {"application/json"}},
			Body:   io.NopCloser(bytes.NewReader(b)),
		})
		if err != nil {
			ref, ok := errors.AsType[*refusal](err)
			if !ok || !slices.Contains(statuses, ref.status) || !utf8.ValidString(ref.message) {
				t.Fatalf("error %#v", err)
			}
			return
		}
		var sent struct {
			Description *string `json:"description"`
			Revision    *int32  `json:"description_revision"`
		}
		if err := json.Unmarshal(b, &sent, json.RejectUnknownMembers(true)); err != nil || sent.Description == nil || sent.Revision == nil {
			t.Fatalf("accepted %q: %v", b, err)
		}
		want := EditRequest{Description: *sent.Description, Revision: int64(*sent.Revision), IdempotencyKey: "key-1"}
		if req != want || req.Revision < 1 || len(b) > maxBody {
			t.Fatalf("got %+v from %d bytes, want %+v", req, len(b), want)
		}
	})
}

// FuzzCheckIntent checks that only the exact value is accepted, that any other
// 64 characters of base64url are stale, and that everything else is malformed.
func FuzzCheckIntent(f *testing.F) {
	key := [32]byte{1}
	const account, repository = "01JR0000000000000000000000", "01JR0000000000000000000001"
	valid := WriteIntent(key, account, repository)
	for _, seed := range []string{
		valid, WriteIntent([32]byte{2}, account, repository), strings.Repeat("A", 64),
		"", valid[1:], valid[:62] + "==", "+" + valid[1:], valid[:60] + "\r\n\r\n", valid[:63] + "\xff", valid + "\n",
	} {
		f.Add(seed)
	}
	wellFormed := regexp.MustCompile(`^[A-Za-z0-9_-]{64}$`)
	f.Fuzz(func(t *testing.T, value string) {
		want := http.StatusBadRequest
		switch {
		case value == valid:
			want = 0
		case wellFormed.MatchString(value):
			want = http.StatusConflict
		}
		got := 0
		if err := checkIntent([]string{value}, valid); err != nil {
			ref, ok := errors.AsType[*refusal](err)
			if !ok {
				t.Fatalf("%q: error %#v", value, err)
			}
			got = ref.status
		}
		if got != want {
			t.Fatalf("%q: status %d, want %d", value, got, want)
		}
		if err := checkIntent([]string{value, valid}, valid); err == nil {
			t.Fatalf("%q and a second value were accepted", value)
		}
	})
}
