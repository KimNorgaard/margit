package storageapi_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/margit/storageapi/v1"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// compacting is a store where reading one key first runs replace, as if
// compaction and GC replaced and deleted that object during a verify.
type compacting struct {
	*fake.Store
	key     string
	replace func()
}

func (s *compacting) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	if key == s.key && s.replace != nil {
		s.replace()
		s.replace = nil
	}
	return s.Store.Get(ctx, key, ifNoneMatch)
}

// verifyEnv is the repository of newWALEnv with two pushes that each add a
// pack, so it has eight entries, two checkpoints and two packs.
type verifyEnv struct {
	*walEnv
	st *compacting
}

func newVerifyEnv(t *testing.T) *verifyEnv {
	t.Helper()
	var st *compacting
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
		fs, ok := c.Store.(*fake.Store)
		if !ok {
			t.Fatal("the env's store isn't a fake")
		}
		st = &compacting{Store: fs}
		c.Store = st
	})
	v := &verifyEnv{walEnv: walOn(t, e), st: st}
	src := e.source(v.id)
	src.push("refs/heads/p1", src.commit(src.tree("100644 blob "+src.blob("one")+"\tf")))
	src.push("refs/heads/p2", src.commit(src.tree("100644 blob "+src.blob("two")+"\tf")))
	return v
}

func (v *verifyEnv) report(t *testing.T) *storageapiv1.VerifyReport {
	t.Helper()
	var rep storageapiv1.VerifyReport
	v.do("POST", "/-/api/v1/repos/acme/app/verify", "admin", "").decode(t, http.StatusOK, &rep)
	return &rep
}

func (v *verifyEnv) overwrite(t *testing.T, key string, b []byte) {
	t.Helper()
	o, err := v.s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = o.Body.Close()
	if _, err := v.s.Put(t.Context(), key, strings.NewReader(string(b)), int64(len(b)), objectstore.IfMatch(o.Version)); err != nil {
		t.Fatal(err)
	}
}

func (v *verifyEnv) putManifest(t *testing.T, m *margitv1.Manifest) {
	t.Helper()
	b, err := manifest.Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	v.overwrite(t, manifest.Key(v.id), b)
}

func problems(rep *storageapiv1.VerifyReport) []string {
	out := make([]string, 0, len(rep.GetProblems()))
	for _, p := range rep.GetProblems() {
		out = append(out, p.GetKey())
	}
	slices.Sort(out)
	return out
}

func TestVerifyClean(t *testing.T) {
	v := newVerifyEnv(t)
	m := read(t, v.env, v.id).Manifest
	var size uint64
	for _, p := range m.GetPacks() {
		size += p.GetData().GetSize() + p.GetIndex().GetSize()
	}
	rep := v.report(t)
	want := &storageapiv1.VerifyReport{Seq: 8, Entries: 8, Checkpoints: 2, Packs: 2, Bytes: size, Problems: []*storageapiv1.Problem{}}
	if len(m.GetPacks()) != 2 || !proto.Equal(rep, want) {
		t.Errorf("report %v, want %v", rep, want)
	}
}

// TestVerifyDamage damages one object of each kind in one repository. Each
// is reported, so verify goes on past a problem.
func TestVerifyDamage(t *testing.T) {
	v := newVerifyEnv(t)
	m := read(t, v.env, v.id).Manifest
	newer, err := checkpoint.Read(t.Context(), v.s, v.id, m.GetCheckpoint())
	if err != nil {
		t.Fatal(err)
	}
	entry7 := m.GetEntries()[len(m.GetEntries())-2].GetKey()
	v.overwrite(t, entry7, []byte("junk"))
	v.overwrite(t, newer.GetPrevious().GetKey(), []byte("junk"))
	data, index := m.GetPacks()[0].GetData(), m.GetPacks()[1].GetIndex()
	v.overwrite(t, data.GetKey(), make([]byte, data.GetSize()))
	if err := v.s.Delete(t.Context(), index.GetKey()); err != nil {
		t.Fatal(err)
	}
	// Verify reads one byte past the size, so a long object costs no more.
	long := m.GetPacks()[1].GetData()
	v.overwrite(t, long.GetKey(), make([]byte, long.GetSize()+100))
	// The manifest skips entry 6.
	m = proto.CloneOf(m)
	m.Entries = slices.Delete(m.GetEntries(), 1, 2)
	v.putManifest(t, m)

	rep := v.report(t)
	want := []string{data.GetKey(), index.GetKey(), long.GetKey(), entry7, manifest.Key(v.id), newer.GetPrevious().GetKey()}
	slices.Sort(want)
	if got := problems(rep); !slices.Equal(got, want) {
		t.Errorf("problems %q, want %q", got, want)
	}
	// Entries 8, 7, 5, 4 and 3 are read, and the damaged checkpoint hides 2
	// and 1.
	if rep.GetEntries() != 5 || rep.GetCheckpoints() != 1 || rep.GetPacks() != 2 {
		t.Errorf("report %v", rep)
	}
	for _, p := range rep.GetProblems() {
		if p.GetKey() == long.GetKey() && p.GetMessage() != fmt.Sprintf("has %d bytes, want %d", long.GetSize()+1, long.GetSize()) {
			t.Errorf("long pack: %q", p.GetMessage())
		}
	}
}

// TestVerifyZeroSeq has an entry key with sequence number 0 below entry 1.
func TestVerifyZeroSeq(t *testing.T) {
	v := newVerifyEnv(t)
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	m.Checkpoint = nil
	zero := proto.CloneOf(m.GetEntries()[0])
	zero.Key = "repos/" + v.id + "/wal/00000000000000000000-" + strings.SplitN(zero.GetKey(), "-", 2)[1]
	m.Entries = append([]*margitv1.ObjectRef{zero}, m.GetEntries()...)
	v.putManifest(t, m)
	rep := v.report(t)
	for _, p := range rep.GetProblems() {
		if strings.Contains(p.GetMessage(), "18446744073709551615") {
			t.Errorf("problem %v", p)
		}
	}
	if len(rep.GetProblems()) != 2 {
		t.Errorf("problems %v, want the zero entry and the chain ending above entry 4", rep.GetProblems())
	}
}

// TestVerifyManifestGone deletes the manifest while verify reads the packs,
// with one pack missing. Both are reported.
func TestVerifyManifestGone(t *testing.T) {
	v := newVerifyEnv(t)
	m := read(t, v.env, v.id).Manifest
	index := m.GetPacks()[1].GetIndex()
	if err := v.s.Delete(t.Context(), index.GetKey()); err != nil {
		t.Fatal(err)
	}
	v.st.key = index.GetKey()
	v.st.replace = func() {
		if err := v.s.Delete(t.Context(), manifest.Key(v.id)); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{index.GetKey(), manifest.Key(v.id)}
	slices.Sort(want)
	if got := problems(v.report(t)); !slices.Equal(got, want) {
		t.Errorf("problems %q, want %q", got, want)
	}
}

func TestVerifyChainEnds(t *testing.T) {
	v := newVerifyEnv(t)
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	m.Checkpoint = nil
	v.putManifest(t, m)
	rep := v.report(t)
	if got := problems(rep); !slices.Equal(got, []string{manifest.Key(v.id)}) || !strings.Contains(rep.GetProblems()[0].GetMessage(), "entry 4") {
		t.Errorf("problems %v, want the manifest's chain ending above entry 4", rep.GetProblems())
	}
}

func TestVerifyManifest(t *testing.T) {
	v := newVerifyEnv(t)
	v.overwrite(t, manifest.Key(v.id), []byte{0xff})
	if got := problems(v.report(t)); !slices.Equal(got, []string{manifest.Key(v.id)}) {
		t.Errorf("undecodable manifest: problems %q", got)
	}
	if err := v.s.Delete(t.Context(), manifest.Key(v.id)); err != nil {
		t.Fatal(err)
	}
	if got := problems(v.report(t)); !slices.Equal(got, []string{manifest.Key(v.id)}) {
		t.Errorf("missing manifest: problems %q", got)
	}
}

// TestVerifyReplacedPack has compaction replace a pack and GC delete it
// after verify read the manifest. The pack is skipped, not reported.
func TestVerifyReplacedPack(t *testing.T) {
	v := newVerifyEnv(t)
	m := read(t, v.env, v.id).Manifest
	gone := m.GetPacks()[0]
	v.st.key = gone.GetData().GetKey()
	v.st.replace = func() {
		after := proto.CloneOf(m)
		after.Packs = after.GetPacks()[1:]
		v.putManifest(t, after)
		for _, ref := range []*margitv1.ObjectRef{gone.GetData(), gone.GetIndex()} {
			if err := v.s.Delete(t.Context(), ref.GetKey()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if rep := v.report(t); len(rep.GetProblems()) != 0 || rep.GetPacks() != 2 {
		t.Errorf("report %v, want no problems", rep)
	}
}

// TestVerifyStoreError fails reads of each kind of object. The request
// fails, and nothing is reported as damage.
func TestVerifyStoreError(t *testing.T) {
	v := newVerifyEnv(t)
	m := read(t, v.env, v.id).Manifest
	for _, key := range []string{
		manifest.Key(v.id),
		m.GetEntries()[0].GetKey(),
		m.GetCheckpoint().GetKey(),
		m.GetPacks()[1].GetIndex().GetKey(),
	} {
		v.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Fail(errors.New("boom"))})
		if r := v.do("POST", "/-/api/v1/repos/acme/app/verify", "admin", ""); r.status != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500: %s", key, r.status, r.body)
		}
	}
}

func TestVerifyRefused(t *testing.T) {
	v := newVerifyEnv(t)
	for who, want := range map[string]int{"": http.StatusUnauthorized, "acmeadmin": http.StatusForbidden, "appadmin": http.StatusForbidden} {
		if r := v.do("POST", "/-/api/v1/repos/acme/app/verify", who, ""); r.status != want {
			t.Errorf("%q: status %d, want %d", who, r.status, want)
		}
	}
	if r := v.do("POST", "/-/api/v1/repos/acme/ghost/verify", "admin", ""); r.status != http.StatusNotFound {
		t.Errorf("missing repository: status %d, want 404", r.status)
	}
	if r := v.do("POST", "/-/api/v1/repos/acme/ghost/verify", "acmeadmin", ""); r.status != http.StatusForbidden {
		t.Errorf("missing repository without host:admin: status %d, want 403", r.status)
	}
}
