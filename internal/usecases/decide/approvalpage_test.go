package decide_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
)

// decider is a pod with an empty cache, whose git runs are steps too.
func (b *browser) decider() decide.Decider {
	runner := b.runner
	if runner == nil {
		runner = gitexectest.Runner()
	}
	return decide.Decider{
		Guard: b.Guard, WAL: b.WAL, Cache: cache.New(b.t.TempDir(), b.s, b.Guard, cache.Options{}), Git: runner,
		Slot: func(_ context.Context, fn func() error) error {
			b.step("git")
			return fn()
		},
	}
}

// page loads bob's page.
func (b *browser) page(latestWithdrawal uint64) (decide.ApprovalPage, error) {
	return b.decider().ApprovalPage(b.t.Context(), b.BrowserAccess, principal(b.bob), b.version, latestWithdrawal)
}

func (b *browser) mustPage(latestWithdrawal uint64) decide.ApprovalPage {
	b.t.Helper()
	page, err := b.page(latestWithdrawal)
	if err != nil {
		b.t.Fatal(err)
	}
	return page
}

// The values come from the registration, and storage takes them back as an approval.
// Every check passes before the first read of the index, and again after the last.
func TestApprovalPage(t *testing.T) {
	b := newBrowser(t)
	page := b.mustPage(0)
	if page.Refusal != nil || page.Reviewer != b.bob || page.Marker != marker || !proto.Equal(page.Approval, b.approval("", 0)) {
		t.Errorf("page %+v, want the registered values for bob", page)
	}
	if page.Patch == nil || page.Patch.Text != "" {
		t.Errorf("patch %+v of commits that change no file, want an empty one", page.Patch)
	}
	checks := []string{"revocations", "account", "manifest", "Read", "Write", "ReadSelf"}
	first, last := slices.Index(b.steps, "index"), len(b.steps)-len(checks)
	if got := slices.DeleteFunc(slices.Clone(b.steps[:first]), func(s string) bool { return s == "name" }); !slices.Equal(got[:min(len(got), len(checks))], checks) {
		t.Errorf("steps %v before the first read of the index, want %v", got, checks)
	}
	if !slices.Equal(b.steps[last:], checks) || !slices.Contains(b.steps[first:last], "git") {
		t.Errorf("steps %v, want git and then every check again", b.steps)
	}

	pod := b.pod(nil)
	send := func(op string, page decide.ApprovalPage) {
		t.Helper()
		page.Approval.OperationId = op
		b.must(pod.Approve(t.Context(), b.caller(), repoID, decide.Target{RepositoryID: repoID, Marker: page.Marker}, page.Approval))
	}
	send(op1, page)
	if got := b.mustPage(0).Refusal; !errors.Is(got, decide.ErrAlreadyApproved) {
		t.Errorf("refusal %v after the approval, want ErrAlreadyApproved", got)
	}

	// A confirmation from before the withdrawal can't undo it.
	taken := b.must(b.withdraw(pod, dave, withdrawal(op2, b.bob)))
	if got := b.mustPage(0).Refusal; !errors.Is(got, reviewindex.ErrApprovalRefused) {
		t.Errorf("refusal %v with an old confirmation, want ErrApprovalRefused", got)
	}
	page = b.mustPage(taken.Seq)
	if page.Refusal != nil || page.Approval.GetLatestWithdrawalSeq() != taken.Seq {
		t.Errorf("page %+v after the withdrawal, want one that names seq %d", page, taken.Seq)
	}
	send(op3, page)
	if got := b.mustPage(taken.Seq).Refusal; !errors.Is(got, decide.ErrAlreadyApproved) {
		t.Errorf("refusal %v after the second approval, want ErrAlreadyApproved", got)
	}
}

// A page without a form still shows the registered values, and the patch unless a branch
// is at another commit.
func TestApprovalPageRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*browser)
		reason string
	}{
		"opener": {func(b *browser) {
			b.openSide(b.bob)
			b.version.PullRequestID, b.version.VersionID = pr2, v2
		}, "opened the pull request"},
		"introducer":   {func(b *browser) { b.move(b.bob, []string{b.source}, sideRef, b.base, b.source) }, "introduced a proposed commit"},
		"unattributed": {func(b *browser) { b.move(wal.Actor{}, []string{b.source}, sideRef, b.base, b.source) }, "introducer of a proposed commit is unknown"},
		"source gone":  {func(b *browser) { b.move(carol, nil, devRef, b.source, "") }, "source branch"},
		"target moved": {func(b *browser) { b.move(carol, nil, mainRef, b.target, b.base) }, "target branch"},
		"source moved back": {func(b *browser) {
			b.move(carol, nil, devRef, b.source, b.base)
			b.move(carol, nil, devRef, b.base, b.source)
		}, "stale"},
		"stale after bob's approval": {func(b *browser) {
			b.must(b.pod(nil).Approve(b.t.Context(), b.caller(), repoID, here, b.approval(op1, 0)))
			b.move(carol, nil, mainRef, b.target, b.base)
			b.move(carol, nil, mainRef, b.base, b.target)
		}, "stale"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBrowser(t)
			tc.change(b)
			page := b.mustPage(0)
			if !errors.Is(page.Refusal, reviewindex.ErrApprovalRefused) || !strings.Contains(page.Refusal.Error(), tc.reason) {
				t.Errorf("refusal %v, want one with %q", page.Refusal, tc.reason)
			}
			if a := page.Approval; a.GetVersionId() != b.version.VersionID || a.GetSourceOid() != b.source || a.GetMergeBase() != b.base {
				t.Errorf("approval %v, want the registered values", a)
			}
			if moved := name == "source gone" || name == "target moved"; (page.Patch == nil) != moved {
				t.Errorf("patch %+v with a moved branch %t", page.Patch, moved)
			}
		})
	}
}

// The account's cutoff ends an approval from before it, so the person may approve again.
func TestApprovalPageAfterReactivation(t *testing.T) {
	b := newBrowser(t)
	b.must(b.pod(nil).Approve(t.Context(), b.caller(), repoID, here, b.approval(op1, 0)))
	b.d.reactivate(b.bob, b.d.suspend(b.bob))

	// The cutoff is about a minute ahead.
	b.late = 3 * time.Minute
	b.bob.TokenID = ulid.New(time.Now().Add(b.late))
	if got := b.mustPage(0).Refusal; got != nil {
		t.Errorf("refusal %v, want none", got)
	}
}

// Whoever loses access while git runs gets no page, and the next request reads nothing
// about the version.
func TestApprovalPageAccess(t *testing.T) {
	for name, tc := range map[string]struct {
		lose func(*browser)
		want error
	}{
		"Read":      {func(b *browser) { b.denied[authz.Read] = true }, decide.ErrNoAccess},
		"Write":     {func(b *browser) { b.denied[authz.Write] = true }, decide.ErrNoAccess},
		"ReadSelf":  {func(b *browser) { b.denied[authz.ReadSelf] = true }, decide.ErrNoAccess},
		"expired":   {func(b *browser) { b.late = token.ConfirmationLifetime }, authn.ErrUnauthenticated},
		"suspended": {func(b *browser) { b.d.suspend(b.bob) }, decide.ErrAccountRefused},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBrowser(t)
			refuses := func(when string) {
				t.Helper()
				page, err := b.page(0)
				if !errors.Is(err, tc.want) || page.Approval != nil || page.Patch != nil || page.Reviewer != (wal.Actor{}) {
					t.Errorf("%s: page %+v, %v, want only %v", when, page, err, tc.want)
				}
			}
			b.on = func(s string) {
				if s == "git" {
					tc.lose(b)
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

// Both checks must find the same account.
func TestApprovalPageOtherAccount(t *testing.T) {
	b := newBrowser(t)
	account := b.bob.AccountID
	b.Accepts = func(context.Context, string, time.Time) (string, bool, error) { return account, true, nil }
	b.on = func(s string) {
		if s == "git" {
			account = dave.AccountID
		}
	}
	if page, err := b.page(0); !errors.Is(err, decide.ErrOtherCaller) || page.Approval != nil {
		t.Errorf("page %+v, %v, want ErrOtherCaller", page, err)
	}
}

// Without a decision there is no page, not one that refuses or allows the approval.
func TestApprovalPageUnknown(t *testing.T) {
	errBoom := errors.New("boom")
	for name, tc := range map[string]struct {
		change func(*browser)
		want   error
	}{
		"unregistered pull request": {func(b *browser) { b.version.PullRequestID = pr2 }, register.ErrNotRegistered},
		"unregistered version":      {func(b *browser) { b.version.VersionID = v2 }, register.ErrNotRegistered},
		"gap":                       {func(b *browser) { b.leaveGap() }, wal.ErrReviewUnavailable},
		"other marker": {func(b *browser) {
			b.WAL = wal.NewWriter(b.s, b.Guard, signingtest.Signer(), time.Now)
		}, wal.ErrReviewUnavailable},
		"damaged index": {func(b *browser) {
			b.s.Add(fake.Rule{Op: fake.OpGet, Key: b.snapshot().Manifest.GetReview().GetRoot().GetKey(), Fault: fake.Corrupt()})
		}, reviewindex.ErrNode},
		"malformed approval": {func(b *browser) {
			key, err := reviewindex.ApprovalKey(pr1, v1, b.bob.AccountID)
			if err != nil {
				b.t.Fatal(err)
			}
			waltest.AddReviewRecord(b.t, b.s, signingtest.Signer(), repoID, reviewindex.Record{Key: key, UncheckedValue: []byte("garbage")})
		}, reviewindex.ErrRecord},
		"account of the approval unknown": {func(b *browser) {
			b.must(b.pod(nil).Approve(b.t.Context(), b.caller(), repoID, here, b.approval(op1, 0)))
			accepts, calls := b.Accepts, 0
			b.Accepts = func(ctx context.Context, subject string, issued time.Time) (string, bool, error) {
				if calls++; calls == 2 {
					return "", false, errBoom
				}
				return accepts(ctx, subject, issued)
			}
		}, errBoom},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBrowser(t)
			tc.change(b)
			page, err := b.page(0)
			if !errors.Is(err, tc.want) || page.Approval != nil || page.Patch != nil || page.Refusal != nil {
				t.Errorf("page %+v, %v, want only %v", page, err, tc.want)
			}
		})
	}
}
