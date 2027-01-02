package decide_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// confirmer is a pod that commits browser merges. before and after run around each CAS,
// unless they are nil.
func (b *browser) confirmer(before, after func()) decide.Merger {
	d := b.decider()
	d.WAL = wal.NewWriter(&casHook{b.s, before, after}, b.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	return merger(d)
}

func (b *browser) confirm(m decide.Merger, r decide.BrowserMerge) (wal.ReviewReceipt, error) {
	return m.ConfirmMerge(b.t.Context(), b.BrowserAccess, r)
}

// The commit names the person and the credential of the confirmation. Every check passes
// before the first read of the index, and again after git and before the CAS. A second
// send gets the receipt although the rules would refuse the merge by then.
func TestConfirmMerge(t *testing.T) {
	b := newMergeBrowser(t)
	b.protect(1, ciCheck)
	b.approveMerge(dave, op2)
	b.report(ciCheck, b.source, passed)
	want := b.bobsBinding(nil)
	r := b.confirmation(want)
	b.steps = nil
	first := b.must(b.confirm(b.confirmer(func() { b.step("cas") }, nil), r))
	if first.Operation.GetOutcome() != committed || !proto.Equal(first.Operation.GetMerge(), want) || b.side() != b.source {
		t.Fatalf("receipt %v with side at %s, want the merge", first, b.side())
	}
	if e := b.last(); e.GetSeq() != first.Seq || e.GetActor() != b.bob.Subject || e.GetActorAccountId() != b.bob.AccountID || e.GetActorTokenId() != b.bob.TokenID {
		t.Errorf("entry %v, want one by bob with the token ID of the confirmation", e)
	}

	checks := []string{"forge", "revocations", "account", "manifest", "Read", "Write", "ReadSelf"}
	steps := slices.DeleteFunc(slices.Clone(b.steps), func(s string) bool { return s == "name" })
	if len(steps) < len(checks) || !slices.Equal(steps[:len(checks)], checks) {
		t.Errorf("steps %v, want %v first", steps, checks)
	}
	cas := slices.Index(steps, "cas")
	git := cas - 1
	for git >= 0 && steps[git] != "git" {
		git--
	}
	if git < 0 || !slices.Equal(slices.DeleteFunc(slices.Clone(steps[git+1:cas]), func(s string) bool { return s == "index" }), checks) {
		t.Errorf("steps %v, want every check between git and the CAS", steps)
	}

	b.withdrawDave(op3)
	b.protect(2, ciCheck)
	b.move(carol, nil, devRef, b.source, "")
	b.unchanged("replay", func() {
		if got, err := b.confirm(b.confirmer(nil, nil), r); err != nil || !equal(got, first) {
			t.Errorf("again: %v, %v, want %v", got, err, first)
		}
		b.denied[authz.Write] = true
		if got, err := b.confirm(b.confirmer(nil, nil), r); !errors.Is(err, decide.ErrNoAccess) || got.Operation != nil {
			t.Errorf("without Write: %v, %v, want ErrNoAccess and no receipt", got, err)
		}
	})
}

// withdrawDave withdraws dave's approval of the second pull request.
func (b *browser) withdrawDave(op string) {
	b.t.Helper()
	w := withdrawal(op, dave)
	w.PullRequestId, w.VersionId = pr2, v2
	b.must(b.withdraw(b.pod(nil), dave, w))
}

// A merge that the page would refuse commits nothing, and the reason is the same.
func TestConfirmMergeRefused(t *testing.T) {
	refused, denied := reviewindex.ErrMergeRefused, admission.ErrDenied
	for name, tc := range map[string]struct {
		setup func(*browser)
		bind  func(*margitv1.MergeBinding)
		edit  func(*browser, *decide.Merger, *decide.BrowserMerge)
		want  error
	}{
		"no approval":        {setup: func(b *browser) { b.protect(1) }, want: denied},
		"approval withdrawn": {setup: func(b *browser) { b.protect(1); b.approveMerge(dave, op2); b.withdrawDave(op3) }, want: denied},
		"unattributed commit": {setup: func(b *browser) {
			b.protect(1)
			b.move(wal.Actor{}, []string{b.source}, "refs/heads/copy", "", b.source)
		}, want: refused},
		"failed check": {setup: func(b *browser) { b.protect(0, ciCheck); b.report(ciCheck, b.source, failed) }, want: denied},
		"admission": {edit: func(_ *browser, m *decide.Merger, _ *decide.BrowserMerge) {
			m.Admit = policy.New(authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
				return false, nil
			}))
		}, want: denied},
		"source moved": {setup: func(b *browser) { b.move(carol, nil, devRef, b.source, b.base) }, want: refused},
		"target moved": {setup: func(b *browser) { b.move(carol, nil, sideRef, b.base, b.target) }, want: refused},
		"source moved back": {setup: func(b *browser) {
			b.move(carol, nil, devRef, b.source, b.base)
			b.move(carol, nil, devRef, b.base, b.source)
		}, want: refused},
		"other account": {bind: func(mb *margitv1.MergeBinding) { mb.ActorAccountId = alice.AccountID }, want: decide.ErrOtherMerge},
		"other login":   {bind: func(mb *margitv1.MergeBinding) { mb.ActorSubject = alice.Subject }, want: decide.ErrOtherMerge},
		"other marker":  {bind: func(mb *margitv1.MergeBinding) { mb.Marker = "initial-" + pr1 }, want: decide.ErrOtherMerge},
		"other source":  {bind: func(mb *margitv1.MergeBinding) { mb.SourceRef = []byte(mainRef) }, want: decide.ErrOtherMerge},
		"other target":  {bind: func(mb *margitv1.MergeBinding) { mb.TargetRef = []byte(mainRef) }, want: decide.ErrOtherMerge},
		"other commit":  {bind: func(mb *margitv1.MergeBinding) { mb.SourceOid = mb.GetTargetOid() }, want: decide.ErrOtherMerge},
		"other operation": {edit: func(_ *browser, _ *decide.Merger, r *decide.BrowserMerge) {
			r.Ticket.OperationId = op4
		}, want: decide.ErrOtherMerge},
		"other digest": {edit: func(_ *browser, _ *decide.Merger, r *decide.BrowserMerge) {
			r.Ticket.RequestDigest[0] ^= 1
		}, want: decide.ErrOtherMerge},
		"operation reused": {setup: func(b *browser) {
			b.must(b.pod(nil).CancelMerge(b.t.Context(), forge(), requestID, repoID, b.binding(nil)))
		}, want: wal.ErrOperationReused},
		"unregistered": {edit: func(_ *browser, _ *decide.Merger, r *decide.BrowserMerge) {
			r.Ticket.VersionId = v1
		}, want: register.ErrNotRegistered},
		"no deadline": {edit: func(_ *browser, _ *decide.Merger, r *decide.BrowserMerge) {
			r.Ticket.Deadline = nil
		}, want: authn.ErrUnauthenticated},
		"index has gap": {setup: func(b *browser) { b.leaveGap() }, want: wal.ErrReviewUnavailable},

		// A mistake in the pod's wiring.
		"no forge check": {edit: func(_ *browser, _ *decide.Merger, r *decide.BrowserMerge) { r.Covers = nil }},
		"no ref checker": {edit: func(_ *browser, m *decide.Merger, _ *decide.BrowserMerge) { m.Refs = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newMergeBrowser(t)
			if tc.setup != nil {
				tc.setup(b)
			}
			m, r := b.confirmer(nil, nil), b.confirmation(b.bobsBinding(tc.bind))
			if tc.edit != nil {
				tc.edit(b, &m, &r)
			}
			b.unchanged(name, func() {
				got, err := b.confirm(m, r)
				if err == nil || tc.want != nil && !errors.Is(err, tc.want) || got.Operation != nil {
					t.Errorf("ConfirmMerge = %v, %v, want %v", got, err, tc.want)
				}
			})
		})
	}
}

// A patch of 1 MiB can be merged. One byte more, or text in another encoding, can't, also
// if the person writes the form by hand. A receipt comes first.
func TestConfirmMergePatch(t *testing.T) {
	const limit = 1 << 20
	for name, tc := range map[string]struct {
		size int
		want error
	}{
		"at the limit":   {limit, nil},
		"over the limit": {limit + 1, decide.ErrPatchNotShown},
		"not UTF-8":      {0, decide.ErrPatchNotShown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBrowser(t)
			text := "caf\xe9\n"
			if tc.size > 0 {
				// The headers have the same length for every one-line file.
				header := len(git(t, b.src, "", "diff", b.base, b.commit(b.base, file("f", "x\n")))) - len("x")
				text = strings.Repeat("x", tc.size-header-len("\n")) + "\n"
			}
			source := b.commit(b.base, file("f", text))
			b.propose(b.base, b.base, source)
			mb := b.bobsBinding(func(mb *margitv1.MergeBinding) { mb.SourceOid = source })
			cas := 0
			m, r := b.confirmer(func() { cas++ }, nil), b.confirmation(mb)
			got, err := b.confirm(m, r)
			if tc.want == nil {
				if err != nil || got.Operation.GetOutcome() != committed || b.side() != source {
					t.Errorf("ConfirmMerge = %v, %v, want the merge", got, err)
				}
				return
			}
			if !errors.Is(err, tc.want) || cas != 0 {
				t.Errorf("ConfirmMerge = %v, %v after %d CASes, want %v and none", got, err, cas, tc.want)
			}

			first := b.must(merger(b.pod(nil)).Merge(t.Context(), mergeBy(b.bob, mb)))
			if again, err := b.confirm(m, r); err != nil || !equal(again, first) {
				t.Errorf("ConfirmMerge = %v, %v after the merge, want %v", again, err, first)
			}
		})
	}
}

// Whoever loses access while git runs commits nothing. The deadline is exclusive.
func TestConfirmMergeAccess(t *testing.T) {
	for name, tc := range map[string]struct {
		lose func(*browser, *decide.BrowserMerge)
		want error
	}{
		"Write":     {func(b *browser, _ *decide.BrowserMerge) { b.denied[authz.Write] = true }, decide.ErrNoAccess},
		"suspended": {func(b *browser, _ *decide.BrowserMerge) { b.d.suspend(b.bob) }, decide.ErrAccountRefused},
		"forge":     {func(b *browser, _ *decide.BrowserMerge) { b.uncovered = true }, decide.ErrNoAccess},
		"just before the deadline": {func(b *browser, r *decide.BrowserMerge) {
			b.Now = func() time.Time { return r.Ticket.GetDeadline().AsTime().Add(-time.Nanosecond) }
		}, nil},
		"at the deadline": {func(b *browser, r *decide.BrowserMerge) {
			b.Now = func() time.Time { return r.Ticket.GetDeadline().AsTime() }
		}, authn.ErrUnauthenticated},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newMergeBrowser(t)
			r := b.confirmation(b.bobsBinding(nil))

			// ConfirmMerge has a copy of the BrowserAccess, so its clock has to ask for b's.
			access := b.BrowserAccess
			access.Now = func() time.Time { return b.Now() }
			lost, cas := false, 0
			b.on = func(s string) {
				if s == "git" && !lost {
					lost = true
					tc.lose(b, &r)
				}
			}
			_, err := b.confirmer(func() { cas++ }, nil).ConfirmMerge(t.Context(), access, r)
			if !errors.Is(err, tc.want) || !lost || (cas == 1) != (tc.want == nil) {
				t.Errorf("%v after %d CASes, want %v", err, cas, tc.want)
			}
		})
	}
}

// Another commit wins the first CAS, and the retry makes every check again on the newer
// manifest.
func TestConfirmMergeLostCAS(t *testing.T) {
	refused, denied := reviewindex.ErrMergeRefused, admission.ErrDenied
	other := func(b *browser) { b.move(dave, nil, mainRef, b.target, b.base) }
	for name, tc := range map[string]struct {
		rival   func(*browser)
		want    error
		outcome margitv1.ReviewOutcome
		cas     int
	}{
		"other ref":         {func(b *browser) { other(b) }, nil, committed, 2},
		"Read":              {func(b *browser) { other(b); b.denied[authz.Read] = true }, decide.ErrNoAccess, 0, 1},
		"Write":             {func(b *browser) { other(b); b.denied[authz.Write] = true }, decide.ErrNoAccess, 0, 1},
		"ReadSelf":          {func(b *browser) { other(b); b.denied[authz.ReadSelf] = true }, decide.ErrNoAccess, 0, 1},
		"suspended":         {func(b *browser) { other(b); b.d.suspend(b.bob) }, decide.ErrAccountRefused, 0, 1},
		"deadline":          {func(b *browser) { other(b); b.late = 15 * time.Minute }, authn.ErrUnauthenticated, 0, 1},
		"forge":             {func(b *browser) { other(b); b.uncovered = true }, decide.ErrNoAccess, 0, 1},
		"withdrawn":         {func(b *browser) { b.withdrawDave(op3) }, denied, 0, 1},
		"policy needs more": {func(b *browser) { b.protect(2, ciCheck) }, denied, 0, 1},
		"check failed":      {func(b *browser) { b.report(ciCheck, b.source, failed) }, denied, 0, 1},
		"source moved":      {func(b *browser) { b.move(dave, nil, devRef, b.source, b.base) }, refused, 0, 1},
		"index has gap":     {func(b *browser) { b.leaveGap() }, wal.ErrReviewUnavailable, 0, 1},
		"manifest filled":   {func(b *browser) { b.fill(50) }, wal.ErrManifestTooLarge, 0, 1},
		"canceled": {func(b *browser) {
			b.must(b.pod(nil).CancelMerge(b.t.Context(), forge(), requestID, repoID, b.bobsBinding(nil)))
		}, nil, canceled, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newMergeBrowser(t)
			b.protect(1, ciCheck)
			b.approveMerge(dave, op2)
			b.report(ciCheck, b.source, passed)
			r := b.confirmation(b.bobsBinding(nil))
			cas := 0
			m := b.confirmer(func() {
				if cas++; cas == 1 {
					tc.rival(b)
				}
			}, nil)
			got, err := b.confirm(m, r)
			if !errors.Is(err, tc.want) || errors.Is(err, wal.ErrConflict) || got.Operation.GetOutcome() != tc.outcome || cas != tc.cas {
				t.Errorf("%v, %v after %d CASes, want outcome %v and %v after %d", got, err, cas, tc.outcome, tc.want, tc.cas)
			}
			if side := b.side(); side != b.sideAfter(tc.outcome) {
				t.Errorf("side at %s with outcome %v", side, tc.outcome)
			}
		})
	}
}

// A merge sent before the deadline can land after it. Recovery must use the
// receipt even when cancellation overtakes the in-flight CAS (ADR 0092).
func TestConfirmMergeInFlightAtDeadline(t *testing.T) {
	for name, want := range map[string]margitv1.ReviewOutcome{"merge first": committed, "cancel first": canceled} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newMergeBrowser(t)
			binding := b.bobsBinding(nil)
			r := b.confirmation(binding)
			deadline := r.Ticket.GetDeadline().AsTime()
			now := deadline.Add(-time.Nanosecond)
			b.Now = func() time.Time { return now }
			seq := b.snapshot().Manifest.GetSeq()
			cancel := func() wal.ReviewReceipt {
				return b.must(b.pod(nil).CancelMerge(t.Context(), forge(), requestID, repoID, binding))
			}

			var first wal.ReviewReceipt
			attempts := 0
			m := b.confirmer(func() {
				attempts++
				now = deadline.Add(time.Nanosecond)
				if want == canceled {
					first = cancel()
				}
			}, nil)
			got, err := b.confirm(m, r)
			if want == canceled {
				// The failed CAS needs a fresh attempt, which the expired ticket rules out.
				if !errors.Is(err, authn.ErrUnauthenticated) || got.Operation != nil {
					t.Fatalf("ConfirmMerge = %v, %v, want expiry without a receipt", got, err)
				}
			} else {
				first = b.must(got, err)
			}
			if attempts != 1 || first.Seq != seq+1 || first.Operation.GetOutcome() != want || !proto.Equal(first.Operation.GetMerge(), binding) {
				t.Fatalf("after %d merge CASes got %v, want one attempt and %v at seq %d", attempts, first, want, seq+1)
			}
			if again := cancel(); !equal(again, first) {
				t.Errorf("recovery got %v, want %v", again, first)
			}
			if got := b.snapshot().Manifest.GetSeq(); got != seq+1 {
				t.Errorf("manifest at seq %d, want %d", got, seq+1)
			}
			if side := b.side(); side != b.sideAfter(want) {
				t.Errorf("side at %s with outcome %v", side, want)
			}
		})
	}
}

// A check that fails with ErrMergeEnded is not a receipt, so nothing commits and the page
// doesn't say that the merge has ended.
func TestConfirmMergeEndedWithoutReceipt(t *testing.T) {
	for name, edit := range map[string]func(*decide.Merger){
		"admission": func(m *decide.Merger) {
			m.Admit = policy.New(authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
				return false, decide.ErrMergeEnded
			}))
		},
		"approvals": func(m *decide.Merger) {
			m.CountApprovals = func(context.Context, reviewindex.MergeReview) (int, error) { return 0, decide.ErrMergeEnded }
		},
		"git slot": func(m *decide.Merger) {
			m.Decider.Slot = func(context.Context, func() error) error { return decide.ErrMergeEnded }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newMergeBrowser(t)
			b.protect(1)
			cas := 0
			m, r := b.confirmer(func() { cas++ }, nil), b.confirmation(b.bobsBinding(nil))
			edit(&m)
			b.unchanged(name, func() {
				if got, err := b.confirm(m, r); !errors.Is(err, decide.ErrMergeEnded) || got.Operation != nil || cas != 0 {
					t.Errorf("ConfirmMerge = %v, %v after %d CASes, want the error of the check and none", got, err, cas)
				}
			})
			if page, err := b.mergePage(m, r); !errors.Is(err, decide.ErrMergeEnded) || page.Refusal != nil || page.Binding != nil {
				t.Errorf("page %+v, %v, want only the error of the check", page, err)
			}
		})
	}
}

// A change of the caller's request after ConfirmMerge has started has no effect, even if
// the changed ticket is one that the forge could have got.
func TestConfirmMergeFrozen(t *testing.T) {
	// otherOperation turns the ticket into a valid one for the same merge under op4.
	otherOperation := func(b *browser, r *decide.BrowserMerge) {
		next := b.bobsBinding(func(mb *margitv1.MergeBinding) { mb.OperationId = op4 })
		r.Ticket.OperationId = next.GetOperationId()
		copy(r.Ticket.GetRequestDigest(), next.GetRequestDigest())
	}
	cancel := func(b *browser) {
		b.must(b.pod(nil).CancelMerge(b.t.Context(), forge(), requestID, repoID, b.bobsBinding(nil)))
	}
	other := func(b *browser) { b.move(dave, nil, mainRef, b.target, b.base) }
	for name, tc := range map[string]struct {
		// git runs at the first git command, and cas before the first CAS.
		git, cas func(*browser, *decide.BrowserMerge)
		want     error
		outcome  margitv1.ReviewOutcome
	}{
		"operation after a cancellation": {cas: func(b *browser, r *decide.BrowserMerge) {
			cancel(b)
			otherOperation(b, r)
		}, outcome: canceled},
		"operation after a lost CAS": {cas: func(b *browser, r *decide.BrowserMerge) {
			other(b)
			otherOperation(b, r)
		}, outcome: committed},
		"operation during git": {git: otherOperation, outcome: committed},
		"deadline during git": {git: func(b *browser, r *decide.BrowserMerge) {
			b.late = 15 * time.Minute
			r.Ticket.Deadline.Seconds += 3600
		}, want: authn.ErrUnauthenticated},
		"scopes": {cas: func(b *browser, r *decide.BrowserMerge) {
			other(b)
			r.Principal.Scopes[0] = "acme/other:write"
		}, outcome: committed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newMergeBrowser(t)
			want := b.bobsBinding(nil)

			// The ticket shares the digest with its binding, and a case changes it in place.
			r := b.confirmation(proto.CloneOf(want))
			inGit, cas := false, 0
			b.on = func(s string) {
				if s == "git" && !inGit {
					inGit = true
					if tc.git != nil {
						tc.git(b, &r)
					}
				}
			}
			got, err := b.confirm(b.confirmer(func() {
				if cas++; cas == 1 && tc.cas != nil {
					tc.cas(b, &r)
				}
			}, nil), r)
			if !errors.Is(err, tc.want) || got.Operation.GetOutcome() != tc.outcome || !inGit {
				t.Fatalf("ConfirmMerge = %v, %v, want outcome %v and %v", got, err, tc.outcome, tc.want)
			}
			if tc.want == nil && !proto.Equal(got.Operation.GetMerge(), want) {
				t.Errorf("receipt of %v, want %v", got.Operation.GetMerge(), want)
			}
			if side := b.side(); side != b.sideAfter(tc.outcome) {
				t.Errorf("side at %s with outcome %v", side, tc.outcome)
			}
		})
	}
}

// The CAS lands and its reply is lost. The outcome is unknown, and the same confirmation
// then finds the receipt.
func TestConfirmMergeUnknownOutcome(t *testing.T) {
	b := newMergeBrowser(t)
	r := b.confirmation(b.bobsBinding(nil))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repoID), Times: 1, Fault: fake.DropResponse()})
	if got, err := b.confirmer(nil, cancel).ConfirmMerge(ctx, b.BrowserAccess, r); !errors.Is(err, wal.ErrUnknownOutcome) || got.Operation != nil {
		t.Fatalf("ConfirmMerge = %v, %v, want ErrUnknownOutcome", got, err)
	}
	seq := b.snapshot().Manifest.GetSeq()
	b.unchanged("again", func() {
		if got, err := b.confirm(b.confirmer(nil, nil), r); err != nil || got.Seq != seq || got.Operation.GetOutcome() != committed {
			t.Errorf("ConfirmMerge = %v, %v, want the receipt at seq %d", got, err, seq)
		}
	})
}

// The registration, the checks, the writer and the retry read each review node once.
func TestConfirmMergeReadsNodesOnce(t *testing.T) {
	b := newMergeBrowser(t)
	b.protect(1, ciCheck)
	b.approveMerge(dave, op2)
	b.report(ciCheck, b.source, passed)
	gets := &countedGets{Getter: b.s, gets: map[string]int{}}
	cas := 0
	d := b.decider()
	d.Guard = wal.NewGuard(gets, signingtest.Verifier(t, fake.New(time.Now)))
	d.WAL = wal.NewWriter(&casHook{b.s, func() {
		if cas++; cas == 1 {
			b.move(dave, nil, mainRef, b.target, b.base)
		}
	}, nil}, d.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	d.Cache = cache.New(t.TempDir(), b.s, d.Guard, cache.Options{})
	b.must(b.confirm(merger(d), b.confirmation(b.bobsBinding(nil))))
	if cas != 2 || len(gets.gets) < 2 {
		t.Fatalf("%d CASes and %d nodes, want 2 and a root for each", cas, len(gets.gets))
	}
	for key, n := range gets.gets {
		if n != 1 {
			t.Errorf("read %s %d times, want once", key, n)
		}
	}
}
