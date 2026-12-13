package storageapi_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/margit/storageapi/v1"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// walEnv is acme/app, public, with six entries: entries 1 and 2 in the first
// checkpoint, 3 and 4 in the second, and 5 and 6 in the manifest.
type walEnv struct {
	*env
	id string
}

func newWALEnv(t *testing.T) *walEnv {
	t.Helper()
	return walOn(t, newEnv(t, builtin.New()))
}

// walOn builds the repository of newWALEnv in e.
func walOn(t *testing.T, e *env) *walEnv {
	t.Helper()
	e.org("acme")
	id := e.repo("acme", "app", true) // 1 create, 2 visibility
	c := compact.New(e.s, t.TempDir(), time.Now)
	if _, err := c.Compact(t.Context(), id, 2); err != nil {
		t.Fatal(err)
	}
	pushRefs(t, e, id, "refs/heads/main", "refs/heads/x\xff") // 3
	snap := read(t, e, id)
	actor := wal.Actor{Subject: "serviceaccount:ci", TokenID: "01JF0000000000000000000009", RequestID: "01JF000000000000000000000R"}
	if _, err := e.w.SetDefaultBranch(t.Context(), actor, id, snap, []byte("refs/heads/x\xff")); err != nil { // 4
		t.Fatal(err)
	}
	if _, err := c.Compact(t.Context(), id, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, id, read(t, e, id), margitv1.Visibility_VISIBILITY_PRIVATE); err != nil { // 5
		t.Fatal(err)
	}
	if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, id, read(t, e, id), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil { // 6
		t.Fatal(err)
	}
	snap = read(t, e, id)
	if n := len(snap.Manifest.GetEntries()); n != 2 || snap.Manifest.GetCheckpoint() == nil {
		t.Fatalf("manifest holds %d entries and checkpoint %v, want 2 and one", n, snap.Manifest.GetCheckpoint())
	}
	return &walEnv{env: e, id: id}
}

func read(t *testing.T, e *env, id string) manifest.Snapshot {
	t.Helper()
	snap, err := manifest.Read(t.Context(), e.s, id)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestListWAL(t *testing.T) {
	e := newWALEnv(t)
	var got []*storageapiv1.WALEntry
	var sizes []int
	path := "/-/api/v1/repos/acme/app/wal?limit=2"
	for path != "" {
		if len(sizes) == 4 {
			t.Fatal("too many pages")
		}
		r := e.do("GET", path, "appreader", "")
		var list storageapiv1.WALEntryList
		r.decode(t, http.StatusOK, &list)
		got = append(got, list.GetEntries()...)
		sizes = append(sizes, len(list.GetEntries()))
		path = nextLink(t, r)
	}
	seqs := make([]uint64, 0, len(got))
	for _, en := range got {
		seqs = append(seqs, en.GetSeq())
	}
	if !slices.Equal(seqs, []uint64{6, 5, 4, 3, 2, 1}) || !slices.Equal(sizes, []int{2, 2, 2}) {
		t.Fatalf("seqs %v in pages %v, want 6 to 1 in pages of 2", seqs, sizes)
	}

	if b := got[5].GetCreateRepository(); b.GetOrg() != "acme" || b.GetName() != "app" || b.GetDefaultBranch() != "refs/heads/main" {
		t.Errorf("entry 1 = %v", got[5])
	}
	if b := got[4].GetSetVisibility(); b.GetOld() != "private" || b.GetNew() != "public" {
		t.Errorf("entry 2 = %v", got[4])
	}
	u := got[3].GetPush().GetUpdates()
	if len(u) != 2 || u[1].GetRef() != "refs/heads/x�" || string(u[1].GetRefRaw()) != "refs/heads/x\xff" || u[1].GetOldOid() != "" || u[1].GetNewOid() != strings.Repeat("b", 40) {
		t.Errorf("entry 3 = %v", got[3])
	}
	en := got[2]
	if b := en.GetSetDefaultBranch(); b.GetOld() != "refs/heads/main" || b.GetNew() != "refs/heads/x�" ||
		en.GetActor() != "serviceaccount:ci" || en.GetActorTokenId() != "01JF0000000000000000000009" || en.GetRequestId() != "01JF000000000000000000000R" {
		t.Errorf("entry 4 = %v", en)
	}
	for _, en := range got {
		if len(en.GetKeyIds()) != 2 || en.GetTime() == nil || en.GetTime().AsTime().IsZero() {
			t.Errorf("entry %d has keys %v and time %v", en.GetSeq(), en.GetKeyIds(), en.GetTime())
		}
	}

	var one storageapiv1.WALEntry
	e.do("GET", "/-/api/v1/repos/acme/app/wal/3", "appreader", "").decode(t, http.StatusOK, &one)
	if one.GetSeq() != 3 || one.GetPush() == nil {
		t.Errorf("entry 3 = %v", &one)
	}
}

func TestWALRefused(t *testing.T) {
	e := newWALEnv(t)
	for path, want := range map[string]int{
		"/wal/0":        http.StatusNotFound,
		"/wal/7":        http.StatusNotFound,
		"/wal/x":        http.StatusNotFound,
		"/wal?cursor=0": http.StatusUnprocessableEntity,
		"/wal?cursor=7": http.StatusUnprocessableEntity,
		"/wal?cursor=x": http.StatusUnprocessableEntity,
		"/wal?limit=0":  http.StatusUnprocessableEntity,
		"/wal?cursor=1": http.StatusOK,
		"/wal?cursor=4": http.StatusOK,
	} {
		if r := e.do("GET", "/-/api/v1/repos/acme/app"+path, "appreader", ""); r.status != want {
			t.Errorf("%s: status %d, want %d: %s", path, r.status, want, r.body)
		}
	}
	// The repository is public, but entries name who acted.
	for _, path := range []string{"/wal", "/wal/1", "/wal/99"} {
		if r := e.do("GET", "/-/api/v1/repos/acme/app"+path, "", ""); r.status != http.StatusUnauthorized {
			t.Errorf("anonymous %s: status %d, want 401", path, r.status)
		}
	}
	if r := e.do("GET", "/-/api/v1/repos/acme/ghost/wal", "", ""); r.status != http.StatusUnauthorized {
		t.Errorf("anonymous on a missing repository: status %d, want 401", r.status)
	}
	if r := e.do("GET", "/-/api/v1/repos/acme/app/wal", "other", ""); r.status != http.StatusOK {
		// other may read a public repository like anyone signed in.
		t.Errorf("other: status %d, want 200", r.status)
	}
	e.repo("acme", "secret", false)
	for _, path := range []string{"/wal", "/wal/1"} {
		if r := e.do("GET", "/-/api/v1/repos/acme/secret"+path, "other", ""); r.status != http.StatusForbidden {
			t.Errorf("other on a private repository %s: status %d, want 403", path, r.status)
		}
	}
}

// TestWALDamage has a WAL entry that doesn't match its descriptor, and a
// manifest whose chain stops short. Both fail the request.
func TestWALDamage(t *testing.T) {
	e := newWALEnv(t)
	snap := read(t, e.env, e.id)
	key := snap.Manifest.GetEntries()[0].GetKey()
	o, err := e.s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = o.Body.Close()
	if _, err := e.s.Put(t.Context(), key, strings.NewReader("junk"), 4, objectstore.IfMatch(o.Version)); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/wal", "/wal/5"} {
		if r := e.do("GET", "/-/api/v1/repos/acme/app"+path, "appreader", ""); r.status != http.StatusInternalServerError {
			t.Errorf("%s with a damaged entry: status %d, want 500", path, r.status)
		}
	}
	if r := e.do("GET", "/-/api/v1/repos/acme/app/wal/6", "appreader", ""); r.status != http.StatusOK {
		t.Errorf("an undamaged entry: status %d, want 200", r.status)
	}

	newer, err := checkpoint.Read(t.Context(), e.s, e.id, snap.Manifest.GetCheckpoint())
	if err != nil {
		t.Fatal(err)
	}
	version := snap.Version
	for name, c := range map[string]struct {
		damage func(m *margitv1.Manifest)
		paths  []string
	}{
		// Pages that start below the gap and above it both fail.
		"a chain without entries 3 and 4": {
			func(m *margitv1.Manifest) { m.Checkpoint = newer.GetPrevious() },
			[]string{"/wal?cursor=5&limit=1", "/wal/4", "/wal/2", "/wal?cursor=3"},
		},
		"a chain without entries 1 to 4": {
			func(m *margitv1.Manifest) { m.Checkpoint = nil },
			[]string{"/wal/4"},
		},
		"a manifest listing entry 6 twice": {
			func(m *margitv1.Manifest) { m.Entries = append(m.Entries, m.GetEntries()[1]) },
			[]string{"/wal", "/wal/1"},
		},
	} {
		m := proto.CloneOf(snap.Manifest)
		c.damage(m)
		b, err := manifest.Encode(m)
		if err != nil {
			t.Fatal(err)
		}
		version, err = e.s.Put(t.Context(), manifest.Key(e.id), strings.NewReader(string(b)), int64(len(b)), objectstore.IfMatch(version))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range c.paths {
			if r := e.do("GET", "/-/api/v1/repos/acme/app"+path, "appreader", ""); r.status != http.StatusInternalServerError {
				t.Errorf("%s on %s: status %d, want 500: %s", path, name, r.status, r.body)
			}
		}
	}
}
