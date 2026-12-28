package wal

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	reportOne   = "01ARYZ6S41TSV4RRFFQ69G5FR1"
	reportTwo   = "01ARYZ6S41TSV4RRFFQ69G5FR2"
	reportThree = "01ARYZ6S41TSV4RRFFQ69G5FR3"
)

var ciAccount = Actor{Subject: "serviceaccount:ci", TokenID: tokenID, RequestID: "request"}

func checkReport(id string, after uint64, state margitv1.CheckState) CheckReport {
	return CheckReport{
		Commit: newOID, Context: "ci/build", State: state, ID: id, After: after,
		Description: "42 tests", TargetURL: "https://ci.example/run/42",
	}
}

func pendingReport(id string, after uint64) CheckReport {
	return checkReport(id, after, margitv1.CheckState_CHECK_STATE_PENDING)
}

func successReport(id string, after uint64) CheckReport {
	return checkReport(id, after, margitv1.CheckState_CHECK_STATE_SUCCESS)
}

func sendReport(ctx context.Context, w *Writer, a Actor, snap manifest.Snapshot, r CheckReport) (CheckResult, error) {
	return w.ReportCheck(ctx, a, reviewRepo, snap, podMarker, r, w.ReviewReads())
}

func mustReport(t *testing.T, w *Writer, s objectstore.Getter, r CheckReport) CheckResult {
	t.Helper()
	got, err := sendReport(t.Context(), w, ciAccount, current(t, s), r)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// checkRecorded checks that got is the current result of r by a, and that the entry of
// its sequence holds the same values.
func checkRecorded(t *testing.T, s objectstore.Getter, a Actor, r CheckReport, got CheckResult) {
	t.Helper()
	snap := current(t, s)
	want := r.result(a)
	key, err := reviewindex.CheckResultKey(r.Commit, r.Context, a.Subject)
	rec, found := lookUp(t, s, snap, key, err)
	if !found || rec.Seq != got.Seq || !proto.Equal(got.Result, want) {
		t.Fatalf("result %v, and a record at seq %d, %t, want %v", got, rec.Seq, found, want)
	}
	if stored, err := reviewindex.DecodeCheckResult(rec); err != nil || !proto.Equal(stored, want) {
		t.Fatalf("stored result %v, %v, want %v", stored, err, want)
	}
	for _, ref := range snap.Manifest.GetEntries() {
		if !strings.HasPrefix(ref.GetKey(), entryPrefix(reviewRepo, got.Seq)) {
			continue
		}
		_, e, err := Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), reviewRepo, ref)
		if err != nil {
			t.Fatal(err)
		}
		if e.GetActor() != a.Subject || e.GetActorTokenId() != a.TokenID || e.GetRequestId() != a.RequestID || e.GetActorAccountId() != "" ||
			!proto.Equal(e.GetReportCheck(), &margitv1.ReportCheck{Commit: r.Commit, Result: want}) {
			t.Fatalf("entry %v, want the report %v by %v", e, r, a)
		}
		return
	}
	t.Fatalf("the manifest names no entry at seq %d", got.Seq)
}

// One CAS writes the entry and the result, for every state, and changes nothing else.
func TestReportCheckCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)
		after := uint64(0)
		for state := margitv1.CheckState_CHECK_STATE_PENDING; state <= margitv1.CheckState_CHECK_STATE_SKIPPED; state++ {
			before := current(t, s)
			r := checkReport(fmt.Sprintf("01ARYZ6S41TSV4RRFFQ69G5FS%d", state), after, state)
			got := mustReport(t, w, s, r)
			if got.Seq != before.Manifest.GetSeq()+1 {
				t.Errorf("%v at seq %d, want the one after %d", state, got.Seq, before.Manifest.GetSeq())
			}
			checkRecorded(t, s, ciAccount, r, got)
			after = got.Seq
		}
		m := current(t, s).Manifest
		if m.GetReview().GetThroughSeq() != m.GetSeq() || len(m.GetRefs()) != len(snap.Manifest.GetRefs()) {
			t.Errorf("index through %d of %d with %d refs, want a complete one and unchanged refs", m.GetReview().GetThroughSeq(), m.GetSeq(), len(m.GetRefs()))
		}
	})
}

// The rows of the table in ADR 0098, in their order.
func TestReportCheckOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, _ := indexedSnapshot(t)
		old := mustReport(t, w, s, pendingReport(reportOne, 0))
		newer := mustReport(t, w, s, pendingReport(reportTwo, old.Seq))
		renewed := ciAccount
		renewed.TokenID, renewed.RequestID = renewedTokenID, "later"

		edit := func(fn func(*CheckReport)) CheckReport {
			r := pendingReport(reportTwo, old.Seq)
			fn(&r)
			return r
		}
		for name, tc := range map[string]struct {
			by     Actor
			report CheckReport
			want   error
		}{
			"same report":              {ciAccount, pendingReport(reportTwo, old.Seq), nil},
			"same report, other token": {renewed, pendingReport(reportTwo, old.Seq), nil},

			"same ID, other state":       {ciAccount, successReport(reportTwo, old.Seq), ErrReportConflict},
			"same ID, after the current": {ciAccount, pendingReport(reportTwo, newer.Seq), ErrReportConflict},
			"same ID, no after":          {ciAccount, pendingReport(reportTwo, 0), ErrReportConflict},
			"same ID, other description": {ciAccount, edit(func(r *CheckReport) { r.Description = "43 tests" }), ErrReportConflict},
			"same ID, no link":           {ciAccount, edit(func(r *CheckReport) { r.TargetURL = "" }), ErrReportConflict},

			"late success of the old run": {ciAccount, successReport(reportThree, old.Seq), ErrReportConflict},
			"replaced report again":       {ciAccount, pendingReport(reportOne, 0), ErrReportConflict},
			"no after":                    {ciAccount, successReport(reportThree, 0), ErrReportConflict},
			"after the creation":          {ciAccount, successReport(reportThree, 1), ErrReportConflict},
			"after the future":            {ciAccount, successReport(reportThree, newer.Seq+1), ErrReportConflict},

			"after without a result": {ciAccount, edit(func(r *CheckReport) { r.Context = "lint" }), ErrReportConflict},
		} {
			s.puts = map[string]int{}
			got, err := sendReport(t.Context(), w, tc.by, current(t, s), tc.report)
			if !errors.Is(err, tc.want) || errors.Is(err, ErrConflict) {
				t.Errorf("%s: %v, want %v", name, err, tc.want)
			}
			if tc.want == nil && (got.Seq != newer.Seq || !proto.Equal(got.Result, newer.Result)) {
				t.Errorf("%s: %v, want the recorded %v", name, got, newer)
			}
			if tc.want != nil && got.Result != nil {
				t.Errorf("%s: returned %v with the error", name, got)
			}
			if len(s.puts) != 0 {
				t.Errorf("%s: sent %v, want nothing", name, s.puts)
			}
		}

		// Another reporter and another commit have results of their own.
		other := ciAccount
		other.Subject = "serviceaccount:other"
		if _, err := sendReport(t.Context(), w, other, current(t, s), successReport(reportTwo, 0)); err != nil {
			t.Errorf("other reporter: %v", err)
		}
		mustReport(t, w, s, CheckReport{Commit: oldOID, Context: "ci/build", State: margitv1.CheckState_CHECK_STATE_ERROR, ID: reportTwo})
		done := successReport(reportThree, newer.Seq)
		checkRecorded(t, s, ciAccount, done, mustReport(t, w, s, done))
	})
}

// Nothing is uploaded for a report that review storage can't take, that has a value of
// the wrong form, or whose sender isn't a service account.
func TestReportCheckRefusedBeforeUpload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, _ := indexedSnapshot(t)
		first := mustReport(t, w, s, pendingReport(reportOne, 0))
		on := current(t, s)
		gap, none, unversioned := on, on, on
		gap.Manifest, none.Manifest = proto.CloneOf(on.Manifest), proto.CloneOf(on.Manifest)
		gap.Manifest.Review.ThroughSeq--
		none.Manifest.SchemaVersion, none.Manifest.Review = manifest.SchemaVersion, nil
		unversioned.Version = ""
		replay := pendingReport(reportOne, 0)
		next := func(edit func(*CheckReport)) CheckReport {
			r := successReport(reportTwo, first.Seq)
			edit(&r)
			return r
		}
		person := Actor{Subject: bobSubject, AccountID: bob, TokenID: tokenID}
		withAccount := ciAccount
		withAccount.AccountID = bob
		noToken := ciAccount
		noToken.TokenID = ""

		for name, tc := range map[string]struct {
			w      *Writer
			by     Actor
			snap   manifest.Snapshot
			marker string
			report CheckReport
			want   error
		}{
			"other marker":     {w, ciAccount, on, otherMarker, replay, ErrReviewUnavailable},
			"no marker":        {w, ciAccount, on, "", replay, ErrReviewUnavailable},
			"pod's marker":     {w.WithReviewMarkers(podMarkers(otherMarker)), ciAccount, on, podMarker, replay, ErrReviewUnavailable},
			"pod's, both":      {w.WithReviewMarkers(podMarkers(otherMarker)), ciAccount, on, otherMarker, replay, ErrReviewUnavailable},
			"pod after a loss": {w.WithReviewMarkers(podMarkers("restored-01ARYZ6S41TSV4RRFFQ69G5FAX")), ciAccount, on, podMarker, replay, ErrReviewUnavailable},
			"gap":              {w, ciAccount, gap, podMarker, replay, ErrReviewUnavailable},
			"no review":        {w, ciAccount, none, podMarker, replay, ErrReviewUnavailable},
			"no version":       {w, ciAccount, unversioned, podMarker, replay, objectstore.ErrInvalidCondition},

			"commit":      {w, ciAccount, on, podMarker, next(func(r *CheckReport) { r.Commit = "HEAD" }), reviewindex.ErrKey},
			"context":     {w, ciAccount, on, podMarker, next(func(r *CheckReport) { r.Context = "a\nb" }), reviewindex.ErrKey},
			"state":       {w, ciAccount, on, podMarker, next(func(r *CheckReport) { r.State = 0 }), reviewindex.ErrRecord},
			"ID":          {w, ciAccount, on, podMarker, next(func(r *CheckReport) { r.ID = "1" }), reviewindex.ErrRecord},
			"description": {w, ciAccount, on, podMarker, next(func(r *CheckReport) { r.Description = strings.Repeat("d", 256) }), reviewindex.ErrRecord},
			"link":        {w, ciAccount, on, podMarker, next(func(r *CheckReport) { r.TargetURL = "javascript:alert(1)" }), reviewindex.ErrRecord},

			"person":   {w, person, on, podMarker, successReport(reportTwo, 0), reviewindex.ErrKey},
			"no token": {w, noToken, on, podMarker, successReport(reportTwo, first.Seq), reviewindex.ErrRecord},
			"account":  {w, withAccount, on, podMarker, successReport(reportTwo, first.Seq), nil},
		} {
			s.puts = map[string]int{}
			got, err := tc.w.ReportCheck(t.Context(), tc.by, reviewRepo, tc.snap, tc.marker, tc.report, tc.w.ReviewReads())
			if err == nil || !errors.Is(err, tc.want) && tc.want != nil || got.Result != nil {
				t.Errorf("%s: %v, %v, want %v", name, got, err, tc.want)
			}
			if len(s.puts) != 0 {
				t.Errorf("%s: sent %v, want nothing", name, s.puts)
			}
		}
	})
}

// Validate finds what the commit would refuse, except for After.
func TestCheckReportValidate(t *testing.T) {
	for name, tc := range map[string]struct {
		by   Actor
		edit func(*CheckReport)
		ok   bool
	}{
		"valid":        {ciAccount, func(*CheckReport) {}, true},
		"any after":    {ciAccount, func(r *CheckReport) { r.After = 1 << 63 }, true},
		"no text":      {ciAccount, func(r *CheckReport) { r.Description, r.TargetURL = "", "" }, true},
		"short commit": {ciAccount, func(r *CheckReport) { r.Commit = r.Commit[:39] }, false},
		"no context":   {ciAccount, func(r *CheckReport) { r.Context = "" }, false},
		"state":        {ciAccount, func(r *CheckReport) { r.State = 6 }, false},
		"no ID":        {ciAccount, func(r *CheckReport) { r.ID = "" }, false},
		"password":     {ciAccount, func(r *CheckReport) { r.TargetURL = "https://ci:secret@ci.example/" }, false},
		"person":       {reviewer, func(*CheckReport) {}, false},
	} {
		r := successReport(reportOne, 0)
		tc.edit(&r)
		if err := r.Validate(tc.by); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want valid %t", name, err, tc.ok)
		}
	}
}

// optionalSnapshot has n results of ciAccount for newOID, for the checks opt/000 and so
// on, and a policy that requires the given checks of ciAccount.
func optionalSnapshot(t *testing.T, n int, required ...string) (*slowStore, *Writer) {
	t.Helper()
	s, w, snap := indexedSnapshot(t)
	records := make([]reviewindex.Record, n)
	for i := range records {
		r := successReport(reportOne, 0)
		r.Context = fmt.Sprintf("opt/%03d", i)
		var err error
		if records[i], err = reviewindex.CheckResultRecord(newOID, 3, r.result(ciAccount)); err != nil {
			t.Fatal(err)
		}
	}
	snap = commitRecords(t, s, w, snap, records...)
	setRequired(t, s, snap, required...)
	return s, w
}

// setRequired stores snap with a policy that requires checks of ciAccount, in sorted
// order.
func setRequired(t *testing.T, s *slowStore, snap manifest.Snapshot, checks ...string) manifest.Snapshot {
	t.Helper()
	m := proto.CloneOf(snap.Manifest)
	rule := &margitv1.RefPolicyRule{Ref: []byte("refs/heads/main")}
	for _, c := range checks {
		rule.RequiredChecks = append(rule.RequiredChecks, &margitv1.RequiredCheck{Context: c, Reporter: ciAccount.Subject})
	}
	m.SchemaVersion, m.WriterToken = manifest.RefPolicySchemaVersion, writerToken()
	m.RefPolicy = &margitv1.RefPolicy{Revision: reportThree, Rules: []*margitv1.RefPolicyRule{rule}}
	return storeReview(t, s.Store, m)
}

// firstOptional returns the names of the first n checks of optionalSnapshot.
func firstOptional(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("opt/%03d", i)
	}
	return names
}

// A commit takes 100 results of checks that no rule requires. Required ones neither
// count nor are refused, and replacing a result adds none.
func TestReportCheckOptionalLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		stored   int
		required []string
		by       string
		edit     func(*CheckReport)
		want     error
	}{
		"the 100th":                             {stored: 99},
		"the 101st":                             {stored: 100, want: ErrTooManyChecks},
		"over the limit":                        {stored: 130, want: ErrTooManyChecks},
		"required":                              {stored: 100, required: []string{"ci/build"}},
		"required, over the limit":              {stored: 130, required: []string{"ci/build"}},
		"required of someone else":              {stored: 100, required: []string{"ci/build"}, by: "serviceaccount:other", want: ErrTooManyChecks},
		"another is required":                   {stored: 100, required: []string{"lint"}, want: ErrTooManyChecks},
		"a stored one is required":              {stored: 100, required: []string{"opt/007"}},
		"the 101st beside required":             {stored: 101, required: []string{"opt/007"}, want: ErrTooManyChecks},
		"replaces an optional one":              {stored: 130, edit: func(r *CheckReport) { r.Context, r.After = "opt/129", 3 }},
		"required ones on two pages, the 100th": {stored: 119, required: firstOptional(20)},
		"required ones on two pages, the 101st": {stored: 120, required: firstOptional(20), want: ErrTooManyChecks},
		"another commit":                        {stored: 100, edit: func(r *CheckReport) { r.Commit = oldOID }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w := optionalSnapshot(t, tc.stored, tc.required...)
				s.puts = map[string]int{}
				r, by := successReport(reportTwo, 0), ciAccount
				if tc.edit != nil {
					tc.edit(&r)
				}
				if tc.by != "" {
					by.Subject = tc.by
				}
				got, err := sendReport(t.Context(), w, by, current(t, s), r)
				if tc.want != nil {
					if !errors.Is(err, tc.want) || got.Result != nil || len(s.puts) != 0 {
						t.Errorf("got %v, %v after %v, want only %v", got, err, s.puts, tc.want)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				checkRecorded(t, s, by, r, got)
			})
		})
	}
}

// The policy in the manifest that a report replaces decides whether it is required, also
// if that policy won the CAS.
func TestReportCheckLimitAfterPolicyChange(t *testing.T) {
	for name, tc := range map[string]struct {
		before, after []string
		want          error
	}{
		"no longer required": {[]string{"ci/build"}, nil, ErrTooManyChecks},
		"still required":     {[]string{"ci/build"}, []string{"ci/build", "lint"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w := optionalSnapshot(t, 100, tc.before...)
				var newer manifest.Snapshot
				c := &casStore{slowStore: s, before: func(n int) {
					if n == 1 {
						newer = setRequired(t, s, current(t, s), tc.after...)
					}
				}}
				w.s = c
				if _, err := sendReport(t.Context(), w, ciAccount, current(t, s), successReport(reportTwo, 0)); !errors.Is(err, ErrConflict) {
					t.Fatalf("the first attempt: %v, want ErrConflict", err)
				}
				if _, err := sendReport(t.Context(), w, ciAccount, newer, successReport(reportTwo, 0)); !errors.Is(err, tc.want) {
					t.Errorf("the second attempt: %v, want %v", err, tc.want)
				}
			})
		})
	}
}

// reportGrowth returns how many bytes the first report adds to the manifest.
func reportGrowth(t *testing.T) int {
	t.Helper()
	return growth(t, func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
		_, err := sendReport(ctx, w, ciAccount, snap, pendingReport(reportOne, 0))
		return manifest.Snapshot{}, err
	})
}

// checkReportTooLarge checks that r on snap is refused for the size and sends nothing.
func checkReportTooLarge(t *testing.T, s *casStore, w *Writer, snap manifest.Snapshot, r CheckReport) {
	t.Helper()
	s.puts = map[string]int{}
	before := storedManifest(t, s)
	got, err := sendReport(t.Context(), w, ciAccount, snap, r)
	if err != ErrManifestTooLarge || got.Result != nil { //nolint:errorlint // It is returned unwrapped.
		t.Errorf("got %v, %v, want ErrManifestTooLarge", got, err)
	}
	if len(s.puts) != 0 || !bytes.Equal(storedManifest(t, s), before) {
		t.Errorf("sent %v, want nothing and an unchanged manifest", s.puts)
	}
}

// A report may write a manifest of exactly the cap and none of a byte more. At the cap,
// a recorded report still gets its result, and the markers and the order come first.
func TestReportCheckManifestSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - reportGrowth(t)
		first := pendingReport(reportOne, 0)
		s, w, _ := sizedSnapshot(t, fits)
		got := mustReport(t, w, s, first)
		if n := len(storedManifest(t, s)); n != MaxManifestSize || s.n != 1 {
			t.Fatalf("stored %d bytes with %d CAS requests, want %d with one", n, s.n, MaxManifestSize)
		}

		full := current(t, s)
		s.puts = map[string]int{}
		if again := mustReport(t, w, s, first); again.Seq != got.Seq || !proto.Equal(again.Result, got.Result) {
			t.Errorf("the same report = %v, want %v", again, got)
		}
		if _, err := sendReport(t.Context(), w, ciAccount, full, successReport(reportTwo, 0)); !errors.Is(err, ErrReportConflict) {
			t.Errorf("late report = %v, want ErrReportConflict", err)
		}
		if _, err := w.ReportCheck(t.Context(), ciAccount, reviewRepo, full, otherMarker, successReport(reportTwo, got.Seq), w.ReviewReads()); !errors.Is(err, ErrReviewUnavailable) {
			t.Errorf("other marker = %v, want ErrReviewUnavailable", err)
		}
		if len(s.puts) != 0 {
			t.Errorf("sent %v at the cap, want nothing", s.puts)
		}
		checkReportTooLarge(t, s, w, full, successReport(reportTwo, got.Seq))

		for _, size := range []int{fits + 1, MaxManifestSize, MaxManifestSize + 1000} {
			s, w, snap := sizedSnapshot(t, size)
			checkReportTooLarge(t, s, w, snap, first)

			// The identical report commits once there is room.
			compaction(t, s)
			checkRecorded(t, s, ciAccount, first, mustReport(t, w, s, first))
		}
	})
}

// A required check has no reserved space.
func TestReportCheckManifestSizeRequired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := sizedSnapshot(t, MaxManifestSize)
		snap = setRequired(t, s.slowStore, snap, "ci/build")
		if n := len(storedManifest(t, s)); n < MaxManifestSize {
			t.Fatalf("stored %d bytes, want the cap or more", n)
		}
		checkReportTooLarge(t, s, w, snap, pendingReport(reportOne, 0))
	})
}

// A report and a ref policy fit the manifest alone but not together. The one that loses
// the CAS gets a conflict, and is then refused for the size.
func TestReportCheckRacesRefPolicyAtManifestSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - max(growth(t, setSizedRules), reportGrowth(t))
		r := pendingReport(reportOne, 0)

		// other is a pod whose writes don't pass s.before.
		s, w, snap := sizedSnapshot(t, fits)
		other := newPod(t, s.slowStore)
		s.before = func(n int) {
			if n == 1 {
				if _, err := setSizedRules(t.Context(), other, snap); err != nil {
					t.Error(err)
				}
			}
		}
		if _, err := sendReport(t.Context(), w, ciAccount, snap, r); !errors.Is(err, ErrConflict) {
			t.Fatalf("report after the policy: %v, want ErrConflict", err)
		}
		checkReportTooLarge(t, s, w, current(t, s), r)

		s, w, snap = sizedSnapshot(t, fits)
		other = newPod(t, s.slowStore)
		var got CheckResult
		s.before = func(n int) {
			if n == 1 {
				got = mustReport(t, other, s, r)
			}
		}
		if _, err := setSizedRules(t.Context(), w, snap); !errors.Is(err, ErrConflict) {
			t.Fatalf("policy after the report: %v, want ErrConflict", err)
		}
		checkPolicyRefused(t, s, w, current(t, s), setSizedRules, ErrManifestTooLarge)
		checkRecorded(t, s, ciAccount, r, got)
	})
}

// A report whose reply is lost is found by the read-back, or by the same report on
// another pod, and is never refused for the size or recorded twice.
func TestReportCheckLostReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - reportGrowth(t)
		r := pendingReport(reportOne, 0)
		for _, down := range []bool{false, true} {
			s, w, snap := sizedSnapshot(t, fits)
			gets := &downGets{Getter: s}
			w.guard.g = gets
			s.before = func(int) { gets.down = down }
			s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: 1, Fault: fake.DropResponse()})
			got, err := sendReport(t.Context(), w, ciAccount, snap, r)
			if down {
				if !errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrManifestTooLarge) || got.Result != nil || s.n != 1 {
					t.Fatalf("got %v, %v after %d CAS requests, want ErrUnknownOutcome after one", got, err, s.n)
				}
				s.puts = map[string]int{}
				got, err = sendReport(t.Context(), newPod(t, s.slowStore), ciAccount, current(t, s), r)
				if len(s.puts) != 0 {
					t.Errorf("the same report sent %v, want nothing", s.puts)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			checkRecorded(t, s, ciAccount, r, got)
		}
	})
}

// While the outcome is unknown, the writer reports only that, also when another write
// filled the manifest. The CAS that is still on its way can't land after a newer one.
func TestReportCheckUnknownOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - reportGrowth(t)
		r := pendingReport(reportOne, 0)

		s, w, snap := sizedSnapshot(t, fits)
		gets := &downGets{Getter: s}
		w.guard.g = gets
		var newer manifest.Snapshot
		s.before = func(int) { newer, gets.down = fill(t, s), true }
		if _, err := sendReport(t.Context(), w, ciAccount, snap, r); !errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrManifestTooLarge) || s.n != 1 {
			t.Fatalf("got %v after %d CAS requests, want only ErrUnknownOutcome after one", err, s.n)
		}
		gets.down, s.before = false, nil
		checkReportTooLarge(t, s, w, newer, r)

		s, w, snap = sizedSnapshot(t, fits)
		s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: casResends + 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		if _, err := sendReport(t.Context(), w, ciAccount, snap, r); !errors.Is(err, ErrUnknownOutcome) || s.n != casResends+1 {
			t.Fatalf("got %v after %d CAS requests, want ErrUnknownOutcome after %d", err, s.n, casResends+1)
		}
		held, cond := s.body, s.cond
		got := mustReport(t, w, s, r)
		if _, err := s.Store.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(held), int64(len(held)), cond); !errors.Is(err, objectstore.ErrPreconditionFailed) {
			t.Errorf("the held CAS = %v, want ErrPreconditionFailed", err)
		}
		checkRecorded(t, s, ciAccount, r, got)
	})
}

// nodeGets counts the requests for review nodes.
type nodeGets struct {
	objectstore.Getter
	n int
}

func (g *nodeGets) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if strings.Contains(key, "/review/") {
		g.n++
	}
	return g.Getter.Get(ctx, key, v)
}

// checksOf reads every page of the results of commit in m.
func checksOf(t *testing.T, w *Writer, m *margitv1.Manifest, commit string) ([]CheckResult, error) {
	t.Helper()
	pages, err := w.CheckResults(reviewRepo, m, commit)
	if err != nil {
		return nil, err
	}
	var all []CheckResult
	for {
		page, more, err := pages.Next(t.Context())
		if err != nil {
			return nil, err
		}
		if len(page) > checkPageSize || more && len(page) != checkPageSize {
			t.Errorf("page of %d results, more %t", len(page), more)
		}
		all = append(all, page...)
		if !more {
			return all, nil
		}
	}
}

// However many results a commit has, refusing one more reads only enough of them to
// count 100 optional ones, and each page of a read costs the same.
func TestCheckReadsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const stored = 2000
		s, w := optionalSnapshot(t, stored)
		snap := current(t, s)
		gets := &nodeGets{Getter: s}
		w.guard.g = gets

		// The root, a leaf before the page, and leaves with 101 records of about 200 bytes,
		// which are at least half full.
		const limit = 8
		if _, err := sendReport(t.Context(), w, ciAccount, snap, successReport(reportTwo, 0)); !errors.Is(err, ErrTooManyChecks) || gets.n > limit {
			t.Errorf("report: %v after %d node reads, want ErrTooManyChecks after at most %d", err, gets.n, limit)
		}
		pages, err := w.CheckResults(reviewRepo, snap.Manifest, newOID)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for more := true; more; {
			gets.n = 0
			var page []CheckResult
			if page, more, err = pages.Next(t.Context()); err != nil {
				t.Fatal(err)
			}
			if gets.n > limit {
				t.Errorf("page behind %d results: %d node reads, want at most %d", n, gets.n, limit)
			}
			n += len(page)
		}
		if n != stored {
			t.Errorf("read %d results, want %d", n, stored)
		}
		if page, more, err := pages.Next(t.Context()); len(page) != 0 || more || err != nil {
			t.Errorf("behind the last page: %v, %t, %v, want nothing", page, more, err)
		}
	})
}

// All pages come from one manifest, also if reports commit between them, and a failed page
// is read again and never skipped.
func TestCheckResultsSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w := optionalSnapshot(t, 250)
		snap := current(t, s)
		want, err := checksOf(t, w, snap.Manifest, newOID)
		if err != nil || len(want) != 250 {
			t.Fatalf("%d results, %v, want 250", len(want), err)
		}
		pages, err := w.CheckResults(reviewRepo, snap.Manifest, newOID)
		if err != nil {
			t.Fatal(err)
		}
		got, more, err := pages.Next(t.Context())
		if err != nil || !more {
			t.Fatalf("first page: %t, %v, want more", more, err)
		}
		for i, c := range []CheckResult{want[0], want[150], want[249]} {
			r := successReport(fmt.Sprintf("01ARYZ6S41TSV4RRFFQ69G5FS%d", i), c.Seq)
			r.Context = c.Result.GetContext()
			mustReport(t, w, s, r)
		}

		s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/review/*", Skip: 1, Times: 1, Fault: fake.Corrupt()})
		if page, more, err := pages.Next(t.Context()); !errors.Is(err, reviewindex.ErrNode) || page != nil || more {
			t.Fatalf("damaged page: %v, %t, %v, want ErrNode", page, more, err)
		}
		for more {
			var page []CheckResult
			if page, more, err = pages.Next(t.Context()); err != nil {
				t.Fatal(err)
			}
			got = append(got, page...)
		}
		if !slices.EqualFunc(got, want, func(a, b CheckResult) bool { return a.Seq == b.Seq && proto.Equal(a.Result, b.Result) }) {
			t.Errorf("%d results differ from the %d of the first manifest", len(got), len(want))
		}
	})
}

// A reader that kept only the last key goes on behind it with its own limit, and reads no
// more nodes for a later page.
func TestCheckPagesResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w := optionalSnapshot(t, 250)
		snap := current(t, s)
		want, err := checksOf(t, w, snap.Manifest, newOID)
		if err != nil {
			t.Fatal(err)
		}
		gets := &nodeGets{Getter: s}
		w.guard.g = gets
		open := func(commit string) *CheckPages {
			t.Helper()
			pages, err := w.CheckResults(reviewRepo, snap.Manifest, commit)
			if err != nil {
				t.Fatal(err)
			}
			return pages
		}
		var got []CheckResult
		var after []byte
		for more := true; more; {
			pages := open(newOID)
			if err := pages.Resume(after, 30); err != nil {
				t.Fatal(err)
			}
			gets.n = 0
			var page []CheckResult
			if page, more, err = pages.Next(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(page) > 30 || more && len(page) != 30 || gets.n > 4 {
				t.Errorf("page of %d results, more %t, after %d node reads", len(page), more, gets.n)
			}
			got, after = append(got, page...), pages.Last()
		}
		if !slices.EqualFunc(got, want, func(a, b CheckResult) bool { return a.Seq == b.Seq && proto.Equal(a.Result, b.Result) }) {
			t.Errorf("%d results differ from the %d of one read", len(got), len(want))
		}

		// The end of the list and a key behind every result give an empty page, and no key.
		beyond := append(slices.Clone(after[:len(after)-sha512.Size384]), bytes.Repeat([]byte{0xff}, sha512.Size384)...)
		pages := open(newOID)
		if pages.Last() != nil {
			t.Error("a key before the first page")
		}
		for name, key := range map[string][]byte{"last": after, "beyond": beyond} {
			// The page before leaves a key, which Resume forgets.
			if err := pages.Resume(nil, 1); err != nil {
				t.Fatal(err)
			}
			if _, _, err := pages.Next(t.Context()); err != nil || pages.Last() == nil {
				t.Fatalf("first page: key %x, %v", pages.Last(), err)
			}
			if err := pages.Resume(key, 30); err != nil {
				t.Fatal(err)
			}
			if page, more, err := pages.Next(t.Context()); len(page) != 0 || more || err != nil || pages.Last() != nil {
				t.Errorf("behind the %s key: %d results, more %t, key %x, %v, want an empty page and no key", name, len(page), more, pages.Last(), err)
			}
		}

		for name, key := range map[string][]byte{"empty": {}, "short": after[:len(after)-1], "long": append(slices.Clone(after), 0)} {
			if err := open(newOID).Resume(key, 30); !errors.Is(err, reviewindex.ErrKey) {
				t.Errorf("%s key: %v, want ErrKey", name, err)
			}
		}
		if err := open(oldOID).Resume(after, 30); !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("key of another commit: %v, want ErrKey", err)
		}
		for _, limit := range []int{-1, 0, checkPageSize + 1} {
			if err := open(newOID).Resume(nil, limit); err == nil {
				t.Errorf("limit %d: got no error", limit)
			}
		}
	})
}

// The reads list the results of one commit, and fail if the index is unavailable or a node
// or a record is damaged.
func TestCheckResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w := optionalSnapshot(t, 60)
		other := ciAccount
		other.Subject = "serviceaccount:a"
		want := map[string]uint64{}
		for i := range 60 {
			want[fmt.Sprintf("opt/%03d ", i)+ciAccount.Subject] = 3
		}
		for i, by := range []Actor{ciAccount, other} {
			if _, err := sendReport(t.Context(), w, by, current(t, s), successReport(reportTwo, 0)); err != nil {
				t.Fatal(err)
			}
			want["ci/build "+by.Subject] = 4 + uint64(i)
		}
		snap := current(t, s)
		got, err := checksOf(t, w, snap.Manifest, newOID)
		if err != nil || len(got) != len(want) {
			t.Fatalf("%d results, %v, want %d", len(got), err, len(want))
		}
		for _, c := range got {
			if name := c.Result.GetContext() + " " + c.Result.GetReporterSubject(); want[name] != c.Seq {
				t.Errorf("%s at seq %d, want %d", name, c.Seq, want[name])
			}
		}
		if got, err := checksOf(t, w, snap.Manifest, oldOID); err != nil || len(got) != 0 {
			t.Errorf("commit without results: %v, %v, want none", got, err)
		}
		if _, err := w.CheckResults(reviewRepo, snap.Manifest, "HEAD"); !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("invalid commit: %v, want ErrKey", err)
		}

		gap, none := proto.CloneOf(snap.Manifest), proto.CloneOf(snap.Manifest)
		gap.Review.ThroughSeq--
		none.Review = nil
		for name, m := range map[string]*margitv1.Manifest{"gap": gap, "no review": none} {
			if got, err := w.CheckResults(reviewRepo, m, newOID); !errors.Is(err, ErrReviewUnavailable) || got != nil {
				t.Errorf("%s: %v, %v, want ErrReviewUnavailable", name, got, err)
			}
		}
		if _, err := w.WithReviewMarkers(podMarkers(otherMarker)).CheckResults(reviewRepo, snap.Manifest, newOID); !errors.Is(err, ErrReviewUnavailable) {
			t.Errorf("other marker on the pod: %v, want ErrReviewUnavailable", err)
		}

		s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/review/*", Skip: 1, Times: 1, Fault: fake.Corrupt()})
		if got, err := checksOf(t, w, snap.Manifest, newOID); !errors.Is(err, reviewindex.ErrNode) || got != nil {
			t.Errorf("damaged leaf: %v, %v, want ErrNode", got, err)
		}
	})
}

// A stored result that readers refuse is never an absent one.
func TestReportCheckInvalidRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)
		rec, err := reviewindex.CheckResultRecord(newOID, 3, successReport(reportOne, 0).result(ciAccount))
		if err != nil {
			t.Fatal(err)
		}
		rec.UncheckedValue = slices.Concat(rec.UncheckedValue, []byte{0x10, 0x00})
		snap = commitRecords(t, s, w, snap, rec)
		s.puts = map[string]int{}
		lint := successReport(reportTwo, 0)
		lint.Context = "lint"
		for name, r := range map[string]CheckReport{"replaces it": successReport(reportTwo, 3), "first": successReport(reportTwo, 0), "beside it": lint} {
			if _, err := sendReport(t.Context(), w, ciAccount, snap, r); !errors.Is(err, reviewindex.ErrRecord) || errors.Is(err, ErrReportConflict) {
				t.Errorf("%s: %v, want ErrRecord", name, err)
			}
		}
		if _, err := checksOf(t, w, snap.Manifest, newOID); !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("CheckResults = %v, want ErrRecord", err)
		}
		if len(s.puts) != 0 {
			t.Errorf("sent %v, want nothing", s.puts)
		}
	})
}
