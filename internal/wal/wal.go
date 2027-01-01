// Package wal encodes, signs, verifies and decodes WAL entries.
// See docs/adr/0008-protobuf-formats.md and docs/adr/0012-signing.md.
package wal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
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

// Field numbers on the way from Entry to the approval in its Approve.
const (
	approveField  = 23
	approvalField = 11
)

// Encode encodes e, signs it with s and wraps both in a SignedEntry. It signs no
// entry that Decode refuses.
func Encode(e *margitv1.Entry, s Signer) ([]byte, error) {
	if err := checkBody(e); err != nil {
		return nil, fmt.Errorf("wal: encode entry: %w", err)
	}
	// ADR 0139 deploys readers a release before writers.
	if e.GetPush().GetCertificate() != nil {
		return nil, errors.New("wal: encode entry: writing push certificates is not enabled")
	}
	if err := protorange.Range(e.ProtoReflect(), checkUnknown); err != nil {
		return nil, fmt.Errorf("wal: encode entry: %w", err)
	}
	eb, err := proto.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("wal: encode entry: %w", err)
	}
	if err := checkStored(eb); err != nil {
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
	if err := checkStored(b); err != nil {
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

// checkStored checks what decoding the encoded entry b would hide or make
// expensive. Encode and Decode both call it, so they refuse the same bytes.
func checkStored(b []byte) error {
	if err := checkStoredPolicies(b); err != nil {
		return err
	}
	if err := checkStoredBindings(b); err != nil {
		return err
	}
	if err := checkStoredApproval(b); err != nil {
		return fmt.Errorf("approve: %w", err)
	}
	if err := checkStoredReport(b); err != nil {
		return fmt.Errorf("report check: %w", err)
	}
	if err := checkStoredAutomatic(b); err != nil {
		return fmt.Errorf("register automatic version: %w", err)
	}
	return nil
}

// Field numbers of merge bindings and push certificates in an Entry.
const (
	pushField            = 16
	pushMergeField       = 3
	pushCertificateField = 4
	cancelField          = 25
	cancelMergeField     = 1
)

// checkStoredBindings checks what decoding hides about the merge bindings in
// entry, an encoded Entry. A decoder joins the occurrences of a binding, so the
// size limit is on all of them together. It takes a field of the wrong wire type
// for an unknown one, so a merge or a certified push could look like an ordinary push.
func checkStoredBindings(entry []byte) error {
	size := 0
	err := eachField(entry, func(num protowire.Number, typ protowire.Type, body []byte) error {
		var binding protowire.Number
		switch {
		case num == pushField && typ == protowire.BytesType:
			binding = pushMergeField
		case num == cancelField && typ == protowire.BytesType:
			binding = cancelMergeField
		case num == cancelField:
			return errors.New("cancel merge has the wrong wire type")
		default:
			return nil
		}
		return eachField(body, func(num protowire.Number, typ protowire.Type, b []byte) error {
			if binding == pushMergeField && num == pushCertificateField && typ != protowire.BytesType {
				return errors.New("push certificate has the wrong wire type")
			}
			if num != binding {
				return nil
			}
			if typ != protowire.BytesType {
				return errors.New("merge binding has the wrong wire type")
			}
			size += len(b)
			return nil
		})
	})
	if err != nil {
		return err
	}
	if size > reviewindex.MaxBindingSize {
		return fmt.Errorf("merge binding over the limit of %d bytes", reviewindex.MaxBindingSize)
	}
	return nil
}

// eachField calls visit with each field in b, an encoded message, and stops at
// the first error. value is nil unless the field is length-delimited.
func eachField(b []byte, visit func(num protowire.Number, typ protowire.Type, value []byte) error) error {
	for len(b) > 0 {
		num, typ, tag := protowire.ConsumeTag(b)
		if tag < 0 {
			return protowire.ParseError(tag)
		}
		n := protowire.ConsumeFieldValue(num, typ, b[tag:])
		if n < 0 {
			return protowire.ParseError(n)
		}
		var value []byte
		if typ == protowire.BytesType {
			value, _ = protowire.ConsumeBytes(b[tag:])
		}
		if err := visit(num, typ, value); err != nil {
			return err
		}
		b = b[tag+n:]
	}
	return nil
}

// needsCreation reports whether e has a body that is invalid at sequence 1, which
// is always CreateRepository. Replay reports ordinary pushes and other settings
// changes there.
func needsCreation(e *margitv1.Entry) bool {
	switch b := e.GetBody().(type) {
	case *margitv1.Entry_Push:
		return b != nil && (b.Push.GetMerge() != nil || b.Push.GetCertificate() != nil)
	case *margitv1.Entry_EnableReview, *margitv1.Entry_RegisterPullRequest, *margitv1.Entry_RegisterVersion,
		*margitv1.Entry_Approve, *margitv1.Entry_Withdraw, *margitv1.Entry_CancelMerge,
		*margitv1.Entry_SetRefPolicy, *margitv1.Entry_ReportCheck, *margitv1.Entry_RegisterAutomaticVersion:
		return true
	}
	return false
}

// checkBody returns an error if e has invalid review, check or certificate values,
// sets a ref policy that checkSetRefPolicy refuses, has one of these bodies below
// sequence 2, or has a forge client as its actor and is neither a merge
// cancellation nor an automatic version. A merge is a review body. It accepts
// every other body, unknown ones included.
func checkBody(e *margitv1.Entry) error {
	if err := checkForgeActor(e); err != nil {
		return err
	}

	if needsCreation(e) && e.GetSeq() < 2 {
		return fmt.Errorf("body other than a creation at sequence %d", e.GetSeq())
	}

	switch b := e.GetBody().(type) {
	case *margitv1.Entry_Push:
		if b == nil {
			return errors.New("push: nil body")
		}
		return checkPush(e, b.Push)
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
	case *margitv1.Entry_CancelMerge:
		if b == nil {
			return errors.New("cancel merge: nil body")
		}
		if err := checkCancelMerge(e, b.CancelMerge); err != nil {
			return fmt.Errorf("cancel merge: %w", err)
		}
	case *margitv1.Entry_SetRefPolicy:
		return checkSetRefPolicy(e)
	case *margitv1.Entry_ReportCheck:
		if b == nil {
			return errors.New("report check: nil body")
		}
		if err := checkReportCheck(e, b.ReportCheck); err != nil {
			return fmt.Errorf("report check: %w", err)
		}
	case *margitv1.Entry_RegisterAutomaticVersion:
		if b == nil {
			return errors.New("register automatic version: nil body")
		}
		if err := checkRegisterAutomaticVersion(e, b.RegisterAutomaticVersion); err != nil {
			return fmt.Errorf("register automatic version: %w", err)
		}
	}
	return nil
}

// checkForgeActor returns an error if e has a forge client as its actor and a
// body that can't have one. WAL read hides the client ID only in a cancellation
// and an automatic version, so any other entry would show it.
func checkForgeActor(e *margitv1.Entry) error {
	switch e.GetBody().(type) {
	case *margitv1.Entry_CancelMerge, *margitv1.Entry_RegisterAutomaticVersion:
		return nil
	}
	if strings.HasPrefix(e.GetActor(), forgePrefix) {
		return errors.New("the actor is a forge client, and the entry is neither a merge cancellation nor an automatic version")
	}
	return nil
}

func checkPush(e *margitv1.Entry, p *margitv1.Push) error {
	if p.GetMerge() != nil {
		if p.GetCertificate() != nil {
			return errors.New("merge with a push certificate")
		}
		if err := checkMerge(e, p); err != nil {
			return fmt.Errorf("merge: %w", err)
		}
		return nil
	}

	// The signed entry records storage's verdict at push time. A later
	// change to the signer registry or the account cannot change it.
	c := p.GetCertificate()
	switch {
	case c == nil:
		return nil
	case len(p.GetUpdates()) == 0:
		return errors.New("push certificate without a ref update")
	case !ulid.Valid(e.GetActorAccountId()):
		return errors.New("push certificate without a valid actor account")
	case len(c.GetFingerprint()) != sha256.Size:
		return errors.New("invalid push certificate fingerprint length")
	case !sshsig.SupportsFormat(c.GetSignatureFormat()):
		return errors.New("unsupported push certificate signature format")
	}
	return nil
}

// checkMerge checks that p moves the target branch as its binding says, and
// changes nothing else. A merge is a fast-forward, so the merge base is the old
// target tip, and the repository already has every object.
func checkMerge(e *margitv1.Entry, p *margitv1.Push) error {
	m := p.GetMerge()
	if err := checkBinding(e, m); err != nil {
		return err
	}
	if m.GetActorAccountId() != e.GetActorAccountId() || m.GetActorSubject() != e.GetActor() {
		return errors.New("the person who merges isn't the entry's actor")
	}
	if m.GetMergeBase() != m.GetTargetOid() || m.GetSourceOid() == m.GetTargetOid() {
		return errors.New("the merge isn't a fast-forward")
	}
	if p.GetPack() != nil {
		return errors.New("the merge has a pack")
	}
	if len(p.GetUpdates()) != 1 {
		return fmt.Errorf("%d ref updates, want 1", len(p.GetUpdates()))
	}
	u := p.GetUpdates()[0]
	if !bytes.Equal(u.GetRef(), m.GetTargetRef()) || u.GetOldOid() != m.GetTargetOid() || u.GetNewOid() != m.GetSourceOid() {
		return errors.New("the ref update isn't the one in the binding")
	}
	return nil
}

// forgePrefix starts the actor of a merge cancellation or an automatic version,
// before the forge's client ID. No principal has such a subject, and checkBody
// refuses it in every other entry.
const forgePrefix = "forge:"

// checkCancelMerge checks that the entry names the forge client in the binding
// and no person or token. See docs/adr/0101-forge-cancellation-actor.md.
//
// It doesn't check that the merge was a fast-forward, because a forge must be
// able to cancel a merge that storage refused.
func checkCancelMerge(e *margitv1.Entry, c *margitv1.CancelMerge) error {
	m := c.GetMerge()
	if err := checkBinding(e, m); err != nil {
		return err
	}
	if e.GetActor() != forgePrefix+m.GetForgeClientId() {
		return errors.New("the entry's actor isn't the forge client in the binding")
	}
	if e.GetActorTokenId() != "" || e.GetActorAccountId() != "" {
		return errors.New("the entry has a token ID or an account ID, and a cancellation has neither")
	}
	if !ulid.Valid(e.GetRequestId()) {
		return errors.New("invalid request ID")
	}
	return nil
}

// checkBinding checks the form of m and that it is of e's repository. It
// doesn't check that the digest is that of the request.
func checkBinding(e *margitv1.Entry, m *margitv1.MergeBinding) error {
	if _, err := reviewindex.EncodeMergeBinding(m); err != nil {
		return err
	}
	if m.GetRepoId() != e.GetRepoId() {
		return errors.New("the binding is of another repository")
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

// checkStoredApproval returns an error if an approval in the encoded entry b has
// an issue time that decoding would cut to 32 bits, or if the body or its approval
// has another wire type. Decoding would hide each of these.
func checkStoredApproval(b []byte) error {
	return eachValue(b, reviewindex.CheckStoredIssueTime, approveField, approvalField)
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
