package token

import (
	"crypto/hmac"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// MergeConfirmationSchemaVersion is the only MergeConfirmation schema version.
	MergeConfirmationSchemaVersion = 1

	mergeConfirmationPrefix = "margit.v1.MergeConfirmation\x00"
)

// SealMergeConfirmation returns mc and its MAC by k as a cookie value. It fails
// with ErrInvalid if OpenMergeConfirmation would refuse the result at the issue
// time. The caller has opened the ticket's login state, checked the deadline
// against its clock, signed the person in and checked their access. See
// docs/adr/0092-browser-merge.md.
func SealMergeConfirmation(k Key, mc *margitv1.MergeConfirmation) (string, error) {
	if !k.valid() {
		return "", fmt.Errorf("%w: key not made by NewKey", ErrInvalid)
	}
	if err := checkMergeConfirmation(mc); err != nil {
		return "", err
	}
	body, err := proto.Marshal(mc)
	if err != nil {
		return "", fmt.Errorf("token: encode merge confirmation: %w", err)
	}
	b, err := proto.Marshal(&margitv1.SignedToken{
		Token: body,
		Mac:   &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(mergeConfirmationPrefix, body)},
	})
	if err != nil {
		return "", fmt.Errorf("token: encode merge confirmation: %w", err)
	}
	return encoding.EncodeToString(b), nil
}

// OpenMergeConfirmation checks a cookie value from SealMergeConfirmation with one
// of keys and its deadline and issue time against now, and returns the
// confirmation. It checks neither revocation, the account, access, the forge
// client's repositories nor the request digest, and it doesn't compare the form
// token with the one in a form. Every failure wraps ErrInvalid.
func OpenMergeConfirmation(keys Keys, s string, now time.Time) (*margitv1.MergeConfirmation, error) {
	// The decoder skips CR and LF, so only a refusal here keeps a confirmation to
	// one canonical string.
	if len(s) > maxConfirmation || strings.ContainsAny(s, "\r\n") {
		return nil, fmt.Errorf("%w: merge confirmation over %d bytes or with a line break", ErrInvalid, maxConfirmation)
	}
	raw, err := encoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	var signed margitv1.SignedToken
	if err := proto.Unmarshal(raw, &signed); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	mac := signed.GetMac()
	k, ok := keys[mac.GetKeyId()]
	switch {
	case len(signed.ProtoReflect().GetUnknown())+len(mac.ProtoReflect().GetUnknown()) > 0:
		return nil, fmt.Errorf("%w: unknown field", ErrInvalid)
	case mac.GetAlgorithm() != Algorithm:
		return nil, fmt.Errorf("%w: algorithm %q", ErrInvalid, mac.GetAlgorithm())
	case !ok || !k.valid():
		return nil, fmt.Errorf("%w: unknown key ID", ErrInvalid)
	case !hmac.Equal(k.macWith(mergeConfirmationPrefix, signed.GetToken()), mac.GetValue()):
		return nil, fmt.Errorf("%w: MAC", ErrInvalid)
	}

	mc := &margitv1.MergeConfirmation{}
	if err := proto.Unmarshal(signed.GetToken(), mc); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := checkMergeConfirmation(mc); err != nil {
		return nil, err
	}
	switch {
	case !now.Before(mc.GetMergeTicket().GetDeadline().AsTime()):
		return nil, fmt.Errorf("%w: merge confirmation expired", ErrInvalid)
	// The issuing pod's clock may run up to MaxSkew ahead of this one.
	case mc.GetIssuedAt().AsTime().After(now.Add(MaxSkew)):
		return nil, fmt.Errorf("%w: merge confirmation issued in the future", ErrInvalid)
	}
	return mc, nil
}

// checkMergeConfirmation returns an error that wraps ErrInvalid unless every
// field of mc is well formed and its ticket could be opened at the issue time.
// It compares neither time with a clock.
func checkMergeConfirmation(mc *margitv1.MergeConfirmation) error {
	issued, mt := mc.GetIssuedAt(), mc.GetMergeTicket()
	err := checkGrant(mc, mt)
	switch {
	case mc.GetSchemaVersion() != MergeConfirmationSchemaVersion:
		err = fmt.Errorf("schema version %d", mc.GetSchemaVersion())
	case len(mc.ProtoReflect().GetUnknown())+len(issued.ProtoReflect().GetUnknown()) > 0:
		err = errors.New("unknown field")
	case err != nil:
	default:
		return checkMergeTicket(mt, issued.AsTime(), MaxMergeDeadline+MaxSkew)
	}
	if err != nil {
		return fmt.Errorf("%w: merge confirmation: %w", ErrInvalid, err)
	}
	return nil
}
