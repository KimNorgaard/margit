package decide_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	pending = margitv1.CheckState_CHECK_STATE_PENDING
	passed  = margitv1.CheckState_CHECK_STATE_SUCCESS
	failed  = margitv1.CheckState_CHECK_STATE_FAILURE
)

// report makes state the current result of c for the commit oid.
func (e *env) report(c *margitv1.RequiredCheck, oid string, state margitv1.CheckState) {
	e.t.Helper()
	e.reportIn(repoID, c, oid, state)
}

// reportIn replaces the current result of the repository, if it has one.
func (e *env) reportIn(repo string, c *margitv1.RequiredCheck, oid string, state margitv1.CheckState) {
	e.t.Helper()
	snap, err := manifest.Read(e.t.Context(), e.s, repo)
	if err != nil {
		e.t.Fatal(err)
	}
	key, err := reviewindex.CheckResultKey(oid, c.GetContext(), c.GetReporter())
	if err != nil {
		e.t.Fatal(err)
	}
	index := snap.Manifest.GetReview()

	// Without a current result, Seq is 0, which is also the After of a first report.
	current, _, err := reviewindex.Lookup(e.t.Context(), e.s, reviewindex.Tree{RepoID: repo, ManifestVersion: snap.Manifest.GetSchemaVersion(), Review: index}, key)
	if err != nil {
		e.t.Fatal(err)
	}
	tokenID := ulid.New(time.Now())
	waltest.ReportCheck(e.t, e.s, signingtest.Signer(), repo, &margitv1.Entry{
		Actor: c.GetReporter(), ActorTokenId: tokenID,
		Body: &margitv1.Entry_ReportCheck{ReportCheck: &margitv1.ReportCheck{Commit: oid, Result: &margitv1.ReviewCheckResult{
			Context: c.GetContext(), State: state, Id: ulid.New(time.Now()), After: current.Seq, Description: strings.Repeat("d", 255),
			ReporterSubject: c.GetReporter(), TokenId: tokenID,
		}}},
	})
}

// Only the current success of the named reporter for the source commit in this
// repository lets the merge through, also at 0 approvals.
func TestMergeRequiredChecks(t *testing.T) {
	lint := &margitv1.RequiredCheck{Context: "lint", Reporter: "serviceaccount:ci"}
	for name, tc := range map[string]struct {
		setup func(*env)
		want  error
	}{
		"missing":  {func(*env) {}, admission.ErrDenied},
		"pending":  {func(e *env) { e.report(ciCheck, e.source, pending) }, admission.ErrDenied},
		"failure":  {func(e *env) { e.report(ciCheck, e.source, failed) }, admission.ErrDenied},
		"error":    {func(e *env) { e.report(ciCheck, e.source, margitv1.CheckState_CHECK_STATE_ERROR) }, admission.ErrDenied},
		"skipped":  {func(e *env) { e.report(ciCheck, e.source, margitv1.CheckState_CHECK_STATE_SKIPPED) }, admission.ErrDenied},
		"success":  {func(e *env) { e.report(ciCheck, e.source, passed) }, nil},
		"rerun":    {func(e *env) { e.report(ciCheck, e.source, passed); e.report(ciCheck, e.source, pending) }, admission.ErrDenied},
		"repaired": {func(e *env) { e.report(ciCheck, e.source, failed); e.report(ciCheck, e.source, passed) }, nil},
		"other reporter": {func(e *env) {
			e.report(&margitv1.RequiredCheck{Context: ciCheck.GetContext(), Reporter: "serviceaccount:dev"}, e.source, passed)
		}, admission.ErrDenied},
		"two reporters disagree": {func(e *env) {
			e.report(ciCheck, e.source, failed)
			e.report(&margitv1.RequiredCheck{Context: ciCheck.GetContext(), Reporter: "serviceaccount:dev"}, e.source, passed)
		}, admission.ErrDenied},
		"other check":   {func(e *env) { e.report(lint, e.source, passed) }, admission.ErrDenied},
		"target commit": {func(e *env) { e.report(ciCheck, e.base, passed) }, admission.ErrDenied},
		"parent commit": {func(e *env) { e.report(ciCheck, git(e.t, e.src, "", "rev-parse", e.source+"^"), passed) }, admission.ErrDenied},
		"other repository": {func(e *env) {
			const other = "01JF0000000000000000000001"
			if _, err := e.w.Create(e.t.Context(), wal.Actor{}, other, "acme", "other", []byte(mainRef)); err != nil {
				e.t.Fatal(err)
			}
			waltest.EnableReview(e.t, e.s, signingtest.Signer(), other, marker)
			e.reportIn(other, ciCheck, e.source, passed)
		}, admission.ErrDenied},
		"one of two": {func(e *env) { e.protect(0, ciCheck, lint); e.report(ciCheck, e.source, passed) }, admission.ErrDenied},
		"both of two": {func(e *env) {
			e.protect(0, ciCheck, lint)
			e.report(ciCheck, e.source, passed)
			e.report(lint, e.source, passed)
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMergeEnv(t)
			e.protect(0, ciCheck)
			tc.setup(e)
			if tc.want == nil {
				if got := e.must(e.merge(merger(e.pod(nil)))); got.Operation.GetOutcome() != committed || e.side() != e.source {
					t.Errorf("Merge = %v with side at %s, want the merge", got, e.side())
				}
				return
			}
			e.unchanged(name, func() {
				if got, err := e.merge(merger(e.pod(nil))); !errors.Is(err, tc.want) || got.Operation != nil {
					t.Errorf("Merge = %v, %v, want %v", got, err, tc.want)
				}
			})
		})
	}
}

// The first attempt sees a success and loses its CAS. The retry has to look at the
// results and the policy in the manifest that won.
func TestMergeChecksLostCAS(t *testing.T) {
	lint := &margitv1.RequiredCheck{Context: "lint", Reporter: "serviceaccount:ci"}
	for name, tc := range map[string]struct {
		rival func(*env)
		want  error
	}{
		"failure":             {func(e *env) { e.report(ciCheck, e.source, failed) }, admission.ErrDenied},
		"new run":             {func(e *env) { e.report(ciCheck, e.source, pending) }, admission.ErrDenied},
		"policy adds a check": {func(e *env) { e.protect(0, ciCheck, lint) }, admission.ErrDenied},
		"policy names another reporter": {func(e *env) {
			e.protect(0, &margitv1.RequiredCheck{Context: ciCheck.GetContext(), Reporter: "serviceaccount:new"})
		}, admission.ErrDenied},
		"index has gap":      {(*env).leaveGap, wal.ErrReviewUnavailable},
		"success again":      {func(e *env) { e.report(ciCheck, e.source, passed) }, nil},
		"other commit fails": {func(e *env) { e.report(ciCheck, e.base, failed) }, nil},
		"other push":         {func(e *env) { e.move(dave, nil, mainRef, e.target, e.base) }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMergeEnv(t)
			e.protect(0, ciCheck)
			e.report(ciCheck, e.source, passed)
			cas, won := 0, uint64(0)
			got, err := e.merge(merger(e.pod(func() {
				if cas++; cas == 1 {
					tc.rival(e)
					won = e.snapshot().Manifest.GetSeq()
				}
			})))
			wantCAS, wantSeq, wantSide := 1, won, e.base
			if tc.want == nil {
				wantCAS, wantSeq, wantSide = 2, won+1, e.source
			}
			if !errors.Is(err, tc.want) || errors.Is(err, wal.ErrConflict) || (got.Operation != nil) != (tc.want == nil) {
				t.Errorf("Merge = %v, %v, want %v", got, err, tc.want)
			}
			if seq := e.snapshot().Manifest.GetSeq(); cas != wantCAS || seq != wantSeq || e.side() != wantSide {
				t.Errorf("%d CASes, seq %d and side at %s, want %d, %d and %s", cas, seq, e.side(), wantCAS, wantSeq, wantSide)
			}
		})
	}
}

// Only the leaf with the required result is unreadable. Without the check, the same
// merge commits, so nothing but the lookup of the result can refuse it.
func TestMergeUnreadableCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		fault fake.Fault
		want  error
	}{
		"missing": {fake.Fail(objectstore.ErrNotFound), objectstore.ErrNotFound},
		"damaged": {fake.Corrupt(), reviewindex.ErrNode},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMergeEnv(t)

			// Check results sort last in the index, so its last leaf holds nothing else
			// once there are enough of them.
			var last *margitv1.RequiredCheck
			var lastKey []byte
			for i := range 60 {
				c := &margitv1.RequiredCheck{Context: fmt.Sprintf("ci/%d", i), Reporter: "serviceaccount:ci"}
				e.report(c, e.source, passed)
				key, err := reviewindex.CheckResultKey(e.source, c.GetContext(), c.GetReporter())
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Compare(key, lastKey) > 0 {
					last, lastKey = c, key
				}
			}
			e.protect(0, last)
			leaf := e.lastLeaf(lastKey)
			e.s.Add(fake.Rule{Op: fake.OpGet, Key: leaf, Fault: tc.fault})
			e.unchanged(name, func() {
				got, err := e.merge(merger(e.pod(nil)))
				if !errors.Is(err, tc.want) || errors.Is(err, admission.ErrDenied) || errors.Is(err, reviewindex.ErrMergeRefused) || got.Operation != nil {
					t.Errorf("Merge = %v, %v, want only %v", got, err, tc.want)
				}
			})

			e.protect(0)
			if got := e.must(e.merge(merger(e.pod(nil)))); got.Operation.GetOutcome() != committed {
				t.Errorf("Merge without the check = %v, want it committed", got)
			}
		})
	}
}

// lastLeaf returns the key of the last leaf of the index, which must hold only check
// results, and one of them under key.
func (e *env) lastLeaf(key []byte) string {
	e.t.Helper()
	node := func(objectKey string) []byte {
		o, err := e.s.Get(e.t.Context(), objectKey, "")
		if err != nil {
			e.t.Fatal(err)
		}
		defer func() { _ = o.Body.Close() }()
		var b bytes.Buffer
		if _, err := b.ReadFrom(o.Body); err != nil {
			e.t.Fatal(err)
		}
		return b.Bytes()
	}
	root, err := reviewindex.DecodeRoot(node(e.snapshot().Manifest.GetReview().GetRoot().GetKey()), repoID)
	if err != nil {
		e.t.Fatal(err)
	}
	if root.Level != 1 {
		e.t.Fatalf("root at level %d, want 1", root.Level)
	}
	i := len(root.Children) - 1
	ref := root.Children[i].GetNode().GetKey()
	leaf, err := root.DecodeChild(i, node(ref))
	if err != nil {
		e.t.Fatal(err)
	}
	if leaf.Records[0].Key[0] != key[0] || !slices.ContainsFunc(leaf.Records, func(r reviewindex.Record) bool { return bytes.Equal(r.Key, key) }) {
		e.t.Fatal("the last leaf doesn't hold only check results with the required one")
	}
	return ref
}
