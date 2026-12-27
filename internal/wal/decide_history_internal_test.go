package wal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// decideOp is a request of account about bob's approval of the version that
// decisionSnapshot registers, either an approval by bob that names the withdrawal at
// seq or a withdrawal. With target set, it is instead a request of the forge client
// account to merge the version into that ref, or to cancel that merge.
type decideOp struct {
	id, account string
	approve     bool
	seq         uint64
	target      string
	merge       bool
}

// same reports whether p is a retry of o. A merge and its cancellation send the same
// binding, so each gets the receipt of the other.
func (o decideOp) same(p decideOp) bool {
	p.merge = o.merge
	return o == p
}

// binding returns the merge that o commits or cancels.
func (o decideOp) binding() *margitv1.MergeBinding {
	return readyMerge(func(b *margitv1.MergeBinding) {
		b.OperationId, b.ForgeClientId, b.TargetRef = o.id, o.account, []byte(o.target)
	})
}

func (o decideOp) actor() Actor {
	if o.account == carol {
		return admin
	}
	return reviewer
}

func (o decideOp) send(ctx context.Context, w *Writer, snap manifest.Snapshot) (ReviewReceipt, error) {
	if o.merge {
		return commitMerge(ctx, w, snap, o.binding())
	}
	if o.target != "" {
		return cancelMerge(ctx, w, snap, o.binding())
	}
	if o.approve {
		return approveWith(approval(o.id, o.seq))(ctx, w, o.actor(), snap, podMarker)
	}
	return withdrawWith(withdrawal(o.id))(ctx, w, o.actor(), snap, podMarker)
}

func hasMerge(log []decideOp) bool {
	return slices.ContainsFunc(log, func(o decideOp) bool { return o.merge })
}

// latestWithdrawal returns the seq of the last withdrawal in log, or 0. The entry of
// log[i] has the seq decisionSeq+i.
func latestWithdrawal(log []decideOp) uint64 {
	for i, o := range slices.Backward(log) {
		if !o.approve && o.target == "" {
			return decisionSeq + uint64(i)
		}
	}
	return 0
}

// decideIn is a read of the log, or the request op on a snapshot whose log has base
// decisions.
type decideIn struct {
	read bool
	op   decideOp
	base int
}

type decideResult string

const (
	decideOK       decideResult = "ok"
	decideConflict decideResult = "conflict"
	decideReused   decideResult = "reused"
	decideRefused  decideResult = "refused"
	decideUnknown  decideResult = "unknown"

	// decideFailed is a request that stopped before its CAS.
	decideFailed decideResult = "failed"
)

// decideOut is the log that a read saw, or the result of a request, with the seq of
// its receipt and whether that is of a committed merge.
type decideOut struct {
	log    []decideOp
	result decideResult
	seq    uint64
	merged bool
}

// decideModel is the log as a list that only an append on its current end changes.
// It holds each operation ID of an account or forge client once, and an approval only
// after the withdrawal that it names as the latest. A merge makes the version stale, so
// no approval and no other merge follows it.
func decideModel() porcupine.Model {
	return porcupine.Model{
		Init: func() any { return []decideOp(nil) },
		Step: func(state, in, out any) (bool, any) {
			log, lok := state.([]decideOp)
			i, iok := in.(decideIn)
			o, ook := out.(decideOut)
			if !lok || !iok || !ook || i.base > len(log) {
				return false, state
			}
			if i.read {
				return slices.Equal(o.log, log), log
			}

			// Everything but the CAS follows from the snapshot.
			seen := log[:i.base]
			sent := slices.IndexFunc(seen, func(l decideOp) bool { return l.id == i.op.id && l.account == i.op.account })
			if sent >= 0 {
				if !seen[sent].same(i.op) {
					return o.result == decideReused || o.result == decideFailed, log
				}
				return o.result == decideFailed || o.result == decideOK && o.seq == decisionSeq+uint64(sent) && o.merged == seen[sent].merge, log
			}
			if i.op.approve && i.op.seq != latestWithdrawal(seen) || (i.op.approve || i.op.merge) && hasMerge(seen) {
				return o.result == decideRefused || o.result == decideFailed, log
			}

			lands := i.base == len(log)
			switch o.result {
			case decideOK:
				return lands && o.seq == decisionSeq+uint64(len(log)) && o.merged == i.op.merge, append(slices.Clip(log), i.op)
			case decideConflict:
				return !lands, log
			case decideFailed:
				return true, log
			case decideUnknown:
				// As in registerModel, the checker can place it after the last read.
				if lands {
					return true, append(slices.Clip(log), i.op)
				}
				return true, log
			case decideReused, decideRefused:
			}
			return false, log
		},
		Equal: func(a, b any) bool {
			x, xok := a.([]decideOp)
			y, yok := b.([]decideOp)
			return xok && yok && slices.Equal(x, y)
		},
	}
}

// replayDecisions returns the decisions in the signed entries of m, which follow the
// two that decisionSnapshot wrote. The entries must have consecutive seqs. Besides
// the records of decisionSnapshot, the index must hold exactly one receipt for each
// entry, which names it, and the latest approval and withdrawal, all with the values
// of their entries. A merge and a cancellation have only their receipt. If a merge is in
// the log, the target branch is at the source commit and its last movement has the seq of
// the merge. No other branch has moved.
func replayDecisions(ctx context.Context, s objectstore.Getter, v Verifier, m *margitv1.Manifest) ([]decideOp, error) {
	records, err := indexRecords(ctx, s, m)
	if err != nil {
		return nil, err
	}
	const initial = 2
	if want := decisionSeq - initial + uint64(len(m.GetEntries())) - 1; m.GetSeq() != want {
		return nil, fmt.Errorf("manifest at seq %d, want %d", m.GetSeq(), want)
	}
	var log []decideOp
	latest := map[string]*margitv1.Entry{}
	receipts := 0
	for i, ref := range m.GetEntries()[initial:] {
		_, e, err := Read(ctx, s, v, reviewRepo, ref)
		if err != nil {
			return nil, err
		}
		seq := decisionSeq + uint64(i)
		if e.GetSeq() != seq {
			return nil, fmt.Errorf("entry %d has seq %d, want %d", i, e.GetSeq(), seq)
		}
		op := decideOp{account: e.GetActorAccountId(), approve: e.GetApprove() != nil}
		var digest []byte
		var key []byte
		outcome := margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED
		merge := mergeBinding(e)
		switch {
		case merge != nil:
			op.id, op.account, op.target, op.merge = merge.GetOperationId(), merge.GetForgeClientId(), string(merge.GetTargetRef()), e.GetPush() != nil
			if !proto.Equal(merge, op.binding()) {
				return nil, fmt.Errorf("entry %d is about the merge %v, want %v", i, merge, op.binding())
			}
			digest = merge.GetRequestDigest()
			if !op.merge {
				outcome = margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED //nolint:misspell // the spelling of ADR 0087
			}
			key, err = reviewindex.ForgeOperationKey(op.account, op.id)
		case op.approve:
			op.id, op.seq, digest = e.GetApprove().GetOperationId(), e.GetApprove().GetLatestWithdrawalSeq(), e.GetApprove().GetRequestDigest()
			key, err = reviewindex.ApprovalKey(pullRequestID, firstVersionID, bob)
		default:
			op.id, digest = e.GetWithdraw().GetOperationId(), e.GetWithdraw().GetRequestDigest()
			key, err = reviewindex.WithdrawalKey(pullRequestID, firstVersionID, bob)
		}
		if err != nil {
			return nil, err
		}
		if merge == nil {
			latest[string(key)] = e
			if key, err = reviewindex.AccountOperationKey(op.account, op.id); err != nil {
				return nil, err
			}
		}
		rec, ok := records[string(key)]
		if !ok || rec.Seq != seq {
			return nil, fmt.Errorf("receipt of %v at seq %d, %t, want %d", op, rec.Seq, ok, seq)
		}
		receipts++
		got, err := reviewindex.DecodeOperation(reviewRepo, rec)
		if err != nil {
			return nil, err
		}
		if got.GetEntryKey() != ref.GetKey() || op.approve != (got.GetApprove() != nil) ||
			got.GetOutcome() != outcome || !proto.Equal(got.GetMerge(), merge) ||
			!bytes.Equal(digest, slices.Concat(got.GetApprove().GetRequestDigest(), got.GetWithdraw().GetRequestDigest(), got.GetMerge().GetRequestDigest())) {
			return nil, fmt.Errorf("receipt %v and entry %s disagree", got, ref.GetKey())
		}
		log = append(log, op)
	}

	for key, e := range latest {
		rec := records[key]
		var got, want proto.Message
		var err error
		if e.GetApprove() != nil {
			want = e.GetApprove().GetApproval()
			got, err = reviewindex.DecodeApproval(rec)
		} else {
			want = e.GetWithdraw().GetWithdrawal()
			got, err = reviewindex.DecodeWithdrawal(rec)
		}
		if err != nil {
			return nil, err
		}
		if rec.Seq != e.GetSeq() || !proto.Equal(got, want) {
			return nil, fmt.Errorf("record %v at seq %d, want that of the entry at %d", got, rec.Seq, e.GetSeq())
		}
	}

	// 2 is the seq that indexedSnapshot gives the record of every branch.
	target, targetSeq := oldOID, uint64(2)
	if i := slices.IndexFunc(log, func(o decideOp) bool { return o.merge }); i >= 0 {
		target, targetSeq = newOID, decisionSeq+uint64(i)
	}
	if got := refs(m)[string(refName(2))]; got != target {
		return nil, fmt.Errorf("target branch at %s after %v, want %s", got, log, target)
	}

	// indexRecords leaves out the records of branches.
	for n, want := range map[int]uint64{1: 2, 2: targetSeq, 3: 2} {
		key, err := reviewindex.RefKey(refName(n))
		if err != nil {
			return nil, err
		}
		rec, found, err := reviewindex.Lookup(ctx, s, reviewRepo, m.GetReview().GetRoot(), m.GetReview().GetThroughSeq(), key)
		if err != nil {
			return nil, err
		}
		if !found || rec.Seq != want {
			return nil, fmt.Errorf("%s moved at seq %d, %t, after %v, want %d", refName(n), rec.Seq, found, log, want)
		}
	}

	// The pull request, its version and the introducer.
	if want := 3 + receipts + len(latest); len(records) != want {
		return nil, fmt.Errorf("%d records in the index, want %d", len(records), want)
	}
	return log, nil
}

type decideHistory struct{ callHistory }

func (h *decideHistory) add(client int, in decideIn, out decideOut, call int64) {
	h.record(client, in, out, out.result == decideUnknown, call)
}

// results returns what client got for o, in order.
func (h *decideHistory) results(client int, o decideOp) []decideResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	var got []decideResult
	for _, op := range h.ops {
		in, iok := op.Input.(decideIn)
		out, ook := op.Output.(decideOut)
		if iok && ook && !in.read && in.op == o && op.ClientId == client {
			got = append(got, out.result)
		}
	}
	return got
}

// readDecisions reads the log and records the call.
func readDecisions(ctx context.Context, w *Writer, v Verifier, h *decideHistory, client int) ([]decideOp, manifest.Snapshot, error) {
	call := h.clock.Add(1)
	snap, err := w.guard.Read(ctx, reviewRepo)
	if err != nil {
		return nil, snap, fmt.Errorf("read: %w", err)
	}
	log, err := replayDecisions(ctx, w.guard.g, v, snap.Manifest)
	if err != nil {
		return nil, snap, fmt.Errorf("replay: %w", err)
	}
	h.add(client, decideIn{read: true}, decideOut{log: log}, call)
	return log, snap, nil
}

// tryDecide sends op once on snap, whose log is log, and records the call.
func tryDecide(ctx context.Context, w *Writer, h *decideHistory, client int, op decideOp, log []decideOp, snap manifest.Snapshot) (decideResult, error) { //nolint:revive // argument-limit: test helper.
	call := h.clock.Add(1)
	got, err := op.send(ctx, w, snap)
	out := decideOut{seq: got.Seq, merged: got.Operation.GetMerge() != nil && got.Operation.GetOutcome() == margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED}
	switch {
	case err == nil:
		out.result = decideOK
	case errors.Is(err, ErrUnknownOutcome):
		out.result = decideUnknown
	case errors.Is(err, ErrConflict):
		out.result = decideConflict
	case errors.Is(err, ErrOperationReused):
		out.result = decideReused
	case errors.Is(err, reviewindex.ErrApprovalRefused), errors.Is(err, reviewindex.ErrMergeRefused):
		out.result = decideRefused
	case errors.Is(err, errPodCrashed), errors.Is(err, context.Canceled):
		out.result = decideFailed
	default:
		return "", fmt.Errorf("decide: %w", err)
	}
	h.add(client, decideIn{op: op, base: len(log)}, out, call)
	return out.result, nil
}

// decideClients is how many clients race. The first two send the same request.
const decideClients = 4

// raceDecisions runs clients that first race contested, sent by two of them, against
// a withdrawal by an admin and another request of the reviewer, all from one
// snapshot. If contested is a merge, the other request is its cancellation. If contested
// is a cancellation, the other request is a cancellation of another merge under the same
// operation ID. Each then sends an approval that names the latest withdrawal it sees, or
// another withdrawal. The senders of contested end with another request under its ID. A
// client sends each one until it gets an answer other than a conflict or an unknown
// outcome.
// With crash set, client 0 dies and goes on as a new pod. It returns the final log and
// the history, which it has checked against the model.
func raceDecisions(t *testing.T, contested decideOp, crash *podCrash, faults ...fake.Fault) ([]decideOp, *decideHistory) {
	t.Helper()
	h := &decideHistory{}
	var final []decideOp
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := decisionSnapshot(t)
		for i, f := range faults {
			s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Skip: i, Times: 1, Fault: f})
		}
		v := signingtest.Verifier(t, fake.New(time.Now))
		if crash != nil {
			crash.reached = make(chan struct{})
		}

		other := decideOp{id: contested.id, account: bob, approve: !contested.approve}
		if contested.merge {
			other = contested
			other.merge = false
		} else if contested.target != "" {
			other = decideOp{id: contested.id, account: contested.account, target: string(refName(3))}
		}

		var wg sync.WaitGroup
		for c := range decideClients {
			id := func(n int) string { return fmt.Sprintf("01ARYZ6S41TSV4RRFFQ69G5G%d%d", c, n) }
			first := contested
			switch c {
			case 2:
				first = decideOp{id: id(0), account: carol}
			case 3:
				first = other
				if contested.target == "" {
					first.id = id(0)
				}
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pod := newPod(t, &podStore{slowStore: s, crash: crash, dies: c == 0, kill: cancel})
			wg.Go(func() {
				// Only a client that has its answer to an approval or a withdrawal uses the
				// ID again, so the ID of a withdrawal is never taken before it commits.
				requests := 2
				if first == contested {
					requests = 3
				}
				for n := range requests {
					var op decideOp
					for {
						log, snap, err := readDecisions(ctx, pod, v, h, c)
						if err != nil {
							t.Errorf("client %d: %v", c, err)
							return
						}

						// The client keeps the values of its request for every retry.
						if op == (decideOp{}) {
							switch {
							case n == 0:
								op = first
							case n == 2:
								op = other
							case c == 2:
								op = decideOp{id: id(n), account: carol}
							default:
								op = decideOp{id: id(n), account: bob, approve: true, seq: latestWithdrawal(log)}
							}
						}
						res, err := tryDecide(ctx, pod, h, c, op, log, snap)
						if err != nil {
							t.Errorf("client %d: %v", c, err)
							return
						}
						if res != decideConflict && res != decideUnknown && res != decideFailed {
							break
						}
						if ctx.Err() != nil {
							// A new pod takes a moment to start, so the others are ahead.
							time.Sleep(time.Second)
							ctx, pod = t.Context(), newPod(t, s)
						}
					}
				}
			})
		}
		wg.Wait()

		// The last read is from another new pod.
		var err error
		if final, _, err = readDecisions(t.Context(), newPod(t, s), v, h, decideClients); err != nil {
			t.Fatal(err)
		}
	})
	if t.Failed() {
		t.FailNow()
	}
	t.Logf("final log %v", final)
	h.check(t, decideModel())
	return final, h
}

func contestedDecisions() map[string]decideOp {
	return map[string]decideOp{
		"approve":  {id: approveID, account: bob, approve: true},
		"withdraw": {id: withdrawID, account: bob},
		"cancel":   {id: mergeID, account: forgeClient, target: string(refName(2))},
		"merge":    {id: mergeID, account: forgeClient, target: string(refName(2)), merge: true},
	}
}

// Concurrent approvals, withdrawals, merges and merge cancellations are linearizable, also
// when the same request is sent twice at once and when the store loses replies.
func TestDecideLinearizable(t *testing.T) {
	for name, contested := range contestedDecisions() {
		t.Run(name, func(t *testing.T) {
			_, h := raceDecisions(t, contested, nil,
				fake.DropResponse(),
				fake.FailAfter(objectstore.ErrPreconditionFailed),
				fake.FailAfter(objectstore.ErrUnknownOutcome),
				fake.Fail(objectstore.ErrUnknownOutcome),
				fake.DelayReply(time.Hour),
				fake.Delay(time.Hour),
			)
			conflicts := 0
			for _, op := range h.ops {
				if out, ok := op.Output.(decideOut); ok && out.result == decideConflict {
					conflicts++
				}
			}
			if conflicts == 0 {
				t.Error("no request lost a race")
			}
		})
	}
}

// A pod dies at each kind of upload of a decision that others race. The new pod that
// sends the request again gets the receipt if the CAS had landed, and the decision
// commits at most once.
func TestDecideCrash(t *testing.T) {
	for name, contested := range contestedDecisions() {
		for step, at := range map[string]string{"node": "/review/", "entry": "/wal/", "manifest": "/manifest"} {
			for _, applied := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s applied=%t", name, step, applied), func(t *testing.T) {
					crash := &podCrash{at: at, applied: applied}
					log, h := raceDecisions(t, contested, crash)
					if crash.landed != applied {
						t.Fatalf("the last upload landed: %t, want %t", crash.landed, applied)
					}

					first := decideFailed
					if step == "manifest" {
						first = decideUnknown
					}
					got := h.results(0, contested)
					if len(got) < 2 || got[0] != first {
						t.Fatalf("results of the pod that died: %v, want %s and another", got, first)
					}

					// Another request can win unless the CAS landed. A canceled merge ends with
					// the receipt of its cancellation.
					last := got[len(got)-1]
					if step == "manifest" && applied && (log[0] != contested || len(got) != 2 || last != decideOK) {
						t.Errorf("results %v and first decision %v, want the receipt of the one that landed", got, log[0])
					}
					if name == "withdraw" && last != decideOK {
						t.Errorf("the withdrawal ended as %s, want %s", last, decideOK)
					}
					n := 0
					for _, o := range log {
						if o.same(contested) {
							n++
						}
					}
					if n > 1 || (n == 1) != (last == decideOK) {
						t.Errorf("%d commits of the request, and its last result is %s", n, last)
					}
				})
			}
		}
	}
}
