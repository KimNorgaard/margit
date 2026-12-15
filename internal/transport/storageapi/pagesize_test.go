package storageapi_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// maxPage is the server's bound on the data behind one response.
const maxPage = 8 << 20

// commitMessage writes a commit whose message is size bytes long.
func (s *source) commitMessage(tree string, size int, parents ...string) string {
	args := make([]string, 0, 2+2*len(parents))
	args = append(args, "commit-tree", tree)
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return s.git(strings.NewReader(strings.Repeat("m", size)), args...)
}

func TestTreeBytes(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	src := e.source(e.repo("acme", "app", false))
	blob := src.blob("x")
	lines := make([]string, 3000)
	for i := range lines {
		lines[i] = fmt.Sprintf("100644 blob %s\t%04d%s", blob, i, strings.Repeat("n", 4000))
	}
	src.push("refs/heads/main", src.commit(src.tree(lines...)))
	var tree storageapiv1.Tree
	e.do("GET", "/-/api/v1/repos/acme/app/tree", "appreader", "").decode(t, http.StatusOK, &tree)
	size := 0
	for i, en := range tree.Entries {
		if len(en.Name) != 4004 || !strings.HasPrefix(en.Name, fmt.Sprintf("%04d", i)) {
			t.Fatalf("entry %d is cut or out of order: %d bytes", i, len(en.Name))
		}
		size += len(en.Name)
	}
	if !tree.Truncated || size > maxPage || size < maxPage*9/10 {
		t.Errorf("%d entries with %d bytes of names, truncated %v, want just under %d", len(tree.Entries), size, tree.Truncated, maxPage)
	}
}

// A page of commits ends before its messages pass the bound, and the next one
// goes on from there. A commit past the bound on its own is refused.
func TestCommitBytes(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	src := e.source(e.repo("acme", "app", false))
	tree := src.tree("100644 blob " + src.blob("x") + "\tx")
	base := src.commit(tree)
	want := make([]string, 0, 6)
	want = append(want, base)
	head := base
	for range 5 {
		head = src.commitMessage(tree, 3<<20, head)
		want = append(want, head)
	}
	slices.Reverse(want)
	src.push("refs/heads/main", head)

	var got []string
	var sizes []int
	for path := "/-/api/v1/repos/acme/app/commits?limit=100"; path != ""; {
		if len(sizes) == 5 {
			t.Fatal("too many pages")
		}
		r := e.do("GET", path, "appreader", "")
		var list storageapiv1.CommitList
		r.decode(t, http.StatusOK, &list)
		for _, c := range list.Commits {
			got = append(got, c.Oid)
		}
		sizes = append(sizes, len(list.Commits))
		path = nextLink(t, r)
	}
	if !slices.Equal(got, want) || !slices.Equal(sizes, []int{2, 2, 2}) {
		t.Errorf("got %d commits in pages of %v, want all %d in pages of 2", len(got), sizes, len(want))
	}

	var cmp storageapiv1.Comparison
	e.do("GET", "/-/api/v1/repos/acme/app/compare?base="+base+"&head="+head, "appreader", "").decode(t, http.StatusOK, &cmp)
	if len(cmp.Commits) != 2 || cmp.AheadBy != 5 || !cmp.Truncated {
		t.Errorf("compare: %d commits, ahead %d, truncated %v, want 2 of 5", len(cmp.Commits), cmp.AheadBy, cmp.Truncated)
	}

	huge := src.commitMessage(tree, maxPage+1, head)
	src.push("refs/heads/main", huge)
	for _, path := range []string{"/commits", "/commits/" + huge} {
		if r := e.do("GET", "/-/api/v1/repos/acme/app"+path, "appreader", ""); r.status != http.StatusUnprocessableEntity {
			t.Errorf("%s with a commit past the bound: status %d, want 422", path, r.status)
		}
	}
	if r := e.do("GET", "/-/api/v1/repos/acme/app/commits?ref="+head, "appreader", ""); r.status != http.StatusOK {
		t.Errorf("log below the large commit: status %d, want 200", r.status)
	}
}

// A page of WAL entries ends before their size passes the bound.
func TestWALBytes(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	id := e.repo("acme", "app", false)

	// Each push stays under the manifest's 2 MiB cap, because a delete
	// follows every create.
	const oid = "1111111111111111111111111111111111111111"
	updates := make([]*margitv1.RefUpdate, 450)
	for i := range 10 {
		for j := range updates {
			u := &margitv1.RefUpdate{Ref: fmt.Appendf(nil, "refs/heads/%03d%s", j, strings.Repeat("r", 4000)), NewOid: oid}
			if i%2 == 1 {
				u.OldOid, u.NewOid = oid, ""
			}
			updates[j] = u
		}
		if _, err := e.w.Push(t.Context(), wal.Actor{}, id, read(t, e, id), updates, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	head := read(t, e, id).Manifest.GetSeq()

	var seqs []uint64
	pages := 0
	for path := "/-/api/v1/repos/acme/app/wal?limit=100"; path != ""; pages++ {
		if pages == 5 {
			t.Fatal("too many pages")
		}
		r := e.do("GET", path, "appreader", "")
		var list storageapiv1.WALEntryList
		r.decode(t, http.StatusOK, &list)
		for _, en := range list.Entries {
			seqs = append(seqs, en.Seq)
		}
		path = nextLink(t, r)
	}
	for i, s := range seqs {
		if s != head-uint64(i) {
			t.Fatalf("seqs %v, want %d down to 1", seqs, head)
		}
	}
	if uint64(len(seqs)) != head || pages != 3 {
		t.Errorf("%d entries in %d pages, want %d in 3", len(seqs), pages, head)
	}
}
