package wal_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// linIn is a manifest read, or a push that moves main from old to new.
type linIn struct {
	read     bool
	old, new string
}

// linOut is the OID a read saw, or the result of a push.
type linOut struct {
	oid    string
	result string
}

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
// Faults may only hit manifest CAS requests, so any other failure is an error.
// With wrap set, writer c pushes through wrap(c, s). A writer whose store
// crashed stops.
func runWriters(t *testing.T, s writerStore, writers, pushes int, wrap func(c int, s writerStore) writerStore) map[string]int {
	t.Helper()
	h := &history{start: time.Now()}
	counts := map[string]int{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for c := range writers {
		wg.Go(func() {
			ws := s
			if wrap != nil {
				ws = wrap(c, s)
			}
			w := wal.NewWriter(ws, signingtest.Signer(), time.Now)
			for i := range pushes {
				call := h.now()
				snap, err := manifest.Read(context.Background(), ws, repo)
				if errors.Is(err, errCrashed) {
					return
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
				_, err = w.Push(ctx, wal.Actor{}, repo, snap, move(cur, next),
					&wal.Pack{Data: strings.NewReader("pack " + next), Index: strings.NewReader("index " + next)})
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
				case errors.Is(err, errCrashed):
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

	// A final read pins down the end state.
	call := h.now()
	final := verify(t, s)
	h.add(writers, linIn{read: true}, linOut{oid: final}, call, h.now())

	res, info := porcupine.CheckOperationsVerbose(refModel, h.ops, time.Minute)
	if res != porcupine.Ok {
		// Kept with go test -artifacts.
		path := t.ArtifactDir() + "/history.html"
		if err := porcupine.VisualizePath(refModel, info, path); err == nil {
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
	counts := runWriters(t, s, 8, 10, nil)
	if counts[resOK] == 0 || counts[resConflict] == 0 || counts[resUnknown] == 0 {
		t.Fatalf("results %v, want commits, conflicts and unknown outcomes", counts)
	}
}
