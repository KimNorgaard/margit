package wal

import (
	"bytes"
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
)

const otherClient = "client-80"

// checkReceipts gets and lists the receipts of client on snap as w, and expects those in
// want, which are in the order of their operation IDs.
func checkReceipts(t *testing.T, w *Writer, snap manifest.Snapshot, client string, want ...ReviewReceipt) {
	t.Helper()
	same := func(got, want ReviewReceipt) bool {
		return got.Seq == want.Seq && proto.Equal(got.Operation, want.Operation)
	}
	after := ""
	for i, r := range want {
		id := r.Operation.GetMerge().GetOperationId()
		got, found, err := w.ReviewReads().MergeReceipt(t.Context(), reviewRepo, snap.Manifest, client, id)
		if err != nil || !found || !same(got, r) {
			t.Errorf("get %s: %v, %t, %v, want %v", id, got, found, err, r)
		}
		page, more, err := w.ReviewReads().MergeReceipts(t.Context(), reviewRepo, snap.Manifest, client, after, 1)
		if err != nil || len(page) != 1 || !same(page[0], r) || more != (i < len(want)-1) {
			t.Errorf("page behind %q: %v, %t, %v, want %v", after, page, more, err, r)
		}
		after = id
	}
	all, more, err := w.ReviewReads().MergeReceipts(t.Context(), reviewRepo, snap.Manifest, client, "", MaxMergeReceipts)
	if err != nil || len(all) != len(want) || more {
		t.Fatalf("list: %v, %t, %v, want %v", all, more, err, want)
	}
	for i := range want {
		if !same(all[i], want[i]) {
			t.Errorf("list: receipt %d is %v, want %v", i, all[i], want[i])
		}
	}
}

// A client gets its own receipts, of cancellations too, and nobody else's. After a
// restore it gets those that the restored index holds, with the marker they committed
// under, before and after the first commit.
func TestMergeReceipts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := decisionSnapshot(t)
		merged := readyMerge(func(b *margitv1.MergeBinding) { b.OperationId = laterID })
		canceled := mustCancel(t, w, snap, readyMerge(nil))
		foreign := mustCancel(t, w, current(t, s), readyMerge(func(b *margitv1.MergeBinding) { b.ForgeClientId = otherClient }))
		mustDecide(t, w, reviewer, current(t, s), withdrawWith(withdrawal(withdrawID)))
		committed := mustMerge(t, w, current(t, s), merged)
		backup := storedManifest(t, s)
		lost := mustCancel(t, w, current(t, s), readyMerge(func(b *margitv1.MergeBinding) { b.OperationId = approveID }))
		if canceled.Operation.GetOutcome() != margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED || //nolint:misspell // the spelling of ADR 0087
			committed.Operation.GetOutcome() != margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED {
			t.Fatalf("got %v and %v, want a cancellation and a merge", canceled, committed)
		}

		s.puts = map[string]int{}
		checkReceipts(t, w, current(t, s), forgeClient, canceled, lost, committed)
		checkReceipts(t, w, current(t, s), otherClient, foreign)
		checkReceipts(t, w, current(t, s), "client-")
		if _, found, err := w.ReviewReads().MergeReceipt(t.Context(), reviewRepo, current(t, s).Manifest, otherClient, laterID); found || err != nil {
			t.Errorf("another client's receipt: %t, %v, want none", found, err)
		}
		if len(s.puts) != 0 {
			t.Errorf("sent %v, want nothing", s.puts)
		}

		if _, err := s.Store.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(backup), int64(len(backup)), objectstore.IfMatch(current(t, s).Version)); err != nil {
			t.Fatal(err)
		}

		// Every pod starts again with a new marker.
		pod := NewWriter(s, NewGuard(s, w.guard.v), w.signer, w.now).WithReviewMarkers(podMarkers(restoredMarker))
		restored := current(t, s)
		checkReceipts(t, pod, restored, forgeClient, canceled, committed)

		if _, err := pod.SetDefaultBranch(t.Context(), Actor{Subject: "operator"}, reviewRepo, restored, refName(1)); err != nil {
			t.Fatal(err)
		}
		gap := current(t, s)
		if r := gap.Manifest.GetReview(); r.GetThroughSeq() != gap.Manifest.GetSeq()-1 || r.GetMarker() != podMarker {
			t.Fatalf("review state = %v at seq %d, want a gap under the old marker", r, gap.Manifest.GetSeq())
		}
		checkReceipts(t, pod, gap, forgeClient, canceled, committed)
		checkReceipts(t, pod, gap, otherClient, foreign)

		// The receipt doesn't let the merge through again.
		if got, err := commitMerge(t.Context(), pod, gap, merged); !errors.Is(err, ErrReviewUnavailable) || got.Operation != nil {
			t.Errorf("sent again: %v, %v, want ErrReviewUnavailable", got, err)
		}
	})
}

// An index that can't answer never looks like one without the receipt.
func TestMergeReceiptsRefused(t *testing.T) {
	type call struct {
		repo, client, id, after string
		limit                   int
		m                       *margitv1.Manifest
	}
	for name, tc := range map[string]struct {
		edit func(c *call)
		want error

		// The call that takes the edited value, if it isn't both.
		only string
	}{
		"not enabled":        {edit: func(c *call) { c.m.Review = nil }, want: ErrReviewUnavailable},
		"invalid state":      {edit: func(c *call) { c.m.Review.ThroughSeq = c.m.GetSeq() + 1 }, want: ErrReviewState},
		"other repository":   {edit: func(c *call) { c.repo = "01ARYZ6S41TSV4RRFFQ69G5FZZ" }, want: ErrReviewState},
		"invalid client":     {edit: func(c *call) { c.client = "Client" }, want: reviewindex.ErrKey},
		"invalid operation":  {edit: func(c *call) { c.id = "secret" }, want: reviewindex.ErrKey, only: "get"},
		"invalid after":      {edit: func(c *call) { c.after = "secret" }, want: reviewindex.ErrKey, only: "list"},
		"no limit":           {edit: func(c *call) { c.limit = 0 }, only: "list"},
		"limit over the cap": {edit: func(c *call) { c.limit = MaxMergeReceipts + 1 }, only: "list"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				mustCancel(t, w, snap, pendingMerge(nil))
				gets := &countedGets{Getter: s, gets: map[string]int{}}
				w.guard.g = gets
				c := call{repo: reviewRepo, client: forgeClient, id: mergeID, limit: 1, m: current(t, s).Manifest}
				tc.edit(&c)
				check := func(op string, empty bool, err error) {
					t.Helper()
					if !empty || err == nil || tc.want != nil && !errors.Is(err, tc.want) {
						t.Errorf("%s: empty = %t, %v, want only the error %v", op, empty, err, tc.want)
					}
					if err != nil && strings.Contains(err.Error(), "secret") {
						t.Errorf("%s: the error %q repeats the request", op, err)
					}
				}
				if tc.only != "list" {
					got, found, err := w.ReviewReads().MergeReceipt(t.Context(), c.repo, c.m, c.client, c.id)
					check("get", got.Operation == nil && !found, err)
				}
				if tc.only != "get" {
					page, more, err := w.ReviewReads().MergeReceipts(t.Context(), c.repo, c.m, c.client, c.after, c.limit)
					check("list", page == nil && !more, err)
				}
				if read := gets.take(); len(read) != 0 {
					t.Errorf("read %v, want nothing", read)
				}
			})
		})
	}
}

// A damaged receipt or node isn't a missing receipt, and the error holds nothing of the
// receipt.
func TestMergeReceiptsDamaged(t *testing.T) {
	for name, tc := range map[string]struct {
		fault fake.Fault
		value string
		want  error
	}{
		"receipt":      {value: "garbage", want: reviewindex.ErrRecord},
		"node":         {fault: fake.Corrupt(), want: reviewindex.ErrNode},
		"missing node": {fault: fake.Fail(objectstore.ErrNotFound), want: objectstore.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				mustCancel(t, w, snap, pendingMerge(nil))
				if tc.value != "" {
					key, err := reviewindex.ForgeOperationKey(forgeClient, laterID)
					if err != nil {
						t.Fatal(err)
					}
					snap := current(t, s)
					commitRecords(t, s, w, snap, reviewindex.Record{Key: key, Seq: snap.Manifest.GetSeq() + 1, UncheckedValue: []byte(tc.value)})
				}
				m := current(t, s).Manifest
				if tc.value == "" {
					s.Add(fake.Rule{Op: fake.OpGet, Key: m.GetReview().GetRoot().GetKey(), Fault: tc.fault})
				}

				got, found, err := w.ReviewReads().MergeReceipt(t.Context(), reviewRepo, m, forgeClient, laterID)
				if got.Operation != nil || found || !errors.Is(err, tc.want) {
					t.Errorf("get: %v, %t, %v, want only the error %v", got, found, err, tc.want)
				}
				page, more, err := w.ReviewReads().MergeReceipts(t.Context(), reviewRepo, m, forgeClient, "", 2)
				if page != nil || more || !errors.Is(err, tc.want) {
					t.Errorf("list: %v, %t, %v, want only the error %v", page, more, err, tc.want)
				}
				for _, v := range []string{"client-", mergeID, laterID, bob, "oidc-", "refs/"} {
					if err != nil && strings.Contains(err.Error(), v) {
						t.Errorf("the error %q holds %q", err, v)
					}
				}
			})
		})
	}
}

// Get and list read an index by the version of its manifest, so automatic versions
// beside a receipt hide it only where they can't be.
func TestMergeReceiptsManifestVersion(t *testing.T) {
	e := &margitv1.Entry{RepoId: reviewRepo, Seq: 6, Body: &margitv1.Entry_CancelMerge{CancelMerge: &margitv1.CancelMerge{Merge: pendingMerge(nil)}}}
	receipt, err := decisionRecords(e, "repos/"+reviewRepo+"/wal/00000000000000000006-"+laterID)
	if err != nil {
		t.Fatal(err)
	}
	automatic := automaticRecord(t)

	for name, tc := range map[string]struct {
		version uint32
		records []reviewindex.Record
		want    error
	}{
		"version 3":            {version: 3, records: receipt},
		"version 4":            {version: 4, records: receipt},
		"version 5":            {version: 5, records: receipt},
		"version 5, automatic": {version: 5, records: append(receipt[:1:1], automatic)},
		"version 3, automatic": {version: 3, records: append(receipt[:1:1], automatic), want: reviewindex.ErrNode},
		"version 4, automatic": {version: 4, records: append(receipt[:1:1], automatic), want: reviewindex.ErrNode},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(time.Now)
			m := putLeaf(t, s, tc.version, tc.records...)
			reads := func() *ReviewReads { return &ReviewReads{reviewReads{g: s, maxOverflow: maxRegisterOverflow}} }
			got, found, err := reads().MergeReceipt(t.Context(), reviewRepo, m, forgeClient, mergeID)
			page, more, perr := reads().MergeReceipts(t.Context(), reviewRepo, m, forgeClient, "", 1)
			if tc.want != nil {
				if found || !errors.Is(err, tc.want) || page != nil || more || !errors.Is(perr, tc.want) {
					t.Errorf("get: %t, %v, list: %v, %t, %v, want only the error %v", found, err, page, more, perr, tc.want)
				}
				return
			}
			if err != nil || !found || got.Seq != 6 {
				t.Errorf("get: %v, %t, %v, want the receipt", got, found, err)
			}
			if perr != nil || more || len(page) != 1 || page[0].Seq != 6 || !proto.Equal(page[0].Operation, got.Operation) {
				t.Errorf("list: %v, %t, %v, want only the receipt", page, more, perr)
			}
		})
	}
}
