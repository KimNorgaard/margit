package wal

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// No release accepts version 4 yet, so the writer's exported methods refuse a
// manifest with a ref policy before any upload, in every schema version.
func TestWriterRefusesRefPolicy(t *testing.T) {
	for version, want := range map[uint32]error{1: manifest.ErrCorrupt, 2: manifest.ErrCorrupt, 3: manifest.ErrCorrupt, 4: manifest.ErrSchemaVersion} {
		s, w, snap := reviewSnapshot(t)
		if version == manifest.ReviewSchemaVersion {
			// Without valid review state, version 3 would be refused for that.
			snap.Manifest.Review = withReview(t, snap.Manifest, 1).GetReview()
		}
		snap.Manifest.SchemaVersion = version
		snap.Manifest.RefPolicy = &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV"}
		snap.Manifest.Refs = []*margitv1.Ref{{Name: refName(1), Oid: oldOID}}

		updates := []*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), NewOid: "1111111111111111111111111111111111111111"}}
		if _, err := w.Push(t.Context(), Actor{}, reviewRepo, snap, updates, nil, nil); !errors.Is(err, want) {
			t.Errorf("version %d: Push = %v, want %v", version, err, want)
		}
		if _, err := w.SetVisibility(t.Context(), Actor{}, reviewRepo, snap, margitv1.Visibility_VISIBILITY_PUBLIC); !errors.Is(err, want) {
			t.Errorf("version %d: SetVisibility = %v, want %v", version, err, want)
		}
		if _, err := w.SetDefaultBranch(t.Context(), Actor{}, reviewRepo, snap, refName(1)); !errors.Is(err, want) {
			t.Errorf("version %d: SetDefaultBranch = %v, want %v", version, err, want)
		}
		if n := countObjects(t, s); n != 1 {
			t.Errorf("version %d: %d objects stored, want only the manifest", version, n)
		}
	}
}

// withPolicy returns a version 4 manifest to commit on m, with a valid ref policy
// that requires approvals on one branch, and review state if review is set.
func withPolicy(t *testing.T, m *margitv1.Manifest, review bool, approvals uint64) *margitv1.Manifest {
	t.Helper()
	next, err := nextManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	if review {
		next = withReview(t, m, 1)
	}
	next.SchemaVersion = 4
	next.RefPolicy = &margitv1.RefPolicy{
		Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV",
		Rules:    []*margitv1.RefPolicyRule{{Ref: []byte("refs/heads/main"), RequiredApprovals: approvals}},
	}
	return next
}

// One Entry of each type but SetRefPolicy, and a merge, go through several
// attempts, as in a push that retries. Each stored entry must sign the ref policy and the review state of its
// own manifest, and the guard must accept that manifest and no other policy.
func TestAttemptSignsRefPolicy(t *testing.T) {
	const (
		id                   = "01ARYZ6S41TSV4RRFFQ69G5FA1"
		fixtureULID          = "01ARYZ6S41TSV4RRFFQ69G5FA4"
		reporterCredentialID = "01ARYZ6S41TSV4RRFFQ69G5FA2"
	)
	actor := Actor{Subject: authn.HumanSubject("https://issuer.example", "alice"), AccountID: "01ARYZ6S41TSV4RRFFQ69G5FA0", TokenID: fixtureULID}
	reporter := Actor{Subject: "serviceaccount:ci", TokenID: reporterCredentialID}
	version := &margitv1.ReviewVersion{
		AuthorAccountId: actor.AccountID, AuthorSubject: actor.Subject,
		SourceOid: strings.Repeat("a", 40), TargetOid: strings.Repeat("b", 40), MergeBase: strings.Repeat("c", 40),
	}
	binding := &margitv1.MergeBinding{
		OperationId: id, RequestDigest: bytes.Repeat([]byte{3}, 48), Marker: "initial-" + id, ForgeClientId: "forge-1",
		RepoId: reviewRepo, PullRequestId: id, VersionId: id,
		SourceRef: []byte("refs/heads/topic"), TargetRef: []byte("refs/heads/main"),
		SourceOid: version.GetSourceOid(), TargetOid: version.GetTargetOid(), MergeBase: version.GetTargetOid(),
		ActorAccountId: actor.AccountID, ActorSubject: actor.Subject,
	}
	bodies := map[string]*margitv1.Entry{
		"push": {Body: &margitv1.Entry_Push{Push: &margitv1.Push{}}},
		"merge": {Body: &margitv1.Entry_Push{Push: &margitv1.Push{
			Updates: []*margitv1.RefUpdate{{Ref: binding.GetTargetRef(), OldOid: binding.GetTargetOid(), NewOid: binding.GetSourceOid()}},
			Merge:   binding,
		}}},
		"cancel merge":      {Body: &margitv1.Entry_CancelMerge{CancelMerge: &margitv1.CancelMerge{Merge: binding}}},
		"create repository": {Body: &margitv1.Entry_CreateRepository{CreateRepository: &margitv1.CreateRepository{}}},
		"default branch":    {Body: &margitv1.Entry_SetDefaultBranch{SetDefaultBranch: &margitv1.SetDefaultBranch{}}},
		"visibility":        {Body: &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{}}},
		"enable review":     {Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{Marker: "initial-" + id}}},
		"register pull request": {Body: &margitv1.Entry_RegisterPullRequest{RegisterPullRequest: &margitv1.RegisterPullRequest{
			PullRequestId: id,
			PullRequest: &margitv1.ReviewPullRequest{
				OpenerAccountId: actor.AccountID, OpenerSubject: actor.Subject,
				SourceRef: []byte("refs/heads/topic"), TargetRef: []byte("refs/heads/main"), FirstVersionId: id,
			},
			FirstVersion: version,
		}}},
		"register version": {Body: &margitv1.Entry_RegisterVersion{RegisterVersion: &margitv1.RegisterVersion{PullRequestId: id, VersionId: id, Version: version}}},
		"approve": {Body: &margitv1.Entry_Approve{Approve: &margitv1.Approve{
			OperationId: id, RequestDigest: bytes.Repeat([]byte{1}, 48), PullRequestId: id, VersionId: id,
			SourceRef: []byte("refs/heads/topic"), TargetRef: []byte("refs/heads/main"),
			SourceOid: version.GetSourceOid(), TargetOid: version.GetTargetOid(), MergeBase: version.GetMergeBase(),
			Approval: &margitv1.ReviewApproval{
				ReviewerSubject: actor.Subject, TokenId: actor.TokenID, CredentialIssuedAt: timestamppb.New(ulid.Time(actor.TokenID)),
			},
		}}},
		"withdraw": {Body: &margitv1.Entry_Withdraw{Withdraw: &margitv1.Withdraw{
			OperationId: id, RequestDigest: bytes.Repeat([]byte{2}, 48), PullRequestId: id, VersionId: id, ReviewerAccountId: actor.AccountID,
			Withdrawal: &margitv1.ReviewWithdrawal{WithdrawerAccountId: actor.AccountID, WithdrawerSubject: actor.Subject},
		}}},
		"report check": {Body: &margitv1.Entry_ReportCheck{ReportCheck: &margitv1.ReportCheck{
			Commit: strings.Repeat("a", 40),
			Result: &margitv1.ReviewCheckResult{
				Context: "ci/build", State: margitv1.CheckState_CHECK_STATE_SUCCESS, Id: id,
				ReporterSubject: reporter.Subject, TokenId: reporter.TokenID,
			},
		}}},
	}

	// SetRefPolicy can't be reused, because it fits only the manifest with the
	// policy it sets. TestCommitSetRefPolicy covers it.
	oneof := (&margitv1.Entry{}).ProtoReflect().Descriptor().Oneofs().ByName("body")
	types := map[protoreflect.Name]bool{}
	for _, e := range bodies {
		types[e.ProtoReflect().WhichOneof(oneof).Name()] = true
	}
	if n := oneof.Fields().Len() - 1; len(types) != n || types["set_ref_policy"] {
		t.Errorf("%d body types tested, want all %d but SetRefPolicy", len(types), n)
	}
	for body, e := range bodies {
		// A cancellation names the forge client and no person or token, and a report
		// names a service account.
		actor := actor
		switch {
		case e.GetCancelMerge() != nil:
			actor = Actor{Subject: "forge:forge-1", RequestID: id}
		case e.GetReportCheck() != nil:
			actor = reporter
		}
		for name, review := range map[string]bool{"without review": false, "with review": true} {
			t.Run(body+"/"+name, func(t *testing.T) {
				s, w, snap := reviewSnapshot(t)
				g := NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
				unprotected := withPolicy(t, snap.Manifest, review, 0)
				unprotected.SchemaVersion, unprotected.RefPolicy = 2, nil
				if review {
					unprotected.SchemaVersion = manifest.ReviewSchemaVersion
				}

				// The caller's entry starts with a hash that no manifest here has.
				e := proto.CloneOf(e)
				e.RefPolicySha384 = bytes.Repeat([]byte{10}, 48)
				hashes := map[string]bool{}
				for _, tc := range []struct {
					name string
					next *margitv1.Manifest
					want error
				}{
					// The manifest encoder refuses version 4, so only the entry is
					// stored.
					{"first policy", withPolicy(t, snap.Manifest, review, 1), manifest.ErrSchemaVersion},
					{"second policy", withPolicy(t, snap.Manifest, review, 2), manifest.ErrSchemaVersion},
					{"no policy", unprotected, nil},
				} {
					if _, _, err := w.attempt(t.Context(), actor, reviewRepo, snap, tc.next, time.Now(), e, nil, nil, true); !errors.Is(err, tc.want) {
						t.Fatalf("%s: attempt = %v, want %v", tc.name, err, tc.want)
					}
					if len(tc.next.GetEntries()) != 1 {
						t.Fatalf("%s: entries = %v, want one", tc.name, tc.next.GetEntries())
					}
					_, got, err := Read(t.Context(), s, g.v, reviewRepo, tc.next.GetEntries()[0])
					if err != nil {
						t.Fatalf("%s: Read: %v", tc.name, err)
					}
					if a := (Actor{Subject: got.GetActor(), TokenID: got.GetActorTokenId(), RequestID: got.GetRequestId(), AccountID: got.GetActorAccountId()}); a != actor {
						t.Errorf("%s: the entry's actor = %+v, want %+v", tc.name, a, actor)
					}
					if err := CheckRefPolicyHash(tc.next, got); err != nil {
						t.Errorf("%s: the entry %v", tc.name, err)
					}
					if signed := len(got.GetReviewSha384()) > 0; signed != review {
						t.Errorf("%s: the entry signs review state: %t, want %t", tc.name, signed, review)
					}
					if err := g.check(t.Context(), reviewRepo, tc.next); err != nil {
						t.Errorf("%s: the guard refuses the manifest: %v", tc.name, err)
					}
					hashes[string(got.GetRefPolicySha384())] = true
				}
				if len(hashes) != 3 || !hashes[""] {
					t.Errorf("%d different ref policy hashes, want two and an empty one", len(hashes))
				}
			})
		}
	}
}

// The guard refuses a policy, or its absence, that the head entry doesn't sign,
// also without a state hash. Every substitute is valid, so only the signed hash
// refuses it. Read can't decode version 4 yet, so this calls check.
func TestGuardChecksRefPolicy(t *testing.T) {
	for name, tc := range map[string]struct {
		unprotected bool // The entry signs no policy.
		edit        func(m *margitv1.Manifest)
		want        string
	}{
		"removed": {edit: func(m *margitv1.Manifest) { m.RefPolicy = nil }, want: "signs a ref policy, and the manifest has none"},
		"added": {unprotected: true, edit: func(m *margitv1.Manifest) {
			m.RefPolicy = &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV"}
		}, want: "signs no ref policy, and the manifest has one"},
		"emptied":           {edit: func(m *margitv1.Manifest) { m.RefPolicy.Rules = nil }, want: "signs another ref policy"},
		"other approvals":   {edit: func(m *margitv1.Manifest) { m.RefPolicy.Rules[0].RequiredApprovals = 0 }, want: "signs another ref policy"},
		"earlier revision":  {edit: func(m *margitv1.Manifest) { m.RefPolicy.Revision = "01ARYZ6S41TSV4RRFFQ69G5FAA" }, want: "signs another ref policy"},
		"unchanged":         {edit: func(*margitv1.Manifest) {}},
		"unchanged absence": {unprotected: true, edit: func(*margitv1.Manifest) {}},
	} {
		for state, noState := range map[string]bool{"state hash": false, "no state hash": true} {
			for with, review := range map[string]bool{"without review": false, "with review": true} {
				t.Run(name+"/"+state+"/"+with, func(t *testing.T) {
					s, w, snap := reviewSnapshot(t)
					g := NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
					m := withPolicy(t, snap.Manifest, review, 1)
					if tc.unprotected {
						m.RefPolicy = nil
					}
					policy, err := hashOf(m)
					if err != nil {
						t.Fatal(err)
					}
					e := &margitv1.Entry{Seq: m.GetSeq(), RepoId: reviewRepo, RefPolicySha384: policy}
					if review {
						if e.ReviewSha384, err = ReviewHash(reviewRepo, m); err != nil {
							t.Fatal(err)
						}
					}
					if !noState {
						if e.StateSha384, err = StateHash(m); err != nil {
							t.Fatal(err)
						}
					}
					b, err := Encode(e, signingtest.Signer())
					if err != nil {
						t.Fatal(err)
					}
					ref, err := w.upload(t.Context(), entryPrefix(reviewRepo, m.GetSeq())+"01ARYZ6S41TSV4RRFFQ69G5FAV", bytes.NewReader(b))
					if err != nil {
						t.Fatal(err)
					}
					m.Entries = []*margitv1.ObjectRef{ref}

					tc.edit(m)
					err = g.check(t.Context(), reviewRepo, m)
					if tc.want == "" {
						if err != nil {
							t.Fatalf("check = %v, want nil", err)
						}
						return
					}
					if !errors.Is(err, errForged) || !strings.HasSuffix(err.Error(), tc.want) {
						t.Errorf("check = %v, want errForged that ends in %q", err, tc.want)
					}
				})
			}
		}
	}
}

// hashOf returns the hash of m's policy, or nil if m has none.
func hashOf(m *margitv1.Manifest) ([]byte, error) {
	if m.GetRefPolicy() == nil {
		return nil, nil
	}
	return RefPolicyHash(m.GetRefPolicy())
}

// An invalid policy stops an attempt before the first upload, also when the
// reused entry holds a hash from a valid one.
func TestAttemptInvalidRefPolicy(t *testing.T) {
	for name, edit := range map[string]func(p *margitv1.RefPolicy){
		"empty":        func(p *margitv1.RefPolicy) { p.Reset() },
		"invalid rule": func(p *margitv1.RefPolicy) { p.Rules[0].Ref = []byte("refs/heads/*") },
	} {
		for with, review := range map[string]bool{"without review": false, "with review": true} {
			t.Run(name+"/"+with, func(t *testing.T) {
				s, w, snap := reviewSnapshot(t)
				next := withPolicy(t, snap.Manifest, review, 1)
				signed, err := RefPolicyHash(next.GetRefPolicy())
				if err != nil {
					t.Fatal(err)
				}
				edit(next.GetRefPolicy())

				e := &margitv1.Entry{RefPolicySha384: signed}
				if _, _, err := w.attempt(t.Context(), Actor{}, reviewRepo, snap, next, time.Now(), e, nil, nil, true); !errors.Is(err, manifest.ErrRefPolicy) {
					t.Errorf("attempt = %v, want ErrRefPolicy", err)
				}
				if e.GetRefPolicySha384() != nil {
					t.Errorf("entry keeps the ref policy hash %x", e.GetRefPolicySha384())
				}
				if n := countObjects(t, s); n != 1 {
					t.Errorf("%d objects stored, want only the manifest", n)
				}
			})
		}
	}
}

// An entry that sets a policy signs the policy and the review state of its
// manifest, and advances a complete review index. One whose manifest holds
// another policy, or none, stops before the first upload.
func TestCommitSetRefPolicy(t *testing.T) {
	policy := func(revision string, approvals uint64) *margitv1.RefPolicy {
		return &margitv1.RefPolicy{Revision: revision, Rules: []*margitv1.RefPolicyRule{{Ref: []byte("refs/heads/main"), RequiredApprovals: approvals}}}
	}
	const oldRevision, newRevision = "01ARYZ6S41TSV4RRFFQ69G5FAV", "01ARYZ6S41TSV4RRFFQ69G5FAW"
	for name, tc := range map[string]struct {
		old, stored *margitv1.RefPolicy
		want        error
	}{
		// The manifest encoder refuses version 4, so an attempt that isn't refused
		// earlier ends there.
		"first policy":    {nil, policy(newRevision, 1), manifest.ErrSchemaVersion},
		"replaced policy": {policy(oldRevision, 2), policy(newRevision, 1), manifest.ErrSchemaVersion},
		"other rules":     {nil, policy(newRevision, 0), manifest.ErrRefPolicy},
		"old policy kept": {policy(oldRevision, 2), policy(oldRevision, 2), manifest.ErrRefPolicy},
		"no policy":       {nil, nil, manifest.ErrRefPolicy},
	} {
		for with, review := range map[string]bool{"without review": false, "with review": true} {
			t.Run(name+"/"+with, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, w, snap := indexedSnapshot(t)
					if !review {
						snap.Manifest.Review = nil
					}
					snap.Manifest.RefPolicy = tc.old
					next, err := nextManifest(snap.Manifest)
					if err != nil {
						t.Fatal(err)
					}
					next.SchemaVersion, next.RefPolicy = 4, tc.stored

					e := &margitv1.Entry{Body: &margitv1.Entry_SetRefPolicy{SetRefPolicy: &margitv1.SetRefPolicy{Old: tc.old, New: policy(newRevision, 1)}}}
					nodes, err := w.prepareAttempt(t.Context(), Actor{}, reviewRepo, snap.Manifest, next, e, Review{}, nil)
					if err != nil {
						t.Fatal(err)
					}
					if _, _, err := w.attempt(t.Context(), Actor{}, reviewRepo, snap, next, time.Now(), e, nodes, nil, false); !errors.Is(err, tc.want) {
						t.Fatalf("attempt = %v, want %v", err, tc.want)
					}
					if errors.Is(tc.want, manifest.ErrRefPolicy) {
						if len(s.puts) != 0 {
							t.Errorf("sent %v, want nothing", s.puts)
						}
						return
					}
					g := NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
					if err := g.check(t.Context(), reviewRepo, next); err != nil {
						t.Errorf("the guard refuses the manifest: %v", err)
					}
					if review && next.GetReview().GetThroughSeq() != next.GetSeq() {
						t.Errorf("the index ends at %d, want %d", next.GetReview().GetThroughSeq(), next.GetSeq())
					}
				})
			})
		}
	}
}
