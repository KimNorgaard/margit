package storageapi

import (
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// TestReplayUndo replays entries without hashes, as written before
// margit recorded them, from a state with one ref on main, public.
func TestReplayUndo(t *testing.T) {
	const a, b = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	push := func(seq uint64, ref, from, to string) *margitv1.Entry {
		return &margitv1.Entry{Seq: seq, Body: &margitv1.Entry_Push{Push: &margitv1.Push{
			Updates: []*margitv1.RefUpdate{{Ref: []byte(ref), OldOid: from, NewOid: to}},
		}}}
	}
	vis := func(seq uint64, from, to margitv1.Visibility) *margitv1.Entry {
		return &margitv1.Entry{Seq: seq, Body: &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{Old: from, New: to}}}
	}
	branch := func(seq uint64, from, to string) *margitv1.Entry {
		return &margitv1.Entry{Seq: seq, Body: &margitv1.Entry_SetDefaultBranch{SetDefaultBranch: &margitv1.SetDefaultBranch{Old: []byte(from), New: []byte(to)}}}
	}
	create := func(br string) *margitv1.Entry {
		return &margitv1.Entry{Seq: 1, Body: &margitv1.Entry_CreateRepository{CreateRepository: &margitv1.CreateRepository{DefaultBranch: []byte(br)}}}
	}
	enable := func(seq uint64) *margitv1.Entry {
		return &margitv1.Entry{Seq: seq, Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{}}}
	}
	automatic := func(seq uint64) *margitv1.Entry {
		return &margitv1.Entry{Seq: seq, Body: &margitv1.Entry_RegisterAutomaticVersion{}}
	}
	register := &margitv1.Entry{Seq: 6, Body: &margitv1.Entry_RegisterPullRequest{}}
	version := &margitv1.Entry{Seq: 5, Body: &margitv1.Entry_RegisterVersion{}}
	withdraw := &margitv1.Entry{Seq: 8, Body: &margitv1.Entry_Withdraw{}}
	cancel := &margitv1.Entry{Seq: 9, Body: &margitv1.Entry_CancelMerge{}}
	merge := push(10, "refs/heads/main", a, b)
	merge.GetPush().Merge = &margitv1.MergeBinding{}
	approve := &margitv1.Entry{Seq: 7, Body: &margitv1.Entry_Approve{}}
	check := &margitv1.Entry{Seq: 7, Body: &margitv1.Entry_ReportCheck{}}
	const priv, pub = margitv1.Visibility_VISIBILITY_PRIVATE, margitv1.Visibility_VISIBILITY_PUBLIC
	start := &margitv1.Manifest{
		Refs:          []*margitv1.Ref{{Name: []byte("refs/heads/main"), Oid: b}},
		DefaultBranch: []byte("refs/heads/main"), Visibility: pub,
	}
	hashed := func(e *margitv1.Entry, m *margitv1.Manifest) *margitv1.Entry {
		h, err := wal.StateHash(m)
		if err != nil {
			t.Fatal(err)
		}
		e.StateSha384 = h
		return e
	}
	signs := func(hash string, entries ...*margitv1.Entry) []*margitv1.Entry {
		for _, e := range entries {
			e.RefPolicySha384 = []byte(hash)
		}
		return entries
	}
	for name, tc := range map[string]struct {
		entries   []*margitv1.Entry
		problem   string // A part of the problem the last entry gets.
		stoppedAt uint64
	}{
		"to creation": {entries: []*margitv1.Entry{
			push(5, "refs/heads/main", a, b), vis(4, priv, pub), push(3, "refs/heads/main", "", a),
			branch(2, "refs/heads/old", "refs/heads/main"), create("refs/heads/old"),
		}},
		"enable review, no hash": {entries: []*margitv1.Entry{
			enable(4), push(3, "refs/heads/main", "", b), vis(2, priv, pub), create("refs/heads/main"),
		}},
		"reviews, no hash": {entries: []*margitv1.Entry{
			merge, cancel, withdraw, approve, register, version, enable(4), push(3, "refs/heads/main", "", a), vis(2, priv, pub), create("refs/heads/main"),
		}},
		"check report, no hash": {entries: []*margitv1.Entry{
			check, register, version, enable(4), push(3, "refs/heads/main", "", b), vis(2, priv, pub), create("refs/heads/main"),
		}},
		"automatic version, no hash": {entries: []*margitv1.Entry{
			automatic(6), version, enable(4), push(3, "refs/heads/main", "", b), vis(2, priv, pub), create("refs/heads/main"),
		}},
		// An unknown type would stop here, because the entry below has no hash.
		"automatic version, hash": {entries: []*margitv1.Entry{
			hashed(automatic(4), start), push(3, "refs/heads/main", "", b), vis(2, priv, pub), create("refs/heads/main"),
		}},
		"automatic version signs another state": {entries: []*margitv1.Entry{hashed(automatic(4), &margitv1.Manifest{})}, problem: "the state differs"},
		"automatic version, other policy below": {entries: append(
			signs("policy", automatic(4)), push(3, "refs/heads/main", "", b),
		), problem: "the ref policy differs"},
		"enable review signs another state": {entries: []*margitv1.Entry{hashed(enable(4), &margitv1.Manifest{})}, problem: "the state differs"},
		"ref elsewhere":                     {entries: []*margitv1.Entry{push(3, "refs/heads/main", "", a)}, problem: `"refs/heads/main" is at ` + b},
		"merge elsewhere":                   {entries: []*margitv1.Entry{{Seq: 3, Body: &margitv1.Entry_Push{Push: &margitv1.Push{Updates: []*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), OldOid: b, NewOid: a}}, Merge: &margitv1.MergeBinding{}}}}}, problem: `"refs/heads/main" is at ` + b},
		"ref absent":                        {entries: []*margitv1.Entry{push(3, "refs/heads/dev", a, b)}, problem: "is at absent"},
		"visibility":                        {entries: []*margitv1.Entry{vis(3, pub, priv)}, problem: "the repository is public"},
		"default branch":                    {entries: []*margitv1.Entry{branch(3, "refs/heads/a", "refs/heads/b")}, problem: "the default branch is"},
		"refs at creation":                  {entries: []*margitv1.Entry{vis(2, priv, pub), create("refs/heads/main")}, problem: "1 refs are left"},
		"branch at creation":                {entries: []*margitv1.Entry{push(3, "refs/heads/main", "", b), vis(2, priv, pub), create("refs/heads/dev")}, problem: "at creation, which set"},
		"public at creation":                {entries: []*margitv1.Entry{push(2, "refs/heads/main", "", b), create("refs/heads/main")}, problem: "public at creation"},
		"unknown, no hash":                  {entries: []*margitv1.Entry{{Seq: 3}, vis(2, pub, priv)}, stoppedAt: 3},
		"unknown at creation":               {entries: []*margitv1.Entry{hashed(&margitv1.Entry{Seq: 1}, start)}, stoppedAt: 1},
		"unknown, below unhashed": {entries: []*margitv1.Entry{
			hashed(&margitv1.Entry{Seq: 3}, start), push(2, "refs/heads/main", "", b),
		}, stoppedAt: 3},
		"unknown, then the end": {entries: []*margitv1.Entry{hashed(&margitv1.Entry{Seq: 3}, start)}, stoppedAt: 3},
		"policy at creation":    {entries: signs("policy", push(3, "refs/heads/main", "", b), vis(2, priv, pub), create("refs/heads/main")), problem: "has a ref policy at creation"},
		"unknown, same policy": {entries: signs("policy",
			hashed(&margitv1.Entry{Seq: 3}, start), hashed(push(2, "refs/heads/main", "", b), start),
		)},
		"unknown, other policy below": {entries: append(
			signs("policy", hashed(&margitv1.Entry{Seq: 3}, start)), hashed(push(2, "refs/heads/main", "", b), start),
		), stoppedAt: 3},
		"unknown, held": {entries: []*margitv1.Entry{hashed(&margitv1.Entry{Seq: 3}, start), hashed(push(2, "refs/heads/main", "", b), start)}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReplay(start)
			var msg string
			for _, e := range tc.entries {
				if m := r.undo(e); m != "" {
					msg = m
				}
			}
			r.end()
			if tc.problem == "" && msg != "" || !strings.Contains(msg, tc.problem) {
				t.Errorf("problem %q, want one with %q", msg, tc.problem)
			}
			if r.stoppedAt != tc.stoppedAt {
				t.Errorf("stopped at %d, want %d", r.stoppedAt, tc.stoppedAt)
			}
		})
	}
}

// TestReplayCreationSeq checks that creation is the entry at seq 1 and no
// other. In each case the state matches the entries, so only the sequence
// number can give the problem away.
func TestReplayCreationSeq(t *testing.T) {
	const a = "1111111111111111111111111111111111111111"
	const priv, pub = margitv1.Visibility_VISIBILITY_PRIVATE, margitv1.Visibility_VISIBILITY_PUBLIC
	main := []byte("refs/heads/main")
	empty := &margitv1.Manifest{DefaultBranch: main}
	withRef := &margitv1.Manifest{DefaultBranch: main, Refs: []*margitv1.Ref{{Name: main, Oid: a}}}
	create := func(seq uint64) *margitv1.Entry {
		return &margitv1.Entry{Seq: seq, Body: &margitv1.Entry_CreateRepository{CreateRepository: &margitv1.CreateRepository{DefaultBranch: main}}}
	}
	push := func(seq uint64) *margitv1.Entry {
		return &margitv1.Entry{Seq: seq, Body: &margitv1.Entry_Push{Push: &margitv1.Push{Updates: []*margitv1.RefUpdate{{Ref: main, NewOid: a}}}}}
	}
	const notCreation, notFirst = "entry 1 isn't the creation", "the repository is created at entry"
	for name, tc := range map[string]struct {
		start     *margitv1.Manifest
		entries   []*margitv1.Entry
		problem   string // The start of the only problem, which the last entry gets.
		stoppedAt uint64
	}{
		"creation at 1": {start: withRef, entries: []*margitv1.Entry{push(2), create(1)}},
		"push at 1":     {start: withRef, entries: []*margitv1.Entry{push(1)}, problem: notCreation},
		"default branch at 1": {start: empty, entries: []*margitv1.Entry{{Seq: 1, Body: &margitv1.Entry_SetDefaultBranch{
			SetDefaultBranch: &margitv1.SetDefaultBranch{Old: []byte("refs/heads/old"), New: main},
		}}}, problem: notCreation},
		"visibility at 1": {start: &margitv1.Manifest{DefaultBranch: main, Visibility: pub}, entries: []*margitv1.Entry{{Seq: 1, Body: &margitv1.Entry_SetVisibility{
			SetVisibility: &margitv1.SetVisibility{Old: priv, New: pub},
		}}}, problem: notCreation},
		"enable review at 1": {start: empty, entries: []*margitv1.Entry{{Seq: 1, Body: &margitv1.Entry_EnableReview{
			EnableReview: &margitv1.EnableReview{},
		}}}, problem: notCreation},
		"ref policy at 1": {start: empty, entries: []*margitv1.Entry{{Seq: 1, Body: &margitv1.Entry_SetRefPolicy{
			SetRefPolicy: &margitv1.SetRefPolicy{New: &margitv1.RefPolicy{Revision: "01JF000000000000000000000P"}},
		}}}, problem: notCreation},
		"check report at 1":      {start: empty, entries: []*margitv1.Entry{{Seq: 1, Body: &margitv1.Entry_ReportCheck{}}}, problem: notCreation},
		"automatic version at 1": {start: empty, entries: []*margitv1.Entry{{Seq: 1, Body: &margitv1.Entry_RegisterAutomaticVersion{}}}, problem: notCreation},
		"creation at 2":          {start: empty, entries: []*margitv1.Entry{create(2)}, problem: notFirst + " 2"},
		// An unknown type at 1 may come from a newer pod.
		"unknown at 1": {start: empty, entries: []*margitv1.Entry{{Seq: 1}}, stoppedAt: 1},
		// The replay stops at entry 2, so it says nothing about entry 1.
		"unknown above push at 1": {start: withRef, entries: []*margitv1.Entry{
			{Seq: 2, StateSha384: replayHash(t, withRef)}, push(1),
		}, stoppedAt: 2},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReplay(tc.start)
			for i, e := range tc.entries {
				msg, want := r.undo(e), ""
				if i == len(tc.entries)-1 {
					want = tc.problem
				}
				if !strings.HasPrefix(msg, want) || want == "" && msg != "" {
					t.Errorf("entry %d: problem %q, want %q", e.GetSeq(), msg, want)
				}
			}
			// A replay that reported a problem ignores the entries below.
			if tc.problem != "" {
				if msg := r.undo(push(1)); msg != "" {
					t.Errorf("problem %q after the replay stopped", msg)
				}
			}
			r.end()
			if r.stoppedAt != tc.stoppedAt {
				t.Errorf("stopped at %d, want %d", r.stoppedAt, tc.stoppedAt)
			}
		})
	}
}

func replayHash(t *testing.T, m *margitv1.Manifest) []byte {
	t.Helper()
	h, err := wal.StateHash(m)
	if err != nil {
		t.Fatal(err)
	}
	return h
}
