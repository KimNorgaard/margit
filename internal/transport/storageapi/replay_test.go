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
	register := &margitv1.Entry{Seq: 6, Body: &margitv1.Entry_RegisterPullRequest{}}
	version := &margitv1.Entry{Seq: 5, Body: &margitv1.Entry_RegisterVersion{}}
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
		"registrations, no hash": {entries: []*margitv1.Entry{
			register, version, enable(4), push(3, "refs/heads/main", "", b), vis(2, priv, pub), create("refs/heads/main"),
		}},
		"enable review signs another state": {entries: []*margitv1.Entry{hashed(enable(4), &margitv1.Manifest{})}, problem: "the state differs"},
		"ref elsewhere":                     {entries: []*margitv1.Entry{push(3, "refs/heads/main", "", a)}, problem: `"refs/heads/main" is at ` + b},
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
		"unknown, held":         {entries: []*margitv1.Entry{hashed(&margitv1.Entry{Seq: 3}, start), hashed(push(2, "refs/heads/main", "", b), start)}},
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
