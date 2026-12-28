package register

import (
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// lookedUp has the records of a pull request and of its later version, of both kinds
// and with the same commits.
type lookedUp struct {
	pull      *margitv1.ReviewPullRequest
	person    *margitv1.ReviewVersion
	automatic *margitv1.ReviewAutomaticVersion

	pullRecord, personRecord, automaticRecord, firstAutomaticRecord reviewindex.Record
}

const (
	automaticRepo   = "01JF0000000000000000000000"
	automaticMarker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
	automaticPull   = "01ARYZ6S41TSV4RRFFQ69G5FP1"
	firstID         = "01ARYZ6S41TSV4RRFFQ69G5FV1"
	laterID         = "01ARYZ6S41TSV4RRFFQ69G5FV2"
)

func newLookedUp(t *testing.T) lookedUp {
	t.Helper()
	must := func(r reviewindex.Record, err error) reviewindex.Record {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	const account, subject = "01ARYZ6S41TSV4RRFFQ69G5FA1", "oidc-0123456789abcdef0123456789abcdef:alice"
	source, target, base := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	l := lookedUp{
		pull: &margitv1.ReviewPullRequest{
			OpenerAccountId: account, OpenerSubject: subject,
			SourceRef: []byte("refs/heads/dev"), TargetRef: []byte("refs/heads/main"), FirstVersionId: firstID,
		},
		person:    &margitv1.ReviewVersion{AuthorAccountId: account, AuthorSubject: subject, SourceOid: source, TargetOid: target, MergeBase: base},
		automatic: &margitv1.ReviewAutomaticVersion{ForgeClientId: "forge", PreviousVersionId: firstID, SourceSeq: 6, SourceOid: source, TargetOid: target, MergeBase: base},
	}
	l.pullRecord = must(reviewindex.PullRequestRecord(automaticPull, l.pull))
	l.personRecord = must(reviewindex.VersionRecord(automaticPull, laterID, 7, l.person))
	l.automaticRecord = must(reviewindex.AutomaticVersionRecord(automaticPull, laterID, 7, l.automatic))
	other := proto.CloneOf(l.automatic)
	other.PreviousVersionId = laterID
	l.firstAutomaticRecord = must(reviewindex.AutomaticVersionRecord(automaticPull, firstID, 7, other))
	return l
}

func automaticID(version string) ID {
	return ID{RepositoryID: automaticRepo, Marker: automaticMarker, PullRequestID: automaticPull, VersionID: version}
}

// Get returns a version of either kind, and fails unless exactly one intact record
// holds it.
func TestGetVersionKinds(t *testing.T) {
	l := newLookedUp(t)
	errAny := errors.New("any failure other than ErrNotRegistered")
	for name, tc := range map[string]struct {
		version uint32
		records []reviewindex.Record
		id      string
		fault   fake.Fault
		want    Registration
		err     error
	}{
		"person":               {version: 5, records: []reviewindex.Record{l.pullRecord, l.personRecord}, want: Registration{PullRequest: l.pull, Version: l.person}},
		"person, version 4":    {version: 4, records: []reviewindex.Record{l.pullRecord, l.personRecord}, want: Registration{PullRequest: l.pull, Version: l.person}},
		"automatic":            {version: 5, records: []reviewindex.Record{l.pullRecord, l.automaticRecord}, want: Registration{PullRequest: l.pull, Automatic: l.automatic}},
		"automatic, version 4": {version: 4, records: []reviewindex.Record{l.pullRecord, l.automaticRecord}, err: reviewindex.ErrNode},
		"neither":              {version: 5, records: []reviewindex.Record{l.pullRecord}, err: ErrNotRegistered},
		"person alone":         {version: 5, records: []reviewindex.Record{l.personRecord}, err: errAny},
		"person alone, v4":     {version: 4, records: []reviewindex.Record{l.personRecord}, err: errAny},
		"automatic alone":      {version: 5, records: []reviewindex.Record{l.automaticRecord}, err: errAny},
		"both":                 {version: 5, records: []reviewindex.Record{l.pullRecord, l.personRecord, l.automaticRecord}, err: reviewindex.ErrRecord},
		"automatic first":      {version: 5, records: []reviewindex.Record{l.pullRecord, l.firstAutomaticRecord}, id: firstID, err: errAny},
		"missing node":         {version: 5, records: []reviewindex.Record{l.pullRecord, l.automaticRecord}, fault: fake.Fail(objectstore.ErrNotFound), err: objectstore.ErrNotFound},
		"damaged node":         {version: 5, records: []reviewindex.Record{l.pullRecord, l.automaticRecord}, fault: fake.Corrupt(), err: reviewindex.ErrNode},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(time.Now)
			m := waltest.ReviewManifest(t, s, automaticRepo, automaticMarker, tc.version, 7, tc.records...)
			if tc.fault != (fake.Fault{}) {
				s.Add(fake.Rule{Op: fake.OpGet, Fault: tc.fault})
			}
			w := wal.NewWriter(s, wal.NewGuard(s, nil), nil, time.Now).WithReviewMarkers(map[string]string{automaticRepo: automaticMarker})
			id := laterID
			if tc.id != "" {
				id = tc.id
			}
			got, err := Registrar{WAL: w}.Get(t.Context(), automaticRepo, m, automaticID(id))
			if errors.Is(tc.err, errAny) && err != nil && !errors.Is(err, ErrNotRegistered) {
				err = errAny
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("Get = %v, want %v", err, tc.err)
			}
			if !proto.Equal(got.PullRequest, tc.want.PullRequest) || !proto.Equal(got.Version, tc.want.Version) || !proto.Equal(got.Automatic, tc.want.Automatic) {
				t.Errorf("Get = %+v, want %+v", got, tc.want)
			}
			if c := (Comparison{SourceOID: l.person.GetSourceOid(), TargetOID: l.person.GetTargetOid(), MergeBase: l.person.GetMergeBase()}); err == nil && got.Comparison() != c {
				t.Errorf("Comparison = %+v, want %+v", got.Comparison(), c)
			}
		})
	}
}

// A person can't register an ID that an automatic version has, even with the same
// commits. No writer registers an automatic version yet, so this calls match directly.
func TestMatchAutomatic(t *testing.T) {
	l := newLookedUp(t)
	automatic := Registration{PullRequest: l.pull, Automatic: l.automatic}
	for name, tc := range map[string]struct {
		id        ID
		want, got Registration
	}{
		"later version": {automaticID(laterID), Registration{Version: l.person}, automatic},
		"first version": {automaticID(laterID), Registration{PullRequest: l.pull, Version: l.person}, automatic},
	} {
		if got, registered, err := match(tc.id, tc.want, tc.got); !errors.Is(err, ErrMismatch) || registered || got != (Registration{}) {
			t.Errorf("%s: match = %+v, %t, %v, want ErrMismatch", name, got, registered, err)
		}
	}

	// The same request against a person's version finds it.
	got, registered, err := match(automaticID(laterID), Registration{Version: l.person}, Registration{PullRequest: l.pull, Version: l.person})
	if err != nil || !registered || got.Version != l.person || got.PullRequest != l.pull {
		t.Errorf("person's version: match = %+v, %t, %v, want it registered", got, registered, err)
	}
}
