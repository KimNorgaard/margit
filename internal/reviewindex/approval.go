package reviewindex

import (
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ApprovalRecord returns the record of a reviewer's approval of a version in
// the commit seq. It gives ErrKey for an invalid ID and ErrRecord for a seq of 0
// or an invalid a. It checks only the form of the values, not that the version
// exists or that the approval counts.
func ApprovalRecord(pullRequestID, versionID, reviewerID string, seq uint64, a *margitv1.ReviewApproval) (Record, error) {
	key, err := ApprovalKey(pullRequestID, versionID, reviewerID)
	if err != nil {
		return Record{}, err
	}
	if err := checkApproval(a); err != nil {
		return Record{}, fmt.Errorf("%w: approval: %w", ErrRecord, err)
	}
	return newRecord(key, seq, a)
}

// WithdrawalRecord returns the record of the latest withdrawal of a reviewer's
// approval of a version, in the commit seq. It gives ErrKey for an invalid ID
// and ErrRecord for a seq of 0 or an invalid w. It checks only the form of the
// values, not that whoever withdrew the approval was allowed to.
func WithdrawalRecord(pullRequestID, versionID, reviewerID string, seq uint64, w *margitv1.ReviewWithdrawal) (Record, error) {
	key, err := WithdrawalKey(pullRequestID, versionID, reviewerID)
	if err != nil {
		return Record{}, err
	}
	if err := checkWithdrawal(w); err != nil {
		return Record{}, fmt.Errorf("%w: withdrawal: %w", ErrRecord, err)
	}
	return newRecord(key, seq, w)
}

// DecodeApproval returns the value of an approval record. Any error wraps
// ErrRecord, also when r is of another kind.
func DecodeApproval(r Record) (*margitv1.ReviewApproval, error) {
	a := &margitv1.ReviewApproval{}
	if err := decodeValue(r, kindApproval, a); err != nil {
		return nil, err
	}
	if err := checkApproval(a); err != nil {
		return nil, fmt.Errorf("%w: approval: %w", ErrRecord, err)
	}
	return a, nil
}

// DecodeWithdrawal returns the value of a withdrawal record. Any error wraps
// ErrRecord, also when r is of another kind.
func DecodeWithdrawal(r Record) (*margitv1.ReviewWithdrawal, error) {
	w := &margitv1.ReviewWithdrawal{}
	if err := decodeValue(r, kindWithdrawal, w); err != nil {
		return nil, err
	}
	if err := checkWithdrawal(w); err != nil {
		return nil, fmt.Errorf("%w: withdrawal: %w", ErrRecord, err)
	}
	return w, nil
}

// CheckStoredIssueTime refuses nanos in the credential issue time of the encoded
// approval b that decoding would cut to their low 32 bits, because the rest could
// be the right ones. It checks every occurrence of the nanos and nothing else
// about the approval.
func CheckStoredIssueTime(b []byte) error {
	return checkVarints(b, (&margitv1.ReviewApproval{}).ProtoReflect().Descriptor())
}

func checkApproval(a *margitv1.ReviewApproval) error {
	if err := checkSubject(a.GetReviewerSubject()); err != nil {
		return err
	}
	issued := a.GetCredentialIssuedAt()
	switch {
	case !ulid.Valid(a.GetTokenId()):
		return errors.New("invalid token ID")
	case !issued.IsValid():
		// An unset time would read as the Unix epoch.
		return errors.New("invalid issue time")
	case !issued.AsTime().Equal(ulid.Time(a.GetTokenId())):
		return errors.New("issue time isn't the one in the token ID")
	case len(a.ProtoReflect().GetUnknown())+len(issued.ProtoReflect().GetUnknown()) > 0:
		return errors.New("unknown field")
	}
	return nil
}

func checkWithdrawal(w *margitv1.ReviewWithdrawal) error {
	if err := checkPerson(w.GetWithdrawerAccountId(), w.GetWithdrawerSubject()); err != nil {
		return err
	}
	if len(w.ProtoReflect().GetUnknown()) > 0 {
		return errors.New("unknown field")
	}
	return nil
}
