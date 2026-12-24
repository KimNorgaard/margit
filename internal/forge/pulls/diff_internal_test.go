package pulls

import (
	"errors"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"testing"
)

// The limit counts decoded bytes, and each path has its own.
func TestReadFileQueryPathLimit(t *testing.T) {
	encoded := func(n int) string { return strings.Repeat("%E9", n) }
	for name, tt := range map[string]struct {
		query   string
		refused bool
	}{
		"both at the limit":  {"path=" + encoded(4096) + "&old_path=" + strings.Repeat("a", 4096), false},
		"path over it":       {"path=" + encoded(4097), true},
		"only path over":     {"path=" + encoded(4097) + "&old_path=a", true},
		"only old_path over": {"path=a&old_path=" + encoded(4097), true},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := readFileQuery(tt.query)
			if !tt.refused {
				if err != nil {
					t.Errorf("got %v, want the paths", err)
				}
				return
			}
			if ref, ok := errors.AsType[*refusal](err); !ok || ref.status != http.StatusUnprocessableEntity {
				t.Errorf("got %v, want a refusal with 422", err)
			}
		})
	}
}

// FuzzReadFileQuery checks that a query is either refused with 400 or 422, or
// gives the one path and the one old path it holds, both clean and within the
// limit.
func FuzzReadFileQuery(f *testing.F) {
	for _, seed := range []string{
		"", "path", "path=a", "path=a&path=b", "path=caf%E9&old_path=a+b", "path=a&old_path=", "path=a&old_path=a",
		"path=a&old_path=b&old_path=c", "path=../a", "path=a%2F%2Fb", "path=%00", "path=%zz", "path=a;old_path=b",
		"path=" + strings.Repeat("a", 4097),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, query string) {
		p, old, err := readFileQuery(query)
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
		if !slices.Equal(q["path"], []string{p}) || q.Has("old_path") != (old != "") || old != "" && !slices.Equal(q["old_path"], []string{old}) || p == old {
			t.Fatalf("%q: path %q, old path %q", query, p, old)
		}
		for _, name := range []string{p, old} {
			if name != "" && path.Clean("/"+name) != "/"+name || strings.Contains(name, "\x00") || len(name) > 4096 {
				t.Fatalf("%q: accepted %q", query, name)
			}
		}
	})
}
