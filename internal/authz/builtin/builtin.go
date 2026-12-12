// Package builtin is the authorizer used without OpenFGA. It allows reads of
// public repositories and decides everything else from token scopes. See
// docs/adr/0021-visibility-and-builtin-authorizer.md.
package builtin

import (
	"context"
	"fmt"
	"strings"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/names"
)

// Authorizer is the built-in authz.Authorizer.
type Authorizer struct{}

// New returns the built-in authorizer.
func New() *Authorizer {
	return &Authorizer{}
}

// Check allows a read of a public repository, and an action that one of a
// named principal's scopes grants. It denies everything else and never
// returns an error.
func (*Authorizer) Check(_ context.Context, p authn.Principal, act authz.Action, res authz.Resource) (bool, error) {
	if act != authz.Read && act != authz.Write {
		return false, nil
	}
	if !valid(res.Org, res.Repo) {
		return false, nil
	}
	if act == authz.Read && res.Public {
		return true, nil
	}
	if p.Anonymous() {
		return false, nil
	}
	for _, s := range p.Scopes {
		if grants(s, act, res) {
			return true, nil
		}
	}
	return false, nil
}

// grants reports whether scope s, <org>/<repo>:<action> with <repo> a name or
// *, allows act on res. A scope it can't parse grants nothing.
func grants(s string, act authz.Action, res authz.Resource) bool {
	target, action, ok := strings.Cut(s, ":")
	if !ok {
		return false
	}

	// Check has validated res, so a name that equals it is valid too.
	org, repo, ok := strings.Cut(target, "/")
	if !ok || org != res.Org || (repo != "*" && repo != res.Repo) {
		return false
	}
	switch action {
	case "write":
		return true
	case "read":
		return act == authz.Read
	default:
		return false
	}
}

func valid(org, repo string) bool {
	return names.CheckOrg(org) == nil && names.CheckRepo(repo) == nil
}

// CheckScope reports whether s is a scope that can grant something:
// <org>/<repo>:<action>, with <repo> a name or *, and <action> read or write.
func CheckScope(s string) error {
	target, action, _ := strings.Cut(s, ":")
	org, repo, _ := strings.Cut(target, "/")
	if action != "read" && action != "write" {
		return fmt.Errorf("scope %q: the action isn't read or write", s)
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
