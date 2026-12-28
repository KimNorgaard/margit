package decide

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Both browser pages take the commits of a version of either kind, and the rules for
// approvals and merges accept what they build. Anything but one intact record gives
// neither. No writer registers an automatic version yet, so the test calls the steps that
// build the approval and the binding.
func TestBrowserVersionKinds(t *testing.T) {
	const (
		repoID, marker     = "01JF0000000000000000000000", "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
		pull, first, later = "01ARYZ6S41TSV4RRFFQ69G5FP1", "01ARYZ6S41TSV4RRFFQ69G5FV1", "01ARYZ6S41TSV4RRFFQ69G5FV2"
		operation          = "01ARYZ6S41TSV4RRFFQ69G5FM1"
		account, subject   = "01ARYZ6S41TSV4RRFFQ69G5FA1", "oidc-0123456789abcdef0123456789abcdef:alice"

		registeredBy, mergesFor = "client-7", "client-8"
	)
	source, target, older := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	bob := wal.Actor{AccountID: "01ARYZ6S41TSV4RRFFQ69G5FB1", Subject: "oidc-0123456789abcdef0123456789abcdef:bob"}
	digest := bytes.Repeat([]byte{1}, 48)
	sourceRef, targetRef := []byte("refs/heads/dev"), []byte("refs/heads/main")
	must := func(r reviewindex.Record, err error) reviewindex.Record {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	at := func(seq uint64) func(key []byte, err error) reviewindex.Record {
		return func(key []byte, err error) reviewindex.Record {
			t.Helper()
			return must(reviewindex.Record{Key: key, Seq: seq}, err)
		}
	}
	pullRequest := must(reviewindex.PullRequestRecord(pull, &margitv1.ReviewPullRequest{
		OpenerAccountId: account, OpenerSubject: subject, SourceRef: sourceRef, TargetRef: targetRef, FirstVersionId: first,
	}))
	common := []reviewindex.Record{
		at(6)(reviewindex.IntroducerKey(source, account)),
		at(6)(reviewindex.RefKey(sourceRef)),
		at(5)(reviewindex.RefKey(targetRef)),
		pullRequest,
	}
	person := func(version, base string) reviewindex.Record {
		return must(reviewindex.VersionRecord(pull, version, 7, &margitv1.ReviewVersion{
			AuthorAccountId: account, AuthorSubject: subject, SourceOid: source, TargetOid: target, MergeBase: base,
		}))
	}
	automatic := func(version, previous, base string) reviewindex.Record {
		return must(reviewindex.AutomaticVersionRecord(pull, version, 7, &margitv1.ReviewAutomaticVersion{
			ForgeClientId: registeredBy, PreviousVersionId: previous, SourceSeq: 6, SourceOid: source, TargetOid: target, MergeBase: base,
		}))
	}
	malformed := automatic(later, first, target)
	malformed.UncheckedValue = []byte("garbage")
	errAny := errors.New("any failure other than ErrNotRegistered")

	for name, tc := range map[string]struct {
		schema  uint32
		version string
		base    string
		records []reviewindex.Record
		want    error
	}{
		"person":                 {5, later, target, []reviewindex.Record{person(later, target)}, nil},
		"person, version 4":      {4, later, target, []reviewindex.Record{person(later, target)}, nil},
		"automatic":              {5, later, target, []reviewindex.Record{automatic(later, first, target)}, nil},
		"automatic, diverged":    {5, later, older, []reviewindex.Record{automatic(later, first, older)}, nil},
		"automatic, version 4":   {4, later, target, []reviewindex.Record{automatic(later, first, target)}, reviewindex.ErrNode},
		"neither":                {5, later, target, nil, register.ErrNotRegistered},
		"both":                   {5, later, target, []reviewindex.Record{person(later, target), automatic(later, first, target)}, reviewindex.ErrRecord},
		"malformed":              {5, later, target, []reviewindex.Record{malformed}, reviewindex.ErrRecord},
		"automatic as the first": {5, first, target, []reviewindex.Record{automatic(first, later, target)}, errAny},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(time.Now)
			records := slices.Concat(common, tc.records)
			slices.SortFunc(records, func(a, b reviewindex.Record) int { return bytes.Compare(a.Key, b.Key) })
			m := waltest.ReviewManifest(t, s, repoID, marker, tc.schema, 7, records...)
			m.Refs = []*margitv1.Ref{{Name: sourceRef, Oid: source}, {Name: targetRef, Oid: target}}
			snap := manifest.Snapshot{Manifest: m}
			d := Decider{WAL: wal.NewWriter(s, wal.NewGuard(s, nil), nil, time.Now).WithReviewMarkers(map[string]string{repoID: marker})}
			refused := func(err error) bool {
				if errors.Is(tc.want, errAny) {
					return err != nil && !errors.Is(err, register.ErrNotRegistered)
				}
				return errors.Is(err, tc.want)
			}

			approval, err := d.pageApproval(t.Context(), snap, BrowserVersion{RepositoryID: repoID, PullRequestID: pull, VersionID: tc.version}, 0)
			if tc.want != nil {
				if !refused(err) || approval != nil {
					t.Errorf("approval %v, %v, want only %v", approval, err, tc.want)
				}
			} else if want := (&margitv1.Approve{
				PullRequestId: pull, VersionId: tc.version, SourceRef: sourceRef, TargetRef: targetRef,
				SourceOid: source, TargetOid: target, MergeBase: tc.base,
			}); err != nil || !proto.Equal(approval, want) {
				t.Errorf("approval %v, %v, want %v", approval, err, want)
			} else if err := reviewindex.CheckEligible(t.Context(), d.WAL.ReviewReads(), reviewindex.Tree{RepoID: repoID, ManifestVersion: tc.schema, Review: m.GetReview()}, bob.AccountID, approval, []string{source}); err != nil {
				t.Errorf("CheckEligible = %v, want the approval accepted", err)
			}

			ticket := &margitv1.MergeTicket{
				RepoId: repoID, PullRequestId: pull, VersionId: tc.version, OperationId: operation, ForgeClientId: mergesFor, RequestDigest: digest,
			}
			reads := d.WAL.ReviewReads()
			binding, err := d.mergeBinding(t.Context(), snap, bob, BrowserMerge{Ticket: ticket}, reads)
			if tc.want != nil {
				if !refused(err) || binding != nil {
					t.Errorf("binding %v, %v, want only %v", binding, err, tc.want)
				}
				return
			}
			if want := (&margitv1.MergeBinding{
				OperationId: operation, RequestDigest: digest, Marker: marker, ForgeClientId: mergesFor,
				RepoId: repoID, PullRequestId: pull, VersionId: tc.version, SourceRef: sourceRef, TargetRef: targetRef,
				SourceOid: source, TargetOid: target, MergeBase: tc.base, ActorAccountId: bob.AccountID, ActorSubject: bob.Subject,
			}); err != nil || !proto.Equal(binding, want) {
				t.Fatalf("binding %v, %v, want %v", binding, err, want)
			}

			// Only a fast-forward can merge, whoever registered the version.
			var want error
			if tc.base != target {
				want = reviewindex.ErrMergeRefused
			}
			if err := wal.CheckMergeable(t.Context(), reads, repoID, m, binding); !errors.Is(err, want) {
				t.Errorf("CheckMergeable = %v, want %v", err, want)
			}
		})
	}
}
