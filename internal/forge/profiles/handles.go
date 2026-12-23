// Package profiles picks and stores the readable handle of a forge profile.
// A handle is a label. It never proves identity or grants permission.
// See docs/adr/0082-forge-profiles.md.
package profiles

import (
	"crypto/sha256"
	"encoding/base32"
	"fmt"
	"strings"
	"unicode"
)

// maxHandle is the longest handle made from a claim, in bytes.
const maxHandle = 64

// Format says which part of a claim becomes the handle.
type Format string

const (
	// Full uses the whole claim.
	Full Format = "full"

	// LocalPart uses the text before the last @, or the whole claim if it has
	// none.
	LocalPart Format = "local-part"
)

// Handles picks handles by an operator's settings. It is safe for concurrent
// use.
type Handles struct {
	claim    string
	format   Format
	reserved map[string]bool
}

// NewHandles returns a Handles that reads claim in the given format. With an
// empty claim every account gets its default handle, and format is not used.
//
// The reserved names add to admin and margit. They are normalized with
// the same format as the claim. NewHandles returns an error for a name that no handle can
// match, because it would reserve nothing.
func NewHandles(claim string, format Format, reserved []string) (*Handles, error) {
	if claim != "" && format != Full && format != LocalPart {
		return nil, fmt.Errorf("profiles: unknown handle format %q", format)
	}
	h := &Handles{claim: claim, format: format, reserved: map[string]bool{"admin": true, "margit": true}}
	for _, name := range reserved {
		n := normalize(name, format)
		if n == "" {
			return nil, fmt.Errorf("profiles: reserved name %q can't be a handle", name)
		}
		h.reserved[n] = true
	}
	return h, nil
}

// Select returns the handle to try first for a new profile. That is the claim
// handle, or DefaultHandle(accountID) if the claim gives no usable one. If
// another account holds the result, the caller falls back to DefaultHandle.
//
// The claims come from a verified ID token, decoded from JSON into any.
func (h *Handles) Select(accountID string, claims map[string]any) string {
	if handle := h.fromClaims(claims); handle != "" {
		return handle
	}
	return DefaultHandle(accountID)
}

// fromClaims returns "" if the claims give no usable handle.
func (h *Handles) fromClaims(claims map[string]any) string {
	if h.claim == "" {
		return ""
	}
	if h.claim == "email" {
		// Some providers send the string "true", which doesn't count.
		if verified, ok := claims["email_verified"].(bool); !ok || !verified {
			return ""
		}
	}
	value, ok := claims[h.claim].(string)
	if !ok {
		return ""
	}
	handle := normalize(value, h.format)
	if h.reserved[handle] {
		return ""
	}
	return handle
}

// DefaultHandle derives a handle from the account ID alone, so it reveals no
// claim. Its hyphen keeps it apart from every claim handle.
func DefaultHandle(accountID string) string {
	sum := sha256.Sum256([]byte(accountID))
	return "user-" + strings.ToLower(base32.StdEncoding.EncodeToString(sum[:])[:16])
}

// normalize returns "" if value gives no usable handle.
func normalize(value string, format Format) string {
	// The whole value counts, including a domain that LocalPart drops.
	if strings.ContainsFunc(value, func(r rune) bool { return r > unicode.MaxASCII }) {
		return ""
	}
	if format == LocalPart {
		if i := strings.LastIndexByte(value, '@'); i >= 0 {
			value = value[:i]
		}
	}
	words := strings.FieldsFunc(strings.ToLower(value), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	handle := strings.Join(words, "_")
	if len(handle) > maxHandle {
		return ""
	}
	return handle
}
