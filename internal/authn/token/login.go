package token

import (
	"crypto/hmac"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// LoginLifetime is how long a browser login may take.
	LoginLifetime = 10 * time.Minute
	// LoginSchemaVersion is the LoginState schema version of an ordinary login.
	LoginSchemaVersion = 1
	// ApprovalLoginSchemaVersion is that of a sign-in that ends in an approval.
	ApprovalLoginSchemaVersion = 2
	// MergeLoginSchemaVersion is that of a sign-in that ends in a merge.
	MergeLoginSchemaVersion = 3
	// SSHLoginSchemaVersion is that of a sign-in to manage SSH login keys.
	SSHLoginSchemaVersion = 4
	// RefPolicyLoginSchemaVersion is that of a sign-in to edit branch protection.
	RefPolicyLoginSchemaVersion = 5

	loginPrefix = "margit.v1.LoginState\x00"

	// maxLogin caps a login cookie, so a large one fails before decoding.
	maxLogin = 1024
)

// SealLogin returns the state of an ordinary login and its MAC by k as a cookie
// value. It refuses every other kind of sign-in.
func SealLogin(k Key, ls *margitv1.LoginState) (string, error) {
	return sealState(k, ls, checkOrdinaryLogin)
}

// SealApprovalLogin is SealLogin for a sign-in that ends in an approval. It
// fails with ErrInvalid unless ls names one version in full, and doesn't look
// that version up. See docs/adr/0091-browser-approval.md.
func SealApprovalLogin(k Key, ls *margitv1.LoginState) (string, error) {
	return sealState(k, ls, checkApprovalLogin)
}

// SealMergeLogin is SealLogin for a sign-in that ends in a merge. It fails with
// ErrInvalid unless ls holds a ticket that OpenMergeTicket could return at now,
// and expires after now and at most LoginLifetime later. The caller has opened
// that ticket. See docs/adr/0092-browser-merge.md.
func SealMergeLogin(k Key, ls *margitv1.LoginState, now time.Time) (string, error) {
	return sealState(k, ls, func(ls *margitv1.LoginState) error {
		if err := checkMergeLogin(now)(ls); err != nil {
			return err
		}
		return checkLoginExpiry(ls, now, LoginLifetime)
	})
}

// SealSSHLogin seals the state of a sign-in to manage SSH login keys. The
// caller supplies the verified registry epoch. See docs/adr/0135-ssh-login-grants.md.
func SealSSHLogin(k Key, ls *margitv1.LoginState, now time.Time) (string, error) {
	s, err := sealState(k, ls, func(ls *margitv1.LoginState) error {
		if err := checkSSHLogin(ls); err != nil {
			return err
		}
		return checkLoginExpiry(ls, now, LoginLifetime)
	})
	if len(s) > maxLogin {
		return "", fmt.Errorf("%w: login state too large", ErrInvalid)
	}
	return s, err
}

func sealState(k Key, ls *margitv1.LoginState, check func(*margitv1.LoginState) error) (string, error) {
	if err := check(ls); err != nil {
		return "", err
	}
	return sealCookie(k, loginPrefix, ls)
}

func sealCookie(k Key, prefix string, msg proto.Message) (string, error) {
	if !k.valid() {
		return "", fmt.Errorf("%w: key not made by NewKey", ErrInvalid)
	}
	body, err := proto.Marshal(msg)
	if err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	b, err := proto.Marshal(&margitv1.SignedToken{
		Token: body,
		Mac:   &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(prefix, body)},
	})
	if err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	return encoding.EncodeToString(b), nil
}

// OpenLogin checks a cookie value from SealLogin with one of keys and
// returns its login state. It refuses every other kind of sign-in because its
// caller issues an access token. Every failure wraps ErrInvalid.
func OpenLogin(keys Keys, s string, now time.Time) (*margitv1.LoginState, error) {
	return openState(keys, s, now, checkOrdinaryLogin)
}

// OpenApprovalLogin is OpenLogin for a value from SealApprovalLogin, and refuses
// every other. Its caller must not issue an access token.
func OpenApprovalLogin(keys Keys, s string, now time.Time) (*margitv1.LoginState, error) {
	return openState(keys, s, now, checkApprovalLogin)
}

// OpenMergeLogin is OpenLogin for a value from SealMergeLogin, and refuses every
// other. It also checks the deadline of the merge against now. Its caller must
// not issue an access token.
func OpenMergeLogin(keys Keys, s string, now time.Time) (*margitv1.LoginState, error) {
	return openState(keys, s, now, checkMergeLogin(now))
}

// OpenSSHLogin opens only a sign-in for SSH login keys. Its caller must recheck
// the epoch against the registry after sign-in and must never issue an access token.
func OpenSSHLogin(keys Keys, s string, now time.Time) (*margitv1.LoginState, error) {
	return openState(keys, s, now, checkSSHLogin)
}

// OpenRefPolicyLogin opens only a sign-in to edit the branch protection of one
// repository. It doesn't look up the repository or check access to it, and its
// caller must never issue an access token. Nothing seals this state yet, because
// every pod must be able to read it first. See docs/adr/0143-browser-ref-policy.md.
func OpenRefPolicyLogin(keys Keys, s string, now time.Time) (*margitv1.LoginState, error) {
	return openState(keys, s, now, checkRefPolicyLogin)
}

func openState(keys Keys, s string, now time.Time, check func(*margitv1.LoginState) error) (*margitv1.LoginState, error) {
	signed, err := verifyCookie(keys, loginPrefix, s, maxLogin)
	if err != nil {
		return nil, err
	}
	if err := checkVersionRange(signed.GetToken()); err != nil {
		return nil, err
	}
	var ls margitv1.LoginState
	if err := proto.Unmarshal(signed.GetToken(), &ls); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if v := ls.GetSchemaVersion(); (v == SSHLoginSchemaVersion || v == RefPolicyLoginSchemaVersion) && unknownEnvelope(signed) {
		return nil, fmt.Errorf("%w: login state: unknown field", ErrInvalid)
	}
	if err := check(&ls); err != nil {
		return nil, err
	}

	// The starting pod's clock may run up to MaxSkew ahead of this one.
	if err := checkLoginExpiry(&ls, now, LoginLifetime+MaxSkew); err != nil {
		return nil, err
	}
	return &ls, nil
}

// checkVersionRange refuses an encoded login state if any schema_version in it is
// over 32 bits. A decoder would keep only the low 32 bits, which could be a known
// version.
func checkVersionRange(b []byte) error {
	for len(b) > 0 {
		num, typ, tag := protowire.ConsumeTag(b)
		if tag < 0 {
			return fmt.Errorf("%w: login state: %w", ErrInvalid, protowire.ParseError(tag))
		}
		n := protowire.ConsumeFieldValue(num, typ, b[tag:])
		if n < 0 {
			return fmt.Errorf("%w: login state: %w", ErrInvalid, protowire.ParseError(n))
		}
		if num == 1 && typ == protowire.VarintType {
			if v, _ := protowire.ConsumeVarint(b[tag:]); v > math.MaxUint32 {
				return fmt.Errorf("%w: login schema version %d", ErrInvalid, v)
			}
		}
		b = b[tag+n:]
	}
	return nil
}

func verifyCookie(keys Keys, prefix, s string, limit int) (*margitv1.SignedToken, error) {
	if len(s) > limit || strings.ContainsAny(s, "\r\n") {
		return nil, fmt.Errorf("%w: invalid cookie length or line break", ErrInvalid)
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
		return nil, fmt.Errorf("%w: cookie MAC algorithm", ErrInvalid)
	case !ok || !k.valid():
		return nil, fmt.Errorf("%w: unknown key ID", ErrInvalid)
	case !hmac.Equal(k.macWith(prefix, signed.GetToken()), mac.GetValue()):
		return nil, fmt.Errorf("%w: MAC", ErrInvalid)
	}
	return &signed, nil
}

func unknownEnvelope(s *margitv1.SignedToken) bool {
	return len(s.ProtoReflect().GetUnknown())+len(s.GetMac().ProtoReflect().GetUnknown()) > 0
}

// checkLoginExpiry returns an error that wraps ErrInvalid unless ls expires after
// now and at most ahead later.
func checkLoginExpiry(ls *margitv1.LoginState, now time.Time, ahead time.Duration) error {
	expires := ls.GetExpiresAt().AsTime()
	switch {
	case !now.Before(expires):
		return fmt.Errorf("%w: login expired", ErrInvalid)
	case expires.After(now.Add(ahead)):
		return fmt.Errorf("%w: login expires too late", ErrInvalid)
	}
	return nil
}

func checkOrdinaryLogin(ls *margitv1.LoginState) error {
	if err := checkLogin(ls, LoginSchemaVersion); err != nil {
		return err
	}
	if namesApproval(ls) {
		return fmt.Errorf("%w: ordinary login names a version to approve", ErrInvalid)
	}
	if ls.GetMergeTicket() != nil {
		return fmt.Errorf("%w: ordinary login holds a merge ticket", ErrInvalid)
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
	if ls.GetMergeTicket() != nil {
		return fmt.Errorf("%w: login for an approval holds a merge ticket", ErrInvalid)
	}
	return nil
}

// checkMergeLogin returns a check that the ticket in a login state still follows
// every rule of OpenMergeTicket for its fields and its deadline at now.
func checkMergeLogin(now time.Time) func(*margitv1.LoginState) error {
	return func(ls *margitv1.LoginState) error {
		if err := checkLogin(ls, MergeLoginSchemaVersion); err != nil {
			return err
		}
		expires := ls.GetExpiresAt()
		switch {
		case len(ls.ProtoReflect().GetUnknown())+len(expires.ProtoReflect().GetUnknown()) > 0:
			return fmt.Errorf("%w: login state: unknown field", ErrInvalid)
		case !expires.IsValid():
			return fmt.Errorf("%w: login state: invalid expiry", ErrInvalid)
		case namesApproval(ls):
			return fmt.Errorf("%w: login for a merge names a version to approve", ErrInvalid)
		}
		return checkMergeTicket(ls.GetMergeTicket(), now, MaxMergeDeadline+MaxSkew)
	}
}

func checkSSHLogin(ls *margitv1.LoginState) error {
	if err := checkLogin(ls, SSHLoginSchemaVersion); err != nil {
		return err
	}
	expires := ls.GetExpiresAt()
	if namesApproval(ls) || ls.GetMergeTicket() != nil || !ulid.Valid(ls.GetSshEpoch()) || !expires.IsValid() ||
		len(ls.ProtoReflect().GetUnknown())+len(expires.ProtoReflect().GetUnknown()) > 0 {
		return fmt.Errorf("%w: SSH login state", ErrInvalid)
	}
	return nil
}

func checkRefPolicyLogin(ls *margitv1.LoginState) error {
	if err := checkLogin(ls, RefPolicyLoginSchemaVersion); err != nil {
		return err
	}
	expires := ls.GetExpiresAt()
	err := errors.Join(names.CheckOrg(ls.GetOrg()), names.CheckRepo(ls.GetRepo()))
	switch {
	case len(ls.ProtoReflect().GetUnknown())+len(expires.ProtoReflect().GetUnknown()) > 0:
		err = errors.New("unknown field")
	case !expires.IsValid():
		err = errors.New("invalid expiry")
	case ls.GetPullRequestId() != "" || ls.GetVersionId() != "":
		err = errors.New("names a version to approve")
	case ls.GetMergeTicket() != nil:
		err = errors.New("holds a merge ticket")
	case err == nil && !ulid.Valid(ls.GetRepoId()):
		err = errors.New("invalid repository ID")
	}
	if err != nil {
		return fmt.Errorf("%w: ref policy login state: %w", ErrInvalid, err)
	}
	return nil
}

// namesApproval reports whether ls holds any part of a version to approve.
func namesApproval(ls *margitv1.LoginState) bool {
	return ls.GetOrg() != "" || ls.GetRepo() != "" || ls.GetRepoId() != "" || ls.GetPullRequestId() != "" || ls.GetVersionId() != ""
}

// checkLogin checks the fields that every login has, except its expiry.
func checkLogin(ls *margitv1.LoginState, version uint32) error {
	switch {
	case ls.GetSchemaVersion() != version:
		return fmt.Errorf("%w: login schema version %d", ErrInvalid, ls.GetSchemaVersion())
	case version != SSHLoginSchemaVersion && ls.GetSshEpoch() != "":
		return fmt.Errorf("%w: unexpected SSH login epoch", ErrInvalid)
	case ls.GetState() == "" || ls.GetNonce() == "" || ls.GetCodeVerifier() == "":
		return fmt.Errorf("%w: empty login state field", ErrInvalid)
	}
	return nil
}
