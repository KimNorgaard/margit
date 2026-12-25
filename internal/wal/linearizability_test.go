package wal_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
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
// runs alongside, counted as "gc deleted", "gc observed" and "gc lost".
func runWriters(t *testing.T, s writerStore, writers, pushes int, compacting bool, wrap func(c int, s writerStore) writerStore) map[string]int { //nolint:revive // argument-limit: test helper.
	t.Helper()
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
			res := gcLoop(t, s, h, writers+2, done)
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

// observations makes GC record main. No writer commits review state yet, so
// Read adds one to the manifest that the guard accepted, and its root's hash
// holds the OID of main.
func observations(t *testing.T, s objectstore.Getter) (o gc.Observations, open func(id string, record []byte) (oid string, err error)) {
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
			sum := make([]byte, 48)
			copy(sum, refOf(snap.Manifest))
			snap.Manifest.Review = &margitv1.ReviewState{
				Marker: obsMarker, ThroughSeq: snap.Manifest.GetSeq(),
				Root: &margitv1.ObjectRef{Key: "repos/" + id + "/review/" + repo, Size: 1, Sha384: sum},
			}
			return snap, nil
		},
		Seal: func(repoID, id, marker string, r *margitv1.ReviewState) ([]byte, error) {
			return token.SealObservation(k, repoID, id, marker, r)
		},
		Open: func(repoID, id, marker string, record []byte) error {
			_, err := token.OpenObservation(token.Keys{k.ID: k}, repoID, id, marker, record)
			return err
		},
	}
	return o, func(id string, record []byte) (string, error) {
		r, err := token.OpenObservation(token.Keys{k.ID: k}, repo, id, obsMarker, record)
		return string(bytes.TrimRight(r.GetRoot().GetSha384(), "\x00")), err
	}
}

// gcLoop runs GC until done is closed and returns the number of deletes,
// observations and runs that lost the reply to an observation. Each observation
// goes in h as a read of main between the time in its ID and the end of the run
// that wrote it. GC's clock runs ahead, so it deletes unreferenced objects 4*pushTimeout old.
// Pushes and compactions send their last CAS within pushTimeout, as
// wal.MaxCommitDelay bounds them in production, and the margin covers
// LastModified's one-second precision on S3.
func gcLoop(t *testing.T, s writerStore, h *history, client int, done <-chan struct{}) map[string]int {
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
	ahead := gc.Retention - 4*pushTimeout
	o, open := observations(t, s)
	g := gc.New(d, func() time.Time { return time.Now().Add(ahead) }, slog.New(slog.DiscardHandler)).WithObservations(o)
	counts := map[string]int{}
	seen := map[string]bool{}
	prefix := "repos/" + repo + "/review-observations/"
	for {
		select {
		case <-done:
			counts["deleted"] = int(d.n.Load())
			return counts
		case <-time.After(50 * time.Millisecond):
		}
		err := g.Run(context.Background())
		ret := h.now()
		if errors.Is(err, objectstore.ErrUnknownOutcome) {
			counts["lost"]++
		} else if err != nil {
			t.Errorf("gc: %v", err)
			return counts
		}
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
			h.add(client, linIn{read: true}, linOut{oid: oid}, ulid.Time(id).Add(-ahead).Sub(h.start).Nanoseconds(), ret)
			counts["observed"]++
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
	counts := runWriters(t, s, 8, 40, true, nil)
	if counts[resOK] == 0 || counts["compact "+resOK] == 0 || counts["gc deleted"] == 0 || counts["gc observed"] == 0 || counts["gc lost"] == 0 {
		t.Fatalf("results %v, want commits, compactions, deletes, observations and lost replies", counts)
	}
	if snap, err := manifest.Read(t.Context(), s, repo); err != nil || snap.Manifest.GetCheckpoint() == nil {
		t.Fatalf("manifest = %v, %v, want a checkpoint", snap.Manifest, err)
	}
}
