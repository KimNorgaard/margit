package wal

import (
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

// reportSeq is the seq of the first report on indexedSnapshot.
const reportSeq = 3

// reportOp is a report of one check for one commit.
type reportOp struct {
	id, reporter, token string
	state               margitv1.CheckState
	after               uint64
}

// same reports whether p is a retry of o, which can have another token.
func (o reportOp) same(p reportOp) bool {
	p.token = o.token
	return o == p
}

func (o reportOp) actor() Actor {
	return Actor{Subject: o.reporter, TokenID: o.token, RequestID: "request"}
}

func (o reportOp) report() CheckReport { return checkReport(o.id, o.after, o.state) }

// currentReport returns the index in log of the current result of reporter, and its seq,
// or -1 and 0. The entry of log[i] has the seq reportSeq+i.
func currentReport(log []reportOp, reporter string) (int, uint64) {
	for i, o := range slices.Backward(log) {
		if o.reporter == reporter {
			return i, reportSeq + uint64(i)
		}
	}
	return -1, 0
}

// reportIn is a read of the log, or the report op on a snapshot whose log has base
// reports.
type reportIn struct {
	read bool
	op   reportOp
	base int
}

type reportOutcome string

const (
	reportOK       reportOutcome = "ok"
	reportConflict reportOutcome = "conflict"
	reportRefused  reportOutcome = "refused"
	reportUnknown  reportOutcome = "unknown"

	// reportFailed is a report that stopped before its CAS.
	reportFailed reportOutcome = "failed"
)

// reportOut is the log that a read saw, or the outcome of a report, with the seq and the
// token of the result that it got.
type reportOut struct {
	log    []reportOp
	result reportOutcome
	seq    uint64
	token  string
}

// reportModel is the log as a list that only an append on its current end changes. A
// report is appended only if it names the seq of its reporter's current result, and one
// that is the current result gets that result.
func reportModel() porcupine.Model {
	return porcupine.Model{
		Init: func() any { return []reportOp(nil) },
		Step: func(state, in, out any) (bool, any) {
			log, lok := state.([]reportOp)
			i, iok := in.(reportIn)
			o, ook := out.(reportOut)
			if !lok || !iok || !ook || i.base > len(log) {
				return false, state
			}
			if i.read {
				return slices.Equal(o.log, log), log
			}

			// Everything but the CAS follows from the snapshot.
			seen := log[:i.base]
			cur, seq := currentReport(seen, i.op.reporter)
			if cur >= 0 && seen[cur].same(i.op) {
				return o.result == reportFailed || o.result == reportOK && o.seq == seq && o.token == seen[cur].token, log
			}
			if cur >= 0 && seen[cur].id == i.op.id || seq != i.op.after {
				return o.result == reportRefused || o.result == reportFailed, log
			}

			lands := i.base == len(log)
			switch o.result {
			case reportOK:
				return lands && o.seq == reportSeq+uint64(len(log)) && o.token == i.op.token, append(slices.Clip(log), i.op)
			case reportConflict:
				return !lands, log
			case reportFailed:
				return true, log
			case reportUnknown:
				// As in registerModel, the checker can place it after the last read.
				if lands {
					return true, append(slices.Clip(log), i.op)
				}
				return true, log
			case reportRefused:
			}
			return false, log
		},
		Equal: func(a, b any) bool {
			x, xok := a.([]reportOp)
			y, yok := b.([]reportOp)
			return xok && yok && slices.Equal(x, y)
		},
	}
}

// replayReports returns the reports in the signed entries of m, which follow the one that
// storeReview wrote. The entries must have consecutive seqs up to m's, and the index must
// hold exactly the last result of each reporter, with the seq and values of its entry.
func replayReports(ctx context.Context, s objectstore.Getter, v Verifier, m *margitv1.Manifest) ([]reportOp, error) {
	records, err := indexRecords(ctx, s, m)
	if err != nil {
		return nil, err
	}
	if want := reportSeq + uint64(len(m.GetEntries())) - 2; m.GetSeq() != want {
		return nil, fmt.Errorf("manifest at seq %d, want %d", m.GetSeq(), want)
	}
	var log []reportOp
	latest := map[string]*margitv1.Entry{}
	for i, ref := range m.GetEntries()[1:] {
		_, e, err := Read(ctx, s, v, reviewRepo, ref)
		if err != nil {
			return nil, err
		}
		c := e.GetReportCheck().GetResult()
		op := reportOp{id: c.GetId(), reporter: e.GetActor(), token: e.GetActorTokenId(), state: c.GetState(), after: c.GetAfter()}
		if want := reportSeq + uint64(i); e.GetSeq() != want {
			return nil, fmt.Errorf("entry %d has seq %d, want %d", i, e.GetSeq(), want)
		}
		if e.GetReportCheck().GetCommit() != newOID || !proto.Equal(c, op.report().result(op.actor())) {
			return nil, fmt.Errorf("entry %d is %v, want the report %v", i, e, op)
		}
		key, err := reviewindex.CheckResultKey(newOID, c.GetContext(), op.reporter)
		if err != nil {
			return nil, err
		}
		latest[string(key)] = e
		log = append(log, op)
	}
	for key, e := range latest {
		got, err := reviewindex.DecodeCheckResult(records[key])
		if err != nil {
			return nil, err
		}
		if records[key].Seq != e.GetSeq() || !proto.Equal(got, e.GetReportCheck().GetResult()) {
			return nil, fmt.Errorf("record %v at seq %d, want that of the entry at %d", got, records[key].Seq, e.GetSeq())
		}
	}
	if len(records) != len(latest) {
		return nil, fmt.Errorf("%d records in the index, want %d", len(records), len(latest))
	}
	return log, nil
}

type reportHistory struct{ callHistory }

// results returns what client got for o, in order.
func (h *reportHistory) results(client int, o reportOp) []reportOut {
	h.mu.Lock()
	defer h.mu.Unlock()
	var got []reportOut
	for _, op := range h.ops {
		in, iok := op.Input.(reportIn)
		out, ook := op.Output.(reportOut)
		if iok && ook && !in.read && in.op == o && op.ClientId == client {
			got = append(got, out)
		}
	}
	return got
}

// readReports reads the log and records the call.
func readReports(ctx context.Context, w *Writer, v Verifier, h *reportHistory, client int) ([]reportOp, manifest.Snapshot, error) {
	call := h.clock.Add(1)
	snap, err := w.guard.Read(ctx, reviewRepo)
	if err != nil {
		return nil, snap, fmt.Errorf("read: %w", err)
	}
	log, err := replayReports(ctx, w.guard.g, v, snap.Manifest)
	if err != nil {
		return nil, snap, fmt.Errorf("replay: %w", err)
	}
	h.record(client, reportIn{read: true}, reportOut{log: log}, false, call)
	return log, snap, nil
}

// tryReport sends op once on snap, whose log is log, and records the call.
func tryReport(ctx context.Context, w *Writer, h *reportHistory, client int, op reportOp, log []reportOp, snap manifest.Snapshot) (reportOut, error) { //nolint:revive // argument-limit: test helper.
	call := h.clock.Add(1)
	got, err := sendReport(ctx, w, op.actor(), snap, op.report())
	out := reportOut{seq: got.Seq, token: got.Result.GetTokenId()}
	switch {
	case err == nil:
		out.result = reportOK
	case errors.Is(err, ErrUnknownOutcome):
		out.result = reportUnknown
	case errors.Is(err, ErrConflict):
		out.result = reportConflict
	case errors.Is(err, ErrReportConflict):
		out.result = reportRefused
	case errors.Is(err, errPodCrashed), errors.Is(err, context.Canceled):
		out.result = reportFailed
	default:
		return out, fmt.Errorf("report: %w", err)
	}
	h.record(client, reportIn{op: op, base: len(log)}, out, out.result == reportUnknown, call)
	return out, nil
}

// contestedReport is the first report of clients 0 and 1, which client 1 sends with a
// renewed token.
var contestedReport = reportOp{id: reportOne, reporter: ciAccount.Subject, token: tokenID, state: margitv1.CheckState_CHECK_STATE_PENDING}

func renewedReport() reportOp {
	o := contestedReport
	o.token = renewedTokenID
	return o
}

// raceReports runs clients that first race contestedReport, sent by two of them, against
// the pending of another run and that of another reporter under the same ID, all from one
// snapshot. A client whose pending is current then reports success on it, and any other
// starts a new run on the current result. Each ends with another state under its first ID
// and seq, as a late report of an old run would have. A client sends each report until it
// gets an answer other than a conflict or an unknown outcome.
//
// With crash set, client 0 dies and goes on as a new pod. It returns the final log and
// the history, which it has checked against the model.
func raceReports(t *testing.T, crash *podCrash, faults ...fake.Fault) ([]reportOp, *reportHistory) {
	t.Helper()
	firsts := []reportOp{contestedReport, renewedReport(), contestedReport, contestedReport}
	firsts[2].id, firsts[3].reporter = reportTwo, "serviceaccount:other"
	h := &reportHistory{}
	var final []reportOp
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := indexedSnapshot(t)
		for i, f := range faults {
			s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Skip: i, Times: 1, Fault: f})
		}
		v := signingtest.Verifier(t, fake.New(time.Now))
		if crash != nil {
			crash.reached = make(chan struct{})
		}

		var wg sync.WaitGroup
		for c, first := range firsts {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pod := newPod(t, &podStore{slowStore: s, crash: crash, dies: c == 0, kill: cancel})
			wg.Go(func() {
				var last reportOut
				for n := range 3 {
					var op reportOp
					for {
						log, snap, err := readReports(ctx, pod, v, h, c)
						if err != nil {
							t.Errorf("client %d: %v", c, err)
							return
						}

						// The client keeps the values of its report for every retry.
						if op == (reportOp{}) {
							op = first
							switch n {
							case 1:
								op.id = fmt.Sprintf("01ARYZ6S41TSV4RRFFQ69G5G%d%d", c, n)
								if last.result == reportOK {
									op.state, op.after = margitv1.CheckState_CHECK_STATE_SUCCESS, last.seq
								} else {
									_, op.after = currentReport(log, op.reporter)
								}
							case 2:
								op.state = margitv1.CheckState_CHECK_STATE_ERROR
							}
						}
						if last, err = tryReport(ctx, pod, h, c, op, log, snap); err != nil {
							t.Errorf("client %d: %v", c, err)
							return
						}
						if last.result == reportOK || last.result == reportRefused {
							break
						}
						if ctx.Err() != nil {
							// A new pod takes a moment to start, so the others are ahead.
							time.Sleep(time.Second)
							ctx, pod = t.Context(), newPod(t, s)
						}
					}
				}
				if last.result != reportRefused {
					t.Errorf("client %d: the late report ended as %s, want %s", c, last.result, reportRefused)
				}
			})
		}
		wg.Wait()

		// The last read is from another new pod.
		var err error
		if final, _, err = readReports(t.Context(), newPod(t, s), v, h, len(firsts)); err != nil {
			t.Fatal(err)
		}
	})
	if t.Failed() {
		t.FailNow()
	}
	t.Logf("final log %v", final)
	h.check(t, reportModel())
	return final, h
}

// Concurrent reports are linearizable, also when the same report is sent twice at once
// with two tokens and when the store loses replies.
func TestReportCheckLinearizable(t *testing.T) {
	_, h := raceReports(t, nil,
		fake.DropResponse(),
		fake.FailAfter(objectstore.ErrPreconditionFailed),
		fake.FailAfter(objectstore.ErrUnknownOutcome),
		fake.Fail(objectstore.ErrUnknownOutcome),
		fake.DelayReply(time.Hour),
		fake.Delay(time.Hour),
	)
	if !slices.ContainsFunc(h.ops, func(op porcupine.Operation) bool {
		out, ok := op.Output.(reportOut)
		return ok && out.result == reportConflict
	}) {
		t.Error("no report lost a race")
	}
}

// The model refuses histories that a wrong writer would give.
func TestReportModelRefuses(t *testing.T) {
	first, renewed := contestedReport, renewedReport()
	late := first
	late.id, late.state = reportThree, margitv1.CheckState_CHECK_STATE_SUCCESS
	ok := func(seq uint64, token string) reportOut { return reportOut{result: reportOK, seq: seq, token: token} }
	read := reportIn{read: true}
	for name, tc := range map[string]struct {
		in   []reportIn
		out  []reportOut
		want bool
	}{
		"replay":              {[]reportIn{{op: first}, {op: renewed, base: 1}, read}, []reportOut{ok(3, tokenID), ok(3, tokenID), {log: []reportOp{first}}}, true},
		"replay, other token": {[]reportIn{{op: first}, {op: renewed, base: 1}}, []reportOut{ok(3, tokenID), ok(3, renewedTokenID)}, false},
		"recorded twice":      {[]reportIn{{op: first}, {op: renewed, base: 1}}, []reportOut{ok(3, tokenID), ok(4, renewedTokenID)}, false},
		"late success":        {[]reportIn{{op: first}, {op: late, base: 1}}, []reportOut{ok(3, tokenID), ok(4, tokenID)}, false},
		"stale snapshot":      {[]reportIn{{op: first}, {op: late}}, []reportOut{ok(3, tokenID), ok(4, tokenID)}, false},
		"lost result":         {[]reportIn{{op: first}, read}, []reportOut{ok(3, tokenID), {}}, false},
	} {
		h := &reportHistory{}
		for i := range tc.in {
			h.record(0, tc.in[i], tc.out[i], false, h.clock.Add(1))
		}
		if got := porcupine.CheckOperations(reportModel(), h.ops); got != tc.want {
			t.Errorf("%s: linearizable %t, want %t", name, got, tc.want)
		}
	}
}

// A pod dies at each kind of upload of a report that others race. The report commits as a
// whole or not at all, and never twice. The new pod that sends it again gets a definite
// answer.
func TestReportCheckCrash(t *testing.T) {
	for step, at := range map[string]string{"node": "/review/", "entry": "/wal/", "manifest": "/manifest"} {
		for _, applied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s applied=%t", step, applied), func(t *testing.T) {
				crash := &podCrash{at: at, applied: applied}
				log, h := raceReports(t, crash)
				if crash.landed != applied {
					t.Fatalf("the last upload landed: %t, want %t", crash.landed, applied)
				}
				first := reportFailed
				if step == "manifest" {
					first = reportUnknown
				}
				got := h.results(0, contestedReport)
				if len(got) < 2 || got[0].result != first {
					t.Fatalf("results of the pod that died: %v, want %s and another", got, first)
				}

				commits := 0
				for _, o := range log {
					if o.same(contestedReport) {
						commits++
					}
				}
				if step == "manifest" && applied {
					if log[0] != contestedReport || commits != 1 {
						t.Errorf("%d commits of the report in %v, want only the first", commits, log)
					}
					return
				}

				// The report is in the log only if one of its senders got its result.
				acked := slices.ContainsFunc(slices.Concat(got, h.results(1, renewedReport())), func(o reportOut) bool { return o.result == reportOK })
				if commits > 1 || (commits == 1) != acked {
					t.Errorf("%d commits of the report, acknowledged %t", commits, acked)
				}
			})
		}
	}
}
