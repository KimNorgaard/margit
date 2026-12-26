package wal

import (
	"bytes"
	"errors"
	"testing"
	"testing/synctest"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// approvalGrowth returns how many bytes an approval adds to the manifest.
func approvalGrowth(t *testing.T) int {
	t.Helper()
	return growth(t, cappedCommits()["approval"])
}

// The marker, the index, the receipt and the approval rules all come before the size.
func TestApproveManifestSizeLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := sizedSnapshot(t, MaxManifestSize-approvalGrowth(t))
		approved := mustDecide(t, w, reviewer, snap, approveWith(sizedApproval(approveID, 0)))
		full := current(t, s)
		if n := len(storedManifest(t, s)); n != MaxManifestSize {
			t.Fatalf("stored %d bytes, want %d", n, MaxManifestSize)
		}
		gap := full
		gap.Manifest = proto.CloneOf(full.Manifest)
		gap.Manifest.Review.ThroughSeq--

		other := sizedApproval(approveID, 0)
		other.MergeBase = newOID
		s.puts = map[string]int{}
		for name, tc := range map[string]struct {
			gap     bool
			marker  string
			request *margitv1.Approve
			want    error
		}{
			"receipt":              {marker: podMarker, request: sizedApproval(approveID, 0)},
			"receipt across a gap": {gap: true, marker: podMarker, request: sizedApproval(approveID, 0), want: ErrReviewUnavailable},
			"new across a gap":     {gap: true, marker: podMarker, request: sizedApproval(laterID, 0), want: ErrReviewUnavailable},
			"other marker":         {marker: otherMarker, request: sizedApproval(approveID, 0), want: ErrReviewUnavailable},
			"other request":        {marker: podMarker, request: other, want: ErrOperationReused},
			"withdrawal unseen":    {marker: podMarker, request: sizedApproval(laterID, 3), want: reviewindex.ErrApprovalRefused},
		} {
			on := full
			if tc.gap {
				on = gap
			}
			got, err := approveWith(tc.request)(t.Context(), w, reviewer, on, tc.marker)
			if !errors.Is(err, tc.want) {
				t.Errorf("%s: %v, want %v", name, err, tc.want)
			}
			if tc.want == nil && (got.Seq != approved.Seq || !proto.Equal(got.Operation, approved.Operation)) {
				t.Errorf("%s: %v, want the first receipt %v", name, got, approved)
			}
		}
		if len(s.puts) != 0 {
			t.Errorf("sent %v, want nothing", s.puts)
		}
	})
}

// Two sends of one approval overlap. One still has the full manifest when the other
// commits on the compacted one, so its refusal says nothing about the other. A retry
// gets the receipt, and the approval is in the WAL once.
func TestApproveManifestSizeOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, full := sizedSnapshot(t, MaxManifestSize)
		decide := approveWith(sizedApproval(approveID, 0))
		committed := mustDecide(t, newPod(t, s), reviewer, compaction(t, s), decide)

		s.n, s.stored = 0, nil
		before := storedManifest(t, s)
		_, err := decide(t.Context(), w, reviewer, full, podMarker)
		checkTooLarge(t, s, before, err)

		after := current(t, s)
		again := mustDecide(t, w, reviewer, after, decide)
		if again.Seq != committed.Seq || !proto.Equal(again.Operation, committed.Operation) {
			t.Errorf("retry = %v, want the receipt %v", again, committed)
		}
		checkReceipt(t, s, after, bob, approveID, again)
		if got := len(after.Manifest.GetEntries()) - len(full.Manifest.GetEntries()); got != 1 {
			t.Errorf("%d new entries, want one", got)
		}
	})
}

// At the cap, a withdrawal still commits. After it, a replay of the approval returns
// its receipt and changes nothing, and a delayed approval that never committed is
// refused for the withdrawal and not for the size.
func TestApproveManifestSizeAfterWithdrawal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := sizedSnapshot(t, MaxManifestSize-approvalGrowth(t))
		approved := mustDecide(t, w, reviewer, snap, approveWith(sizedApproval(approveID, 0)))

		// This approval is refused for the size, and sent again later.
		full := current(t, s)
		s.n, s.stored = 0, nil
		before := storedManifest(t, s)
		delayed := approveWith(sizedApproval(laterID, 0))
		_, err := delayed(t.Context(), w, reviewer, full, podMarker)
		checkTooLarge(t, s, before, err)

		r := withdrawal(withdrawID)
		r.PullRequestId = otherPullRequestID
		withdrawn := mustDecide(t, w, reviewer, full, withdrawWith(r))
		after := current(t, s)
		before = storedManifest(t, s)
		if len(before) <= MaxManifestSize {
			t.Errorf("stored %d bytes, want more than the cap", len(before))
		}

		s.n, s.puts = 0, map[string]int{}
		again := mustDecide(t, w, reviewer, after, approveWith(sizedApproval(approveID, 0)))
		if again.Seq != approved.Seq || !proto.Equal(again.Operation, approved.Operation) {
			t.Errorf("replay = %v, want the first receipt %v", again, approved)
		}
		if _, err := delayed(t.Context(), w, reviewer, after, podMarker); !errors.Is(err, reviewindex.ErrApprovalRefused) {
			t.Errorf("delayed approval = %v, want ErrApprovalRefused", err)
		}
		if len(s.puts) != 0 || !bytes.Equal(storedManifest(t, s), before) {
			t.Errorf("sent %v, want nothing and an unchanged manifest", s.puts)
		}

		// One that names the withdrawal passes the rules, so the size refuses it.
		s.stored = nil
		_, err = approveWith(sizedApproval(laterID, withdrawn.Seq))(t.Context(), w, reviewer, after, podMarker)
		checkTooLarge(t, s, before, err)

		// It commits once there is room, also after the refusals. The delayed one that
		// names no withdrawal stays refused.
		compacted := compaction(t, s)
		if _, err := delayed(t.Context(), w, reviewer, compacted, podMarker); !errors.Is(err, reviewindex.ErrApprovalRefused) {
			t.Errorf("delayed approval after compaction = %v, want ErrApprovalRefused", err)
		}
		got := mustDecide(t, w, reviewer, compacted, approveWith(sizedApproval(laterID, withdrawn.Seq)))
		checkReceipt(t, s, current(t, s), bob, laterID, got)
	})
}
