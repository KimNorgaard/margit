package decide_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// newMergeBrowser is newBrowser with alice's second pull request, which bob merges.
func newMergeBrowser(t *testing.T) *browser {
	t.Helper()
	b := newBrowser(t)
	b.openSide(alice)
	return b
}

// bobsBinding is bob's merge of the second pull request, changed by edit.
func (b *browser) bobsBinding(edit func(*margitv1.MergeBinding)) *margitv1.MergeBinding {
	return b.binding(func(mb *margitv1.MergeBinding) {
		mb.ActorAccountId, mb.ActorSubject = b.bob.AccountID, b.bob.Subject
		if edit != nil {
			edit(mb)
		}
	})
}

// confirmation is bob's sign-in with the ticket that the forge got for mb.
func (b *browser) confirmation(mb *margitv1.MergeBinding) decide.BrowserMerge {
	return decide.BrowserMerge{
		Principal: principal(b.bob),
		Ticket: &margitv1.MergeTicket{
			SchemaVersion: 1, Org: "acme", Repo: "app", RepoId: mb.GetRepoId(),
			PullRequestId: mb.GetPullRequestId(), VersionId: mb.GetVersionId(), OperationId: mb.GetOperationId(),
			ForgeClientId: mb.GetForgeClientId(), RequestDigest: mb.GetRequestDigest(),
			Deadline: timestamppb.New(time.Now().Add(15 * time.Minute)),
		},
		Covers: func(id, repo string) bool {
			b.step("forge")
			return id == client && repo == repoID && !b.uncovered
		},
	}
}

func (b *browser) mergePage(m decide.Merger, r decide.BrowserMerge) (decide.MergePage, error) {
	return m.MergePage(b.t.Context(), b.BrowserAccess, r)
}

func (b *browser) mustMergePage(mb *margitv1.MergeBinding) decide.MergePage {
	b.t.Helper()
	page, err := b.mergePage(merger(b.decider()), b.confirmation(mb))
	if err != nil {
		b.t.Fatal(err)
	}
	return page
}

// The binding comes from storage's own records, and storage takes it back as a merge.
// Every check passes before the first read of the index, and again after the last.
func TestMergePage(t *testing.T) {
	b := newMergeBrowser(t)
	b.protect(1, ciCheck)
	b.approveMerge(dave, op2)
	b.report(ciCheck, b.source, passed)
	want := b.bobsBinding(nil)
	var page decide.MergePage
	b.unchanged("page", func() { page = b.mustMergePage(want) })
	if page.Refusal != nil || page.By != b.bob || page.Patch == nil || !proto.Equal(page.Binding, want) {
		t.Fatalf("page %+v, want bob and %v", page, want)
	}
	checks := []string{"forge", "revocations", "account", "manifest", "Read", "Write", "ReadSelf"}
	first, last := slices.Index(b.steps, "index"), len(b.steps)-len(checks)
	if got := slices.DeleteFunc(slices.Clone(b.steps[:first]), func(s string) bool { return s == "name" }); !slices.Equal(got[:min(len(got), len(checks))], checks) {
		t.Errorf("steps %v before the first read of the index, want %v", got, checks)
	}
	if !slices.Equal(b.steps[last:], checks) || !slices.Contains(b.steps[first:last], "git") {
		t.Errorf("steps %v, want git and then every check again", b.steps)
	}

	got := b.must(merger(b.pod(nil)).Merge(t.Context(), mergeBy(b.bob, page.Binding)))
	if got.Operation.GetOutcome() != committed || b.side() != b.source {
		t.Fatalf("Merge = %v with side at %s, want the merge", got, b.side())
	}
	if page := b.mustMergePage(want); !errors.Is(page.Refusal, decide.ErrMergeEnded) || page.Patch != nil {
		t.Errorf("page %+v after the merge, want ErrMergeEnded and no patch", page)
	}
}

// The opener, whoever introduced the commits and a reviewer whose approval counts can all
// merge. The rules of an approval don't apply.
func TestMergePageAnyone(t *testing.T) {
	for name, setup := range map[string]func(*browser){
		"opener": func(b *browser) { b.openSide(b.bob); b.approveMerge(dave, op2) },
		"introducer": func(b *browser) {
			b.openSide(alice)
			b.move(b.bob, []string{b.source}, "refs/heads/copy", "", b.source)
			b.approveMerge(dave, op2)
		},
		"reviewer": func(b *browser) { b.openSide(alice); b.approveMerge(b.bob, op2) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBrowser(t)
			setup(b)
			b.protect(1)
			if page := b.mustMergePage(b.bobsBinding(nil)); page.Refusal != nil || page.Patch == nil {
				t.Errorf("page %+v, want no refusal", page)
			}
		})
	}
}

// A merge that a rule refuses gets a page with the registered values and the same reason
// as the merge itself.
func TestMergePageRefused(t *testing.T) {
	refused, denied := reviewindex.ErrMergeRefused, admission.ErrDenied
	for name, tc := range map[string]struct {
		change func(*browser)
		edit   func(*browser, *margitv1.MergeBinding)
		want   error
		reason string

		// moved says that a branch isn't at the registered commit.
		moved bool
	}{
		"no approval":       {change: func(b *browser) { b.protect(1) }, want: denied, reason: "requires 1 approvals, and 0 count"},
		"too few approvals": {change: func(b *browser) { b.protect(2); b.approveMerge(dave, op2) }, want: denied, reason: "and 1 count"},
		"unattributed commit": {change: func(b *browser) {
			b.protect(1)
			b.move(wal.Actor{}, []string{b.source}, "refs/heads/copy", "", b.source)
		}, want: refused, reason: "introducer of a proposed commit is unknown"},
		"no check": {change: func(b *browser) { b.protect(0, ciCheck) }, want: denied, reason: "ci/build"},
		"failed check": {change: func(b *browser) {
			b.protect(0, ciCheck)
			b.report(ciCheck, b.source, passed)
			b.report(ciCheck, b.source, failed)
		}, want: denied, reason: "ci/build"},
		"check by another reporter": {change: func(b *browser) {
			b.protect(0, ciCheck)
			b.report(&margitv1.RequiredCheck{Context: ciCheck.GetContext(), Reporter: "serviceaccount:dev"}, b.source, passed)
		}, want: denied, reason: "ci/build"},
		"source gone":  {change: func(b *browser) { b.move(carol, nil, devRef, b.source, "") }, want: refused, reason: "source branch", moved: true},
		"target moved": {change: func(b *browser) { b.move(carol, nil, sideRef, b.base, b.target) }, want: refused, reason: "target branch", moved: true},
		"source moved back": {change: func(b *browser) {
			b.move(carol, nil, devRef, b.source, b.base)
			b.move(carol, nil, devRef, b.base, b.source)
		}, want: refused, reason: "stale"},
		"not a fast-forward": {edit: func(b *browser, mb *margitv1.MergeBinding) {
			mb.PullRequestId, mb.VersionId, mb.TargetRef, mb.TargetOid = pr1, v1, []byte(mainRef), b.target
		}, want: refused, reason: "fast-forward"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newMergeBrowser(t)
			if tc.change != nil {
				tc.change(b)
			}
			mb := b.bobsBinding(func(mb *margitv1.MergeBinding) {
				if tc.edit != nil {
					tc.edit(b, mb)
				}
			})
			page := b.mustMergePage(mb)
			if !errors.Is(page.Refusal, tc.want) || !strings.Contains(page.Refusal.Error(), tc.reason) {
				t.Errorf("refusal %v, want %v with %q", page.Refusal, tc.want, tc.reason)
			}
			if !proto.Equal(page.Binding, mb) || (page.Patch == nil) != tc.moved {
				t.Errorf("binding %v and patch %+v, want %v and a patch unless a branch moved", page.Binding, page.Patch, mb)
			}
			if _, err := merger(b.pod(nil)).Merge(t.Context(), mergeBy(b.bob, mb)); !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("Merge = %v, want the reason of the page", err)
			}
		})
	}
}

// The digest covers every value that the ticket leaves out, so a merge for another person
// or version never gets a form, whatever else would refuse it.
func TestMergePageOtherMerge(t *testing.T) {
	for name, edit := range map[string]func(*margitv1.MergeBinding){
		"account":    func(mb *margitv1.MergeBinding) { mb.ActorAccountId = alice.AccountID },
		"subject":    func(mb *margitv1.MergeBinding) { mb.ActorSubject = alice.Subject },
		"marker":     func(mb *margitv1.MergeBinding) { mb.Marker = "initial-" + pr1 },
		"source ref": func(mb *margitv1.MergeBinding) { mb.SourceRef = []byte(fillRef) },
		"target ref": func(mb *margitv1.MergeBinding) { mb.TargetRef = []byte(mainRef) },
		"source":     func(mb *margitv1.MergeBinding) { mb.SourceOid = mb.GetTargetOid() },
		"target":     func(mb *margitv1.MergeBinding) { mb.TargetOid = mb.GetSourceOid() },
		"merge base": func(mb *margitv1.MergeBinding) { mb.MergeBase = mb.GetSourceOid() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newMergeBrowser(t)
			b.protect(1)
			page := b.mustMergePage(b.bobsBinding(edit))
			if !errors.Is(page.Refusal, decide.ErrOtherMerge) || page.By != b.bob || page.Binding.GetSourceOid() != b.source || page.Binding.GetTargetOid() != b.base {
				t.Errorf("page %+v, want ErrOtherMerge with the registered values", page)
			}
		})
	}

	// The ticket's own values are covered too.
	for name, edit := range map[string]func(*margitv1.MergeTicket){
		"operation": func(mt *margitv1.MergeTicket) { mt.OperationId = op4 },
		"version":   func(mt *margitv1.MergeTicket) { mt.PullRequestId, mt.VersionId = pr1, v1 },
		"digest":    func(mt *margitv1.MergeTicket) { mt.RequestDigest[0] ^= 1 },
		"no digest": func(mt *margitv1.MergeTicket) { mt.RequestDigest = nil },
	} {
		t.Run("ticket "+name, func(t *testing.T) {
			t.Parallel()
			b := newMergeBrowser(t)
			r := b.confirmation(b.bobsBinding(nil))
			edit(r.Ticket)
			if page, err := b.mergePage(merger(b.decider()), r); err != nil || !errors.Is(page.Refusal, decide.ErrOtherMerge) {
				t.Errorf("page %+v, %v, want ErrOtherMerge", page, err)
			}
		})
	}
}

// A canceled merge leaves both branches where they were, and only its receipt shows that
// it has ended.
func TestMergePageCanceled(t *testing.T) {
	b := newMergeBrowser(t)
	mb := b.bobsBinding(nil)
	b.must(b.pod(nil).CancelMerge(t.Context(), forge(), requestID, repoID, mb))
	if page := b.mustMergePage(mb); !errors.Is(page.Refusal, decide.ErrMergeEnded) || page.Patch == nil {
		t.Errorf("page %+v, want ErrMergeEnded", page)
	}
}

// A receipt of another merge under the same operation ID says nothing about how this one
// ended, and the merge itself gets the same conflict.
func TestMergePageOperationReused(t *testing.T) {
	first := func(b *browser) *margitv1.MergeBinding {
		return b.bobsBinding(func(mb *margitv1.MergeBinding) {
			mb.PullRequestId, mb.VersionId, mb.TargetRef, mb.TargetOid = pr1, v1, []byte(mainRef), b.target
		})
	}
	for name, tc := range map[string]struct {
		settle func(*browser)

		// moved says that a branch isn't at the registered commit.
		moved bool
	}{
		"canceled": {settle: func(b *browser) {
			b.must(b.pod(nil).CancelMerge(t.Context(), forge(), requestID, repoID, first(b)))
		}},
		"committed": {settle: func(b *browser) {
			b.must(merger(b.pod(nil)).Merge(t.Context(), mergeBy(alice, b.binding(nil))))
		}, moved: true},
	} {
		t.Run(name, func(t *testing.T) {
			b := newMergeBrowser(t)
			tc.settle(b)
			mb := b.bobsBinding(nil)
			page := b.mustMergePage(mb)
			if !errors.Is(page.Refusal, wal.ErrOperationReused) || errors.Is(page.Refusal, decide.ErrMergeEnded) {
				t.Errorf("refusal %v, want ErrOperationReused", page.Refusal)
			}
			if !proto.Equal(page.Binding, mb) || (page.Patch == nil) != tc.moved {
				t.Errorf("binding %v and patch %+v, want %v and a patch unless a branch moved", page.Binding, page.Patch, mb)
			}
			if _, err := merger(b.pod(nil)).Merge(t.Context(), mergeBy(b.bob, mb)); !errors.Is(err, wal.ErrOperationReused) {
				t.Errorf("Merge = %v, want ErrOperationReused", err)
			}
		})
	}
}

func TestMergePageAdmission(t *testing.T) {
	b := newMergeBrowser(t)
	m := merger(b.decider())
	m.Admit = policy.New(authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
		return false, nil
	}))
	if page, err := b.mergePage(m, b.confirmation(b.bobsBinding(nil))); err != nil || !errors.Is(page.Refusal, admission.ErrDenied) {
		t.Errorf("page %+v, %v, want ErrDenied", page, err)
	}
}

// Admission checks the account of the person who acts, on every way to merge. Only Merge
// takes an organization ID.
func TestMergeAdmissionIDs(t *testing.T) {
	const orgID = "01ARYZ6S41TSV4RRFFQ69G5FR6"
	for name, tc := range map[string]struct {
		orgID string
		send  func(*browser, decide.Merger) error
	}{
		"merge": {orgID, func(b *browser, m decide.Merger) error {
			r := mergeBy(b.bob, b.bobsBinding(nil))
			r.OrgID = orgID
			_, err := m.Merge(b.t.Context(), r)
			return err
		}},
		"page": {"", func(b *browser, m decide.Merger) error {
			page, err := b.mergePage(m, b.confirmation(b.bobsBinding(nil)))
			return errors.Join(err, page.Refusal)
		}},
		"confirm": {"", func(b *browser, m decide.Merger) error {
			_, err := b.confirm(m, b.confirmation(b.bobsBinding(nil)))
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newMergeBrowser(t)
			m, checks := merger(b.decider()), 0
			m.Admit = policy.New(authz.Func(func(_ context.Context, _ authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
				checks++
				want := authz.Resource{Org: "acme", Repo: "app", OrgID: tc.orgID, RepoID: repoID}
				if accountID != b.bob.AccountID || act != authz.Write || res != want {
					t.Errorf("checked account %q, action %d on %+v, want %q and Write on %+v", accountID, act, res, b.bob.AccountID, want)
				}
				return false, nil
			}))
			if err := tc.send(b, m); !errors.Is(err, admission.ErrDenied) || checks != 1 {
				t.Errorf("got %v after %d checks, want ErrDenied after 1", err, checks)
			}
		})
	}
}

// Nobody can confirm a patch that the page can't show. A rule that refuses the merge
// comes first.
func TestMergePagePatchNotShown(t *testing.T) {
	b := newBrowser(t)
	source := b.commit(b.base, file("f", "caf\xe9\n"))
	b.propose(b.base, b.base, source)
	mb := b.bobsBinding(func(mb *margitv1.MergeBinding) { mb.SourceOid = source })
	if page := b.mustMergePage(mb); !errors.Is(page.Refusal, decide.ErrPatchNotShown) || page.Patch != nil {
		t.Errorf("page %+v, want ErrPatchNotShown and no patch", page)
	}
	b.protect(1)
	if page := b.mustMergePage(mb); !errors.Is(page.Refusal, admission.ErrDenied) || page.Patch != nil {
		t.Errorf("page %+v, want ErrDenied and no patch", page)
	}
}

// Whoever loses access while git runs gets no page, and the next request reads nothing
// about the version. The same holds for the forge client and the deadline.
func TestMergePageAccess(t *testing.T) {
	for name, tc := range map[string]struct {
		lose func(*browser, *decide.BrowserMerge)
		want error
	}{
		"Read":      {func(b *browser, _ *decide.BrowserMerge) { b.denied[authz.Read] = true }, decide.ErrNoAccess},
		"Write":     {func(b *browser, _ *decide.BrowserMerge) { b.denied[authz.Write] = true }, decide.ErrNoAccess},
		"ReadSelf":  {func(b *browser, _ *decide.BrowserMerge) { b.denied[authz.ReadSelf] = true }, decide.ErrNoAccess},
		"suspended": {func(b *browser, _ *decide.BrowserMerge) { b.d.suspend(b.bob) }, decide.ErrAccountRefused},
		"forge":     {func(_ *browser, r *decide.BrowserMerge) { r.Ticket.ForgeClientId = "forge-2" }, decide.ErrNoAccess},

		// The confirmation itself would last for 30 minutes.
		"deadline":    {func(b *browser, _ *decide.BrowserMerge) { b.late = 15 * time.Minute }, authn.ErrUnauthenticated},
		"no deadline": {func(_ *browser, r *decide.BrowserMerge) { r.Ticket.Deadline = nil }, authn.ErrUnauthenticated},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newMergeBrowser(t)
			r := b.confirmation(b.bobsBinding(nil))
			refuses := func(when string) {
				t.Helper()
				page, err := b.mergePage(merger(b.decider()), r)
				if !errors.Is(err, tc.want) || page.Binding != nil || page.Patch != nil || page.Refusal != nil || page.By != (wal.Actor{}) {
					t.Errorf("%s: page %+v, %v, want only %v", when, page, err, tc.want)
				}
			}
			b.on = func(s string) {
				if s == "git" {
					tc.lose(b, &r)
				}
			}
			refuses("during git")
			if !slices.Contains(b.steps, "git") {
				t.Errorf("steps %v, want git", b.steps)
			}
			b.steps = nil
			refuses("before the request")
			if slices.Contains(b.steps, "index") || slices.Contains(b.steps, "git") {
				t.Errorf("steps %v, want no index and no git", b.steps)
			}
		})
	}
}

// The deadline is exclusive.
func TestMergePageDeadline(t *testing.T) {
	b := newMergeBrowser(t)
	r := b.confirmation(b.bobsBinding(nil))
	deadline := r.Ticket.GetDeadline().AsTime()
	for _, tc := range []struct {
		now  time.Time
		want error
	}{{deadline.Add(-time.Nanosecond), nil}, {deadline, authn.ErrUnauthenticated}} {
		b.Now = func() time.Time { return tc.now }
		if page, err := b.mergePage(merger(b.decider()), r); !errors.Is(err, tc.want) || (page.Binding == nil) != (tc.want != nil) {
			t.Errorf("at %v: page %+v, %v, want %v", tc.now, page, err, tc.want)
		}
	}
}

// Without a decision there is no page, not one that refuses or allows the merge.
func TestMergePageUnknown(t *testing.T) {
	errBoom := errors.New("boom")
	for name, tc := range map[string]struct {
		change func(*browser, *decide.Merger, *decide.BrowserMerge)

		// want is nil for a mistake in the pod's wiring.
		want error
	}{
		"unregistered": {func(_ *browser, _ *decide.Merger, r *decide.BrowserMerge) { r.Ticket.VersionId = v1 }, register.ErrNotRegistered},
		"gap":          {func(b *browser, _ *decide.Merger, _ *decide.BrowserMerge) { b.leaveGap() }, wal.ErrReviewUnavailable},
		"pod's marker": {func(b *browser, m *decide.Merger, _ *decide.BrowserMerge) {
			m.Decider.WAL = wal.NewWriter(b.s, b.Guard, signingtest.Signer(), time.Now)
		}, wal.ErrReviewUnavailable},
		"damaged index": {func(b *browser, _ *decide.Merger, _ *decide.BrowserMerge) {
			b.s.Add(fake.Rule{Op: fake.OpGet, Key: b.snapshot().Manifest.GetReview().GetRoot().GetKey(), Fault: fake.Corrupt()})
		}, reviewindex.ErrNode},
		"damaged receipt": {func(b *browser, _ *decide.Merger, r *decide.BrowserMerge) {
			key, err := reviewindex.ForgeOperationKey(r.Ticket.GetForgeClientId(), r.Ticket.GetOperationId())
			if err != nil {
				b.t.Fatal(err)
			}
			waltest.AddReviewRecord(b.t, b.s, signingtest.Signer(), repoID, reviewindex.Record{Key: key, UncheckedValue: []byte("garbage")})
		}, reviewindex.ErrRecord},
		"accounts unknown": {func(b *browser, m *decide.Merger, _ *decide.BrowserMerge) {
			b.protect(1)
			m.CountApprovals = func(context.Context, reviewindex.MergeReview) (int, error) { return 1, errBoom }
		}, errBoom},
		"no slot": {func(_ *browser, m *decide.Merger, _ *decide.BrowserMerge) {
			m.Decider.Slot = func(context.Context, func() error) error { return errBoom }
		}, errBoom},
		"no forge check": {func(_ *browser, _ *decide.Merger, r *decide.BrowserMerge) { r.Covers = nil }, nil},
		"no admission":   {func(_ *browser, m *decide.Merger, _ *decide.BrowserMerge) { m.Admit = nil }, nil},
		"no ref checker": {func(_ *browser, m *decide.Merger, _ *decide.BrowserMerge) { m.Refs = nil }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newMergeBrowser(t)
			m, r := merger(b.decider()), b.confirmation(b.bobsBinding(nil))
			tc.change(b, &m, &r)
			page, err := b.mergePage(m, r)
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) || page.Binding != nil || page.Patch != nil || page.Refusal != nil {
				t.Errorf("page %+v, %v, want only %v", page, err, tc.want)
			}
		})
	}
}
