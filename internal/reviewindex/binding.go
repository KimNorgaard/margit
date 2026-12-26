package reviewindex

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrBinding means a merge binding is invalid. Errors never repeat what the
// binding holds.
var ErrBinding = errors.New("reviewindex: invalid merge binding")

// MaxBindingSize is the most bytes that an encoded merge binding can have. The
// rest of a record of maxRecordSize fits the largest key and receipt.
const MaxBindingSize = 3584

// EncodeMergeBinding returns the encoded b, or ErrBinding if b is invalid. It
// checks only the form of the values. The largest valid binding encodes to
// fewer bytes than the limit of DecodeMergeBinding.
func EncodeMergeBinding(b *margitv1.MergeBinding) ([]byte, error) {
	if err := checkMergeBinding(b); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBinding, err)
	}
	enc, err := proto.Marshal(b)
	if err != nil {
		return nil, fmt.Errorf("%w: can't be encoded", ErrBinding)
	}
	return enc, nil
}

// DecodeMergeBinding returns the binding in enc. Any error wraps ErrBinding. It
// checks only the form of the values, not that they match a registration, the
// caller or each other.
func DecodeMergeBinding(enc []byte) (*margitv1.MergeBinding, error) {
	if len(enc) > MaxBindingSize {
		return nil, fmt.Errorf("%w: over the limit of %d bytes", ErrBinding, MaxBindingSize)
	}

	// The error of Unmarshal could repeat what the binding holds.
	b := &margitv1.MergeBinding{}
	if err := proto.Unmarshal(enc, b); err != nil {
		return nil, fmt.Errorf("%w: can't be decoded", ErrBinding)
	}
	if err := checkMergeBinding(b); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBinding, err)
	}
	return b, nil
}

func checkMergeBinding(b *margitv1.MergeBinding) error {
	switch {
	case !ulid.Valid(b.GetOperationId()):
		return errors.New("invalid operation ID")
	case len(b.GetRequestDigest()) != sha512.Size384:
		return errors.New("invalid request digest")
	case !ValidMarker(b.GetMarker()):
		return errors.New("invalid marker")
	case !ValidClientID(b.GetForgeClientId()):
		return errors.New("invalid forge client ID")
	case !ulid.Valid(b.GetRepoId()):
		return errors.New("invalid repository ID")
	case !ulid.Valid(b.GetPullRequestId()):
		return errors.New("invalid pull request ID")
	case !ulid.Valid(b.GetVersionId()):
		return errors.New("invalid version ID")
	case len(b.ProtoReflect().GetUnknown()) > 0:
		return errors.New("unknown field")
	}
	if err := CheckComparison(b.GetSourceRef(), b.GetTargetRef(), b.GetSourceOid(), b.GetTargetOid(), b.GetMergeBase()); err != nil {
		return err
	}
	return checkPerson(b.GetActorAccountId(), b.GetActorSubject())
}

// CheckComparison returns an error if a ref or OID is invalid or both refs are
// the same. It checks only the form of the values.
func CheckComparison(sourceRef, targetRef []byte, sourceOID, targetOID, mergeBase string) error {
	switch {
	case !validBranch(sourceRef):
		return errors.New("invalid source ref")
	case !validBranch(targetRef):
		return errors.New("invalid target ref")
	case bytes.Equal(sourceRef, targetRef):
		return errors.New("source and target are the same ref")
	case !validOID(sourceOID):
		return errors.New("invalid source OID")
	case !validOID(targetOID):
		return errors.New("invalid target OID")
	case !validOID(mergeBase):
		return errors.New("invalid merge base")
	}
	return nil
}

// ValidMarker reports whether marker is initial-<ulid>, the only form that a
// manifest holds. A restored-<ulid> marker exists only in the operator's file.
func ValidMarker(marker string) bool {
	id, ok := strings.CutPrefix(marker, "initial-")
	return ok && ulid.Valid(id)
}
