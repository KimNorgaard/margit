package objectstoretest

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
)

// listed collects List results as keys, with a trailing "(prefix)" marker on
// prefix entries.
func listed(t *testing.T, s Store, prefix, delimiter string) []string {
	t.Helper()
	var got []string
	for e, err := range s.List(t.Context(), prefix, delimiter) {
		if err != nil {
			t.Fatalf("List(%q, %q): %v", prefix, delimiter, err)
		}
		if e.IsPrefix {
			got = append(got, e.Key+" (prefix)")
			continue
		}
		if e.Version == "" || e.LastModified.IsZero() {
			t.Errorf("List entry %q has no version or LastModified: %+v", e.Key, e)
		}
		got = append(got, e.Key)
	}
	return got
}

func testList(t *testing.T, s Store) {
	t.Helper()
	// '-' sorts before '/', and '0' after it, so the prefix "a/" must land
	// between "a-c" and "a0".
	for _, k := range []string{"b", "a/2", "a0", "a/b/1", "a-c", "a/1"} {
		mustPut(t, s, k, k, objectstore.CreateOnly())
	}
	cases := []struct {
		prefix, delimiter string
		want              []string
	}{
		{"", "", []string{"a-c", "a/1", "a/2", "a/b/1", "a0", "b"}},
		{"a/", "", []string{"a/1", "a/2", "a/b/1"}},
		{"", "/", []string{"a-c", "a/ (prefix)", "a0", "b"}},
		{"a/", "/", []string{"a/1", "a/2", "a/b/ (prefix)"}},
		{"none/", "", nil},
	}
	for _, c := range cases {
		if got := listed(t, s, c.prefix, c.delimiter); !slices.Equal(got, c.want) {
			t.Errorf("List(%q, %q) = %q, want %q", c.prefix, c.delimiter, got, c.want)
		}
	}
	for e, err := range s.List(t.Context(), "a/1", "") {
		if err != nil {
			t.Fatal(err)
		}
		if e.Size != int64(len("a/1")) {
			t.Errorf("List entry %q has size %d, want %d", e.Key, e.Size, len("a/1"))
		}
	}
}

// testListPaging writes more keys than an S3 list page holds.
func testListPaging(t *testing.T, s Store) {
	t.Helper()
	const n = 1001
	want := make([]string, n)
	for i := range n {
		want[i] = fmt.Sprintf("page/%04d", i)
		mustPut(t, s, want[i], "x", objectstore.CreateOnly())
	}
	if got := listed(t, s, "page/", ""); !slices.Equal(got, want) {
		t.Errorf("List returned %d keys, want %d in order", len(got), n)
	}
	// Stopping inside the first page and at its last entry checks that an
	// implementation doesn't fetch and yield the next page after a break.
	for _, stop := range []int{1, 1000} {
		seen := 0
		for _, err := range s.List(t.Context(), "page/", "") {
			if err != nil {
				t.Fatal(err)
			}
			if seen++; seen == stop {
				break
			}
		}
		if seen != stop {
			t.Errorf("List yielded %d entries when stopped at %d", seen, stop)
		}
	}
}

func testDelete(t *testing.T, s Store) {
	t.Helper()
	mustPut(t, s, "k", "x", objectstore.CreateOnly())
	if err := s.Delete(t.Context(), "k"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	_, err := s.Get(t.Context(), "k", "")
	wantErr(t, "Get after Delete", err, objectstore.ErrNotFound)
	if got := listed(t, s, "", ""); len(got) != 0 {
		t.Errorf("List after Delete = %q, want nothing", got)
	}
	if err := s.Delete(t.Context(), "missing"); err != nil {
		t.Errorf("Delete on a missing key: %v", err)
	}
	mustPut(t, s, "k", "again", objectstore.CreateOnly())
}

func testBodies(t *testing.T, s Store) {
	t.Helper()
	mustPut(t, s, "empty", "", objectstore.CreateOnly())
	if body, _ := get(t, s, "empty"); body != "" {
		t.Errorf("empty body read back as %d bytes", len(body))
	}
	large := bytes.Repeat([]byte("0123456789abcdef"), 4<<20/16)
	if _, err := s.Put(t.Context(), "large", bytes.NewReader(large), int64(len(large)), objectstore.CreateOnly()); err != nil {
		t.Fatalf("Put 4 MiB: %v", err)
	}
	if body, _ := get(t, s, "large"); body != string(large) {
		t.Errorf("4 MiB body read back as %d different bytes", len(body))
	}
}

func testShortBody(t *testing.T, s Store) {
	t.Helper()
	_, err := s.Put(t.Context(), "k", bytes.NewReader([]byte("abc")), 10, objectstore.CreateOnly())
	wantErr(t, "Put with a body shorter than size", err, objectstore.ErrUnknownOutcome)
	_, err = s.Get(t.Context(), "k", "")
	wantErr(t, "Get after a short body", err, objectstore.ErrNotFound)
}
