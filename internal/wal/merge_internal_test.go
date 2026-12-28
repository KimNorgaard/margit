package wal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// readyMerge is pendingMerge for the version that decisionSnapshot registers, which is a
// fast-forward.
func readyMerge(edit func(b *margitv1.MergeBinding)) *margitv1.MergeBinding {
	return pendingMerge(func(b *margitv1.MergeBinding) {
		b.MergeBase = oldOID
		if edit != nil {
			edit(b)
		}
	})
}

// sizedMerge is readyMerge for the version that sizedSnapshot registers.
func sizedMerge() *margitv1.MergeBinding {
	return readyMerge(func(b *margitv1.MergeBinding) { b.PullRequestId = otherPullRequestID })
}

// forgeFunc sends the merge that b describes, or its cancellation.
type forgeFunc func(ctx context.Context, w *Writer, snap manifest.Snapshot, b *margitv1.MergeBinding) (ReviewReceipt, error)

// commitMerge merges as the person in b, with reviewer's token.
func commitMerge(ctx context.Context, w *Writer, snap manifest.Snapshot, b *margitv1.MergeBinding) (ReviewReceipt, error) {
	a := Actor{Subject: b.GetActorSubject(), AccountID: b.GetActorAccountId(), TokenID: tokenID, RequestID: "request"}
	return w.Merge(ctx, a, b.GetForgeClientId(), reviewRepo, snap, b, nil)
}

func mustMerge(t *testing.T, w *Writer, snap manifest.Snapshot, b *margitv1.MergeBinding) ReviewReceipt {
	t.Helper()
	got, err := commitMerge(t.Context(), w, snap, b)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// checkMerged checks that got is the receipt of the merge b at seq, that the stored
// index holds it, and that its entry holds the merge and the person.
func checkMerged(t *testing.T, s objectstore.Getter, b *margitv1.MergeBinding, seq uint64, got ReviewReceipt) {
	t.Helper()
	op := got.Operation
	if got.Seq != seq || op.GetOutcome() != margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED || !proto.Equal(op.GetMerge(), b) {
		t.Fatalf("receipt = %v, want a merge %v at seq %d", got, b, seq)
	}
	key, err := reviewindex.ForgeOperationKey(b.GetForgeClientId(), b.GetOperationId())
	e := checkReceiptAt(t, s, current(t, s), key, err, got)
	want := &margitv1.Entry{
		Seq: seq, RepoId: reviewRepo, Time: e.GetTime(), StateSha384: e.GetStateSha384(), ReviewSha384: e.GetReviewSha384(),
		Actor: b.GetActorSubject(), ActorAccountId: b.GetActorAccountId(), ActorTokenId: tokenID, RequestId: "request",
		Body: &margitv1.Entry_Push{Push: &margitv1.Push{
			Updates: []*margitv1.RefUpdate{{Ref: b.GetTargetRef(), OldOid: b.GetTargetOid(), NewOid: b.GetSourceOid()}},
			Merge:   b,
		}},
	}
	if !proto.Equal(e, want) {
		t.Errorf("entry = %v, want %v", e, want)
	}
}

// refs returns the refs of m by name.
func refs(m *margitv1.Manifest) map[string]string {
	oids := map[string]string{}
	for _, r := range m.GetRefs() {
		oids[string(r.GetName())] = r.GetOid()
	}
	return oids
}

// checkMoved checks that the stored manifest has the refs of snap, with the target
// branch at the source commit if merged is true.
func checkMoved(t *testing.T, s objectstore.Getter, snap manifest.Snapshot, merged bool) {
	t.Helper()
	want := refs(snap.Manifest)
	if merged {
		want[string(refName(2))] = newOID
	}
	if got := refs(current(t, s).Manifest); !maps.Equal(got, want) {
		t.Errorf("target at %s, want merged %t and every other ref unchanged", got[string(refName(2))], merged)
	}
}

// A merge moves the target branch and writes its receipt with one CAS. The index gets
// the receipt and the new movement of that branch, and nothing else.
func TestMergeCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := decisionSnapshot(t)
		c := &casStore{slowStore: s}
		w.s = c
		before := proto.CloneOf(snap.Manifest)
		old, err := indexRecords(t.Context(), s, snap.Manifest)
		if err != nil {
			t.Fatal(err)
		}
		b := readyMerge(nil)
		sent := proto.CloneOf(b)
		got := mustMerge(t, w, snap, b)
		if !proto.Equal(b, sent) || !proto.Equal(snap.Manifest, before) {
			t.Error("Merge changed the binding or the snapshot")
		}
		checkMerged(t, s, b, decisionSeq, got)
		checkMoved(t, s, snap, true)

		after := current(t, s)
		if c.n != 1 || after.Manifest.GetSeq() != decisionSeq || after.Manifest.GetReview().GetThroughSeq() != decisionSeq {
			t.Errorf("%d CAS requests, manifest at %d and index at %d, want one and both at %d", c.n, after.Manifest.GetSeq(), after.Manifest.GetReview().GetThroughSeq(), decisionSeq)
		}
		for key := range s.puts {
			if strings.Contains(key, "/packs/") {
				t.Errorf("uploaded %s, want no pack", key)
			}
		}

		// Besides the records of branches, only the receipt is new, and no introducer is.
		records, err := indexRecords(t.Context(), s, after.Manifest)
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := reviewindex.ForgeOperationKey(forgeClient, mergeID)
		if err != nil {
			t.Fatal(err)
		}
		delete(records, string(receipt))
		if !reflect.DeepEqual(records, old) {
			t.Errorf("records %v, want %v and the receipt", records, old)
		}
		for n, seq := range map[int]uint64{1: 2, 2: decisionSeq, 3: 2} {
			if rec, found := lookUp(t, s, after, refRecords(t, 0, n)[0].Key, nil); !found || rec.Seq != seq {
				t.Errorf("%s moved at seq %d, %t, want %d", refName(n), rec.Seq, found, seq)
			}
		}

		// The version is stale now, so another merge of it can't commit.
		again := readyMerge(func(b *margitv1.MergeBinding) { b.OperationId = laterID })
		if _, err := commitMerge(t.Context(), w, after, again); !errors.Is(err, reviewindex.ErrMergeRefused) {
			t.Errorf("second merge = %v, want ErrMergeRefused", err)
		}
	})
}

// A retry gets the receipt and writes nothing, also after both branches changed, and
// also if the forge had canceled the merge first.
func TestMergeReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := decisionSnapshot(t)
		canceled := readyMerge(func(b *margitv1.MergeBinding) { b.OperationId = laterID })
		cancellation := mustCancel(t, w, snap, canceled)
		b := readyMerge(nil)
		merged := mustMerge(t, w, current(t, s), b)

		// The target moves on, and the source is gone.
		later := current(t, s)
		setRef(t, later.Manifest, 2, strings.Repeat("4", 40))
		setRef(t, later.Manifest, 1, strings.Repeat("5", 40))
		later = commitRecords(t, s, w, later, refRecords(t, later.Manifest.GetSeq()+1, 1, 2)...)
		s.puts = map[string]int{}

		for name, tc := range map[string]struct {
			b    *margitv1.MergeBinding
			want ReviewReceipt
		}{"merged": {b, merged}, "canceled": {canceled, cancellation}} {
			for send, f := range map[string]forgeFunc{"merge": commitMerge, "cancel": cancelMerge} {
				got, err := f(t.Context(), w, later, tc.b)
				if err != nil || got.Seq != tc.want.Seq || !proto.Equal(got.Operation, tc.want.Operation) {
					t.Errorf("%s, %s again: %v, %v, want the receipt %v", name, send, got, err, tc.want)
				}
			}
		}
		if o := cancellation.Operation.GetOutcome(); o != margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED { //nolint:misspell // the spelling of ADR 0087
			t.Errorf("outcome of the canceled merge = %v", o)
		}

		// The ID stays taken for any other merge of this client, whoever sends it.
		for name, edit := range map[string]func(b *margitv1.MergeBinding){
			"pull request": func(b *margitv1.MergeBinding) { b.PullRequestId = otherPullRequestID },
			"version":      func(b *margitv1.MergeBinding) { b.VersionId = laterVersionID },
			"source ref":   func(b *margitv1.MergeBinding) { b.SourceRef = refName(3) },
			"target ref":   func(b *margitv1.MergeBinding) { b.TargetRef = refName(3) },
			"source":       func(b *margitv1.MergeBinding) { b.SourceOid = oldOID },
			"target":       func(b *margitv1.MergeBinding) { b.TargetOid = newOID },
			"merge base":   func(b *margitv1.MergeBinding) { b.MergeBase = newOID },
			"account":      func(b *margitv1.MergeBinding) { b.ActorAccountId = carol },
			"subject":      func(b *margitv1.MergeBinding) { b.ActorSubject = carolSubject },
		} {
			if got, err := commitMerge(t.Context(), w, later, readyMerge(edit)); !errors.Is(err, ErrOperationReused) || got.Operation != nil {
				t.Errorf("%s: %v, %v, want ErrOperationReused", name, got, err)
			}
		}

		// The receipt doesn't hide a wrong digest.
		wrong := readyMerge(nil)
		wrong.RequestDigest[0]++
		if got, err := commitMerge(t.Context(), w, later, wrong); !errors.Is(err, reviewindex.ErrBinding) || got.Operation != nil {
			t.Errorf("wrong digest: %v, %v, want ErrBinding", got, err)
		}
		if len(s.puts) != 0 {
			t.Errorf("sent %v, want nothing", s.puts)
		}
	})
}

// A refusal sends nothing, is definite, and names no value of the binding.
func TestMergeCommitRefused(t *testing.T) {
	type call struct {
		a           Actor
		client, pod string
		b           *margitv1.MergeBinding
	}
	edited := func(edit func(b *margitv1.MergeBinding)) func(c *call) {
		return func(c *call) { c.b = readyMerge(edit) }
	}
	type snapFunc func(t *testing.T, s *slowStore, w *Writer, snap *manifest.Snapshot)
	stored := func(records func(t *testing.T) []reviewindex.Record) snapFunc {
		return func(t *testing.T, s *slowStore, w *Writer, snap *manifest.Snapshot) {
			t.Helper()
			*snap = commitRecords(t, s, w, *snap, records(t)...)
		}
	}
	edit := func(edit func(m *margitv1.Manifest)) snapFunc {
		return func(_ *testing.T, _ *slowStore, _ *Writer, snap *manifest.Snapshot) { edit(snap.Manifest) }
	}
	moved := func(n int) snapFunc {
		return func(t *testing.T, _ *slowStore, _ *Writer, snap *manifest.Snapshot) {
			t.Helper()
			setRef(t, snap.Manifest, n, strings.Repeat("4", 40))
		}
	}
	type refusal struct {
		call func(c *call)
		snap snapFunc
		want error
	}

	// registered merges a registered version with these values.
	registered := func(source, base string) refusal {
		return refusal{
			call: edited(func(b *margitv1.MergeBinding) { b.VersionId, b.SourceOid, b.MergeBase = laterVersionID, source, base }),
			snap: func(t *testing.T, s *slowStore, w *Writer, snap *manifest.Snapshot) {
				t.Helper()
				v := registeredVersion()
				v.SourceOid, v.TargetOid, v.MergeBase = source, oldOID, base
				rec, err := reviewindex.VersionRecord(pullRequestID, laterVersionID, decisionSeq, v)
				if err != nil {
					t.Fatal(err)
				}
				setRef(t, snap.Manifest, 1, source)
				*snap = commitRecords(t, s, w, *snap, rec)
			},
			want: reviewindex.ErrMergeRefused,
		}
	}
	for name, tc := range map[string]refusal{
		"no binding":      {call: func(c *call) { c.b = nil }, want: reviewindex.ErrBinding},
		"invalid binding": {call: func(c *call) { c.b.VersionId = "" }, want: reviewindex.ErrBinding},
		"other client":    {call: func(c *call) { c.client = "client-9" }, want: reviewindex.ErrBinding},
		"other repository": {call: edited(func(b *margitv1.MergeBinding) {
			b.RepoId = "01ARYZ6S41TSV4RRFFQ69G5FZZ"
		}), want: reviewindex.ErrBinding},
		"other account":   {call: func(c *call) { c.a.AccountID = carol }, want: reviewindex.ErrBinding},
		"other subject":   {call: func(c *call) { c.a.Subject = carolSubject }, want: reviewindex.ErrBinding},
		"no account":      {call: func(c *call) { c.a.AccountID = "" }, want: reviewindex.ErrBinding},
		"other digest":    {call: func(c *call) { c.b.RequestDigest[0]++ }, want: reviewindex.ErrBinding},
		"stale digest":    {call: func(c *call) { c.b.OperationId = laterID }, want: reviewindex.ErrBinding},
		"other marker":    {call: edited(func(b *margitv1.MergeBinding) { b.Marker = otherMarker }), want: ErrReviewUnavailable},
		"restored pod":    {call: func(c *call) { c.pod = restoredMarker }, want: ErrReviewUnavailable},
		"no pod marker":   {call: func(c *call) { c.pod = "" }, want: ErrReviewUnavailable},
		"gap":             {snap: edit(func(m *margitv1.Manifest) { m.Review.ThroughSeq-- }), want: ErrReviewUnavailable},
		"not enabled":     {snap: edit(func(m *margitv1.Manifest) { m.Review = nil }), want: ErrReviewUnavailable},
		"no version":      {snap: func(_ *testing.T, _ *slowStore, _ *Writer, snap *manifest.Snapshot) { snap.Version = "" }, want: objectstore.ErrInvalidCondition},
		"other base":      {call: edited(func(b *margitv1.MergeBinding) { b.MergeBase = strings.Repeat("3", 40) }), want: reviewindex.ErrMergeRefused},
		"unknown request": {call: edited(func(b *margitv1.MergeBinding) { b.PullRequestId = otherPullRequestID }), want: reviewindex.ErrMergeRefused},
		"unknown version": {call: edited(func(b *margitv1.MergeBinding) { b.VersionId = laterVersionID }), want: reviewindex.ErrMergeRefused},

		// These versions are registered and current, but no fast-forward.
		"diverged":      registered(newOID, strings.Repeat("3", 40)),
		"nothing to do": registered(oldOID, oldOID),

		// Other branches at the same commits aren't the registered ones.
		"other target ref": {call: edited(func(b *margitv1.MergeBinding) { b.TargetRef = refName(3) }), want: reviewindex.ErrMergeRefused},
		"other source ref": {
			call: edited(func(b *margitv1.MergeBinding) { b.SourceRef = refName(3) }),
			snap: func(t *testing.T, _ *slowStore, _ *Writer, snap *manifest.Snapshot) {
				t.Helper()
				setRef(t, snap.Manifest, 3, newOID)
			},
			want: reviewindex.ErrMergeRefused,
		},

		// A branch that moved away and back leaves equal tips and a later record.
		"stale source": {snap: stored(func(t *testing.T) []reviewindex.Record { t.Helper(); return refRecords(t, decisionSeq, 1) }), want: reviewindex.ErrMergeRefused},
		"stale target": {snap: stored(func(t *testing.T) []reviewindex.Record { t.Helper(); return refRecords(t, decisionSeq, 2) }), want: reviewindex.ErrMergeRefused},

		// The manifest decides about the tips by itself too.
		"source elsewhere": {snap: moved(1), want: reviewindex.ErrMergeRefused},
		"target elsewhere": {snap: moved(2), want: reviewindex.ErrMergeRefused},

		// An invalid receipt isn't an absent one.
		"damaged receipt": {snap: stored(func(t *testing.T) []reviewindex.Record {
			t.Helper()
			key, err := reviewindex.ForgeOperationKey(forgeClient, mergeID)
			if err != nil {
				t.Fatal(err)
			}
			return []reviewindex.Record{{Key: key, Seq: decisionSeq, UncheckedValue: []byte("garbage")}}
		}), want: reviewindex.ErrRecord},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := decisionSnapshot(t)
				c := call{a: reviewer, client: forgeClient, pod: podMarker, b: readyMerge(nil)}
				if tc.call != nil {
					tc.call(&c)
				}
				if tc.snap != nil {
					tc.snap(t, s, w, &snap)
				}
				s.puts = map[string]int{}
				got, err := w.WithReviewMarkers(podMarkers(c.pod)).Merge(t.Context(), c.a, c.client, reviewRepo, snap, c.b, nil)
				if !errors.Is(err, tc.want) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) || got.Operation != nil {
					t.Fatalf("got %v, %v, want the definite error %v", got, err, tc.want)
				}
				for _, v := range []string{"client-", mergeID, pullRequestID, firstVersionID, "refs/heads", newOID, oldOID, bob, carol, "oidc-", "initial-"} {
					if strings.Contains(err.Error(), v) {
						t.Errorf("the error %q holds %q", err, v)
					}
				}
				if len(s.puts) != 0 {
					t.Errorf("sent %v, want nothing", s.puts)
				}
			})
		})
	}
}

// A merge that loses its CAS commits nothing, and every rule applies again on the newer
// manifest.
func TestMergeLostCAS(t *testing.T) {
	push := func(n int, oid string) func(*testing.T, *casStore, *Writer, manifest.Snapshot) {
		return func(t *testing.T, s *casStore, w *Writer, snap manifest.Snapshot) {
			t.Helper()
			snap.Manifest = proto.CloneOf(snap.Manifest)
			setRef(t, snap.Manifest, n, oid)
			commitRecords(t, s.slowStore, w, snap, refRecords(t, decisionSeq, n)...)
		}
	}
	for name, tc := range map[string]struct {
		winner func(t *testing.T, s *casStore, w *Writer, snap manifest.Snapshot)

		// want is the error on the newer manifest, or nil for a receipt at seq.
		want     error
		seq      uint64
		canceled bool
	}{
		"source push":          {winner: push(1, strings.Repeat("4", 40)), want: reviewindex.ErrMergeRefused},
		"target push":          {winner: push(2, strings.Repeat("4", 40)), want: reviewindex.ErrMergeRefused},
		"target pushed there":  {winner: push(2, newOID), want: reviewindex.ErrMergeRefused},
		"source away and back": {winner: push(1, newOID), want: reviewindex.ErrMergeRefused},
		"another branch":       {winner: push(3, newOID), seq: decisionSeq + 1},
		"compaction": {winner: func(t *testing.T, s *casStore, _ *Writer, _ manifest.Snapshot) {
			t.Helper()
			compaction(t, s)
		}, seq: decisionSeq},
		"itself": {winner: func(t *testing.T, _ *casStore, w *Writer, snap manifest.Snapshot) {
			t.Helper()
			mustMerge(t, w, snap, readyMerge(nil))
		}, seq: decisionSeq},
		"another merge of the version": {winner: func(t *testing.T, _ *casStore, w *Writer, snap manifest.Snapshot) {
			t.Helper()
			mustMerge(t, w, snap, readyMerge(func(b *margitv1.MergeBinding) { b.OperationId = laterID }))
		}, want: reviewindex.ErrMergeRefused},
		"cancellation": {winner: func(t *testing.T, _ *casStore, w *Writer, snap manifest.Snapshot) {
			t.Helper()
			mustCancel(t, w, snap, readyMerge(nil))
		}, seq: decisionSeq, canceled: true},

		// Whether the merge still has enough approvals is up to the caller, which decides
		// again because of the conflict.
		"withdrawal": {winner: func(t *testing.T, _ *casStore, w *Writer, snap manifest.Snapshot) {
			t.Helper()
			mustDecide(t, w, admin, snap, withdrawWith(withdrawal(withdrawID)))
		}, seq: decisionSeq + 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := decisionSnapshot(t)
				if name == "compaction" {
					m := proto.CloneOf(snap.Manifest)
					resize(t, m, 100_000)
					snap = storeReview(t, s.Store, m)
				}
				other := w.WithReviewMarkers(podMarkers(podMarker))
				c := &casStore{slowStore: s}
				var won []byte
				c.before = func(int) {
					tc.winner(t, c, other, snap)
					won = storedManifest(t, s)
				}
				w.s = c
				if got, err := commitMerge(t.Context(), w, snap, readyMerge(nil)); !errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) || got.Operation != nil {
					t.Fatalf("got %v, %v, want ErrConflict", got, err)
				}
				if c.n != 1 || !bytes.Equal(storedManifest(t, s), won) {
					t.Errorf("%d CAS requests, want one that changed nothing", c.n)
				}

				c.before = nil
				newer := current(t, s)
				got, err := commitMerge(t.Context(), w, newer, readyMerge(nil))
				if !errors.Is(err, tc.want) || got.Seq != tc.seq {
					t.Fatalf("on the newer manifest: %v, %v, want seq %d, %v", got, err, tc.seq, tc.want)
				}
				if tc.want != nil || tc.canceled {
					if !bytes.Equal(storedManifest(t, s), won) {
						t.Error("the merge changed the manifest")
					}
					if canceled := got.Operation.GetOutcome() == margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED; canceled != tc.canceled { //nolint:misspell // the spelling of ADR 0087
						t.Errorf("outcome %v, want canceled %t", got.Operation.GetOutcome(), tc.canceled)
					}
					return
				}
				checkMerged(t, s, readyMerge(nil), tc.seq, got)
				checkMoved(t, s, newer, true)
			})
		})
	}
}

// A merge reads each node once, also with no room to keep more nodes and after the
// caller looked for the receipt, and a retry under the same root reads none again.
func TestMergeReusesReads(t *testing.T) {
	for name, full := range map[string]bool{"room": false, "no room": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := sizedMerge()
				s, w, snap := sizedSnapshot(t, 100_000)
				gets := &countedGets{Getter: s, gets: map[string]int{}}
				w.guard.g = gets
				var newer manifest.Snapshot
				s.before = func(int) { newer = compaction(t, s) }

				reads := w.ReviewReads()
				if full {
					reads.size = maxReviewReads
				}
				key, err := reviewindex.ForgeOperationKey(forgeClient, mergeID)
				if err != nil {
					t.Fatal(err)
				}
				if _, found, err := reads.Lookup(t.Context(), reviewRepo, snap.Manifest, key); err != nil || found {
					t.Fatalf("Lookup = %v, %v, want no receipt", found, err)
				}
				merge := func(snap manifest.Snapshot) (ReviewReceipt, map[string]int, error) {
					got, err := w.Merge(t.Context(), Actor{Subject: bobSubject, AccountID: bob, TokenID: tokenID, RequestID: "request"}, forgeClient, reviewRepo, snap, b, reads)
					nodes := gets.take()
					delete(nodes, manifest.Key(reviewRepo))
					return got, nodes, err
				}
				_, first, err := merge(snap)
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("got %v, want ErrConflict", err)
				}
				if len(first) < 3 {
					t.Errorf("read %v, want the root and several leaves", first)
				}
				for key, n := range first {
					if n != 1 {
						t.Errorf("read %s %d times, want once", key, n)
					}
				}

				s.before = nil
				got, again, err := merge(newer)
				if err != nil {
					t.Fatal(err)
				}
				if !full && len(again) != 0 {
					t.Errorf("the retry read %v again under the same root", again)
				}
				checkMerged(t, s, b, newer.Manifest.GetSeq()+1, got)
			})
		})
	}
}

// A node that arrives damaged stops an approval or a merge, and isn't kept. The next
// attempt with the same reads gets it from the store again and commits.
func TestDecideAfterDamagedRead(t *testing.T) {
	forge := Actor{Subject: bobSubject, AccountID: bob, TokenID: tokenID, RequestID: "request"}
	for name, send := range map[string]func(ctx context.Context, w *Writer, snap manifest.Snapshot, reads *ReviewReads) (ReviewReceipt, error){
		"approve": func(ctx context.Context, w *Writer, snap manifest.Snapshot, reads *ReviewReads) (ReviewReceipt, error) {
			return w.ApproveWithReads(ctx, reviewer, reviewRepo, snap, podMarker, approval(approveID, 0), proposed, reads)
		},
		"merge": func(ctx context.Context, w *Writer, snap manifest.Snapshot, reads *ReviewReads) (ReviewReceipt, error) {
			return w.Merge(ctx, forge, forgeClient, reviewRepo, snap, readyMerge(nil), reads)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Records of others keep the version away from the receipt and the approval.
				snapshot := func() (*slowStore, *Writer, manifest.Snapshot, *countedGets) {
					s, w, snap := decisionSnapshot(t)
					var records []reviewindex.Record
					for i := range 200 {
						id := fmt.Sprintf("%026d", i)
						approvalKey, err := reviewindex.ApprovalKey(pullRequestID, id, carol)
						if err != nil {
							t.Fatal(err)
						}
						receiptKey, err := reviewindex.AccountOperationKey(alice, id)
						if err != nil {
							t.Fatal(err)
						}
						for _, key := range [][]byte{approvalKey, receiptKey} {
							records = append(records, reviewindex.Record{Key: key, Seq: decisionSeq, UncheckedValue: make([]byte, 100)})
						}
					}
					snap = commitRecords(t, s, w, snap, records...)
					s.puts = map[string]int{}
					gets := &countedGets{Getter: s, gets: map[string]int{}}
					w.guard.g = gets
					return s, w, snap, gets
				}
				_, w, snap, gets := snapshot()
				if _, err := send(t.Context(), w, snap, w.ReviewReads()); err != nil {
					t.Fatal(err)
				}
				nodes := 0
				for key := range gets.take() {
					if strings.Contains(key, "/review/") {
						nodes++
					}
				}
				if nodes < 5 {
					t.Fatalf("read %d nodes, want the root and several leaves", nodes)
				}

				// Each index has other node keys, so the faults go by the order of the reads.
				for i := range nodes {
					s, w, snap, _ := snapshot()
					reads := w.ReviewReads()
					s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/review/*", Skip: i, Times: 1, Fault: fake.Corrupt()})
					if got, err := send(t.Context(), w, snap, reads); !errors.Is(err, reviewindex.ErrNode) || got.Operation != nil {
						t.Fatalf("read %d damaged: %v, %v, want ErrNode", i, got, err)
					}
					if len(s.puts) != 0 {
						t.Errorf("read %d damaged: sent %v, want nothing", i, s.puts)
					}
					for key, b := range reads.nodes {
						if !bytes.Equal(b, readObject(t, s, key)) {
							t.Errorf("read %d damaged: kept other bytes of %s than the store has", i, key)
						}
					}
					if got, err := send(t.Context(), w, snap, reads); err != nil || got.Seq != snap.Manifest.GetSeq()+1 {
						t.Errorf("after damaged read %d: %v, %v, want a commit", i, got, err)
					}
				}
			})
		})
	}
}

// forgeOps returns both operations of a forge on the version that sizedSnapshot
// registers, with the check of their receipt.
func forgeOps() map[string]struct {
	send  forgeFunc
	check func(t *testing.T, s objectstore.Getter, b *margitv1.MergeBinding, seq uint64, got ReviewReceipt)
} {
	return map[string]struct {
		send  forgeFunc
		check func(t *testing.T, s objectstore.Getter, b *margitv1.MergeBinding, seq uint64, got ReviewReceipt)
	}{"merge": {commitMerge, checkMerged}, "cancel": {cancelMerge, checkCanceled}}
}

func mustSend(t *testing.T, send forgeFunc, w *Writer, snap manifest.Snapshot) ReviewReceipt {
	t.Helper()
	got, err := send(t.Context(), w, snap, sizedMerge())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// forgeGrowth returns how many bytes a merge or a cancellation adds to the manifest.
func forgeGrowth(t *testing.T, send forgeFunc) int {
	t.Helper()
	return growth(t, func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
		_, err := send(ctx, w, snap, sizedMerge())
		return manifest.Snapshot{}, err
	})
}

// checkForgeTooLarge checks that send on snap is refused for the size and sends nothing,
// not even a node or the entry.
func checkForgeTooLarge(t *testing.T, s *casStore, w *Writer, snap manifest.Snapshot, send forgeFunc) {
	t.Helper()
	s.puts = map[string]int{}
	before, entries := storedManifest(t, s), len(snap.Manifest.GetEntries())
	got, err := send(t.Context(), w, snap, sizedMerge())
	if err != ErrManifestTooLarge || got.Operation != nil { //nolint:errorlint // It is returned unwrapped.
		t.Errorf("got %v, %v, want ErrManifestTooLarge", got, err)
	}
	if len(s.puts) != 0 || !bytes.Equal(storedManifest(t, s), before) || len(snap.Manifest.GetEntries()) != entries {
		t.Errorf("sent %v, want nothing and an unchanged manifest", s.puts)
	}
}

// A merge or a cancellation may write a manifest of exactly the cap and none of a byte
// more. At the cap, a recorded one still gets its receipt, and the checks of the request
// and the rules of a merge still come first.
func TestMergeManifestSize(t *testing.T) {
	for name, op := range forgeOps() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fits := MaxManifestSize - forgeGrowth(t, op.send)
				b := sizedMerge()
				s, w, snap := sizedSnapshot(t, fits)
				got := mustSend(t, op.send, w, snap)
				if n := len(storedManifest(t, s)); n != MaxManifestSize || s.n != 1 {
					t.Errorf("stored %d bytes with %d CAS requests, want %d with one", n, s.n, MaxManifestSize)
				}
				full := current(t, s)
				s.puts = map[string]int{}
				if again := mustSend(t, op.send, w, full); again.Seq != got.Seq || !proto.Equal(again.Operation, got.Operation) {
					t.Errorf("replay = %v, want the receipt %v", again, got)
				}
				wrong := readyMerge(func(b *margitv1.MergeBinding) { b.OperationId = laterID })
				wrong.RequestDigest[0]++
				for name, tc := range map[string]struct {
					b    *margitv1.MergeBinding
					want error
				}{
					"other request": {readyMerge(func(b *margitv1.MergeBinding) { b.VersionId = laterVersionID }), ErrOperationReused},
					"other marker":  {readyMerge(func(b *margitv1.MergeBinding) { b.Marker = otherMarker }), ErrReviewUnavailable},
					"wrong digest":  {wrong, reviewindex.ErrBinding},
				} {
					if _, err := op.send(t.Context(), w, full, tc.b); !errors.Is(err, tc.want) {
						t.Errorf("%s: %v, want %v", name, err, tc.want)
					}
				}
				if name == "merge" {
					stale := readyMerge(func(b *margitv1.MergeBinding) { b.PullRequestId, b.OperationId = otherPullRequestID, laterID })
					if _, err := op.send(t.Context(), w, full, stale); !errors.Is(err, reviewindex.ErrMergeRefused) {
						t.Errorf("stale version: %v, want ErrMergeRefused", err)
					}
				}
				if len(s.puts) != 0 {
					t.Errorf("sent %v at the cap, want nothing", s.puts)
				}

				for _, size := range []int{fits + 1, MaxManifestSize, MaxManifestSize + 1000} {
					s, w, snap := sizedSnapshot(t, size)
					checkForgeTooLarge(t, s, w, snap, op.send)

					// It stays refused, and commits once there is room.
					checkForgeTooLarge(t, s, w, snap, op.send)
					got := mustSend(t, op.send, w, compaction(t, s))
					op.check(t, s, b, snap.Manifest.GetSeq()+1, got)
				}
			})
		})
	}
}

// Each call measures the manifest that it replaces, not the one of an earlier call.
func TestMergeManifestSizeAfterConflict(t *testing.T) {
	for name, op := range forgeOps() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fits := MaxManifestSize - forgeGrowth(t, op.send)
				for name, tc := range map[string]struct {
					write func(t *testing.T, s *casStore) manifest.Snapshot
					full  bool
				}{"filled": {fill, true}, "compacted": {compaction, false}} {
					// The first CAS loses, or its reply is lost as well.
					for _, lost := range []bool{false, true} {
						s, w, snap := sizedSnapshot(t, fits)
						var newer manifest.Snapshot
						s.before = func(n int) {
							if n != 1 {
								return
							}
							newer = tc.write(t, s)
							if lost {
								// Added after the winner's write, which would meet it otherwise.
								s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
							}
						}
						_, err := op.send(t.Context(), w, snap, sizedMerge())
						if !errors.Is(err, ErrConflict) || errors.Is(err, ErrManifestTooLarge) {
							t.Fatalf("%s, reply lost %t: %v, want ErrConflict", name, lost, err)
						}
						if tc.full {
							checkForgeTooLarge(t, s, w, newer, op.send)
							continue
						}
						got := mustSend(t, op.send, w, newer)
						op.check(t, s, sizedMerge(), newer.Manifest.GetSeq()+1, got)
					}
				}
			})
		})
	}
}

// A commit that reaches the cap and loses its reply is found, at once or by a retry,
// and is never refused for the size.
func TestMergeLostReply(t *testing.T) {
	for name, op := range forgeOps() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fits := MaxManifestSize - forgeGrowth(t, op.send)
				for _, down := range []bool{false, true} {
					s, w, snap := sizedSnapshot(t, fits)
					gets := &downGets{Getter: s}
					w.guard.g = gets
					s.before = func(int) { gets.down = down }
					s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: 1, Fault: fake.DropResponse()})
					got, err := op.send(t.Context(), w, snap, sizedMerge())
					gets.down = false
					if down {
						if !errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrManifestTooLarge) || got.Operation != nil || s.n != 1 {
							t.Fatalf("got %v, %v after %d CAS requests, want ErrUnknownOutcome after one", got, err, s.n)
						}
						s.puts = map[string]int{}
						got, err = op.send(t.Context(), w, current(t, s), sizedMerge())
						if len(s.puts) != 0 {
							t.Errorf("the retry sent %v, want nothing", s.puts)
						}
					}
					if err != nil {
						t.Fatal(err)
					}
					op.check(t, s, sizedMerge(), snap.Manifest.GetSeq()+1, got)
				}
			})
		})
	}
}

// While the outcome is unknown, the writer reports only that, also when another write
// filled the manifest. A CAS that is still on its way can't land after a newer write,
// also if that one canceled the merge.
func TestMergeUnknownOutcome(t *testing.T) {
	for name, op := range forgeOps() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fits := MaxManifestSize - forgeGrowth(t, op.send)

				s, w, snap := sizedSnapshot(t, fits)
				gets := &downGets{Getter: s}
				w.guard.g = gets
				var newer manifest.Snapshot
				s.before = func(int) {
					newer, gets.down = fill(t, s), true
				}
				if _, err := op.send(t.Context(), w, snap, sizedMerge()); !errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrManifestTooLarge) || errors.Is(err, ErrConflict) {
					t.Fatalf("read-back failed: %v, want only ErrUnknownOutcome", err)
				}
				if s.n != 1 {
					t.Errorf("sent %d CAS requests, want one", s.n)
				}
				gets.down, s.before = false, nil
				checkForgeTooLarge(t, s, w, newer, op.send)

				for next, op2 := range forgeOps() {
					s, w, snap = sizedSnapshot(t, fits)
					s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: casResends + 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
					if _, err := op.send(t.Context(), w, snap, sizedMerge()); !errors.Is(err, ErrUnknownOutcome) || s.n != casResends+1 {
						t.Fatalf("%v after %d CAS requests, want ErrUnknownOutcome after %d", err, s.n, casResends+1)
					}
					held, cond := s.body, s.cond
					got := mustSend(t, op2.send, w, current(t, s))
					if _, err := s.Store.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(held), int64(len(held)), cond); !errors.Is(err, objectstore.ErrPreconditionFailed) {
						t.Errorf("the held CAS = %v, want ErrPreconditionFailed", err)
					}
					op2.check(t, s, sizedMerge(), snap.Manifest.GetSeq()+1, got)
					checkMoved(t, s, snap, next == "merge")
				}
			})
		})
	}
}

// At the cap, both a merge and its cancellation are refused. Once there is room, one of
// them commits, both get its receipt, and the target moves only if the merge won.
func TestMergeRacesCancelAfterCap(t *testing.T) {
	outcomes := map[margitv1.ReviewOutcome]bool{}
	for _, first := range []string{"merge", "cancel"} {
		synctest.Test(t, func(t *testing.T) {
			ops := forgeOps()
			s, w, full := sizedSnapshot(t, MaxManifestSize)
			for _, op := range ops {
				checkForgeTooLarge(t, s, w, full, op.send)
			}
			room := compaction(t, s)

			// Both send their CAS on the same snapshot, first ahead of the other.
			var wg sync.WaitGroup
			ahead := make(chan struct{})
			receipts := make(chan ReviewReceipt, len(ops))
			for name, op := range ops {
				pod := newPod(t, s.slowStore)
				c := &casStore{slowStore: s.slowStore}
				c.before = func(n int) {
					if name != first && n == 1 {
						<-ahead
					}
				}
				pod.s = c
				wg.Go(func() {
					got, err := op.send(t.Context(), pod, room, sizedMerge())
					switch {
					case name == first:
						close(ahead)
					case errors.Is(err, ErrConflict):
						got, err = op.send(t.Context(), pod, current(t, s), sizedMerge())
					default:
						t.Errorf("%s = %v, %v, want ErrConflict", name, got, err)
					}
					if err != nil {
						t.Errorf("%s: %v", name, err)
					}
					receipts <- got
				})
			}
			wg.Wait()
			a, b := <-receipts, <-receipts
			if a.Seq != b.Seq || !proto.Equal(a.Operation, b.Operation) {
				t.Errorf("receipts %v and %v, want the same", a, b)
			}
			ops[first].check(t, s, sizedMerge(), room.Manifest.GetSeq()+1, a)
			checkMoved(t, s, room, first == "merge")
			if n := current(t, s).Manifest.GetSeq(); n != room.Manifest.GetSeq()+1 {
				t.Errorf("manifest at seq %d, want one commit after %d", n, room.Manifest.GetSeq())
			}
			outcomes[a.Operation.GetOutcome()] = true
		})
	}
	if len(outcomes) != 2 {
		t.Errorf("outcomes %v, want both", outcomes)
	}
}

// A merge finds a version of either kind in the index of the manifest that it replaces,
// by the version of that manifest.
func TestCheckMergeableKinds(t *testing.T) {
	b := readyMerge(func(b *margitv1.MergeBinding) { b.VersionId = laterVersionID })
	must := func(rec reviewindex.Record, err error) reviewindex.Record {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}

	// A person registers the first version at 5, a push moves the source at 6, and the
	// later version follows at 7.
	refs := make([]reviewindex.Record, 0, 2)
	for i, seq := range []uint64{6, 4} {
		key, err := reviewindex.RefKey(refName(i + 1))
		refs = append(refs, must(reviewindex.Record{Key: key, Seq: seq}, err))
	}
	slices.SortFunc(refs, func(a, b reviewindex.Record) int { return bytes.Compare(a.Key, b.Key) })
	r := registration()
	r.FirstVersion.SourceOid = strings.Repeat("3", 40)
	opened := must(reviewindex.PullRequestRecord(pullRequestID, r.GetPullRequest()))
	first := must(reviewindex.VersionRecord(pullRequestID, firstVersionID, 5, r.GetFirstVersion()))
	v := registeredVersion()
	v.SourceOid = newOID
	person := must(reviewindex.VersionRecord(pullRequestID, laterVersionID, 7, v))
	automatic := automaticRecord(t)
	move := must(reviewindex.SourceMoveRecord(pullRequestID, 7, &margitv1.ReviewSourceMove{SourceSeq: 6}))

	// The pull request names the later version as its first.
	r.PullRequest.FirstVersionId = laterVersionID
	openedLater := must(reviewindex.PullRequestRecord(pullRequestID, r.GetPullRequest()))

	for name, tc := range map[string]struct {
		version uint32
		records []reviewindex.Record
		want    error
	}{
		"version 4, person":          {4, []reviewindex.Record{opened, first, person}, nil},
		"version 5, person":          {5, []reviewindex.Record{opened, first, person}, nil},
		"version 5, person first":    {5, []reviewindex.Record{openedLater, person}, nil},
		"version 5, automatic":       {5, []reviewindex.Record{opened, first, automatic, move}, nil},
		"version 5, automatic first": {5, []reviewindex.Record{openedLater, first, automatic, move}, reviewindex.ErrRecord},
		"version 5, both":            {5, []reviewindex.Record{opened, first, person, automatic, move}, reviewindex.ErrRecord},
		"version 5, neither":         {5, []reviewindex.Record{opened, first}, reviewindex.ErrMergeRefused},
		"version 4, automatic":       {4, []reviewindex.Record{opened, first, automatic, move}, reviewindex.ErrNode},
	} {
		s := fake.New(nil)
		m := putLeaf(t, s, tc.version, slices.Concat(refs, tc.records)...)
		m.Refs = []*margitv1.Ref{{Name: refName(1), Oid: newOID}, {Name: refName(2), Oid: oldOID}}
		reads := &ReviewReads{reviewReads{g: s, maxOverflow: maxRegisterOverflow}}
		if err := CheckMergeable(t.Context(), reads, reviewRepo, m, b); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", name, err, tc.want)
		}
	}
}
