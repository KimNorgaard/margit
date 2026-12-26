package wal_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anishathalye/porcupine"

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
)

// refModel is main as a register with compare-and-set. Every push writes a
// fresh OID, so main never returns to an old value.
var refModel = porcupine.Model{
	Init: func() any { return oidA },
	Step: func(state, in, out any) (bool, any) {
		s, sok := state.(string)
		i, iok := in.(linIn)
		o, ook := out.(linOut)
		if !sok || !iok || !ook {
			return false, state
		}
		if i.read {
			return o.oid == s, s
		}
		if i.compact {
			return true, s
		}
		switch o.result {
		case resOK:
			return s == i.old, i.new
		case resConflict:
			return s != i.old, s
		case resFailed:
			return true, s
		default:
			// An unknown push may land at any point after its call. Its return
			// time is the end of the history, so the checker can also place it
			// last, where it changes nothing that is checked.
			if s == i.old {
				return true, i.new
			}
			return true, s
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

// short returns the distinctive end of an OID for the visualization.
func short(oid string) string {
	return oid[max(0, len(oid)-4):]
}

func refOf(m *margitv1.Manifest) string {
	for _, r := range m.GetRefs() {
		if string(r.GetName()) == "refs/heads/main" {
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

// runWriters runs writers that each read the manifest and push a pack pushes
// times, and checks the history for linearizability and the bucket for objects
// that match their descriptors. It returns the count of each push result.
// Faults may only hit manifest CAS requests, so any failure but a timeout in an
// upload is an error, unless it is errCrashed or errPartitioned.
// With wrap set, writer c pushes through wrap(c, s). A writer whose store
// crashed stops. With compacting set, the pushes carry no pack, a compactor
// folds entries while the writers run, counted as "compact <result>", and GC
// runs alongside, with the counts of gcLoop after "gc ".
func runWriters(t *testing.T, s writerStore, writers, pushes int, compacting bool, wrap func(c int, s writerStore) writerStore) map[string]int { //nolint:revive // argument-limit: test helper.
	t.Helper()
	var abandoned map[string]bool
	if compacting {
		gs, ok := s.(gcStore)
		if !ok {
			t.Fatal("the store can't list or delete")
		}
		abandoned = abandonEnable(t, gs)
	}
	h := &history{start: time.Now()}
	counts := map[string]int{}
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
			res := gcLoop(t, s, h, writers+2, abandoned, done)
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
			w := wal.NewWriter(ws, guard(t, ws), signingtest.Signer(), time.Now)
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
				_, err = w.Push(ctx, wal.Actor{}, repo, snap, move(cur, next), p, nil)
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

	// A final read pins down the end state.
	call := h.now()
	final := verify(t, s)
	h.add(writers, linIn{read: true}, linOut{oid: final}, call, h.now())

	model := refModel
	if compacting {
		// A compaction rewrites the manifest at the same seq, so a push that
		// loses its CAS to one conflicts while main is still at its old OID.
		model.Step = func(state, in, out any) (bool, any) {
			if o, ok := out.(linOut); ok && o.result == resConflict {
				return true, state
			}
			return refModel.Step(state, in, out)
		}
	}
	res, info := porcupine.CheckOperationsVerbose(model, h.ops, time.Minute)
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

// reviewTrees holds the review index that commits would have written. The
// writers here commit without review state, so only GC's reads of the manifest
// build it.
type reviewTrees struct {
	s     gcStore
	start time.Time
	root  *margitv1.ObjectRef
	seq   uint64

	// keys are those of the refs, in the order of the index. A key has a digest
	// of the ref, so the order isn't that of the names.
	keys [][]byte

	// oids maps the key of each root to the OID of main in its manifest, and
	// named each node to the last time a manifest that GC read named it.
	oids  map[string]string
	named map[string]time.Time

	// abandoned are the nodes of an enable that never committed. The manifest
	// has no review state until GC has deleted them all, so it can't judge them
	// by an observation.
	abandoned map[string]bool
}

// newReviewTrees returns the trees of a repository without review state.
func newReviewTrees(s gcStore) *reviewTrees {
	return &reviewTrees{s: s, oids: map[string]string{}, named: map[string]time.Time{}, abandoned: map[string]bool{}}
}

// abandonEnable stores the nodes of an enable that never commits, waits until GC
// counts them as older than its window, and returns their keys.
func abandonEnable(t *testing.T, s gcStore) map[string]bool {
	t.Helper()
	if err := newReviewTrees(s).enable(t.Context()); err != nil {
		t.Fatalf("abandoned enable: %v", err)
	}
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

// enable stores an index of several leaves at seq 2. The caller names it in a
// manifest at once, because GC deletes the nodes of an enable that takes longer
// than its window to commit.
func (r *reviewTrees) enable(ctx context.Context) error {
	r.start, r.seq = time.Now(), 1
	parts, err := reviewindex.NewRoot(repo).Pack()
	if err != nil {
		return err
	}
	sum := sha512.Sum384(parts[0].Bytes)
	r.root = &margitv1.ObjectRef{Key: "repos/" + repo + "/review/" + ulid.New(time.Now()), Size: uint64(len(parts[0].Bytes)), Sha384: sum[:]}
	if err := r.put(ctx, r.root, parts[0].Bytes); err != nil {
		return err
	}
	for i := range 1000 {
		key, err := reviewindex.RefKey(fmt.Appendf(nil, "refs/heads/%d", i))
		if err != nil {
			return err
		}
		r.keys = append(r.keys, key)
	}
	slices.SortFunc(r.keys, bytes.Compare)
	return r.commit(ctx, 2, r.keys...)
}

func (r *reviewTrees) put(ctx context.Context, ref *margitv1.ObjectRef, b []byte) error {
	_, err := r.s.Put(ctx, ref.GetKey(), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly())
	return err
}

// commit records the refs with the given keys at seq.
func (r *reviewTrees) commit(ctx context.Context, seq uint64, keys ...[]byte) error {
	records := make([]reviewindex.Record, len(keys))
	for i, key := range keys {
		records[i] = reviewindex.Record{Key: key, Seq: seq}
	}
	root, nodes, err := reviewindex.Update(ctx, r.s, repo, r.root, seq-1, records)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if err := r.put(ctx, n.Ref, n.Bytes); err != nil {
			return err
		}
	}
	r.root, r.seq = root, seq
	return nil
}

// add gives m the review state of its seq. A new seq replaces one of the four
// leaves, and each leaf has its turn for about 4*pushTimeout. When GC first finds
// nodes to judge, some that old are still live, and some were just replaced.
func (r *reviewTrees) add(ctx context.Context, m *margitv1.Manifest) error {
	seq := m.GetSeq()
	if seq <= 2 || len(r.abandoned) > 0 {
		return nil
	}
	if r.root == nil {
		if err := r.enable(ctx); err != nil {
			return err
		}
	}
	if seq != r.seq {
		i := int(time.Since(r.start)*250/(4*pushTimeout)) % len(r.keys)
		if err := r.commit(ctx, seq, r.keys[i]); err != nil {
			return err
		}
	}
	r.oids[r.root.GetKey()] = refOf(m)
	m.Review = &margitv1.ReviewState{Marker: obsMarker, ThroughSeq: seq, Root: r.root}
	now := time.Now()
	return reviewindex.Walk(ctx, r.s, repo, r.root, seq, func(key string) error {
		r.named[key] = now
		return nil
	})
}

// observations makes GC record review state that trees adds to each manifest
// the guard accepted. open returns the OID of main when a record was made.
func observations(t *testing.T, s gcStore, trees *reviewTrees) (o gc.Observations, open func(id string, record []byte) (oid string, err error)) {
	t.Helper()
	k, err := token.NewKey(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	gd := guard(t, s)
	o = gc.Observations{
		Markers: map[string]string{repo: obsMarker},
		Read: func(ctx context.Context, id string) (manifest.Snapshot, error) {
			snap, err := gd.Read(ctx, id)
			if err != nil {
				return snap, err
			}
			return snap, trees.add(ctx, snap.Manifest)
		},
		Seal: func(repoID, id, marker string, r *margitv1.ReviewState) ([]byte, error) {
			return token.SealObservation(k, repoID, id, marker, r)
		},
		Open: func(repoID, id, marker string, record []byte) (*margitv1.ReviewState, error) {
			return token.OpenObservation(token.Keys{k.ID: k}, repoID, id, marker, record)
		},
	}
	return o, func(id string, record []byte) (string, error) {
		r, err := token.OpenObservation(token.Keys{k.ID: k}, repo, id, obsMarker, record)
		return trees.oids[r.GetRoot().GetKey()], err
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
// nodes that a manifest had named, of those in abandoned, of others that GC never
// saw in one, of other deletes, of observations, of deleted observations and of runs that lost the reply to an observation. No
// deleted node may have been named recently. Each observation
// goes in h as a read of main between the time in its ID and the end of the run
// that wrote it. GC's clock runs ahead, so it deletes unreferenced objects gcWindow old.
// Pushes and compactions send their last CAS within pushTimeout, as
// wal.MaxCommitDelay bounds them in production, and the margin covers
// LastModified's one-second precision on S3.
func gcLoop(t *testing.T, s writerStore, h *history, client int, abandoned map[string]bool, done <-chan struct{}) map[string]int { //nolint:revive // argument-limit: test helper.
	t.Helper()
	b, err := names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, RepoId: repo})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(context.Background(), names.Key("acme", "app"), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Errorf("claim: %v", err)
		return nil
	}
	gs, ok := s.(gcStore)
	if !ok {
		t.Error("the store can't list or delete")
		return nil
	}
	d := &deleting{gcStore: gs}
	trees := newReviewTrees(gs)
	trees.abandoned = abandoned
	o, open := observations(t, gs, trees)
	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, nil))
	g := gc.New(d, h.gcClock, log).WithObservations(o)
	counts := map[string]int{}
	replaced, orphans := map[string]bool{}, map[string]bool{}
	seen := map[string]bool{}
	prefix := "repos/" + repo + "/review-observations/"
	for {
		time.Sleep(50 * time.Millisecond)

		// On a fast machine the writers can finish before a replaced node is old
		// enough to delete.
		select {
		case <-done:
			if len(replaced) > 0 || time.Since(h.start) > time.Minute {
				counts["deleted"] = int(d.n.Load()) - len(replaced) - len(orphans) - counts["deleted abandoned nodes"] - counts["retired"]
				return counts
			}
		default:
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
			if trees.abandoned[k] {
				delete(trees.abandoned, k)
				counts["deleted abandoned nodes"]++
				continue
			}

			// No manifest that GC read named the nodes that enable stored and the
			// first commit replaced.
			last, ok := trees.named[k]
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
		for e, err := range gs.List(context.Background(), prefix, "") {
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
			o, err := gs.Get(context.Background(), e.Key, "")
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

func TestLinearizableCompact(t *testing.T) {
	s := fake.New(nil)
	setup(t, s)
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
	if counts[resOK] == 0 || counts["compact "+resOK] == 0 || counts["gc deleted"] == 0 || counts["gc observed"] == 0 || counts["gc lost"] == 0 || counts["gc deleted abandoned nodes"] == 0 || counts["gc deleted replaced nodes"] == 0 || counts["gc retired"] == 0 {
		t.Fatalf("results %v, want commits, compactions, deletes, new and deleted observations, lost replies and deleted abandoned and replaced review nodes", counts)
	}
	if snap, err := manifest.Read(t.Context(), s, repo); err != nil || snap.Manifest.GetCheckpoint() == nil {
		t.Fatalf("manifest = %v, %v, want a checkpoint", snap.Manifest, err)
	}
}
