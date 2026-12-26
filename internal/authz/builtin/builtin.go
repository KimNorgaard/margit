// Package builtin is the authorizer used without OpenFGA. It allows reads of
// public repositories and decides everything else from token scopes. See
// docs/adr/0021-visibility-and-builtin-authorizer.md and
// docs/adr/0033-storage-api-foundation.md.
package builtin

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/names"
)

// hostAdmin is the scope that grants authz.HostAdmin.
const hostAdmin = "host:admin"

// Authorizer is the built-in authz.Authorizer.
type Authorizer struct{}

// New returns the built-in authorizer.
func New() *Authorizer {
	return &Authorizer{}
}

// Check allows a read of a public repository, a named principal's read of its
// own identity, a change of a human's own account with a token that may write to
// a repository, and an action that one of its scopes grants. It denies everything
// else and never returns an error.
func (*Authorizer) Check(_ context.Context, p authn.Principal, act authz.Action, res authz.Resource) (bool, error) {
	if !applies(act, res) {
		return false, nil
	}
	if act == authz.Read && res.Public {
		return true, nil
	}
	if p.Anonymous() {
		return false, nil
	}
	if act == authz.ReadSelf {
		return true, nil
	}
	if act == authz.WriteSelf {
		return authn.IsHuman(p.Subject) && slices.ContainsFunc(p.Scopes, writes), nil
	}
	if act == authz.HostAdmin {
		return slices.Contains(p.Scopes, hostAdmin), nil
	}
	for _, s := range p.Scopes {
		if grants(s, act, res) {
			return true, nil
		}
	}
	return false, nil
}

// applies reports whether act can be granted on res at all: HostAdmin, ReadSelf
// and WriteSelf only on the host, Admin on an organization or a repository, and
// Read and Write only on a repository.
func applies(act authz.Action, res authz.Resource) bool {
	switch act {
	case authz.HostAdmin, authz.ReadSelf, authz.WriteSelf:
		return res == authz.Resource{}
	case authz.Admin:
		return names.CheckOrg(res.Org) == nil && (res.Repo == "" || names.CheckRepo(res.Repo) == nil)
	case authz.Read, authz.Write:
		return names.CheckOrg(res.Org) == nil && names.CheckRepo(res.Repo) == nil
	default:
		return false
	}
}

// writes reports whether s grants write or admin on a repository.
func writes(s string) bool {
	return CheckScope(s) == nil && s != hostAdmin && !strings.HasSuffix(s, ":read")
}

// grants reports whether scope s, <org>/<repo>:<action> with <repo> a name or
// *, allows act on res. Only a * scope grants on an organization. A scope it
// can't parse grants nothing.
func grants(s string, act authz.Action, res authz.Resource) bool {
	target, action, ok := strings.Cut(s, ":")
	if !ok {
		return false
	}
	// Check has validated res, so a name that equals it is valid too. An
	// organization has an empty Repo, which an empty scope name must not match.
	org, repo, ok := strings.Cut(target, "/")
	if !ok || org != res.Org || (repo != "*" && (repo == "" || repo != res.Repo)) {
		return false
	}
	switch action {
	case "admin":
		return true
	case "write":
		return act != authz.Admin
	case "read":
		return act == authz.Read
	default:
		return false
	}
}

// CheckScope reports whether s is a scope that can grant something: host:admin,
// or <org>/<repo>:<action>, with <repo> a name or *, and <action> read, write
// or admin.
func CheckScope(s string) error {
	if s == hostAdmin {
		return nil
	}
	target, action, _ := strings.Cut(s, ":")
	org, repo, _ := strings.Cut(target, "/")
	if action != "read" && action != "write" && action != "admin" {
		return fmt.Errorf("scope %q: the action isn't read, write or admin", s)
	}
	if err := names.CheckOrg(org); err != nil {
		return fmt.Errorf("scope %q: %w", s, err)
	}
	if repo == "*" {
		return nil
	}
	if err := names.CheckRepo(repo); err != nil {
		return fmt.Errorf("scope %q: %w", s, err)
	}
	return nil
}
