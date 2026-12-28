package register

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const nextID = "01ARYZ6S41TSV4RRFFQ69G5FV3"

// automaticIndex is what an index and its manifest hold. A sequence of 0 or a nil value
// leaves out the record, and an empty tip the ref.
type automaticIndex struct {
	pull *margitv1.ReviewPullRequest

	// first is the sequence of the person's first version.
	first uint64

	// later is the version after it, and next the one after that.
	later, next       *margitv1.ReviewAutomaticVersion
	laterSeq, nextSeq uint64

	// person is a person's version with the ID of later.
	person *margitv1.ReviewVersion

	// move and moveSeq are the source move record.
	move, moveSeq uint64

	// moveValue replaces the encoded value of the source move record, if it isn't empty.
	moveValue string

	sourceSeq, targetSeq uint64
	sourceTip, targetTip string
}

func (x automaticIndex) manifest(t *testing.T, s *fake.Store, person *margitv1.ReviewVersion) *margitv1.Manifest {
	t.Helper()
	var records []reviewindex.Record
	add := func(r reviewindex.Record, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, r)
	}
	if x.pull != nil {
		add(reviewindex.PullRequestRecord(automaticPull, x.pull))
	}
	if x.first != 0 {
		add(reviewindex.VersionRecord(automaticPull, firstID, x.first, person))
	}
	if x.person != nil {
		add(reviewindex.VersionRecord(automaticPull, laterID, x.laterSeq, x.person))
	}
	if x.later != nil {
		add(reviewindex.AutomaticVersionRecord(automaticPull, laterID, x.laterSeq, x.later))
	}
	if x.next != nil {
		add(reviewindex.AutomaticVersionRecord(automaticPull, nextID, x.nextSeq, x.next))
	}
	if x.moveSeq != 0 {
		r, err := reviewindex.SourceMoveRecord(automaticPull, x.moveSeq, &margitv1.ReviewSourceMove{SourceSeq: x.move})
		if x.moveValue != "" {
			r.UncheckedValue = []byte(x.moveValue)
		}
		add(r, err)
	}
	var refs []*margitv1.Ref
	for _, r := range []struct {
		name, tip string
		seq       uint64
	}{{"refs/heads/dev", x.sourceTip, x.sourceSeq}, {"refs/heads/main", x.targetTip, x.targetSeq}} {
		if r.seq != 0 {
			key, err := reviewindex.RefKey([]byte(r.name))
			add(reviewindex.Record{Key: key, Seq: r.seq}, err)
		}
		if r.tip != "" {
			refs = append(refs, &margitv1.Ref{Name: []byte(r.name), Oid: r.tip})
		}
	}
	slices.SortFunc(records, func(a, b reviewindex.Record) int { return bytes.Compare(a.Key, b.Key) })
	m := waltest.ReviewManifest(t, s, automaticRepo, automaticMarker, 5, 12, records...)
	m.Refs = refs
	return m
}

// The index holds a person's version at 3 and an automatic one at 7 for the source move
// at 6, unless a case changes it.
func TestCheckAutomaticRecords(t *testing.T) {
	l := newLookedUp(t)
	source, target, other := l.person.GetSourceOid(), l.person.GetTargetOid(), strings.Repeat("d", 40)
	registered := AutomaticDecision{Registered: true, Comparison: Comparison{SourceOID: source, TargetOID: target, MergeBase: l.person.GetMergeBase()}}
	errDamaged := errors.New("an error that is no answer")

	// again adds a version at 11 for a source move at 10.
	again := func(x *automaticIndex) {
		x.next = &margitv1.ReviewAutomaticVersion{ForgeClientId: "forge", PreviousVersionId: laterID, SourceSeq: 10, SourceOid: other, TargetOid: target, MergeBase: target}
		x.nextSeq, x.move, x.moveSeq, x.sourceSeq, x.sourceTip = 11, 10, 11, 10, other
	}
	unregistered := func(x *automaticIndex) { x.later, x.move, x.moveSeq = nil, 0, 0 }
	follow := func(q *AutomaticRequest) { q.VersionID, q.PreviousVersionID = nextID, laterID }
	sibling := func(q *AutomaticRequest) { q.VersionID = nextID }

	for name, tc := range map[string]struct {
		index func(*automaticIndex)
		req   func(*AutomaticRequest)
		fault fake.Fault
		want  AutomaticDecision
		err   error
	}{
		// The first answer, whatever happened since.
		"replay":                       {want: registered},
		"replay, source moved":         {index: func(x *automaticIndex) { x.sourceSeq, x.sourceTip = 9, other }, want: registered},
		"replay, source back":          {index: func(x *automaticIndex) { x.sourceSeq = 9 }, want: registered},
		"replay, target moved":         {index: func(x *automaticIndex) { x.targetSeq, x.targetTip = 9, other }, want: registered},
		"replay, branches gone":        {index: func(x *automaticIndex) { x.sourceSeq, x.sourceTip, x.targetSeq, x.targetTip = 8, "", 9, "" }, want: registered},
		"replay, later version exists": {index: again, want: registered},
		"replay of the later version": {
			index: again,
			req:   func(q *AutomaticRequest) { follow(q); q.SourceSeq = 10 },
			want:  AutomaticDecision{Registered: true, Comparison: Comparison{SourceOID: other, TargetOID: target, MergeBase: target}},
		},

		"replay, earliest possible move": {
			index: func(x *automaticIndex) { x.later.SourceSeq, x.move, x.sourceSeq = 5, 5, 5 },
			req:   func(q *AutomaticRequest) { q.SourceSeq = 5 },
			want:  registered,
		},

		// The ID is taken, which comes before every other refusal.
		"other client":           {req: func(q *AutomaticRequest) { q.ClientID = "forge2" }, err: ErrMismatch},
		"other previous version": {req: func(q *AutomaticRequest) { q.PreviousVersionID = nextID }, err: ErrMismatch},
		"other move, ahead":      {req: func(q *AutomaticRequest) { q.SourceSeq = 11 }, err: ErrMismatch},
		"other move, earlier":    {req: func(q *AutomaticRequest) { q.SourceSeq = 5 }, err: ErrMismatch},
		"person's version":       {index: func(x *automaticIndex) { unregistered(x); x.person = l.person }, err: ErrMismatch},

		// The previous version comes before the move.
		"no previous version": {req: func(q *AutomaticRequest) { q.VersionID, q.PreviousVersionID, q.SourceSeq = nextID, automaticPull, 11 }, err: ErrNotRegistered},
		"no pull request":     {index: func(x *automaticIndex) { *x = automaticIndex{} }, err: ErrNotRegistered},

		// The move at 6 has a version, whichever version the request follows.
		"consumed move":                    {req: sibling, err: ErrSuperseded},
		"consumed move, other client":      {req: func(q *AutomaticRequest) { sibling(q); q.ClientID = "forge2" }, err: ErrSuperseded},
		"consumed move, source gone":       {index: func(x *automaticIndex) { x.sourceTip = ""; x.sourceSeq = 9 }, req: sibling, err: ErrSuperseded},
		"consumed move, later move":        {index: func(x *automaticIndex) { x.sourceSeq = 9 }, req: sibling, err: ErrSuperseded},
		"consumed move, following it":      {req: follow, err: ErrSuperseded},
		"ahead":                            {req: func(q *AutomaticRequest) { follow(q); q.SourceSeq = 9 }, err: ErrSourceSeqAhead},
		"ahead, source gone":               {index: func(x *automaticIndex) { x.sourceTip = ""; x.sourceSeq = 9 }, req: func(q *AutomaticRequest) { follow(q); q.SourceSeq = 10 }, err: ErrSourceSeqAhead},
		"next move":                        {index: func(x *automaticIndex) { x.sourceSeq, x.sourceTip = 9, other }, req: func(q *AutomaticRequest) { follow(q); q.SourceSeq = 9 }, want: AutomaticDecision{Comparison: Comparison{SourceOID: other, TargetOID: target}}},
		"next move, back at the commit":    {index: func(x *automaticIndex) { x.sourceSeq = 9 }, req: func(q *AutomaticRequest) { follow(q); q.SourceSeq = 9 }, want: AutomaticDecision{Comparison: Comparison{SourceOID: source, TargetOID: target}}},
		"next move, source gone":           {index: func(x *automaticIndex) { x.sourceSeq, x.sourceTip = 9, "" }, req: func(q *AutomaticRequest) { follow(q); q.SourceSeq = 9 }, err: ErrRefused},
		"first automatic version":          {index: unregistered, want: AutomaticDecision{Comparison: Comparison{SourceOID: source, TargetOID: target}}},
		"first automatic version, no move": {index: func(x *automaticIndex) { unregistered(x); x.sourceSeq = 2 }, req: func(q *AutomaticRequest) { q.SourceSeq = 2 }, err: ErrSuperseded},

		// The version at 8 followed the first one, and a person registered another at 7.
		"next move, person's version between a move and its version": {
			index: func(x *automaticIndex) { x.later, x.person, x.moveSeq, x.sourceSeq = nil, l.person, 8, 9 },
			req:   func(q *AutomaticRequest) { follow(q); q.SourceSeq = 9 },
			want:  AutomaticDecision{Comparison: Comparison{SourceOID: source, TargetOID: target}},
		},

		// Both can be before the version that the request follows.
		"next move, person's version after a move and its version": {
			index: func(x *automaticIndex) {
				x.later, x.person, x.laterSeq, x.move, x.moveSeq, x.sourceSeq = nil, l.person, 8, 5, 6, 9
			},
			req:  func(q *AutomaticRequest) { follow(q); q.SourceSeq = 9 },
			want: AutomaticDecision{Comparison: Comparison{SourceOID: source, TargetOID: target}},
		},

		// The target was still there at 7.
		"consumed move, target gone since": {index: func(x *automaticIndex) { x.targetSeq, x.targetTip = 8, "" }, req: sibling, err: ErrSuperseded},
		"next move, target gone":           {index: func(x *automaticIndex) { x.sourceSeq, x.targetSeq, x.targetTip = 9, 8, "" }, req: func(q *AutomaticRequest) { follow(q); q.SourceSeq = 9 }, err: ErrRefused},
		"first automatic version, target gone": {
			index: func(x *automaticIndex) { unregistered(x); x.targetSeq, x.targetTip = 5, "" },
			err:   ErrRefused,
		},

		// An index that contradicts itself gives no answer, not even to a replay.
		"no source move record":           {index: func(x *automaticIndex) { x.moveSeq = 0 }, err: errDamaged},
		"no source move record, followed": {index: func(x *automaticIndex) { x.moveSeq = 0; x.sourceSeq = 9 }, req: func(q *AutomaticRequest) { follow(q); q.SourceSeq = 9 }, err: errDamaged},
		"source move of an older version": {index: func(x *automaticIndex) { x.move, x.moveSeq, x.sourceSeq = 5, 6, 9 }, err: errDamaged},
		"source move of another version":  {index: func(x *automaticIndex) { x.moveSeq = 8 }, err: errDamaged},
		"source move that never happened": {index: func(x *automaticIndex) { unregistered(x); x.move, x.moveSeq = 8, 9 }, err: errDamaged},
		"source move before the last":     {index: func(x *automaticIndex) { unregistered(x); x.move, x.moveSeq = 5, 9 }, err: errDamaged},
		"source move in a push":           {index: func(x *automaticIndex) { unregistered(x); x.move, x.moveSeq = 5, 6 }, err: errDamaged},
		"source move at a version":        {index: func(x *automaticIndex) { x.move, x.moveSeq, x.sourceSeq = 7, 10, 11 }, err: errDamaged},
		"source move at a version, followed": {
			index: func(x *automaticIndex) { x.move, x.moveSeq, x.sourceSeq = 7, 10, 11 },
			req:   func(q *AutomaticRequest) { follow(q); q.SourceSeq = 11 },
			err:   errDamaged,
		},
		"source move that a version missed": {
			index: func(x *automaticIndex) { x.later.SourceSeq, x.move, x.moveSeq, x.sourceSeq = 5, 6, 10, 11 },
			req:   func(q *AutomaticRequest) { q.SourceSeq = 5 },
			err:   errDamaged,
		},
		"source move at a person's version": {
			index: func(x *automaticIndex) { unregistered(x); x.first, x.move, x.moveSeq, x.sourceSeq = 5, 5, 7, 9 },
			req:   func(q *AutomaticRequest) { q.SourceSeq = 9 },
			err:   errDamaged,
		},
		"source move registered with a person's version": {
			index: func(x *automaticIndex) { x.later, x.person, x.sourceSeq = nil, l.person, 9 },
			req:   func(q *AutomaticRequest) { follow(q); q.SourceSeq = 9 },
			err:   errDamaged,
		},
		"source move before the first version": {
			index: func(x *automaticIndex) { unregistered(x); x.first, x.move, x.moveSeq, x.sourceSeq = 6, 5, 7, 9 },
			req:   func(q *AutomaticRequest) { q.SourceSeq = 9 },
			err:   errDamaged,
		},
		"source move and its version before the first version": {
			index: func(x *automaticIndex) { unregistered(x); x.first, x.move, x.moveSeq, x.sourceSeq = 7, 5, 6, 9 },
			req:   func(q *AutomaticRequest) { q.SourceSeq = 9 },
			err:   errDamaged,
		},
		"source move before any pull request": {
			index: func(x *automaticIndex) { x.later, x.person, x.move, x.moveSeq, x.sourceSeq = nil, l.person, 4, 8, 9 },
			req:   func(q *AutomaticRequest) { follow(q); q.SourceSeq = 9 },
			err:   errDamaged,
		},

		// The source move record is that of the version at 11, which is in order.
		"version for a move before any pull request": {
			index: func(x *automaticIndex) { again(x); x.later.SourceSeq = 4 },
			req:   func(q *AutomaticRequest) { q.SourceSeq = 4 },
			err:   errDamaged,
		},
		"version for a move before any pull request, later replay": {
			index: func(x *automaticIndex) { again(x); x.later.SourceSeq = 4 },
			req:   func(q *AutomaticRequest) { follow(q); q.SourceSeq = 10 },
			err:   errDamaged,
		},
		"version for a move before any pull request, followed": {
			index: func(x *automaticIndex) { again(x); x.later.SourceSeq, x.sourceSeq = 4, 12 },
			req: func(q *AutomaticRequest) {
				q.VersionID, q.PreviousVersionID, q.SourceSeq = automaticPull, laterID, 12
			},
			err: errDamaged,
		},
		"version for a move before any pull request, other client": {
			index: func(x *automaticIndex) { again(x); x.later.SourceSeq = 4 },
			req:   func(q *AutomaticRequest) { q.ClientID = "forge2" },
			err:   errDamaged,
		},
		"source move registered with the target gone": {
			index: func(x *automaticIndex) { unregistered(x); x.move, x.moveSeq, x.targetSeq, x.targetTip = 6, 7, 5, "" },
			err:   errDamaged,
		},
		"source move registered with the source gone": {
			index: func(x *automaticIndex) { unregistered(x); x.move, x.moveSeq, x.sourceTip = 6, 7, "" },
			err:   errDamaged,
		},
		"source move registered in a target push": {index: func(x *automaticIndex) { unregistered(x); x.move, x.moveSeq, x.targetSeq = 6, 7, 7 }, err: errDamaged},
		"ID of a missing previous version": {
			index: func(x *automaticIndex) { x.later.PreviousVersionId, x.sourceSeq = nextID, 9 },
			req:   func(q *AutomaticRequest) { follow(q); q.SourceSeq = 9 },
			err:   errDamaged,
		},
		"versions that follow each other": {
			index: func(x *automaticIndex) { again(x); x.later.PreviousVersionId = nextID },
			req:   func(q *AutomaticRequest) { follow(q); q.SourceSeq = 10 },
			err:   errDamaged,
		},
		"no first version":              {index: func(x *automaticIndex) { x.first = 0 }, err: errDamaged},
		"no first version, new request": {index: func(x *automaticIndex) { unregistered(x); x.first = 0 }, err: errDamaged},
		"ID of a missing first version": {index: func(x *automaticIndex) { unregistered(x); x.first = 0 }, req: func(q *AutomaticRequest) { q.VersionID, q.PreviousVersionID = firstID, nextID }, err: errDamaged},
		"no version it followed": {
			index: func(x *automaticIndex) { again(x); x.later = nil },
			req:   func(q *AutomaticRequest) { follow(q); q.SourceSeq = 10 },
			err:   errDamaged,
		},

		// The source move record is that of the version at 11, so only the version at 7 is
		// out of order.
		"move before the previous version": {
			index: func(x *automaticIndex) { again(x); x.first, x.later.SourceSeq = 6, 5 },
			req:   func(q *AutomaticRequest) { q.SourceSeq = 5 },
			err:   errDamaged,
		},
		"version of both kinds":               {index: func(x *automaticIndex) { x.person = l.person }, err: reviewindex.ErrRecord},
		"previous of both kinds":              {index: func(x *automaticIndex) { x.person = l.person }, req: follow, err: reviewindex.ErrRecord},
		"no pull request record":              {index: func(x *automaticIndex) { x.pull = nil }, err: errDamaged},
		"no source record":                    {index: func(x *automaticIndex) { x.sourceSeq = 0 }, err: errDamaged},
		"no target record":                    {index: func(x *automaticIndex) { x.targetSeq = 0 }, err: errDamaged},
		"source moved at a version":           {index: func(x *automaticIndex) { x.sourceSeq = 7 }, err: errDamaged},
		"target moved at a version":           {index: func(x *automaticIndex) { x.targetSeq = 7 }, err: errDamaged},
		"source moved at a version, followed": {index: func(x *automaticIndex) { x.sourceSeq = 7 }, req: follow, err: errDamaged},
		"target moved at a version, followed": {index: func(x *automaticIndex) { x.targetSeq = 7 }, req: follow, err: errDamaged},
		"source move at its own version":      {index: func(x *automaticIndex) { x.moveValue = "\x08\x07" }, err: reviewindex.ErrRecord},
		"other tip without a move":            {index: func(x *automaticIndex) { x.sourceTip = other }, err: errDamaged},
		"record past the index":               {index: func(x *automaticIndex) { x.sourceSeq = 13 }, err: reviewindex.ErrNode},
		"missing node":                        {fault: fake.Fail(objectstore.ErrNotFound), err: objectstore.ErrNotFound},
		"damaged node":                        {fault: fake.Corrupt(), err: reviewindex.ErrNode},
		"missing node, new request":           {req: follow, fault: fake.Fail(objectstore.ErrNotFound), err: objectstore.ErrNotFound},
		"damaged node, taken ID too":          {req: func(q *AutomaticRequest) { q.ClientID = "forge2" }, fault: fake.Corrupt(), err: reviewindex.ErrNode},
	} {
		t.Run(name, func(t *testing.T) {
			later := newLookedUp(t).automatic
			x := automaticIndex{pull: l.pull, first: 3, later: later, laterSeq: 7, move: 6, moveSeq: 7, sourceSeq: 6, targetSeq: 2, sourceTip: source, targetTip: target}
			if tc.index != nil {
				tc.index(&x)
			}
			req := AutomaticRequest{ClientID: "forge", ID: automaticID(laterID), PreviousVersionID: firstID, SourceSeq: 6}
			if tc.req != nil {
				tc.req(&req)
			}
			s := fake.New(time.Now)
			m := x.manifest(t, s, l.person)
			if tc.fault != (fake.Fault{}) {
				s.Add(fake.Rule{Op: fake.OpGet, Fault: tc.fault})
			}
			w := wal.NewWriter(s, wal.NewGuard(s, nil), nil, time.Now).WithReviewMarkers(map[string]string{automaticRepo: automaticMarker})
			r := Registrar{WAL: w}
			got, err := r.CheckAutomatic(t.Context(), r.WAL.ReviewReads(), automaticRepo, m, req)
			if err != nil {
				for _, secret := range []string{"refs/", source, target, other, "alice", l.person.GetAuthorAccountId(), "forge2"} {
					if strings.Contains(err.Error(), secret) {
						t.Errorf("CheckAutomatic = %q, which holds %q", err, secret)
					}
				}
			}
			if errors.Is(tc.err, errDamaged) && err != nil && !answers(err) {
				err = errDamaged
			}
			if !errors.Is(err, tc.err) || got != tc.want {
				t.Errorf("CheckAutomatic = %+v, %v, want %+v, %v", got, err, tc.want, tc.err)
			}

			// r has no Git and no Cache, so using either for a request that is answered or
			// refused panics.
			if tc.err != nil || tc.want.Registered {
				again, againErr := r.eligibleAutomatic(t.Context(), r.WAL.ReviewReads(), automaticRepo, manifest.Snapshot{Manifest: m}, req)
				if errors.Is(tc.err, errDamaged) && againErr != nil && !answers(againErr) {
					againErr = errDamaged
				}
				if !errors.Is(againErr, tc.err) || again != tc.want {
					t.Errorf("eligibleAutomatic = %+v, %v, want %+v, %v", again, againErr, tc.want, tc.err)
				}
			}
		})
	}
}

// answers says whether a caller may take err for a decision.
func answers(err error) bool {
	return slices.ContainsFunc([]error{ErrInvalid, ErrMismatch, ErrNotRegistered, ErrRefused, ErrSourceSeqAhead, ErrSuperseded, wal.ErrReviewUnavailable}, func(e error) bool { return errors.Is(err, e) })
}
