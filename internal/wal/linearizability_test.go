package wal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anishathalye/porcupine"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/clocktest"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"

	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
)

func TestMain(m *testing.M) { gitexectest.Main(m) }

// linIn is a manifest read, a compaction, or a push that moves main from old
// to new.
type linIn struct {
	read     bool
	compact  bool
	old, new string
}

// linOut is the OID a read saw, or the result of a push.
type linOut struct {
	oid    string
	result string
}

// errPartitioned is a request that a partition between a writer and its store
// failed. The writer carries on, and a push that fails with it must not land.
var errPartitioned = errors.New("partitioned")

const (
	resOK       = "ok"
	resConflict = "conflict"
	resUnknown  = "unknown"
	// resFailed is a push that stopped before it sent the manifest CAS.
	resFailed = "failed"

	// resolve replaces resUnknown with one of these.
	resLanded = "unknown, landed"
	resAbsent = "unknown, not landed"
)

// resolve returns ops with the outcome of every unknown push taken from landed,
// which holds the new OID of every push in the log. The log must be read after the
// last operation in ops returned, so that a push it lacks landed after all of them
// or never. A landed push keeps its open end, because only its call bounds it.
//
// This accepts no history that leaving the outcomes open would refuse. If the log
// lost a push, a read of its OID or a push on top of it has no explanation.
func resolve(ops []porcupine.Operation, landed map[string]bool) []porcupine.Operation {
	ops = slices.Clone(ops)
	for i, op := range ops {
		in, iok := op.Input.(linIn)
		out, ook := op.Output.(linOut)
		if !iok || !ook || in.read || in.compact || out.result != resUnknown {
			continue
		}
		out.result = resAbsent
		if landed[in.new] {
			out.result = resLanded
		}
		ops[i].Output = out
	}
	return ops
}

// checkOutcomes checks that the log has every push that was acknowledged and none
// that failed or conflicted, given ops and landed as for resolve. The model can't
// see a push that lands after the last read.
func checkOutcomes(ops []porcupine.Operation, landed map[string]bool) error {
	var errs []error
	for _, op := range ops {
		in, iok := op.Input.(linIn)
		out, ook := op.Output.(linOut)
		if !iok || !ook || in.read || in.compact || out.result == resUnknown {
			continue
		}
		if want := out.result == resOK; landed[in.new] != want {
			errs = append(errs, fmt.Errorf("push %s->%s: %s, but in the log = %t", in.old, in.new, out.result, !want))
		}
	}
	return errors.Join(errs...)
}

// refModel is main as a register with compare-and-set. Every push writes a
// fresh OID, so main never returns to an old value. It takes the operations that
// resolve returns.
//
// An operation that is legal in every state and changes none can't make a history
// illegal. These have a partition of their own, because the checker would
// otherwise try every subset of those that overlap.
func refModel(compacting bool) porcupine.Model {
	noEffect := func(in linIn, out linOut) bool {
		if in.read {
			return false
		}

		// A compaction rewrites the manifest at the same seq, so a push that
		// loses its CAS to one conflicts while main is still at its old OID.
		return in.compact || out.result == resFailed || out.result == resAbsent || compacting && out.result == resConflict
	}
	return porcupine.Model{
		Partition: func(ops []porcupine.Operation) [][]porcupine.Operation {
			parts := make([][]porcupine.Operation, 2)
			for _, op := range ops {
				in, iok := op.Input.(linIn)
				out, ook := op.Output.(linOut)
				i := 0
				if iok && ook && noEffect(in, out) {
					i = 1
				}
				parts[i] = append(parts[i], op)
			}
			return slices.DeleteFunc(parts, func(p []porcupine.Operation) bool { return len(p) == 0 })
		},
		Init: func() any { return oidA },
		Step: func(state, in, out any) (bool, any) {
			s, sok := state.(string)
			i, iok := in.(linIn)
			o, ook := out.(linOut)
			if !sok || !iok || !ook {
				return false, state
			}
			if noEffect(i, o) {
				return true, s
			}
			if i.read {
				return o.oid == s, s
			}
			switch o.result {
			case resOK, resLanded:
				return s == i.old, i.new
			case resConflict:
				return s != i.old, s
			default:
				return false, s
			}
		},
		DescribeOperation: func(in, out any) string {
			i, iok := in.(linIn)
			o, ook := out.(linOut)
			if !iok || !ook {
				return fmt.Sprintf("%v -> %v", in, out)
			}
			if i.read {
				return "read -> " + short(o.oid)
			}
			if i.compact {
				return "compact: " + o.result
			}
			return fmt.Sprintf("push %s->%s: %s", short(i.old), short(i.new), o.result)
		},
	}
}

// short returns the distinctive end of an OID for the visualization.
func short(oid string) string {
	return oid[max(0, len(oid)-4):]
}

func refOf(m *margitv1.Manifest) string { return oidOf(m, "refs/heads/main") }

func oidOf(m *margitv1.Manifest, ref string) string {
	for _, r := range m.GetRefs() {
		if string(r.GetName()) == ref {
			return r.GetOid()
		}
	}
	return ""
}

type history struct {
	start time.Time
	mu    sync.Mutex
	ops   []porcupine.Operation
}

func (h *history) now() int64 { return time.Since(h.start).Nanoseconds() }

// gcClock is GC's clock, gcAhead of a wall time that advances with now. The
// system's wall clock can drift from now, and an observation timed by it could
// start in the history after its manifest read.
func (h *history) gcClock() time.Time { return h.start.Add(time.Since(h.start) + gcAhead) }

// observedAt returns the time in the ID of an observation on the scale of now,
// less than a millisecond early because a ULID drops the rest.
func (h *history) observedAt(id string) int64 {
	return ulid.Time(id).Add(-gcAhead).Sub(h.start).Nanoseconds()
}

func (h *history) add(client int, in linIn, out linOut, call, ret int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ops = append(h.ops, porcupine.Operation{ClientId: client, Input: in, Output: out, Call: call, Return: ret})
}

// pushTimeout bounds each push, so a fault that holds a request longer makes
// its outcome unknown.
const pushTimeout = 500 * time.Millisecond

type writerStore interface {
	objectstore.Getter
	objectstore.Putter
}

// sentPush is what a writer asked for, copied before the push so that nothing the
// push does to its arguments changes it.
type sentPush struct {
	account string
	updates []*margitv1.RefUpdate
}

// runWriters runs writers that each read the manifest and push a pack pushes
// times, and checks the history for linearizability and the bucket for objects
// that match their descriptors. It returns the count of each push result.
// Faults may only hit manifest CAS requests, so any failure but a timeout in an
// upload is an error, unless it is errCrashed or errPartitioned.
// With wrap set, writer c pushes through wrap(c, s). A writer whose store
// crashed stops. With compacting set, the pushes carry no pack, a compactor
// folds entries while the writers run, counted as "compact <result>", and GC
// runs alongside, with the counts of gcLoop after "gc ". If the manifest has
// review state, each push advances the index and also moves one of the other
// refs, and otherwise GC finds the nodes of an abandoned enable.
func runWriters(t *testing.T, s writerStore, writers, pushes int, compacting bool, wrap func(c int, s writerStore) writerStore) map[string]int { //nolint:revive // argument-limit: test helper.
	t.Helper()
	first, err := manifest.Read(t.Context(), s, repo)
	if err != nil {
		t.Fatal(err)
	}
	reviewed := first.Manifest.GetReview() != nil
	others := otherRefs(t, first.Manifest)
	var abandoned map[string]bool
	var trees *committedTrees
	if compacting {
		gs, ok := s.(gcStore)
		if !ok {
			t.Fatal("the store can't list or delete")
		}
		if !reviewed {
			abandoned = abandonEnable(t, gs)
		}
		trees = &committedTrees{gcStore: gs, roots: map[string]*committedTree{}}
		s = trees
	}
	h := &history{start: time.Now()}
	counts := map[string]int{}

	// sent holds each push by the OID it moves main to.
	sent := map[string]sentPush{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	done := make(chan struct{})
	var cwg sync.WaitGroup
	if compacting {
		cwg.Go(func() {
			res := compactLoop(t, s, h, writers+1, done)
			mu.Lock()
			for k, n := range res {
				counts["compact "+k] += n
			}
			mu.Unlock()
		})
		cwg.Go(func() {
			res := gcLoop(t, trees, h, writers+2, reviewed, abandoned, done)
			mu.Lock()
			for k, n := range res {
				counts["gc "+k] = n
			}
			mu.Unlock()
		})
	}
	for c := range writers {
		wg.Go(func() {
			ws := s
			if wrap != nil {
				ws = wrap(c, s)
			}
			w := wal.NewWriter(ws, guard(t, ws), signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repo: obsMarker})
			actor := wal.Actor{AccountID: fmt.Sprintf("01JF%022d", c+1)}
			for i := range pushes {
				if compacting {
					// Paces the run past the compactor's fold age.
					time.Sleep(50 * time.Millisecond)
				}
				call := h.now()
				snap, err := manifest.Read(context.Background(), ws, repo)
				if errors.Is(err, errCrashed) {
					return
				}
				if errors.Is(err, errPartitioned) {
					continue
				}
				if err != nil {
					t.Errorf("read: %v", err)
					return
				}
				cur := refOf(snap.Manifest)
				h.add(c, linIn{read: true}, linOut{oid: cur}, call, h.now())

				next := fmt.Sprintf("%020d%020d", c+1, i+1)
				call = h.now()
				ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
				var p *wal.Pack
				if !compacting {
					p = fakePack(next)
				}
				updates := move(cur, next)
				if len(others) > 0 {
					// Sorted refs move through the leaves, each of which has its turn
					// for about 4*pushTimeout. When GC first finds nodes to judge, some
					// that old are still live, and some were just replaced.
					name := others[int(time.Since(h.start)*250/(4*pushTimeout))%len(others)]
					updates = append(updates, &margitv1.RefUpdate{Ref: name, OldOid: oidOf(snap.Manifest, string(name)), NewOid: next})
				}
				want := sentPush{account: actor.AccountID}
				for _, u := range updates {
					want.updates = append(want.updates, proto.CloneOf(u))
				}
				mu.Lock()
				sent[next] = want
				mu.Unlock()

				// next is fresh, so it is the one commit that the push introduces.
				_, err = w.PushReview(ctx, actor, repo, snap, updates, p, nil, wal.Review{
					Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
						return []wal.IntroducedCommit{{OID: next}}, nil
					},
				})
				cancel()
				ret := h.now()
				var res string
				switch {
				case err == nil:
					res = resOK
				case errors.Is(err, wal.ErrConflict):
					res = resConflict
				case errors.Is(err, wal.ErrUnknownOutcome):
					res, ret = resUnknown, math.MaxInt64
				case errors.Is(err, errCrashed), errors.Is(err, errPartitioned), errors.Is(err, context.DeadlineExceeded):
					res = resFailed
				default:
					t.Errorf("push: %v", err)
					return
				}
				h.add(c, linIn{old: cur, new: next}, linOut{result: res}, call, ret)
				mu.Lock()
				counts[res]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	close(done)
	cwg.Wait()
	if len(abandoned) > 0 {
		t.Errorf("gc kept %d nodes of the abandoned enable: %v", len(abandoned), slices.Sorted(maps.Keys(abandoned)))
	}

	// A final read pins down the end state.
	call := h.now()
	final := verify(t, s)
	h.add(writers, linIn{read: true}, linOut{oid: final}, call, h.now())
	landed := verifyRefs(t, s, first.Manifest, sent)
	if reviewed {
		verifyIndex(t, s, first.Manifest)
	}

	if err := checkOutcomes(h.ops, landed); err != nil {
		t.Errorf("results contradict the log: %v", err)
	}
	model := refModel(compacting)
	res, info := porcupine.CheckOperationsVerbose(model, resolve(h.ops, landed), time.Minute)
	if res != porcupine.Ok {
		// Kept with go test -artifacts.
		path := t.ArtifactDir() + "/history.html"
		if err := porcupine.VisualizePath(model, info, path); err == nil {
			t.Logf("history written to %s", path)
		}
		t.Fatalf("history is %s, results %v", res, counts)
	}
	t.Logf("results %v", counts)
	return counts
}

// chain adds copies of r that inject each fault in turn, one every r.Skip+1
// matching calls, rounds times over.
func chain(s *fake.Store, r fake.Rule, rounds int, faults ...fake.Fault) {
	r.Times = 1
	for range rounds {
		for _, f := range faults {
			r.Fault = f
			s.Add(r)
		}
	}
}

func TestLinearizable(t *testing.T) {
	s := fake.New(nil)
	setup(t, s)
	chain(s, fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Cond: fake.CondIfMatch, Skip: 2}, 5,
		fake.DropResponse(),
		fake.FailAfter(objectstore.ErrPreconditionFailed),
		fake.FailAfter(objectstore.ErrUnknownOutcome),
		fake.Fail(objectstore.ErrUnknownOutcome),
		// Lands, but the reply outlasts the push.
		fake.DelayReply(time.Hour),
		// Outlasts the push and never lands.
		fake.Delay(time.Hour),
	)
	counts := runWriters(t, s, 8, 10, false, nil)
	if counts[resOK] == 0 || counts[resConflict] == 0 || counts[resUnknown] == 0 {
		t.Fatalf("results %v, want commits, conflicts and unknown outcomes", counts)
	}
}

// compactLoop compacts until done is closed. It folds the entries of a
// manifest it read at least twice pushTimeout ago, as the maintenance loop
// does with twice wal.CommitTimeout, so a writer's read-back still finds its
// entry. It returns the count of each result.
func compactLoop(t *testing.T, s writerStore, h *history, client int, done <-chan struct{}) map[string]int {
	t.Helper()
	c := compact.New(s, gitexectest.Runner(), t.TempDir(), time.Now)
	type reading struct {
		seq uint64
		at  time.Time
	}
	var seen []reading
	counts := map[string]int{}
	for {
		select {
		case <-done:
			return counts
		case <-time.After(time.Millisecond):
		}
		snap, err := manifest.Read(context.Background(), s, repo)
		if err != nil {
			t.Errorf("compactor read: %v", err)
			return counts
		}
		seen = append(seen, reading{snap.Manifest.GetSeq(), time.Now()})
		var foldTo uint64
		for _, r := range seen {
			if time.Since(r.at) >= 2*pushTimeout {
				foldTo = max(foldTo, r.seq)
			}
		}

		if foldTo == 0 {
			continue
		}
		call := h.now()
		ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
		got, err := c.Compact(ctx, repo, foldTo, true)
		cancel()
		ret := h.now()
		var res string
		switch {
		case err == nil && got.Manifest.GetCheckpoint().GetKey() == snap.Manifest.GetCheckpoint().GetKey():
			// Nothing was left to fold. Only this loop writes checkpoints.
			continue
		case err == nil:
			res = resOK
		case errors.Is(err, compact.ErrConflict):
			res = resConflict
		case errors.Is(err, compact.ErrUnknownOutcome):
			res, ret = resUnknown, math.MaxInt64
		case errors.Is(err, context.DeadlineExceeded):
			res = resFailed
		default:
			t.Errorf("compact: %v", err)
			return counts
		}
		h.add(client, linIn{compact: true}, linOut{result: res}, call, ret)
		counts[res]++
	}
}

// deleting counts deletes.
type deleting struct {
	gcStore
	n atomic.Int64
}

func (d *deleting) Delete(ctx context.Context, key string) error {
	err := d.gcStore.Delete(ctx, key)
	if err == nil {
		d.n.Add(1)
	}
	return err
}

type gcStore interface {
	objectstore.Getter
	objectstore.Lister
	objectstore.Putter
	objectstore.Deleter
}

const obsMarker = "initial-01JF000000000000000000000M"

// gcWindow is the age at which gcLoop's GC deletes unreferenced objects.
const gcWindow = 4 * pushTimeout

// gcAhead is how far gcLoop's GC clock runs ahead.
const gcAhead = gc.Retention - gcWindow

// storeReview gives the repository of setup 1,000 more refs, so that its index
// has several leaves, and commits an enable.
func storeReview(t *testing.T, s writerStore) {
	t.Helper()
	snap, err := manifest.Read(t.Context(), s, repo)
	if err != nil {
		t.Fatal(err)
	}
	updates := make([]*margitv1.RefUpdate, 1000)
	for i := range updates {
		updates[i] = &margitv1.RefUpdate{Ref: fmt.Appendf(nil, "refs/heads/%d", i), NewOid: oidA}
	}
	if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), time.Now).Push(t.Context(), wal.Actor{}, repo, snap, updates, nil, nil); err != nil {
		t.Fatal(err)
	}
	waltest.EnableReview(t, s, signingtest.Signer(), repo, obsMarker)
}

// otherRefs returns the refs of m except main, in the order of the review index.
// A key has a digest of the ref, so the order isn't that of the names.
func otherRefs(t *testing.T, m *margitv1.Manifest) [][]byte {
	t.Helper()
	names := map[string][]byte{}
	for _, r := range m.GetRefs() {
		if string(r.GetName()) != "refs/heads/main" {
			names[string(refKey(t, r.GetName()))] = r.GetName()
		}
	}
	refs := make([][]byte, 0, len(names))
	for _, key := range slices.Sorted(maps.Keys(names)) {
		refs = append(refs, names[key])
	}
	return refs
}

func refKey(t *testing.T, ref []byte) []byte {
	t.Helper()
	key, err := reviewindex.RefKey(ref)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// verifyRefs replays the pushes since first on its refs, and checks that the
// manifest has exactly the refs they leave. The model covers only main. Each push
// must have the account and updates in sent, which holds them by the new OID of
// main, and must move each ref from where the pushes before left it. It returns the
// new OID of main in each push.
func verifyRefs(t *testing.T, s objectstore.Getter, first *margitv1.Manifest, sent map[string]sentPush) map[string]bool {
	t.Helper()
	snap, err := manifest.Read(t.Context(), s, repo)
	if err != nil {
		t.Fatal(err)
	}
	want := refsOf(first)
	landed := map[string]bool{}
	for _, e := range committed(t, s, snap.Manifest) {
		if e.GetSeq() <= first.GetSeq() {
			continue
		}
		updates := e.GetPush().GetUpdates()
		if len(updates) == 0 {
			t.Fatalf("entry %d has no updates", e.GetSeq())
		}
		push := sent[updates[0].GetNewOid()]
		if !slices.EqualFunc(updates, push.updates, func(a, b *margitv1.RefUpdate) bool { return proto.Equal(a, b) }) {
			t.Fatalf("entry %d has updates %v, which no writer sent", e.GetSeq(), updates)
		}
		if e.GetActorAccountId() != push.account {
			t.Fatalf("entry %d has account %q, but %q sent the push", e.GetSeq(), e.GetActorAccountId(), push.account)
		}
		landed[updates[0].GetNewOid()] = true
		for _, u := range updates {
			ref := string(u.GetRef())
			if u.GetOldOid() != want[ref] {
				t.Fatalf("entry %d moves %s from %s, but the entries before left it at %s", e.GetSeq(), ref, u.GetOldOid(), want[ref])
			}
			want[ref] = u.GetNewOid()
		}
	}
	got := refsOf(snap.Manifest)
	for ref, oid := range want {
		if got[ref] != oid {
			t.Errorf("%s is at %q, but the entries leave it at %s", ref, got[ref], oid)
		}
	}
	if len(got) != len(want) {
		t.Errorf("the manifest has %d refs, but the entries leave %d", len(got), len(want))
	}
	return landed
}

// verifyIndex checks that the stored manifest has version 3 and a complete and
// whole index. It must hold the records of the enable that committed first and of
// every push since, and no others. verifyRefs must have checked the entries' accounts
// and updates against what the writers sent.
func verifyIndex(t *testing.T, s objectstore.Getter, first *margitv1.Manifest) {
	t.Helper()
	snap, err := guard(t, s).Read(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	m := snap.Manifest
	r := m.GetReview()
	if m.GetSchemaVersion() != manifest.ReviewSchemaVersion || r.GetThroughSeq() != m.GetSeq() || r.GetMarker() != obsMarker {
		t.Fatalf("version %d with review state %v at seq %d, want a complete index in version %d", m.GetSchemaVersion(), r, m.GetSeq(), manifest.ReviewSchemaVersion)
	}

	// Walk checks every node against its reference, which the decoders don't.
	if err := reviewindex.Walk(t.Context(), s, reviewindex.Tree{RepoID: repo, ManifestVersion: m.GetSchemaVersion(), Review: r}, func(string) error { return nil }); err != nil {
		t.Fatalf("index: %v", err)
	}

	want := map[string]uint64{}
	for _, ref := range first.GetRefs() {
		want[string(refKey(t, ref.GetName()))] = first.GetSeq()
	}
	pushes := 0
	for _, e := range committed(t, s, m) {
		if e.GetSeq() == first.GetSeq() && e.GetEnableReview() == nil {
			t.Fatalf("entry %d is no enable", e.GetSeq())
		}
		if e.GetSeq() <= first.GetSeq() {
			continue
		}
		pushes++
		for _, u := range e.GetPush().GetUpdates() {
			want[string(refKey(t, u.GetRef()))] = e.GetSeq()
			if string(u.GetRef()) != "refs/heads/main" {
				continue
			}
			key, err := reviewindex.IntroducerKey(u.GetNewOid(), e.GetActorAccountId())
			if err != nil {
				t.Fatal(err)
			}
			want[string(key)] = e.GetSeq()
		}
	}
	if pushes == 0 {
		t.Fatal("no push since the enable")
	}
	got := indexRecords(t, s, r.GetRoot())
	for key, seq := range want {
		if n, ok := got[key]; !ok || n != seq {
			t.Errorf("record %x = seq %d, %v, want seq %d", key, n, ok, seq)
		}
	}
	for key, seq := range got {
		if _, ok := want[key]; !ok {
			t.Errorf("record %x at seq %d, which no entry implies", key, seq)
		}
	}
}

// indexRecords returns the seq of every record in the index under root.
func indexRecords(t *testing.T, s objectstore.Getter, root *margitv1.ObjectRef) map[string]uint64 {
	t.Helper()
	read := func(key string) []byte {
		o, err := s.Get(t.Context(), key, "")
		if err != nil {
			t.Fatalf("index: %v", err)
		}
		defer func() { _ = o.Body.Close() }()
		b, err := io.ReadAll(o.Body)
		if err != nil {
			t.Fatalf("index: %v", err)
		}
		return b
	}
	records := map[string]uint64{}
	var collect func(n *reviewindex.Node, err error)
	collect = func(n *reviewindex.Node, err error) {
		if err != nil {
			t.Fatalf("index: %v", err)
		}
		for _, rec := range n.Records {
			records[string(rec.Key)] = rec.Seq
		}
		for i, c := range n.Children {
			collect(n.DecodeChild(i, read(c.GetNode().GetKey())))
		}
	}
	collect(reviewindex.DecodeRoot(read(root.GetKey()), repo))
	return records
}

// uncommitted stores only review nodes and reports success for every other
// object, as if an enable stopped after it uploaded its nodes.
type uncommitted struct{ writerStore }

func (u uncommitted) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if !strings.HasPrefix(key, "repos/"+repo+"/review/") {
		return "", nil
	}
	return u.writerStore.Put(ctx, key, body, size, cond)
}

// abandonEnable stores the nodes of an enable that never commits, waits until GC
// counts them as older than its window, and returns their keys.
func abandonEnable(t *testing.T, s gcStore) map[string]bool {
	t.Helper()
	waltest.EnableReview(t, uncommitted{s}, signingtest.Signer(), repo, obsMarker)
	nodes := map[string]bool{}
	for e, err := range s.List(t.Context(), "repos/"+repo+"/review/", "") {
		if err != nil {
			t.Fatalf("list abandoned nodes: %v", err)
		}
		nodes[e.Key] = true
	}

	// The extra second covers LastModified's precision on S3.
	time.Sleep(gcWindow + time.Second)
	return nodes
}

// committedTrees is a store that records the review tree of every committed
// manifest, whether GC reads that manifest or not. A manifest is committed if a
// Put of it succeeds or a Get returns it. That misses none, even if the reply to
// its Put is lost, because a writer needs its version to replace it.
type committedTrees struct {
	gcStore
	mu    sync.Mutex
	roots map[string]*committedTree
}

// committedTree is the review tree under one root.
type committedTree struct {
	review *margitv1.ReviewState

	// main is the OID of main in the manifest that names the root.
	main string

	// last is the start of the latest request that showed the manifest committed,
	// so the manifest was still current then or later.
	last time.Time

	// nodes are the keys in the tree, once walk has read it.
	nodes []string
}

func (c *committedTrees) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	start := time.Now()
	o, err := c.gcStore.Get(ctx, key, v)
	if err != nil || key != manifest.Key(repo) {
		return o, err
	}
	stored := o.Body
	defer func() { _ = stored.Close() }()
	b, err := io.ReadAll(stored)
	if err != nil {
		return nil, err
	}
	o.Body = io.NopCloser(bytes.NewReader(b))
	return o, c.record(b, start)
}

func (c *committedTrees) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key != manifest.Key(repo) {
		return c.gcStore.Put(ctx, key, body, size, cond)
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	start := time.Now()
	v, err := c.gcStore.Put(ctx, key, bytes.NewReader(b), size, cond)
	if err != nil {
		return v, err
	}
	return v, c.record(b, start)
}

// record notes that the manifest b was committed at start or later.
func (c *committedTrees) record(b []byte, start time.Time) error {
	m, err := manifest.Decode(repo, b)
	if err != nil {
		return err
	}
	if m.GetReview() == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := m.GetReview().GetRoot().GetKey()
	tree := c.roots[key]
	if tree == nil {
		tree = &committedTree{review: m.GetReview(), main: refOf(m)}
		c.roots[key] = tree
	}
	if start.After(tree.last) {
		tree.last = start
	}
	return nil
}

// walk reads each tree recorded since the last call. It fails if a node of one is
// already gone.
func (c *committedTrees) walk(ctx context.Context) error {
	c.mu.Lock()
	var trees []*committedTree
	for _, tree := range c.roots {
		if tree.nodes == nil {
			trees = append(trees, tree)
		}
	}
	c.mu.Unlock()
	for _, tree := range trees {
		var nodes []string
		if err := reviewindex.Walk(ctx, c.gcStore, reviewindex.Tree{RepoID: repo, ManifestVersion: manifest.ReviewSchemaVersion, Review: tree.review}, func(key string) error {
			nodes = append(nodes, key)
			return nil
		}); err != nil {
			return fmt.Errorf("seq %d: %w", tree.review.GetThroughSeq(), err)
		}
		c.mu.Lock()
		tree.nodes = nodes
		c.mu.Unlock()
	}
	return nil
}

// named returns the last time a committed manifest is known to have named node,
// and false if none did.
func (c *committedTrees) named(node string) (last time.Time, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, tree := range c.roots {
		if slices.Contains(tree.nodes, node) {
			ok = true
			if tree.last.After(last) {
				last = tree.last
			}
		}
	}
	return last, ok
}

// mainAt returns the OID of main in the manifest that named root.
func (c *committedTrees) mainAt(root string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if tree := c.roots[root]; tree != nil {
		return tree.main, nil
	}
	return "", fmt.Errorf("no committed manifest named root %s", root)
}

// observations makes GC record the stored review state. open returns the OID of
// main when a record was made.
func observations(t *testing.T, trees *committedTrees) (o gc.Observations, open func(id string, record []byte) (oid string, err error)) {
	t.Helper()
	k, err := token.NewKey(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	o = gc.Observations{
		Markers: map[string]string{repo: obsMarker},
		Read:    guard(t, trees).Read,
		Seal: func(repoID, id, marker string, r *margitv1.ReviewState) ([]byte, error) {
			return token.SealObservation(k, repoID, id, marker, r)
		},
		Open: func(repoID, id, marker string, record []byte) (*margitv1.ReviewState, error) {
			return token.OpenObservation(token.Keys{k.ID: k}, repoID, id, marker, record)
		},
	}
	return o, func(id string, record []byte) (string, error) {
		r, err := token.OpenObservation(token.Keys{k.ID: k}, repo, id, obsMarker, record)
		if err != nil {
			return "", err
		}
		return trees.mainAt(r.GetRoot().GetKey())
	}
}

// deletedReview returns the review nodes that a GC run logged as deleted, and
// the number of observations.
func deletedReview(log io.Reader) (nodes []string, retired int, err error) {
	for d := json.NewDecoder(log); ; {
		var line struct{ Msg, Key string }
		if err := d.Decode(&line); errors.Is(err, io.EOF) {
			return nodes, retired, nil
		} else if err != nil {
			return nil, 0, err
		}
		if line.Msg != "gc: deleted" {
			continue
		}
		if strings.HasPrefix(line.Key, "repos/"+repo+"/review/") {
			nodes = append(nodes, line.Key)
		}
		if strings.HasPrefix(line.Key, "repos/"+repo+"/review-observations/") {
			retired++
		}
	}
}

// gcLoop runs GC until done is closed and returns the number of deleted review
// nodes that a committed manifest had named, of those in abandoned, of others that
// none had named, of other deletes, of observations, of deleted observations and of
// runs that lost the reply to an observation. No deleted node may have been named
// recently, and GC has to delete all of abandoned, which loses them. Each observation
// goes in h as a read of main between the time in its ID and the end of the run
// that wrote it. GC's clock runs ahead, so it deletes unreferenced objects gcWindow old.
// Pushes and compactions send their last CAS within pushTimeout, as
// wal.MaxCommitDelay bounds them in production, and the margin covers
// LastModified's one-second precision on S3.
func gcLoop(t *testing.T, s *committedTrees, h *history, client int, reviewed bool, abandoned map[string]bool, done <-chan struct{}) map[string]int { //nolint:revive // argument-limit: test helper.
	t.Helper()
	b, err := names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, RepoId: repo})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(context.Background(), names.Key("acme", "app"), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Errorf("claim: %v", err)
		return nil
	}
	d := &deleting{gcStore: s}
	o, open := observations(t, s)
	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, nil))
	g := gc.New(d, h.gcClock, log).WithObservations(o)
	counts := map[string]int{}
	replaced, orphans := map[string]bool{}, map[string]bool{}
	seen := map[string]bool{}
	prefix := "repos/" + repo + "/review-observations/"
	for {
		time.Sleep(50 * time.Millisecond)

		// On a fast machine the writers can finish before a replaced node, or
		// without review state another object, is old enough to delete. GC can also
		// need another run for the rest of the abandoned nodes.
		counts["deleted"] = int(d.n.Load()) - len(replaced) - len(orphans) - counts["deleted abandoned nodes"] - counts["retired"]
		finished := false
		select {
		case <-done:
			finished = true
		default:
		}

		// The last run can have deleted nodes of a tree that wasn't read yet, and
		// reading it now fails. After done, no more trees come.
		if err := s.walk(context.Background()); err != nil {
			t.Errorf("tree of a committed manifest: %v", err)
			return counts
		}
		collected := len(replaced) > 0 || !reviewed && counts["deleted"] > 0 && len(abandoned) == 0
		if finished && (collected || time.Since(h.start) > time.Minute) {
			return counts
		}
		out.Reset()
		start := time.Now()
		err := g.Run(context.Background())
		ret := h.now()
		if errors.Is(err, objectstore.ErrUnknownOutcome) {
			counts["lost"]++
		} else if err != nil {
			t.Errorf("gc: %v", err)
			return counts
		}
		nodes, retired, err := deletedReview(&out)
		if err != nil {
			t.Errorf("gc log: %v", err)
			return counts
		}
		counts["retired"] += retired
		for _, k := range nodes {
			if abandoned[k] {
				delete(abandoned, k)
				counts["deleted abandoned nodes"]++
				continue
			}

			// A push that lost its CAS leaves nodes that no manifest named. If a
			// manifest committed during this run named the node, the next walk fails.
			last, ok := s.named(k)
			if !ok {
				orphans[k] = true
				continue
			}

			// GC waits gcWindow, and the rest is margin for LastModified.
			if age := start.Sub(last); age < pushTimeout {
				t.Errorf("gc deleted %s, which a manifest named %v before the run", k, age)
			}
			replaced[k] = true
		}
		counts["deleted replaced nodes"], counts["deleted orphan nodes"] = len(replaced), len(orphans)
		for e, err := range s.List(context.Background(), prefix, "") {
			if err != nil {
				t.Errorf("list observations: %v", err)
				return counts
			}
			if seen[e.Key] {
				continue
			}
			seen[e.Key] = true
			id := strings.TrimPrefix(e.Key, prefix)
			var record []byte
			o, err := s.Get(context.Background(), e.Key, "")
			if err == nil {
				record, err = io.ReadAll(o.Body)
				_ = o.Body.Close()
			}
			if err != nil {
				t.Errorf("read observation: %v", err)
				return counts
			}
			oid, err := open(id, record)
			if err != nil {
				t.Errorf("observation %s: %v", id, err)
				return counts
			}
			h.add(client, linIn{read: true}, linOut{oid: oid}, h.observedAt(id), ret)
			counts["observed"]++
		}
	}
}

// simulate returns a history of clients that each read main and push to it
// pushes times, with a compactor and GC observations alongside, and the new OIDs
// that landed. A push or compaction has one instant in its interval at which it
// takes effect, and the simulation runs them in the order of those instants.
func simulate(seed uint64, clients, pushes int) (ops []porcupine.Operation, landed map[string]bool) {
	rnd := rand.New(rand.NewPCG(seed, 0))
	landed = map[string]bool{}
	main := oidA
	type client struct {
		call, at int64
		read     bool
		old      string
		pushes   int
	}
	cs := make([]client, clients+2)
	for c := range cs {
		cs[c] = client{call: int64(c), at: int64(c) + 1 + rnd.Int64N(20), read: true}
	}
	for {
		// The compactor and GC, the last two, stop with the writers.
		c := -1
		for i := range clients {
			if cs[i].pushes < pushes && (c < 0 || cs[i].at < cs[c].at) {
				c = i
			}
		}
		if c < 0 {
			break
		}
		for i := clients; i < len(cs); i++ {
			if cs[i].at < cs[c].at {
				c = i
			}
		}
		cl := &cs[c]
		ret := cl.at + 1 + rnd.Int64N(20)
		op := porcupine.Operation{ClientId: c, Call: cl.call, Return: ret}
		wait := int64(50)
		switch {
		case c == clients:
			op.Input, op.Output = linIn{compact: true}, linOut{result: resOK}
			if rnd.IntN(5) == 0 {
				op.Output, op.Return = linOut{result: resUnknown}, math.MaxInt64
			}
			wait = 500
		case c == clients+1:
			// An observation spans the GC run that wrote it.
			ret += 1000
			op.Input, op.Output, op.Return = linIn{read: true}, linOut{oid: main}, ret
			wait = 500
		case cl.read:
			cl.old, wait = main, 0
			op.Input, op.Output = linIn{read: true}, linOut{oid: main}
		default:
			next := fmt.Sprintf("%020d%020d", c+1, cl.pushes+1)
			cl.pushes++
			lands := cl.old == main && rnd.IntN(3) > 0
			if lands {
				main = next
				landed[next] = true
			}
			res := resOK
			switch n := rnd.IntN(10); {
			case n < 3:
				res, op.Return = resUnknown, math.MaxInt64
			case !lands && n < 4:
				res = resFailed
			case !lands:
				res = resConflict
			}
			op.Input, op.Output = linIn{old: cl.old, new: next}, linOut{result: res}
		}
		ops = append(ops, op)
		if c < clients {
			cl.read = !cl.read
		}
		cl.call = ret + wait
		cl.at = cl.call + 1 + rnd.Int64N(100)
	}
	end := int64(math.MaxInt64 - 2)
	return append(ops, porcupine.Operation{ClientId: clients, Input: linIn{read: true}, Output: linOut{oid: main}, Call: end, Return: end + 1}), landed
}

// TestCheckManyUnknown checks a history of the size that TestLinearizableCompactS3
// records, and that the checker refuses it after each change that no run may show.
// With this seed, a check that leaves the outcomes of the unknown pushes open and
// has one partition takes more than a minute, and either change alone more than 20
// seconds.
func TestCheckManyUnknown(t *testing.T) {
	ops, landed := simulate(35, 8, 40)
	counts := map[string]int{}
	for _, op := range resolve(ops, landed) {
		in, iok := op.Input.(linIn)
		out, ook := op.Output.(linOut)
		if iok && ook && !in.read && !in.compact {
			counts[out.result]++
		}
	}
	wantCounts(t, counts, resOK, resConflict, resFailed, resLanded, resAbsent)
	if n := counts[resLanded] + counts[resAbsent]; n < 88 {
		t.Fatalf("%d unknown pushes, want at least the 88 of the run that timed out", n)
	}

	if err := checkOutcomes(ops, landed); err != nil {
		t.Fatalf("simulated results contradict the log: %v", err)
	}

	// find returns the index of the first push with a result, among those whose OID
	// a later read saw if seen is set.
	find := func(result string, seen bool) (int, linIn) {
		for i, op := range resolve(ops, landed) {
			in, iok := op.Input.(linIn)
			out, ook := op.Output.(linOut)
			if !iok || !ook || in.read || in.compact || out.result != result {
				continue
			}
			if !seen || slices.ContainsFunc(ops, func(r porcupine.Operation) bool { return r.Output == linOut{oid: in.new} }) {
				return i, in
			}
		}
		t.Fatalf("no push is %s", result)
		return 0, linIn{}
	}
	ok, _ := find(resOK, true)
	conflict, _ := find(resConflict, false)
	unknown, seen := find(resLanded, true)
	_, absent := find(resAbsent, false)
	for _, tc := range []struct {
		name   string
		change func(ops []porcupine.Operation, landed map[string]bool)
		want   porcupine.CheckResult
	}{
		{"unchanged", func([]porcupine.Operation, map[string]bool) {}, porcupine.Ok},
		{"log lost a push", func(_ []porcupine.Operation, landed map[string]bool) {
			delete(landed, seen.new)
		}, porcupine.Illegal},
		{"log has a push that never landed", func(_ []porcupine.Operation, landed map[string]bool) {
			landed[absent.new] = true
		}, porcupine.Illegal},
		{"failed push landed", func(ops []porcupine.Operation, _ map[string]bool) {
			ops[ok].Output = linOut{result: resFailed}
		}, porcupine.Illegal},
		{"conflicting push landed", func(ops []porcupine.Operation, _ map[string]bool) {
			ops[ok].Output = linOut{result: resConflict}
		}, porcupine.Illegal},
		{"acknowledged push lost", func(ops []porcupine.Operation, _ map[string]bool) {
			ops[conflict].Output = linOut{result: resOK}
		}, porcupine.Illegal},
		{"unknown push seen before its call", func(ops []porcupine.Operation, _ map[string]bool) {
			ops[unknown].Call = math.MaxInt64 - 3
		}, porcupine.Illegal},
		{"stale last read", func(ops []porcupine.Operation, _ map[string]bool) {
			ops[len(ops)-1].Output = linOut{oid: oidA}
		}, porcupine.Illegal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops, landed := slices.Clone(ops), maps.Clone(landed)
			tc.change(ops, landed)
			if res := porcupine.CheckOperationsTimeout(refModel(true), resolve(ops, landed), time.Minute); res != tc.want {
				t.Errorf("history is %s, want %s", res, tc.want)
			}
		})
	}
}

// TestCheckOutcomes checks pushes whose result only the log can contradict,
// because the model accepts the history. A push whose outcome is unknown may
// still land after the last read.
func TestCheckOutcomes(t *testing.T) {
	for _, tc := range []struct {
		result  string
		read    string
		commits bool
		wantErr bool
	}{
		{result: resFailed, read: oidA, commits: true, wantErr: true},
		{result: resConflict, read: oidA, commits: true, wantErr: true},
		{result: resOK, read: oidB, commits: false, wantErr: true},
		{result: resUnknown, read: oidA, commits: true},
		{result: resFailed, read: oidA, commits: false},
		{result: resConflict, read: oidA, commits: false},
		{result: resOK, read: oidB, commits: true},
		{result: resUnknown, read: oidA, commits: false},
	} {
		t.Run(fmt.Sprintf("%s commits=%t", tc.result, tc.commits), func(t *testing.T) {
			s := fake.New(nil)
			first := setup(t, s)
			ret := int64(2)
			if tc.result == resUnknown {
				ret = math.MaxInt64
			}
			ops := []porcupine.Operation{
				{ClientId: 0, Input: linIn{old: oidA, new: oidB}, Output: linOut{result: tc.result}, Call: 1, Return: ret},
				{ClientId: 1, Input: linIn{read: true}, Output: linOut{oid: tc.read}, Call: 3, Return: 4},
			}

			// The commit comes after the last read in ops and before the log is read.
			if tc.commits {
				if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, first, move(oidA, oidB), nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			landed := verifyRefs(t, s, first.Manifest, map[string]sentPush{oidB: {updates: move(oidA, oidB)}})

			if res := porcupine.CheckOperationsTimeout(refModel(true), resolve(ops, landed), time.Minute); res != porcupine.Ok {
				t.Errorf("history is %s, want %s", res, porcupine.Ok)
			}
			if err := checkOutcomes(ops, landed); (err != nil) != tc.wantErr {
				t.Errorf("checkOutcomes: %v, want an error = %t", err, tc.wantErr)
			}
		})
	}
}

// TestCommittedTrees checks that a tree is recorded if nothing read its manifest
// before the next commit or the reply to its CAS was lost, but not if its CAS
// failed, and that walk misses a deleted node.
func TestCommittedTrees(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		setup(t, s)
		c := &committedTrees{gcStore: s, roots: map[string]*committedTree{}}
		snap := waltest.EnableReview(t, c, signingtest.Signer(), repo, obsMarker)
		w := wal.NewWriter(c, guard(t, c), signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repo: obsMarker})
		push := func(from manifest.Snapshot, next string) (manifest.Snapshot, error) {
			return w.PushReview(t.Context(), wal.Actor{}, repo, from, move(refOf(from.Manifest), next), nil, nil, wal.Review{
				Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
					return []wal.IntroducedCommit{{OID: next}}, nil
				},
			})
		}
		root := func(snap manifest.Snapshot) string { return snap.Manifest.GetReview().GetRoot().GetKey() }

		start := time.Now()
		time.Sleep(time.Second)
		second, err := push(snap, oidB)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repo), Times: 1, Fault: fake.DropResponse()})
		third, err := push(second, oidC)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := push(snap, oidC); !errors.Is(err, wal.ErrConflict) {
			t.Fatalf("push on a replaced manifest: %v, want ErrConflict", err)
		}
		if err := c.walk(t.Context()); err != nil {
			t.Fatal(err)
		}

		for i, snap := range []manifest.Snapshot{snap, second, third} {
			last, ok := c.named(root(snap))
			if want := start.Add(time.Duration(i) * time.Second); !ok || !last.Equal(want) {
				t.Errorf("root %d last named at %v, %v, want %v", i, last, ok, want)
			}
			if main, err := c.mainAt(root(snap)); err != nil || main != refOf(snap.Manifest) {
				t.Errorf("root %d has main at %s, %v, want %s", i, main, err, refOf(snap.Manifest))
			}
		}
		if len(c.roots) != 3 {
			t.Errorf("%d roots, want 3", len(c.roots))
		}

		fourth, err := push(third, oidA)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(t.Context(), root(fourth)); err != nil {
			t.Fatal(err)
		}
		if err := c.walk(t.Context()); !errors.Is(err, objectstore.ErrNotFound) {
			t.Errorf("walk after the delete of a root: %v, want ErrNotFound", err)
		}
	})
}

// TestHistoryObservedAt checks that an observation never starts after the clock
// reading its ID came from, and less than a millisecond before it.
func TestHistoryObservedAt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The bubble starts on a whole second, which would hide the start's own
		// fraction of a millisecond.
		time.Sleep(400 * time.Microsecond)
		h := &history{start: time.Now()}
		for _, d := range []time.Duration{0, 1, 599_998, 1, 1, time.Millisecond - 1, time.Minute} {
			time.Sleep(d)
			call, now := h.observedAt(ulid.New(h.gcClock())), h.now()
			if call > now || call <= now-time.Millisecond.Nanoseconds() {
				t.Errorf("observed at %v, want at most 1ms before %v", time.Duration(call), time.Duration(now))
			}
		}
	})
}

// TestHistoryObservedAtWallClock checks the same after the system's wall clock
// has moved against the monotonic one. It needs real time, because times in a
// synctest bubble have no monotonic reading.
func TestHistoryObservedAtWallClock(t *testing.T) {
	for _, d := range []time.Duration{-time.Hour, time.Hour} {
		h := &history{start: clocktest.Suspend(time.Now(), d)}
		before := h.now()
		call := h.observedAt(ulid.New(h.gcClock()))
		after := h.now()
		if call > after || call <= before-time.Millisecond.Nanoseconds() {
			t.Errorf("start moved by %v: observed at %v, want at most 1ms before %v to %v", d, time.Duration(call), time.Duration(before), time.Duration(after))
		}
	}
}

// wantCounts fails the test if a result in want never occurred.
func wantCounts(t *testing.T, counts map[string]int, want ...string) {
	t.Helper()
	for _, k := range want {
		if counts[k] == 0 {
			t.Errorf("no %q in results %v", k, counts)
		}
	}
}

// checkCompact checks the results that TestLinearizableCompact and
// TestLinearizableCompactS3 share.
func checkCompact(t *testing.T, s objectstore.Getter, reviewed bool, counts map[string]int) {
	t.Helper()
	wantCounts(t, counts, resOK, "compact "+resOK, "gc deleted")
	if reviewed {
		wantCounts(t, counts, "gc observed", "gc deleted replaced nodes", "gc retired")
	} else {
		wantCounts(t, counts, "gc deleted abandoned nodes")
	}
	if snap, err := manifest.Read(t.Context(), s, repo); err != nil || snap.Manifest.GetCheckpoint() == nil {
		t.Fatalf("manifest = %v, %v, want a checkpoint", snap.Manifest, err)
	}
}

// TestLinearizableCompact runs once on a version 2 manifest, and once on a
// version 3 manifest with a stored review index.
func TestLinearizableCompact(t *testing.T) {
	for _, reviewed := range []bool{false, true} {
		t.Run(fmt.Sprintf("review=%t", reviewed), func(t *testing.T) {
			t.Parallel()
			s := fake.New(nil)
			setup(t, s)
			if reviewed {
				storeReview(t, s)
			}
			chain(s, fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Cond: fake.CondIfMatch, Skip: 2}, 5,
				fake.DropResponse(),
				fake.FailAfter(objectstore.ErrPreconditionFailed),
				fake.FailAfter(objectstore.ErrUnknownOutcome),
				fake.Fail(objectstore.ErrUnknownOutcome),
				fake.DelayReply(time.Hour),
				fake.Delay(time.Hour),
			)
			chain(s, fake.Rule{Op: fake.OpPut, Key: "repos/*/review-observations/*", Cond: fake.CondCreateOnly, Skip: 2}, 2,
				fake.DropResponse(),
				fake.Fail(objectstore.ErrUnknownOutcome),
			)
			counts := runWriters(t, s, 8, 100, true, nil)
			checkCompact(t, s, reviewed, counts)
			if reviewed {
				wantCounts(t, counts, "gc lost")
			}
		})
	}
}
