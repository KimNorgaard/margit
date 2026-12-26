// Package admission defines how storage asks policy whether a push may land.
// See docs/adr/0020-authn-authz-admission.md.
package admission

import (
	"context"
	"errors"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// SchemaVersion is the AdmissionRequest schema this release writes and reads.
const SchemaVersion = 1

// Admitter is the admission seam.
type Admitter interface {
	// Admit decides on a push. An error that wraps ErrDenied is a denial
	// whose text is safe to show the client. Any other error is no decision.
	Admit(ctx context.Context, req *margitv1.AdmissionRequest) error
}

// RefChecker is the seam for the rules that protect branches. See
// docs/adr/0093-ref-policy.md.
type RefChecker interface {
	// CheckRefs decides whether a push may make updates under p, the ref policy
	// of the manifest that the push replaces, or nil if it has none. updates
	// include deletions of missing refs. The caller has authorized the push and
	// checked its objects. Errors are those of Admitter.
	CheckRefs(ctx context.Context, p *margitv1.RefPolicy, updates []*margitv1.RefUpdate, isAncestor Ancestry) error
}

// Ancestry reports whether the commit old is next or an ancestor of it. With an
// error, the answer is unknown.
type Ancestry func(ctx context.Context, old, next string) (bool, error)

// ErrDenied means policy refused the push.
var ErrDenied = errors.New("admission: denied")
