package token

import (
	"crypto/hmac"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	refPolicyFormPrefix   = "margit.v1.RefPolicyForm\x00"
	maxRefPolicyFormToken = 256

	// maxRefPolicyFormRequest matches the body limit of the Storage API.
	maxRefPolicyFormRequest = 64 << 10
)

// RefPolicyForm identifies a step of a branch protection edit.
type RefPolicyForm struct {
	// Action is "preview" or "replace".
	Action string
	RepoID string
	// Revision is the one the edit started from, empty if no policy was ever set.
	Revision string
	// Request is the entire canonical request to confirm, including every rule
	// and the signer version. It is empty for preview, whose form is issued
	// before the person edits the rules.
	Request []byte
}

// CheckRefPolicyForm verifies value, a form token, against f and the exact
// __Host-margit-ref-policy cookie, whose expiry also ends the form. Every
// failure wraps ErrInvalid.
//
// For replace, the caller must first validate f.Request as a ref policy request
// that names f.Revision, and encode it canonically. This function checks only
// its size. On each request, and again after reading the body before a write,
// the caller must also check expiry, revocations, the account, the repository's
// path and ID, and access. Nothing seals this token yet, because every pod must
// be able to read it first. See docs/adr/0143-browser-ref-policy.md.
func CheckRefPolicyForm(keys Keys, cookie string, f RefPolicyForm, value string, now time.Time) error {
	// The decoder skips CR and LF.
	if len(value) > maxRefPolicyFormToken || strings.ContainsAny(value, "\r\n") {
		return ErrInvalid
	}
	b, err := encoding.DecodeString(value)
	var mac margitv1.Signature
	if err != nil || proto.Unmarshal(b, &mac) != nil || len(mac.ProtoReflect().GetUnknown()) != 0 {
		return ErrInvalid
	}
	k, ok := keys[mac.GetKeyId()]
	if !ok || !k.valid() || mac.GetAlgorithm() != Algorithm {
		return ErrInvalid
	}
	body, err := f.message(keys, cookie, now)
	if err != nil {
		return err
	}
	if !hmac.Equal(k.macWith(refPolicyFormPrefix, body), mac.GetValue()) {
		return ErrInvalid
	}
	return nil
}

func (f RefPolicyForm) message(keys Keys, cookie string, now time.Time) ([]byte, error) {
	c, err := OpenRefPolicyConfirmation(keys, cookie, now)
	if err != nil {
		return nil, err
	}
	if f.RepoID != c.GetRepoId() || f.Revision != "" && !ulid.Valid(f.Revision) {
		return nil, ErrInvalid
	}
	switch f.Action {
	case "preview":
		if len(f.Request) != 0 {
			return nil, ErrInvalid
		}
	case "replace":
		if len(f.Request) == 0 || len(f.Request) > maxRefPolicyFormRequest {
			return nil, ErrInvalid
		}
	default:
		return nil, ErrInvalid
	}

	// Only the request can contain NUL, and it comes last.
	return []byte(strings.Join([]string{cookie, f.Action, f.RepoID, f.Revision, string(f.Request)}, "\x00")), nil
}
