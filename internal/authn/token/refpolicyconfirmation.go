package token

import (
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// RefPolicyConfirmationLifetime is how long a person can edit branch
	// protection after signing in for it.
	RefPolicyConfirmationLifetime = 10 * time.Minute
	// RefPolicyConfirmationSchemaVersion is the only RefPolicyConfirmation schema
	// version.
	RefPolicyConfirmationSchemaVersion = 1

	refPolicyConfirmationPrefix = "margit.v1.RefPolicyConfirmation\x00"
)

// OpenRefPolicyConfirmation checks a __Host-margit-ref-policy cookie value with
// one of keys and its lifetime against now. It checks neither revocation, the
// account, the repository nor access. Every failure wraps ErrInvalid. Nothing
// seals this cookie yet, because every pod must be able to read it first. See
// docs/adr/0143-browser-ref-policy.md.
func OpenRefPolicyConfirmation(keys Keys, s string, now time.Time) (*margitv1.RefPolicyConfirmation, error) {
	signed, err := verifyCookie(keys, refPolicyConfirmationPrefix, s, maxConfirmation)
	if err != nil {
		return nil, err
	}
	if unknownEnvelope(signed) {
		return nil, fmt.Errorf("%w: ref policy confirmation: unknown field in envelope", ErrInvalid)
	}
	if err := checkVersionRange(signed.GetToken()); err != nil {
		return nil, fmt.Errorf("ref policy confirmation: %w", err)
	}
	c := &margitv1.RefPolicyConfirmation{}
	if err := proto.Unmarshal(signed.GetToken(), c); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := checkRefPolicyConfirmation(c); err != nil {
		return nil, fmt.Errorf("%w: ref policy confirmation: %w", ErrInvalid, err)
	}
	switch {
	case !now.Before(c.GetExpiresAt().AsTime()):
		return nil, fmt.Errorf("%w: ref policy confirmation expired", ErrInvalid)
	// The issuing pod's clock may run up to MaxSkew ahead of this one.
	case c.GetIssuedAt().AsTime().After(now.Add(MaxSkew)):
		return nil, fmt.Errorf("%w: ref policy confirmation issued in the future", ErrInvalid)
	}
	return c, nil
}

// checkRefPolicyConfirmation checks the form of every field of c. It compares
// neither time with a clock.
func checkRefPolicyConfirmation(c *margitv1.RefPolicyConfirmation) error {
	issued, expires := c.GetIssuedAt(), c.GetExpiresAt()
	switch {
	case c.GetSchemaVersion() != RefPolicyConfirmationSchemaVersion:
		return fmt.Errorf("schema version %d", c.GetSchemaVersion())
	case len(c.ProtoReflect().GetUnknown())+len(issued.ProtoReflect().GetUnknown())+len(expires.ProtoReflect().GetUnknown()) > 0:
		return errors.New("unknown field")
	case !ulid.Valid(c.GetRepoId()):
		return errors.New("invalid repository ID")
	case len(c.GetSubject()) > maxHumanSubject || !authn.IsHuman(c.GetSubject()):
		return errors.New("invalid subject")
	case !ulid.Valid(c.GetAccountId()):
		return errors.New("invalid account ID")
	case !ulid.Valid(c.GetTokenId()):
		return errors.New("invalid token ID")
	case !issued.IsValid() || !issued.AsTime().Equal(ulid.Time(c.GetTokenId())):
		return errors.New("issue time isn't the one in the token ID")
	case !expires.IsValid() || !expires.AsTime().Equal(issued.AsTime().Add(RefPolicyConfirmationLifetime)):
		return errors.New("expiry isn't ten minutes after the issue time")
	}
	return errors.Join(names.CheckOrg(c.GetOrg()), names.CheckRepo(c.GetRepo()))
}
