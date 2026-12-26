//go:build e2e

package wal_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// resStale is a push whose old OID didn't match, which the linearizability
	// test never sends.
	resStale = "stale"

	// resCrashed is a push whose pod died.
	resCrashed = "crashed"

	// tick is a tick of a history's clock. The model retains objects for 3.
	tick = gc.Retention / 3
)

// The operations of a history, as model/conformance/MargitTrace.tla names them.
const (
	opGetManifest   = "get manifest"
	opGetEntry      = "get entry"
	opGetPack       = "get pack"
	opGetIndex      = "get index"
	opGetCheckpoint = "get checkpoint"
	opPutPack       = "put pack"
	opPutIndex      = "put index"
	opPutEntry      = "put entry"
	opPutCheckpoint = "put checkpoint"
	opCAS           = "cas"
	opRestart       = "restart"
	opTick          = "tick"
	opReadClock     = "read clock"
	opList          = "list"
	opListAgain     = "list again"
	opDelete        = "delete"
)

type actorKind int

const (
	kindPush actorKind = iota
	kindRead
	kindCompaction
	kindGC
)

// histActor is a push, a cache read, a compaction or a GC run of a history.
type histActor struct {
	name string
	kind actorKind
	pod  string

	// after has the pod's pushes and reads that returned before this one began.
	after []string

	// old is the push that set the ref to the old OID the client sent, or init.
	old    string
	result string

	// served is the manifest version that a read's result is from.
	served string

	// folded and repacked say what a compaction's checkpoint holds.
	folded   int
	repacked bool

	// earlier has the GC runs before this one on the same pod.
	earlier []string
}

// histRequest is one store request of a history, or the restart of a pod.
type histRequest struct {
	actor, op, key   string
	version, ifMatch string
	store, client    int
	start, end       time.Duration

	// manifest is what a CAS carries, and checkpoint what an upload does.
	manifest   *histManifest
	checkpoint *histCheckpoint

	// after has the pushes and reads that a restarted pod had before.
	after []string
}

// histManifest is a manifest with each OID replaced by the push that wrote it.
type histManifest struct {
	seq            uint64
	refs           map[string]string
	packs, entries []string
	checkpoint     string

	// signed says that the entry at seq signs the manifest's state.
	signed bool
}

type histCheckpoint struct {
	entries, replaced []string
	previous          string
}

// conformance records what actors do to one repository.
type conformance struct {
	*testing.T
	bucket string
	oneRef bool
	start  time.Time

	// owners has the push that writes each OID.
	owners map[string]string

	first      manifest.Snapshot
	firstPacks []string
	firstEntry string

	// packDir is a repository to build packs in.
	packDir string

	mu          sync.Mutex
	ticks       int
	written     map[string]int // key -> the tick it was written at
	states      map[string][]byte
	checkpoints map[string]*histCheckpoint
	actors      []histActor
	requests    []histRequest
}

// newConformance stores a manifest at seq 1, which is where the model starts,
// with the given number of packs and a ref for each push, or only main with
// oneRef.
func newConformance(t *testing.T, oneRef bool, packs int, pushes ...string) *conformance {
	t.Helper()
	h := &conformance{
		T: t, bucket: createBucket(t), oneRef: oneRef, owners: map[string]string{oidA: "init"},
		written: map[string]int{}, states: map[string][]byte{}, checkpoints: map[string]*histCheckpoint{}, packDir: t.TempDir(),
	}
	h.git("", "init", "-q", "--bare")
	m := &margitv1.Manifest{SchemaVersion: manifest.SchemaVersion, WriterToken: []byte("initial"), DefaultBranch: mainBranch, Seq: 1}
	refs := map[string]bool{}
	for i, x := range pushes {
		h.owners[h.oid(x)] = x
		if len(h.owners) != i+2 {
			t.Fatalf("push %q has no OID of its own", x)
		}
		refs[h.ref(x)] = true
	}
	for _, r := range slices.Sorted(maps.Keys(refs)) {
		m.Refs = append(m.Refs, &margitv1.Ref{Name: []byte(r), Oid: oidA})
	}

	_, s := newProxy(t, h.bucket)
	for i := range packs {
		id := fmt.Sprintf("repos/%s/packs/01JF00000000000000000000%02d", repo, i)
		p, err := h.pack(fmt.Sprintf("init%d", i)).Upload(t.Context(), s, id)
		if err != nil {
			t.Fatal(err)
		}
		m.Packs, h.firstPacks = append(m.Packs, p), append(h.firstPacks, id)
	}
	h.firstEntry = fmt.Sprintf("repos/%s/wal/%020d-01JF0000000000000000000000", repo, 1)
	h.states[h.firstEntry] = stateHash(t, m)
	b, err := wal.Encode(&margitv1.Entry{
		Seq: 1, RepoId: repo, StateSha384: h.states[h.firstEntry],
		Body: &margitv1.Entry_CreateRepository{CreateRepository: &margitv1.CreateRepository{DefaultBranch: mainBranch}},
	}, signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	put := func(key string, b []byte) {
		if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
	}
	put(h.firstEntry, b)
	m.Entries = []*margitv1.ObjectRef{descriptor(h.firstEntry, b)}
	if b, err = manifest.Encode(repo, m); err != nil {
		t.Fatal(err)
	}
	put(manifest.Key(repo), b)
	if b, err = names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, RepoId: repo}); err != nil {
		t.Fatal(err)
	}
	put(names.Key("acme", "app"), b)
	if h.first, err = manifest.Read(t.Context(), s, repo); err != nil {
		t.Fatal(err)
	}
	h.start = time.Now()
	return h
}

// oid returns the OID that push x writes.
func (h *conformance) oid(x string) string {
	return fmt.Sprintf("%040x", x)
}

// ref returns the ref that push x moves.
func (h *conformance) ref(x string) string {
	if h.oneRef {
		return string(mainBranch)
	}
	return "refs/heads/" + x
}

func (h *conformance) git(stdin string, args ...string) string {
	cmd := exec.CommandContext(h.Context(), "git", args...)
	cmd.Dir, cmd.Stdin = h.packDir, strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		h.Errorf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// pack returns a pack that holds one object of its own. Compaction reads packs
// with git, and merges them all because they have about the same size.
func (h *conformance) pack(name string) *wal.Pack {
	oid := h.git(fmt.Sprintf("%-32s", name), "hash-object", "-w", "--stdin")
	base := filepath.Join(h.packDir, name)
	base += "-" + h.git(oid+"\n", "pack-objects", "-q", base)
	data, err := os.ReadFile(base + ".pack")
	if err != nil {
		h.Error(err)
	}
	index, err := os.ReadFile(base + ".idx")
	if err != nil {
		h.Error(err)
	}
	return &wal.Pack{Data: bytes.NewReader(data), Index: bytes.NewReader(index)}
}

// recorder is one actor's connection to the store, through a proxy of its own.
type recorder struct {
	*s3.Store
	h     *conformance
	actor histActor
	proxy *faultproxy.Proxy

	mu        sync.Mutex
	calls     int
	manifests []*histManifest
	uploaded  *histCheckpoint
	clock     []histRequest // GC's reads of the clock
}

func (h *conformance) recorder(a histActor, rules []faultproxy.Rule) *recorder {
	proxy, s := newProxy(h.T, h.bucket)
	for _, r := range rules {
		proxy.Add(r)
	}
	return &recorder{Store: s, h: h, actor: a, proxy: proxy}
}

// actorStore sends each request through the recorder in its context, because a
// pod's requests share one guard and one cache.
type actorStore struct{}

type recorderKey struct{}

var errNoActor = errors.New("a request without an actor")

func (actorStore) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	r, ok := ctx.Value(recorderKey{}).(*recorder)
	if !ok {
		return nil, errNoActor
	}
	if err := r.count(ctx); err != nil {
		return nil, err
	}
	return r.Get(ctx, key, v)
}

func (actorStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	r, ok := ctx.Value(recorderKey{}).(*recorder)
	if !ok {
		return "", errNoActor
	}
	if err := r.count(ctx); err != nil {
		return "", err
	}
	if ext := path.Ext(key); ext != ".pack" && ext != ".idx" {
		if err := r.keep(key, body); err != nil {
			return "", err
		}
	}
	r.h.mu.Lock()
	r.h.written[key] = r.h.ticks
	r.h.mu.Unlock()
	return r.Put(ctx, key, body, size, cond)
}

// List gives each object the time of the history's clock at its upload.
func (actorStore) List(ctx context.Context, prefix, delimiter string) iter.Seq2[objectstore.Entry, error] {
	return func(yield func(objectstore.Entry, error) bool) {
		r, ok := ctx.Value(recorderKey{}).(*recorder)
		if !ok {
			yield(objectstore.Entry{}, errNoActor)
			return
		}
		if err := r.count(ctx); err != nil {
			yield(objectstore.Entry{}, err)
			return
		}
		for e, err := range r.List(ctx, prefix, delimiter) {
			r.h.mu.Lock()
			e.LastModified = at(r.h.written[e.Key])
			r.h.mu.Unlock()
			if !yield(e, err) {
				return
			}
		}
	}
}

func (actorStore) ListAfter(context.Context, string, string) iter.Seq2[objectstore.Entry, error] {
	return func(yield func(objectstore.Entry, error) bool) {
		yield(objectstore.Entry{}, errors.ErrUnsupported)
	}
}

func (actorStore) Delete(ctx context.Context, key string) error {
	r, ok := ctx.Value(recorderKey{}).(*recorder)
	if !ok {
		return errNoActor
	}
	if err := r.count(ctx); err != nil {
		return err
	}
	return r.Delete(ctx, key)
}

// at returns the time of a history's clock at tick n.
func at(n int) time.Time {
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(n) * tick)
}

// tick moves the history's clock by n ticks. No push, compaction or read may be
// running, because those use the real clock.
func (h *conformance) tick(n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for range n {
		h.ticks++
		at := time.Since(h.start)
		h.requests = append(h.requests, histRequest{actor: "clock", op: opTick, start: at, end: at})
	}
}

// count counts a request, unless its pod is dead.
func (r *recorder) count(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return nil
}

// keep records what an actor uploads, which the proxy doesn't log.
func (r *recorder) keep(key string, body io.ReadSeeker) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return err
	}
	switch h := r.h; path.Base(path.Dir(key)) {
	case "wal":
		_, e, err := wal.Decode(b)
		if err != nil {
			return err
		}
		h.mu.Lock()
		h.states[key] = e.GetStateSha384()
		h.mu.Unlock()
	case "checkpoints":
		c, err := checkpoint.Decode(b)
		if err != nil {
			return err
		}
		r.uploaded = &histCheckpoint{entries: refKeys(c.GetEntries()), replaced: h.packKeys(c.GetReplaced()), previous: c.GetPrevious().GetKey()}
		h.mu.Lock()
		h.checkpoints[key] = r.uploaded
		h.mu.Unlock()
	default:
		m, err := manifest.Decode(repo, b)
		if err != nil {
			return err
		}
		r.manifests = append(r.manifests, h.convertManifest(m))
	}
	return nil
}

func refKeys(refs []*margitv1.ObjectRef) []string {
	keys := make([]string, 0, len(refs))
	for _, r := range refs {
		keys = append(keys, r.GetKey())
	}
	return keys
}

// packKeys returns the keys of packs without their extensions.
func (h *conformance) packKeys(packs []*margitv1.Pack) []string {
	keys := make([]string, 0, len(packs))
	for _, p := range packs {
		stem := strings.TrimSuffix(p.GetData().GetKey(), ".pack")
		if p.GetIndex().GetKey() != stem+".idx" {
			h.Errorf("pack %s has index %s", p.GetData().GetKey(), p.GetIndex().GetKey())
		}
		keys = append(keys, stem)
	}
	return keys
}

func (h *conformance) convertManifest(m *margitv1.Manifest) *histManifest {
	out := &histManifest{
		seq: m.GetSeq(), refs: map[string]string{},
		packs: h.packKeys(m.GetPacks()), entries: refKeys(m.GetEntries()), checkpoint: m.GetCheckpoint().GetKey(),
	}
	for _, r := range m.GetRefs() {
		owner, ok := h.owners[r.GetOid()]
		if !ok {
			h.Errorf("ref %s is at %s, which no push wrote", r.GetName(), r.GetOid())
		}
		out.refs[path.Base(string(r.GetName()))] = owner
	}

	// The last entry can be in a checkpoint.
	h.mu.Lock()
	defer h.mu.Unlock()
	entries, next := out.entries, out.checkpoint
	for len(entries) == 0 && h.checkpoints[next] != nil {
		entries, next = h.checkpoints[next].entries, h.checkpoints[next].previous
	}
	if n := len(entries); n > 0 {
		state, err := wal.StateHash(m)
		if err != nil {
			h.Error(err)
		}
		out.signed = err == nil && bytes.Equal(h.states[entries[n-1]], state)
	}
	return out
}

// finish adds the actor and its requests to the history.
func (r *recorder) finish(result string) {
	h := r.h
	r.actor.result = result

	// The proxy logs a request that the actor gave up on after the actor is gone.
	log := r.proxy.Log()
	for deadline := time.Now().Add(5 * time.Second); len(log) < r.calls && time.Now().Before(deadline); log = r.proxy.Log() {
		time.Sleep(time.Millisecond)
	}
	if len(log) != r.calls {
		h.Errorf("%s sent %d requests, and the proxy saw %d", r.actor.name, r.calls, len(log))
	}
	reqs := slices.Clone(r.clock)
	cases := 0
	for _, l := range log {
		if r.actor.kind == kindGC && outsideRepo(l) {
			continue
		}
		q := r.convert(l)
		if q.op == opCAS {
			if cases == len(r.manifests) {
				h.Errorf("%s sent a CAS that wasn't recorded", r.actor.name)
				return
			}
			q.manifest = r.manifests[cases]
			cases++
		}
		reqs = append(reqs, q)
	}
	if c := r.uploaded; c != nil {
		r.actor.folded, r.actor.repacked = len(c.entries), len(c.replaced) > 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, reqs...)
	h.actors = append(h.actors, r.actor)
}

// outsideRepo reports whether GC sent l to find repositories or probes, which
// the model doesn't have.
func outsideRepo(l faultproxy.Request) bool {
	return l.Op == faultproxy.OpList && (l.Key == "names/" || l.Key == "repos/" || l.Key == "probe/") ||
		l.Op == faultproxy.OpGet && l.Key == names.Key("acme", "app")
}

// convert turns a logged request into one of the history. It fails the test on
// a request the model doesn't have, so nothing is left out silently.
func (r *recorder) convert(l faultproxy.Request) histRequest {
	out := histRequest{
		actor: r.actor.name, key: l.Key, version: strings.Trim(l.ETag, `"`), ifMatch: strings.Trim(l.IfMatch, `"`),
		store: l.StoreStatus, client: l.ClientStatus, start: l.Start.Sub(r.h.start), end: l.End.Sub(r.h.start),
	}
	ext := path.Ext(l.Key)
	kind := path.Base(path.Dir(l.Key)) + ext
	if l.Key == manifest.Key(repo) {
		kind = "manifest"
	}
	gets := map[string]string{"manifest": opGetManifest, "wal": opGetEntry, "packs.pack": opGetPack, "packs.idx": opGetIndex, "checkpoints": opGetCheckpoint}
	puts := map[string]string{"wal": opPutEntry, "packs.pack": opPutPack, "packs.idx": opPutIndex, "checkpoints": opPutCheckpoint}
	switch {
	case l.Op == faultproxy.OpGet:
		out.op = gets[kind]
	case l.Op == faultproxy.OpPut && l.IfNoneMatch == "*":
		out.op = puts[kind]
	case l.Op == faultproxy.OpPut && l.IfMatch != "" && kind == "manifest":
		out.op = opCAS
	case l.Op == faultproxy.OpList && l.Key == "repos/"+repo+"/":
		out.op = opList
	case l.Op == faultproxy.OpList && strings.HasPrefix(l.Key, "repos/"+repo+"/"):
		out.op = opListAgain
	case l.Op == faultproxy.OpDelete && puts[kind] != "":
		out.op = opDelete
	}
	if out.op == "" {
		r.h.Errorf("%s: the model has no request %+v", r.actor.name, l)
	}
	if out.op == opPutCheckpoint {
		out.checkpoint = r.uploaded
	}
	out.key = strings.TrimSuffix(out.key, ext)
	return out
}

// histPod is a pod, with a guard, a writer and a cache that its requests share.
type histPod struct {
	h    *conformance
	name string

	guard *wal.Guard
	w     *wal.Writer
	cache *cache.Cache
	ctx   context.Context //nolint:containedctx // It lives as long as the pod.
	kill  func()

	mu                sync.Mutex
	started, returned []string
}

func (h *conformance) pod(name string) *histPod {
	p := &histPod{h: h, name: name}
	p.boot()
	return p
}

func (p *histPod) boot() {
	p.guard = guard(p.h.T, actorStore{})
	p.w = wal.NewWriter(actorStore{}, p.guard, signingtest.Signer(), time.Now)
	p.cache = cache.New(p.h.TempDir(), actorStore{}, p.guard, cache.Options{})
	p.ctx, p.kill = context.WithCancel(p.h.Context())
}

// restart starts the pod again with nothing it had in memory or on disk. A test
// kills it first, and waits for its pushes to return.
func (p *histPod) restart() {
	p.kill()
	at := time.Since(p.h.start)
	p.h.mu.Lock()
	p.h.requests = append(p.h.requests, histRequest{actor: p.name, op: opRestart, start: at, end: at, after: slices.Clone(p.started)})
	p.h.mu.Unlock()
	p.boot()
}

// run runs one actor on the pod and records it. fn returns its result.
func (p *histPod) run(a histActor, rules []faultproxy.Rule, fn func(ctx context.Context, r *recorder) string) string {
	p.mu.Lock()
	a.pod, a.after = p.name, slices.Clone(p.returned)
	p.started = append(p.started, a.name)
	p.mu.Unlock()
	r := p.h.recorder(a, rules)
	ctx := context.WithValue(p.ctx, recorderKey{}, r)
	res := fn(ctx, r)
	if ctx.Err() != nil {
		res = resCrashed
	}
	p.mu.Lock()
	p.returned = append(p.returned, a.name)
	p.mu.Unlock()
	r.finish(res)
	return res
}

// push reads the manifest and pushes x on it, as a pod does for a client that
// saw the ref where the push old left it. It returns the result.
func (p *histPod) push(x, old string, rules ...faultproxy.Rule) string {
	h := p.h
	oldOID := oidA
	if old != "init" {
		oldOID = h.oid(old)
	}
	pack := h.pack(x)
	return p.run(histActor{name: x, kind: kindPush, old: old}, rules, func(ctx context.Context, _ *recorder) string {
		snap, err := p.guard.Read(ctx, repo)
		if err != nil {
			h.Errorf("push %s: read: %v", x, err)
			return resFailed
		}
		updates := []*margitv1.RefUpdate{{Ref: []byte(h.ref(x)), OldOid: oldOID, NewOid: h.oid(x)}}
		_, err = p.w.Push(ctx, wal.Actor{}, repo, snap, updates, pack, noRecheck)
		switch {
		case err == nil:
			return resOK
		case errors.Is(err, wal.ErrConflict):
			return resConflict
		case errors.Is(err, wal.ErrUnknownOutcome):
			return resUnknown
		case errors.Is(err, wal.ErrStale):
			return resStale
		}
		h.Errorf("push %s: %v", x, err)
		return resFailed
	})
}

// read reads the repository through the pod's cache, as a fetch does.
func (p *histPod) read(x string, rules ...faultproxy.Rule) {
	p.run(histActor{name: x, kind: kindRead}, rules, func(ctx context.Context, r *recorder) string {
		target, err := p.guard.Read(ctx, repo)
		if err == nil {
			err = p.cache.Read(ctx, repo, target, func(_ context.Context, _ string, snap manifest.Snapshot) error {
				r.actor.served = strings.Trim(string(snap.Version), `"`)
				return nil
			})
		}
		if err != nil {
			p.h.Errorf("read %s: %v", x, err)
			return resFailed
		}
		return resOK
	})
}

// compact folds every entry and merges the packs if there are enough. It
// returns the result.
func (h *conformance) compact(x string, rules ...faultproxy.Rule) string {
	r := h.recorder(histActor{name: x, kind: kindCompaction}, rules)
	ctx := context.WithValue(h.Context(), recorderKey{}, r)
	_, err := compact.New(actorStore{}, gitexectest.Runner(), h.TempDir(), time.Now).Compact(ctx, repo, math.MaxUint64, true)
	res := resOK
	switch {
	case errors.Is(err, compact.ErrConflict):
		res = resConflict
	case errors.Is(err, compact.ErrUnknownOutcome):
		res = resUnknown
	case err != nil:
		h.Errorf("compaction %s: %v", x, err)
		res = resFailed
	}

	// With nothing to do, a compaction only reads the manifest. The model has no
	// such actor.
	if err == nil && r.uploaded == nil && r.calls == 1 {
		return resOK
	}
	r.finish(res)
	return res
}

// histGC is the garbage collector of one pod.
type histGC struct {
	h       *conformance
	gc      *gc.GC
	r       *recorder
	earlier []string
}

func (h *conformance) newGC() *histGC {
	g := &histGC{h: h}
	g.gc = gc.New(actorStore{}, g.now, slog.New(slog.DiscardHandler))
	return g
}

func (g *histGC) now() time.Time {
	g.h.mu.Lock()
	defer g.h.mu.Unlock()
	t := time.Since(g.h.start)
	g.r.clock = append(g.r.clock, histRequest{actor: g.r.actor.name, op: opReadClock, start: t, end: t})
	return at(g.h.ticks)
}

// run makes one pass and checks how many files it deletes, because the model
// lets GC leave objects.
func (g *histGC) run(x string, deletes int, rules ...faultproxy.Rule) {
	h := g.h
	h.Helper()
	g.r = h.recorder(histActor{name: x, kind: kindGC, earlier: slices.Clone(g.earlier)}, rules)
	g.earlier = append(g.earlier, x)
	if err := g.gc.Run(context.WithValue(h.Context(), recorderKey{}, g.r)); err != nil {
		h.Errorf("gc %s: %v", x, err)
	}
	g.r.finish(resOK)
	got := 0
	for _, l := range g.r.proxy.Log() {
		if l.Op == faultproxy.OpDelete {
			got++
		}
	}
	if got != deletes {
		h.Errorf("gc %s deleted %d files, want %d", x, got, deletes)
	}
}

// module returns the history as the TLA+ module History.
func (h *conformance) module(actors []histActor, requests []histRequest) string {
	var b strings.Builder
	b.WriteString("---- MODULE History ----\nEXTENDS Integers, Sequences, TLC\n")
	fmt.Fprintf(&b, "OneRef == %s\nFirstVersion == %q\n", tlaBool(h.oneRef), strings.Trim(string(h.first.Version), `"`))
	fmt.Fprintf(&b, "FirstObjects == %q :> <<\"entry\">>", h.firstEntry)
	for i, k := range h.firstPacks {
		fmt.Fprintf(&b, "\n  @@ %q :> <<\"pack\", \"init%d\">>", k, i)
	}
	b.WriteString("\n")

	info := map[actorKind][]string{}
	for _, a := range actors {
		var s string
		switch a.kind {
		case kindPush:
			s = fmt.Sprintf("[pod |-> %q, after |-> %s, old |-> %q, result |-> %q]", a.pod, tlaSet(a.after), a.old, a.result)
		case kindRead:
			s = fmt.Sprintf("[pod |-> %q, after |-> %s, served |-> %q]", a.pod, tlaSet(a.after), a.served)
		case kindCompaction:
			s = fmt.Sprintf("[folded |-> %d, repacked |-> %s, result |-> %q]", a.folded, tlaBool(a.repacked), a.result)
		case kindGC:
			s = fmt.Sprintf("[earlier |-> %s]", tlaSet(a.earlier))
		}
		info[a.kind] = append(info[a.kind], a.name+" |-> "+s)
	}
	for kind, name := range map[actorKind]string{kindPush: "PushInfo", kindRead: "ReadInfo", kindCompaction: "CompInfo", kindGC: "GCInfo"} {
		s := `x \in {} |-> 0`
		if len(info[kind]) > 0 {
			s = strings.Join(info[kind], ",\n  ")
		}
		fmt.Fprintf(&b, "%s == [\n  %s]\n", name, s)
	}

	log := make([]string, 0, len(requests))
	for _, r := range requests {
		log = append(log, r.tla())
	}
	fmt.Fprintf(&b, "Log == <<\n  %s>>\n====\n", strings.Join(log, ",\n  "))
	return b.String()
}

func (r histRequest) tla() string {
	s := fmt.Sprintf("actor |-> %q, op |-> %q, start |-> %d, end |-> %d", r.actor, r.op, r.start.Microseconds(), r.end.Microseconds())
	if r.op == opRestart {
		return "[" + s + ", after |-> " + tlaSet(r.after) + "]"
	}
	s += fmt.Sprintf(", key |-> %q, version |-> %q, ifMatch |-> %q, store |-> %d, client |-> %d", r.key, r.version, r.ifMatch, r.store, r.client)
	if c := r.checkpoint; c != nil {
		s += fmt.Sprintf(",\n    checkpoint |-> [entries |-> %s, replaced |-> %s, previous |-> %q]", tlaSeq(c.entries), tlaSeq(c.replaced), c.previous)
	}
	if m := r.manifest; m != nil {
		refs := make([]string, 0, len(m.refs))
		for _, name := range slices.Sorted(maps.Keys(m.refs)) {
			refs = append(refs, fmt.Sprintf("%s |-> %q", name, m.refs[name]))
		}
		s += fmt.Sprintf(",\n    manifest |-> [seq |-> %d, refs |-> [%s], packs |-> %s, entries |-> %s, checkpoint |-> %q, signed |-> %s]",
			m.seq, strings.Join(refs, ", "), tlaSeq(m.packs), tlaSeq(m.entries), m.checkpoint, tlaBool(m.signed))
	}
	return "[" + s + "]"
}

func tlaBool(b bool) string { return strings.ToUpper(fmt.Sprint(b)) }

func tlaSeq(ss []string) string { return "<<" + tlaList(ss) + ">>" }

func tlaSet(ss []string) string { return "{" + tlaList(ss) + "}" }

func tlaList(ss []string) string {
	q := make([]string, 0, len(ss))
	for _, s := range ss {
		q = append(q, fmt.Sprintf("%q", s))
	}
	return strings.Join(q, ", ")
}

// checkTrace runs TLC on a history and reports whether the model accepts it.
func checkTrace(t *testing.T, jar, module string) bool {
	t.Helper()
	dir := t.ArtifactDir()
	for _, f := range []string{"Margit.tla", "conformance/MargitTrace.tla", "conformance/MargitTrace.cfg"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "model", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(f)), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "History.tla"), []byte(module), 0o600); err != nil {
		t.Fatal(err)
	}

	// TLC unpacks its modules to java.io.tmpdir, where parallel runs would
	// delete each other's.
	cmd := exec.CommandContext(t.Context(), "java", "-Djava.io.tmpdir="+t.TempDir(), "-Xmx1g", "-XX:+UseSerialGC", "-cp", jar,
		"tlc2.TLC", "-workers", "1", "-metadir", t.TempDir(), "-config", "MargitTrace.cfg", "MargitTrace.tla")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil && bytes.Contains(out, []byte("Model checking completed. No error has been found.")):
		return false
	case errors.As(err, &exit) && exit.ExitCode() == 12 && bytes.Contains(out, []byte("Error: Invariant NotAccepted is violated")):
		return true
	}
	t.Fatalf("TLC: %v\n%s", err, out)
	return false
}
