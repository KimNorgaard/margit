package storageapi_test

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/manifest"
)

// TestCheckedIndex swaps the offsets of two files in a cached index. git then
// returns each file's contents for the other without an error, until a check
// drops the index.
func TestCheckedIndex(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	id := e.repo("acme", "app", true)
	src := e.source(id)
	blobs := [2]string{src.blob("one"), src.blob("two")}
	src.push("refs/heads/main", src.commit(src.tree("100644 blob "+blobs[0]+"\ta", "100644 blob "+blobs[1]+"\tb")))

	var idx string
	if err := e.c.Read(t.Context(), id, read(t, e, id), func(_ context.Context, dir string, _ manifest.Snapshot) error {
		m, err := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.idx"))
		if err != nil || len(m) != 1 {
			t.Fatalf("indexes %v, %v", m, err)
		}
		idx = m[0]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(idx)
	if err != nil {
		t.Fatal(err)
	}

	// A version 2 index has an 8-byte header, 256 counts, and then for n
	// sorted objects their IDs, CRCs and 4-byte pack offsets.
	const ids = 8 + 256*4
	n := int(binary.BigEndian.Uint32(b[ids-4:]))
	var at [2]int
	for i := range n {
		for j, blob := range blobs {
			if hex.EncodeToString(b[ids+20*i:ids+20*i+20]) == blob {
				at[j] = ids + 24*n + 4*i
			}
		}
	}
	x, y := binary.BigEndian.Uint32(b[at[0]:]), binary.BigEndian.Uint32(b[at[1]:])
	binary.BigEndian.PutUint32(b[at[0]:], y)
	binary.BigEndian.PutUint32(b[at[1]:], x)
	if err := os.WriteFile(idx, b, 0o600); err != nil {
		t.Fatal(err)
	}

	get := func() string {
		t.Helper()
		r := e.do("GET", "/-/api/v1/repos/acme/app/blob/a", "", "")
		if r.status != http.StatusOK {
			t.Fatalf("status %d: %s", r.status, r.body)
		}
		return string(r.body)
	}
	if got := get(); got != "two" {
		t.Fatalf("the changed index gives %q, so this test checks nothing", got)
	}
	if err := e.c.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := get(); got != "one" {
		t.Fatalf("after the check, a is %q, want %q", got, "one")
	}
}
