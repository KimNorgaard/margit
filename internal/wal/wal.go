// Package wal encodes, signs, verifies and decodes WAL entries.
// See docs/adr/0008-protobuf-formats.md and docs/adr/0012-signing.md.
package wal

import (
	"context"
	"crypto/sha512"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"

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

// errKnownField means that the unknown fields of a message hold one that the
// message defines.
var errKnownField = errors.New("known field among the unknown fields")

// messagePrefix separates signed WAL entries from other data signed with the
// same keys.
const messagePrefix = "margit.v1.Entry\x00"

// Message returns the bytes the signatures over entry cover.
func Message(entry []byte) []byte {
	return append([]byte(messagePrefix), entry...)
}

// Encode encodes e, signs it with s and wraps both in a SignedEntry. It signs no
// entry that Decode refuses.
func Encode(e *margitv1.Entry, s Signer) ([]byte, error) {
	if err := checkBody(e); err != nil {
		return nil, fmt.Errorf("wal: encode entry: %w", err)
	}
	if err := protorange.Range(e.ProtoReflect(), checkUnknown); err != nil {
		return nil, fmt.Errorf("wal: encode entry: %w", err)
	}
	eb, err := proto.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("wal: encode entry: %w", err)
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

// checkUnknown is called for each value in a message. It returns an error if the
// value is the unknown fields of a message and they are malformed or hold a field
// that the message defines. Encoding writes unknown fields last, so such a field
// could replace a value that was checked.
func checkUnknown(p protopath.Values) error {
	last := p.Index(-1)
	if last.Step.Kind() != protopath.UnknownAccessStep {
		return nil
	}
	desc := p.Index(-2).Value.Message().Descriptor()
	for b := last.Value.Bytes(); len(b) > 0; {
		num, _, n := protowire.ConsumeField(b)
		if n < 0 {
			return fmt.Errorf("unknown fields of %s: %w", desc.Name(), protowire.ParseError(n))
		}

		// ConsumeField accepts larger numbers than decoders do.
		if !num.IsValid() {
			return fmt.Errorf("unknown fields of %s: invalid field number %d", desc.Name(), num)
		}
		if desc.Fields().ByNumber(num) != nil {
			return fmt.Errorf("%w: field %d of %s", errKnownField, num, desc.Name())
		}
		b = b[n:]
	}
	return nil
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
	e, err := unmarshalEntry(se.GetEntry())
	if err != nil {
		return nil, fmt.Errorf("%w: decode entry: %w", ErrCorrupt, err)
	}
	return e, nil
}

// unmarshalEntry decodes and checks the encoded entry b.
func unmarshalEntry(b []byte) (*margitv1.Entry, error) {
	if err := checkStoredPolicies(b); err != nil {
		return nil, err
	}
	e := &margitv1.Entry{}
	if err := proto.Unmarshal(b, e); err != nil {
		return nil, err
	}
	if err := checkBody(e); err != nil {
		return nil, err
	}
	return e, nil
}

// needsCreation reports whether e has a body that is invalid at sequence 1, which
// is always CreateRepository. Replay reports a push or another settings change
// there.
func needsCreation(e *margitv1.Entry) bool {
	switch e.GetBody().(type) {
	case *margitv1.Entry_EnableReview, *margitv1.Entry_RegisterPullRequest, *margitv1.Entry_RegisterVersion,
		*margitv1.Entry_Approve, *margitv1.Entry_Withdraw, *margitv1.Entry_SetRefPolicy:
		return true
	}
	return false
}

// checkBody returns an error if e has a review body with invalid values, sets a
// ref policy that checkSetRefPolicy refuses, or has either body below sequence 2.
// It accepts every other body, unknown ones included.
func checkBody(e *margitv1.Entry) error {
	if needsCreation(e) && e.GetSeq() < 2 {
		return fmt.Errorf("body other than a creation at sequence %d", e.GetSeq())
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
	case *margitv1.Entry_SetRefPolicy:
		return checkSetRefPolicy(e)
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
