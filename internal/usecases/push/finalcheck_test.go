package push_test

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"testing"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// TestFinalCheck revokes write access or loses the authorizer before one of a
// push's checks. Check 1 is admission's, and each commit attempt adds one if the pod
// has a FinalAuthz.
func TestFinalCheck(t *testing.T) {
	errOutage := errors.New("authorizer unavailable")
	for name, tc := range map[string]struct {
		builtin, retry, lostReply bool
		// failAt is the first check that fails, or 0 for none.
		failAt int
		outage bool
		checks int
		want   error
	}{
		"granted":                     {checks: 2},
		"revoked before first":        {failAt: 2, checks: 2, want: admission.ErrNoAccess},
		"outage before first":         {failAt: 2, outage: true, checks: 2, want: errOutage},
		"granted on retry":            {retry: true, checks: 3},
		"revoked before retry":        {retry: true, failAt: 3, checks: 3, want: admission.ErrNoAccess},
		"outage before retry":         {retry: true, failAt: 3, outage: true, checks: 3, want: errOutage},
		"revoked after lost reply":    {lostReply: true, failAt: 3, checks: 2},
		"built-in checks once":        {builtin: true, checks: 1},
		"built-in retry checks once":  {builtin: true, retry: true, checks: 1},
		"admission denies, no commit": {failAt: 1, checks: 1, want: admission.ErrNoAccess},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, e.id, e.manifest(), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
				t.Fatal(err)
			}
			c := e.commit()
			snap := e.manifest()
			if tc.retry {
				e.mustPush(line(zero, c, "refs/heads/dev"), []string{c})
			}
			before := e.manifest().Manifest.GetSeq()
			want := e.refs()

			e.account, e.org = "01ARYZ6S41TSV4RRFFQ69G5FA1", "01ARYZ6S41TSV4RRFFQ69G5FR6"
			checks := 0
			grants := authz.Func(func(_ context.Context, p authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
				checks++
				wantRes := authz.Resource{Org: "acme", Repo: "widgets", OrgID: e.org, RepoID: e.id, Public: true}
				if !reflect.DeepEqual(p, alice) || accountID != e.account || act != authz.Write || res != wantRes {
					t.Errorf("check %d: %+v with account %q, action %d on %+v", checks, p, accountID, act, res)
				}
				if tc.failAt == 0 || checks < tc.failAt {
					return true, nil
				}
				if tc.outage {
					return false, errOutage
				}
				return false, nil
			})
			e.admit = func(ctx context.Context, req *margitv1.AdmissionRequest) error {
				return policy.New(grants).Admit(ctx, req, e.account, e.org)
			}
			if !tc.builtin {
				e.final = grants
			}
			if tc.lostReply {
				e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.DropResponse()})
			}

			err := e.pushOn(snap, line(zero, c, "refs/heads/main"), []string{c})
			seq := before
			if tc.want == nil {
				want["refs/heads/main"] = c
				seq++
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("Commit = %v, want %v", err, tc.want)
			}
			if tc.outage && errors.Is(err, admission.ErrDenied) {
				t.Errorf("Commit = %v, but an outage is no denial", err)
			}
			if checks != tc.checks {
				t.Errorf("%d checks, want %d", checks, tc.checks)
			}
			if got := e.refs(); !maps.Equal(got, want) || e.manifest().Manifest.GetSeq() != seq {
				t.Errorf("refs %v at seq %d, want %v at seq %d", got, e.manifest().Manifest.GetSeq(), want, seq)
			}
		})
	}
}
