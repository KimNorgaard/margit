package decide_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ci is the service account of ciCheck.
var ci = wal.Actor{Subject: ciCheck.GetReporter(), TokenID: pr1, RequestID: requestID}

func (e *env) checkReport(id string, after uint64, state margitv1.CheckState) wal.CheckReport {
	return wal.CheckReport{Commit: e.source, Context: ciCheck.GetContext(), State: state, ID: id, After: after, TargetURL: "https://ci.example/run/42"}
}

func (e *env) send(d decide.Decider, a wal.Actor, r wal.CheckReport) (wal.CheckResult, error) {
	return d.ReportCheck(e.t.Context(), caller(a), repoID, here, r)
}

func (e *env) mustSend(r wal.CheckReport) wal.CheckResult {
	e.t.Helper()
	got, err := e.send(e.pod(nil), ci, r)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

// current returns the results of source.
func (e *env) current() []wal.CheckResult {
	e.t.Helper()
	got, err := e.pod(nil).Checks(repoID, repoID, e.snapshot().Manifest, e.source)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.all(got)
}

// all reads every page of c.
func (e *env) all(c decide.Checks) []wal.CheckResult {
	e.t.Helper()
	var all []wal.CheckResult
	for {
		page, more, err := c.Results.Next(e.t.Context())
		if err != nil {
			e.t.Fatal(err)
		}
		all = append(all, page...)
		if !more {
			return all
		}
	}
}

func sameResult(a, b wal.CheckResult) bool { return a.Seq == b.Seq && proto.Equal(a.Result, b.Result) }

// A CI run reads the marker, reports pending and then its success on its own pending.
// The merge follows each current result.
func TestReportCheck(t *testing.T) {
	e := newMergeEnv(t)
	e.protect(0, ciCheck)
	d := e.pod(nil)
	read := func() []wal.CheckResult {
		got, err := d.Checks(repoID, repoID, e.snapshot().Manifest, e.source)
		if err != nil {
			t.Fatal(err)
		}
		if got.Marker != marker {
			t.Errorf("Checks returned the marker %q, want %q", got.Marker, marker)
		}
		return e.all(got)
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("Checks = %v, want no results", got)
	}

	after := uint64(0)
	for i, state := range []margitv1.CheckState{passed, pending, passed} {
		r := e.checkReport([]string{op1, op2, op3}[i], after, state)
		seq := e.snapshot().Manifest.GetSeq()
		got, err := e.send(d, ci, r)
		if err != nil {
			t.Fatal(err)
		}
		want := &margitv1.ReviewCheckResult{
			Context: r.Context, State: state, Id: r.ID, After: after, TargetUrl: r.TargetURL,
			ReporterSubject: ci.Subject, TokenId: ci.TokenID,
		}
		if got.Seq != seq+1 || !proto.Equal(got.Result, want) {
			t.Fatalf("ReportCheck = %v, want %v at seq %d", got, want, seq+1)
		}
		if entry := e.last(); entry.GetActor() != ci.Subject || entry.GetRequestId() != requestID ||
			!proto.Equal(entry.GetReportCheck(), &margitv1.ReportCheck{Commit: e.source, Result: want}) {
			t.Errorf("entry %v, want the report", entry)
		}
		if list := read(); len(list) != 1 || !sameResult(list[0], got) {
			t.Errorf("Checks = %v, want %v", list, got)
		}
		if state == pending {
			e.unchanged("merge", func() {
				if _, err := e.merge(merger(d)); !errors.Is(err, admission.ErrDenied) {
					t.Errorf("Merge during the new run = %v, want ErrDenied", err)
				}
			})
		}
		after = got.Seq
	}
	if got := e.must(e.merge(merger(d))); got.Operation.GetOutcome() != committed || e.side() != e.source {
		t.Errorf("Merge = %v, want the merge", got)
	}
}

func TestReportCheckRefused(t *testing.T) {
	e := newEnv(t)
	git(t, e.src, "", "-c", "user.name=t", "-c", "user.email=t@example.com", "tag", "-a", "-m", "v1", "v1", e.source)
	e.move(wal.Actor{}, nil, "refs/tags/v1", "", git(t, e.src, "", "rev-parse", "v1"))
	first := e.mustSend(e.checkReport(op1, 0, pending))
	other := decide.Target{RepositoryID: "01JF0000000000000000000001", Marker: marker}
	restored := decide.Target{RepositoryID: repoID, Marker: "restored-" + pr1}
	person := caller(bob)
	withAccount, noTime := ci, ci
	withAccount.AccountID, noTime.TokenID = bob.AccountID, "t1"
	next := func(edit func(*wal.CheckReport)) wal.CheckReport {
		r := e.checkReport(op2, first.Seq, passed)
		if edit != nil {
			edit(&r)
		}
		return r
	}
	newCommit := func(oid string) wal.CheckReport {
		return next(func(r *wal.CheckReport) { r.Commit, r.After = oid, 0 })
	}
	for name, tc := range map[string]struct {
		by     decide.Caller
		on     decide.Target
		report wal.CheckReport
		want   error
	}{
		"person":           {person, here, next(nil), decide.ErrNotServiceAccount},
		"account":          {caller(withAccount), here, next(nil), decide.ErrNotServiceAccount},
		"anonymous":        {caller(wal.Actor{}), here, next(nil), decide.ErrNotServiceAccount},
		"token time":       {caller(noTime), here, next(nil), decide.ErrNoIssueTime},
		"other repository": {caller(ci), other, next(nil), decide.ErrOtherRepository},
		"restored marker":  {caller(ci), restored, next(nil), wal.ErrReviewUnavailable},
		"replay, restored": {caller(ci), restored, e.checkReport(op1, 0, pending), wal.ErrReviewUnavailable},

		"commit":      {caller(ci), here, next(func(r *wal.CheckReport) { r.Commit = devRef }), decide.ErrInvalid},
		"context":     {caller(ci), here, next(func(r *wal.CheckReport) { r.Context = "" }), decide.ErrInvalid},
		"state":       {caller(ci), here, next(func(r *wal.CheckReport) { r.State = 9 }), decide.ErrInvalid},
		"ID":          {caller(ci), here, next(func(r *wal.CheckReport) { r.ID = "run-42" }), decide.ErrInvalid},
		"description": {caller(ci), here, next(func(r *wal.CheckReport) { r.Description = strings.Repeat("d", 256) }), decide.ErrInvalid},
		"link":        {caller(ci), here, next(func(r *wal.CheckReport) { r.TargetURL = "ftp://ci.example" }), decide.ErrInvalid},

		"conflict":      {caller(ci), here, e.checkReport(op1, 0, passed), wal.ErrReportConflict},
		"after":         {caller(ci), here, e.checkReport(op2, 0, passed), wal.ErrReportConflict},
		"absent commit": {caller(ci), here, newCommit(strings.Repeat("1", 40)), decide.ErrNoCommit},
		"tree":          {caller(ci), here, newCommit(git(t, e.src, "", "rev-parse", e.source+"^{tree}")), decide.ErrNoCommit},
		"tag":           {caller(ci), here, newCommit(git(t, e.src, "", "rev-parse", "v1")), decide.ErrNoCommit},
	} {
		e.unchanged(name, func() {
			if got, err := e.pod(nil).ReportCheck(t.Context(), tc.by, repoID, tc.on, tc.report); !errors.Is(err, tc.want) || got.Result != nil {
				t.Errorf("%s: %v, %v, want %v", name, got, err, tc.want)
			}
		})
	}
	e.unchanged("no Authorize", func() {
		if _, err := e.pod(nil).ReportCheck(t.Context(), decide.Caller{Actor: ci}, repoID, here, next(nil)); err == nil {
			t.Error("no Authorize: got no error")
		}
	})

	// A commit that no branch reaches any more still takes a result.
	e.move(dave, nil, devRef, e.source, "")
	e.mustSend(next(nil))
	e.leaveGap()
	e.unchanged("gap", func() {
		if _, err := e.send(e.pod(nil), ci, next(nil)); !errors.Is(err, wal.ErrReviewUnavailable) {
			t.Errorf("gap: %v, want ErrReviewUnavailable", err)
		}
	})
}

// Every attempt asks for the scope check before it reads the manifest and before its
// commit, and a recorded result answers only a caller who still has it.
func TestReportCheckReauthorized(t *testing.T) {
	errDenied := errors.New("no access")
	token := ci
	token.TokenID = op4
	for call := 1; call <= 4; call++ {
		for name, tc := range map[string]struct {
			actor wal.Actor
			err   error
			want  error
		}{
			"denied":      {ci, errDenied, errDenied},
			"conflict":    {ci, wal.ErrConflict, wal.ErrConflict},
			"other token": {token, nil, decide.ErrOtherCaller},
		} {
			e := newEnv(t)
			calls, cas := 0, 0
			d := e.pod(func() {
				if cas++; cas == 1 {
					e.move(dave, nil, sideRef, e.base, e.target)
				}
			})
			by := decide.Caller{Actor: ci, Authorize: func(_ context.Context, act authz.Action) (wal.Actor, error) {
				if act != authz.Check {
					t.Errorf("asked for action %d, want Check", act)
				}
				if calls++; calls == call {
					return tc.actor, tc.err
				}
				return ci, nil
			}}
			got, err := d.ReportCheck(t.Context(), by, repoID, here, e.checkReport(op1, 0, passed))
			if !errors.Is(err, tc.want) || got.Result != nil || calls != call || cas != (call-1)/2 || len(e.current()) != 0 {
				t.Errorf("%s at call %d: %v, %v after %d calls and %d CASes, want %v", name, call, got, err, calls, cas, tc.want)
			}
		}
	}

	e := newEnv(t)
	r := e.checkReport(op1, 0, passed)
	e.mustSend(r)
	calls := 0
	got, err := e.pod(nil).ReportCheck(t.Context(), decide.Caller{Actor: ci, Authorize: func(context.Context, authz.Action) (wal.Actor, error) {
		if calls++; calls == 2 {
			return ci, errDenied
		}
		return ci, nil
	}}, repoID, here, r)
	if !errors.Is(err, errDenied) || got.Result != nil {
		t.Errorf("replay without access = %v, %v, want a denial", got, err)
	}
}

// Only a new report needs git and a slot. The recorded result, also for a renewed
// token, and a conflict come from the index.
func TestReportCheckSlot(t *testing.T) {
	e := newEnv(t)
	errFull := errors.New("no slot")
	full := e.pod(nil)
	full.Slot = func(context.Context, func() error) error { return errFull }
	full.Git = nil // A git command outside Slot panics.
	r := e.checkReport(op1, 0, passed)
	e.unchanged("no slot", func() {
		if _, err := e.send(full, ci, r); !errors.Is(err, errFull) {
			t.Errorf("ReportCheck = %v, want the error of Slot", err)
		}
	})
	first := e.mustSend(r)
	renewed := ci
	renewed.TokenID = op4
	e.unchanged("replays", func() {
		for _, by := range []wal.Actor{ci, renewed} {
			if got, err := e.send(full, by, r); err != nil || !sameResult(got, first) {
				t.Errorf("replay = %v, %v, want %v", got, err, first)
			}
		}
		if _, err := e.send(full, ci, e.checkReport(op2, 0, passed)); !errors.Is(err, wal.ErrReportConflict) {
			t.Errorf("late report = %v, want ErrReportConflict", err)
		}
	})
}

// fillChecks gives source n results of checks that no rule requires.
func (e *env) fillChecks(n int) {
	e.t.Helper()
	for i := range n {
		e.report(&margitv1.RequiredCheck{Context: fmt.Sprintf("opt/%03d", i), Reporter: ci.Subject}, e.source, passed)
	}
}

// Another write wins the first CAS, and the retry judges the manifest that won.
func TestReportCheckLostCAS(t *testing.T) {
	report := func(id string, state margitv1.CheckState) func(*env) {
		return func(e *env) { e.mustSend(e.checkReport(id, 0, state)) }
	}
	for name, tc := range map[string]struct {
		setup, rival func(*env)
		want         error
		commits      uint64 // How many there are after the rival's.
	}{
		"other push":        {nil, func(e *env) { e.move(dave, nil, sideRef, e.base, e.target) }, nil, 1},
		"commit's ref gone": {nil, func(e *env) { e.move(dave, nil, devRef, e.source, "") }, nil, 1},
		"same report":       {nil, report(op1, passed), nil, 0},
		"same ID":           {nil, report(op1, failed), wal.ErrReportConflict, 0},
		"newer run":         {nil, report(op2, pending), wal.ErrReportConflict, 0},
		"index has gap":     {nil, (*env).leaveGap, wal.ErrReviewUnavailable, 0},
		"manifest filled":   {nil, func(e *env) { e.fill(50) }, wal.ErrManifestTooLarge, 0},
		"room made":         {func(e *env) { e.fill(400) }, (*env).makeRoom, nil, 1},

		"last optional place taken": {func(e *env) { e.fillChecks(99) }, func(e *env) {
			e.report(&margitv1.RequiredCheck{Context: "lint", Reporter: ci.Subject}, e.source, passed)
		}, wal.ErrTooManyChecks, 0},
		"no longer required": {func(e *env) { e.protect(0, ciCheck); e.fillChecks(100) }, func(e *env) { e.protect(0) }, wal.ErrTooManyChecks, 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if tc.setup != nil {
				tc.setup(e)
			}
			cas, won := 0, uint64(0)
			got, err := e.send(e.pod(func() {
				if cas++; cas == 1 {
					tc.rival(e)
					won = e.snapshot().Manifest.GetSeq()
				}
			}), ci, e.checkReport(op1, 0, passed))
			if !errors.Is(err, tc.want) || errors.Is(err, wal.ErrConflict) || (got.Result != nil) != (tc.want == nil) {
				t.Errorf("got %v, %v, want %v", got, err, tc.want)
			}
			if seq := e.snapshot().Manifest.GetSeq(); won == 0 || seq != won+tc.commits {
				t.Errorf("seq %d, want %d after the rival's %d", seq, won+tc.commits, won)
			}
			if tc.want == nil && !slices.ContainsFunc(e.current(), func(c wal.CheckResult) bool { return sameResult(c, got) }) {
				t.Errorf("%v isn't among the current results", got)
			}
		})
	}
}

// The limit refuses a check until a rule requires it.
func TestReportCheckTooMany(t *testing.T) {
	e := newEnv(t)
	e.fillChecks(100)
	r := e.checkReport(op1, 0, passed)
	e.unchanged("optional", func() {
		if _, err := e.send(e.pod(nil), ci, r); !errors.Is(err, wal.ErrTooManyChecks) {
			t.Errorf("ReportCheck = %v, want ErrTooManyChecks", err)
		}
	})
	e.protect(0, ciCheck)
	e.mustSend(r)
	if n := len(e.current()); n != 101 {
		t.Errorf("%d results, want 101", n)
	}
}

// The CAS lands, its reply is lost and the request ends before the read-back. The same
// report on another pod finds the result, unless a newer run has replaced it.
func TestReportCheckUnknownOutcome(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		e := newEnv(t)
		d := e.pod(nil)
		ctx, cancel := context.WithCancel(t.Context())
		cas := 0
		d.WAL = wal.NewWriter(&casHook{e.s, func() { cas++ }, cancel}, d.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
		e.s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repoID), Times: 1, Fault: fake.DropResponse()})
		r := e.checkReport(op1, 0, pending)
		if got, err := d.ReportCheck(ctx, caller(ci), repoID, here, r); !errors.Is(err, wal.ErrUnknownOutcome) || got.Result != nil || cas != 1 {
			t.Fatalf("got %v, %v after %d CASes, want ErrUnknownOutcome after one", got, err, cas)
		}
		cancel()
		seq := e.snapshot().Manifest.GetSeq()
		var want error
		if replaced {
			e.mustSend(e.checkReport(op2, seq, pending))
			want = wal.ErrReportConflict
		}
		e.unchanged("retry", func() {
			got, err := e.send(e.pod(nil), ci, r)
			if !errors.Is(err, want) || want == nil && got.Seq != seq {
				t.Errorf("retry, replaced %t: %v, %v, want %v or the result at seq %d", replaced, got, err, want, seq)
			}
		})
	}
}

// A write before every CAS ends in ErrConflict after five retries, and an attempt whose
// second authorization takes 60 seconds commits nothing.
func TestReportCheckLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		calls, visibility := 0, []margitv1.Visibility{margitv1.Visibility_VISIBILITY_PUBLIC, margitv1.Visibility_VISIBILITY_PRIVATE}
		d := e.pod(func() {
			if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, repoID, e.snapshot(), visibility[calls%2]); err != nil {
				t.Fatal(err)
			}
			calls++
		})
		r := e.checkReport(op1, 0, passed)
		if _, err := e.send(d, ci, r); !errors.Is(err, wal.ErrConflict) || calls != 6 {
			t.Errorf("ReportCheck = %v after %d attempts, want ErrConflict after 6", err, calls)
		}

		asked := 0
		late := decide.Caller{Actor: ci, Authorize: func(context.Context, authz.Action) (wal.Actor, error) {
			if asked++; asked == 2 {
				time.Sleep(time.Minute)
			}
			return ci, nil
		}}
		e.unchanged("late authorization", func() {
			if _, err := e.pod(nil).ReportCheck(t.Context(), late, repoID, here, r); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("ReportCheck = %v, want a timeout", err)
			}
		})

		// The refused report can be sent again as it was.
		e.mustSend(r)
	})
}

func TestChecksRefused(t *testing.T) {
	e := newEnv(t)
	e.mustSend(e.checkReport(op1, 0, passed))
	m := e.snapshot().Manifest
	e.leaveGap()
	d := e.pod(nil)
	for name, tc := range map[string]struct {
		requested string
		m         *margitv1.Manifest
		commit    string
		want      error
	}{
		"complete":         {repoID, m, e.source, nil},
		"other repository": {"01JF0000000000000000000001", m, e.source, decide.ErrOtherRepository},
		"commit":           {repoID, m, "HEAD", decide.ErrInvalid},
		"gap":              {repoID, e.snapshot().Manifest, e.source, wal.ErrReviewUnavailable},
	} {
		got, err := d.Checks(repoID, tc.requested, tc.m, tc.commit)
		if !errors.Is(err, tc.want) || (got.Marker == marker && len(e.all(got)) == 1) != (tc.want == nil) {
			t.Errorf("%s: %v, %v, want %v", name, got, err, tc.want)
		}
	}
}

func TestCheckCommit(t *testing.T) {
	e := newEnv(t)
	d := e.pod(nil)
	snap := e.snapshot()
	if err := d.CheckCommit(t.Context(), repoID, snap, e.source); err != nil {
		t.Fatal(err)
	}
	if err := d.CheckCommit(t.Context(), repoID, snap, strings.Repeat("a", 40)); !errors.Is(err, decide.ErrNoCommit) {
		t.Fatalf("absent commit: %v", err)
	}
	d.Slot = func(context.Context, func() error) error { return context.DeadlineExceeded }
	if err := d.CheckCommit(t.Context(), repoID, snap, e.source); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slot failure: %v", err)
	}
}
