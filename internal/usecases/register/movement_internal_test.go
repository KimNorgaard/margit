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

// Both kinds of version compare the refs with the sequence of their own record, which
// is 7 here. The automatic one also names the last source move before it, so an unmoved
// source must still have that sequence. An index that is unreadable or contradicts
// itself or the manifest gives no answer.
func TestMovementsRecords(t *testing.T) {
	l := newLookedUp(t)
	source, target, other := l.person.GetSourceOid(), l.person.GetTargetOid(), strings.Repeat("d", 40)
	errAny := errors.New("any failure other than ErrNotRegistered")
	for name, tc := range map[string]struct {
		// 0 leaves out the ref record.
		sourceSeq, targetSeq uint64

		// Empty leaves out the ref.
		sourceTip, targetTip string

		fault fake.Fault
		want  Movement
		err   error

		// The source move that the automatic version names, or 0 for 6.
		observed uint64

		// What the automatic version gives in place of want.
		automaticErr error
	}{
		"unmoved":            {sourceSeq: 6, targetSeq: 2, sourceTip: source, targetTip: target, want: Movement{Source: RefMovement{false, 6}, Target: RefMovement{false, 2}}},
		"source moved":       {sourceSeq: 8, targetSeq: 2, sourceTip: other, targetTip: target, want: Movement{Source: RefMovement{true, 8}, Target: RefMovement{false, 2}}},
		"source back":        {sourceSeq: 9, targetSeq: 2, sourceTip: source, targetTip: target, want: Movement{Source: RefMovement{true, 9}, Target: RefMovement{false, 2}}},
		"source gone":        {sourceSeq: 8, targetSeq: 2, targetTip: target, want: Movement{Source: RefMovement{true, 8}, Target: RefMovement{false, 2}}},
		"target moved":       {sourceSeq: 6, targetSeq: 8, sourceTip: source, targetTip: other, want: Movement{Source: RefMovement{false, 6}, Target: RefMovement{true, 8}}},
		"before observed":    {sourceSeq: 5, targetSeq: 2, sourceTip: source, targetTip: target, want: Movement{Source: RefMovement{false, 5}, Target: RefMovement{false, 2}}, automaticErr: errAny},
		"after observed":     {sourceSeq: 6, targetSeq: 2, sourceTip: source, targetTip: target, observed: 5, want: Movement{Source: RefMovement{false, 6}, Target: RefMovement{false, 2}}, automaticErr: errAny},
		"no source record":   {targetSeq: 2, sourceTip: source, targetTip: target, err: errAny},
		"no target record":   {sourceSeq: 6, sourceTip: source, targetTip: target, err: errAny},
		"source at 1":        {sourceSeq: 1, targetSeq: 2, sourceTip: source, targetTip: target, observed: 2, err: errAny},
		"target at 1":        {sourceSeq: 6, targetSeq: 1, sourceTip: source, targetTip: target, err: errAny},
		"source at version":  {sourceSeq: 7, targetSeq: 2, sourceTip: source, targetTip: target, err: errAny},
		"target at version":  {sourceSeq: 6, targetSeq: 7, sourceTip: source, targetTip: target, err: errAny},
		"other source tip":   {sourceSeq: 6, targetSeq: 2, sourceTip: other, targetTip: target, err: errAny},
		"other target tip":   {sourceSeq: 6, targetSeq: 2, sourceTip: source, targetTip: other, err: errAny},
		"source without tip": {sourceSeq: 6, targetSeq: 2, targetTip: target, err: errAny},
		"past the index":     {sourceSeq: 10, targetSeq: 2, sourceTip: source, targetTip: target, err: reviewindex.ErrNode},
		"missing node":       {sourceSeq: 6, targetSeq: 2, sourceTip: source, targetTip: target, fault: fake.Fail(objectstore.ErrNotFound), err: objectstore.ErrNotFound},
		"damaged node":       {sourceSeq: 6, targetSeq: 2, sourceTip: source, targetTip: target, fault: fake.Corrupt(), err: reviewindex.ErrNode},
	} {
		for kind, version := range map[string]reviewindex.Record{"person": l.personRecord, "automatic": l.automaticRecord} {
			t.Run(name+", "+kind, func(t *testing.T) {
				wantErr := tc.err
				if kind == "automatic" && tc.automaticErr != nil {
					wantErr = tc.automaticErr
				}
				if kind == "automatic" && tc.observed != 0 {
					v := proto.CloneOf(l.automatic)
					v.SourceSeq = tc.observed
					var err error
					if version, err = reviewindex.AutomaticVersionRecord(automaticPull, laterID, 7, v); err != nil {
						t.Fatal(err)
					}
				}

				// A leaf holds its records in key order, and the keys of refs are hashes.
				var records []reviewindex.Record
				var refs []*margitv1.Ref
				for _, r := range []struct {
					name []byte
					seq  uint64
					tip  string
				}{{l.pull.GetSourceRef(), tc.sourceSeq, tc.sourceTip}, {l.pull.GetTargetRef(), tc.targetSeq, tc.targetTip}} {
					key, err := reviewindex.RefKey(r.name)
					if err != nil {
						t.Fatal(err)
					}
					if r.seq != 0 {
						records = append(records, reviewindex.Record{Key: key, Seq: r.seq})
					}
					if r.tip != "" {
						refs = append(refs, &margitv1.Ref{Name: r.name, Oid: r.tip})
					}
				}
				if len(records) == 2 && string(records[0].Key) > string(records[1].Key) {
					records[0], records[1] = records[1], records[0]
				}

				s := fake.New(time.Now)
				m := waltest.ReviewManifest(t, s, automaticRepo, automaticMarker, 5, 9, append(records, l.pullRecord, version)...)
				m.Refs = refs
				if tc.fault != (fake.Fault{}) {
					s.Add(fake.Rule{Op: fake.OpGet, Fault: tc.fault})
				}
				w := wal.NewWriter(s, wal.NewGuard(s, nil), nil, time.Now).WithReviewMarkers(map[string]string{automaticRepo: automaticMarker})
				got, err := Registrar{WAL: w}.Movements(t.Context(), automaticRepo, m, []ID{automaticID(laterID)})
				if wantErr != nil {
					if errors.Is(wantErr, errAny) && err != nil && !errors.Is(err, ErrNotRegistered) {
						err = errAny
					}
					if !errors.Is(err, wantErr) || got != nil {
						t.Fatalf("Movements = %+v, %v, want only %v", got, err, wantErr)
					}
					return
				}
				tc.want.PullRequestID, tc.want.VersionID = automaticPull, laterID
				if err != nil || len(got) != 1 || got[0] != tc.want {
					t.Errorf("Movements = %+v, %v, want %+v", got, err, tc.want)
				}
			})
		}
	}
}
