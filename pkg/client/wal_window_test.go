package client

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func walPage(entries ...string) string {
	return `{"entries":[` + strings.Join(entries, ",") + `]}`
}

func TestWALWindow(t *testing.T) {
	oid := strings.Repeat("a", 40)
	ref := []byte("refs/heads/\xff")
	push := walJSON(t, 3,
		storageapiv1.WALRefUpdate{Ref: "refs/heads/�", RefRaw: ref, NewOid: oid},
		storageapiv1.WALRefUpdate{Ref: "refs/tags/a", RefRaw: []byte("refs/tags/a"), OldOid: oid})
	other := `{"repository_id":"` + walRepo + `","seq":2,"entry_id":"` + walID + `"}`
	for _, tc := range []struct {
		limit        uint64
		suffix, body string
		want         int
	}{
		{1, "/3", push, 1},
		{2, "?cursor=4&limit=2", walPage(push, other), 2},
		{3, "?cursor=4&limit=3", walPage(push, other), 2},
	} {
		c, rec, n := serve(t, http.StatusOK, tc.body, nil)
		got, err := c.GetWALWindow(t.Context(), "acme", "app", WALWindow{walRepo, 3, tc.limit})
		if err != nil || len(got) != tc.want {
			t.Fatalf("limit %d: %v, %v", tc.limit, got, err)
		}
		if n.Load() != 1 || rec.method != http.MethodGet || rec.path != "/-/api/v1/repos/acme/app/wal"+tc.suffix || rec.auth != "Bearer mgt_x" {
			t.Fatalf("limit %d: %d calls, last %+v", tc.limit, n.Load(), rec)
		}
		if tc.want == 2 && (got[0].Seq != 2 || len(got[0].Updates) != 0) {
			t.Errorf("entry without a push: %+v", got[0])
		}
		last := got[len(got)-1]
		u := last.Updates
		if last.Seq != 3 || last.EntryID != walID || last.RepositoryID != walRepo || len(u) != 2 ||
			!bytes.Equal(u[0].RefRaw, ref) || u[0].OldOID != "" || u[0].NewOID != oid ||
			string(u[1].RefRaw) != "refs/tags/a" || u[1].OldOID != oid || u[1].NewOID != "" {
			t.Errorf("push: %+v", last)
		}
	}
}

func TestWALWindowRefused(t *testing.T) {
	c, _, n := serve(t, http.StatusOK, "", nil)
	for _, tc := range []struct {
		end   uint64
		limit uint64
	}{
		{0, 1}, {1, 2}, {2, 0}, {101, 101}, {math.MaxUint64, 2},
	} {
		if got, err := c.GetWALWindow(t.Context(), "acme", "app", WALWindow{walRepo, tc.end, tc.limit}); err == nil || got != nil {
			t.Errorf("%v: %v, %v", tc, got, err)
		}
	}
	if n.Load() != 0 {
		t.Fatal("invalid range reached storage")
	}
	entry := func(seq uint64) string {
		return walJSON(t, seq, storageapiv1.WALRefUpdate{RefRaw: []byte("refs/heads/a"), NewOid: strings.Repeat("a", 40)})
	}
	a, b := entry(3), entry(2)
	for name, body := range map[string]string{
		"empty":       walPage(),
		"gap":         walPage(a, entry(1)),
		"repeat":      walPage(a, a),
		"wrong end":   walPage(b),
		"extra":       walPage(a, b, entry(1)),
		"repository":  walPage(a, strings.Replace(b, walRepo, "01JF0000000000000000000002", 1)),
		"version":     walPage(a, strings.Replace(b, "v1:", "v2:", 1)),
		"null":        walPage(a, "null"),
		"missing old": walPage(a, strings.Replace(b, `"old_oid":""`, `"missing":""`, 1)),
		"invalid new": walPage(a, strings.Replace(b, strings.Repeat("a", 40), "abc", 1)),
		"null update": walPage(a, strings.Replace(b, `"updates":[`, `"updates":[null,`, 1)),
		"null push":   walPage(a, strings.Replace(b, `"push":`, `"push":null,"ignored":`, 1)),
		"empty push":  walPage(a, walJSON(t, 2)),
	} {
		c, _, _ := serve(t, http.StatusOK, body, nil)
		if got, err := c.GetWALWindow(t.Context(), "acme", "app", WALWindow{walRepo, 3, 2}); err == nil || got != nil {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
	for _, limit := range []uint64{1, 2} {
		c, _, _ := serve(t, http.StatusNotFound, `{}`, nil)
		got, err := c.GetWALWindow(t.Context(), "acme", "app", WALWindow{walRepo, 3, limit})
		if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != http.StatusNotFound || got != nil {
			t.Errorf("limit %d: %v, %v", limit, got, err)
		}
	}
}

func FuzzWALWindow(f *testing.F) {
	u := storageapiv1.WALRefUpdate{RefRaw: []byte("refs/heads/\xff"), NewOid: strings.Repeat("a", 40)}
	a, b := walJSON(f, 3, u), walJSON(f, 2, u)
	for _, s := range []string{a, walPage(a, b), walPage(a), walPage(a, a), walPage(a, "null"), walJSON(f, 3), strings.Replace(a, `"old_oid":""`, `"missing":""`, 1)} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: -1}, nil
		})})
		type entry struct {
			WALPosition
			Push struct {
				Updates []struct {
					RefRaw []byte `json:"ref_raw"`
					OldOID string `json:"old_oid"`
					NewOID string `json:"new_oid"`
				} `json:"updates"`
			} `json:"push"`
		}
		for _, limit := range []uint64{1, 2} {
			got, err := c.GetWALWindow(t.Context(), "acme", "app", WALWindow{walRepo, 3, limit})
			if err != nil {
				if got != nil {
					t.Fatal("partial result on error")
				}
				continue
			}
			var page struct {
				Entries []entry `json:"entries"`
			}
			if limit == 1 {
				page.Entries = make([]entry, 1)
				err = json.Unmarshal(body, &page.Entries[0])
			} else {
				err = json.Unmarshal(body, &page)
			}
			if err != nil || len(got) == 0 || uint64(len(got)) > limit || len(got) != len(page.Entries) {
				t.Fatalf("unexpected window: %v, %v", got, err)
			}
			for i, want := range page.Entries {
				v := got[len(got)-1-i]
				if !v.Valid() || v.RepositoryID != walRepo || v.Seq != 3-uint64(i) || v.WALPosition != want.WALPosition || len(v.Updates) != len(want.Push.Updates) {
					t.Fatal("position or update count changed")
				}
				for j, w := range want.Push.Updates {
					if x := v.Updates[j]; !bytes.Equal(x.RefRaw, w.RefRaw) || x.OldOID != w.OldOID || x.NewOID != w.NewOID {
						t.Fatal("update changed")
					}
				}
			}
		}
	})
}
