package gc_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"google.golang.org/protobuf/proto"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// hidden is a store whose List leaves out some keys.
type hidden struct {
	*fake.Store
	hide map[string]bool

	// cut is a prefix whose listing fails after its first entry.
	cut string

	// cutEnd is a prefix whose listing fails after its last entry.
	cutEnd string

	// undated are keys that List returns without a LastModified.
	undated map[string]bool

	onList func(prefix string)
	onGet  func(key string)
	onPut  func(key string)

	// onDelete runs before each Delete.
	onDelete func(key string)
}

func (h *hidden) Delete(ctx context.Context, key string) error {
	if h.onDelete != nil {
		h.onDelete(key)
	}
	return h.Store.Delete(ctx, key)
}

func (h *hidden) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	if h.onGet != nil {
		h.onGet(key)
	}
	return h.Store.Get(ctx, key, ifNoneMatch)
}

func (h *hidden) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if h.onPut != nil {
		h.onPut(key)
	}
	return h.Store.Put(ctx, key, body, size, cond)
}

func (h *hidden) List(ctx context.Context, prefix, delimiter string) iter.Seq2[objectstore.Entry, error] {
	return func(yield func(objectstore.Entry, error) bool) {
		if h.onList != nil {
			h.onList(prefix)
		}
		for e, err := range h.Store.List(ctx, prefix, delimiter) {
			if h.hide[e.Key] {
				continue
			}
			if h.undated[e.Key] {
				e.LastModified = time.Time{}
			}
			if !yield(e, err) {
				return
			}
			if prefix == h.cut {
				yield(objectstore.Entry{}, errors.New("boom"))
				return
			}
		}
		if prefix == h.cutEnd {
			yield(objectstore.Entry{}, errors.New("boom"))
		}
	}
}

type env struct {
	t     *testing.T
	clock *clock
	s     *hidden
}

func newEnv(t *testing.T) *env {
	t.Helper()
	c := &clock{t: time.Now()}
	return &env{t: t, clock: c, s: &hidden{Store: fake.New(c.now), hide: map[string]bool{}, undated: map[string]bool{}}}
}

// put writes b at key and returns its ObjectRef.
func (e *env) put(key string, b []byte) *margitv1.ObjectRef {
	e.t.Helper()
	if _, err := e.s.Put(e.t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		e.t.Fatal(err)
	}
	sum := sha512.Sum384(b)
	return &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
}

func (e *env) id() string { return ulid.New(e.clock.now()) }

func (e *env) pack(repo string) *margitv1.Pack {
	id := e.id()
	return &margitv1.Pack{
		Data:  e.put("repos/"+repo+"/packs/"+id+".pack", []byte("pack")),
		Index: e.put("repos/"+repo+"/packs/"+id+".idx", []byte("idx")),
	}
}

func (e *env) entry(repo string, seq int) *margitv1.ObjectRef {
	return e.put("repos/"+repo+"/wal/"+strings.Repeat("0", 19)+string(rune('0'+seq))+"-"+e.id(), []byte("entry"))
}

func (e *env) checkpoint(repo string, entries []*margitv1.ObjectRef, replaced []*margitv1.Pack, previous *margitv1.ObjectRef) *margitv1.ObjectRef {
	e.t.Helper()
	b, err := checkpoint.Encode(&margitv1.Checkpoint{SchemaVersion: checkpoint.SchemaVersion, RepoId: repo, Entries: entries, Replaced: replaced, Previous: previous})
	if err != nil {
		e.t.Fatal(err)
	}
	return e.put(checkpoint.Key(repo, e.id()), b)
}

func (e *env) manifest(repo string, m *margitv1.Manifest) {
	e.t.Helper()
	m.SchemaVersion, m.DefaultBranch = manifest.SchemaVersion, []byte("refs/heads/main")
	b, err := manifest.Encode(repo, m)
	if err != nil {
		e.t.Fatal(err)
	}
	e.put(manifest.Key(repo), b)
}

func (e *env) claim(repo, id string) {
	e.t.Helper()
	b, err := names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, RepoId: id})
	if err != nil {
		e.t.Fatal(err)
	}
	e.put(names.Key("acme", repo), b)
}

func (e *env) keys() map[string]bool {
	e.t.Helper()
	keys := map[string]bool{}
	for o, err := range e.s.Store.List(e.t.Context(), "", "") {
		if err != nil {
			e.t.Fatal(err)
		}
		keys[o.Key] = true
	}
	return keys
}

func (e *env) run() error {
	return gc.New(e.s, e.clock.now, slog.New(slog.DiscardHandler)).Run(e.t.Context())
}

// check runs GC and compares the deleted keys with want.
func (e *env) check(want ...string) {
	e.t.Helper()
	before := e.keys()
	if err := e.run(); err != nil {
		e.t.Fatalf("Run: %v", err)
	}
	after := e.keys()
	var got []string
	for k := range before {
		if !after[k] {
			got = append(got, k)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		e.t.Fatalf("deleted %q\nwant %q", got, want)
	}
}

// TestRun checks each row of the deletion table, and that GC leaves alone
// what it doesn't recognize or must never delete.
func TestRun(t *testing.T) {
	e := newEnv(t)
	named, quiet, noSchema, broken, unnamed, youngUnnamed := e.id(), e.id(), e.id(), e.id(), e.id(), e.id()

	// Everything below until the clock moves is older than the window.
	livePack := e.pack(named)
	replacedOld := e.pack(named)
	replacedYoung := e.pack(named)
	orphanPack := e.pack(named)
	liveEntry := e.entry(named, 3)
	folded := e.entry(named, 1)
	committed := e.entry(named, 2)
	orphanEntry := e.entry(named, 2)
	aboveSeq := e.entry(named, 4)
	offChain := e.checkpoint(named, nil, nil, nil)
	first := e.checkpoint(named, []*margitv1.ObjectRef{folded, committed}, []*margitv1.Pack{replacedOld}, nil)
	e.put("repos/"+named+"/unknown", []byte("x"))
	e.put("repos/"+named+"/packs/not-a-ulid.pack", []byte("x"))
	e.put("repos/"+named+"/wal/1-"+e.id(), []byte("x"))
	e.put("repos/"+named+"/wal/"+strings.Repeat("x", 20)+"-"+e.id(), []byte("x"))
	e.put("repos/"+named+"/wal/"+strings.Repeat("0", 20)+"-not-a-ulid", []byte("x"))

	// A named repository's manifest is contended, however old.
	e.manifest(quiet, &margitv1.Manifest{Seq: 1})

	b, err := proto.Marshal(&margitv1.Manifest{SchemaVersion: manifest.AutomaticSchemaVersion + 1})
	if err != nil {
		t.Fatal(err)
	}
	e.put(manifest.Key(noSchema), b)
	noSchemaOrphan := e.pack(noSchema)
	brokenOrphan := e.pack(broken)
	ref := e.checkpoint(broken, nil, nil, nil)
	ref.Sha384 = make([]byte, 48)
	e.manifest(broken, &margitv1.Manifest{Seq: 1, Checkpoint: ref})

	e.manifest(unnamed, &margitv1.Manifest{Seq: 1})
	unnamedPack := e.pack(unnamed)
	e.put("repos/"+unnamed+"/unknown", []byte("x"))
	e.manifest(youngUnnamed, &margitv1.Manifest{Seq: 1})

	oldProbe := "probe/" + strings.Repeat("ab", 16)
	e.put(oldProbe, []byte("x"))
	e.put("probe/xyz", []byte("x"))
	e.put("compat/statuses/"+named+"/"+strings.Repeat("a", 40), []byte("x"))
	for _, k := range []string{"audit/" + e.id(), "orgs/acme/org", "auth/signing-keys", "auth/revocations", "events/lease", "events/cursors/" + named, "maintenance/lease", "repos/not-a-ulid/manifest"} {
		e.put(k, []byte("x"))
	}
	e.claim("named", named)
	e.claim("quiet", quiet)
	e.claim("noschema", noSchema)
	e.claim("broken", broken)

	e.clock.add(gc.Retention + time.Second)
	e.put("repos/"+youngUnnamed+"/packs/"+e.id()+".pack", []byte("young"))
	e.pack(named)
	e.put("probe/"+strings.Repeat("cd", 16), []byte("x"))
	second := e.checkpoint(named, nil, []*margitv1.Pack{replacedYoung}, first)
	e.manifest(named, &margitv1.Manifest{Seq: 3, Packs: []*margitv1.Pack{livePack}, Entries: []*margitv1.ObjectRef{liveEntry}, Checkpoint: second})

	e.check(
		replacedOld.GetData().GetKey(), replacedOld.GetIndex().GetKey(),
		orphanPack.GetData().GetKey(), orphanPack.GetIndex().GetKey(),
		orphanEntry.GetKey(), aboveSeq.GetKey(),
		offChain.GetKey(),
		manifest.Key(unnamed), unnamedPack.GetData().GetKey(), unnamedPack.GetIndex().GetKey(),
		oldProbe,
	)
	if !e.keys()[noSchemaOrphan.GetData().GetKey()] || !e.keys()[brokenOrphan.GetData().GetKey()] {
		t.Fatal("GC deleted from a repository whose manifest or chain it couldn't read")
	}
}

// TestUncheckedManifest checks that GC deletes nothing in a repository whose
// manifest has no checksum or a wrong one, because it may miss a pack.
func TestUncheckedManifest(t *testing.T) {
	e := newEnv(t)
	old, corrupt, checked := e.id(), e.id(), e.id()
	e.pack(old)
	e.pack(corrupt)
	orphan := e.pack(checked)
	m := &margitv1.Manifest{Seq: 1, SchemaVersion: 1, DefaultBranch: []byte("refs/heads/main")}
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	e.put(manifest.Key(old), b)
	if b, err = manifest.Encode(corrupt, m); err != nil {
		t.Fatal(err)
	}
	b[len(b)-1] ^= 1
	e.put(manifest.Key(corrupt), b)
	e.manifest(checked, &margitv1.Manifest{Seq: 1})
	for _, id := range []string{old, corrupt, checked} {
		e.claim(strings.ToLower(id), id)
	}
	e.clock.add(gc.Retention + time.Second)
	e.check(orphan.GetData().GetKey(), orphan.GetIndex().GetKey())
}

// TestUnreadableClaim checks that a claim that fails to read stops every
// unnamed deletion, but not the work on named repositories.
func TestUnreadableClaim(t *testing.T) {
	e := newEnv(t)
	named, unnamed := e.id(), e.id()
	orphan := e.pack(named)
	e.manifest(named, &margitv1.Manifest{Seq: 1})
	e.manifest(unnamed, &margitv1.Manifest{Seq: 1})
	e.claim("named", named)
	e.put(names.Key("acme", "bad"), []byte("not a claim"))
	e.clock.add(gc.Retention + time.Second)

	e.check(orphan.GetData().GetKey(), orphan.GetIndex().GetKey())
}

// A shutdown or a lost lease isn't a damaged repository, which an ERROR means.
func TestCanceledLogsNoErrors(t *testing.T) {
	for _, key := range []string{"names/", "/manifest"} {
		t.Run(key, func(t *testing.T) {
			e := newEnv(t)
			for i := range 5 {
				id := e.id()
				e.manifest(id, &margitv1.Manifest{Seq: 1})
				e.claim(fmt.Sprint("r", i), id)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reads := 0
			e.s.onGet = func(k string) {
				if strings.Contains(k, key) {
					reads++
					cancel()
				}
			}
			var log bytes.Buffer
			err := gc.New(e.s, e.clock.now, slog.New(slog.NewTextHandler(&log, nil))).Run(ctx)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Run = %v, want context.Canceled", err)
			}
			if reads != 1 || strings.Contains(log.String(), "level=ERROR") {
				t.Errorf("%d reads, log %s, want one read and no ERROR", reads, log.String())
			}
		})
	}
}

func TestCanceledStopsDeleting(t *testing.T) {
	e := newEnv(t)
	id := e.id()
	e.manifest(id, &margitv1.Manifest{Seq: 1})
	for range 5 {
		e.pack(id)
	}
	e.clock.add(gc.Retention + time.Hour)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deletes := 0
	e.s.onDelete = func(string) {
		deletes++
		cancel()
	}
	if err := gc.New(e.s, e.clock.now, slog.New(slog.DiscardHandler)).Run(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want context.Canceled", err)
	}
	if deletes != 1 {
		t.Errorf("%d deletes, want 1", deletes)
	}
}

// TestNamesListFails checks that a failed listing of names/ stops every
// unnamed deletion and is reported.
func TestNamesListFails(t *testing.T) {
	e := newEnv(t)
	unnamed := e.id()
	e.manifest(unnamed, &margitv1.Manifest{Seq: 1})
	e.clock.add(gc.Retention + time.Second)
	e.s.Add(fake.Rule{Op: fake.OpList, Key: "names/", Fault: fake.Fail(errors.New("boom"))})
	if err := e.run(); err == nil {
		t.Fatal("Run succeeded with names/ unlisted")
	}
	if !e.keys()[manifest.Key(unnamed)] {
		t.Fatal("GC deleted an unnamed repository without a full list of claims")
	}
}

// TestFlippedClaim flips each bit of a claim. Where it then names another
// repository, GC must not delete the one it named before.
func TestFlippedClaim(t *testing.T) {
	id := ulid.New(time.Now())
	good, err := names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, RepoId: id})
	if err != nil {
		t.Fatal(err)
	}
	others := 0
	for i := range len(good) * 8 {
		b := bytes.Clone(good)
		b[i/8] ^= 1 << (i % 8)
		if c, err := names.Decode(b); err != nil || c.GetRepoId() == id {
			continue
		}
		others++
		e := newEnv(t)
		healthy, unnamed := e.id(), e.id()
		e.manifest(id, &margitv1.Manifest{Seq: 1, Packs: []*margitv1.Pack{e.pack(id)}})
		e.manifest(healthy, &margitv1.Manifest{Seq: 1})
		orphan := e.pack(healthy)
		e.manifest(unnamed, &margitv1.Manifest{Seq: 1})
		e.claim("healthy", healthy)
		e.put(names.Key("acme", "flipped"), b)
		e.clock.add(gc.Retention + time.Second)
		e.check(orphan.GetData().GetKey(), orphan.GetIndex().GetKey())
	}
	if others == 0 {
		t.Fatal("no flip names another repository, so this test checks nothing")
	}
}

// TestDuplicateClaims checks that two claims for one repository stop every
// unnamed deletion, because one of them may be damaged.
func TestDuplicateClaims(t *testing.T) {
	e := newEnv(t)
	named, unnamed := e.id(), e.id()
	orphan := e.pack(named)
	e.manifest(named, &margitv1.Manifest{Seq: 1})
	e.manifest(unnamed, &margitv1.Manifest{Seq: 1})
	e.claim("one", named)
	e.claim("two", named)
	e.clock.add(gc.Retention + time.Second)
	e.check(orphan.GetData().GetKey(), orphan.GetIndex().GetKey())
}

// TestDamagedClaimsLogged checks that one run logs every damaged claim, so an
// operator can repair them all at once.
func TestDamagedClaimsLogged(t *testing.T) {
	e := newEnv(t)
	named := e.id()
	e.manifest(named, &margitv1.Manifest{Seq: 1})
	e.claim("one", named)
	e.claim("two", named)
	e.claim("missing", e.id())
	e.put(names.Key("acme", "unreadable"), []byte("not a claim"))
	var log bytes.Buffer
	if err := gc.New(e.s, e.clock.now, slog.New(slog.NewTextHandler(&log, nil))).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"one", "two", "missing", "unreadable"} {
		if !strings.Contains(log.String(), names.Key("acme", repo)) {
			t.Errorf("the log doesn't name the claim of %s:\n%s", repo, log.String())
		}
	}
}

// TestRepositoriesListFails checks that a listing of repos/ that fails partway
// stops every unnamed deletion, is reported, and blames no claim.
func TestRepositoriesListFails(t *testing.T) {
	e := newEnv(t)
	unnamed := e.id()
	e.clock.add(time.Second)
	named := e.id()
	e.manifest(unnamed, &margitv1.Manifest{Seq: 1})
	e.manifest(named, &margitv1.Manifest{Seq: 1})
	e.claim("named", named)
	e.clock.add(gc.Retention + time.Second)

	e.s.cut = "repos/"
	var log bytes.Buffer
	if err := gc.New(e.s, e.clock.now, slog.New(slog.NewTextHandler(&log, nil))).Run(t.Context()); err == nil {
		t.Fatal("Run succeeded with repos/ listed in part")
	}
	if !e.keys()[manifest.Key(unnamed)] {
		t.Fatal("GC deleted an unnamed repository without a full list of repositories")
	}
	if log.Len() > 0 {
		t.Fatalf("GC logged %s", log.String())
	}
	e.s.cut = ""
	e.check(manifest.Key(unnamed))
}

// TestCheckpointMissingFromListing checks that packs replaced by a chain
// checkpoint that the listing leaves out stay, because the checkpoint counts
// as younger than the window.
func TestCheckpointMissingFromListing(t *testing.T) {
	e := newEnv(t)
	named := e.id()
	replaced := e.pack(named)
	ck := e.checkpoint(named, nil, []*margitv1.Pack{replaced}, nil)
	e.manifest(named, &margitv1.Manifest{Seq: 1, Checkpoint: ck})
	e.claim("named", named)
	e.clock.add(gc.Retention + time.Second)

	e.s.hide[ck.GetKey()] = true
	e.check()
	delete(e.s.hide, ck.GetKey())
	e.check(replaced.GetData().GetKey(), replaced.GetIndex().GetKey())
}

// TestRetentionEdge checks that an object exactly Retention old stays.
func TestRetentionEdge(t *testing.T) {
	e := newEnv(t)
	k := "probe/" + strings.Repeat("ab", 16)
	e.put(k, []byte("x"))
	e.clock.add(gc.Retention)
	e.check()
	e.clock.add(time.Nanosecond)
	e.check(k)
}

// TestDeleteFails checks that a failed delete is reported and the rest of
// the run goes on.
func TestDeleteFails(t *testing.T) {
	e := newEnv(t)
	a, b := "probe/"+strings.Repeat("ab", 16), "probe/"+strings.Repeat("cd", 16)
	e.put(a, []byte("x"))
	e.put(b, []byte("x"))
	e.clock.add(gc.Retention + time.Second)
	e.s.Add(fake.Rule{Op: fake.OpDelete, Key: a, Fault: fake.Fail(errors.New("boom"))})
	if err := e.run(); err == nil {
		t.Fatal("Run succeeded with a failed delete")
	}
	if keys := e.keys(); !keys[a] || keys[b] {
		t.Fatalf("keys after Run = %v, want %s kept and %s deleted", slices.Collect(maps.Keys(keys)), a, b)
	}
}

var errStopped = errors.New("stopped")

// stopping is a store on which every call fails from the nth delete on, as for
// a process that is gone. With applied set, that delete reaches the store.
type stopping struct {
	*hidden
	n       int
	applied bool
	deletes int
}

func (s *stopping) stopped() bool { return s.deletes >= s.n }

func (s *stopping) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	if s.stopped() {
		return nil, errStopped
	}
	return s.hidden.Get(ctx, key, ifNoneMatch)
}

func (s *stopping) List(ctx context.Context, prefix, delimiter string) iter.Seq2[objectstore.Entry, error] {
	if s.stopped() {
		return func(yield func(objectstore.Entry, error) bool) { yield(objectstore.Entry{}, errStopped) }
	}
	return s.hidden.List(ctx, prefix, delimiter)
}

func (s *stopping) Delete(ctx context.Context, key string) error {
	if s.stopped() {
		return errStopped
	}
	s.deletes++
	if !s.stopped() {
		return s.hidden.Delete(ctx, key)
	}
	if s.applied {
		if err := s.hidden.Delete(ctx, key); err != nil {
			return err
		}
	}
	return errStopped
}

// TestStopped stops a run at each delete. What the manifests and the chain name
// must remain, and the next run must delete the rest.
func TestStopped(t *testing.T) {
	// 2 packs of 2 objects and an entry in the named repository, a manifest and
	// a pack in the unnamed one, and a probe.
	const deletes = 9
	for n := 1; n <= deletes; n++ {
		for _, applied := range []bool{false, true} {
			t.Run(fmt.Sprintf("delete %d applied=%v", n, applied), func(t *testing.T) {
				e := newEnv(t)
				named, unnamed := e.id(), e.id()
				live, replaced := e.pack(named), e.pack(named)
				folded, entry := e.entry(named, 1), e.entry(named, 2)
				ref := e.checkpoint(named, []*margitv1.ObjectRef{folded}, []*margitv1.Pack{replaced}, nil)
				e.manifest(named, &margitv1.Manifest{Seq: 2, Packs: []*margitv1.Pack{live}, Entries: []*margitv1.ObjectRef{entry}, Checkpoint: ref})
				e.claim("named", named)
				want := e.keys()
				delete(want, replaced.GetData().GetKey())
				delete(want, replaced.GetIndex().GetKey())

				e.pack(named)
				e.entry(named, 2)
				e.manifest(unnamed, &margitv1.Manifest{Seq: 1})
				e.pack(unnamed)
				e.put("probe/"+strings.Repeat("ab", 16), []byte("x"))
				before := len(e.keys())
				e.clock.add(gc.Retention + time.Second)

				s := &stopping{hidden: e.s, n: n, applied: applied}
				if err := gc.New(s, e.clock.now, slog.New(slog.DiscardHandler)).Run(t.Context()); !errors.Is(err, errStopped) {
					t.Fatalf("Run = %v, want the stop", err)
				}
				gone := n - 1
				if applied {
					gone = n
				}
				got := e.keys()
				if len(got) != before-gone {
					t.Fatalf("the stopped run deleted %d objects, want %d", before-len(got), gone)
				}
				for k := range want {
					if !got[k] {
						t.Fatalf("the stopped run deleted %s", k)
					}
				}

				if err := e.run(); err != nil {
					t.Fatalf("Run after the stop: %v", err)
				}
				if got := e.keys(); !maps.Equal(got, want) {
					t.Fatalf("keys after the next run = %q, want %q", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
				}
			})
		}
	}
}

// TestCachedCheckpoints checks that a later run reads no checkpoint it has
// read before.
func TestCachedCheckpoints(t *testing.T) {
	e := newEnv(t)
	named := e.id()
	ck := e.checkpoint(named, nil, nil, nil)
	e.manifest(named, &margitv1.Manifest{Seq: 1, Checkpoint: ck})
	e.claim("named", named)
	g := gc.New(e.s, e.clock.now, slog.New(slog.DiscardHandler))
	if err := g.Run(t.Context()); err != nil {
		t.Fatal(err)
	}

	orphan := e.pack(named)
	e.clock.add(gc.Retention + time.Second)
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: ck.GetKey(), Fault: fake.Fail(errors.New("boom"))})
	if err := g.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if e.keys()[orphan.GetData().GetKey()] {
		t.Fatal("the second run read the checkpoint again")
	}
}

// TestMemoryPerPush checks that GC keeps little memory for each push in a
// repository's history, which never shrinks.
func TestMemoryPerPush(t *testing.T) {
	const pushes, limit, oldLimit = 5000, 200, 4
	e := newEnv(t)
	named := e.id()
	var last *margitv1.ObjectRef
	for seq := 0; seq < pushes; {
		entries := make([]*margitv1.ObjectRef, 0, 50)
		replaced := make([]*margitv1.Pack, 0, 50)
		for range 50 {
			seq++
			entries = append(entries, e.put(fmt.Sprintf("repos/%s/wal/%020d-%s", named, seq, e.id()), []byte("entry")))
			replaced = append(replaced, e.pack(named))
		}
		last = e.checkpoint(named, entries, replaced, last)
	}
	e.manifest(named, &margitv1.Manifest{Seq: pushes, Checkpoint: last})
	e.claim("named", named)

	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	g := gc.New(e.s, e.clock.now, slog.New(slog.DiscardHandler))
	before := heap()
	if err := g.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	kept := (heap() - before) / pushes
	t.Logf("GC keeps %d bytes for each push inside the window", kept)
	if kept > limit {
		t.Errorf("GC keeps %d bytes for each push inside the window, want at most %d", kept, limit)
	}

	// Once the pushes are older than the window, only checkpoint IDs stay. The
	// first run deletes the replaced packs, so measure around the second.
	e.clock.add(gc.Retention + time.Second)
	if err := g.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	with := heap()
	runtime.KeepAlive(g)
	g = nil
	kept = (with - heap()) / pushes
	runtime.KeepAlive(e)
	t.Logf("GC keeps %d bytes for each older push", kept)
	if kept > oldLimit {
		t.Errorf("GC keeps %d bytes for each older push, want at most %d", kept, oldLimit)
	}
}

// TestCachedCheckpointOtherRef checks that a cached checkpoint stands only
// for the ObjectRef it was read through, so a manifest of another repository
// that names it is refused.
func TestCachedCheckpointOtherRef(t *testing.T) {
	e := newEnv(t)

	// GC must reach a first, so its checkpoint is cached when b names it.
	a := e.id()
	e.clock.add(time.Millisecond)
	b := e.id()
	ck := e.checkpoint(a, nil, nil, nil)
	e.manifest(a, &margitv1.Manifest{Seq: 1, Checkpoint: ck})
	e.manifest(b, &margitv1.Manifest{Seq: 1, Checkpoint: ck})
	folded := e.entry(b, 1)
	e.claim("a", a)
	e.claim("b", b)
	e.clock.add(gc.Retention + time.Second)

	e.check()
	if !e.keys()[folded.GetKey()] {
		t.Fatal("GC walked another repository's checkpoint")
	}
}

// TestCutoffAtStart checks that ages are judged against the time the run
// started, so an object committed during a slow run isn't taken for old.
func TestCutoffAtStart(t *testing.T) {
	e := newEnv(t)
	named := e.id()
	e.manifest(named, &margitv1.Manifest{Seq: 1})
	e.claim("named", named)
	pack := e.pack(named)
	e.clock.add(gc.Retention)

	// The listing of names/ takes a second on the run's clock.
	e.s.onList = func(prefix string) {
		if prefix == "names/" {
			e.clock.add(time.Second)
		}
	}
	e.check()
	if !e.keys()[pack.GetData().GetKey()] {
		t.Fatal("GC judged age by a clock read after the run started")
	}
}

// TestReadBeforeList checks that GC reads a named repository's manifest before
// it lists the repository, and the checkpoint chain after. A commit that lands
// just before the listing drops an old pack, with no checkpoint whose age
// would protect it, and the pack stays because the manifest GC read still
// holds it.
func TestReadBeforeList(t *testing.T) {
	e := newEnv(t)
	named := e.id()
	retired := e.pack(named)
	first := e.checkpoint(named, nil, nil, nil)
	second := e.checkpoint(named, nil, nil, first)
	e.manifest(named, &margitv1.Manifest{Seq: 1, Packs: []*margitv1.Pack{retired}, Checkpoint: second})
	e.claim("named", named)
	e.clock.add(gc.Retention + time.Second)

	listed := false
	e.s.onGet = func(key string) {
		if strings.HasPrefix(key, "repos/"+named+"/") && listed != strings.Contains(key, "/checkpoints/") {
			t.Errorf("GC read %s with listed = %v", key, listed)
		}
	}
	e.s.onList = func(prefix string) {
		if prefix != "repos/"+named+"/" {
			return
		}
		listed = true
		snap, err := manifest.Read(t.Context(), e.s.Store, named)
		if err != nil {
			t.Fatal(err)
		}
		snap.Manifest.Packs = nil
		b, err := manifest.Encode(named, snap.Manifest)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.Put(t.Context(), manifest.Key(named), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
			t.Fatal(err)
		}
	}
	e.check()
	if !listed {
		t.Fatal("GC never listed the repository")
	}
}

// TestUnnamedManifestUnread checks that GC deletes an unnamed repository
// without reading its manifest, which a crashed creation may never have
// written.
func TestUnnamedManifestUnread(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(e *env, id string) []string
	}{
		{"missing", func(*env, string) []string { return nil }},
		{"unreadable", func(e *env, id string) []string {
			e.manifest(id, &margitv1.Manifest{Seq: 1})
			e.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(id), Fault: fake.Fail(errors.New("boom"))})
			return []string{manifest.Key(id)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			unnamed := e.id()
			e.s.onGet = func(key string) {
				if key == manifest.Key(unnamed) {
					t.Errorf("GC read %s", key)
				}
			}
			p := e.pack(unnamed)
			want := append(tc.setup(e, unnamed), p.GetData().GetKey(), p.GetIndex().GetKey())
			e.clock.add(gc.Retention + time.Second)
			e.check(want...)
		})
	}
}

// TestRestoredPack checks that a replaced pack whose checkpoint is old but
// which was just restored stays for the whole window after its restore.
func TestRestoredPack(t *testing.T) {
	e := newEnv(t)
	named := e.id()
	replaced := e.pack(named)
	ck := e.checkpoint(named, nil, []*margitv1.Pack{replaced}, nil)
	e.manifest(named, &margitv1.Manifest{Seq: 1, Checkpoint: ck})
	e.claim("named", named)
	e.clock.add(gc.Retention + time.Second)

	// An operator restores the pack from a backup.
	for _, k := range []string{replaced.GetData().GetKey(), replaced.GetIndex().GetKey()} {
		if err := e.s.Delete(t.Context(), k); err != nil {
			t.Fatal(err)
		}
		e.put(k, []byte("restored"))
	}
	e.check()
	e.clock.add(gc.Retention + time.Second)
	e.check(replaced.GetData().GetKey(), replaced.GetIndex().GetKey())
}

// old is a repository whose whole chain GC has walked once and which is older
// than the window, so GC holds only the IDs of its checkpoints.
type old struct {
	*env
	g         *gc.GC
	named     string
	committed []*margitv1.ObjectRef // seq 1 to 3, seq 3 in the manifest
	first     *margitv1.ObjectRef   // holds seq 1
	last      *margitv1.ObjectRef   // holds seq 2, or nothing
	reads     map[string]int
}

func newOld(t *testing.T) *old {
	t.Helper()
	o := &old{env: newEnv(t), reads: map[string]int{}}
	o.named = o.id()
	for seq := 1; seq <= 3; seq++ {
		o.committed = append(o.committed, o.entry(o.named, seq))
	}
	o.first = o.checkpoint(o.named, o.committed[:1], nil, nil)
	second := o.checkpoint(o.named, o.committed[1:2], nil, o.first)
	o.last = o.checkpoint(o.named, nil, nil, second)
	o.manifest(o.named, &margitv1.Manifest{Seq: 3, Entries: o.committed[2:], Checkpoint: o.last})
	o.claim("named", o.named)
	o.g = gc.New(o.s, o.clock.now, slog.New(slog.DiscardHandler))
	o.clock.add(gc.Retention + time.Second)
	o.sweep()
	o.s.onGet = func(key string) { o.reads[key]++ }
	return o
}

// sweep runs the same GC again and compares the deleted keys with want.
func (o *old) sweep(want ...string) {
	o.t.Helper()
	before := o.keys()
	if err := o.g.Run(o.t.Context()); err != nil {
		o.t.Fatal(err)
	}
	after := o.keys()
	maps.DeleteFunc(before, func(k string, _ bool) bool { return after[k] })
	got := slices.Sorted(maps.Keys(before))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		o.t.Fatalf("deleted %q\nwant %q", got, want)
	}
}

// overwrite replaces the object at key, as an operator's restore does.
func (e *env) overwrite(key string, b []byte) {
	e.t.Helper()
	if err := e.s.Store.Delete(e.t.Context(), key); err != nil {
		e.t.Fatal(err)
	}
	e.put(key, b)
}

func (e *env) content(key string) []byte {
	e.t.Helper()
	obj, err := e.s.Store.Get(e.t.Context(), key, "")
	if err != nil {
		e.t.Fatal(err)
	}
	defer obj.Body.Close() //nolint:errcheck // Read only.
	b, err := io.ReadAll(obj.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

// TestRivalEntries checks that GC deletes only the orphans among the entries
// at one seq, also when the checkpoint that names the committed one is no
// longer in memory, and that a failed delete is tried again.
func TestRivalEntries(t *testing.T) {
	for seq := 1; seq <= 3; seq++ {
		t.Run(fmt.Sprintf("seq %d", seq), func(t *testing.T) {
			o := newOld(t)
			orphan := o.entry(o.named, seq).GetKey()
			o.sweep()
			o.clock.add(gc.Retention + time.Second)

			o.s.Add(fake.Rule{Op: fake.OpDelete, Key: orphan, Times: 1, Fault: fake.Fail(errors.New("boom"))})
			if err := o.g.Run(t.Context()); err == nil {
				t.Fatal("Run succeeded with a failed delete")
			}
			o.sweep(orphan)
		})
	}
}

// TestRivalsUnderYoungCheckpoint checks that the committed one of two old
// entries stays when a checkpoint younger than the window names it.
func TestRivalsUnderYoungCheckpoint(t *testing.T) {
	e := newEnv(t)
	named := e.id()
	committed, orphan := e.entry(named, 1), e.entry(named, 1)
	e.clock.add(gc.Retention + time.Second)
	ck := e.checkpoint(named, []*margitv1.ObjectRef{committed}, nil, nil)
	e.manifest(named, &margitv1.Manifest{Seq: 1, Checkpoint: ck})
	e.claim("named", named)
	e.check(orphan.GetKey())
}

// TestYoungRival checks that a young entry marks an old one at its seq as a
// candidate without being deleted itself.
func TestYoungRival(t *testing.T) {
	o := newOld(t)
	o.entry(o.named, 1)
	o.sweep()
}

// TestLoneEntry checks that an entry alone at its seq stays up to the
// manifest's seq, and that rivals stay when no committed entry is found.
func TestLoneEntry(t *testing.T) {
	e := newEnv(t)
	named := e.id()
	e.entry(named, 1)
	e.entry(named, 2)
	e.entry(named, 2)
	above := e.entry(named, 4)
	e.manifest(named, &margitv1.Manifest{Seq: 3})
	e.claim("named", named)
	e.clock.add(gc.Retention + time.Second)
	e.check(above.GetKey())
}

// TestWalkStops checks that a run over an unchanged old chain reads none of it,
// and that a restored checkpoint is read once and protects the packs it
// replaced.
func TestWalkStops(t *testing.T) {
	o := newOld(t)
	o.sweep()
	for k, n := range o.reads {
		if strings.Contains(k, "/checkpoints/") {
			t.Errorf("GC read %s %d times", k, n)
		}
	}
	o.overwrite(o.first.GetKey(), o.content(o.first.GetKey()))
	o.sweep()
	o.sweep()
	read := 0
	for k, n := range o.reads {
		if strings.Contains(k, "/checkpoints/") {
			read++
			if n != 1 {
				t.Errorf("GC read %s %d times after the restore, want once", k, n)
			}
		}
	}
	if read == 0 {
		t.Error("GC didn't read the restored checkpoint")
	}
}

// TestRestoredCheckpoint checks that a pack stays while the checkpoint that
// replaced it is young again, though GC no longer holds that checkpoint.
func TestRestoredCheckpoint(t *testing.T) {
	for _, newest := range []bool{false, true} {
		t.Run(fmt.Sprintf("newest %v", newest), func(t *testing.T) {
			e := newEnv(t)
			named := e.id()
			replaced := e.pack(named)
			packs := []*margitv1.Pack{replaced}
			var ck, last *margitv1.ObjectRef
			if newest {
				first := e.checkpoint(named, nil, nil, nil)
				e.clock.add(time.Millisecond) // Orders the ULIDs.
				last = e.checkpoint(named, nil, packs, first)
				ck = last
			} else {
				ck = e.checkpoint(named, nil, packs, nil)
				e.clock.add(time.Millisecond)
				last = e.checkpoint(named, nil, nil, ck)
			}
			e.manifest(named, &margitv1.Manifest{Seq: 1, Checkpoint: last})
			e.claim("named", named)
			e.clock.add(gc.Retention + time.Second)
			data := replaced.GetData().GetKey()
			content := e.content(data)
			o := &old{env: e, g: gc.New(e.s, e.clock.now, slog.New(slog.DiscardHandler))}
			o.sweep(data, replaced.GetIndex().GetKey())

			e.put(data, content)
			e.clock.add(gc.Retention)
			e.overwrite(ck.GetKey(), e.content(ck.GetKey()))
			e.clock.add(time.Second)
			o.sweep()
			e.clock.add(gc.Retention)

			// A checkpoint that the listing leaves out counts as young.
			e.s.hide[ck.GetKey()] = true
			o.sweep()
			delete(e.s.hide, ck.GetKey())
			o.sweep(data)
		})
	}
}

// TestOverwrittenDuringWalk checks that an object an operator copies back while
// GC walks the chain stays.
func TestOverwrittenDuringWalk(t *testing.T) {
	e := newEnv(t)
	named := e.id()
	pack, committed, orphan := e.pack(named), e.entry(named, 1), e.entry(named, 1)
	offChain := e.checkpoint(named, nil, nil, nil)
	ck := e.checkpoint(named, []*margitv1.ObjectRef{committed}, nil, nil)
	e.manifest(named, &margitv1.Manifest{Seq: 1, Checkpoint: ck})
	e.claim("named", named)
	e.clock.add(gc.Retention + time.Second)
	restored := false
	e.s.onGet = func(key string) {
		if key != ck.GetKey() || restored {
			return
		}
		restored = true
		for _, k := range []string{pack.GetData().GetKey(), orphan.GetKey(), offChain.GetKey()} {
			e.overwrite(k, []byte("restored"))
		}
	}
	e.check(pack.GetIndex().GetKey())
	if !restored {
		t.Fatal("GC never read the checkpoint")
	}
}

// TestRestoredManifest checks that GC walks the whole chain of an older
// manifest, keeps what it names, and later deletes what only the newer one
// named.
func TestRestoredManifest(t *testing.T) {
	o := newOld(t)
	b, err := manifest.Encode(o.named, &margitv1.Manifest{SchemaVersion: manifest.SchemaVersion, DefaultBranch: []byte("refs/heads/main"), Seq: 1, Checkpoint: o.first})
	if err != nil {
		t.Fatal(err)
	}
	o.overwrite(manifest.Key(o.named), b)
	o.sweep(o.committed[1].GetKey(), o.committed[2].GetKey())
	if o.reads[o.first.GetKey()] != 1 {
		t.Fatal("GC didn't walk the restored chain")
	}

	// The abandoned checkpoints were known to be on the chain, so they go one
	// run later.
	var want []string
	for k := range o.keys() {
		if strings.Contains(k, "/checkpoints/") && k != o.first.GetKey() {
			want = append(want, k)
		}
	}
	if len(want) != 2 {
		t.Fatalf("%d abandoned checkpoints, want 2", len(want))
	}
	o.sweep(want...)
}

// TestCheckpointReadRetried checks that GC reads a checkpoint again after a
// store error, and deletes nothing in the repository when it keeps failing.
func TestCheckpointReadRetried(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fails int
		slow  time.Duration
		gone  bool
	}{{"twice", 2, 0, true}, {"always", 1 << 20, 0, false}, {"slowly", 1 << 20, 200 * time.Second, false}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t)
				named := e.id()
				orphan := e.pack(named)
				ck := e.checkpoint(named, nil, nil, nil)
				e.manifest(named, &margitv1.Manifest{Seq: 1, Checkpoint: ck})
				e.claim("named", named)
				e.clock.add(gc.Retention + time.Second)
				s := &failing{hidden: e.s, key: ck.GetKey(), left: tc.fails, slow: tc.slow}
				start := time.Now()
				if err := gc.New(s, e.clock.now, slog.New(slog.DiscardHandler)).Run(t.Context()); err != nil {
					t.Fatal(err)
				}
				if took := time.Since(start); took == 0 || took > 5*time.Minute {
					t.Errorf("GC tried for %v, want up to 5 minutes", took)
				}
				if gone := !e.keys()[orphan.GetData().GetKey()]; gone != tc.gone {
					t.Errorf("orphan deleted = %v, want %v", gone, tc.gone)
				}
			})
		})
	}
}

// failing is a store whose next reads of key break off in the body.
type failing struct {
	*hidden
	key  string
	left int
	slow time.Duration // before each failure
}

func (f *failing) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	o, err := f.hidden.Get(ctx, key, ifNoneMatch)
	if err == nil && key == f.key && f.left > 0 {
		f.left--
		select {
		case <-ctx.Done():
		case <-time.After(f.slow):
		}
		_ = o.Body.Close()
		o.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
	}
	return o, err
}

// TestChainKeptAfterFailedClaims checks that GC forgets a repository's chain
// only in a run that read every claim.
func TestChainKeptAfterFailedClaims(t *testing.T) {
	o := newOld(t)
	o.s.Add(fake.Rule{Op: fake.OpGet, Key: names.Key("acme", "named"), Times: 1, Fault: fake.Fail(errors.New("boom"))})
	o.sweep()
	o.sweep()
	if n := o.reads[o.last.GetKey()]; n != 0 {
		t.Fatalf("GC read the newest checkpoint %d times after a failed claim read, want 0", n)
	}
}

// TestRunMemory checks that a run holds nothing for each old entry while it
// walks the chain.
func TestRunMemory(t *testing.T) {
	const entries, limit = 20000, 10
	e := newEnv(t)
	named := e.id()
	var first, last *margitv1.ObjectRef
	for seq := 0; seq < entries; {
		refs := make([]*margitv1.ObjectRef, 0, 100)
		for range 100 {
			seq++
			refs = append(refs, e.put(fmt.Sprintf("repos/%s/wal/%020d-%s", named, seq, e.id()), []byte("entry")))
		}
		last = e.checkpoint(named, refs, nil, last)
		if first == nil {
			first = last
		}
	}
	e.manifest(named, &margitv1.Manifest{Seq: entries, Checkpoint: last})
	e.claim("named", named)
	e.clock.add(gc.Retention + time.Second)

	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	before, during := heap(), int64(0)
	e.s.onGet = func(key string) {
		if key == first.GetKey() {
			during = heap()
		}
	}
	if err := e.run(); err != nil {
		t.Fatal(err)
	}
	if during == 0 {
		t.Fatal("GC never read the oldest checkpoint")
	}
	held := (during - before) / entries
	t.Logf("a run holds %d bytes for each old entry", held)
	if held > limit {
		t.Errorf("a run holds %d bytes for each old entry, want at most %d", held, limit)
	}
}
