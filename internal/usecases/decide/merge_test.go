package decide_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signerkeys/signerkeystest"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
)

const (
	client    = "forge-1"
	requestID = "01ARYZ6S41TSV4RRFFQ69G5FR1"
	fillRef   = "refs/heads/fill"
	committed = margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED
	canceled  = margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED //nolint:misspell // the spelling of ADR 0087
)

// newMergeEnv adds alice's second pull request, from dev to side, which is a
// fast-forward of carol's two commits.
func newMergeEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.openSide(alice)
	return e
}

// openSide registers the second pull request, from dev to side, for opener.
func (e *env) openSide(opener wal.Actor) {
	e.t.Helper()
	_, err := e.w.RegisterPullRequest(e.t.Context(), opener, repoID, e.snapshot(), &margitv1.RegisterPullRequest{
		PullRequestId: pr2,
		PullRequest: &margitv1.ReviewPullRequest{
			OpenerAccountId: opener.AccountID, OpenerSubject: opener.Subject,
			SourceRef: []byte(devRef), TargetRef: []byte(sideRef), FirstVersionId: v2,
		},
		FirstVersion: &margitv1.ReviewVersion{
			AuthorAccountId: opener.AccountID, AuthorSubject: opener.Subject,
			SourceOid: e.source, TargetOid: e.base, MergeBase: e.base,
		},
	}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
}

// binding is alice's merge of the second pull request, changed by edit.
func (e *env) binding(edit func(*margitv1.MergeBinding)) *margitv1.MergeBinding {
	b := &margitv1.MergeBinding{
		OperationId: op1, Marker: marker, ForgeClientId: client, RepoId: repoID, PullRequestId: pr2, VersionId: v2,
		SourceRef: []byte(devRef), TargetRef: []byte(sideRef), SourceOid: e.source, TargetOid: e.base, MergeBase: e.base,
		ActorAccountId: alice.AccountID, ActorSubject: alice.Subject,
	}
	if edit != nil {
		edit(b)
	}
	b.RequestDigest = reviewdigest.Merge(b)
	return b
}

func forge() decide.Forge {
	return decide.Forge{ClientID: client, Authorize: func(context.Context) (string, error) { return client, nil }}
}

func merger(d decide.Decider) decide.Merger {
	write := authz.Func(func(_ context.Context, _ authn.Principal, _ string, act authz.Action, res authz.Resource) (bool, error) {
		return act == authz.Write && res == authz.Resource{Org: "acme", Repo: "app", RepoID: repoID}, nil
	})
	return decide.Merger{
		Decider: d, Admit: policy.New(write), Refs: policy.RefChecker{},
		CountApprovals: func(_ context.Context, r reviewindex.MergeReview) (int, error) { return len(r.Approvals), nil },
	}
}

func mergeBy(a wal.Actor, b *margitv1.MergeBinding) decide.MergeRequest {
	return decide.MergeRequest{
		By: caller(a), Principal: authn.Principal{Subject: a.Subject, TokenID: a.TokenID}, Forge: forge(),
		Org: "acme", Repo: "app", RepoID: repoID, Binding: b,
	}
}

func (e *env) merge(m decide.Merger) (wal.ReviewReceipt, error) {
	return m.Merge(e.t.Context(), mergeBy(alice, e.binding(nil)))
}

func (e *env) cancel(d decide.Decider) (wal.ReviewReceipt, error) {
	return d.CancelMerge(e.t.Context(), forge(), requestID, repoID, e.binding(nil))
}

// protect sets the rule of side.
func (e *env) protect(approvals uint64, checks ...*margitv1.RequiredCheck) {
	e.t.Helper()
	waltest.SetRefPolicy(e.t, e.s, signingtest.Signer(), repoID, &margitv1.RefPolicy{Revision: ulid.New(time.Now()), Rules: []*margitv1.RefPolicyRule{
		{Ref: []byte(sideRef), RequiredApprovals: approvals, RequiredChecks: checks},
	}})
}

// approveMerge approves the second pull request as a.
func (e *env) approveMerge(a wal.Actor, op string) {
	e.t.Helper()
	e.must(e.approve(e.pod(nil), a, &margitv1.Approve{
		OperationId: op, PullRequestId: pr2, VersionId: v2,
		SourceRef: []byte(devRef), TargetRef: []byte(sideRef), SourceOid: e.source, TargetOid: e.base, MergeBase: e.base,
	}))
}

// withdrawMerge withdraws bob's approval of the second pull request as dave.
func (e *env) withdrawMerge(op string) {
	e.t.Helper()
	r := withdrawal(op, bob)
	r.PullRequestId, r.VersionId = pr2, v2
	e.must(e.withdraw(e.pod(nil), dave, r))
}

func (e *env) side() string {
	e.t.Helper()
	for _, r := range e.snapshot().Manifest.GetRefs() {
		if string(r.GetName()) == sideRef {
			return r.GetOid()
		}
	}
	return ""
}

// sideAfter returns where side must be after outcome, if nothing else moved it.
func (e *env) sideAfter(outcome margitv1.ReviewOutcome) string {
	if outcome == committed {
		return e.source
	}
	return e.base
}

// last returns the newest entry.
func (e *env) last() *margitv1.Entry {
	e.t.Helper()
	entries := e.snapshot().Manifest.GetEntries()
	_, entry, err := wal.Read(e.t.Context(), e.s, signingtest.Verifier(e.t, fake.New(time.Now)), repoID, entries[len(entries)-1])
	if err != nil {
		e.t.Fatal(err)
	}
	return entry
}

var ciCheck = &margitv1.RequiredCheck{Context: "ci/build", Reporter: "serviceaccount:ci"}

// Each merge row of the rules table in docs/adr/0093-ref-policy.md. Who merges makes no
// difference, and git runs only for a branch with a rule.
func TestMerge(t *testing.T) {
	for name, tc := range map[string]struct {
		by    wal.Actor
		setup func(*env)
		slots int
	}{
		"no policy":               {alice, func(*env) {}, 0},
		"0 approvals":             {bob, func(e *env) { e.protect(0) }, 1},
		"1 approval, by opener":   {alice, func(e *env) { e.protect(1); e.approveMerge(bob, op2) }, 2},
		"1 approval, by pusher":   {carol, func(e *env) { e.protect(1); e.approveMerge(bob, op2) }, 2},
		"1 approval, by reviewer": {bob, func(e *env) { e.protect(1); e.approveMerge(bob, op2) }, 2},
		"2 approvals":             {alice, func(e *env) { e.protect(2); e.approveMerge(bob, op2); e.approveMerge(dave, op3) }, 2},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMergeEnv(t)
			tc.setup(e)
			slots := 0
			d := e.pod(nil)
			d.Slot = func(_ context.Context, fn func() error) error { slots++; return fn() }
			if tc.slots == 0 {
				d.Git = nil
			}
			b := e.binding(func(b *margitv1.MergeBinding) { b.ActorAccountId, b.ActorSubject = tc.by.AccountID, tc.by.Subject })
			got := e.must(merger(d).Merge(t.Context(), mergeBy(tc.by, b)))
			if op := got.Operation; op.GetOutcome() != committed || !proto.Equal(op.GetMerge(), b) || slots != tc.slots {
				t.Errorf("receipt %v after %d slots, want the merge after %d", op, slots, tc.slots)
			}
			if e.side() != e.source {
				t.Errorf("the target is at %s, want %s", e.side(), e.source)
			}
			if entry := e.last(); entry.GetSeq() != got.Seq || entry.GetActor() != tc.by.Subject || entry.GetActorAccountId() != tc.by.AccountID || !proto.Equal(entry.GetPush().GetMerge(), b) {
				t.Errorf("entry %v, want the merge by %s", entry, tc.by.Subject)
			}
		})
	}
}

func TestMergeRefused(t *testing.T) {
	errDirectory := errors.New("no recent directory")
	refused, denied := reviewindex.ErrMergeRefused, admission.ErrDenied
	approved := func(e *env) { e.protect(1); e.approveMerge(bob, op2) }
	for name, tc := range map[string]struct {
		setup func(*env)
		edit  func(*env, *decide.Merger, *decide.MergeRequest)
		want  error
	}{
		"no approval":        {func(e *env) { e.protect(1) }, nil, denied},
		"too few approvals":  {func(e *env) { e.protect(2); e.approveMerge(bob, op2) }, nil, denied},
		"approval withdrawn": {func(e *env) { approved(e); e.withdrawMerge(op3) }, nil, denied},
		"reviewer pushed": {func(e *env) {
			approved(e)
			e.move(bob, []string{e.source}, "refs/heads/copy", "", e.source)
		}, nil, denied},
		"unattributed commit": {func(e *env) {
			approved(e)
			e.move(wal.Actor{}, []string{e.source}, "refs/heads/copy", "", e.source)
		}, nil, refused},
		"approvals don't count": {approved, func(_ *env, m *decide.Merger, _ *decide.MergeRequest) {
			m.CountApprovals = func(context.Context, reviewindex.MergeReview) (int, error) { return 0, nil }
		}, denied},
		"unknown accounts": {approved, func(_ *env, m *decide.Merger, _ *decide.MergeRequest) {
			m.CountApprovals = func(context.Context, reviewindex.MergeReview) (int, error) { return 1, errDirectory }
		}, errDirectory},
		"required check":           {func(e *env) { e.protect(0, ciCheck) }, nil, denied},
		"required check, approved": {func(e *env) { e.protect(1, ciCheck); e.approveMerge(bob, op2) }, nil, denied},
		"check passed, unapproved": {func(e *env) { e.protect(1, ciCheck); e.report(ciCheck, e.source, passed) }, nil, denied},
		"admission":                {nil, func(_ *env, _ *decide.Merger, r *decide.MergeRequest) { r.Repo = "other" }, denied},
		"source moved":             {func(e *env) { e.move(carol, nil, devRef, e.source, e.base) }, nil, refused},
		"source moved back": {func(e *env) {
			e.move(carol, nil, devRef, e.source, e.base)
			e.move(carol, nil, devRef, e.base, e.source)
		}, nil, refused},
		"source moved back, 1 rule": {func(e *env) {
			approved(e)
			e.move(carol, nil, devRef, e.source, "")
			e.move(carol, nil, devRef, "", e.source)
		}, nil, refused},

		// The repository can lack the commits of a stale binding, so git must not run.
		"source moved, no git": {
			func(e *env) { approved(e); e.move(carol, nil, devRef, e.source, e.base) },
			func(_ *env, m *decide.Merger, _ *decide.MergeRequest) { m.Decider.Git = nil }, refused,
		},
		"target moved":               {func(e *env) { e.move(carol, nil, sideRef, e.base, e.target) }, nil, refused},
		"index has gap":              {func(e *env) { e.leaveGap() }, nil, wal.ErrReviewUnavailable},
		"unregistered pull request":  {nil, bind(func(b *margitv1.MergeBinding) { b.PullRequestId = op4 }), refused},
		"version of another request": {nil, bind(func(b *margitv1.MergeBinding) { b.VersionId = v1 }), refused},
		"not a fast-forward": {nil, func(e *env, _ *decide.Merger, r *decide.MergeRequest) {
			r.Binding = e.binding(func(b *margitv1.MergeBinding) {
				b.PullRequestId, b.VersionId, b.TargetRef, b.TargetOid = pr1, v1, []byte(mainRef), e.target
			})
		}, refused},
		"other marker": {nil, bind(func(b *margitv1.MergeBinding) { b.Marker = "initial-" + pr1 }), wal.ErrReviewUnavailable},

		"other repository":  {nil, bind(func(b *margitv1.MergeBinding) { b.RepoId = pr1 }), decide.ErrOtherRepository},
		"other client":      {nil, bind(func(b *margitv1.MergeBinding) { b.ForgeClientId = "forge-2" }), decide.ErrInvalid},
		"other account":     {nil, bind(func(b *margitv1.MergeBinding) { b.ActorAccountId = bob.AccountID }), decide.ErrInvalid},
		"other login":       {nil, bind(func(b *margitv1.MergeBinding) { b.ActorSubject += "2" }), decide.ErrInvalid},
		"no operation":      {nil, bind(func(b *margitv1.MergeBinding) { b.OperationId = "" }), decide.ErrInvalid},
		"no binding":        {nil, func(_ *env, _ *decide.Merger, r *decide.MergeRequest) { r.Binding = nil }, decide.ErrInvalid},
		"wrong digest":      {nil, func(_ *env, _ *decide.Merger, r *decide.MergeRequest) { r.Binding.RequestDigest[0] ^= 1 }, decide.ErrInvalid},
		"no account":        {nil, func(_ *env, _ *decide.Merger, r *decide.MergeRequest) { r.By.Actor.AccountID = "" }, decide.ErrNoAccount},
		"service account":   {nil, func(_ *env, _ *decide.Merger, r *decide.MergeRequest) { r.By.Actor.Subject = "serviceaccount:ci" }, decide.ErrNoAccount},
		"other principal":   {nil, func(_ *env, _ *decide.Merger, r *decide.MergeRequest) { r.Principal.Subject = bob.Subject }, decide.ErrOtherCaller},
		"principal's token": {nil, func(_ *env, _ *decide.Merger, r *decide.MergeRequest) { r.Principal.TokenID = op4 }, decide.ErrOtherCaller},

		// A missing check is a failure of the pod.
		"no person check":     {nil, func(_ *env, _ *decide.Merger, r *decide.MergeRequest) { r.By.Authorize = nil }, nil},
		"no forge check":      {nil, func(_ *env, _ *decide.Merger, r *decide.MergeRequest) { r.Forge.Authorize = nil }, nil},
		"no forge client":     {nil, func(_ *env, _ *decide.Merger, r *decide.MergeRequest) { r.Forge.ClientID = "" }, nil},
		"no admission":        {nil, func(_ *env, m *decide.Merger, _ *decide.MergeRequest) { m.Admit = nil }, nil},
		"no ref checker":      {nil, func(_ *env, m *decide.Merger, _ *decide.MergeRequest) { m.Refs = nil }, nil},
		"no account counting": {nil, func(_ *env, m *decide.Merger, _ *decide.MergeRequest) { m.CountApprovals = nil }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMergeEnv(t)
			if tc.setup != nil {
				tc.setup(e)
			}
			m, r := merger(e.pod(nil)), mergeBy(alice, e.binding(nil))
			if tc.edit != nil {
				tc.edit(e, &m, &r)
			}
			e.unchanged(name, func() {
				got, err := m.Merge(t.Context(), r)
				if err == nil || tc.want != nil && !errors.Is(err, tc.want) || got.Operation != nil {
					t.Errorf("Merge = %v, %v, want %v", got, err, tc.want)
				}
				if tc.want == nil && (errors.Is(err, refused) || errors.Is(err, denied) || errors.Is(err, decide.ErrInvalid)) {
					t.Errorf("Merge = %v, want no refusal", err)
				}
			})
		})
	}
}

// bind sends the binding with edit, under a fresh digest.
func bind(edit func(*margitv1.MergeBinding)) func(*env, *decide.Merger, *decide.MergeRequest) {
	return func(e *env, _ *decide.Merger, r *decide.MergeRequest) { r.Binding = e.binding(edit) }
}

// A retry gets its receipt although every rule would refuse the merge by now, but only
// with both credentials. A cancellation of the merge gets the same receipt.
func TestMergeReplay(t *testing.T) {
	e := newMergeEnv(t)
	e.protect(1)
	e.approveMerge(bob, op2)
	first := e.must(e.merge(merger(e.pod(nil))))
	e.withdrawMerge(op3)
	e.protect(2, ciCheck)
	e.move(wal.Actor{}, nil, devRef, e.source, "")

	m := merger(e.pod(nil))
	m.Admit = policy.New(authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
		return false, nil
	}))
	m.Decider.Git = nil
	e.unchanged("replay", func() {
		if got, err := e.merge(m); err != nil || !equal(got, first) {
			t.Errorf("Merge again = %v, %v, want %v", got, err, first)
		}
		if got, err := e.cancel(m.Decider); err != nil || !equal(got, first) {
			t.Errorf("CancelMerge = %v, %v, want %v", got, err, first)
		}

		// The digest leaves the token out, so a renewed one finds the receipt.
		renewed := alice
		renewed.TokenID = op4
		if got, err := m.Merge(t.Context(), mergeBy(renewed, e.binding(nil))); err != nil || !equal(got, first) {
			t.Errorf("Merge with a renewed token = %v, %v, want %v", got, err, first)
		}
		other := e.binding(func(b *margitv1.MergeBinding) { b.VersionId = v1 })
		if _, err := m.Merge(t.Context(), mergeBy(alice, other)); !errors.Is(err, wal.ErrOperationReused) {
			t.Errorf("Merge with other values = %v, want ErrOperationReused", err)
		}

		errDenied := errors.New("denied")
		person, client := mergeBy(alice, e.binding(nil)), mergeBy(alice, e.binding(nil))
		person.By.Authorize = func(context.Context, authz.Action) (wal.Actor, error) { return wal.Actor{}, errDenied }
		client.Forge.Authorize = func(context.Context) (string, error) { return "", errDenied }
		for name, r := range map[string]decide.MergeRequest{"person": person, "forge": client} {
			if got, err := m.Merge(t.Context(), r); !errors.Is(err, errDenied) || got.Operation != nil {
				t.Errorf("%s denied: %v, %v, want a denial", name, got, err)
			}
		}
	})
}

// Another write wins the first CAS, and the retry judges the newer manifest.
func TestMergeLostCAS(t *testing.T) {
	refused, denied := reviewindex.ErrMergeRefused, admission.ErrDenied
	for name, tc := range map[string]struct {
		rival   func(e *env)
		want    error
		outcome margitv1.ReviewOutcome

		// commits is how many commits there are after the rival's.
		commits uint64
	}{
		"other ref":           {func(e *env) { e.move(dave, nil, mainRef, e.target, e.base) }, nil, committed, 1},
		"source moved":        {func(e *env) { e.move(dave, nil, devRef, e.source, e.base) }, refused, 0, 0},
		"target moved":        {func(e *env) { e.move(dave, nil, sideRef, e.base, e.target) }, refused, 0, 0},
		"withdrawn":           {func(e *env) { e.withdrawMerge(op3) }, denied, 0, 0},
		"reviewer pushed":     {func(e *env) { e.move(bob, []string{e.source}, "refs/heads/copy", "", e.source) }, denied, 0, 0},
		"policy needs more":   {func(e *env) { e.protect(2) }, denied, 0, 0},
		"policy needs check":  {func(e *env) { e.protect(1, ciCheck) }, denied, 0, 0},
		"needs passed check":  {func(e *env) { e.report(ciCheck, e.source, passed); e.protect(1, ciCheck) }, nil, committed, 1},
		"policy needs less":   {func(e *env) { e.protect(0) }, nil, committed, 1},
		"became public":       {func(e *env) { e.publish() }, denied, 0, 0},
		"same request":        {func(e *env) { e.must(e.merge(merger(e.pod(nil)))) }, nil, committed, 0},
		"canceled":            {func(e *env) { e.must(e.cancel(e.pod(nil))) }, nil, canceled, 0},
		"index has gap":       {func(e *env) { e.leaveGap() }, wal.ErrReviewUnavailable, 0, 0},
		"approved once more":  {func(e *env) { e.approveMerge(dave, op3) }, nil, committed, 1},
		"other pull requests": {func(e *env) { e.must(e.approve(e.pod(nil), bob, e.approval(op3, 0))) }, nil, committed, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMergeEnv(t)
			e.protect(1)
			e.approveMerge(bob, op2)
			calls := 0
			var won uint64
			got, err := e.merge(merger(e.pod(func() {
				if calls++; calls == 1 {
					tc.rival(e)
					won = e.snapshot().Manifest.GetSeq()
				}
			})))
			if !errors.Is(err, tc.want) || errors.Is(err, wal.ErrConflict) || got.Operation.GetOutcome() != tc.outcome {
				t.Errorf("Merge = %v, %v, want outcome %v and %v", got, err, tc.outcome, tc.want)
			}
			if seq := e.snapshot().Manifest.GetSeq(); won == 0 || seq != won+tc.commits {
				t.Errorf("seq %d, want %d after the rival's %d", seq, won+tc.commits, won)
			}
			want := e.sideAfter(tc.outcome)
			if name == "target moved" {
				want = e.target
			}
			if got := e.side(); got != want {
				t.Errorf("side at %q with outcome %v, want %s", got, tc.outcome, want)
			}
		})
	}
}

// publish makes the repository public, which the authorizer of merger doesn't accept.
func (e *env) publish() {
	e.t.Helper()
	if _, err := e.w.SetVisibility(e.t.Context(), wal.Actor{}, repoID, e.snapshot(), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
		e.t.Fatal(err)
	}
}

// An account can be suspended without a change to the manifest, so each attempt counts
// again.
func TestMergeCountsAgain(t *testing.T) {
	e := newMergeEnv(t)
	e.protect(1)
	e.approveMerge(bob, op2)
	m := merger(e.pod(func() { e.move(dave, nil, mainRef, e.target, e.base) }))
	calls := 0
	m.CountApprovals = func(_ context.Context, r reviewindex.MergeReview) (int, error) {
		if want := []string{alice.AccountID, carol.AccountID}; !slices.Equal(r.Excluded, want) || len(r.Approvals) != 1 || r.Approvals[0].ReviewerID != bob.AccountID {
			t.Errorf("review %v, want bob's approval and %v excluded", r, want)
		}
		calls++
		return 2 - calls, nil
	}
	if got, err := e.merge(m); !errors.Is(err, admission.ErrDenied) || calls != 2 || e.side() != e.base {
		t.Errorf("Merge = %v, %v after %d counts, want a denial after 2", got, err, calls)
	}
}

// fill pushes a branch with a long name, which leaves about free bytes under the cap.
func (e *env) fill(free int) {
	e.t.Helper()
	snap := e.snapshot()
	m := proto.CloneOf(snap.Manifest)

	// The push adds an entry like the last one.
	m.Entries = append(m.Entries, m.GetEntries()[len(m.GetEntries())-1])
	ref := &margitv1.Ref{Name: []byte(fillRef), Oid: e.base}
	m.Refs = append(m.Refs, ref)
	ref.Name = append(ref.Name, bytes.Repeat([]byte("f"), wal.MaxManifestSize-free-manifest.Size(m))...)
	review := wal.Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		return nil, nil
	}}
	if _, err := e.w.PushReview(e.t.Context(), wal.Actor{}, repoID, snap, []*margitv1.RefUpdate{{Ref: ref.GetName(), NewOid: e.base}}, nil, nil, review); err != nil {
		e.t.Fatal(err)
	}
	if got := wal.MaxManifestSize - manifest.Size(e.snapshot().Manifest); got < free-10 || got > free+10 {
		e.t.Fatalf("%d bytes free, want about %d", got, free)
	}
}

// makeRoom deletes the branch that fill pushed.
func (e *env) makeRoom() {
	e.t.Helper()
	for _, r := range e.snapshot().Manifest.GetRefs() {
		if bytes.HasPrefix(r.GetName(), []byte(fillRef)) {
			e.move(wal.Actor{}, nil, string(r.GetName()), r.GetOid(), "")
			return
		}
	}
	e.t.Fatal("no branch to delete")
}

// The retry after a lost CAS measures the manifest that won. A merge or a cancellation
// adds about 140 bytes to it.
func TestMergeManifestCapLostCAS(t *testing.T) {
	for op, tc := range map[string]struct {
		send    func(*env, decide.Decider) (wal.ReviewReceipt, error)
		outcome margitv1.ReviewOutcome
	}{
		"merge":  {func(e *env, d decide.Decider) (wal.ReviewReceipt, error) { return e.merge(merger(d)) }, committed},
		"cancel": {(*env).cancel, canceled},
	} {
		t.Run(op+", filled", func(t *testing.T) {
			e := newMergeEnv(t)
			cas, won := 0, uint64(0)
			got, err := tc.send(e, e.pod(func() {
				if cas++; cas == 1 {
					e.fill(50)
					won = e.snapshot().Manifest.GetSeq()
				}
			}))
			if !errors.Is(err, wal.ErrManifestTooLarge) || errors.Is(err, wal.ErrConflict) || got.Operation != nil || cas != 1 {
				t.Errorf("got %v, %v after %d CASes, want ErrManifestTooLarge after one", got, err, cas)
			}
			if seq := e.snapshot().Manifest.GetSeq(); seq != won || e.side() != e.base {
				t.Errorf("seq %d with side at %s, want only the rival's %d", seq, e.side(), won)
			}
		})
		t.Run(op+", room made", func(t *testing.T) {
			e := newMergeEnv(t)
			e.fill(200)
			cas := 0
			got, err := tc.send(e, e.pod(func() {
				if cas++; cas == 1 {
					e.makeRoom()
				}
			}))
			if err != nil || got.Operation.GetOutcome() != tc.outcome || cas != 2 {
				t.Errorf("got %v, %v after %d CASes, want outcome %v after 2", got, err, cas, tc.outcome)
			}
			if side, want := e.side(), e.sideAfter(tc.outcome); side != want {
				t.Errorf("side at %q with outcome %v, want %s", side, tc.outcome, want)
			}
		})
	}
}

// Every attempt checks each credential before it reads the manifest and before its
// commit. An answer other than the one the request started with ends it.
func TestMergeReauthorized(t *testing.T) {
	errDenied := errors.New("no access")
	for _, call := range []int{1, 2, 3, 4} {
		for name, want := range map[string]error{
			"person denied": errDenied, "other person": decide.ErrOtherCaller, "other token": decide.ErrOtherCaller,
			"forge denied": errDenied, "other forge": decide.ErrOtherForge,
			"cancel denied": errDenied, "cancel, other forge": decide.ErrOtherForge,
		} {
			e := newMergeEnv(t)
			persons, forges, cas := 0, 0, 0
			d := e.pod(func() {
				if cas++; cas == 1 {
					e.move(dave, nil, mainRef, e.target, e.base)
				}
			})
			r := mergeBy(alice, e.binding(nil))
			r.By.Authorize = func(_ context.Context, act authz.Action) (wal.Actor, error) {
				if persons++; act != authz.Write {
					t.Errorf("%s: asked for action %d, want Write", name, act)
				}
				switch {
				case persons == call && name == "person denied":
					return alice, errDenied
				case persons == call && name == "other person":
					return bob, nil
				case persons == call && name == "other token":
					other := alice
					other.TokenID = op4
					return other, nil
				}
				return alice, nil
			}
			r.Forge.Authorize = func(context.Context) (string, error) {
				forges++
				switch {
				case forges == call && strings.HasSuffix(name, "denied"):
					return client, errDenied
				case forges == call && strings.HasSuffix(name, "other forge"):
					return "forge-2", nil
				}
				return client, nil
			}
			var got wal.ReviewReceipt
			var err error
			if strings.HasPrefix(name, "cancel") {
				got, err = d.CancelMerge(t.Context(), r.Forge, requestID, repoID, r.Binding)
			} else {
				got, err = merger(d).Merge(t.Context(), r)
			}
			if !errors.Is(err, want) || got.Operation != nil || max(persons, forges) != call || cas != (call-1)/2 || e.side() != e.base {
				t.Errorf("%s at call %d: %v, %v after %d and %d calls and %d CASes, want %v", name, call, got, err, persons, forges, cas, want)
			}
		}
	}
}

// The merge is the one that was checked, even if the caller changes its message.
func TestMergeCopiesBinding(t *testing.T) {
	e := newMergeEnv(t)
	r := mergeBy(alice, e.binding(nil))
	b := r.Binding
	r.By.Authorize = func(context.Context, authz.Action) (wal.Actor, error) {
		b.OperationId = op4
		copy(b.GetTargetRef(), mainRef)
		return alice, nil
	}
	if got := e.must(merger(e.pod(nil)).Merge(t.Context(), r)); !proto.Equal(got.Operation.GetMerge(), e.binding(nil)) {
		t.Errorf("merged %v, want %v", got.Operation.GetMerge(), e.binding(nil))
	}
}

type admitFunc func(*margitv1.AdmissionRequest)

func (f admitFunc) Admit(_ context.Context, r *margitv1.AdmissionRequest, _, _ string) error {
	f(r)
	return nil
}

// changingRefs changes the update after the policy judged it.
type changingRefs struct{ policy.RefChecker }

func (c changingRefs) CheckMerge(ctx context.Context, p *margitv1.RefPolicy, u *margitv1.RefUpdate, git admission.GitChecks, succeeded admission.Succeeded, approvals admission.Approvals) error { //nolint:revive // argument-limit: the arguments of admission.RefChecker.
	err := c.RefChecker.CheckMerge(ctx, p, u, git, succeeded, approvals)
	copy(u.GetRef(), devRef)
	return err
}

// The policy judges the update that commits, even if admission changes the one it got.
func TestMergeCopiesUpdate(t *testing.T) {
	const other = "refs/heads/none"
	for name, admit := range map[string]admitFunc{
		"other ref":  func(r *margitv1.AdmissionRequest) { r.Updates[0].Ref = []byte(other) },
		"same bytes": func(r *margitv1.AdmissionRequest) { copy(r.GetUpdates()[0].GetRef(), other) },
		"commits": func(r *margitv1.AdmissionRequest) {
			u := r.GetUpdates()[0]
			u.OldOid, u.NewOid = u.GetNewOid(), u.GetOldOid()
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMergeEnv(t)
			e.protect(1)
			m := merger(e.pod(nil))
			m.Admit, m.Refs = admit, changingRefs{}
			e.unchanged("no approval", func() {
				if got, err := e.merge(m); !errors.Is(err, admission.ErrDenied) || got.Operation != nil {
					t.Errorf("Merge = %v, %v, want a denial by the rule of side", got, err)
				}
			})

			e.approveMerge(bob, op2)
			got := e.must(e.merge(m))
			if !proto.Equal(got.Operation.GetMerge(), e.binding(nil)) || e.side() != e.source {
				t.Errorf("merged %v with side at %s, want the binding at %s", got.Operation.GetMerge(), e.side(), e.source)
			}
		})
	}
}

// An invalid binding is refused before it is copied, whatever its size, and before any
// credential check.
func TestOversizedBinding(t *testing.T) {
	const size = 64 << 20
	big := make([]byte, size)
	unknown := protowire.AppendBytes(protowire.AppendTag(nil, 1000, protowire.BytesType), big)
	e := newMergeEnv(t)
	d := e.pod(nil)
	for name, edit := range map[string]func(*margitv1.MergeBinding){
		"ref":           func(b *margitv1.MergeBinding) { b.TargetRef = big },
		"digest":        func(b *margitv1.MergeBinding) { b.RequestDigest = big },
		"unknown field": func(b *margitv1.MergeBinding) { b.ProtoReflect().SetUnknown(unknown) },
	} {
		r := mergeBy(alice, e.binding(nil))
		edit(r.Binding)
		r.By.Authorize = func(context.Context, authz.Action) (wal.Actor, error) {
			t.Errorf("%s: checked the person", name)
			return alice, nil
		}
		r.Forge.Authorize = func(context.Context) (string, error) {
			t.Errorf("%s: checked the forge", name)
			return client, nil
		}
		for op, send := range map[string]func() (wal.ReviewReceipt, error){
			"merge": func() (wal.ReviewReceipt, error) { return merger(d).Merge(t.Context(), r) },
			"cancel": func() (wal.ReviewReceipt, error) {
				return d.CancelMerge(t.Context(), r.Forge, requestID, repoID, r.Binding)
			},
		} {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := send()
			runtime.ReadMemStats(&after)
			if got := after.TotalAlloc - before.TotalAlloc; !errors.Is(err, decide.ErrInvalid) || got > size/2 {
				t.Errorf("%s, %s: %v after allocating %d bytes, want ErrInvalid without a copy", op, name, err, got)
			}
		}
	}
}

// A cancellation needs no registration, no person and no git, and stops the merge for
// good. Its entry names the forge and the request, also after a lost CAS.
func TestCancelMerge(t *testing.T) {
	e := newMergeEnv(t)
	calls := 0
	d := e.pod(func() {
		if calls++; calls == 1 {
			e.move(dave, nil, mainRef, e.target, e.base)
		}
	})
	d.Git = nil
	first := e.must(e.cancel(d))
	if first.Operation.GetOutcome() != canceled || calls != 2 {
		t.Errorf("receipt %v after %d CASes, want a cancellation after 2", first, calls)
	}
	if entry := e.last(); entry.GetActor() != "forge:"+client || entry.GetRequestId() != requestID || entry.GetActorAccountId() != "" || entry.GetActorTokenId() != "" {
		t.Errorf("entry %v, want only the forge and the request", entry)
	}
	e.unchanged("replay", func() {
		if got, err := e.cancel(e.pod(nil)); err != nil || !equal(got, first) {
			t.Errorf("CancelMerge again = %v, %v, want %v", got, err, first)
		}
		if got, err := e.merge(merger(e.pod(nil))); err != nil || !equal(got, first) {
			t.Errorf("Merge = %v, %v, want %v", got, err, first)
		}
	})

	unknown := e.binding(func(b *margitv1.MergeBinding) {
		b.OperationId, b.PullRequestId, b.SourceOid = op2, op4, strings.Repeat("a", 40)
	})
	if got, err := e.pod(nil).CancelMerge(t.Context(), forge(), requestID, repoID, unknown); err != nil || got.Operation.GetOutcome() != canceled {
		t.Errorf("CancelMerge of an unknown version = %v, %v, want a cancellation", got, err)
	}
}

// No error of a cancellation holds a value of the binding or the client ID.
func TestCancelMergeRefused(t *testing.T) {
	e := newMergeEnv(t)
	d := e.pod(nil)
	wrong := e.binding(nil)
	wrong.RequestDigest[0] ^= 1
	noCheck, noClient := forge(), forge()
	noCheck.Authorize, noClient.ClientID = nil, ""
	for name, tc := range map[string]struct {
		f    decide.Forge
		b    *margitv1.MergeBinding
		want error
	}{
		"no binding":       {forge(), nil, decide.ErrInvalid},
		"no version":       {forge(), e.binding(func(b *margitv1.MergeBinding) { b.VersionId = "" }), decide.ErrInvalid},
		"wrong digest":     {forge(), wrong, decide.ErrInvalid},
		"other client":     {forge(), e.binding(func(b *margitv1.MergeBinding) { b.ForgeClientId = "forge-2" }), decide.ErrInvalid},
		"other repository": {forge(), e.binding(func(b *margitv1.MergeBinding) { b.RepoId = pr1 }), decide.ErrOtherRepository},
		"other marker":     {forge(), e.binding(func(b *margitv1.MergeBinding) { b.Marker = "initial-" + pr1 }), wal.ErrReviewUnavailable},
		"no check":         {noCheck, e.binding(nil), nil},
		"no client":        {noClient, e.binding(nil), nil},
	} {
		e.unchanged(name, func() {
			got, err := d.CancelMerge(t.Context(), tc.f, requestID, repoID, tc.b)
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) || got.Operation != nil {
				t.Fatalf("%s: CancelMerge = %v, %v, want %v", name, got, err, tc.want)
			}
			b := e.binding(nil)
			for _, secret := range []string{client, "forge-2", b.GetOperationId(), b.GetPullRequestId(), b.GetVersionId(), b.GetMarker(), devRef, sideRef, b.GetSourceOid(), b.GetTargetOid(), b.GetActorAccountId(), b.GetActorSubject()} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("%s: %q holds %q", name, err, secret)
				}
			}
		})
	}
}

// Git that hangs, for ancestry or for the approvals, ends the attempt after 60 seconds.
func TestMergeDeadline(t *testing.T) {
	for hang := 1; hang <= 2; hang++ {
		synctest.Test(t, func(t *testing.T) {
			e := newMergeEnv(t)
			e.protect(1)
			e.approveMerge(bob, op2)
			d, slots := e.pod(nil), 0
			d.Slot = func(ctx context.Context, fn func() error) error {
				if slots++; slots < hang {
					return fn()
				}
				<-ctx.Done()
				return errors.New("signal: killed")
			}
			start := time.Now()
			e.unchanged("hung git", func() {
				_, err := e.merge(merger(d))
				if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, admission.ErrDenied) || errors.Is(err, reviewindex.ErrMergeRefused) || time.Since(start) != time.Minute || slots != hang {
					t.Errorf("Merge = %v after %v and %d slots, want a timeout after a minute", err, time.Since(start), slots)
				}
			})
		})
	}
}

// The writer's limits start after the preparation, so an attempt can commit more than 60
// seconds after it began.
func TestMergeCommitsAfterPreparation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newMergeEnv(t)
		e.protect(0)
		d := e.pod(func() { time.Sleep(5 * time.Second) })
		d.Slot = func(_ context.Context, fn func() error) error {
			time.Sleep(59 * time.Second)
			return fn()
		}
		start := time.Now()
		if got := e.must(e.merge(merger(d))); got.Operation.GetOutcome() != committed || time.Since(start) != 64*time.Second {
			t.Errorf("Merge = %v after %v, want a commit after 64 seconds", got, time.Since(start))
		}
	})
}

// The CAS lands and its reply is lost. The outcome is unknown, and the same request then
// finds its receipt.
func TestMergeUnknownOutcome(t *testing.T) {
	for name, send := range map[string]func(context.Context, *env, decide.Decider) (wal.ReviewReceipt, error){
		"merge": func(ctx context.Context, e *env, d decide.Decider) (wal.ReviewReceipt, error) {
			return merger(d).Merge(ctx, mergeBy(alice, e.binding(nil)))
		},
		"cancel": func(ctx context.Context, e *env, d decide.Decider) (wal.ReviewReceipt, error) {
			return d.CancelMerge(ctx, forge(), requestID, repoID, e.binding(nil))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMergeEnv(t)
			d := e.pod(nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cas := 0
			d.WAL = wal.NewWriter(&casHook{e.s, func() { cas++ }, cancel}, d.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
			e.s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repoID), Times: 1, Fault: fake.DropResponse()})
			if _, err := send(ctx, e, d); !errors.Is(err, wal.ErrUnknownOutcome) || cas != 1 {
				t.Fatalf("got %v after %d CASes, want ErrUnknownOutcome after one", err, cas)
			}
			seq := e.snapshot().Manifest.GetSeq()
			e.unchanged("retry", func() {
				if got, err := send(t.Context(), e, e.pod(nil)); err != nil || got.Seq != seq {
					t.Errorf("retry: %v, %v, want the receipt at seq %d", got, err, seq)
				}
			})
		})
	}
}

// The signer is neither the pusher nor the merger. A concurrent push
// makes the merge check the signer's account again before moving side.
func TestMergeSignatures(t *testing.T) {
	path, key := signerkeystest.GenerateKey(t)
	for name, suspend := range map[string]bool{"active": false, "suspended": true} {
		t.Run(name, func(t *testing.T) {
			s := signerkeystest.Register(t, fake.New(nil), fake.New(nil), key)
			e := newEnv(t)
			tip := git(t, e.src, "signed", "-c", "user.name=t", "-c", "user.email=t@example.com",
				"-c", "gpg.format=ssh", "-c", "user.signingkey="+path, "commit-tree", "-S", e.base+"^{tree}", "-p", e.base)
			e.move(carol, []string{tip}, devRef, e.source, tip)
			e.source = tip
			e.openSide(alice)
			waltest.SetRefPolicy(t, e.s, signingtest.Signer(), repoID, &margitv1.RefPolicy{Revision: ulid.New(time.Now()), Rules: []*margitv1.RefPolicyRule{
				{Ref: []byte(sideRef), RequiredSshSigners: []*margitv1.RequiredSSHSigner{{AccountId: s.AccountID, Fingerprint: key.Fingerprint[:]}}},
			}})
			cas := 0
			m := merger(e.pod(func() {
				if cas++; cas == 1 {
					e.move(dave, nil, mainRef, e.target, e.base)
					if suspend {
						s.Suspend(t)
					}
				}
			}))
			m.Refs = policy.RefChecker{Signers: policy.NewSignerChecker(s.Reader, s.Directory, []string{"rsa-sha2-512"})}
			got, err := e.merge(m)
			if suspend {
				if cas != 1 || !errors.Is(err, admission.ErrDenied) || !strings.Contains(err.Error(), "required SSH signatures") || e.side() != e.base {
					t.Errorf("Merge = %v, %v after %d CASes, want a signature denial after 1", got, err, cas)
				}
			} else if cas != 2 || err != nil || got.Operation.GetOutcome() != committed || e.side() != tip {
				t.Errorf("Merge = %v, %v after %d CASes, want a commit after 2", got, err, cas)
			}
		})
	}
}
