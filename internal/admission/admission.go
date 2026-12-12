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

// ErrDenied means policy refused the push.
var ErrDenied = errors.New("admission: denied")
