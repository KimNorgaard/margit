package authn

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
)

// human matches oidc-<issuer key>:<sub> with a non-empty sub, which may hold
// any character.
var human = regexp.MustCompile(`(?s)^oidc-[0-9a-f]{32}:.`)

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
