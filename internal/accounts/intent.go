package accounts

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	// ErrIntent means a proposed directory write is invalid or has no actor.
	ErrIntent = errors.New("accounts: invalid intent")

	// ErrIntentMismatch means an audit event isn't the intent of a directory.
	ErrIntentMismatch = errors.New("accounts: audit event isn't the directory's intent")
)

// WriteIntent records in aw that a proposes the directory write in, and returns
// the ID of the audit event. The caller puts that ID in the directory it then
// writes. After an error the event may still exist, and the caller must not
// write the directory.
func WriteIntent(ctx context.Context, aw *audit.Writer, a wal.Actor, in *margitv1.AccountDirectoryIntent) (string, error) {
	if a.Subject == "" {
		return "", fmt.Errorf("%w: no actor", ErrIntent)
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
// produced d. The caller verifies e with audit.Read and d with Decode first. A
// match doesn't prove that d was published.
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

	// Decode guarantees this. Without it, an empty directory would match an
	// empty intent.
	if err := checkIntent(want); err != nil {
		return fmt.Errorf("%w: directory: %w", ErrIntentMismatch, err)
	}
	if e.GetId() != d.GetEventId() {
		return fmt.Errorf("%w: event %q, want %q", ErrIntentMismatch, e.GetId(), d.GetEventId())
	}
	if e.GetActor() == "" {
		return fmt.Errorf("%w: event %s has no actor", ErrIntentMismatch, e.GetId())
	}

	// Equal also refuses an intent with fields this code doesn't know.
	if !proto.Equal(e.GetAccountDirectoryIntent(), want) {
		return fmt.Errorf("%w: event %s proposes another write", ErrIntentMismatch, e.GetId())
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
		margitv1.AccountMutation_ACCOUNT_MUTATION_RECOVER:
		ok = in.GetGeneration() > 1
	}
	if !ok {
		return fmt.Errorf("%w: %s at generation %d", ErrIntent, in.GetMutation(), in.GetGeneration())
	}
	return checkIntentBinding(in)
}

func checkIntentBinding(in *margitv1.AccountDirectoryIntent) error {
	iss, sub, account := in.GetIssuer(), in.GetSubject(), in.GetAccountId()
	if in.GetMutation() != margitv1.AccountMutation_ACCOUNT_MUTATION_BIND {
		if iss != "" || sub != "" || account != "" {
			return fmt.Errorf("%w: %s with a binding", ErrIntent, in.GetMutation())
		}
		return nil
	}
	u, err := url.Parse(iss)
	if err != nil || u.Scheme != "https" || u.Host == "" || len(iss) > MaxIssuerSize {
		return fmt.Errorf("%w: issuer isn't an https URL of at most %d bytes", ErrIntent, MaxIssuerSize)
	}
	if sub == "" || len(sub) > MaxSubjectSize || !ulid.Valid(account) {
		return fmt.Errorf("%w: subject of %d bytes, account %q", ErrIntent, len(sub), account)
	}
	return nil
}
