package wal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anishathalye/porcupine"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// movedOID is the source tip that movedSnapshot pushes.
const movedOID = "3333333333333333333333333333333333333333"

// movedSnapshot is decisionSnapshot after a push that moved the source branch at
// decisionSeq.
func movedSnapshot(t *testing.T) (*slowStore, manifest.Snapshot) {
	t.Helper()
	s, w, snap := decisionSnapshot(t)
	snap, err := w.PushReview(t.Context(), Actor{Subject: registerer, AccountID: alice}, reviewRepo, snap,
		[]*margitv1.RefUpdate{{Ref: refName(1), OldOid: newOID, NewOid: movedOID}}, nil, nil, Review{Introduced: noneIntroduced})
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Manifest.GetSeq(); got != decisionSeq {
		t.Fatalf("the source moved at seq %d, want %d", got, decisionSeq)
	}
	return s, snap
}

// movedVersion is an automatic version for the move of movedSnapshot.
func movedVersion(id string) *margitv1.RegisterAutomaticVersion {
	r := automaticVersion(id, firstVersionID, decisionSeq)
	r.Version.SourceOid = movedOID
	return r
}

// autoIn is a read of the version registered for the move, or the registration of id
// on a snapshot that has seen registered. Both are empty for no version.
type autoIn struct {
	read     bool
	id, seen string
}

// autoOut is the version that a read saw, or the result of a registration.
type autoOut struct {
	id     string
	result regResult
}

// automaticModel is the version registered for one move, which is set once.
func automaticModel() porcupine.Model {
	return porcupine.Model{
		Init: func() any { return "" },
		Step: func(state, in, out any) (bool, any) {
			id, sok := state.(string)
			i, iok := in.(autoIn)
			o, ook := out.(autoOut)
			if !sok || !iok || !ook {
				return false, state
			}
			if i.read {
				return o.id == id, id
			}
			lands := id == "" && i.seen == ""
			switch o.result {
			case regOK:
				return lands, i.id
			case regConflict:
				return i.seen != id, id
			case regRegistered:
				return i.seen != "" && i.seen == id, id
			case regFailed:
				return true, id
			case regUnknown:
				// As in registerModel, the checker can place it after the last read.
				if lands {
					return true, i.id
				}
				return true, id
			}
			return false, id
		},
	}
}

// allRecords returns the sequence and value of every record in the index of m by key,
// also those that only version 5 has.
func allRecords(ctx context.Context, s objectstore.Getter, m *margitv1.Manifest) (map[string]string, error) {
	records := map[string]string{}
	err := reviewindex.Walk(ctx, s, reviewTree(reviewRepo, m), func(key string) error {
		o, err := s.Get(ctx, key, "")
		if err != nil {
			return err
		}
		defer func() { _ = o.Body.Close() }()
		b, err := io.ReadAll(o.Body)
		if err != nil {
			return err
		}
		n := &margitv1.ReviewNode{}
		if err := proto.Unmarshal(b, n); err != nil {
			return err
		}
		for _, r := range n.GetRecords() {
			records[string(r.GetKey())] = recordValue(r.GetSeq(), r.GetValue())
		}
		return nil
	})
	return records, err
}

func recordValue(seq uint64, value []byte) string { return fmt.Sprintf("%d %x", seq, value) }

// automaticIn returns the ID of the automatic version in the index of m, or "". The
// index must hold the records of before unchanged, and besides them nothing or exactly
// one automatic version with its source move, both at the seq after the move.
func automaticIn(ctx context.Context, s objectstore.Getter, m *margitv1.Manifest, before map[string]string) (string, error) {
	got, err := allRecords(ctx, s, m)
	if err != nil {
		return "", err
	}
	if m.GetSeq() == decisionSeq && maps.Equal(got, before) {
		return "", nil
	}
	for _, id := range []string{laterVersionID, thirdVersionID} {
		version, err := reviewindex.AutomaticVersionRecord(pullRequestID, id, decisionSeq+1, movedVersion(id).GetVersion())
		if err != nil {
			return "", err
		}
		move, err := reviewindex.SourceMoveRecord(pullRequestID, decisionSeq+1, &margitv1.ReviewSourceMove{SourceSeq: decisionSeq})
		if err != nil {
			return "", err
		}
		want := maps.Clone(before)
		for _, r := range []reviewindex.Record{version, move} {
			want[string(r.Key)] = recordValue(r.Seq, r.UncheckedValue)
		}
		if m.GetSeq() == decisionSeq+1 && maps.Equal(got, want) {
			return id, nil
		}
	}
	return "", fmt.Errorf("the index at seq %d has %d records and had %d, want one version with its source move or no change", m.GetSeq(), len(got), len(before))
}

// tryAutomatic reads the registered version and sends that of id once on the same
// snapshot, and records both calls.
func tryAutomatic(ctx context.Context, w *Writer, h *callHistory, client int, id string, before map[string]string) (regResult, error) { //nolint:revive // argument-limit: test helper.
	call := h.clock.Add(1)
	snap, err := w.guard.Read(ctx, reviewRepo)
	if err != nil {
		return "", fmt.Errorf("read: %w", err)
	}
	seen, err := automaticIn(ctx, w.guard.g, snap.Manifest, before)
	if err != nil {
		return "", err
	}
	h.record(client, autoIn{read: true}, autoOut{id: seen}, false, call)

	call = h.clock.Add(1)
	_, err = registerAutomatic(ctx, w, snap, movedVersion(id))
	var res regResult
	switch {
	case err == nil:
		res = regOK
	case errors.Is(err, ErrUnknownOutcome):
		res = regUnknown
	case errors.Is(err, ErrConflict):
		res = regConflict
	case errors.Is(err, reviewindex.ErrRegistered):
		res = regRegistered
	case errors.Is(err, errPodCrashed), errors.Is(err, context.Canceled):
		res = regFailed
	default:
		return "", fmt.Errorf("register: %w", err)
	}
	h.record(client, autoIn{id: id, seen: seen}, autoOut{result: res}, res == regUnknown, call)
	return res, nil
}

// raceAutomatic runs two pods that register different versions for the same source move
// from one snapshot, each until the move has a version. With crash set, client 0 dies and
// goes on as a new pod. It checks the history and the stored commit, and returns the ID
// that won and the results of each client.
func raceAutomatic(t *testing.T, crash *podCrash, faults ...fake.Fault) (won string, results [2][]regResult) {
	t.Helper()
	h := &callHistory{}
	synctest.Test(t, func(t *testing.T) {
		s, moved := movedSnapshot(t)
		before, err := allRecords(t.Context(), s, moved.Manifest)
		if err != nil {
			t.Fatal(err)
		}
		for i, f := range faults {
			s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Skip: i, Times: 1, Fault: f})
		}
		if crash != nil {
			crash.reached = make(chan struct{})
		}

		var wg sync.WaitGroup
		for c, id := range []string{laterVersionID, thirdVersionID} {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pod := newPod(t, &podStore{slowStore: s, crash: crash, dies: c == 0, kill: cancel})
			wg.Go(func() {
				for {
					res, err := tryAutomatic(ctx, pod, h, c, id, before)
					if err != nil {
						t.Errorf("client %d: %v", c, err)
						return
					}
					results[c] = append(results[c], res)
					if res == regOK || res == regRegistered {
						return
					}
					if ctx.Err() != nil {
						// A new pod takes longer to start than the other needs to commit.
						time.Sleep(time.Minute)
						ctx, pod = t.Context(), newPod(t, s)
					}
				}
			})
		}
		wg.Wait()

		// The last read is from another new pod.
		call := h.clock.Add(1)
		last := current(t, s)
		if won, err = automaticIn(t.Context(), s, last.Manifest, before); err != nil {
			t.Fatal(err)
		}
		h.record(len(results), autoIn{read: true}, autoOut{id: won}, false, call)
		if won == "" {
			t.Fatalf("no version registered after %v", results)
		}
		checkAutomatic(t, s, moved, last, movedVersion(won))
	})
	if t.Failed() {
		t.FailNow()
	}
	h.check(t, automaticModel())
	return won, results
}

// Two pods that register different versions for one source move are linearizable, also
// when the store loses a reply. One version lands, and the other pod conflicts and then
// finds the move taken.
func TestRegisterAutomaticLinearizable(t *testing.T) {
	for name, faults := range map[string][]fake.Fault{
		"no fault":              nil,
		"dropped reply":         {fake.DropResponse()},
		"412 after commit":      {fake.FailAfter(objectstore.ErrPreconditionFailed)},
		"unknown after commit":  {fake.FailAfter(objectstore.ErrUnknownOutcome)},
		"unknown before commit": {fake.Fail(objectstore.ErrUnknownOutcome)},
		"delayed reply":         {fake.DelayReply(time.Hour)},
		"delayed request":       {fake.Delay(time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			won, results := raceAutomatic(t, nil, faults...)
			winner := 0
			if won == thirdVersionID {
				winner = 1
			}
			if !slices.Equal(results[winner], []regResult{regOK}) || !slices.Equal(results[1-winner], []regResult{regConflict, regRegistered}) {
				t.Errorf("client %d won with results %v, want ok for it, and a conflict and then registered for the other", winner, results)
			}
		})
	}
}

// A pod dies before or after each kind of upload of an automatic version that another pod
// races. Its version is registered only if its CAS landed, and the new pod that sends it
// again finds the move taken either way.
func TestRegisterAutomaticCrash(t *testing.T) {
	for step, at := range map[string]string{"node": "/review/", "entry": "/wal/", "manifest": "/manifest"} {
		for _, applied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s applied=%t", step, applied), func(t *testing.T) {
				crash := &podCrash{at: at, applied: applied}
				won, results := raceAutomatic(t, crash)
				if crash.landed != applied {
					t.Fatalf("the last upload landed: %t, want %t", crash.landed, applied)
				}

				wantWon := thirdVersionID
				want := [2][]regResult{{regFailed, regRegistered}, {regOK}}
				if step == "manifest" {
					want[0][0] = regUnknown
					if applied {
						wantWon, want[1] = laterVersionID, []regResult{regConflict, regRegistered}
					}
				}
				if won != wantWon || !slices.EqualFunc(results[:], want[:], slices.Equal[[]regResult]) {
					t.Errorf("%s won with results %v, want %s with %v", won, results, wantWon, want)
				}
			})
		}
	}
}
