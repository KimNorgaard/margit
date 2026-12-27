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
	// LoginSchemaVersion is the LoginState schema version of an ordinary login.
	LoginSchemaVersion = 1
	// ApprovalLoginSchemaVersion is that of a sign-in that ends in an approval.
	ApprovalLoginSchemaVersion = 2

	loginPrefix = "margit.v1.LoginState\x00"

	// maxLogin caps a login cookie, so a large one fails before decoding.
	maxLogin = 1024
)

// SealLogin returns the state of an ordinary login and its MAC by k as a cookie
// value. It refuses the state of a sign-in for an approval, and one that names
// any part of a version to approve.
func SealLogin(k Key, ls *margitv1.LoginState) (string, error) {
	return sealState(k, ls, checkOrdinaryLogin)
}

// SealApprovalLogin is SealLogin for a sign-in that ends in an approval. It
// fails with ErrInvalid unless ls names one version in full, and doesn't look
// that version up. See docs/adr/0091-browser-approval.md.
func SealApprovalLogin(k Key, ls *margitv1.LoginState) (string, error) {
	return sealState(k, ls, checkApprovalLogin)
}

func sealState(k Key, ls *margitv1.LoginState, check func(*margitv1.LoginState) error) (string, error) {
	if !k.valid() {
		return "", fmt.Errorf("%w: key not made by NewKey", ErrInvalid)
	}
	if err := check(ls); err != nil {
		return "", err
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
// returns its login state. It refuses a value from SealApprovalLogin, because
// its caller issues an access token. Every failure wraps ErrInvalid.
func OpenLogin(keys Keys, s string, now time.Time) (*margitv1.LoginState, error) {
	return openState(keys, s, now, checkOrdinaryLogin)
}

// OpenApprovalLogin is OpenLogin for a value from SealApprovalLogin, and refuses
// one from SealLogin. Its caller must not issue an access token.
func OpenApprovalLogin(keys Keys, s string, now time.Time) (*margitv1.LoginState, error) {
	return openState(keys, s, now, checkApprovalLogin)
}

func openState(keys Keys, s string, now time.Time, check func(*margitv1.LoginState) error) (*margitv1.LoginState, error) {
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
	if err := check(&ls); err != nil {
		return nil, err
	}
	expires := ls.GetExpiresAt().AsTime()
	switch {
	case !now.Before(expires):
		return nil, fmt.Errorf("%w: login expired", ErrInvalid)
	// The starting pod's clock may run up to MaxSkew ahead of this one.
	case expires.After(now.Add(LoginLifetime + MaxSkew)):
		return nil, fmt.Errorf("%w: login expires too late", ErrInvalid)
	}
	return &ls, nil
}

func checkOrdinaryLogin(ls *margitv1.LoginState) error {
	if err := checkLogin(ls, LoginSchemaVersion); err != nil {
		return err
	}
	if ls.GetOrg() != "" || ls.GetRepo() != "" || ls.GetRepoId() != "" || ls.GetPullRequestId() != "" || ls.GetVersionId() != "" {
		return fmt.Errorf("%w: ordinary login names a version to approve", ErrInvalid)
	}
	return nil
}

func checkApprovalLogin(ls *margitv1.LoginState) error {
	if err := checkLogin(ls, ApprovalLoginSchemaVersion); err != nil {
		return err
	}
	if err := checkTarget(ls); err != nil {
		return fmt.Errorf("%w: login state: %w", ErrInvalid, err)
	}
	return nil
}

// checkLogin checks the fields that every login has, except its expiry.
func checkLogin(ls *margitv1.LoginState, version uint32) error {
	switch {
	case ls.GetSchemaVersion() != version:
		return fmt.Errorf("%w: login schema version %d", ErrInvalid, ls.GetSchemaVersion())
	case ls.GetState() == "" || ls.GetNonce() == "" || ls.GetCodeVerifier() == "":
		return fmt.Errorf("%w: empty login state field", ErrInvalid)
	}
	return nil
}
