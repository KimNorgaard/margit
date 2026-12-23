package accounts

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	// ErrIntent means a proposed directory write is invalid, or doesn't name the
	// actor or the token that its mutation needs.
	ErrIntent = errors.New("accounts: invalid intent")

	// ErrIntentMismatch means an audit event isn't the intent of a directory.
	ErrIntentMismatch = errors.New("accounts: audit event isn't the directory's intent")
)

// WriteIntent records in aw that a proposes the directory write in, and returns
// the ID of the audit event. The caller puts that ID in the directory it then
// writes. After an error the event may still exist, and the caller must not
// write the directory.
func WriteIntent(ctx context.Context, aw *audit.Writer, a wal.Actor, in *margitv1.AccountDirectoryIntent) (string, error) {
	if err := checkAttribution(in.GetMutation(), a.Subject, a.TokenID); err != nil {
		return "", err
	}
	if err := checkIntent(in); err != nil {
		return "", err
	}
	e := &margitv1.AuditEvent{
		Actor: a.Subject, ActorTokenId: a.TokenID, RequestId: a.RequestID,
		Body: &margitv1.AuditEvent_AccountDirectoryIntent{AccountDirectoryIntent: in},
	}
	if err := aw.Write(ctx, e); err != nil {
		return "", fmt.Errorf("record account directory intent: %w", err)
	}
	return e.GetId(), nil
}

// MatchIntent returns ErrIntentMismatch unless e is the intent of the write that
// produced d. The caller verifies e with audit.Read and d with Decode or
// DecodeV2 first. A match doesn't prove that d was published.
func MatchIntent(e *margitv1.AuditEvent, d *margitv1.AccountDirectory) error {
	want := &margitv1.AccountDirectoryIntent{
		DirectoryId: d.GetDirectoryId(),
		Epoch:       d.GetEpoch(),
		Generation:  d.GetGeneration(),
		WriterToken: d.GetWriterToken(),
		Mutation:    d.GetMutation(),
	}
	if d.GetMutation() == margitv1.AccountMutation_ACCOUNT_MUTATION_BIND {
		want.Issuer = d.GetIssuer()
		for _, b := range d.GetBindings() {
			if b.GetEventId() == d.GetEventId() {
				want.Subject, want.AccountId = b.GetSubject(), b.GetAccountId()
			}
		}
	}
	if changesState(d.GetMutation()) {
		for _, s := range d.GetStates() {
			if s.GetEventId() == d.GetEventId() {
				want.AccountId = s.GetAccountId()
			}
		}
	}

	// Decode guarantees this. Without it, an empty directory would match an
	// empty intent.
	if err := checkIntent(want); err != nil {
		return fmt.Errorf("%w: directory: %w", ErrIntentMismatch, err)
	}
	if e.GetId() != d.GetEventId() {
		return fmt.Errorf("%w: event %q, want %q", ErrIntentMismatch, e.GetId(), d.GetEventId())
	}
	if err := checkAttribution(d.GetMutation(), e.GetActor(), e.GetActorTokenId()); err != nil {
		return fmt.Errorf("%w: event %s: %w", ErrIntentMismatch, e.GetId(), err)
	}

	// Equal also refuses an intent with fields this code doesn't know.
	if !proto.Equal(e.GetAccountDirectoryIntent(), want) {
		return fmt.Errorf("%w: event %s proposes another write", ErrIntentMismatch, e.GetId())
	}
	return nil
}

// checkAttribution checks who proposes m. Only an administrator with an access
// token can suspend or reactivate an account, while operator commands and
// sign-ins make the other changes without one.
func checkAttribution(m margitv1.AccountMutation, actor, tokenID string) error {
	if actor == "" {
		return fmt.Errorf("%w: no actor", ErrIntent)
	}
	if changesState(m) && !ulid.Valid(tokenID) {
		return fmt.Errorf("%w: %s with actor token ID %q", ErrIntent, m, tokenID)
	}
	return nil
}

func checkIntent(in *margitv1.AccountDirectoryIntent) error {
	if !ulid.Valid(in.GetDirectoryId()) || !ulid.Valid(in.GetEpoch()) {
		return fmt.Errorf("%w: directory %q, epoch %q", ErrIntent, in.GetDirectoryId(), in.GetEpoch())
	}
	if n := len(in.GetWriterToken()); n != writerTokenSize {
		return fmt.Errorf("%w: writer token of %d bytes", ErrIntent, n)
	}
	if len(in.ProtoReflect().GetUnknown()) > 0 {
		return fmt.Errorf("%w: unknown field", ErrIntent)
	}

	var ok bool
	switch in.GetMutation() {
	case margitv1.AccountMutation_ACCOUNT_MUTATION_UNSPECIFIED:
	case margitv1.AccountMutation_ACCOUNT_MUTATION_INITIALIZE:
		ok = in.GetGeneration() == 1
	case margitv1.AccountMutation_ACCOUNT_MUTATION_BIND,
		margitv1.AccountMutation_ACCOUNT_MUTATION_SET_CLIENTS,
		margitv1.AccountMutation_ACCOUNT_MUTATION_RESIGN,
		margitv1.AccountMutation_ACCOUNT_MUTATION_RECOVER,
		margitv1.AccountMutation_ACCOUNT_MUTATION_SUSPEND,
		margitv1.AccountMutation_ACCOUNT_MUTATION_REACTIVATE:
		ok = in.GetGeneration() > 1
	}
	if !ok {
		return fmt.Errorf("%w: %s at generation %d", ErrIntent, in.GetMutation(), in.GetGeneration())
	}
	return checkIntentTarget(in)
}

// checkIntentTarget checks the fields that name what the mutation changes.
func checkIntentTarget(in *margitv1.AccountDirectoryIntent) error {
	m, iss, sub, account := in.GetMutation(), in.GetIssuer(), in.GetSubject(), in.GetAccountId()
	if m != margitv1.AccountMutation_ACCOUNT_MUTATION_BIND {
		ok := account == ""
		if changesState(m) {
			ok = ulid.Valid(account)
		}
		if iss != "" || sub != "" || !ok {
			return fmt.Errorf("%w: issuer, subject or account %q doesn't fit %s", ErrIntent, account, m)
		}
		return nil
	}
	if !validIssuer(iss) {
		return fmt.Errorf("%w: issuer isn't an https URL of at most %d bytes", ErrIntent, MaxIssuerSize)
	}
	if sub == "" || len(sub) > MaxSubjectSize || !ulid.Valid(account) {
		return fmt.Errorf("%w: subject of %d bytes, account %q", ErrIntent, len(sub), account)
	}
	return nil
}
