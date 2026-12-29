package reviewindex

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// OperationRecord returns the receipt of an operation in repoID that the commit
// seq recorded. The key comes from ForgeOperationKey for a merge or its
// cancellation, and from AccountOperationKey for an approval or withdrawal. It
// gives ErrKey for an invalid key and ErrRecord for a seq below 2 or an invalid
// op, or one that doesn't agree with repoID, key and seq. It doesn't check that
// the digest is that of the request.
func OperationRecord(repoID string, key []byte, seq uint64, op *margitv1.ReviewOperation) (Record, error) {
	if err := CheckKey(key); err != nil {
		return Record{}, err
	}
	if err := checkOperation(repoID, key, seq, op); err != nil {
		return Record{}, fmt.Errorf("%w: operation: %w", ErrRecord, err)
	}
	return newRecord(bytes.Clone(key), seq, op)
}

// DecodeOperation returns the value of an operation record in the index of
// repoID. Any error wraps ErrRecord, also when r is of another kind or its key
// and value disagree. It checks no more than OperationRecord does.
func DecodeOperation(repoID string, r Record) (*margitv1.ReviewOperation, error) {
	if err := checkBindingSize(r.UncheckedValue); err != nil {
		return nil, fmt.Errorf("%w: operation: %w", ErrRecord, err)
	}
	kind := byte(kindForgeOperation)
	if len(r.Key) > 0 && r.Key[0] == kindAccountOperation {
		kind = kindAccountOperation
	}
	op := &margitv1.ReviewOperation{}
	if err := decodeValue(r, kind, op); err != nil {
		return nil, err
	}
	if err := checkOperation(repoID, r.Key, r.Seq, op); err != nil {
		return nil, fmt.Errorf("%w: operation: %w", ErrRecord, err)
	}
	return op, nil
}

// checkBindingSize checks the merge binding as encoded in the operation b.
// Decoding merges the occurrences of a message field, so their sizes add up.
func checkBindingSize(b []byte) error {
	const mergeField = 1

	size := 0
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeField(b)
		if n < 0 {
			return errors.New("can't be decoded")
		}
		if num == mergeField && typ == protowire.BytesType {
			_, _, tag := protowire.ConsumeTag(b)
			v, _ := protowire.ConsumeBytes(b[tag:])
			size += len(v)
		}
		b = b[n:]
	}
	if size > MaxBindingSize {
		return fmt.Errorf("merge binding over the limit of %d bytes", MaxBindingSize)
	}
	return nil
}

// checkOperation needs a valid key.
func checkOperation(repoID string, key []byte, seq uint64, op *margitv1.ReviewOperation) error {
	// Sequence 1 always creates the repository.
	if seq < 2 {
		return errors.New("sequence below 2")
	}

	merge, approve, withdraw := op.GetMerge(), op.GetApprove(), op.GetWithdraw()
	var err error
	switch {
	case merge != nil && approve == nil && withdraw == nil:
		err = checkMerge(repoID, key, merge)
	case approve != nil && merge == nil && withdraw == nil:
		err = checkApprove(key, approve)
	case withdraw != nil && merge == nil && approve == nil:
		err = checkWithdraw(key, withdraw)
	default:
		err = errors.New("not exactly one kind")
	}
	if err != nil {
		return err
	}

	switch op.GetOutcome() {
	case margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED:
	case margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED: //nolint:misspell // the spelling of ADR 0087
		if merge == nil {
			return errors.New("only a merge can be canceled")
		}
	case margitv1.ReviewOutcome_REVIEW_OUTCOME_UNSPECIFIED:
		return errors.New("no outcome")
	default:
		return errors.New("invalid outcome")
	}

	id, ok := strings.CutPrefix(op.GetEntryKey(), fmt.Sprintf("repos/%s/wal/%020d-", repoID, seq))
	if !ok || !ulid.Valid(repoID) || !ulid.Valid(id) {
		return errors.New("entry key isn't one of the repository and sequence")
	}
	if len(op.ProtoReflect().GetUnknown()) > 0 {
		return errors.New("unknown field")
	}
	return nil
}

func checkMerge(repoID string, key []byte, b *margitv1.MergeBinding) error {
	if err := checkMergeBinding(b); err != nil {
		return err
	}
	if b.GetRepoId() != repoID {
		return errors.New("merge binding of another repository")
	}
	want, err := ForgeOperationKey(b.GetForgeClientId(), b.GetOperationId())
	if err != nil || !bytes.Equal(key, want) {
		return errors.New("merge binding doesn't match the key")
	}
	return nil
}

func checkApprove(key []byte, a *margitv1.ApproveOperation) error {
	if len(a.ProtoReflect().GetUnknown()) > 0 {
		return errors.New("unknown field")
	}
	if err := checkAccountOperation(key, a.GetRequestDigest(), a.GetPullRequestId(), a.GetVersionId()); err != nil {
		return err
	}
	return checkApproval(a.GetApproval())
}

func checkWithdraw(key []byte, w *margitv1.WithdrawOperation) error {
	if len(w.ProtoReflect().GetUnknown()) > 0 {
		return errors.New("unknown field")
	}
	if err := checkAccountOperation(key, w.GetRequestDigest(), w.GetPullRequestId(), w.GetVersionId()); err != nil {
		return err
	}
	if !ulid.Valid(w.GetReviewerAccountId()) {
		return errors.New("invalid reviewer account ID")
	}
	if err := checkWithdrawal(w.GetWithdrawal()); err != nil {
		return err
	}
	if w.GetWithdrawal().GetWithdrawerAccountId() != string(key[1:1+ulidSize]) {
		return errors.New("withdrawer isn't the account in the key")
	}
	return nil
}

// checkAccountOperation checks what approvals and withdrawals have in common.
func checkAccountOperation(key, digest []byte, pullRequestID, versionID string) error {
	switch {
	case key[0] != kindAccountOperation:
		return errors.New("key isn't one of an account")
	case len(digest) != sha512.Size384:
		return errors.New("invalid request digest")
	case !ulid.Valid(pullRequestID):
		return errors.New("invalid pull request ID")
	case !ulid.Valid(versionID):
		return errors.New("invalid version ID")
	}
	return nil
}
