package wal_test

import (
	"errors"
	"testing"
	"testing/synctest"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func ruleFor(ref string, approvals uint64) []*margitv1.RefPolicyRule {
	return []*margitv1.RefPolicyRule{{Ref: []byte(ref), RequiredApprovals: approvals}}
}

func sameRules(m *margitv1.Manifest, rules []*margitv1.RefPolicyRule) bool {
	return proto.Equal(&margitv1.RefPolicy{Rules: m.GetRefPolicy().GetRules()}, &margitv1.RefPolicy{Rules: rules})
}

// TestSetRefPolicyRevisions covers the first three rows of the revision table in
// docs/adr/0093-ref-policy.md, with a policy, an emptied one and none stored.
func TestSetRefPolicyRevisions(t *testing.T) {
	const stale = "01ARYZ6S41TSV4RRFFQ69G5FZZ"
	stored := ruleFor("refs/heads/main", 1)
	other := ruleFor("refs/heads/main", 2)
	const (
		writes = iota
		keeps
		conflicts
	)
	for name, tc := range map[string]struct {
		stored  *margitv1.RefPolicy
		current bool // Expect the stored revision instead of a stale one.
		rules   []*margitv1.RefPolicyRule
		want    int
	}{
		"current, other rules":              {&margitv1.RefPolicy{Rules: stored}, true, other, writes},
		"current, equal rules":              {&margitv1.RefPolicy{Rules: stored}, true, stored, writes},
		"current, no rules":                 {&margitv1.RefPolicy{Rules: stored}, true, nil, writes},
		"current, emptied policy":           {&margitv1.RefPolicy{}, true, stored, writes},
		"current, emptied policy, no rules": {&margitv1.RefPolicy{}, true, nil, writes},
		"first policy":                      {nil, true, stored, writes},
		"first policy, no rules":            {nil, true, nil, writes},
		"stale, equal rules":                {&margitv1.RefPolicy{Rules: stored}, false, stored, keeps},
		"stale, emptied policy, no rules":   {&margitv1.RefPolicy{}, false, nil, keeps},
		"stale, no policy, no rules":        {nil, false, nil, keeps},
		"stale, other rules":                {&margitv1.RefPolicy{Rules: stored}, false, other, conflicts},
		"stale, no rules":                   {&margitv1.RefPolicy{Rules: stored}, false, nil, conflicts},
		"stale, emptied policy":             {&margitv1.RefPolicy{}, false, stored, conflicts},
		"stale, no policy":                  {nil, false, stored, conflicts},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setup(t, s)
			if tc.stored != nil {
				tc.stored.Revision = "01ARYZ6S41TSV4RRFFQ69G5FAV"
				snap = waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, tc.stored)
			}
			expected := stale
			if tc.current {
				expected = tc.stored.GetRevision()
			}
			before := len(keys(t, s))

			got, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, expected, tc.rules)
			if tc.want != writes {
				if tc.want == conflicts && !errors.Is(err, wal.ErrConflict) || tc.want == keeps && (err != nil || got.Version != snap.Version) {
					t.Errorf("SetRefPolicy = version %q, %v, from version %q", got.Version, err, snap.Version)
				}
				if after := len(keys(t, s)); after != before || read(t, s).Version != snap.Version {
					t.Errorf("%d objects, want %d and an unchanged manifest", after, before)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}

			// A pod that starts now checks the signed hash.
			back, err := guard(t, s).Read(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}
			m, e := entryAt(t, s)
			p := m.GetRefPolicy()
			if back.Version != got.Version || !proto.Equal(got.Manifest, m) || m.GetSeq() != snap.Manifest.GetSeq()+1 || m.GetSchemaVersion() != manifest.RefPolicySchemaVersion {
				t.Errorf("stored %v, returned %v", m, got.Manifest)
			}
			if !ulid.Valid(p.GetRevision()) || p.GetRevision() == expected || !sameRules(m, tc.rules) {
				t.Errorf("policy %v, want %v under a fresh revision", p, tc.rules)
			}
			if want := (&margitv1.SetRefPolicy{Old: tc.stored, New: p}); !proto.Equal(e.GetSetRefPolicy(), want) {
				t.Errorf("entry %v, want %v", e, want)
			}
		})
	}
}

// A later writer may have pinned a key before a rollback to release N.
func TestWriteRefPolicySigners(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock)
	p := pinnedRules()
	refuse := func(t *testing.T, expected string, rules []*margitv1.RefPolicyRule, want error) {
		t.Helper()
		before := len(keys(t, s))
		_, err := w.SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, expected, rules)
		if !errors.Is(err, want) || len(keys(t, s)) != before || read(t, s).Version != snap.Version {
			t.Fatalf("SetRefPolicy: %v, want %v and no writes", err, want)
		}
	}
	refuse(t, "", p.GetRules(), manifest.ErrRefPolicy)
	refuse(t, nextRevision, p.GetRules(), wal.ErrConflict)
	snap = waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, p)
	for name, edit := range map[string]func([]*margitv1.RefPolicyRule){
		"transfer": func(r []*margitv1.RefPolicyRule) { r[0].RequiredSshSigners[0].AccountId = nextRevision },
		"replace":  func(r []*margitv1.RefPolicyRule) { r[0].RequiredSshSigners[0].Fingerprint[0]++ },
		"copy":     func(r []*margitv1.RefPolicyRule) { r[1].RequiredSshSigners = r[0].GetRequiredSshSigners() },
		"move": func(r []*margitv1.RefPolicyRule) {
			r[2].RequiredSshSigners, r[0].RequiredSshSigners = r[0].GetRequiredSshSigners(), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			rules := proto.CloneOf(p).GetRules()
			edit(rules)
			refuse(t, p.GetRevision(), rules, manifest.ErrRefPolicy)
			refuse(t, nextRevision, rules, wal.ErrConflict)
		})
	}

	// Renew under a new revision, even if the successful CAS loses its reply.
	s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repo), Times: 1, Fault: fake.DropResponse()})
	renewed, err := w.SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, p.GetRevision(), p.GetRules())
	if err != nil || renewed.Version == snap.Version || renewed.Manifest.GetRefPolicy().GetRevision() == p.GetRevision() || !sameRules(renewed.Manifest, p.GetRules()) {
		t.Fatalf("renewal: %v, %v", renewed.Manifest, err)
	}
	snap = renewed
	retry, err := w.SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, p.GetRevision(), p.GetRules())
	if err != nil || retry.Version != snap.Version {
		t.Fatalf("stale equal: %v, %v", retry, err)
	}

	snap, err = w.SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, snap.Manifest.GetRefPolicy().GetRevision(), threeRules().GetRules())
	if err != nil || !sameRules(snap.Manifest, threeRules().GetRules()) {
		t.Fatalf("remove: %v, %v", snap, err)
	}
	refuse(t, snap.Manifest.GetRefPolicy().GetRevision(), p.GetRules(), manifest.ErrRefPolicy)
	refuse(t, p.GetRevision(), p.GetRules(), wal.ErrConflict)

	// A later writer starts a rotation. N can retain the second pin alone.
	both := pinnedRules()
	both.Revision = nextRevision
	p.Rules[0].RequiredSshSigners[0].Fingerprint[0]++
	both.Rules[0].RequiredSshSigners = append(both.GetRules()[0].GetRequiredSshSigners(), p.GetRules()[0].GetRequiredSshSigners()[0])
	snap = waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, both)
	snap, err = w.SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, nextRevision, p.GetRules())
	if err != nil || !sameRules(snap.Manifest, p.GetRules()) {
		t.Fatalf("partial removal: %v, %v", snap, err)
	}
	refuse(t, snap.Manifest.GetRefPolicy().GetRevision(), both.GetRules(), manifest.ErrRefPolicy)
}

// A commit from an older schema version raises it to 4, also from version 1.
func TestSetRefPolicyRaisesVersion(t *testing.T) {
	for _, version := range []uint32{1, manifest.SchemaVersion} {
		s := fake.New(nil)
		snap := setup(t, s)
		snap.Manifest.SchemaVersion = version
		got, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, "", nil)
		if err != nil || got.Manifest.GetSchemaVersion() != manifest.RefPolicySchemaVersion || snap.Manifest.GetSchemaVersion() != version {
			t.Errorf("version %d: got %d, %v, want 4 and an unchanged snapshot", version, got.Manifest.GetSchemaVersion(), err)
		}
	}
}

func TestSetRefPolicyRefused(t *testing.T) {
	for name, rules := range map[string][]*margitv1.RefPolicyRule{
		"tag":                ruleFor("refs/tags/v1", 1),
		"too many approvals": ruleFor("refs/heads/main", 101),
		"duplicate":          append(ruleFor("refs/heads/main", 1), ruleFor("refs/heads/main", 1)...),
		"unsorted":           append(ruleFor("refs/heads/b", 1), ruleFor("refs/heads/a", 1)...),
		"one of two invalid": append(ruleFor("refs/heads/a", 1), ruleFor("refs/heads/*", 1)...),
	} {
		s := fake.New(nil)
		snap := setup(t, s)
		before := len(keys(t, s))

		// An invalid request is refused as one, whatever revision it names.
		for _, expected := range []string{"", "01ARYZ6S41TSV4RRFFQ69G5FZZ"} {
			_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, expected, rules)
			if !errors.Is(err, manifest.ErrRefPolicy) || len(keys(t, s)) != before {
				t.Errorf("%s, revision %q: %v with %d objects, want ErrRefPolicy and %d", name, expected, err, len(keys(t, s)), before)
			}
		}
	}
}

// A write that wins the CAS refuses the change, whatever it wrote, and the rules of
// the loser never land.
func TestSetRefPolicyLostCAS(t *testing.T) {
	rules := ruleFor("refs/heads/main", 1)
	for name, write := range map[string]func(t *testing.T, s *fake.Store){
		"push":       pushRef("refs/heads/main", oidA),
		"compaction": rewrite,
		"other policy": func(t *testing.T, s *fake.Store) {
			t.Helper()
			waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, threeRules())
		},
		"equal policy": func(t *testing.T, s *fake.Store) {
			t.Helper()
			waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: rules})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := fake.New(nil)
			snap := setup(t, f)
			s := &rival{writerStore: f, s: f, t: t, times: 1, write: write}
			_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, "", rules)
			if !errors.Is(err, wal.ErrConflict) || errors.Is(err, wal.ErrUnknownOutcome) || s.cas != 1 {
				t.Errorf("SetRefPolicy = %v after %d CAS, want ErrConflict after one", err, s.cas)
			}

			// The policy that won stays, with its revision.
			want := map[string]string{"other policy": "01ARYZ6S41TSV4RRFFQ69G5FAV", "equal policy": "01ARYZ6S41TSV4RRFFQ69G5FAV"}[name]
			if got := read(t, f).Manifest.GetRefPolicy().GetRevision(); got != want {
				t.Errorf("stored revision %q, want %q", got, want)
			}
		})
	}
}

// A lost CAS reply that landed is found by the read-back. One whose outcome stays
// unknown is not reported as a conflict, and sending it again settles it.
func TestSetRefPolicyLostReply(t *testing.T) {
	rules := ruleFor("refs/heads/main", 1)
	for name, f := range map[string]fake.Fault{
		"lost reply":          fake.DropResponse(),
		"412 after the write": fake.FailAfter(objectstore.ErrPreconditionFailed),
		"5xx after the write": fake.FailAfter(objectstore.ErrUnknownOutcome),
	} {
		s := fake.New(nil)
		snap := setup(t, s)
		s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repo), Times: 1, Fault: f})
		got, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, "", rules)
		if err != nil || got.Version != read(t, s).Version || !sameRules(got.Manifest, rules) {
			t.Errorf("%s: %v, %v", name, got.Manifest, err)
		}
	}

	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		snap := setup(t, s)
		s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repo), Times: 1, Fault: fake.FailAfter(objectstore.ErrUnknownOutcome)})
		s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(repo), Fault: fake.Fail(errors.New("unreachable"))})
		_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, "", rules)
		if !errors.Is(err, wal.ErrUnknownOutcome) || errors.Is(err, wal.ErrConflict) {
			t.Errorf("without a read-back: %v, want ErrUnknownOutcome", err)
		}
	})
}
