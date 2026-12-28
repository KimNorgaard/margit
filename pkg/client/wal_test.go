package client

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const walRepo = "01JF0000000000000000000001"

var walID = "v1:" + strings.Repeat("0a", 48)

// walJSON returns a push entry as storage sends it.
func walJSON(tb testing.TB, seq uint64, updates ...storageapiv1.WALRefUpdate) string {
	tb.Helper()
	b, err := json.Marshal(storageapiv1.WALEntry{
		RepositoryId: walRepo, Seq: seq, EntryId: walID, Push: &storageapiv1.WALPush{Updates: updates},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return string(b)
}

// walReads are the two methods, which must treat the same entry in the same way.
var walReads = []struct {
	name, path string
	body       func(entry string) string
	read       func(context.Context, *Client) (*WALPosition, error)
}{
	{
		"GetWALPosition", "/-/api/v1/repos/acme/app/wal/7", func(entry string) string { return entry },
		func(ctx context.Context, c *Client) (*WALPosition, error) {
			return c.GetWALPosition(ctx, "acme", "app", 7)
		},
	},
	{
		"GetWALHead", "/-/api/v1/repos/acme/app/wal?limit=1", func(entry string) string { return `{"entries":[` + entry + `]}` },
		func(ctx context.Context, c *Client) (*WALPosition, error) { return c.GetWALHead(ctx, "acme", "app") },
	},
}

func TestWALPosition(t *testing.T) {
	want := WALPosition{RepositoryID: walRepo, Seq: 7, EntryID: walID}
	for _, m := range walReads {
		c, rec, n := serve(t, http.StatusOK, m.body(walJSON(t, 7)), nil)
		got, err := m.read(t.Context(), c)
		if err != nil || *got != want {
			t.Errorf("%s: got %+v, %v, want %+v", m.name, got, err, want)
		}
		if rec.method != http.MethodGet || rec.path != m.path || rec.auth != "Bearer mgt_x" || n.Load() != 1 {
			t.Errorf("%s: %d requests, the last is %+v, want one GET %s with the token", m.name, n.Load(), rec, m.path)
		}
	}

	// A float64 can't hold this number.
	const last = 1<<64 - 1
	c, rec, _ := serve(t, http.StatusOK, walJSON(t, last), nil)
	if got, err := c.GetWALPosition(t.Context(), "acme", "app", last); err != nil || got.Seq != last || !strings.HasSuffix(rec.path, "/wal/18446744073709551615") {
		t.Errorf("GET %s: got %+v, %v, want seq %d", rec.path, got, err, uint64(last))
	}
}

// The largest push that storage takes fits in the limit, with the names that JSON makes
// longest, and one byte over the limit is refused.
func TestWALPositionLarge(t *testing.T) {
	const lines, line = 8 << 20, 65000 // The hook's limit, and about that of a pkt-line.
	ref := "refs/heads/" + strings.Repeat("\xff\"", (line-94)/2)
	oid := strings.Repeat("a", 40)
	update := storageapiv1.WALRefUpdate{Ref: strings.ToValidUTF8(ref, "\uFFFD"), RefRaw: []byte(ref), OldOid: oid, NewOid: oid}
	updates := make([]storageapiv1.WALRefUpdate, lines/line+1)
	for i := range updates {
		updates[i] = update
	}
	entry := walJSON(t, 7, updates...)
	for _, m := range walReads {
		body := m.body(entry)
		if len(body) > walEntryLimit {
			t.Fatalf("%s: the largest answer has %d bytes, over the limit of %d", m.name, len(body), walEntryLimit)
		}
		body += strings.Repeat(" ", walEntryLimit-len(body))
		c, _, _ := serve(t, http.StatusOK, body, nil)
		if _, err := m.read(t.Context(), c); err != nil {
			t.Errorf("%s: at the limit: %v", m.name, err)
		}
		c, _, _ = serve(t, http.StatusOK, body+" ", nil)
		if got, err := m.read(t.Context(), c); got != nil || !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: over the limit: got %+v, %v, want ErrTooLarge", m.name, got, err)
		}
	}
}

func TestWALPositionMalformed(t *testing.T) {
	whole := walJSON(t, 7)
	swap := func(old, with string) string {
		if !strings.Contains(whole, old) {
			t.Fatalf("no %s in %s", old, whole)
		}
		return strings.Replace(whole, old, with, 1)
	}
	repo, id := `"repository_id":"`+walRepo+`"`, `"entry_id":"`+walID+`"`
	entries := map[string]string{
		"null": "null", "empty": "{}", "array": "[]", "cut off": whole[:len(whole)-1], "repeated field": swap("{", `{"seq":7,`),
		"no repository_id": swap(repo+",", ""), "null repository_id": swap(repo, `"repository_id":null`),
		"empty repository_id": swap(repo, `"repository_id":""`), "lowercase repository_id": swap(repo, strings.ToLower(repo)),
		"no entry_id": swap(id+",", ""), "null entry_id": swap(id, `"entry_id":null`), "empty entry_id": swap(id, `"entry_id":""`),
		"entry_id v2": swap("v1:", "v2:"), "entry_id without version": swap("v1:", ""), "short entry_id": swap("v1:0a", "v1:"),
		"long entry_id": swap("v1:", "v1:0a"), "uppercase entry_id": swap("v1:0a", "v1:0A"), "line after entry_id": swap(walID, walID+`\n`),
		"no seq": swap(`"seq":7,`, ""), "null seq": swap(`"seq":7`, `"seq":null`), "seq 0": swap(`"seq":7`, `"seq":0`),
		"negative seq": swap(`"seq":7`, `"seq":-7`), "text seq": swap(`"seq":7`, `"seq":"7"`), "fraction seq": swap(`"seq":7`, `"seq":7.5`),
	}
	for _, m := range walReads {
		bodies := map[string]string{"no body": "", "data after": m.body(whole) + "{}"}
		for name, entry := range entries {
			bodies[name] = m.body(entry)
		}
		if m.name == "GetWALHead" {
			bodies["no list"], bodies["null list"] = "{}", `{"entries":null}`
			bodies["no entries"], bodies["two entries"] = m.body(""), m.body(whole+","+whole)
		} else {
			bodies["another seq"] = walJSON(t, 8)
		}
		for name, body := range bodies {
			c, _, n := serve(t, http.StatusOK, body, nil)
			if got, err := m.read(t.Context(), c); got != nil || err == nil || n.Load() != 1 {
				t.Errorf("%s: %s: got %+v, %v after %d requests, want only an error after one", m.name, name, got, err, n.Load())
			}
		}
	}
}

// Only a 200 is an answer, whatever its body holds, and no request is repeated.
func TestWALPositionStatus(t *testing.T) {
	for _, m := range walReads {
		for _, status := range []int{201, 203, 206, 302, 401, 403, 404, 429, 500, 503} {
			c, _, n := serve(t, status, m.body(walJSON(t, 7)), http.Header{"Location": {"/elsewhere"}})
			got, err := m.read(t.Context(), c)
			if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != status || got != nil || n.Load() != 1 {
				t.Errorf("%s: got %+v, %v after %d requests, want status %d after one", m.name, got, err, n.Load(), status)
			}
		}
	}

	c, _, n := serve(t, http.StatusOK, walJSON(t, 7), nil)
	_, entryErr := c.GetWALPosition(t.Context(), "acme", "..", 7)
	_, headErr := c.GetWALHead(t.Context(), "a/b", "app")
	if !errors.Is(entryErr, ErrName) || !errors.Is(headErr, ErrName) || n.Load() != 0 {
		t.Errorf("invalid names: %v and %v after %d requests, want ErrName after none", entryErr, headErr, n.Load())
	}
}

func TestWALPositionValid(t *testing.T) {
	whole := WALPosition{RepositoryID: walRepo, Seq: 1, EntryID: walID}
	if !whole.Valid() {
		t.Errorf("%+v isn't valid", whole)
	}
	for i, change := range []func(*WALPosition){
		func(p *WALPosition) { *p = WALPosition{} },
		func(p *WALPosition) { p.RepositoryID = "app" },
		func(p *WALPosition) { p.Seq = 0 },
		func(p *WALPosition) { p.EntryID = "v2" + walID[2:] },
	} {
		p := whole
		change(&p)
		if p.Valid() {
			t.Errorf("change %d: %+v is valid", i, p)
		}
	}
}

// FuzzWALPosition checks that both methods accept only a response with one entry, and
// return the valid position that its JSON holds.
func FuzzWALPosition(f *testing.F) {
	whole := walJSON(f, 7)
	for _, entry := range []string{
		whole, "", "null", "{}", "[]", whole[:len(whole)-1], whole + "{}", whole + "," + whole, walJSON(f, 8),
		strings.Replace(whole, "{", `{"seq":7,`, 1), strings.Replace(whole, `"seq":7`, `"seq":7.0`, 1),
		strings.Replace(whole, `"seq"`, `"Seq"`, 1), strings.Replace(whole, "v1:", "v2:", 1),
		strings.Replace(whole, walRepo, strings.ToLower(walRepo), 1), strings.Replace(whole, walID, walID+`\n`, 1),
	} {
		for _, m := range walReads {
			f.Add([]byte(m.body(entry)))
		}
	}
	f.Add([]byte(`{"entries":null}`))

	f.Fuzz(func(t *testing.T, body []byte) {
		c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: -1}, nil
		})})
		for _, m := range walReads {
			got, err := m.read(t.Context(), c)
			if err != nil {
				if got != nil {
					t.Fatalf("%s: got %+v with the error %v", m.name, got, err)
				}
				continue
			}

			entry := jsontext.Value(body)
			if m.name == "GetWALHead" {
				var list struct {
					Entries []jsontext.Value `json:"entries"`
				}
				if err := json.Unmarshal(body, &list); err != nil || len(list.Entries) != 1 {
					t.Fatalf("%s: accepted %d entries, %v", m.name, len(list.Entries), err)
				}
				entry = list.Entries[0]
			} else if got.Seq != 7 {
				t.Fatalf("%s: accepted seq %d, want 7", m.name, got.Seq)
			}
			var fields map[string]jsontext.Value
			var want WALPosition
			if err := errors.Join(json.Unmarshal(entry, &fields), json.Unmarshal(fields["repository_id"], &want.RepositoryID),
				json.Unmarshal(fields["seq"], &want.Seq), json.Unmarshal(fields["entry_id"], &want.EntryID)); err != nil {
				t.Fatalf("%s: accepted %q: %v", m.name, body, err)
			}
			if *got != want || !got.Valid() {
				t.Fatalf("%s: got %+v, want %+v and valid", m.name, got, want)
			}
		}
	})
}
