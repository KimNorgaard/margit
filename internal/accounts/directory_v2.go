package accounts

import (
	"context"
	"fmt"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Version 2 adds the state records of docs/adr/0083-account-suspension.md. A
// live version 2 directory first needs the fenced recovery that starts its
// epoch, so Encode and Decode refuse one.
const schemaVersion2 = 2

// EncodeV2 is Encode for a version 2 directory. Only Recovery.Publish may write a
// version 2 directory to Key.
func EncodeV2(s Signer, c Config, d *margitv1.AccountDirectory) ([]byte, error) {
	return encodeVersion(s, c, d, schemaVersion2)
}

// DecodeV2 is Decode for a version 2 directory. It refuses version 1.
func DecodeV2(ctx context.Context, v Verifier, c Config, b []byte) (*margitv1.AccountDirectory, error) {
	return decodeVersion(ctx, v, c, b, schemaVersion2)
}

// VerifySuccessorV2 is VerifySuccessor for two version 2 directories. It also
// accepts a next that suspended or reactivated one account.
func VerifySuccessorV2(ctx context.Context, v Verifier, prev, next Signed) (*margitv1.AccountDirectory, error) {
	return verifySuccessorVersion(ctx, v, prev, next, schemaVersion2)
}

// EncodeRecordV2 is EncodeRecord for a version 2 directory. Its result belongs
// only in an epoch that NewArchiveStoreV2 opens.
func EncodeRecordV2(g Generation) ([]byte, error) {
	return encodeRecordVersion(g, schemaVersion2)
}

// NewReplayV2 is NewReplay for an epoch of version 2 directories. The Replay it
// returns refuses version 1 records.
func NewReplayV2(ctx context.Context, v replayVerifier, c Config, b []byte) (*Replay, error) {
	return newReplayVersion(ctx, v, c, b, schemaVersion2)
}

// changesState reports whether m changes one state record. Only version 2 has
// such mutations.
func changesState(m margitv1.AccountMutation) bool {
	return m == margitv1.AccountMutation_ACCOUNT_MUTATION_SUSPEND || m == margitv1.AccountMutation_ACCOUNT_MUTATION_REACTIVATE
}

// checkStates checks the state records of d, whose header and bindings are
// valid.
func checkStates(d *margitv1.AccountDirectory) error {
	states := d.GetStates()

	// Both versions share one message, so the decoder doesn't report the field
	// as unknown in version 1.
	if d.GetSchemaVersion() == SchemaVersion {
		if len(states) > 0 {
			return fmt.Errorf("%w: state records in version %d", ErrCorrupt, SchemaVersion)
		}
		return nil
	}

	if err := CheckStateCapacity(d.GetBindings()); err != nil {
		return err
	}
	if err := ValidateStates(d.GetBindings(), states); err != nil {
		return err
	}

	// The latest event names the account that a suspension or a reactivation
	// changed. ValidateStates refuses a second record with the same event.
	m, found := d.GetMutation(), false
	for i, s := range states {
		latest := s.GetEventId() == d.GetEventId()
		fits := changesState(m) && s.GetSuspended() == (m == margitv1.AccountMutation_ACCOUNT_MUTATION_SUSPEND)
		if s.GetEventId() == d.GetInitEventId() || latest && !fits {
			return fmt.Errorf("%w: state %d doesn't fit %s", ErrCorrupt, i, m)
		}
		found = found || latest
	}
	if changesState(m) && !found {
		return fmt.Errorf("%w: %s without the state record it changed", ErrCorrupt, m)
	}

	// Only a bind has a binding with the latest event. The account it creates
	// can't have been suspended before.
	for _, b := range d.GetBindings() {
		if b.GetEventId() == d.GetEventId() && FindState(states, b.GetAccountId()) != nil {
			return fmt.Errorf("%w: state record of the account that this generation created", ErrCorrupt)
		}
	}
	return nil
}
