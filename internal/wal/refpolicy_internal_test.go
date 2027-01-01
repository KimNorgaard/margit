package wal

import (
	"bytes"
	"encoding/hex"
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
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// These hashes were computed outside Go from Spec 4, section 3.6. A second
// rule follows the optional lists so its ref length is part of every vector.
func TestRefPolicyHashPins(t *testing.T) {
	checks := []*margitv1.RequiredCheck{{Context: "ci/test", Reporter: "serviceaccount:ci"}}
	fp := make([]byte, 32)
	for i := range fp {
		fp[i] = byte(i)
	}
	pins := []*margitv1.RequiredSSHSigner{
		{AccountId: "01ARYZ6S41TSV4RRFFQ69G5FAW", Fingerprint: bytes.Repeat([]byte{0xff}, 32)},
		{AccountId: "01ARYZ6S41TSV4RRFFQ69G5FAX", Fingerprint: fp},
	}

	for name, tc := range map[string]struct {
		checks []*margitv1.RequiredCheck
		pins   []*margitv1.RequiredSSHSigner
		want   string
	}{
		"neither": {nil, nil, "8d7256af3f17300715a57a17a86c2d1dd02d18522ed758b6dce44c44610df942f18432b2854084bf88f377381a98091a"},
		"checks":  {checks, nil, "1fc6595a74325be007a7bbe091e89d01f6cb94d739df55551db5ca7eef6366c2dffaa63e9d5bba4ed5cf46ffbda12347"},
		"pins":    {nil, pins, "8ab479575b81b2cb0d21f32d337f38327f1fac4150af2d7ebe2f3548c1582e3c0caa869cfc0e950be7cd0db00ed8a9f0"},
		"both":    {checks, pins, "8e52aba4494f9c728caf33ce759320f141c22ab461dde75889ec2e11c9e261a8fb1b70e388b04a3bf3107bc225884e38"},
	} {
		p := &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{
			{Ref: []byte("refs/heads/main"), RequiredApprovals: 2, RequiredChecks: tc.checks, RequiredSshSigners: tc.pins},
			{Ref: []byte("refs/heads/next")},
		}}
		hash, err := RefPolicyHash(p)
		if err != nil || hex.EncodeToString(hash) != tc.want {
			t.Errorf("%s: hash = %x, %v, want %s", name, hash, err, tc.want)
		}

		// A signed entry from a later writer may introduce pins.
		e := &margitv1.Entry{RefPolicySha384: hash, Body: &margitv1.Entry_SetRefPolicy{SetRefPolicy: &margitv1.SetRefPolicy{New: p}}}
		if err := checkSetRefPolicy(e); err != nil {
			t.Errorf("%s: SetRefPolicy: %v", name, err)
		}
		if err := CheckRefPolicyHash(&margitv1.Manifest{RefPolicy: p}, e); err != nil {
			t.Errorf("%s: CheckRefPolicyHash: %v", name, err)
		}
	}
}

// The writer's exported methods refuse a manifest before any upload if its schema
// version can't hold its ref policy, or isn't known, or if the policy is invalid.
func TestWriterRefusesRefPolicy(t *testing.T) {
	for version, want := range map[uint32]error{1: manifest.ErrCorrupt, 2: manifest.ErrCorrupt, 3: manifest.ErrCorrupt, 4: manifest.ErrRefPolicy, 6: manifest.ErrSchemaVersion} {
		s, w, snap := reviewSnapshot(t)
		if version == manifest.ReviewSchemaVersion {
			// Without valid review state, version 3 would be refused for that.
			snap.Manifest.Review = withReview(t, snap.Manifest, 1).GetReview()
		}
		snap.Manifest.SchemaVersion = version
		snap.Manifest.RefPolicy = &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV"}
		if version == manifest.RefPolicySchemaVersion {
			snap.Manifest.RefPolicy.Revision = ""
		}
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

// removePolicy leaves m as a valid manifest without a ref policy.
func removePolicy(m *margitv1.Manifest) {
	m.SchemaVersion, m.RefPolicy = manifest.SchemaVersion, nil
	if m.GetReview() != nil {
		m.SchemaVersion = manifest.ReviewSchemaVersion
	}
}

// One Entry of each type that this test can write, and a merge, go through several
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
	// policy it sets. TestCommitSetRefPolicy covers it. RegisterAutomaticVersion fits
	// only version 5, which TestRegisterAutomaticVersion covers.
	oneof := (&margitv1.Entry{}).ProtoReflect().Descriptor().Oneofs().ByName("body")
	types := map[protoreflect.Name]bool{}
	for _, e := range bodies {
		types[e.ProtoReflect().WhichOneof(oneof).Name()] = true
	}
	if n := oneof.Fields().Len() - 2; len(types) != n || types["set_ref_policy"] || types["register_automatic_version"] {
		t.Errorf("%d body types tested, want %d, all but SetRefPolicy and RegisterAutomaticVersion", len(types), n)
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

				// The caller's entry starts with a hash that no manifest here has.
				e := proto.CloneOf(e)
				e.RefPolicySha384 = bytes.Repeat([]byte{10}, 48)
				hashes := map[string]bool{}
				for _, name := range []string{"no policy", "first policy", "second policy"} {
					next := withPolicy(t, snap.Manifest, review, uint64(len(hashes)))
					if name == "no policy" {
						removePolicy(next)
					}
					var err error
					if snap, _, err = w.attempt(t.Context(), actor, reviewRepo, snap, next, time.Now(), e, newEntryKey(reviewRepo, next.GetSeq(), time.Now()), nil, nil, true); err != nil {
						t.Fatalf("%s: attempt: %v", name, err)
					}
					_, got, err := Read(t.Context(), s, g.v, reviewRepo, next.GetEntries()[len(hashes)])
					if err != nil {
						t.Fatalf("%s: Read: %v", name, err)
					}
					if a := (Actor{Subject: got.GetActor(), TokenID: got.GetActorTokenId(), RequestID: got.GetRequestId(), AccountID: got.GetActorAccountId()}); a != actor {
						t.Errorf("%s: the entry's actor = %+v, want %+v", name, a, actor)
					}
					if err := CheckRefPolicyHash(next, got); err != nil {
						t.Errorf("%s: the entry %v", name, err)
					}
					if signed := len(got.GetReviewSha384()) > 0; signed != review {
						t.Errorf("%s: the entry signs review state: %t, want %t", name, signed, review)
					}
					if stored, err := g.Read(t.Context(), reviewRepo); err != nil || !proto.Equal(stored.Manifest, next) {
						t.Errorf("%s: stored manifest = %v, %v, want %v", name, stored.Manifest, err, next)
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
// refuses it.
func TestGuardChecksRefPolicy(t *testing.T) {
	for name, tc := range map[string]struct {
		unprotected bool // The entry signs no policy.
		edit        func(m *margitv1.Manifest)
		want        string
	}{
		"removed": {edit: removePolicy, want: "signs a ref policy, and the manifest has none"},
		"added": {unprotected: true, edit: func(m *margitv1.Manifest) {
			m.SchemaVersion, m.RefPolicy = 4, &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV"}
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
						removePolicy(m)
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
					if b, err = manifest.Encode(reviewRepo, m); err != nil {
						t.Fatal(err)
					}
					if _, err := s.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
						t.Fatal(err)
					}
					got, err := g.Read(t.Context(), reviewRepo)
					if tc.want == "" {
						if err != nil || !proto.Equal(got.Manifest, m) {
							t.Fatalf("Read = %v, %v, want %v", got.Manifest, err, m)
						}
						return
					}
					if !errors.Is(err, ErrStateRefused) || !strings.HasSuffix(err.Error(), tc.want) {
						t.Errorf("Read = %v, want ErrStateRefused that ends in %q", err, tc.want)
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
				if _, _, err := w.attempt(t.Context(), Actor{}, reviewRepo, snap, next, time.Now(), e, newEntryKey(reviewRepo, next.GetSeq(), time.Now()), nil, nil, true); !errors.Is(err, manifest.ErrRefPolicy) {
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

// A non-policy write also compares the candidate with the actual base.
func TestAttemptRefusesNewSigner(t *testing.T) {
	s, w, snap := reviewSnapshot(t)
	next := withPolicy(t, snap.Manifest, false, 1)
	next.RefPolicy.Rules[0].RequiredSshSigners = []*margitv1.RequiredSSHSigner{
		{AccountId: next.GetRefPolicy().GetRevision(), Fingerprint: make([]byte, 32)},
	}
	e := &margitv1.Entry{Body: &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{}}}
	_, _, err := w.attempt(t.Context(), Actor{}, reviewRepo, snap, next, time.Now(), e, newEntryKey(reviewRepo, next.GetSeq(), time.Now()), nil, nil, true)
	if !errors.Is(err, manifest.ErrRefPolicy) || countObjects(t, s) != 1 {
		t.Errorf("attempt: %v, want ErrRefPolicy and no uploads", err)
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
		"first policy":    {nil, policy(newRevision, 1), nil},
		"replaced policy": {policy(oldRevision, 2), policy(newRevision, 1), nil},
		"other rules":     {nil, policy(newRevision, 0), manifest.ErrRefPolicy},
		"old policy kept": {policy(oldRevision, 2), policy(oldRevision, 2), manifest.ErrRefPolicy},
		"no policy":       {nil, nil, manifest.ErrRefPolicy},
	} {
		for with, review := range map[string]bool{"without review": false, "with review": true} {
			t.Run(name+"/"+with, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, w, snap := indexedSnapshot(t)
					if !review {
						snap.Manifest.SchemaVersion, snap.Manifest.Review = manifest.SchemaVersion, nil
					}
					if tc.old != nil {
						snap.Manifest.SchemaVersion, snap.Manifest.RefPolicy = 4, tc.old
					}
					next, err := nextManifest(snap.Manifest)
					if err != nil {
						t.Fatal(err)
					}
					if tc.stored != nil {
						next.SchemaVersion, next.RefPolicy = 4, tc.stored
					}

					e := &margitv1.Entry{Body: &margitv1.Entry_SetRefPolicy{SetRefPolicy: &margitv1.SetRefPolicy{Old: tc.old, New: policy(newRevision, 1)}}}
					got, err := w.commitEntry(t.Context(), Actor{}, reviewRepo, snap, next, time.Now(), e, nil)
					if !errors.Is(err, tc.want) {
						t.Fatalf("commitEntry = %v, want %v", err, tc.want)
					}
					if tc.want != nil {
						if len(s.puts) != 0 {
							t.Errorf("sent %v, want nothing", s.puts)
						}
						return
					}
					if len(s.puts) != 2 || !proto.Equal(next.GetReview().GetRoot(), snap.Manifest.GetReview().GetRoot()) {
						t.Errorf("sent %v with root %v, want the entry and the manifest with %v", s.puts, next.GetReview().GetRoot(), snap.Manifest.GetReview().GetRoot())
					}
					g := NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
					if stored, err := g.Read(t.Context(), reviewRepo); err != nil || stored.Version != got.Version || !proto.Equal(stored.Manifest, next) {
						t.Errorf("stored manifest = %v, %v, want %v", stored.Manifest, err, next)
					}
					if review && next.GetReview().GetThroughSeq() != next.GetSeq() {
						t.Errorf("the index ends at %d, want %d", next.GetReview().GetThroughSeq(), next.GetSeq())
					}
				})
			})
		}
	}
}
