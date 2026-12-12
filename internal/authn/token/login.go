package token

import (
	"crypto/hmac"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// LoginLifetime is how long a browser login may take.
	LoginLifetime = 10 * time.Minute
	// LoginSchemaVersion is the only LoginState schema version.
	LoginSchemaVersion = 1

	loginPrefix = "margit.v1.LoginState\x00"

	// maxLogin caps a login cookie, so a large one fails before decoding.
	maxLogin = 1024
)

// SealLogin returns ls and its MAC by k as a cookie value.
func SealLogin(k Key, ls *margitv1.LoginState) (string, error) {
	if !k.valid() {
		return "", fmt.Errorf("%w: key not made by NewKey", ErrInvalid)
	}
	body, err := proto.Marshal(ls)
	if err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	b, err := proto.Marshal(&margitv1.SignedToken{
		Token: body,
		Mac:   &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(loginPrefix, body)},
	})
	if err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	return encoding.EncodeToString(b), nil
}

// OpenLogin checks a cookie value from SealLogin with one of keys and
// returns its login state. Every failure wraps ErrInvalid.
func OpenLogin(keys Keys, s string, now time.Time) (*margitv1.LoginState, error) {
	if len(s) > maxLogin || strings.ContainsAny(s, "\r\n") {
		return nil, fmt.Errorf("%w: login state too large", ErrInvalid)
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
	case mac.GetAlgorithm() != Algorithm:
		return nil, fmt.Errorf("%w: algorithm %q", ErrInvalid, mac.GetAlgorithm())
	case !ok || !k.valid():
		return nil, fmt.Errorf("%w: unknown key ID", ErrInvalid)
	case !hmac.Equal(k.macWith(loginPrefix, signed.GetToken()), mac.GetValue()):
		return nil, fmt.Errorf("%w: MAC", ErrInvalid)
	}

	var ls margitv1.LoginState
	if err := proto.Unmarshal(signed.GetToken(), &ls); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	expires := ls.GetExpiresAt().AsTime()
	switch {
	case ls.GetSchemaVersion() != LoginSchemaVersion:
		return nil, fmt.Errorf("%w: login schema version %d", ErrInvalid, ls.GetSchemaVersion())
	case ls.GetState() == "" || ls.GetNonce() == "" || ls.GetCodeVerifier() == "":
		return nil, fmt.Errorf("%w: empty login state field", ErrInvalid)
	case !now.Before(expires):
		return nil, fmt.Errorf("%w: login expired", ErrInvalid)
	// The starting pod's clock may run up to MaxSkew ahead of this one.
	case expires.After(now.Add(LoginLifetime + MaxSkew)):
		return nil, fmt.Errorf("%w: login expires too late", ErrInvalid)
	}
	return &ls, nil
}
