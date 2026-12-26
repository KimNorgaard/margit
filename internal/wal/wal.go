// Package wal encodes, signs, verifies and decodes WAL entries.
// See docs/adr/0008-protobuf-formats.md and docs/adr/0012-signing.md.
package wal

import (
	"context"
	"crypto/sha512"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Signer signs WAL entries. internal/signing implements it.
type Signer interface {
	// Sign returns one signature over msg per algorithm.
	Sign(msg []byte) ([]*margitv1.Signature, error)
}

// Verifier checks the signatures of WAL entries. internal/signing implements
// it.
type Verifier interface {
	// Verify returns an error unless sigs prove that trusted keys signed msg.
	// scope names what a revoked key's endorsement must cover.
	Verify(ctx context.Context, scope string, msg []byte, sigs []*margitv1.Signature) error
}

// messagePrefix separates signed WAL entries from other data signed with the
// same keys.
const messagePrefix = "margit.v1.Entry\x00"

// Message returns the bytes the signatures over entry cover.
func Message(entry []byte) []byte {
	return append([]byte(messagePrefix), entry...)
}

// Encode encodes e, signs it with s and wraps both in a SignedEntry. It refuses
// a review body that Decode would refuse, and an entry whose unknown fields add
// or remove such a body or change an entry that has one.
func Encode(e *margitv1.Entry, s Signer) ([]byte, error) {
	if err := checkBody(e); err != nil {
		return nil, fmt.Errorf("wal: encode entry: %w", err)
	}
	eb, err := proto.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("wal: encode entry: %w", err)
	}

	// Unknown fields are encoded last, so they can replace the checked body.
	if isReview(e) || len(e.ProtoReflect().GetUnknown()) > 0 {
		got := &margitv1.Entry{}
		if err := proto.Unmarshal(eb, got); err != nil {
			return nil, fmt.Errorf("wal: encode entry: %w", err)
		}
		if (isReview(e) || isReview(got)) && !proto.Equal(got, e) {
			return nil, errors.New("wal: encode entry: unknown fields change a review entry")
		}
	}

	sigs, err := s.Sign(Message(eb))
	if err != nil {
		return nil, fmt.Errorf("wal: sign entry: %w", err)
	}
	b, err := proto.Marshal(&margitv1.SignedEntry{Entry: eb, Signatures: sigs})
	if err != nil {
		return nil, fmt.Errorf("wal: encode signed entry: %w", err)
	}
	return b, nil
}

// Decode decodes a SignedEntry and the Entry inside it, without checking the
// signatures. Read checks them.
// The SignedEntry is returned too, because signatures cover its exact entry
// bytes. An entry whose body type this code doesn't know has no body, and
// callers skip it.
func Decode(b []byte) (*margitv1.SignedEntry, *margitv1.Entry, error) {
	se, err := decodeSigned(b)
	if err != nil {
		return nil, nil, err
	}
	e, err := decodeEntry(se)
	if err != nil {
		return nil, nil, err
	}
	return se, e, nil
}

func decodeSigned(b []byte) (*margitv1.SignedEntry, error) {
	se := &margitv1.SignedEntry{}
	if err := proto.Unmarshal(b, se); err != nil {
		return nil, fmt.Errorf("%w: decode signed entry: %w", ErrCorrupt, err)
	}
	return se, nil
}

func decodeEntry(se *margitv1.SignedEntry) (*margitv1.Entry, error) {
	e := &margitv1.Entry{}
	if err := proto.Unmarshal(se.GetEntry(), e); err != nil {
		return nil, fmt.Errorf("%w: decode entry: %w", ErrCorrupt, err)
	}
	if err := checkBody(e); err != nil {
		return nil, fmt.Errorf("%w: decode entry: %w", ErrCorrupt, err)
	}
	return e, nil
}

// isReview reports whether e has one of the bodies that checkBody checks.
func isReview(e *margitv1.Entry) bool {
	switch e.GetBody().(type) {
	case *margitv1.Entry_EnableReview, *margitv1.Entry_RegisterPullRequest, *margitv1.Entry_RegisterVersion,
		*margitv1.Entry_Approve, *margitv1.Entry_Withdraw:
		return true
	}
	return false
}

// checkBody returns an error if e has a review body with invalid values or in
// an entry below sequence 2. It accepts every other body, unknown ones included.
func checkBody(e *margitv1.Entry) error {
	// Sequence 1 is always CreateRepository. Verify undoes a review body as no
	// change, so it wouldn't notice a log that starts with one.
	if isReview(e) && e.GetSeq() < 2 {
		return fmt.Errorf("review body at sequence %d, want 2 or higher", e.GetSeq())
	}

	switch b := e.GetBody().(type) {
	case *margitv1.Entry_EnableReview:
		if b == nil {
			return errors.New("enable review: nil body")
		}
		if err := manifest.CheckMarker(b.EnableReview.GetMarker()); err != nil {
			return fmt.Errorf("enable review: %w", err)
		}
	case *margitv1.Entry_RegisterPullRequest:
		if b == nil {
			return errors.New("register pull request: nil body")
		}
		if err := checkRegisterPullRequest(e, b.RegisterPullRequest); err != nil {
			return fmt.Errorf("register pull request: %w", err)
		}
	case *margitv1.Entry_RegisterVersion:
		if b == nil {
			return errors.New("register version: nil body")
		}
		r := b.RegisterVersion
		if err := checkRegisterVersion(e, r.GetPullRequestId(), r.GetVersionId(), r.GetVersion()); err != nil {
			return fmt.Errorf("register version: %w", err)
		}
	case *margitv1.Entry_Approve:
		if b == nil {
			return errors.New("approve: nil body")
		}
		if err := checkApprove(e, b.Approve); err != nil {
			return fmt.Errorf("approve: %w", err)
		}
	case *margitv1.Entry_Withdraw:
		if b == nil {
			return errors.New("withdraw: nil body")
		}
		if err := checkWithdraw(e, b.Withdraw); err != nil {
			return fmt.Errorf("withdraw: %w", err)
		}
	}
	return nil
}

func checkRegisterPullRequest(e *margitv1.Entry, r *margitv1.RegisterPullRequest) error {
	p := r.GetPullRequest()
	if _, err := reviewindex.PullRequestRecord(r.GetPullRequestId(), p); err != nil {
		return err
	}
	if p.GetOpenerAccountId() != e.GetActorAccountId() || p.GetOpenerSubject() != e.GetActor() {
		return errors.New("the opener isn't the entry's actor")
	}
	return checkRegisterVersion(e, r.GetPullRequestId(), p.GetFirstVersionId(), r.GetFirstVersion())
}

func checkRegisterVersion(e *margitv1.Entry, pullRequestID, versionID string, v *margitv1.ReviewVersion) error {
	if _, err := reviewindex.VersionRecord(pullRequestID, versionID, e.GetSeq(), v); err != nil {
		return err
	}
	if v.GetAuthorAccountId() != e.GetActorAccountId() || v.GetAuthorSubject() != e.GetActor() {
		return errors.New("the author isn't the entry's actor")
	}
	return nil
}

func checkApprove(e *margitv1.Entry, a *margitv1.Approve) error {
	if err := checkOperation(e, a.GetOperationId(), a.GetRequestDigest()); err != nil {
		return err
	}
	v := a.GetApproval()
	if _, err := reviewindex.ApprovalRecord(a.GetPullRequestId(), a.GetVersionId(), e.GetActorAccountId(), e.GetSeq(), v); err != nil {
		return err
	}
	if v.GetReviewerSubject() != e.GetActor() || v.GetTokenId() != e.GetActorTokenId() {
		return errors.New("the reviewer or token isn't the entry's actor or token")
	}
	if err := reviewindex.CheckComparison(a.GetSourceRef(), a.GetTargetRef(), a.GetSourceOid(), a.GetTargetOid(), a.GetMergeBase()); err != nil {
		return err
	}
	if w := a.GetLatestWithdrawalSeq(); w == 1 || w >= e.GetSeq() {
		return errors.New("the latest withdrawal isn't an earlier review entry")
	}
	return nil
}

func checkWithdraw(e *margitv1.Entry, w *margitv1.Withdraw) error {
	if err := checkOperation(e, w.GetOperationId(), w.GetRequestDigest()); err != nil {
		return err
	}
	v := w.GetWithdrawal()
	if _, err := reviewindex.WithdrawalRecord(w.GetPullRequestId(), w.GetVersionId(), w.GetReviewerAccountId(), e.GetSeq(), v); err != nil {
		return err
	}
	if v.GetWithdrawerAccountId() != e.GetActorAccountId() || v.GetWithdrawerSubject() != e.GetActor() {
		return errors.New("the withdrawer isn't the entry's actor")
	}
	return nil
}

// checkOperation checks the form of the values that a retry is matched on. It
// doesn't check that the digest is that of the request.
func checkOperation(e *margitv1.Entry, operationID string, digest []byte) error {
	if _, err := reviewindex.AccountOperationKey(e.GetActorAccountId(), operationID); err != nil {
		return err
	}
	if len(digest) != sha512.Size384 {
		return errors.New("invalid request digest")
	}
	return nil
}
