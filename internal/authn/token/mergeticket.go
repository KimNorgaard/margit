package token

import (
	"crypto/hmac"
	"crypto/sha512"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// MaxMergeDeadline is how far ahead the deadline of a merge may be when
	// storage issues its ticket. The forge sets it 15 minutes ahead, and its clock
	// may run up to a minute ahead of storage's.
	MaxMergeDeadline = 16 * time.Minute
	// MergeTicketSchemaVersion is the only MergeTicket schema version.
	MergeTicketSchemaVersion = 1

	mergeTicketPrefix = "margit.v1.MergeTicket\x00"

	// maxMergeTicket caps a ticket, so a large one fails before decoding. Every
	// field has a fixed or bounded size, so a valid one is smaller.
	maxMergeTicket = 1024
)

// SealMergeTicket returns mt and its MAC by k as unpadded base64url. It fails
// with ErrInvalid if a field is malformed, or if the deadline isn't after now or
// is more than MaxMergeDeadline ahead. The caller has verified the forge
// credential, that it covers the repository ID, and that the ID belongs to the
// names. See docs/adr/0092-browser-merge.md.
func SealMergeTicket(k Key, mt *margitv1.MergeTicket, now time.Time) (string, error) {
	if !k.valid() {
		return "", fmt.Errorf("%w: key not made by NewKey", ErrInvalid)
	}
	if err := checkMergeTicket(mt, now, MaxMergeDeadline); err != nil {
		return "", err
	}
	body, err := proto.Marshal(mt)
	if err != nil {
		return "", fmt.Errorf("token: encode merge ticket: %w", err)
	}
	b, err := proto.Marshal(&margitv1.SignedToken{
		Token: body,
		Mac:   &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(mergeTicketPrefix, body)},
	})
	if err != nil {
		return "", fmt.Errorf("token: encode merge ticket: %w", err)
	}
	return encoding.EncodeToString(b), nil
}

// OpenMergeTicket checks a ticket from SealMergeTicket with one of keys and its
// deadline against now, and returns it. A ticket shows only that a forge client
// asked for the merge. The caller still checks the client's repositories, the
// person's access and the request digest. Every failure wraps ErrInvalid.
func OpenMergeTicket(keys Keys, s string, now time.Time) (*margitv1.MergeTicket, error) {
	// The decoder skips CR and LF, so only a refusal here keeps a ticket to one
	// canonical string.
	if len(s) > maxMergeTicket || strings.ContainsAny(s, "\r\n") {
		return nil, fmt.Errorf("%w: merge ticket over %d bytes or with a line break", ErrInvalid, maxMergeTicket)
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
	case !hmac.Equal(k.macWith(mergeTicketPrefix, signed.GetToken()), mac.GetValue()):
		return nil, fmt.Errorf("%w: MAC", ErrInvalid)
	}

	mt := &margitv1.MergeTicket{}
	if err := proto.Unmarshal(signed.GetToken(), mt); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	// The issuing pod's clock may run up to MaxSkew ahead of this one.
	if err := checkMergeTicket(mt, now, MaxMergeDeadline+MaxSkew); err != nil {
		return nil, err
	}
	return mt, nil
}

// checkMergeTicket returns an error that wraps ErrInvalid unless every field of
// mt is well formed and its deadline is after now and at most ahead later.
func checkMergeTicket(mt *margitv1.MergeTicket, now time.Time, ahead time.Duration) error {
	deadline := mt.GetDeadline()
	err := checkTarget(mt)
	switch {
	case mt.GetSchemaVersion() != MergeTicketSchemaVersion:
		err = fmt.Errorf("schema version %d", mt.GetSchemaVersion())
	case len(mt.ProtoReflect().GetUnknown())+len(deadline.ProtoReflect().GetUnknown()) > 0:
		err = errors.New("unknown field")
	case err != nil:
	case !ulid.Valid(mt.GetOperationId()):
		err = errors.New("invalid operation ID")
	case !reviewindex.ValidClientID(mt.GetForgeClientId()):
		err = errors.New("invalid forge client ID")
	case len(mt.GetRequestDigest()) != sha512.Size384:
		err = errors.New("invalid request digest")
	case !deadline.IsValid():
		err = errors.New("invalid deadline")
	case !now.Before(deadline.AsTime()):
		err = errors.New("deadline passed")
	case deadline.AsTime().After(now.Add(ahead)):
		err = errors.New("deadline too far ahead")
	}
	if err != nil {
		return fmt.Errorf("%w: merge ticket: %w", ErrInvalid, err)
	}
	return nil
}
