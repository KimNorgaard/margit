//go:build e2e

package wal_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// resStale is a push whose old OID didn't match, which the linearizability test
// never sends.
const resStale = "stale"

// The operations of a history, as model/conformance/MargitTrace.tla names them.
const (
	opGetManifest = "get manifest"
	opGetEntry    = "get entry"
	opPutPack     = "put pack"
	opPutIndex    = "put index"
	opPutEntry    = "put entry"
	opCAS         = "cas"
)

// histPush is one push of a history.
type histPush struct {
	name, pod string

	// prev is the pod's push before this one, or empty.
	prev string

	// old is the push that set the ref to the old OID the client sent, or init.
	old    string
	result string
}

// histRequest is one store request of a history.
type histRequest struct {
	push, op, key    string
	version, ifMatch string
	store, client    int
	start, end       time.Duration

	// manifest is what a CAS carries.
	manifest *histManifest
}

// histManifest is a manifest with each OID replaced by the push that wrote it.
type histManifest struct {
	seq            uint64
	refs           map[string]string
	packs, entries []string

	// signed says that the entry at seq signs the manifest's state.
	signed bool
}

// conformance records what pushes on several pods do.
type conformance struct {
	*testing.T
	bucket string
	oneRef bool
	start  time.Time

	// owners has the push that writes each OID.
	owners map[string]string

	first                 manifest.Snapshot
	firstPack, firstEntry string

	mu       sync.Mutex
	states   map[string][]byte
	pushes   []histPush
	requests []histRequest
}

// newConformance stores a manifest at seq 1, which is where the model starts,
// with a ref for each push, or only main with oneRef.
func newConformance(t *testing.T, oneRef bool, pushes ...string) *conformance {
	t.Helper()
	h := &conformance{T: t, bucket: createBucket(t), oneRef: oneRef, owners: map[string]string{oidA: "init"}, states: map[string][]byte{}}
	m := &margitv1.Manifest{SchemaVersion: manifest.SchemaVersion, WriterToken: []byte("initial"), DefaultBranch: mainBranch, Seq: 1}
	refs := map[string]bool{}
	for i, x := range pushes {
		h.owners[h.oid(x)] = x
		if h.owners[h.oid(x)] != x || len(h.owners) != i+2 {
			t.Fatalf("push %q has no OID of its own", x)
		}
		refs[h.ref(x)] = true
	}
	for _, r := range slices.Sorted(maps.Keys(refs)) {
		m.Refs = append(m.Refs, &margitv1.Ref{Name: []byte(r), Oid: oidA})
	}

	_, s := newProxy(t, h.bucket)
	id := "repos/" + repo + "/packs/01JF0000000000000000000000"
	p, err := fakePack("init").Upload(t.Context(), s, id)
	if err != nil {
		t.Fatal(err)
	}
	m.Packs, h.firstPack = []*margitv1.Pack{p}, id
	b, err := wal.Encode(&margitv1.Entry{
		Seq: 1, RepoId: repo, StateSha384: wal.StateHash(m),
		Body: &margitv1.Entry_CreateRepository{CreateRepository: &margitv1.CreateRepository{DefaultBranch: mainBranch}},
	}, signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	h.firstEntry = fmt.Sprintf("repos/%s/wal/%020d-01JF0000000000000000000000", repo, 1)
	put := func(key string, b []byte) {
		if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
	}
	put(h.firstEntry, b)
	m.Entries = []*margitv1.ObjectRef{descriptor(h.firstEntry, b)}
	if b, err = manifest.Encode(m); err != nil {
		t.Fatal(err)
	}
	put(manifest.Key(repo), b)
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

// histPod is a pod that runs one push at a time.
type histPod struct {
	h     *conformance
	name  string
	proxy *faultproxy.Proxy
	store *recordingStore
	guard *wal.Guard
	w     *wal.Writer
	prev  string

	// seen and cases count the requests and CASes of earlier pushes.
	seen, cases int
}

func (h *conformance) pod(name string, rules ...faultproxy.Rule) *histPod {
	h.Helper()
	proxy, s := newProxy(h.T, h.bucket)
	for _, r := range rules {
		proxy.Add(r)
	}
	p := &histPod{h: h, name: name, proxy: proxy, store: &recordingStore{Store: s, h: h}}
	p.guard = guard(h.T, p.store)
	p.w = wal.NewWriter(p.store, p.guard, signingtest.Signer(), time.Now)
	return p
}

// push reads the manifest and pushes x on it, as a pod does for a client that
// saw the ref where the push old left it. It returns the result.
func (p *histPod) push(x, old string) string {
	h := p.h
	oldOID := oidA
	if old != "init" {
		oldOID = h.oid(old)
	}
	res := func() string {
		snap, err := p.guard.Read(h.Context(), repo)
		if err != nil {
			h.Errorf("push %s: read: %v", x, err)
			return resFailed
		}
		updates := []*margitv1.RefUpdate{{Ref: []byte(h.ref(x)), OldOid: oldOID, NewOid: h.oid(x)}}
		_, err = p.w.Push(h.Context(), wal.Actor{}, repo, snap, updates, fakePack(x), func(_, _ *margitv1.Manifest) error { return nil })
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
	}()

	log := p.proxy.Log()
	reqs := make([]histRequest, 0, len(log)-p.seen)
	for _, r := range log[p.seen:] {
		reqs = append(reqs, p.convert(x, r))
	}
	p.seen = len(log)
	if p.cases != len(p.store.manifests) {
		h.Errorf("push %s: the proxy saw %d CASes and the store %d", x, p.cases, len(p.store.manifests))
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, reqs...)
	h.pushes = append(h.pushes, histPush{name: x, pod: p.name, prev: p.prev, old: old, result: res})
	p.prev = x
	return res
}

// convert turns a logged request into one of the history. It fails the test on
// a request the model doesn't have, so nothing is left out silently.
func (p *histPod) convert(x string, r faultproxy.Request) histRequest {
	out := histRequest{
		push: x, key: r.Key, version: strings.Trim(r.ETag, `"`), ifMatch: strings.Trim(r.IfMatch, `"`),
		store: r.StoreStatus, client: r.ClientStatus, start: r.Start.Sub(p.h.start), end: r.End.Sub(p.h.start),
	}
	dir, create := path.Base(path.Dir(r.Key)), r.IfNoneMatch == "*"
	switch {
	case r.Op == faultproxy.OpGet && r.Key == manifest.Key(repo):
		out.op = opGetManifest
	case r.Op == faultproxy.OpGet && dir == "wal":
		out.op = opGetEntry
	case r.Op == faultproxy.OpPut && dir == "wal" && create:
		out.op = opPutEntry
	case r.Op == faultproxy.OpPut && dir == "packs" && create && path.Ext(r.Key) == ".pack":
		out.op, out.key = opPutPack, strings.TrimSuffix(r.Key, ".pack")
	case r.Op == faultproxy.OpPut && dir == "packs" && create && path.Ext(r.Key) == ".idx":
		out.op, out.key = opPutIndex, strings.TrimSuffix(r.Key, ".idx")
	case r.Op == faultproxy.OpPut && r.Key == manifest.Key(repo) && r.IfMatch != "" && p.cases < len(p.store.manifests):
		out.op, out.manifest = opCAS, p.store.manifests[p.cases]
		p.cases++
	default:
		p.h.Errorf("push %s: the model has no request %+v", x, r)
	}
	return out
}

// recordingStore keeps the manifests a pod writes, which the proxy doesn't log.
type recordingStore struct {
	*s3.Store
	h         *conformance
	manifests []*histManifest
}

func (s *recordingStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	isEntry := path.Base(path.Dir(key)) == "wal"
	if key == manifest.Key(repo) || isEntry {
		b, err := io.ReadAll(body)
		if err != nil {
			return "", err
		}
		if _, err := body.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		if isEntry {
			_, e, err := wal.Decode(b)
			if err != nil {
				return "", err
			}
			s.h.mu.Lock()
			s.h.states[key] = e.GetStateSha384()
			s.h.mu.Unlock()
		} else {
			m, err := manifest.Decode(b)
			if err != nil {
				return "", err
			}
			s.manifests = append(s.manifests, s.h.convertManifest(m))
		}
	}
	return s.Store.Put(ctx, key, body, size, cond)
}

func (h *conformance) convertManifest(m *margitv1.Manifest) *histManifest {
	out := &histManifest{seq: m.GetSeq(), refs: map[string]string{}}
	for _, r := range m.GetRefs() {
		owner, ok := h.owners[r.GetOid()]
		if !ok {
			h.Errorf("ref %s is at %s, which no push wrote", r.GetName(), r.GetOid())
		}
		out.refs[path.Base(string(r.GetName()))] = owner
	}
	for _, p := range m.GetPacks() {
		stem := strings.TrimSuffix(p.GetData().GetKey(), ".pack")
		if p.GetIndex().GetKey() != stem+".idx" {
			h.Errorf("pack %s has index %s", p.GetData().GetKey(), p.GetIndex().GetKey())
		}
		out.packs = append(out.packs, stem)
	}
	for _, e := range m.GetEntries() {
		out.entries = append(out.entries, e.GetKey())
	}
	if n := len(out.entries); n > 0 {
		h.mu.Lock()
		out.signed = bytes.Equal(h.states[out.entries[n-1]], wal.StateHash(m))
		h.mu.Unlock()
	}
	return out
}

// module returns the history as the TLA+ module History.
func (h *conformance) module(pushes []histPush, requests []histRequest) string {
	var b strings.Builder
	b.WriteString("---- MODULE History ----\nEXTENDS Integers, Sequences\n")
	fmt.Fprintf(&b, "OneRef == %s\nFirstVersion == %q\nFirstPack == %q\nFirstEntry == %q\n",
		strings.ToUpper(fmt.Sprint(h.oneRef)), strings.Trim(string(h.first.Version), `"`), h.firstPack, h.firstEntry)
	info := make([]string, 0, len(pushes))
	for _, p := range pushes {
		info = append(info, fmt.Sprintf("%s |-> [pod |-> %q, prev |-> %q, old |-> %q, result |-> %q]", p.name, p.pod, p.prev, p.old, p.result))
	}
	fmt.Fprintf(&b, "Info == [\n  %s]\n", strings.Join(info, ",\n  "))
	log := make([]string, 0, len(requests))
	for _, r := range requests {
		s := fmt.Sprintf("push |-> %q, op |-> %q, key |-> %q, version |-> %q, ifMatch |-> %q, store |-> %d, client |-> %d, start |-> %d, end |-> %d",
			r.push, r.op, r.key, r.version, r.ifMatch, r.store, r.client, r.start.Microseconds(), r.end.Microseconds())
		if m := r.manifest; m != nil {
			refs := make([]string, 0, len(m.refs))
			for _, name := range slices.Sorted(maps.Keys(m.refs)) {
				refs = append(refs, fmt.Sprintf("%s |-> %q", name, m.refs[name]))
			}
			s += fmt.Sprintf(",\n    manifest |-> [seq |-> %d, refs |-> [%s], packs |-> %s, entries |-> %s, signed |-> %s]",
				m.seq, strings.Join(refs, ", "), tlaStrings(m.packs), tlaStrings(m.entries), strings.ToUpper(fmt.Sprint(m.signed)))
		}
		log = append(log, "["+s+"]")
	}
	fmt.Fprintf(&b, "Log == <<\n  %s>>\n====\n", strings.Join(log, ",\n  "))
	return b.String()
}

func tlaStrings(ss []string) string {
	q := make([]string, 0, len(ss))
	for _, s := range ss {
		q = append(q, fmt.Sprintf("%q", s))
	}
	return "<<" + strings.Join(q, ", ") + ">>"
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

// casRule applies f to n of a pod's CASes, after the first skip.
func casRule(f faultproxy.Fault, skip, n int) faultproxy.Rule {
	return faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/manifest", Cond: faultproxy.CondIfMatch, Skip: skip, Times: n, Fault: f}
}

// during calls fn while the pod's first CAS waits, so another push wins.
func during(fn func()) faultproxy.Rule {
	r := casRule(faultproxy.Delay(0), 0, 1)
	r.Held = fn
	return r
}

var slowDown = faultproxy.Fail(http.StatusServiceUnavailable, "SlowDown")

// histories record pushes that together reach every result the model has for a
// push that isn't cut off before its CAS.
var histories = map[string]func(t *testing.T) *conformance{
	// The first CAS never arrives, and the reply to the second is lost.
	"resend": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, "a1")
		h.want(h.pod("a", casRule(slowDown, 0, 1), casRule(faultproxy.DropResponse(), 0, 1)).push("a1", "init"), resOK)
		return h
	},
	"resends run out": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, "a1")
		h.want(h.pod("a", casRule(slowDown, 0, 4)).push("a1", "init"), resUnknown)
		return h
	},
	"retry on a newer manifest": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, "a1", "a2", "b1")
		b := h.pod("b")
		a := h.pod("a", during(func() { h.want(b.push("b1", "init"), resOK) }))
		h.want(a.push("a1", "init"), resOK)
		h.want(a.push("a2", "init"), resOK)
		return h
	},
	"one ref": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, true, "a1", "a2", "a3", "b1")
		b := h.pod("b")
		a := h.pod("a", during(func() { h.want(b.push("b1", "init"), resOK) }))
		h.want(a.push("a1", "init"), resConflict)
		h.want(a.push("a2", "b1"), resOK)
		h.want(a.push("a3", "b1"), resStale)
		return h
	},
	"concurrent": func(t *testing.T) *conformance {
		t.Helper()
		const pods, pushes = 4, 3
		name := func(p, i int) string { return fmt.Sprintf("%c%d", 'a'+p, i+1) }
		names := make([]string, 0, pods*pushes)
		for p := range pods {
			for i := range pushes {
				names = append(names, name(p, i))
			}
		}
		h := newConformance(t, false, names...)
		var wg sync.WaitGroup
		for p := range pods {
			pod := h.pod(string(rune('a'+p)),
				casRule(faultproxy.DropResponse(), p%2, 1),
				casRule(slowDown, 0, 1),
				casRule(faultproxy.FailAfter(http.StatusPreconditionFailed, "PreconditionFailed"), 0, 1))
			wg.Go(func() {
				for i := range pushes {
					pod.push(name(p, i), "init")
				}
			})
		}
		wg.Wait()
		return h
	},
}

func (h *conformance) want(got, want string) {
	h.Helper()
	if got != want {
		h.Errorf("a push ended %s, want %s", got, want)
	}
}

// TestConformance checks histories of the write path against the TLA+ model.
// MARGIT_TLC_JAR is the path of TLC, which `just conformance` sets.
func TestConformance(t *testing.T) {
	jar := tlcJar(t)
	for name, record := range histories {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := record(t)
			if t.Failed() {
				return
			}
			if !checkTrace(t, jar, h.module(h.pushes, h.requests)) {
				t.Fatalf("the model rejects the history in %s, see model/README.md", t.ArtifactDir())
			}
		})
	}
}

func tlcJar(t *testing.T) string {
	t.Helper()
	jar := os.Getenv("MARGIT_TLC_JAR")
	if jar == "" {
		t.Skip("MARGIT_TLC_JAR isn't set, run just conformance")
	}
	return jar
}

// nth returns the index of the nth request with op, from 0. It returns -1 when
// there are fewer, and indexing with that fails the test.
func nth(rs []histRequest, op string, n int) int {
	for i, r := range rs {
		if r.op == op {
			if n == 0 {
				return i
			}
			n--
		}
	}
	return -1
}

// TestConformanceRejects alters one step of an accepted history and checks
// that the model rejects each result, which shows that the check can fail.
func TestConformanceRejects(t *testing.T) {
	jar := tlcJar(t)

	// Its requests are in order: a CAS that never arrived, a read-back, a CAS
	// whose reply was lost and a read-back that finds the push.
	resend := histories["resend"](t)

	// a1 loses its first CAS to b1.
	retry := histories["retry on a newer manifest"](t)
	if t.Failed() {
		return
	}
	first := strings.Trim(string(resend.first.Version), `"`)
	lost := func(rs []histRequest) int {
		return slices.IndexFunc(rs, func(r histRequest) bool { return r.op == opCAS && r.store == http.StatusPreconditionFailed })
	}
	tests := map[string]struct {
		h     *conformance
		alter func(ps []histPush, rs []histRequest) []histRequest
	}{
		"a read-back that misses the commit": {resend, func(_ []histPush, rs []histRequest) []histRequest {
			rs[nth(rs, opGetManifest, 2)].version = first
			return rs
		}},
		"a resend without a read-back": {resend, func(_ []histPush, rs []histRequest) []histRequest {
			i := nth(rs, opGetManifest, 1)
			return slices.Delete(rs, i, i+1)
		}},
		"a manifest accepted without its head entry": {resend, func(_ []histPush, rs []histRequest) []histRequest {
			i := nth(rs, opGetEntry, 1)
			return slices.Delete(rs, i, i+1)
		}},
		"a commit without its entry": {resend, func(_ []histPush, rs []histRequest) []histRequest {
			i := nth(rs, opPutEntry, 0)
			return slices.Delete(rs, i, i+1)
		}},
		"a CAS before the entry": {resend, func(_ []histPush, rs []histRequest) []histRequest {
			e, c := &rs[nth(rs, opPutEntry, 0)], &rs[nth(rs, opCAS, 0)]
			e.start, e.end, c.start, c.end = c.start, c.end, e.start, e.end
			return rs
		}},
		"an index before its pack": {resend, func(_ []histPush, rs []histRequest) []histRequest {
			p, i := &rs[nth(rs, opPutPack, 0)], &rs[nth(rs, opPutIndex, 0)]
			p.start, p.end, i.start, i.end = i.start, i.end, p.start, p.end
			return rs
		}},
		"a push reported as a conflict": {resend, func(ps []histPush, rs []histRequest) []histRequest {
			ps[0].result = resConflict
			return rs
		}},
		"a manifest without the new pack": {resend, func(_ []histPush, rs []histRequest) []histRequest {
			editManifests(rs, func(m *histManifest) { m.packs = m.packs[:len(m.packs)-1] })
			return rs
		}},
		"a manifest without an old entry": {resend, func(_ []histPush, rs []histRequest) []histRequest {
			editManifests(rs, func(m *histManifest) { m.entries = m.entries[1:] })
			return rs
		}},
		"a manifest without the ref's move": {resend, func(_ []histPush, rs []histRequest) []histRequest {
			editManifests(rs, func(m *histManifest) { m.refs["a1"] = "init" })
			return rs
		}},
		"a state the entry doesn't sign": {resend, func(_ []histPush, rs []histRequest) []histRequest {
			editManifests(rs, func(m *histManifest) { m.signed = false })
			return rs
		}},
		"two winners of one CAS": {retry, func(_ []histPush, rs []histRequest) []histRequest {
			r := &rs[lost(rs)]
			r.store, r.version = http.StatusOK, "second winner"
			return rs
		}},
		"a retry on the old manifest": {retry, func(_ []histPush, rs []histRequest) []histRequest {
			i := lost(rs)
			for j := range rs[i+1:] {
				if r := &rs[i+1+j]; r.op == opCAS {
					r.ifMatch = rs[i].ifMatch
					break
				}
			}
			return rs
		}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ps, rs := slices.Clone(tt.h.pushes), slices.Clone(tt.h.requests)
			module := tt.h.module(ps, tt.alter(ps, rs))
			if module == tt.h.module(tt.h.pushes, tt.h.requests) {
				t.Fatal("the history is unchanged")
			}
			if checkTrace(t, jar, module) {
				t.Fatal("the model accepts the altered history")
			}
		})
	}
}

// editManifests edits a copy of every manifest in rs.
func editManifests(rs []histRequest, edit func(m *histManifest)) {
	for i := range rs {
		if m := rs[i].manifest; m != nil {
			c := *m
			c.refs, c.packs, c.entries = maps.Clone(m.refs), slices.Clone(m.packs), slices.Clone(m.entries)
			edit(&c)
			rs[i].manifest = &c
		}
	}
}
