package storageapi_test

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func policyHash(t *testing.T, p *margitv1.RefPolicy) []byte {
	t.Helper()
	hash, err := wal.RefPolicyHash(p)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func mainPolicy(revision string, approvals uint64) *margitv1.RefPolicy {
	return &margitv1.RefPolicy{
		Revision: revision,
		Rules:    []*margitv1.RefPolicyRule{{Ref: []byte("refs/heads/main"), RequiredApprovals: approvals}},
	}
}

// removePolicy leaves m as a valid manifest without a ref policy.
func removePolicy(m *margitv1.Manifest) {
	m.SchemaVersion, m.RefPolicy = manifest.SchemaVersion, nil
	if m.GetReview() != nil {
		m.SchemaVersion = manifest.ReviewSchemaVersion
	}
}

// setsPolicy makes e the entry that replaces policy from with to.
func setsPolicy(t *testing.T, e *margitv1.Entry, from, to *margitv1.RefPolicy) {
	t.Helper()
	e.Body = &margitv1.Entry_SetRefPolicy{SetRefPolicy: &margitv1.SetRefPolicy{Old: from, New: to}}
	e.RefPolicySha384 = policyHash(t, to)
}

// keepsState makes e an entry that changes nothing in the public repository of
// newVerifyEnv, and signs the policy hash.
func keepsState(e *margitv1.Entry, hash []byte) {
	const public = margitv1.Visibility_VISIBILITY_PUBLIC
	e.Body = &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{Old: public, New: public}}
	e.RefPolicySha384 = hash
}

// add appends an entry that keeps the state of m, after edit.
func (v *reviewVerify) add(t *testing.T, edit func(e *margitv1.Entry)) {
	t.Helper()
	v.m.Seq++
	e := &margitv1.Entry{Seq: v.m.GetSeq(), StateSha384: stateHash(t, v.m)}
	if v.m.GetReview() != nil {
		hash, err := wal.ReviewHash(v.id, v.m)
		if err != nil {
			t.Fatal(err)
		}
		e.ReviewSha384 = hash
	}
	edit(e)
	v.m.Entries = append(v.m.GetEntries(), v.putEntry(t, e))
}

// TestVerifyRefPolicyHash checks a history in which entry 9 sets the first policy
// and entry 10 changes nothing, with and without review state, in a manifest that
// only the test holds. A wrong policy doesn't stop the check of a signed review
// index.
func TestVerifyRefPolicyHash(t *testing.T) {
	const (
		removed  = "the entry signs a ref policy, and the manifest has none"
		added    = "the entry signs no ref policy, and the manifest has one"
		other    = "the entry signs another ref policy"
		replayed = "replay: the ref policy differs from the one the entry signs"

		revision, next = "01JF000000000000000000000P", "01JF000000000000000000000Q"
	)
	type problem struct {
		below   int // How many entries are above the one with the problem.
		message string
	}
	for name, tc := range map[string]struct {
		change func(t *testing.T, v *reviewVerify, hash []byte)
		want   []problem
	}{
		"match":           {func(*testing.T, *reviewVerify, []byte) {}, nil},
		"removed":         {func(_ *testing.T, v *reviewVerify, _ []byte) { removePolicy(v.m) }, []problem{{0, removed}}},
		"other approvals": {func(_ *testing.T, v *reviewVerify, _ []byte) { v.m.RefPolicy.Rules[0].RequiredApprovals = 0 }, []problem{{0, other}}},
		"other checks": {func(_ *testing.T, v *reviewVerify, _ []byte) {
			v.m.RefPolicy.Rules[0].RequiredChecks = []*margitv1.RequiredCheck{{Context: "ci", Reporter: "serviceaccount:ci"}}
		}, []problem{{0, other}}},
		"other revision": {func(_ *testing.T, v *reviewVerify, _ []byte) { v.m.RefPolicy.Revision = next }, []problem{{0, other}}},
		"unsigned": {func(t *testing.T, v *reviewVerify, _ []byte) {
			t.Helper()
			v.resign(t, 0, func(e *margitv1.Entry) { e.RefPolicySha384 = nil })
		}, []problem{{0, added}, {1, replayed}}},
		"removed with the head's hash": {func(t *testing.T, v *reviewVerify, _ []byte) {
			t.Helper()
			removePolicy(v.m)
			v.resign(t, 0, func(e *margitv1.Entry) { e.RefPolicySha384 = nil })
		}, []problem{{1, replayed}}},
		"replaced": {func(t *testing.T, v *reviewVerify, _ []byte) {
			t.Helper()
			from := v.m.GetRefPolicy()
			v.m.RefPolicy = mainPolicy(next, 0)
			v.resign(t, 0, func(e *margitv1.Entry) { setsPolicy(t, e, from, v.m.GetRefPolicy()) })
		}, nil},
		"replaced another policy": {func(t *testing.T, v *reviewVerify, _ []byte) {
			t.Helper()
			v.m.RefPolicy = mainPolicy(next, 0)
			v.resign(t, 0, func(e *margitv1.Entry) { setsPolicy(t, e, mainPolicy(revision, 2), v.m.GetRefPolicy()) })
		}, []problem{{1, replayed}}},
		"replaced no policy": {func(t *testing.T, v *reviewVerify, _ []byte) {
			t.Helper()
			v.m.RefPolicy = mainPolicy(next, 0)
			v.resign(t, 0, func(e *margitv1.Entry) { setsPolicy(t, e, nil, v.m.GetRefPolicy()) })
		}, []problem{{1, replayed}}},
		"set to another policy": {func(t *testing.T, v *reviewVerify, _ []byte) {
			t.Helper()
			v.resign(t, 1, func(e *margitv1.Entry) { setsPolicy(t, e, nil, mainPolicy(revision, 0)) })
		}, []problem{{1, replayed}}},
		"never set": {func(t *testing.T, v *reviewVerify, hash []byte) {
			t.Helper()
			v.resign(t, 1, func(e *margitv1.Entry) { keepsState(e, hash) })
		}, []problem{{2, replayed}}},
	} {
		for with, review := range map[string]bool{"without review": false, "with review": true} {
			t.Run(name+"/"+with, func(t *testing.T) {
				v := newReviewVerify(t, 8, false)
				wantNodes := v.nodes
				if !review {
					v.m.Review, wantNodes = nil, nil
				}
				v.m.SchemaVersion, v.m.RefPolicy = 4, mainPolicy(revision, 1)
				hash := policyHash(t, v.m.GetRefPolicy())
				v.add(t, func(e *margitv1.Entry) { setsPolicy(t, e, nil, v.m.GetRefPolicy()) })
				v.add(t, func(e *margitv1.Entry) { keepsState(e, hash) })
				tc.change(t, v, hash)

				want := make([]storageapiv1.Problem, 0, len(tc.want))
				for _, p := range tc.want {
					want = append(want, storageapiv1.Problem{Key: v.m.GetEntries()[len(v.m.GetEntries())-1-p.below].GetKey(), Message: p.message})
				}
				nodes, _, entries, problems, err := v.chain(t)
				if err != nil || entries != 10 || !slices.Equal(problems, want) {
					t.Errorf("%d entries, problems %v, error %v, want 10 and %v", entries, problems, err, want)
				}
				if !slices.Equal(nodes, wantNodes) {
					t.Errorf("read nodes %q, want %q", nodes, wantNodes)
				}
			})
		}
	}
}

// TestVerifyRefPolicyRemoved runs verify on a stored manifest whose head entry
// sets a ref policy, as after a bucket writer removed it.
func TestVerifyRefPolicyRemoved(t *testing.T) {
	v := &reviewVerify{verifyEnv: newVerifyEnv(t)}
	v.m = proto.CloneOf(read(t, v.env, v.id).Manifest)
	v.add(t, func(e *margitv1.Entry) { setsPolicy(t, e, nil, mainPolicy("01JF000000000000000000000P", 1)) })
	v.putManifest(t, v.m)

	rep := v.report(t)
	key := v.m.GetEntries()[len(v.m.GetEntries())-1].GetKey()
	want := []storageapiv1.Problem{{Key: key, Message: "the entry signs a ref policy, and the manifest has none"}}
	if !slices.Equal(rep.Problems, want) || rep.Entries != v.m.GetSeq() || rep.ReplayStoppedAt != nil {
		t.Errorf("report %v, want problems %v", rep, want)
	}
}

// TestVerifyReportCheckPolicy runs verify on a stored manifest whose head entry
// reports a check and doesn't sign the ref policy.
func TestVerifyReportCheckPolicy(t *testing.T) {
	v := &reviewVerify{verifyEnv: newVerifyEnv(t)}
	v.m = v.reportCheck(t, checkReport(), true)
	key := v.resign(t, 0, func(e *margitv1.Entry) { e.RefPolicySha384 = nil })
	v.putManifest(t, v.m)

	rep := v.report(t)
	want := []storageapiv1.Problem{
		{Key: key, Message: "the entry signs no ref policy, and the manifest has one"},
		{Key: v.m.GetEntries()[len(v.m.GetEntries())-2].GetKey(), Message: "replay: the ref policy differs from the one the entry signs"},
	}
	if !slices.Equal(rep.Problems, want) || rep.Entries != v.m.GetSeq() || rep.ReplayStoppedAt != nil {
		t.Errorf("report %v, want problems %v", rep, want)
	}
}
