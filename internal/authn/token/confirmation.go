package token

import (
	"crypto/hmac"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// ConfirmationLifetime is how long a person has to confirm an approval after
	// signing in for it.
	ConfirmationLifetime = 30 * time.Minute
	// ConfirmationSchemaVersion is the only ReviewConfirmation schema version.
	ConfirmationSchemaVersion = 1

	confirmationPrefix = "margit.v1.ReviewConfirmation\x00"

	// maxConfirmation caps a confirmation cookie, so a large one fails before
	// decoding. Every field has a fixed or bounded size, so a valid one is
	// smaller.
	maxConfirmation = 2048

	// formTokenSize is the number of random bytes in a form token.
	formTokenSize = 32

	// maxHumanSubject is the size of oidc-<issuer key>:<sub> with the longest sub
	// that an approval record can hold.
	maxHumanSubject = 5 + 32 + 1 + 255
)

// SealConfirmation returns rc and its MAC by k as a cookie value. It fails with
// ErrInvalid if OpenConfirmation would refuse the result at the issue time. The
// caller has signed the person in and checked their access. See
// docs/adr/0091-browser-approval.md.
func SealConfirmation(k Key, rc *margitv1.ReviewConfirmation) (string, error) {
	if !k.valid() {
		return "", fmt.Errorf("%w: key not made by NewKey", ErrInvalid)
	}
	if err := checkConfirmation(rc); err != nil {
		return "", err
	}
	body, err := proto.Marshal(rc)
	if err != nil {
		return "", fmt.Errorf("token: encode confirmation: %w", err)
	}
	b, err := proto.Marshal(&margitv1.SignedToken{
		Token: body,
		Mac:   &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(confirmationPrefix, body)},
	})
	if err != nil {
		return "", fmt.Errorf("token: encode confirmation: %w", err)
	}
	return encoding.EncodeToString(b), nil
}

// OpenConfirmation checks a cookie value from SealConfirmation with one of keys
// and its issue time against now, and returns the confirmation. It checks
// neither revocation, the account nor access, and it doesn't compare the form
// token with the one in a form. Every failure wraps ErrInvalid.
func OpenConfirmation(keys Keys, s string, now time.Time) (*margitv1.ReviewConfirmation, error) {
	// The decoder skips CR and LF, so only a refusal here keeps a confirmation to
	// one canonical string.
	if len(s) > maxConfirmation || strings.ContainsAny(s, "\r\n") {
		return nil, fmt.Errorf("%w: confirmation over %d bytes or with a line break", ErrInvalid, maxConfirmation)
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
	case !hmac.Equal(k.macWith(confirmationPrefix, signed.GetToken()), mac.GetValue()):
		return nil, fmt.Errorf("%w: MAC", ErrInvalid)
	}

	rc := &margitv1.ReviewConfirmation{}
	if err := proto.Unmarshal(signed.GetToken(), rc); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := checkConfirmation(rc); err != nil {
		return nil, err
	}
	issued := rc.GetIssuedAt().AsTime()
	switch {
	case !now.Before(issued.Add(ConfirmationLifetime)):
		return nil, fmt.Errorf("%w: confirmation expired", ErrInvalid)
	// The issuing pod's clock may run up to MaxSkew ahead of this one.
	case issued.After(now.Add(MaxSkew)):
		return nil, fmt.Errorf("%w: confirmation issued in the future", ErrInvalid)
	}
	return rc, nil
}

// checkConfirmation returns an error that wraps ErrInvalid unless every field
// of rc is well formed. It compares the issue time with no clock.
func checkConfirmation(rc *margitv1.ReviewConfirmation) error {
	err := checkTarget(rc)
	switch {
	case rc.GetSchemaVersion() != ConfirmationSchemaVersion:
		err = fmt.Errorf("schema version %d", rc.GetSchemaVersion())
	case len(rc.ProtoReflect().GetUnknown())+len(rc.GetIssuedAt().ProtoReflect().GetUnknown()) > 0:
		err = errors.New("unknown field")
	case err != nil:
	case !ulid.Valid(rc.GetOperationId()):
		err = errors.New("invalid operation ID")
	case rc.GetLatestWithdrawalSeq() == 1:
		// The entry at seq 1 always creates the repository.
		err = errors.New("no withdrawal has seq 1")
	default:
		err = checkGrant(rc, rc)
	}
	if err != nil {
		return fmt.Errorf("%w: confirmation: %w", ErrInvalid, err)
	}
	return nil
}

// grant is what a ReviewConfirmation and a MergeConfirmation hold about the
// person who signed in and the credential made for them.
type grant interface {
	GetSubject() string
	GetTokenId() string
	GetIssuedAt() *timestamppb.Timestamp
	GetFormToken() string
	GetScope() string
}

// checkGrant checks the form of g, and that its scope is write on t's
// repository. It compares the issue time with no clock.
func checkGrant(g grant, t target) error {
	issued := g.GetIssuedAt()
	formToken, formErr := encoding.DecodeString(g.GetFormToken())
	switch {
	case len(g.GetSubject()) > maxHumanSubject || !utf8.ValidString(g.GetSubject()) || !authn.IsHuman(g.GetSubject()):
		return errors.New("invalid subject")
	case !ulid.Valid(g.GetTokenId()):
		return errors.New("invalid token ID")
	case !issued.IsValid() || !issued.AsTime().Equal(ulid.Time(g.GetTokenId())):
		// An approval record has the same rule for its credential.
		return errors.New("issue time isn't the one in the token ID")

	// The decoder skips CR and LF, so the length check keeps a form token to one
	// string.
	case formErr != nil || len(formToken) != formTokenSize || len(g.GetFormToken()) != encoding.EncodedLen(formTokenSize):
		return errors.New("invalid form token")
	case g.GetScope() != t.GetOrg()+"/"+t.GetRepo()+":write":
		return errors.New("scope isn't write on the repository")
	}
	return nil
}

// target is the version to approve or merge. A LoginState, the
// ReviewConfirmation made from it and a MergeTicket all name one.
type target interface {
	GetOrg() string
	GetRepo() string
	GetRepoId() string
	GetPullRequestId() string
	GetVersionId() string
}

// checkTarget checks the form of t's names and IDs and looks nothing up.
func checkTarget(t target) error {
	if err := errors.Join(names.CheckOrg(t.GetOrg()), names.CheckRepo(t.GetRepo())); err != nil {
		return err
	}
	switch {
	case !ulid.Valid(t.GetRepoId()):
		return errors.New("invalid repository ID")
	case !ulid.Valid(t.GetPullRequestId()):
		return errors.New("invalid pull request ID")
	case !ulid.Valid(t.GetVersionId()):
		return errors.New("invalid version ID")
	}
	return nil
}
