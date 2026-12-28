package wal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
)

const (
	carol = "01ARYZ6S41TSV4RRFFQ69G5FC3"

	bobSubject   = "oidc-0123456789abcdef0123456789abcdef:bob"
	carolSubject = "oidc-0123456789abcdef0123456789abcdef:carol"

	approveID      = "01ARYZ6S41TSV4RRFFQ69G5FX1"
	withdrawID     = "01ARYZ6S41TSV4RRFFQ69G5FX2"
	laterID        = "01ARYZ6S41TSV4RRFFQ69G5FX3"
	tokenID        = "01JF0000000000000000000001"
	renewedTokenID = "01JG0000000000000000000002"

	// decisionSeq is the first seq after decisionSnapshot.
	decisionSeq = 5
)

var (
	reviewer = Actor{Subject: bobSubject, AccountID: bob, TokenID: tokenID, RequestID: "request"}
	admin    = Actor{Subject: carolSubject, AccountID: carol, TokenID: tokenID}

	// proposed are the commits of the version that decisionSnapshot registers.
	proposed = []string{newOID}
)

// decisionSnapshot is indexedSnapshot at seq 4, with a version that alice registered
// and bob may approve. Its source branch is at the commit that carol introduced.
func decisionSnapshot(t *testing.T) (*slowStore, *Writer, manifest.Snapshot) {
	t.Helper()
	s, w, snap := indexedSnapshot(t)
	setRef(t, snap.Manifest, 1, newOID)
	snap = commitRecords(t, s, w, snap, introducer(t, 3, newOID, carol))
	r := registration()
	r.FirstVersion.SourceOid = newOID
	snap, err := w.RegisterPullRequest(t.Context(), Actor{Subject: registerer, AccountID: alice}, reviewRepo, snap, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.puts, s.stored = map[string]int{}, nil
	return s, w, snap
}

// setRef moves one of the refs of indexedSnapshot in m.
func setRef(t *testing.T, m *margitv1.Manifest, n int, oid string) {
	t.Helper()
	for _, r := range m.GetRefs() {
		if bytes.Equal(r.GetName(), refName(n)) {
			r.Oid = oid
			return
		}
	}
	t.Fatalf("no ref %s", refName(n))
}

func approval(id string, withdrawalSeq uint64) *margitv1.Approve {
	return &margitv1.Approve{
		OperationId: id, PullRequestId: pullRequestID, VersionId: firstVersionID,
		SourceRef: refName(1), TargetRef: refName(2), SourceOid: newOID, TargetOid: oldOID, MergeBase: oldOID,
		LatestWithdrawalSeq: withdrawalSeq,
	}
}

func withdrawal(id string) *margitv1.Withdraw {
	return &margitv1.Withdraw{OperationId: id, PullRequestId: pullRequestID, VersionId: firstVersionID, ReviewerAccountId: bob}
}

type decideFunc func(ctx context.Context, w *Writer, a Actor, snap manifest.Snapshot, marker string) (ReviewReceipt, error)

func approveWith(r *margitv1.Approve) decideFunc {
	return func(ctx context.Context, w *Writer, a Actor, snap manifest.Snapshot, marker string) (ReviewReceipt, error) {
		return w.Approve(ctx, a, reviewRepo, snap, marker, r, proposed)
	}
}

func withdrawWith(r *margitv1.Withdraw) decideFunc {
	return func(ctx context.Context, w *Writer, a Actor, snap manifest.Snapshot, marker string) (ReviewReceipt, error) {
		return w.Withdraw(ctx, a, reviewRepo, snap, marker, r)
	}
}

// decisions returns a new approval and a new withdrawal.
func decisions() map[string]decideFunc {
	return map[string]decideFunc{"approve": approveWith(approval(approveID, 0)), "withdraw": withdrawWith(withdrawal(withdrawID))}
}

// current returns the stored snapshot, which a pod that starts now must accept.
func current(t *testing.T, s objectstore.Getter) manifest.Snapshot {
	t.Helper()
	snap, err := NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))).Read(t.Context(), reviewRepo)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func mustDecide(t *testing.T, w *Writer, a Actor, snap manifest.Snapshot, decide decideFunc) ReviewReceipt {
	t.Helper()
	got, err := decide(t.Context(), w, a, snap, podMarker)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// lookUp returns the record with key in the index of snap, and whether it has one.
func lookUp(t *testing.T, s objectstore.Getter, snap manifest.Snapshot, key []byte, err error) (reviewindex.Record, bool) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	rec, found, err := reviewindex.Lookup(t.Context(), s, reviewTree(reviewRepo, snap.Manifest), key)
	if err != nil {
		t.Fatal(err)
	}
	return rec, found
}

// checkReceipt checks that the index of snap holds got as the receipt of the
// account's operation, and that its entry is the one of its sequence. It returns the
// entry.
func checkReceipt(t *testing.T, s objectstore.Getter, snap manifest.Snapshot, account, id string, got ReviewReceipt) *margitv1.Entry { //nolint:revive // argument-limit: test helper.
	t.Helper()
	key, err := reviewindex.AccountOperationKey(account, id)
	return checkReceiptAt(t, s, snap, key, err, got)
}

// checkReceiptAt is checkReceipt for the receipt with key.
func checkReceiptAt(t *testing.T, s objectstore.Getter, snap manifest.Snapshot, key []byte, err error, got ReviewReceipt) *margitv1.Entry { //nolint:revive // argument-limit: test helper.
	t.Helper()
	rec, found := lookUp(t, s, snap, key, err)
	if !found || rec.Seq != got.Seq {
		t.Fatalf("receipt at seq %d, %t, want %d", rec.Seq, found, got.Seq)
	}
	op, err := reviewindex.DecodeOperation(reviewRepo, rec)
	if err != nil || !proto.Equal(op, got.Operation) {
		t.Fatalf("stored receipt = %v, %v, want %v", op, err, got.Operation)
	}
	for _, ref := range snap.Manifest.GetEntries() {
		if ref.GetKey() != op.GetEntryKey() {
			continue
		}
		_, e, err := Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), reviewRepo, ref)
		if err != nil || e.GetSeq() != got.Seq {
			t.Fatalf("entry at seq %d, %v, want %d", e.GetSeq(), err, got.Seq)
		}
		return e
	}
	t.Fatalf("the manifest doesn't name the entry %s", op.GetEntryKey())
	return nil
}

// An approval and a withdrawal each commit an entry, a record and a receipt in one
// CAS, all with the values of the authenticated actor.
func TestDecide(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := decisionSnapshot(t)
		request := approval(approveID, 0)
		request.RequestDigest = []byte("caller's")
		request.Approval = &margitv1.ReviewApproval{ReviewerSubject: carolSubject}
		sent := proto.CloneOf(request)
		first := mustDecide(t, w, reviewer, snap, approveWith(request))
		if !proto.Equal(request, sent) {
			t.Error("Approve changed the request")
		}

		approved := current(t, s)
		m := approved.Manifest
		if first.Seq != decisionSeq || m.GetSeq() != decisionSeq || m.GetReview().GetThroughSeq() != decisionSeq || len(m.GetRefs()) != len(snap.Manifest.GetRefs()) {
			t.Errorf("receipt at seq %d, manifest at %d and index at %d, want %d and the same refs", first.Seq, m.GetSeq(), m.GetReview().GetThroughSeq(), decisionSeq)
		}
		e := checkReceipt(t, s, approved, bob, approveID, first)
		if e.GetActorAccountId() != bob || e.GetActor() != bobSubject || e.GetRequestId() != "request" {
			t.Errorf("entry %v, want bob's", e)
		}
		wantDigest := reviewdigest.Approve(reviewdigest.Approval{
			OperationID: approveID, Marker: podMarker, RepoID: reviewRepo, PullRequestID: pullRequestID, VersionID: firstVersionID,
			AccountID: bob, Subject: bobSubject, SourceRef: refName(1), TargetRef: refName(2),
			SourceOID: newOID, TargetOID: oldOID, MergeBase: oldOID,
		})
		if !bytes.Equal(e.GetApprove().GetRequestDigest(), wantDigest) || !bytes.Equal(first.Operation.GetApprove().GetRequestDigest(), wantDigest) {
			t.Error("the entry or the receipt has another digest than the request")
		}
		approvalKey, err := reviewindex.ApprovalKey(pullRequestID, firstVersionID, bob)
		rec, found := lookUp(t, s, approved, approvalKey, err)
		if !found || rec.Seq != decisionSeq {
			t.Fatalf("approval at seq %d, %t, want %d", rec.Seq, found, decisionSeq)
		}
		a, err := reviewindex.DecodeApproval(rec)
		if err != nil || !proto.Equal(a, e.GetApprove().GetApproval()) || !proto.Equal(a, first.Operation.GetApprove().GetApproval()) {
			t.Errorf("approval = %v, %v, want that of the entry and the receipt", a, err)
		}
		if a.GetReviewerSubject() != bobSubject || a.GetTokenId() != tokenID || !a.GetCredentialIssuedAt().AsTime().Equal(ulid.Time(tokenID)) {
			t.Errorf("approval = %v, want bob's subject and token", a)
		}

		// An admin withdraws it. The approval's record stays.
		second := mustDecide(t, w, admin, approved, withdrawWith(withdrawal(withdrawID)))
		withdrawn := current(t, s)
		e = checkReceipt(t, s, withdrawn, carol, withdrawID, second)
		wantDigest = reviewdigest.Withdraw(reviewdigest.Withdrawal{
			OperationID: withdrawID, Marker: podMarker, RepoID: reviewRepo, PullRequestID: pullRequestID, VersionID: firstVersionID,
			AccountID: carol, Subject: carolSubject, ReviewerAccountID: bob,
		})
		if !bytes.Equal(e.GetWithdraw().GetRequestDigest(), wantDigest) || !bytes.Equal(second.Operation.GetWithdraw().GetRequestDigest(), wantDigest) {
			t.Error("the entry or the receipt has another digest than the request")
		}
		withdrawalKey, err := reviewindex.WithdrawalKey(pullRequestID, firstVersionID, bob)
		if rec, found = lookUp(t, s, withdrawn, withdrawalKey, err); !found || rec.Seq != second.Seq || second.Seq != decisionSeq+1 {
			t.Fatalf("withdrawal at seq %d, %t, want %d", rec.Seq, found, decisionSeq+1)
		}
		if got, err := reviewindex.DecodeWithdrawal(rec); err != nil || got.GetWithdrawerAccountId() != carol || got.GetWithdrawerSubject() != carolSubject {
			t.Errorf("withdrawal = %v, %v, want carol's", got, err)
		}
		if rec, found = lookUp(t, s, withdrawn, approvalKey, nil); !found || rec.Seq != decisionSeq {
			t.Errorf("approval at seq %d, %t, want it unchanged", rec.Seq, found)
		}

		// A new approval must name the withdrawal, and replaces the record.
		if _, err := approveWith(approval(laterID, 0))(t.Context(), w, reviewer, withdrawn, podMarker); !errors.Is(err, reviewindex.ErrApprovalRefused) {
			t.Errorf("approval that names no withdrawal: %v, want ErrApprovalRefused", err)
		}
		third := mustDecide(t, w, reviewer, withdrawn, approveWith(approval(laterID, second.Seq)))
		if rec, _ = lookUp(t, s, current(t, s), approvalKey, nil); rec.Seq != third.Seq || third.Seq != second.Seq+1 {
			t.Errorf("approval at seq %d, want %d", rec.Seq, second.Seq+1)
		}
	})
}

// A retry gets its receipt and writes nothing, whatever happened since. Another
// request under the same ID is refused.
func TestDecideReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := decisionSnapshot(t)
		approved := mustDecide(t, w, reviewer, snap, approveWith(approval(approveID, 0)))
		withdrawn := mustDecide(t, w, reviewer, current(t, s), withdrawWith(withdrawal(withdrawID)))

		// The source moves, so the version is stale.
		later := commitRecords(t, s, w, current(t, s), refRecords(t, withdrawn.Seq+1, 1)...)
		s.puts = map[string]int{}

		renewed := reviewer
		renewed.TokenID, renewed.RequestID = renewedTokenID, "retry"
		for name, tc := range map[string]struct {
			decide decideFunc
			want   ReviewReceipt
		}{
			"approve":  {approveWith(approval(approveID, 0)), approved},
			"withdraw": {withdrawWith(withdrawal(withdrawID)), withdrawn},
		} {
			got := mustDecide(t, w, renewed, later, tc.decide)
			if got.Seq != tc.want.Seq || !proto.Equal(got.Operation, tc.want.Operation) {
				t.Errorf("%s: %v, want the first receipt %v", name, got, tc.want)
			}
		}

		edited := func(edit func(r *margitv1.Approve)) decideFunc {
			r := approval(approveID, 0)
			edit(r)
			return approveWith(r)
		}
		otherLogin := reviewer
		otherLogin.Subject += "2"
		for name, tc := range map[string]struct {
			actor  Actor
			decide decideFunc
		}{
			"pull request":       {reviewer, edited(func(r *margitv1.Approve) { r.PullRequestId = otherPullRequestID })},
			"version":            {reviewer, edited(func(r *margitv1.Approve) { r.VersionId = laterVersionID })},
			"source ref":         {reviewer, edited(func(r *margitv1.Approve) { r.SourceRef = refName(3) })},
			"target ref":         {reviewer, edited(func(r *margitv1.Approve) { r.TargetRef = refName(3) })},
			"source":             {reviewer, edited(func(r *margitv1.Approve) { r.SourceOid = oldOID })},
			"target":             {reviewer, edited(func(r *margitv1.Approve) { r.TargetOid = newOID })},
			"merge base":         {reviewer, edited(func(r *margitv1.Approve) { r.MergeBase = newOID })},
			"withdrawal":         {reviewer, edited(func(r *margitv1.Approve) { r.LatestWithdrawalSeq = withdrawn.Seq })},
			"login":              {otherLogin, approveWith(approval(approveID, 0))},
			"withdraw's login":   {otherLogin, withdrawWith(withdrawal(withdrawID))},
			"withdraw's version": {reviewer, withdrawWith(&margitv1.Withdraw{OperationId: withdrawID, PullRequestId: pullRequestID, VersionId: laterVersionID, ReviewerAccountId: bob})},
			"withdrawn reviewer": {reviewer, withdrawWith(&margitv1.Withdraw{OperationId: withdrawID, PullRequestId: pullRequestID, VersionId: firstVersionID, ReviewerAccountId: carol})},
			"withdraw after":     {reviewer, withdrawWith(withdrawal(approveID))},
			"approve after":      {reviewer, approveWith(approval(withdrawID, 0))},
		} {
			if got, err := tc.decide(t.Context(), w, tc.actor, later, podMarker); !errors.Is(err, ErrOperationReused) || got.Operation != nil {
				t.Errorf("%s: %v, %v, want ErrOperationReused", name, got, err)
			}
		}

		// The checks of the marker and the index come before the receipt.
		for name, tc := range map[string]struct{ pod, request string }{
			"restored pod":  {restoredMarker, podMarker},
			"other request": {podMarker, otherMarker},
		} {
			for kind, decide := range decisions() {
				if _, err := decide(t.Context(), w.WithReviewMarkers(podMarkers(tc.pod)), reviewer, later, tc.request); !errors.Is(err, ErrReviewUnavailable) {
					t.Errorf("%s, %s: %v, want ErrReviewUnavailable", name, kind, err)
				}
			}
		}
		if len(s.puts) != 0 {
			t.Errorf("sent %v, want nothing", s.puts)
		}

		// The ID belongs to the account, so it is free for another one.
		if got := mustDecide(t, w, admin, later, withdrawWith(withdrawal(withdrawID))); got.Seq != later.Manifest.GetSeq()+1 {
			t.Errorf("carol's withdrawal at seq %d, want a new commit", got.Seq)
		}
	})
}

// A withdrawal that has a receipt gets it even if its registration is damaged by now,
// and a new one is refused.
func TestWithdrawReplayDamagedRegistration(t *testing.T) {
	for name, missing := range map[string]string{"no pull request": "pull request", "no first version": "version"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := decisionSnapshot(t)
				withdrawn := mustDecide(t, w, reviewer, snap, withdrawWith(withdrawal(withdrawID)))
				snap = current(t, s)

				// No commit removes a record, so this builds an index without it.
				var kept []reviewindex.Record
				keep := func(record string, key []byte, err error) {
					t.Helper()
					rec, found := lookUp(t, s, snap, key, err)
					if !found {
						t.Fatalf("no %s", record)
					}
					if record != missing {
						kept = append(kept, rec)
					}
				}
				key, err := reviewindex.PullRequestKey(pullRequestID)
				keep("pull request", key, err)
				key, err = reviewindex.VersionKey(pullRequestID, firstVersionID)
				keep("version", key, err)
				key, err = reviewindex.AccountOperationKey(bob, withdrawID)
				keep("receipt", key, err)
				snap.Manifest.Review.Root = putLeaf(t, s.Store, snap.Manifest.GetSchemaVersion(), kept...).GetReview().GetRoot()
				s.puts = map[string]int{}

				got := mustDecide(t, w, reviewer, snap, withdrawWith(withdrawal(withdrawID)))
				if got.Seq != withdrawn.Seq || !proto.Equal(got.Operation, withdrawn.Operation) {
					t.Errorf("retry: %v, want the first receipt %v", got, withdrawn)
				}
				if got, err := withdrawWith(withdrawal(laterID))(t.Context(), w, reviewer, snap, podMarker); !errors.Is(err, reviewindex.ErrRecord) || got.Operation != nil {
					t.Errorf("new withdrawal: %v, %v, want ErrRecord", got, err)
				}
				if len(s.puts) != 0 {
					t.Errorf("sent %v, want nothing", s.puts)
				}
			})
		})
	}
}

// A refusal sends nothing and is definite.
func TestDecideRefusedBeforeUpload(t *testing.T) {
	type refusal struct {
		pod, request string
		actor        Actor
		edit         func(t *testing.T, s *slowStore, w *Writer, snap *manifest.Snapshot)
		approve      *margitv1.Approve
		withdraw     *margitv1.Withdraw
		want         error
		only         string
	}
	later := &margitv1.Withdraw{OperationId: withdrawID, PullRequestId: pullRequestID, VersionId: laterVersionID, ReviewerAccountId: bob}
	garbage := func(key []byte, err error) func(*testing.T, *slowStore, *Writer, *manifest.Snapshot) {
		return func(t *testing.T, s *slowStore, w *Writer, snap *manifest.Snapshot) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			*snap = commitRecords(t, s, w, *snap, reviewindex.Record{Key: key, Seq: decisionSeq, UncheckedValue: []byte("garbage")})
			s.puts = map[string]int{}
		}
	}
	for name, tc := range map[string]refusal{
		"not enabled": {edit: func(_ *testing.T, _ *slowStore, _ *Writer, snap *manifest.Snapshot) { snap.Manifest.Review = nil }, want: ErrReviewUnavailable},
		"gap": {edit: func(_ *testing.T, _ *slowStore, _ *Writer, snap *manifest.Snapshot) {
			snap.Manifest.Review.ThroughSeq--
		}, want: ErrReviewUnavailable},
		"restored marker":      {pod: restoredMarker, want: ErrReviewUnavailable},
		"other request marker": {request: otherMarker, want: ErrReviewUnavailable},
		"no version": {edit: func(_ *testing.T, _ *slowStore, _ *Writer, snap *manifest.Snapshot) {
			snap.Version = ""
		}, want: objectstore.ErrInvalidCondition},
		"damaged index": {edit: func(_ *testing.T, _ *slowStore, _ *Writer, snap *manifest.Snapshot) {
			snap.Manifest.Review.Root.Sha384 = make([]byte, 48)
		}, want: reviewindex.ErrNode},
		"missing node": {edit: func(_ *testing.T, s *slowStore, _ *Writer, _ *manifest.Snapshot) {
			s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/review/*", Fault: fake.Fail(objectstore.ErrNotFound)})
		}, want: objectstore.ErrNotFound},
		"no account":        {actor: Actor{Subject: bobSubject, TokenID: tokenID}, want: reviewindex.ErrKey},
		"service account":   {actor: Actor{Subject: "serviceaccount:ci", AccountID: bob, TokenID: tokenID}, want: reviewindex.ErrRecord},
		"no token":          {actor: Actor{Subject: bobSubject, AccountID: bob}, want: reviewindex.ErrRecord, only: "approve"},
		"opener":            {actor: Actor{Subject: registerer, AccountID: alice, TokenID: tokenID}, want: reviewindex.ErrApprovalRefused, only: "approve"},
		"introducer":        {actor: admin, want: reviewindex.ErrApprovalRefused, only: "approve"},
		"withdrawal unseen": {approve: approval(approveID, 3), want: reviewindex.ErrApprovalRefused, only: "approve"},
		"stale": {edit: func(t *testing.T, s *slowStore, w *Writer, snap *manifest.Snapshot) {
			t.Helper()
			*snap = commitRecords(t, s, w, *snap, refRecords(t, decisionSeq, 2)...)
			s.puts = map[string]int{}
		}, want: reviewindex.ErrApprovalRefused, only: "approve"},

		"unregistered pull request": {withdraw: &margitv1.Withdraw{
			OperationId: withdrawID, PullRequestId: otherPullRequestID, VersionId: firstVersionID, ReviewerAccountId: bob,
		}, want: ErrNotRegistered, only: "withdraw"},
		"unregistered version": {withdraw: later, want: ErrNotRegistered, only: "withdraw"},
		"version without its pull request": {
			edit: func(t *testing.T, s *slowStore, w *Writer, snap *manifest.Snapshot) {
				t.Helper()
				rec, err := reviewindex.VersionRecord(otherPullRequestID, laterVersionID, decisionSeq, registeredVersion())
				if err != nil {
					t.Fatal(err)
				}
				*snap = commitRecords(t, s, w, *snap, rec)
				s.puts = map[string]int{}
			},
			withdraw: &margitv1.Withdraw{OperationId: withdrawID, PullRequestId: otherPullRequestID, VersionId: laterVersionID, ReviewerAccountId: bob},
			want:     reviewindex.ErrRecord, only: "withdraw",
		},
		"damaged version": {
			edit:     garbage(reviewindex.VersionKey(pullRequestID, laterVersionID)),
			withdraw: later, want: reviewindex.ErrRecord, only: "withdraw",
		},

		// An invalid receipt isn't an absent one.
		"damaged approval receipt":   {edit: garbage(reviewindex.AccountOperationKey(bob, approveID)), want: reviewindex.ErrRecord, only: "approve"},
		"damaged withdrawal receipt": {edit: garbage(reviewindex.AccountOperationKey(bob, withdrawID)), want: reviewindex.ErrRecord, only: "withdraw"},
	} {
		for kind, decide := range decisions() {
			if tc.only != "" && tc.only != kind {
				continue
			}
			t.Run(name+"/"+kind, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, w, snap := decisionSnapshot(t)
					if tc.edit != nil {
						tc.edit(t, s, w, &snap)
					}
					if tc.pod != "" {
						w = w.WithReviewMarkers(podMarkers(tc.pod))
					}
					marker, actor := podMarker, reviewer
					if tc.request != "" {
						marker = tc.request
					}
					if tc.actor != (Actor{}) {
						actor = tc.actor
					}
					if tc.approve != nil {
						decide = approveWith(tc.approve)
					}
					if tc.withdraw != nil {
						decide = withdrawWith(tc.withdraw)
					}
					before := proto.CloneOf(snap.Manifest)
					got, err := decide(t.Context(), w, actor, snap, marker)
					if !errors.Is(err, tc.want) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) || got.Operation != nil {
						t.Errorf("got %v, %v, want %v", got, err, tc.want)
					}
					if len(s.puts) != 0 || !proto.Equal(snap.Manifest, before) {
						t.Errorf("sent %v, want nothing and an unchanged snapshot", s.puts)
					}
				})
			})
		}
	}
}

// Whoever loses the CAS commits nothing, and every rule applies again on the newer
// manifest.
func TestDecideLostCAS(t *testing.T) {
	commit := func(records func(t *testing.T) []reviewindex.Record) func(*testing.T, *slowStore, *Writer, manifest.Snapshot) {
		return func(t *testing.T, s *slowStore, w *Writer, snap manifest.Snapshot) {
			t.Helper()
			commitRecords(t, s, w, snap, records(t)...)
		}
	}
	race := func(a Actor, decide decideFunc) func(*testing.T, *slowStore, *Writer, manifest.Snapshot) {
		return func(t *testing.T, _ *slowStore, w *Writer, snap manifest.Snapshot) {
			t.Helper()
			mustDecide(t, w, a, snap, decide)
		}
	}
	moved := commit(func(t *testing.T) []reviewindex.Record { t.Helper(); return refRecords(t, decisionSeq, 1) })
	for name, tc := range map[string]struct {
		decide decideFunc
		winner func(t *testing.T, s *slowStore, w *Writer, snap manifest.Snapshot)

		// want is the error on the newer manifest, or nil for a receipt at seq.
		want error
		seq  uint64
	}{
		"approval after withdrawal": {approveWith(approval(approveID, 0)), race(admin, withdrawWith(withdrawal(withdrawID))), reviewindex.ErrApprovalRefused, 0},
		"approval after push":       {approveWith(approval(approveID, 0)), moved, reviewindex.ErrApprovalRefused, 0},
		"approval after introduction": {approveWith(approval(approveID, 0)), commit(func(t *testing.T) []reviewindex.Record {
			t.Helper()
			return []reviewindex.Record{introducer(t, decisionSeq, newOID, bob)}
		}), reviewindex.ErrApprovalRefused, 0},
		"approval after itself":     {approveWith(approval(approveID, 0)), race(reviewer, approveWith(approval(approveID, 0))), nil, decisionSeq},
		"approval after its ID":     {approveWith(approval(approveID, 0)), race(reviewer, withdrawWith(withdrawal(approveID))), ErrOperationReused, 0},
		"approval after another":    {approveWith(approval(approveID, 0)), race(reviewer, approveWith(approval(laterID, 0))), nil, decisionSeq + 1},
		"withdrawal after approval": {withdrawWith(withdrawal(withdrawID)), race(reviewer, approveWith(approval(approveID, 0))), nil, decisionSeq + 1},
		"withdrawal after push":     {withdrawWith(withdrawal(withdrawID)), moved, nil, decisionSeq + 1},
		"withdrawal after itself":   {withdrawWith(withdrawal(withdrawID)), race(reviewer, withdrawWith(withdrawal(withdrawID))), nil, decisionSeq},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := decisionSnapshot(t)
				other := w.WithReviewMarkers(podMarkers(podMarker))
				c := &casStore{slowStore: s}
				var won []byte
				c.before = func(int) {
					tc.winner(t, s, other, snap)
					won = storedManifest(t, s)
				}
				w.s = c

				got, err := tc.decide(t.Context(), w, reviewer, snap, podMarker)
				if !errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) || got.Operation != nil {
					t.Fatalf("got %v, %v, want ErrConflict", got, err)
				}
				if c.n != 1 || !bytes.Equal(storedManifest(t, s), won) {
					t.Errorf("%d CAS requests, want one that changed nothing", c.n)
				}

				c.before = nil
				got, err = tc.decide(t.Context(), w, reviewer, current(t, s), podMarker)
				if !errors.Is(err, tc.want) || got.Seq != tc.seq {
					t.Errorf("on the newer manifest: seq %d, %v, want %d, %v", got.Seq, err, tc.seq, tc.want)
				}
				if tc.want != nil && !bytes.Equal(storedManifest(t, s), won) {
					t.Error("the refused request changed the manifest")
				}
			})
		})
	}
}

// A lost reply gives the receipt once the manifest can be read, at once or when the
// request is sent again. It never commits twice.
func TestDecideLostReply(t *testing.T) {
	ids := map[string]string{"approve": approveID, "withdraw": withdrawID}
	for name, decide := range decisions() {
		t.Run(name, func(t *testing.T) {
			for _, down := range []bool{false, true} {
				synctest.Test(t, func(t *testing.T) {
					s, w, snap := decisionSnapshot(t)
					c, gets := &casStore{slowStore: s}, &downGets{Getter: s}
					w.s, w.guard.g = c, gets
					c.before = func(int) { gets.down = down }
					s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: 1, Fault: fake.DropResponse()})

					got, err := decide(t.Context(), w, reviewer, snap, podMarker)
					gets.down = false
					if down {
						if !errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrConflict) || got.Operation != nil {
							t.Fatalf("got %v, %v, want ErrUnknownOutcome", got, err)
						}
						s.puts = map[string]int{}
						got, err = decide(t.Context(), w, reviewer, current(t, s), podMarker)
						if len(s.puts) != 0 {
							t.Errorf("the retry sent %v, want nothing", s.puts)
						}
					}
					if err != nil || got.Seq != decisionSeq {
						t.Fatalf("got seq %d, %v, want %d", got.Seq, err, decisionSeq)
					}
					checkReceipt(t, s, current(t, s), bob, ids[name], got)
				})
			}
		})
	}
}

// A CAS that never got a reply may still be on its way when the request is sent
// again. Only one of the two can land.
func TestDecideUnknownOutcome(t *testing.T) {
	for name, decide := range decisions() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := decisionSnapshot(t)
				c := &casStore{slowStore: s}
				w.s = c
				s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: casResends + 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
				if got, err := decide(t.Context(), w, reviewer, snap, podMarker); !errors.Is(err, ErrUnknownOutcome) || got.Operation != nil {
					t.Fatalf("got %v, %v, want ErrUnknownOutcome", got, err)
				}
				held, cond := c.body, c.cond

				if got := mustDecide(t, w, reviewer, current(t, s), decide); got.Seq != decisionSeq {
					t.Errorf("the retry committed seq %d, want %d", got.Seq, decisionSeq)
				}
				if _, err := s.Store.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(held), int64(len(held)), cond); !errors.Is(err, objectstore.ErrPreconditionFailed) {
					t.Errorf("the held CAS = %v, want ErrPreconditionFailed", err)
				}
			})
		})
	}
}

// swapGets edits the stored manifest ahead of its next Get.
type swapGets struct {
	objectstore.Getter
	edit func()
}

func (g *swapGets) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if edit := g.edit; edit != nil && key == manifest.Key(reviewRepo) {
		g.edit = nil
		edit()
	}
	return g.Getter.Get(ctx, key, v)
}

// The returned receipt names the entry that this commit wrote, also when the manifest
// that the writer reads back lists another one at the same sequence before it.
func TestDecideReceiptEntry(t *testing.T) {
	ids := map[string]string{"approve": approveID, "withdraw": withdrawID}
	for name, decide := range decisions() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := decisionSnapshot(t)
				gets := &swapGets{Getter: s}
				w.guard.g = gets
				c := &casStore{slowStore: s}
				w.s = c
				c.before = func(int) {
					gets.edit = func() {
						back, err := manifest.Read(t.Context(), s.Store, reviewRepo)
						if err != nil {
							t.Fatal(err)
						}
						m := back.Manifest
						last := len(m.GetEntries()) - 1
						other := proto.CloneOf(m.GetEntries()[last])
						other.Key = newEntryKey(reviewRepo, decisionSeq, time.Now())
						m.Entries = slices.Insert(m.GetEntries(), last, other)
						b, err := manifest.Encode(reviewRepo, m)
						if err != nil {
							t.Fatal(err)
						}
						if _, err := s.Store.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(back.Version)); err != nil {
							t.Fatal(err)
						}
					}
				}
				s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: 1, Fault: fake.DropResponse()})

				got := mustDecide(t, w, reviewer, snap, decide)
				if gets.edit != nil {
					t.Fatal("the writer didn't read the manifest back")
				}
				after := current(t, s)
				checkReceipt(t, s, after, bob, ids[name], got)
				if again := mustDecide(t, w, reviewer, after, decide); again.Seq != got.Seq || !proto.Equal(again.Operation, got.Operation) {
					t.Errorf("replay = %v, want the first receipt %v", again, got)
				}
			})
		})
	}
}

// An approval reads each node once, even with no room to keep more nodes and with
// proposed commits all over the index.
func TestApproveReadsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)
		introduced := manyIntroduced(MaxIntroduced)
		commits := make([]string, len(introduced))
		records := make([]reviewindex.Record, 0, len(introduced)+200)
		for i, c := range introduced {
			commits[i] = c.OID
			records = append(records, introducer(t, 3, c.OID, carol))
		}

		// Receipts of others keep the reviewer's away from the approval's leaf.
		for i := range 200 {
			key, err := reviewindex.AccountOperationKey(alice, fmt.Sprintf("%026d", i))
			if err != nil {
				t.Fatal(err)
			}
			records = append(records, reviewindex.Record{Key: key, Seq: 3, UncheckedValue: make([]byte, 100)})
		}
		snap = commitRecords(t, s, w, snap, records...)
		r := registration()
		r.FirstVersion.SourceOid = commits[0]
		snap, err := w.RegisterPullRequest(t.Context(), Actor{Subject: registerer, AccountID: alice}, reviewRepo, snap, r, nil)
		if err != nil {
			t.Fatal(err)
		}

		gets := &countedGets{Getter: s, gets: map[string]int{}}
		w.guard.g = gets
		reads := w.ReviewReads()
		reads.size = maxReviewReads

		// The caller looks for the receipt first.
		key, err := reviewindex.AccountOperationKey(bob, approveID)
		if err != nil {
			t.Fatal(err)
		}
		if _, found, err := reads.Lookup(t.Context(), reviewRepo, snap.Manifest, key); err != nil || found {
			t.Fatalf("Lookup = %v, %v, want no receipt", found, err)
		}
		request := approval(approveID, 0)
		request.SourceOid = commits[0]
		got, err := w.ApproveWithReads(t.Context(), reviewer, reviewRepo, snap, podMarker, request, commits, reads)
		if err != nil {
			t.Fatal(err)
		}
		read := gets.take()
		if len(read) < 5 {
			t.Errorf("read %d nodes, want the root and several leaves", len(read))
		}
		for key, n := range read {
			if n != 1 {
				t.Errorf("read %s %d times, want once", key, n)
			}
		}
		checkReceipt(t, s, current(t, s), bob, approveID, got)
	})
}

// No limit, stale version or missing approval stops a withdrawal.
func TestWithdrawUnlimited(t *testing.T) {
	t.Run("manifest at the cap", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, w, snap := sizedSnapshot(t, MaxManifestSize)
			r := withdrawal(withdrawID)
			r.PullRequestId = otherPullRequestID
			mustDecide(t, w, reviewer, snap, withdrawWith(r))
			if n := len(storedManifest(t, s)); n <= MaxManifestSize {
				t.Errorf("stored %d bytes, want more than the cap", n)
			}
		})
	})
	t.Run("full and stale version", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, w, snap := decisionSnapshot(t)
			full := refRecords(t, decisionSeq, 1)
			for range 100 {
				r, err := reviewindex.ApprovalRecord(pullRequestID, firstVersionID, ulid.New(time.Now()), decisionSeq, &margitv1.ReviewApproval{
					ReviewerSubject: carolSubject, TokenId: tokenID, CredentialIssuedAt: timestamppb.New(ulid.Time(tokenID)),
				})
				if err != nil {
					t.Fatal(err)
				}
				full = append(full, r)
			}
			snap = commitRecords(t, s, w, snap, full...)
			got := mustDecide(t, w, reviewer, snap, withdrawWith(withdrawal(withdrawID)))
			checkReceipt(t, s, current(t, s), bob, withdrawID, got)
		})
	})
}
