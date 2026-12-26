package authn

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// human matches oidc-<issuer key>:<sub> with a non-empty sub, which may hold
// any character.
var human = regexp.MustCompile(`(?s)^oidc-[0-9a-f]{32}:.`)

// IsForgeActor reports whether s has the form reserved for the actor of a merge
// cancellation. No principal has such a subject, and no audit event such an
// actor. See docs/adr/0101-forge-cancellation-actor.md.
func IsForgeActor(s string) bool {
	return strings.HasPrefix(s, "forge:")
}

// HumanSubject returns the subject of the human that issuer calls sub. issuer
// is the exact -oidc-issuer string, because a sub is unique only within its
// issuer. See docs/adr/0025-oidc-subject-issuer.md.
func HumanSubject(issuer, sub string) string {
	sum := sha256.Sum256([]byte(issuer))
	return "oidc-" + hex.EncodeToString(sum[:16]) + ":" + sub
}

// IsHuman reports whether subject has the form that HumanSubject returns, for
// any issuer.
func IsHuman(subject string) bool {
	return human.MatchString(subject)
}
