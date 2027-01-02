// Package policy runs the admission steps from docs/architecture.md#policy.
package policy

import (
	"context"
	"fmt"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Policy is the admission.Admitter that main wires in.
type Policy struct {
	authz authz.Authorizer
}

// New returns a Policy that authorizes pushes with a.
func New(a authz.Authorizer) *Policy {
	return &Policy{authz: a}
}

// Admit runs the admission steps in order. Phase 1 has only authorization.
func (p *Policy) Admit(ctx context.Context, req *margitv1.AdmissionRequest) error {
	if v := req.GetSchemaVersion(); v != admission.SchemaVersion {
		return fmt.Errorf("policy: admission request schema version %d", v)
	}
	pr := req.GetPrincipal()
	who := authn.Principal{
		Subject: pr.GetSubject(),
		Groups:  pr.GetGroups(),
		Scopes:  pr.GetScopes(),
		TokenID: pr.GetTokenId(),
	}
	res := authz.Resource{Org: req.GetOrg(), Repo: req.GetRepo(), RepoID: req.GetRepoId(), Public: manifest.Public(req.GetVisibility())}

	// Admit doesn't receive the checked account or organization ID, so an
	// authorizer that needs them must refuse.
	ok, err := p.authz.Check(ctx, who, "", authz.Write, res)
	if err != nil {
		return fmt.Errorf("policy: authorize: %w", err)
	}
	if !ok {
		return fmt.Errorf("%w to %s/%s", admission.ErrNoAccess, res.Org, res.Repo)
	}
	return nil
}
