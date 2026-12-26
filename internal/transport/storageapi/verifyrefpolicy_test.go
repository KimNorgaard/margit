package storageapi_test

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// TestVerifyRefPolicyHash compares the ref policy of a manifest that only the
// test holds with the entry at its seq, with and without review state. A wrong
// policy doesn't stop the check of a signed review index.
func TestVerifyRefPolicyHash(t *testing.T) {
	const (
		removed = "the entry signs a ref policy, and the manifest has none"
		added   = "the entry signs no ref policy, and the manifest has one"
		other   = "the entry signs another ref policy"
	)
	for name, tc := range map[string]struct {
		change func(t *testing.T, v *reviewVerify, hash []byte)
		want   string
	}{
		"match":           {func(*testing.T, *reviewVerify, []byte) {}, ""},
		"removed":         {func(_ *testing.T, v *reviewVerify, _ []byte) { v.m.RefPolicy = nil }, removed},
		"other approvals": {func(_ *testing.T, v *reviewVerify, _ []byte) { v.m.RefPolicy.Rules[0].RequiredApprovals = 0 }, other},
		"other revision":  {func(_ *testing.T, v *reviewVerify, _ []byte) { v.m.RefPolicy.Revision = "01JF000000000000000000000Q" }, other},
		"unsigned": {func(t *testing.T, v *reviewVerify, _ []byte) {
			t.Helper()
			v.resign(t, 0, func(e *margitv1.Entry) { e.RefPolicySha384 = nil })
		}, added},
		"signed one entry below only": {func(t *testing.T, v *reviewVerify, hash []byte) {
			t.Helper()
			v.resign(t, 0, func(e *margitv1.Entry) { e.RefPolicySha384 = nil })
			v.resign(t, 1, func(e *margitv1.Entry) { e.RefPolicySha384 = hash })
		}, added},
		"other policy one entry below": {func(t *testing.T, v *reviewVerify, _ []byte) {
			t.Helper()
			v.resign(t, 1, func(e *margitv1.Entry) { e.RefPolicySha384 = make([]byte, 48) })
		}, ""},
	} {
		for with, review := range map[string]bool{"without review": false, "with review": true} {
			t.Run(name+"/"+with, func(t *testing.T) {
				v := newReviewVerify(t, 8, false)
				v.m.RefPolicy = &margitv1.RefPolicy{
					Revision: "01JF000000000000000000000P",
					Rules:    []*margitv1.RefPolicyRule{{Ref: []byte("refs/heads/main"), RequiredApprovals: 1}},
				}
				hash, err := wal.RefPolicyHash(v.m.GetRefPolicy())
				if err != nil {
					t.Fatal(err)
				}
				wantNodes := v.nodes
				if !review {
					v.m.Review, wantNodes = nil, nil
				}
				v.resign(t, 0, func(e *margitv1.Entry) {
					e.RefPolicySha384 = hash
					if !review {
						e.ReviewSha384 = nil
					}
				})
				tc.change(t, v, hash)

				var want []storageapiv1.Problem
				if tc.want != "" {
					want = []storageapiv1.Problem{{Key: v.m.GetEntries()[len(v.m.GetEntries())-1].GetKey(), Message: tc.want}}
				}
				nodes, _, entries, problems, err := v.chain(t)
				if err != nil || entries != 8 || !slices.Equal(problems, want) {
					t.Errorf("%d entries, problems %v, error %v, want 8 and %v", entries, problems, err, want)
				}
				if !slices.Equal(nodes, wantNodes) {
					t.Errorf("read nodes %q, want %q", nodes, wantNodes)
				}
			})
		}
	}
}

// TestVerifyRefPolicyRemoved runs verify on a stored manifest whose head entry
// signs a ref policy, as after a bucket writer removed it.
func TestVerifyRefPolicyRemoved(t *testing.T) {
	v := &reviewVerify{verifyEnv: newVerifyEnv(t)}
	v.m = proto.CloneOf(read(t, v.env, v.id).Manifest)
	key := v.resign(t, 0, func(e *margitv1.Entry) { e.RefPolicySha384 = make([]byte, 48) })
	v.putManifest(t, v.m)

	rep := v.report(t)
	want := []storageapiv1.Problem{{Key: key, Message: "the entry signs a ref policy, and the manifest has none"}}
	if !slices.Equal(rep.Problems, want) || rep.Entries != v.m.GetSeq() || rep.ReplayStoppedAt != nil {
		t.Errorf("report %v, want problems %v", rep, want)
	}
}
