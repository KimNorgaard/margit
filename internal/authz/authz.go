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
	// ReadSelf applies to the zero Resource. Only the caller route and the
	// Gitea version probe may use it alone. Browser approvals and merges
	// also require Read and Write on the repository. See ADRs 0081, 0091,
	// 0092 and 0131.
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
	// ManageSSHKeys applies to a human's own SSH login keys on the zero
	// Resource. See docs/adr/0135-ssh-login-grants.md.
	ManageSSHKeys
)

// Resource is a repository. An empty Repo makes it an organization, and the
// zero Resource is the host. See docs/adr/0033-storage-api-foundation.md.
type Resource struct {
	Org, Repo string

	// OrgID and RepoID are the permanent IDs behind the names, and empty if the
	// caller doesn't know them. See docs/adr/0147-checked-write-access.md.
	OrgID, RepoID string

	// Public is true when anyone may read the repository.
	Public bool
}

// Authorizer is the authorization seam.
type Authorizer interface {
	// Check decides whether p may perform act on res. false is a denial,
	// and an error is no decision, which callers also treat as a denial.
	//
	// accountID is the account ID that authentication returned with p, and empty
	// if it returned none. Never resolve p's subject to fill or replace it. See
	// docs/adr/0147-checked-write-access.md.
	Check(ctx context.Context, p authn.Principal, accountID string, act Action, res Resource) (bool, error)
}

// Func is an Authorizer written as a function.
type Func func(ctx context.Context, p authn.Principal, accountID string, act Action, res Resource) (bool, error)

// Check calls f.
func (f Func) Check(ctx context.Context, p authn.Principal, accountID string, act Action, res Resource) (bool, error) {
	return f(ctx, p, accountID, act, res)
}

// DenyAll denies every action.
var DenyAll Authorizer = Func(func(context.Context, authn.Principal, string, Action, Resource) (bool, error) {
	return false, nil
})
