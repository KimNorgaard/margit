// Package authz decides whether a principal may act on a resource. See
// docs/adr/0020-authn-authz-admission.md.
package authz

import (
	"context"

	"github.com/KimNorgaard/margit/internal/authn"
)

// Action is what a principal does to a resource. The zero Action is no
// action, and every authorizer denies it.
type Action int

// The actions a principal can ask for.
const (
	Read Action = iota + 1
	Write
	// Admin changes a repository's settings, withdraws another person's approval in
	// it, or creates a repository in an organization. See
	// docs/adr/0086-approval-attestations.md.
	Admin
	// HostAdmin acts on the host as a whole, on the zero Resource.
	HostAdmin
	// ReadSelf reads the caller's own identity, on the zero Resource. Only the
	// caller route of the Storage API and the access check of an approval in the
	// browser may ask for it. See docs/adr/0081-caller-identity.md and
	// docs/adr/0091-browser-approval.md.
	ReadSelf
	// WriteSelf changes what belongs to the caller's own account, on the zero
	// Resource. See docs/adr/0104-ssh-commit-signatures.md.
	WriteSelf
	// Check reports the result of a status check for a commit of a repository.
	// Only a service account can have it. See
	// docs/adr/0098-required-status-checks.md.
	Check
	// ReportStatus posts a Gitea status for display. It cannot satisfy a
	// required check. See docs/adr/0131-gitea-commit-statuses.md.
	ReportStatus
)

// Resource is a repository. An empty Repo makes it an organization, and the
// zero Resource is the host. See docs/adr/0033-storage-api-foundation.md.
type Resource struct {
	Org, Repo string
	// Public is true when anyone may read the repository.
	Public bool
}

// Authorizer is the authorization seam.
type Authorizer interface {
	// Check decides whether p may perform act on res. false is a denial,
	// and an error is no decision, which callers also treat as a denial.
	Check(ctx context.Context, p authn.Principal, act Action, res Resource) (bool, error)
}

// Func is an Authorizer written as a function.
type Func func(ctx context.Context, p authn.Principal, act Action, res Resource) (bool, error)

// Check calls f.
func (f Func) Check(ctx context.Context, p authn.Principal, act Action, res Resource) (bool, error) {
	return f(ctx, p, act, res)
}

// DenyAll denies every action.
var DenyAll Authorizer = Func(func(context.Context, authn.Principal, Action, Resource) (bool, error) {
	return false, nil
})
