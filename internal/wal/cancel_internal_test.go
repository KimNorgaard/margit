package wal

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
)

const (
	forgeClient = "client-8"
	mergeID     = "01ARYZ6S41TSV4RRFFQ69G5FM1"
	cancelReqID = "01ARYZ6S41TSV4RRFFQ69G5FR1"
	retryReqID  = "01ARYZ6S41TSV4RRFFQ69G5FR2"

	// cancelSeq is the first seq after indexedSnapshot.
	cancelSeq = 3
)

// pendingMerge returns a binding with the right digest, after edit changed its values.
// Nothing registered its version, and it is no fast-forward.
func pendingMerge(edit func(b *margitv1.MergeBinding)) *margitv1.MergeBinding {
	b := &margitv1.MergeBinding{
		OperationId: mergeID, Marker: podMarker, ForgeClientId: forgeClient, RepoId: reviewRepo,
		PullRequestId: pullRequestID, VersionId: firstVersionID,
		SourceRef: refName(1), TargetRef: refName(2),
		SourceOid: newOID, TargetOid: oldOID, MergeBase: strings.Repeat("3", 40),
		ActorAccountId: bob, ActorSubject: bobSubject,
	}
	if edit != nil {
		edit(b)
	}
	b.RequestDigest = reviewdigest.Merge(b)
	return b
}

func cancelMerge(ctx context.Context, w *Writer, snap manifest.Snapshot, b *margitv1.MergeBinding) (ReviewReceipt, error) {
	return w.CancelMerge(ctx, b.GetForgeClientId(), cancelReqID, reviewRepo, snap, b)
}

func mustCancel(t *testing.T, w *Writer, snap manifest.Snapshot, b *margitv1.MergeBinding) ReviewReceipt {
	t.Helper()
	got, err := cancelMerge(t.Context(), w, snap, b)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// commitMerge stores a commit after snap that holds the receipt of the merge b, and
// returns both. It stands in for a merge until a writer commits one.
func commitMerge(t *testing.T, s *slowStore, w *Writer, snap manifest.Snapshot, b *margitv1.MergeBinding) (manifest.Snapshot, ReviewReceipt) {
	t.Helper()
	seq := snap.Manifest.GetSeq() + 1
	key, err := reviewindex.ForgeOperationKey(b.GetForgeClientId(), b.GetOperationId())
	if err != nil {
		t.Fatal(err)
	}
	op := &margitv1.ReviewOperation{Merge: b, Outcome: margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED, EntryKey: newEntryKey(reviewRepo, seq, time.Now())}
	r, err := reviewindex.OperationRecord(reviewRepo, key, seq, op)
	if err != nil {
		t.Fatal(err)
	}
	return commitRecords(t, s, w, snap, r), ReviewReceipt{Seq: seq, Operation: op}
}

// checkCanceled checks that got is the receipt of a cancellation of b at seq, that the
// stored index holds it, and that its entry names the forge and no person outside b.
func checkCanceled(t *testing.T, s objectstore.Getter, b *margitv1.MergeBinding, seq uint64, got ReviewReceipt) {
	t.Helper()
	op := got.Operation
	if got.Seq != seq || op.GetOutcome() != margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED || !proto.Equal(op.GetMerge(), b) { //nolint:misspell // the spelling of ADR 0087
		t.Fatalf("receipt = %v, want a cancellation of %v at seq %d", got, b, seq)
	}
	key, err := reviewindex.ForgeOperationKey(b.GetForgeClientId(), b.GetOperationId())
	e := checkReceiptAt(t, s, current(t, s), key, err, got)
	want := &margitv1.Entry{
		Seq: seq, RepoId: reviewRepo, Time: e.GetTime(), Actor: "forge:" + b.GetForgeClientId(), RequestId: cancelReqID,
		StateSha384: e.GetStateSha384(), ReviewSha384: e.GetReviewSha384(),
		Body: &margitv1.Entry_CancelMerge{CancelMerge: &margitv1.CancelMerge{Merge: b}},
	}
	if !proto.Equal(e, want) {
		t.Errorf("entry = %v, want %v", e, want)
	}
}

func TestCancelMerge(t *testing.T) {
	// These are the longest values that a binding can hold, with a subject of 255 bytes
	// after its issuer.
	longest := pendingMerge(func(b *margitv1.MergeBinding) {
		b.ForgeClientId = strings.Repeat("c", 64)
		b.SourceRef = []byte("refs/heads/" + strings.Repeat("s", 1000-len("refs/heads/")))
		b.TargetRef = []byte("refs/heads/" + strings.Repeat("t", 1000-len("refs/heads/")))
		b.ActorSubject = strings.TrimSuffix(bobSubject, "bob") + strings.Repeat("s", 255)
	})
	for name, b := range map[string]*margitv1.MergeBinding{"unregistered": pendingMerge(nil), "largest": longest} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				sent := proto.CloneOf(b)
				got := mustCancel(t, w, snap, b)
				if !proto.Equal(b, sent) {
					t.Error("CancelMerge changed the binding")
				}
				checkCanceled(t, s, b, cancelSeq, got)

				m := current(t, s).Manifest
				if m.GetReview().GetThroughSeq() != cancelSeq || !proto.Equal(&margitv1.Manifest{Refs: m.GetRefs()}, &margitv1.Manifest{Refs: snap.Manifest.GetRefs()}) {
					t.Errorf("index at %d, want %d and unchanged refs", m.GetReview().GetThroughSeq(), cancelSeq)
				}
			})
		})
	}
}

// A retry gets the receipt under the client's operation ID and writes nothing. That is
// the merge's if the merge committed first.
func TestCancelMergeReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)
		b := pendingMerge(nil)
		canceled := mustCancel(t, w, snap, b)
		merged := pendingMerge(func(b *margitv1.MergeBinding) { b.OperationId = laterID })
		later, committed := commitMerge(t, s, w, current(t, s), merged)
		s.puts = map[string]int{}

		for name, tc := range map[string]struct {
			b    *margitv1.MergeBinding
			want ReviewReceipt
		}{"canceled": {b, canceled}, "committed": {merged, committed}} {
			got, err := w.CancelMerge(t.Context(), forgeClient, retryReqID, reviewRepo, later, tc.b)
			if err != nil || got.Seq != tc.want.Seq || !proto.Equal(got.Operation, tc.want.Operation) {
				t.Errorf("%s: %v, %v, want the receipt %v", name, got, err, tc.want)
			}
		}
		for name, edit := range map[string]func(b *margitv1.MergeBinding){
			"pull request": func(b *margitv1.MergeBinding) { b.PullRequestId = otherPullRequestID },
			"version":      func(b *margitv1.MergeBinding) { b.VersionId = laterVersionID },
			"source ref":   func(b *margitv1.MergeBinding) { b.SourceRef = refName(3) },
			"target ref":   func(b *margitv1.MergeBinding) { b.TargetRef = refName(3) },
			"source":       func(b *margitv1.MergeBinding) { b.SourceOid = oldOID },
			"target":       func(b *margitv1.MergeBinding) { b.TargetOid = newOID },
			"merge base":   func(b *margitv1.MergeBinding) { b.MergeBase = oldOID },
			"account":      func(b *margitv1.MergeBinding) { b.ActorAccountId = carol },
			"subject":      func(b *margitv1.MergeBinding) { b.ActorSubject = carolSubject },
		} {
			if got, err := cancelMerge(t.Context(), w, later, pendingMerge(edit)); !errors.Is(err, ErrOperationReused) || got.Operation != nil {
				t.Errorf("%s: %v, %v, want ErrOperationReused", name, got, err)
			}
		}

		// The receipt doesn't hide a wrong digest.
		wrong := pendingMerge(nil)
		wrong.RequestDigest[0]++
		if got, err := cancelMerge(t.Context(), w, later, wrong); !errors.Is(err, reviewindex.ErrBinding) || got.Operation != nil {
			t.Errorf("wrong digest: %v, %v, want ErrBinding", got, err)
		}
		if len(s.puts) != 0 {
			t.Errorf("sent %v, want nothing", s.puts)
		}

		// The ID belongs to the client, so another one can use it.
		other := pendingMerge(func(b *margitv1.MergeBinding) { b.ForgeClientId = "client-9" })
		checkCanceled(t, s, other, later.Manifest.GetSeq()+1, mustCancel(t, w, later, other))
	})
}

// A refusal sends nothing, is definite, and names no value of the binding.
func TestCancelMergeRefused(t *testing.T) {
	type call struct {
		client, request, repo, pod string
		b                          *margitv1.MergeBinding
	}
	for name, tc := range map[string]struct {
		call func(c *call)
		snap func(t *testing.T, s *slowStore, w *Writer, snap *manifest.Snapshot)
		want error
	}{
		"no binding":      {call: func(c *call) { c.b = nil }, want: reviewindex.ErrBinding},
		"invalid binding": {call: func(c *call) { c.b.VersionId = "" }, want: reviewindex.ErrBinding},
		"other client":    {call: func(c *call) { c.client = "client-9" }, want: reviewindex.ErrBinding},
		"other repository": {call: func(c *call) {
			c.b = pendingMerge(func(b *margitv1.MergeBinding) { b.RepoId = "01ARYZ6S41TSV4RRFFQ69G5FZZ" })
		}, want: reviewindex.ErrBinding},
		"other digest": {call: func(c *call) { c.b.RequestDigest[0]++ }, want: reviewindex.ErrBinding},
		"stale digest": {call: func(c *call) { c.b.ActorAccountId = carol }, want: reviewindex.ErrBinding},
		"request ID":   {call: func(c *call) { c.request = "request" }},
		"other marker": {call: func(c *call) { c.b = pendingMerge(func(b *margitv1.MergeBinding) { b.Marker = otherMarker }) }, want: ErrReviewUnavailable},
		"restored pod": {call: func(c *call) { c.pod = restoredMarker }, want: ErrReviewUnavailable},
		"gap": {snap: func(_ *testing.T, _ *slowStore, _ *Writer, snap *manifest.Snapshot) {
			snap.Manifest.Review.ThroughSeq--
		}, want: ErrReviewUnavailable},
		"not enabled": {snap: func(_ *testing.T, _ *slowStore, _ *Writer, snap *manifest.Snapshot) {
			snap.Manifest.Review = nil
		}, want: ErrReviewUnavailable},
		"no version": {snap: func(_ *testing.T, _ *slowStore, _ *Writer, snap *manifest.Snapshot) {
			snap.Version = ""
		}, want: objectstore.ErrInvalidCondition},

		// An invalid receipt isn't an absent one.
		"damaged receipt": {snap: func(t *testing.T, s *slowStore, w *Writer, snap *manifest.Snapshot) {
			t.Helper()
			key, err := reviewindex.ForgeOperationKey(forgeClient, mergeID)
			if err != nil {
				t.Fatal(err)
			}
			*snap = commitRecords(t, s, w, *snap, reviewindex.Record{Key: key, Seq: cancelSeq, UncheckedValue: []byte("garbage")})
			s.puts = map[string]int{}
		}, want: reviewindex.ErrRecord},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				c := call{client: forgeClient, request: cancelReqID, repo: reviewRepo, pod: podMarker, b: pendingMerge(nil)}
				if tc.call != nil {
					tc.call(&c)
				}
				if tc.snap != nil {
					tc.snap(t, s, w, &snap)
				}
				got, err := w.WithReviewMarkers(podMarkers(c.pod)).CancelMerge(t.Context(), c.client, c.request, c.repo, snap, c.b)
				if err == nil || tc.want != nil && !errors.Is(err, tc.want) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) || got.Operation != nil {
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

// Whoever loses the CAS commits nothing, and the next call decides on the newer
// manifest. A merge that won keeps its receipt.
func TestCancelMergeLostCAS(t *testing.T) {
	b := pendingMerge(nil)
	for name, tc := range map[string]struct {
		winner  func(t *testing.T, s *slowStore, w *Writer, snap manifest.Snapshot)
		outcome margitv1.ReviewOutcome
		seq     uint64
	}{
		"merge": {func(t *testing.T, s *slowStore, w *Writer, snap manifest.Snapshot) {
			t.Helper()
			commitMerge(t, s, w, snap, b)
		}, margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED, cancelSeq},
		"itself": {func(t *testing.T, _ *slowStore, w *Writer, snap manifest.Snapshot) {
			t.Helper()
			mustCancel(t, w, snap, b)
		}, margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED, cancelSeq}, //nolint:misspell // the spelling of ADR 0087
		"push": {func(t *testing.T, s *slowStore, w *Writer, snap manifest.Snapshot) {
			t.Helper()
			commitRecords(t, s, w, snap, refRecords(t, cancelSeq, 2)...)
		}, margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED, cancelSeq + 1}, //nolint:misspell // the spelling of ADR 0087
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				other := w.WithReviewMarkers(podMarkers(podMarker))
				c := &casStore{slowStore: s}
				var won []byte
				c.before = func(int) {
					tc.winner(t, s, other, snap)
					won = storedManifest(t, s)
				}
				w.s = c
				if got, err := cancelMerge(t.Context(), w, snap, b); !errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) || got.Operation != nil {
					t.Fatalf("got %v, %v, want ErrConflict", got, err)
				}
				if c.n != 1 || !bytes.Equal(storedManifest(t, s), won) {
					t.Errorf("%d CAS requests, want one that changed nothing", c.n)
				}

				c.before = nil
				got := mustCancel(t, w, current(t, s), b)
				if got.Seq != tc.seq || got.Operation.GetOutcome() != tc.outcome {
					t.Errorf("on the newer manifest: %v, want outcome %v at seq %d", got, tc.outcome, tc.seq)
				}
			})
		})
	}
}

// A retry after a compaction finds the same index root, so it reads no node again.
func TestCancelMergeReusesReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := pendingMerge(nil)
		s, w, snap := sizedSnapshot(t, MaxManifestSize-cancelGrowth(t))
		gets := &countedGets{Getter: s, gets: map[string]int{}}
		w.guard.g = gets
		var newer manifest.Snapshot
		s.before = func(int) { newer = compaction(t, s) }

		reads := w.ReviewReads()
		cancel := func(snap manifest.Snapshot) (ReviewReceipt, map[string]int, error) {
			got, err := w.CancelMergeWithReads(t.Context(), forgeClient, cancelReqID, reviewRepo, snap, b, reads)
			nodes := gets.take()
			delete(nodes, manifest.Key(reviewRepo))
			return got, nodes, err
		}
		_, first, err := cancel(snap)
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("got %v, want ErrConflict", err)
		}
		if len(first) < 2 {
			t.Errorf("read %v, want the root and a leaf", first)
		}
		for key, n := range first {
			if n != 1 {
				t.Errorf("read %s %d times, want once", key, n)
			}
		}

		s.before = nil
		got, again, err := cancel(newer)
		if err != nil {
			t.Fatal(err)
		}
		if len(again) != 0 {
			t.Errorf("the retry read %v again under the same root", again)
		}
		checkCanceled(t, s, b, newer.Manifest.GetSeq()+1, got)
	})
}

// cancelGrowth returns how many bytes a cancellation adds to the manifest.
func cancelGrowth(t *testing.T) int {
	t.Helper()
	return growth(t, func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
		_, err := cancelMerge(ctx, w, snap, pendingMerge(nil))
		return manifest.Snapshot{}, err
	})
}

// checkCancelTooLarge checks that a cancellation on snap is refused for the size and
// sends nothing, not even a node or the entry.
func checkCancelTooLarge(t *testing.T, s *casStore, w *Writer, snap manifest.Snapshot) {
	t.Helper()
	s.puts = map[string]int{}
	before, entries := storedManifest(t, s), len(snap.Manifest.GetEntries())
	got, err := cancelMerge(t.Context(), w, snap, pendingMerge(nil))
	if err != ErrManifestTooLarge || got.Operation != nil { //nolint:errorlint // It is returned unwrapped.
		t.Errorf("got %v, %v, want ErrManifestTooLarge", got, err)
	}
	if len(s.puts) != 0 || !bytes.Equal(storedManifest(t, s), before) || len(snap.Manifest.GetEntries()) != entries {
		t.Errorf("sent %v, want nothing and an unchanged manifest", s.puts)
	}
}

// A cancellation may write a manifest of exactly the cap and none of a byte more. At
// the cap, a recorded one still gets its receipt, and the checks of the request still
// come first.
func TestCancelMergeManifestSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - cancelGrowth(t)
		b := pendingMerge(nil)
		s, w, snap := sizedSnapshot(t, fits)
		got := mustCancel(t, w, snap, b)
		if n := len(storedManifest(t, s)); n != MaxManifestSize || s.n != 1 {
			t.Errorf("stored %d bytes with %d CAS requests, want %d with one", n, s.n, MaxManifestSize)
		}
		full := current(t, s)
		s.puts = map[string]int{}
		if again := mustCancel(t, w, full, b); again.Seq != got.Seq || !proto.Equal(again.Operation, got.Operation) {
			t.Errorf("replay = %v, want the receipt %v", again, got)
		}
		wrong := pendingMerge(func(b *margitv1.MergeBinding) { b.OperationId = laterID })
		wrong.RequestDigest[0]++
		for name, tc := range map[string]struct {
			b    *margitv1.MergeBinding
			want error
		}{
			"other request": {pendingMerge(func(b *margitv1.MergeBinding) { b.VersionId = laterVersionID }), ErrOperationReused},
			"other marker":  {pendingMerge(func(b *margitv1.MergeBinding) { b.Marker = otherMarker }), ErrReviewUnavailable},
			"wrong digest":  {wrong, reviewindex.ErrBinding},
		} {
			if _, err := cancelMerge(t.Context(), w, full, tc.b); !errors.Is(err, tc.want) {
				t.Errorf("%s: %v, want %v", name, err, tc.want)
			}
		}
		if len(s.puts) != 0 {
			t.Errorf("sent %v at the cap, want nothing", s.puts)
		}

		for _, size := range []int{fits + 1, MaxManifestSize, MaxManifestSize + 1000} {
			s, w, snap := sizedSnapshot(t, size)
			checkCancelTooLarge(t, s, w, snap)

			// It stays refused, and commits once there is room.
			checkCancelTooLarge(t, s, w, snap)
			got := mustCancel(t, w, compaction(t, s), b)
			checkCanceled(t, s, b, snap.Manifest.GetSeq()+1, got)
		}
	})
}

// Each call measures the manifest that it replaces, not the one of an earlier call.
func TestCancelMergeManifestSizeAfterConflict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - cancelGrowth(t)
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
				_, err := cancelMerge(t.Context(), w, snap, pendingMerge(nil))
				if !errors.Is(err, ErrConflict) || errors.Is(err, ErrManifestTooLarge) {
					t.Fatalf("%s, reply lost %t: %v, want ErrConflict", name, lost, err)
				}
				if tc.full {
					checkCancelTooLarge(t, s, w, newer)
					continue
				}
				got := mustCancel(t, w, newer, pendingMerge(nil))
				checkCanceled(t, s, pendingMerge(nil), newer.Manifest.GetSeq()+1, got)
			}
		}
	})
}

// A commit that reaches the cap and loses its reply is found, at once or by a retry,
// and is never refused for the size.
func TestCancelMergeLostReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - cancelGrowth(t)
		b := pendingMerge(nil)
		for _, down := range []bool{false, true} {
			s, w, snap := sizedSnapshot(t, fits)
			gets := &downGets{Getter: s}
			w.guard.g = gets
			s.before = func(int) { gets.down = down }
			s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: 1, Fault: fake.DropResponse()})
			got, err := cancelMerge(t.Context(), w, snap, b)
			gets.down = false
			if down {
				if !errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrManifestTooLarge) || got.Operation != nil || s.n != 1 {
					t.Fatalf("got %v, %v after %d CAS requests, want ErrUnknownOutcome after one", got, err, s.n)
				}
				s.puts = map[string]int{}
				got, err = cancelMerge(t.Context(), w, current(t, s), b)
				if len(s.puts) != 0 {
					t.Errorf("the retry sent %v, want nothing", s.puts)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			checkCanceled(t, s, b, snap.Manifest.GetSeq()+1, got)
		}
	})
}

// While the outcome is unknown, the writer reports only that, also when another write
// filled the manifest. A CAS that is still on its way can't land after a newer write.
func TestCancelMergeUnknownOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - cancelGrowth(t)

		s, w, snap := sizedSnapshot(t, fits)
		gets := &downGets{Getter: s}
		w.guard.g = gets
		var newer manifest.Snapshot
		s.before = func(int) {
			newer, gets.down = fill(t, s), true
		}
		if _, err := cancelMerge(t.Context(), w, snap, pendingMerge(nil)); !errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrManifestTooLarge) || errors.Is(err, ErrConflict) {
			t.Fatalf("read-back failed: %v, want only ErrUnknownOutcome", err)
		}
		if s.n != 1 {
			t.Errorf("sent %d CAS requests, want one", s.n)
		}
		gets.down, s.before = false, nil
		checkCancelTooLarge(t, s, w, newer)

		s, w, snap = sizedSnapshot(t, fits)
		s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: casResends + 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		if _, err := cancelMerge(t.Context(), w, snap, pendingMerge(nil)); !errors.Is(err, ErrUnknownOutcome) || s.n != casResends+1 {
			t.Fatalf("%v after %d CAS requests, want ErrUnknownOutcome after %d", err, s.n, casResends+1)
		}
		held, cond := s.body, s.cond
		mustCancel(t, w, current(t, s), pendingMerge(nil))
		if _, err := s.Store.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(held), int64(len(held)), cond); !errors.Is(err, objectstore.ErrPreconditionFailed) {
			t.Errorf("the held CAS = %v, want ErrPreconditionFailed", err)
		}
	})
}
