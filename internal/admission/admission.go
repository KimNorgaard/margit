// Package admission defines how storage asks policy whether a push may land.
// See docs/adr/0020-authn-authz-admission.md.
package admission

import (
	"context"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/sshsig"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// SchemaVersion is the AdmissionRequest schema this release writes and reads.
const SchemaVersion = 1

// Admitter is the admission seam.
type Admitter interface {
	// Admit decides on a push. An error that wraps ErrDenied is a denial
	// whose text is safe to show the client. Any other error is no decision.
	//
	// accountID is the account ID that authentication returned with the
	// principal, and orgID the permanent ID of the repository's organization.
	// Each is empty if the caller doesn't know it. Never take either from a
	// client or the forge. See docs/adr/0147-checked-write-access.md.
	Admit(ctx context.Context, req *margitv1.AdmissionRequest, accountID, orgID string) error
}

// RefChecker is the seam for the rules that protect branches. See
// docs/adr/0093-ref-policy.md.
type RefChecker interface {
	// CheckRefs decides whether a push may make updates under p, the ref policy
	// of the manifest that the push replaces, or nil if it has none. updates
	// include deletions of missing refs. The caller has authorized the push and
	// checked its objects. Errors are those of Admitter.
	CheckRefs(ctx context.Context, p *margitv1.RefPolicy, updates []*margitv1.RefUpdate, git GitChecks) error

	// CheckMerge decides whether a merge may make u, which moves an existing branch,
	// under p, as for CheckRefs. It calls git, succeeded and approvals
	// only if a rule needs them.
	CheckMerge(ctx context.Context, p *margitv1.RefPolicy, u *margitv1.RefUpdate, git GitChecks, succeeded Succeeded, approvals Approvals) error
}

// GitChecks reads from the locked repository and any push quarantine.
// Signatures returns complete evidence for just the selected fast-forwards
// in one batch, within the supplied deadline (ADR 0134).
type GitChecks struct {
	IsAncestor Ancestry
	Signatures func(context.Context, []*margitv1.RefUpdate) ([]CommitSignature, error)
}

// CommitSignature identifies the key and signature format of a commit that
// becomes reachable on Ref. Verification alone says nothing about trust.
type CommitSignature struct {
	Ref, OID string
	Key      sshsig.Key
	Format   string
}

// Ancestry reports whether the commit old is next or an ancestor of it. With an
// error, the answer is unknown.
type Ancestry func(ctx context.Context, old, next string) (bool, error)

// Succeeded reports whether the current result that c.Reporter gave the check c.Context
// for the commit oid is a success. With an error, the answer is unknown.
type Succeeded func(ctx context.Context, oid string, c *margitv1.RequiredCheck) (bool, error)

// Approvals returns how many valid approvals the merge has. With an error, the number
// is unknown.
type Approvals func(ctx context.Context) (int, error)

// ErrDenied means policy refused the push or merge.
var ErrDenied = errors.New("admission: denied")

// ErrNoAccess is the ErrDenied of a caller who may not write to the repository. An error
// that wraps it can name the repository, so a page that must not name it can tell this
// denial from the others.
var ErrNoAccess = fmt.Errorf("%w: no write access", ErrDenied)
