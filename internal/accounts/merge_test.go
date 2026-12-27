package accounts_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/clocktest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func approvalBy(account string, issued time.Time) reviewindex.MergeApproval {
	return reviewindex.MergeApproval{ReviewerID: account, IssuedAt: issued}
}

// mergeReview is of a version that excluded opened, with the approvals.
func mergeReview(excluded string, approvals ...reviewindex.MergeApproval) reviewindex.MergeReview {
	return reviewindex.MergeReview{Excluded: []string{excluded}, Approvals: approvals}
}

// wantCount fails t unless c counts want approvals in r.
func wantCount(t *testing.T, name string, c *accounts.CredentialChecker, r reviewindex.MergeReview, want int) {
	t.Helper()
	if got, err := c.CountApprovals(t.Context(), r); err != nil || got != want {
		t.Errorf("%s: got %d, %v, want %d", name, got, err, want)
	}
}

// wantNoCount fails t unless c fails with want. Only a missing excluded account may
// look like a refusal.
func wantNoCount(t *testing.T, name string, c *accounts.CredentialChecker, r reviewindex.MergeReview, want error) {
	t.Helper()
	got, err := c.CountApprovals(t.Context(), r)
	if got != 0 || !errors.Is(err, want) {
		t.Errorf("%s: got %d, %v, want %v", name, got, err, want)
	}
	if !errors.Is(want, reviewindex.ErrMergeRefused) && errors.Is(err, reviewindex.ErrMergeRefused) {
		t.Errorf("%s: %v is a refusal", name, err)
	}
}

func TestCountApprovals(t *testing.T) {
	live := &liveV2{d: suspensions(t, 5, true)}
	before := proto.CloneOf(live.d)
	c := accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, time.Now)
	cutoff := time.Unix(100, 0)
	alice, bob, carol := approvalBy(aliceAccount, now()), approvalBy(bobAccount, now()), approvalBy(carolAccount, now())

	// Alice is suspended, bob was reactivated, and carol was never suspended.
	for name, tt := range map[string]struct {
		review reviewindex.MergeReview
		want   int
	}{
		"no approvals":               {mergeReview(carolAccount), 0},
		"never suspended":            {mergeReview(bobAccount, carol), 1},
		"suspended opener or pusher": {mergeReview(aliceAccount, bob, carol), 2},
		"suspended reviewer":         {mergeReview(bobAccount, alice, carol), 1},
		"issued at the cutoff":       {mergeReview(carolAccount, approvalBy(bobAccount, cutoff)), 1},
		"issued before the cutoff":   {mergeReview(carolAccount, approvalBy(bobAccount, cutoff.Add(-time.Millisecond))), 0},
		"no issue time":              {mergeReview(bobAccount, approvalBy(carolAccount, time.Time{})), 0},
		"missing reviewer":           {mergeReview(bobAccount, carol, approvalBy(id(99), now())), 1},
		"reviewer is a subject":      {mergeReview(bobAccount, approvalBy("carol", now())), 0},

		// EvaluateMerge returns neither of these.
		"same reviewer twice":   {mergeReview(bobAccount, carol, carol), 1},
		"approval by an opener": {mergeReview(carolAccount, carol), 0},
	} {
		wantCount(t, name, c, tt.review, tt.want)
	}

	refused := mergeReview(bobAccount, carol)
	refused.Excluded = append(refused.Excluded, id(99))
	wantNoCount(t, "missing opener or pusher", c, refused, reviewindex.ErrMergeRefused)

	if n := live.loads.Load(); n != 1 {
		t.Errorf("%d reads, want 1", n)
	}
	if !proto.Equal(live.d, before) {
		t.Error("changed the directory")
	}
}

// The largest review that EvaluateMerge can return is decided from one read, and a
// larger one or one without an opener is an error before any read.
func TestCountApprovalsLimits(t *testing.T) {
	d := directoryV2(resign)
	d.Bindings, d.States = nil, nil
	var largest reviewindex.MergeReview
	for i := range 2101 {
		account := id(1000 + i)
		d.Bindings = append(d.GetBindings(), &margitv1.AccountBinding{Subject: account, AccountId: account, EventId: id(5000 + i)})
		if i < 2001 {
			largest.Excluded = append(largest.Excluded, account)
		} else {
			largest.Approvals = append(largest.Approvals, approvalBy(account, now()))
		}
	}
	live := &liveV2{d: d}
	c := accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, time.Now)

	excluded, approvals := largest, largest
	excluded.Excluded = append(slices.Clone(largest.Excluded), id(1))
	approvals.Approvals = append(slices.Clone(largest.Approvals), approvalBy(id(1), now()))
	wantNoCount(t, "2002 excluded", c, excluded, accounts.ErrTooManyIDs)
	wantNoCount(t, "101 approvals", c, approvals, accounts.ErrTooManyIDs)
	if got, err := c.CountApprovals(t.Context(), reviewindex.MergeReview{Approvals: largest.Approvals}); got != 0 || err == nil {
		t.Errorf("no opener: got %d, %v, want an error", got, err)
	}
	if n := live.loads.Load(); n != 0 {
		t.Errorf("%d reads for invalid reviews, want 0", n)
	}

	wantCount(t, "largest", c, largest, 100)
	if n := live.loads.Load(); n != 1 {
		t.Errorf("%d reads, want 1", n)
	}
}

// A merge attempt sees a suspension once the copy is 10 seconds old, on either
// clock, and the old approval stays void after a reactivation.
func TestCountApprovalsExpiry(t *testing.T) {
	start := time.Now()
	review := mergeReview(bobAccount, approvalBy(aliceAccount, now()))
	for name, at := range map[string]func(age time.Duration) time.Time{
		"monotonic clock only": func(age time.Duration) time.Time { return clocktest.Suspend(start.Add(age), -age) },
		"wall clock only":      func(age time.Duration) time.Time { return clocktest.Suspend(start, age) },
	} {
		var age time.Duration
		live := &liveV2{d: suspensions(t, 5, false)}
		c := accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, func() time.Time { return at(age) })
		wantCount(t, name+", active", c, review, 1)

		live.d = suspensions(t, 6, true)
		age = maxAge - time.Second
		wantCount(t, name+", within the bound", c, review, 1)
		age = maxAge
		wantCount(t, name+", suspended", c, review, 0)

		reactivated := proto.CloneOf(live.d)
		reactivated.Generation = 7
		reactivated.States[0] = state(10, false, now().Unix()+60, 60)
		live.d = reactivated
		age = 2 * maxAge
		wantCount(t, name+", reactivated", c, review, 0)
		later := mergeReview(bobAccount, approvalBy(aliceAccount, now().Add(2*time.Minute)))
		wantCount(t, name+", approved again", c, later, 1)
	}
}

// Without a recent copy nothing is decided, and the failure isn't a refusal.
func TestCountApprovalsFailedRead(t *testing.T) {
	errRead := errors.New("read failed")
	review := mergeReview(bobAccount, approvalBy(carolAccount, now()))
	for name, tt := range map[string]struct {
		d         *margitv1.AccountDirectory
		err, want error
	}{
		"read fails":   {nil, errRead, errRead},
		"no directory": {nil, nil, accounts.ErrSchemaVersion},
		"version 1":    {directory(resign), nil, accounts.ErrSchemaVersion},
	} {
		at := time.Now()
		live := &liveV2{d: suspensions(t, 5, false)}
		c := accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, func() time.Time { return at })
		wantCount(t, name+", before", c, review, 1)

		live.d, live.err = tt.d, tt.err
		at = at.Add(maxAge)
		wantNoCount(t, name, c, review, tt.want)
	}
}

// The archive's permanent refusal ends the use of a copy that is still recent.
func TestCountApprovalsRefusedArchive(t *testing.T) {
	b := newBucket(t)
	r, s := b.initialized(t)
	live := &liveV2{d: suspensions(t, 5, false)}
	c := accounts.NewTestCredentialChecker(r, live.load, time.Now)
	review := mergeReview(bobAccount, approvalBy(carolAccount, now()))
	wantCount(t, "before", c, review, 1)

	deleteRecord(t, b, 1)
	_, err := r.Replace(t.Context(), operator, s, bindTo("alice"))
	checkRejected(t, "Replace", err, objectstore.ErrNotFound)
	wantNoCount(t, "cached copy", c, review, accounts.ErrArchive)
}
