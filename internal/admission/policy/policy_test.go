package policy_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	accountID = "01ARYZ6S41TSV4RRFFQ69G5FA1"
	orgID     = "01ARYZ6S41TSV4RRFFQ69G5FR6"
)

func request() *margitv1.AdmissionRequest {
	return &margitv1.AdmissionRequest{
		SchemaVersion: admission.SchemaVersion,
		RepoId:        "01ARYZ6S41TSV4RRFFQ69G5FAV",
		Org:           "acme",
		Repo:          "app",
		Principal: &margitv1.Principal{
			Subject: "alice",
			Groups:  []string{"dev"},
			Scopes:  []string{"acme/app:write"},
			TokenId: "t1",
		},
		Updates: []*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), NewOid: "c1"}},
	}
}

type call struct {
	p         authn.Principal
	accountID string
	act       authz.Action
	res       authz.Resource
}

func recorder(ok bool, err error, calls *[]call) authz.Func {
	return func(_ context.Context, p authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
		*calls = append(*calls, call{p, accountID, act, res})
		return ok, err
	}
}

func TestAdmitAllows(t *testing.T) {
	// The built-in authorizer works without the account and organization IDs.
	for _, ids := range []struct{ account, org string }{{}, {accountID, orgID}} {
		var calls []call
		if err := policy.New(recorder(true, nil, &calls)).Admit(t.Context(), request(), ids.account, ids.org); err != nil {
			t.Fatal(err)
		}
		want := []call{{
			p:         authn.Principal{Subject: "alice", Groups: []string{"dev"}, Scopes: []string{"acme/app:write"}, TokenID: "t1"},
			accountID: ids.account,
			act:       authz.Write,
			res:       authz.Resource{Org: "acme", Repo: "app", OrgID: ids.org, RepoID: "01ARYZ6S41TSV4RRFFQ69G5FAV"},
		}}
		if !reflect.DeepEqual(calls, want) {
			t.Errorf("checked %+v, want %+v", calls, want)
		}
	}
}

func TestAdmitDenies(t *testing.T) {
	var calls []call
	err := policy.New(recorder(false, nil, &calls)).Admit(t.Context(), request(), accountID, orgID)
	if !errors.Is(err, admission.ErrDenied) || !errors.Is(err, admission.ErrNoAccess) {
		t.Fatalf("got %v, want ErrDenied and ErrNoAccess", err)
	}
	if got, want := err.Error(), "admission: denied: no write access to acme/app"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestAdmitCheckFails(t *testing.T) {
	var calls []call
	boom := errors.New("openfga: connection refused")
	err := policy.New(recorder(true, boom, &calls)).Admit(t.Context(), request(), accountID, orgID)
	if !errors.Is(err, boom) || errors.Is(err, admission.ErrDenied) {
		t.Errorf("got %v, want an error that wraps the check's and not ErrDenied", err)
	}
}

func TestAdmitSchemaVersion(t *testing.T) {
	// Spec 4 section 2.1 fixes the version writers set at 1.
	if admission.SchemaVersion != 1 {
		t.Fatalf("SchemaVersion = %d, want 1", admission.SchemaVersion)
	}
	for _, v := range []uint32{0, admission.SchemaVersion + 1} {
		var calls []call
		req := request()
		req.SchemaVersion = v
		err := policy.New(recorder(true, nil, &calls)).Admit(t.Context(), req, accountID, orgID)
		if err == nil || errors.Is(err, admission.ErrDenied) || len(calls) != 0 {
			t.Errorf("version %d: got %v after %d checks, want no decision and no check", v, err, len(calls))
		}
	}
}

func TestAdmitVisibility(t *testing.T) {
	for v, public := range map[margitv1.Visibility]bool{
		margitv1.Visibility_VISIBILITY_UNSPECIFIED: false,
		margitv1.Visibility_VISIBILITY_PRIVATE:     false,
		margitv1.Visibility_VISIBILITY_PUBLIC:      true,
		3:                                          false,
	} {
		var calls []call
		req := request()
		req.Visibility = v
		if err := policy.New(recorder(true, nil, &calls)).Admit(t.Context(), req, accountID, orgID); err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0].res.Public != public {
			t.Errorf("visibility %d: checked %+v, want public %v", v, calls, public)
		}
	}
}
